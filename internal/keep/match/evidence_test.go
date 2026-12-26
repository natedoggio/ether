package match

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

func TestChooseNumbering(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target *core.ReleaseTarget
		want   string
	}{
		{"absolute", &core.ReleaseTarget{Season: 18, Episode: 749, AbsoluteEpisode: 749}, "[Group] One Piece - 749 (1080p).mkv"},
		{"catalogue", nil, "[Group] One Piece - 749 (1080p).mkv"},
		{"scene", &core.ReleaseTarget{Season: 1, Episode: 750, Aliases: []core.EpisodeNumber{{Season: 18, Episode: 4}}}, "One.Piece.S18E04.1080p.WEB-DL.mkv"},
		{"cour", &core.ReleaseTarget{Season: 1, Episode: 13, Cour: 2, CourEpisode: 1}, "[SubsPlease] Eighty-Six S01 Part 2 - 01 (1080p).mkv"},
		{"daily", &core.ReleaseTarget{Season: 3, Episode: 2, AirDate: "2026-05-22"}, "Daily.Show.2026.05.22.1080p.mkv"},
		{"special", &core.ReleaseTarget{Season: 0, Episode: 5, AddonSpecialEpisode: 9, EpisodeTitle: "The Path of the Ball", ShowTitles: []string{"Haikyu!!"}}, "Haikyu!!.S00E09.The.Path.of.the.Ball.1080p.mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := core.Title{Type: core.TypeEpisode, Season: 18, Episode: 749, AbsoluteEpisode: 749}
			if tc.target != nil {
				title.Season, title.Episode, title.AbsoluteEpisode = tc.target.Season, tc.target.Episode, tc.target.AbsoluteEpisode
			}
			fs := []debrid.KeepFile{file("[Group] One Piece - 748 (1080p).mkv"), file(tc.want), file("[Group] One Piece - 750 (1080p).mkv")}
			got, _, ok := choose(&title, core.Release{Target: tc.target}, fs, false)
			if !ok || got.Path != tc.want {
				t.Fatal(got, ok)
			}
		})
	}
}

func TestPickedDetailContinuation(t *testing.T) {
	s, j := fixture(t)
	j = leaseJob(t, s, j)
	ctx := t.Context()
	j.ResumeRelease = pickOf(pack).encode()
	j.Reason = keep.ReasonPicked
	var items []debrid.KeepItem
	for n := range maxDetails + 1 {
		items = append(items, debrid.KeepItem{ID: fmt.Sprint(n), State: debrid.ObservedFinished})
	}
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "f", Items: map[string][]debrid.KeepItem{fixtureHash: items}, Files: func(ctx context.Context, _, id string) ([]debrid.KeepFile, error) {
			if err := debrid.SpendKeepRequest(ctx); err != nil {
				return nil, err
			}
			if id == fmt.Sprint(maxDetails) {
				return []debrid.KeepFile{file(member)}, nil
			}
			return []debrid.KeepFile{file("wrong.mkv")}, nil
		}}}
	}
	first := s.NewPass().Run(ctx, j)
	if first.Verdict != runner.Retry || first.ResumeRelease == "" {
		t.Fatal(first)
	}
	j.ResumeRelease = first.ResumeRelease
	second := s.NewPass().Run(ctx, j)
	if second.Verdict != runner.Matched {
		t.Fatalf("did not advance: %+v", second)
	}
	defer second.Release()
	check(t, second.Publish(ctx, s.Store, j))
	if must(s.Store.Bindings(ctx, j.KeepID))[0].BoundBy != keep.BoundByPick {
		t.Fatal("lost pick")
	}
}

