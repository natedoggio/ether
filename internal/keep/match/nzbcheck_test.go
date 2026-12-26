package match

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/vault"
)

// keptPost keeps an episode of a show of its own from the NZB id.
func keptPost(t *testing.T, s Sources, n *news, id string, show int64) keep.NZBCheck {
	t.Helper()
	ctx := t.Context()
	key := n.put(nzbRow(id, 1080))
	check(t, s.Vault.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{wholeFile(member, 0)}}))
	k := must(s.Store.Add(ctx, keep.Keep{TitleKey: core.EpisodeKey(show, 1, 2), Profile: "HD"}, keep.Reason{Reason: "owner"}))
	j := must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
	b := keep.Binding{FilePath: member, FileSize: 1 << 30, BoundBy: keep.BoundByMatch, Story: keep.StoryOf(&episode)}
	if !b.Verify(ctx, s.Vault, key) {
		t.Fatal("not covered")
	}
	now := must(s.Store.DatabaseTime(ctx))
	check(t, s.Store.Publish(ctx, j, keep.Hold{ReleaseID: id, Protocol: core.ProtocolUsenet, ContentKey: string(key), VaultKey: string(key), Name: "Signal.S01E02." + id},
		keep.Route{ProviderID: keep.UsenetProvider, AccountFP: n.set, ItemID: keep.NZBItem(member), Origin: keep.OriginServed, Status: keep.RoutePresent,
			Selection: keep.Selection{Paths: []string{member}}, SeenAt: now, CheckedAt: now, CheckAgain: now.Add(-time.Second)}, b))
	return nextCheck(t, s, n.set)
}

func wholeFile(name string, at int64) vault.Member {
	return vault.Member{Name: name, Size: 1 << 30, Stored: true, Extents: []vault.Extent{{Offset: at, Size: 1 << 30}}}
}

func nextCheck(t *testing.T, s Sources, set string) keep.NZBCheck {
	t.Helper()
	c, wait, ok, err := s.Store.NextNZBCheck(t.Context(), set)
	if err != nil || !ok {
		t.Fatal(c, wait, ok, err)
	}
	return c
}