func TestEarlierInventoryChanged(t *testing.T) {
	for _, change := range []string{"rotation", "new item", "pending"} {
		t.Run(change, func(t *testing.T) {
			s, j := fixture(t)
			j = leaseJob(t, s, j)
			ctx := t.Context()
			first := pack
			first.ID = "first"
			first.InfoHash = "1111111111111111111111111111111111111111"
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{first, pack}, nil
			}
			inv := debrid.KeepInventory{ProviderID: "p", CredentialFP: "cred", Fingerprint: "a", Items: map[string][]debrid.KeepItem{}, Files: func(ctx context.Context, h, id string) ([]debrid.KeepFile, error) {
				if err := debrid.SpendKeepRequest(ctx); err != nil {
					return nil, err
				}
				if h == first.InfoHash {
					return []debrid.KeepFile{file(member)}, nil
				}
				return []debrid.KeepFile{file("wrong.mkv")}, nil
			}}
			for i := range maxDetails + 1 {
				inv.Items[fixtureHash] = append(inv.Items[fixtureHash], debrid.KeepItem{ID: fmt.Sprint(i), State: debrid.ObservedFinished})
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{inv} }
			got := s.NewPass().Run(ctx, j)
			if got.Verdict != runner.Retry {
				t.Fatal(got)
			}
			j.ResumeRelease = got.ResumeRelease
			if change == "rotation" {
				inv.Fingerprint = "b"
			}
			state := debrid.ObservedFinished
			if change == "pending" {
				state = debrid.ObservedTransfer
			}
			inv.Items[first.InfoHash] = []debrid.KeepItem{{ID: "now", State: state}}
			got = s.NewPass().Run(ctx, j)
			if got.Verdict == runner.Retry && got.ResumeRelease != j.ResumeRelease {
				j.ResumeRelease = got.ResumeRelease
				got = s.NewPass().Run(ctx, j)
			}
			if got.Release != nil {
				defer got.Release()
			}
			if change == "pending" {
				if got.Verdict == runner.AwaitingAdd {
					t.Fatal("ignored pending earlier item")
				}
				return
			}
			if got.Verdict != runner.Matched {
				t.Fatal("skipped earlier candidate", got.Verdict)
			}
		})
	}
}

const packNZB = `<nzb><file subject="Signal.S01.mkv" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">aa@a</segment></segments></file></nzb>`

// There is no interrupted item at a candidate-page boundary. The prefix
// must still detect that an earlier account changed and now has a copy.
func TestRotatedEarlierPage(t *testing.T) {
	s, j := fixture(t)
	j = leaseJob(t, s, j)
	ctx := t.Context()
	rows := make([]core.Release, maxCandidates+1)
	for i := range rows {
		rows[i] = pack
		rows[i].ID = fmt.Sprint(i)
		rows[i].InfoHash = fmt.Sprintf("%040x", i+1)
	}
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
	inv := debrid.KeepInventory{ProviderID: "p", CredentialFP: "cred", Fingerprint: "old", Items: map[string][]debrid.KeepItem{}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return []debrid.KeepFile{file(member)}, nil
	}}
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{inv} }
	first := s.NewPass().Run(ctx, j)
	if first.Verdict != runner.Retry {
		t.Fatal(first)
	}
	inv.Fingerprint = "new"
	inv.Items[rows[0].InfoHash] = []debrid.KeepItem{{ID: "now", State: debrid.ObservedFinished}}
	j.ResumeRelease = first.ResumeRelease
	next := s.NewPass().Run(ctx, j)
	if next.Verdict == runner.Retry {
		j.ResumeRelease = next.ResumeRelease
		next = s.NewPass().Run(ctx, j)
	}
	if next.Verdict != runner.Matched {
		t.Fatal("rotated account skipped", next.Verdict)
	}
	next.Release()
}

func TestNoListedAccountsWaitsForAdd(t *testing.T) {
	s, j := fixture(t)
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		rows := make([]core.Release, 81)
		for i := range rows {
			rows[i] = pack
			rows[i].ID = fmt.Sprint(i)
			rows[i].InfoHash = fmt.Sprintf("%040x", i+1)
		}
		return rows, nil
	}
	r := s.NewPass().Run(t.Context(), j)
	best := Resume{Version: 1, Source: pack.IndexerID, Release: "0", Content: fmt.Sprintf("%040x", 1)}
	if r.Verdict != runner.AwaitingAdd || r.ResumeRelease != best.encode() {
		t.Fatalf("got %v with resume %q", r.Verdict, r.ResumeRelease)
	}
}

func TestBareEpisodeProof(t *testing.T) {
	for _, tc := range []struct {
		release, path string
		want          bool
	}{
		{"Signal.Complete.Series", "E02.mkv", false},
		{"Signal.S01", "Signal.S01-S02/E02.mkv", false},
		{"Signal.S01", "Signal.S01-S02\\E02.mkv", false},
		{"Signal.S02", "E02.mkv", false},
		{"Signal.Complete.Series", "Signal.S01\\E02.mkv", true},
		{"Signal.S01", "E02.mkv", true},
		{"Signal.Complete.Series", "Signal.S01E02.mkv", true},
	} {
		r := pack
		r.Name = tc.release
		_, _, ok := choose(&episode, r, []debrid.KeepFile{file(tc.path)}, false)
		if ok != tc.want {
			t.Errorf("%s / %s: got %v want %v", tc.release, tc.path, ok, tc.want)
		}
	}
}

// Whatever a pass ends with, the record that the job keeps names the torrents that are on
// an account and that a later pass may bind. An account clean-up goes by that.
func TestRecordNamesWhatWaits(t *testing.T) {
	hash := func(i int) string { return fmt.Sprintf("%040x", 0xabc000+i) }
	rows := func(n int) (out []core.Release) {
		for i := range n {
			r := pack
			r.ID, r.InfoHash = fmt.Sprint(i), hash(i)
			out = append(out, r)
		}
		return out
	}
	items := func(n int, state debrid.ObservedState) (out []debrid.KeepItem) {
		for i := range n {
			out = append(out, debrid.KeepItem{ID: fmt.Sprint(i), State: state})
		}
		return out
	}
	done, moving := debrid.ObservedFinished, debrid.ObservedTransfer
	gap := &core.KeepGapError{Until: time.Now().Add(time.Hour), Err: core.ErrSourceUnavailable}
	near := &core.KeepGapError{Until: time.Now().Add(time.Minute), Near: true, Err: core.ErrSourceUnavailable}
	waited := Resume{Version: 1, Source: "s", Release: "r", Waits: hash(7)}.encode()
	for _, tc := range []struct {
		name    string
		rows    int
		items   map[int][]debrid.KeepItem
		files   error // of every finished item; nil: another title's
		search  error
		before  string // the record of an earlier pass
		old     bool   // the first pass is from before Waits
		down    bool   // another account cannot be read
		verdict runner.Verdict
		want    []int
		seen    []int // noted beside those as not held
	}{
		{name: "nothing there", rows: 3, verdict: runner.AwaitingAdd, want: []int{0}, seen: []int{1, 2}},
		{name: "another title's", rows: 3, items: map[int][]debrid.KeepItem{1: items(1, done)}, verdict: runner.AwaitingAdd, want: []int{0}, seen: []int{1, 2}},
		{name: "somebody's download", rows: 3, items: map[int][]debrid.KeepItem{1: items(1, moving), 2: items(1, moving)}, verdict: runner.Downloading, want: []int{0, 1, 2}},
		{name: "finished, its files not listed", rows: 3, items: map[int][]debrid.KeepItem{2: items(1, done)}, files: debrid.ErrFilesIncomplete, verdict: runner.AwaitingAdd, want: []int{0, 2}},
		{name: "cannot be read", rows: 3, items: map[int][]debrid.KeepItem{1: items(1, done), 2: items(1, done)}, files: debrid.ErrListIncomplete, verdict: runner.AccountUnreadable, want: []int{1, 2}},
		{name: "half-way through its items", rows: 4, items: map[int][]debrid.KeepItem{0: items(1, moving), 1: items(maxDetails+1, done), 3: items(1, done)}, verdict: runner.Retry, want: []int{0, 1, 3}},
		{name: "half-way, by an older record", rows: 4, items: map[int][]debrid.KeepItem{0: items(1, moving), 1: items(maxDetails+1, done)}, old: true, verdict: runner.Retry, want: []int{0, 1}},
		{name: "more releases than one pass takes", rows: maxCandidates + 3, items: map[int][]debrid.KeepItem{1: items(1, moving), maxCandidates + 1: items(1, done)}, verdict: runner.Retry, want: []int{0, 1, maxCandidates + 1}},
		{name: "on one of two accounts, the other does not answer", rows: 3, items: map[int][]debrid.KeepItem{1: items(1, moving)}, down: true, verdict: runner.AccountUnreadable, want: []int{0, 1, 2}},
		{name: "a source is missing", rows: 2, items: map[int][]debrid.KeepItem{1: items(1, moving)}, search: gap, verdict: runner.Downloading, want: []int{0, 1}},
		{name: "a source is missing again", rows: 2, items: map[int][]debrid.KeepItem{1: items(1, moving)}, search: gap, before: waited, verdict: runner.Downloading, want: []int{0, 1, 7}},
		{name: "a source is missing, and the others have nothing", search: gap, before: waited, verdict: runner.AwaitingAdd, want: []int{7}},
		{name: "a source is missing, and the others have one to add", rows: 1, search: gap, before: waited, verdict: runner.AwaitingAdd, want: []int{0, 7}},
		{name: "a source is missing for a moment", rows: 2, items: map[int][]debrid.KeepItem{1: items(1, moving)}, search: near, before: waited, verdict: runner.Retry, want: []int{1, 7}},
		{name: "all sources answer again", rows: 1, before: waited, verdict: runner.AwaitingAdd, want: []int{0}},
		{name: "a source is missing, and the cursor is of another list", rows: 3, items: map[int][]debrid.KeepItem{2: items(1, moving)}, search: gap, before: Resume{Version: 1, Source: "s", Release: "r", Offset: 1, Prefix: "x", Waits: hash(7)}.encode(), verdict: runner.Retry, want: []int{0, 2, 7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := fixture(t)
			j.ResumeRelease = tc.before
			j = leaseJob(t, s, j)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return rows(tc.rows), tc.search
			}
			inv := debrid.KeepInventory{ProviderID: "p", CredentialFP: "cred", Fingerprint: "a", Items: map[string][]debrid.KeepItem{}, Files: func(ctx context.Context, _, _ string) ([]debrid.KeepFile, error) {
				if err := debrid.SpendKeepRequest(ctx); err != nil {
					return nil, err
				}
				return []debrid.KeepFile{file("wrong.mkv")}, tc.files
			}}
			for i, items := range tc.items {
				inv.Items[hash(i)] = items
			}
			all := []debrid.KeepInventory{inv}
			if tc.down {
				all = append(all, debrid.KeepInventory{ProviderID: "q", CredentialFP: "other", Fingerprint: "b", Err: core.ErrSourceUnavailable})
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return all }
			var asked, want []string
			for i := range maxCandidates + 3 {
				asked = append(asked, hash(i))
			}
			for _, i := range tc.want {
				want = append(want, hash(i))
			}
			// A pass that goes on from the record of the last one forgets none.
			for pass := range 2 {
				got := s.NewPass().Run(t.Context(), j)
				if got.Verdict != tc.verdict && got.Verdict != runner.Downloading {
					t.Fatalf("verdict %v, %v", got.Verdict, got.Err)
				}
				if got.ResumeRelease != "" {
					j.ResumeRelease = got.ResumeRelease
				}
				j.Attempts = got.Attempts
				if tc.old && pass == 0 {
					var r Resume
					check(t, json.Unmarshal([]byte(j.ResumeRelease), &r))
					r.Waits = ""
					j.ResumeRelease = r.encode()
					continue
				}
				j = must(s.Store.UpdateJob(t.Context(), j))
				named, seen, err := s.Store.WantedTorrents(t.Context(), asked)
				check(t, err)
				for _, i := range tc.seen {
					if !seen[hash(i)] {
						t.Errorf("%s was looked at: %v", hash(i), seen)
					}
				}
				for _, hash := range want {
					if !named[hash] {
						t.Errorf("%s is not named by %s", hash, j.ResumeRelease)
					}
				}
				if len(named) > len(want) {
					t.Errorf("named %v, want %v", slices.Sorted(maps.Keys(named)), want)
				}
			}
		})
	}
}