// A post is as old as its last file, for its first check and for that of its copy. A file dated
// later than the NZB was stored says nothing, and no time helps an article that is damaged.
func TestPostedByItsLastFile(t *testing.T) {
	at := func(h int) time.Time { return executionTime.Add(time.Duration(h) * time.Hour) }
	for _, tc := range []struct {
		files []time.Time
		want  time.Time
	}{{[]time.Time{at(-9), at(-1), at(-5)}, at(-1)}, {[]time.Time{at(-9), at(3)}, at(-9)}, {[]time.Time{at(3), {}}, time.Time{}}} {
		s, _ := fixture(t)
		n := usenet(t, &s, nil)
		var files string
		for i, f := range tc.files {
			date := ""
			if !f.IsZero() {
				date = fmt.Sprintf(` date="%d"`, f.Unix())
			}
			files += fmt.Sprintf(`<file subject="post %d" poster="A"%s><groups><group>test</group></groups><segments><segment bytes="512" number="1">%d@x</segment></segments></file>`, i, date, i)
		}
		key := must(s.Vault.Put(t.Context(), vault.PutRequest{Release: nzbRow("a", 1080), NZB: []byte("<nzb>" + files + "</nzb>"), Private: true}))
		must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE vault_releases SET added=? WHERE key=?`, executionTime.Unix(), string(key)))
		s.Usenet.Look = func(context.Context, *vault.Record, NZBAsk) (NZBAnswer, error) {
			return NZBAnswer{CopyResult: core.CopyResult{Verdict: core.CopyOK, Asked: 1, Providers: n.set}}, nil
		}
		check(t, s.Vault.SetLayout(t.Context(), key, vault.Layout{Container: "raw", Members: []vault.Member{wholeFile(member, 0)}}))
		r, _, err := s.CheckNZB(t.Context(), keep.NZBCheck{Key: key, File: member}, n.set)
		if err != nil || !r.Posted.Equal(tc.want) {
			t.Errorf("%v: posted %v, want %v: %+v, %v", tc.files, r.Posted, tc.want, r, err)
		}
		s.Usenet.Look = func(context.Context, *vault.Record, NZBAsk) (NZBAnswer, error) {
			return NZBAnswer{CopyResult: core.CopyResult{Verdict: core.CopyMissing, Asked: 1, Damaged: true, Providers: n.set}}, nil
		}
		if r, _, err := s.CheckNZB(t.Context(), keep.NZBCheck{Key: key, File: member}, n.set); err != nil || r.Answer != keep.NZBGone || !r.Posted.IsZero() {
			t.Errorf("%v: what is damaged is no newer post: %+v, %v", tc.files, r, err)
		}
		want := time.Time{}
		if !tc.want.IsZero() {
			want = tc.want.Add(nzbSpreads)
		}
		rec, _, err := vault.ReadRecordFrame(t.Context(), s.Vault, key)
		if got := s.newPass().spreads(keep.Job{}, nzbRow("a", 1080), rec, executionTime); err != nil || !got.Equal(want) {
			t.Errorf("%v: at its first check until %v, want %v: %v", tc.files, got, want, err)
		}
	}
}

func TestCheckNZB(t *testing.T) {
	s, _ := fixture(t)
	n := usenet(t, &s, nil)
	ctx := t.Context()
	s.Usenet.Turn = NewNZBTurn()
	article := &keep.NZBArticle{File: 0, Part: 1, ID: "a"}
	// says answers for each post by its id: for the sample, then for all of it.
	var says map[string][2]core.CopyResult
	var asked []string
	id := func(rec *vault.Record) string { return rec.NZB.Files[0].Segments[0].MessageID[2:] }
	s.Usenet.Look = func(_ context.Context, rec *vault.Record, ask NZBAsk) (NZBAnswer, error) {
		if ask.Member.Name != member || ask.Yield() {
			t.Error("asked for", ask.Member.Name)
		}
		how, i := "sample", 0
		if ask.Whole {
			how, i = "whole", 1
		} else if ask.Few {
			how = "few"
		}
		if ask.First != nil {
			how += " first"
		}
		asked = append(asked, id(rec)+" "+how)
		got := NZBAnswer{CopyResult: says[id(rec)][i]}
		if got.Verdict == core.CopyMissing {
			got.Article = article
		}
		if got.Providers == "" {
			got.Providers = n.set
		}
		return got, nil
	}
	ok, missing := core.CopyResult{Verdict: core.CopyOK}, core.CopyResult{Verdict: core.CopyMissing}
	silent, denied := core.CopyResult{Verdict: core.CopyUnclear}, core.CopyResult{Verdict: core.CopyUnclear, Why: core.ErrCopyProviderContradicts}
	unusable := core.CopyResult{Verdict: core.CopyUnclear, Why: core.ErrCopyArticleUnusable}
	unread := core.CopyResult{Verdict: core.CopyUnclear, Why: core.ErrCopyClaimsUnread}
	moved := core.CopyResult{Verdict: core.CopyOK, Providers: "another"}
	c := keptPost(t, s, n, "a", 10)
	run := func(name string, c keep.NZBCheck, a [2]core.CopyResult, others core.CopyResult, want keep.NZBAnswer, counts bool, how ...string) keep.NZBResult {
		t.Helper()
		says, asked = map[string][2]core.CopyResult{"a": a}, nil
		for i := range 7 {
			says[fmt.Sprint("o", i)] = [2]core.CopyResult{others, others}
		}
		got, did, err := s.CheckNZB(ctx, c, n.set)
		if err != nil || did != counts || counts && got.Answer != want || !slices.Equal(asked, how) {
			t.Fatalf("%s: %+v, counts %v, %v, asked %q", name, got, did, err, asked)
		}
		return got
	}
	run("there", c, [2]core.CopyResult{ok}, ok, keep.NZBThere, true, "a sample")
	run("no answer", c, [2]core.CopyResult{silent}, ok, keep.NZBSilent, true, "a sample")
	run("no proof", c, [2]core.CopyResult{denied}, ok, keep.NZBUnsure, true, "a sample")
	run("nobody can be asked", c, [2]core.CopyResult{unusable}, ok, keep.NZBUnsure, true, "a sample")
	run("not all could be read", c, [2]core.CopyResult{unread}, ok, keep.NZBUnsure, true, "a sample")
	doubtful := c
	doubtful.State.Doubt, doubtful.State.Why = true, keep.NZBWhyUnproven
	run("no proof the last time", doubtful, [2]core.CopyResult{denied, ok}, ok, keep.NZBThere, true, "a whole")
	doubtful.State.Why = keep.NZBWhyUnread
	run("no proof, and then it could not be read", doubtful, [2]core.CopyResult{ok, denied}, ok, keep.NZBUnsure, true, "a whole")
	run("the sample was wrong", c, [2]core.CopyResult{missing, ok}, ok, keep.NZBThere, true, "a sample", "a whole first")
	if got := run("missing, and nobody to compare with", c, [2]core.CopyResult{missing, missing}, ok, keep.NZBGone, true, "a sample", "a whole first"); !got.Whole || got.Article != article {
		t.Fatalf("%+v", got)
	}
	run("the providers change meanwhile", c, [2]core.CopyResult{moved}, ok, 0, false, "a sample")

	// Other posts tell this one's trouble from the providers'.
	for i := range 7 {
		keptPost(t, s, n, fmt.Sprint("o", i), int64(20+i))
	}
	few := []string{"a sample", "a whole first", "o6 few", "o5 few", "o4 few", "o3 few", "o2 few"}
	now := must(s.Store.DatabaseTime(ctx))
	db, _ := testDBs.Load(s.Store)
	for i := range 7 { // one after the other
		must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_routes SET seen_at=?,checked_at=? WHERE hold_id=(SELECT id FROM keep_holds WHERE release_id=?)`, now.UnixMilli()+int64(i), now.UnixMilli()+int64(i), fmt.Sprint("o", i)))
	}
	if got := run("the others are there", c, [2]core.CopyResult{missing, missing}, ok, keep.NZBGone, true, few...); len(got.Missing) != 0 {
		t.Fatal(got.Missing)
	}
	if got := run("the others are missing too", c, [2]core.CopyResult{missing, missing}, missing, keep.NZBTroubled, true, few...); len(got.Missing) != 0 {
		t.Fatal(got.Missing, "are asked for sooner because of the providers")
	}
	run("the others cannot be proven", c, [2]core.CopyResult{missing, missing}, denied, keep.NZBGone, true, append(slices.Clone(few), "o1 few", "o0 few")...)
	run("nobody answers for the others", c, [2]core.CopyResult{missing, missing}, silent, keep.NZBTroubled, true, few...)

	// The second time it is asked for in full at once, and that makes the loss: the
	// others say again whose trouble it is.
	at := now
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
	check(t, s.Store.WriteNZBCheck(ctx, c, n.set, keep.NZBResult{Answer: keep.NZBGone, Whole: true, Article: article}, 1))
	at = at.Add(time.Hour)
	for i := range 7 {
		must(db.(*sql.DB).ExecContext(ctx, `UPDATE keep_routes SET next_due=? WHERE hold_id=(SELECT id FROM keep_holds WHERE release_id=?)`, at.Add(time.Hour).UnixMilli(), fmt.Sprint("o", i)))
	}
	second := nextCheck(t, s, n.set)
	run("missing again", second, [2]core.CopyResult{ok, missing}, ok, keep.NZBGone, true, few[1:]...)
	run("missing again, and the others too", second, [2]core.CopyResult{ok, missing}, missing, keep.NZBTroubled, true, few[1:]...)
	lost := second
	lost.Status = keep.RouteGone
	run("lost already", lost, [2]core.CopyResult{ok, missing}, missing, keep.NZBGone, true, "a whole first")

	// On providers it was never found on, what cannot be told has to be asked in full.
	n.set = "new"
	run("never asked", nextCheck(t, s, "new"), [2]core.CopyResult{denied, ok}, ok, keep.NZBThere, true, "a whole first")
	fresh := c
	fresh.State = keep.NZBState{}
	run("no proof on new ones", fresh, [2]core.CopyResult{denied, denied}, ok, keep.NZBUnsure, true, "a sample", "a whole")
	n.set = "set"

	// A play, or the choice of a copy, goes first.
	n.playing = true
	run("somebody plays", c, [2]core.CopyResult{ok}, ok, 0, false)
	n.playing = false
	over := must(s.Usenet.Turn.take(ctx))
	chosen := make(chan func())
	go func() { chosen <- must(s.Usenet.Turn.choose(ctx)) }()
	for end := time.Now().Add(time.Minute); !s.Usenet.Turn.wanted(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("nobody waits for a turn")
		}
	}
	if _, _, err := s.askNZB(ctx, &vault.Record{}, NZBAsk{}, n.set); err != errGaveWay {
		t.Fatal(err)
	}
	over()
	(<-chosen)()

	// Described otherwise, every article is asked for and the new description is
	// what was checked.
	key := c.Key
	check(t, s.Vault.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{wholeFile(member, 7)}}))
	if got := run("described otherwise", c, [2]core.CopyResult{ok, ok}, ok, keep.NZBThere, true, "a whole"); got.Proof == nil {
		t.Fatal("no proof")
	} else {
		check(t, s.Store.WriteNZBCheck(ctx, second, n.set, got, 1))
	}
	bigger := wholeFile(member, 7)
	bigger.Size = 2 << 30
	check(t, s.Vault.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{bigger}}))
	must(s.Store.RecordChanged(ctx, key))
	other := nextCheck(t, s, n.set)
	for name, answer := range map[string]struct {
		says core.CopyResult
		want keep.NZBAnswer
	}{"no proof": {denied, keep.NZBUnsure}, "missing": {missing, keep.NZBGone}, "there": {ok, keep.NZBThere}} {
		got := run("another size, "+name, other, [2]core.CopyResult{ok, answer.says}, ok, answer.want, true, append([]string{"a whole"}, map[bool][]string{true: few[2:]}[answer.want == keep.NZBGone]...)...)
		if got.Proof == nil || got.Proof.FileSize != bigger.Size {
			t.Fatalf("another size, %s: proof %+v", name, got.Proof)
		}
		if answer.want == keep.NZBThere {
			check(t, s.Store.WriteNZBCheck(ctx, other, n.set, got, 1))
		}
	}
	if n.learned != 0 {
		t.Error("the files of the NZB were read again")
	}
	page := must(s.Store.Page(ctx, 0, 100, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: n.set}}))
	if page.Counts[keep.State{Kind: keep.Ready}] != 8 {
		t.Fatal(page.Counts)
	}

	// The layout names another file: it is read again before that counts.
	exec := func(query string, args ...any) { must(db.(*sql.DB).ExecContext(ctx, query, args...)) }
	forget := func() {
		exec(`UPDATE keep_bindings SET file_path='other.mkv' WHERE hold_id=?`, c.Hold)
		check(t, s.Vault.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{wholeFile("gone.mkv", 0)}}))
		exec(`UPDATE keep_bindings SET file_path=? WHERE hold_id=?`, member, c.Hold)
	}
	forget()
	n.uploads = map[string]upload{string(key): {}}
	run("learned again", c, [2]core.CopyResult{ok, ok}, ok, keep.NZBThere, true, "a whole")
	if n.learned != 1 || n.named != member {
		t.Fatal(n.learned, n.named)
	}
	// Reading it hears of a job that comes to choose a copy, and gives way to it.
	forget()
	layout := s.Usenet.Layout
	heard := false
	s.Usenet.Layout = func(_ context.Context, _ *vault.Record, _ core.Release, _ string, yield func() bool) (*vault.Layout, string, error) {
		s.Usenet.Turn.wants.Add(1)
		heard = yield()
		return nil, "", core.ErrPlaybackFirst
	}
	run("a job waits", c, [2]core.CopyResult{ok, ok}, ok, 0, false)
	s.Usenet.Turn.wants.Add(-1)
	s.Usenet.Layout = layout
	if !heard {
		t.Error("the reading does not hear of a waiting job")
	}
	// What does not name the file is not stored, and is no word against the post.
	for name, up := range map[string]upload{"cannot be learned": {layout: keep.NZBIncomplete}, "learned without it": {files: "another.mkv"}} {
		forget()
		n.uploads = map[string]upload{string(key): up}
		run(name, c, [2]core.CopyResult{ok, ok}, missing, keep.NZBUnread, true)
		if rec := must(s.Vault.Get(ctx, key)); rec.Layout.Members[0].Name != "gone.mkv" {
			t.Errorf("%s: stored %+v", name, rec.Layout.Members)
		}
	}

	must(db.(*sql.DB).ExecContext(ctx, `UPDATE vault_releases SET crc=crc+1 WHERE key=?`, key))
	run("the record cannot be read", c, [2]core.CopyResult{ok, ok}, ok, keep.NZBUnread, true)
}