// The step that then looks for a release to add keeps those names, also when it goes on
// with another release or finds none.
func TestAddKeepsWhatWaits(t *testing.T) {
	for _, refused := range []int{0, 1, 3} { // so many of the three releases were
		t.Run(fmt.Sprint(refused), func(t *testing.T) {
			s, j := execution(t)
			for _, r := range rankedRows(refused) {
				j.Attempts = append(j.Attempts, keep.Attempt{ReleaseID: r.ID, Outcome: "refused", Content: r.InfoHash})
			}
			j = must(s.Store.UpdateJob(t.Context(), j))
			inv := s.Inventories(t.Context())[0]
			inv.Items = map[string][]debrid.KeepItem{rankedHash(2): {{ID: "item", State: debrid.ObservedFinished}}}
			inv.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return nil, debrid.ErrFilesIncomplete
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{inv} }
			s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
			}
			r := s.NewPass().Run(t.Context(), j)
			var record Resume
			if err := json.Unmarshal([]byte(r.ResumeRelease), &record); err != nil {
				t.Fatalf("%v: %q", r.Verdict, r.ResumeRelease)
			}
			content := rankedHash(refused)
			if refused == 3 {
				content = ""
			}
			if record.Waits != rankedHash(2) || record.Content != content {
				t.Errorf("%v: %q", r.Verdict, r.ResumeRelease)
			}
		})
	}
}
