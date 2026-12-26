package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// blocks are what a person blocked: the content for a title, or for all under title 0,
// and when. The zero time is that of a block from before it was written down.
type blocks map[string]time.Time

func blockOf(title core.RatingKey, content string) string { return fmt.Sprint(title, " ", content) }

func (b blocks) env() RepairEnv {
	refused := func(key core.RatingKey, r core.Release, chosen time.Time) bool {
		content := r.TorrentInfoHash()
		if r.ContentID != "" {
			content = r.ContentID
		}
		for _, k := range []string{blockOf(key, content), blockOf(0, content)} {
			if at, ok := b[k]; ok && (chosen.IsZero() || at.After(chosen)) {
				return true
			}
		}
		return false
	}
	return RepairEnv{Refused: refused, Bars: func(key core.RatingKey, r core.Release) bool { return refused(key, r, time.Time{}) }}
}

// compared has the leader compare all that is kept with the blocks.
func compared(t *testing.T, s *Store, env RepairEnv) {
	t.Helper()
	s.SetRepairs(env)
	for after, more := int64(0), true; more; {
		var err error
		if after, more, err = s.CompareRefused(t.Context(), after); err != nil {
			t.Fatal(err)
		}
	}
}

// A blocked copy is none from then on, whatever its account says, and the title gets
// another; nothing else is said of the release. When the block goes it is Ready at once,
// with the copy it had.
func TestRefusedCopy(t *testing.T) {
	w, m := newListWorld(t)
	t.Cleanup(m.Attach(w.s, nil, nil))
	ctx := t.Context()
	var hashes []string
	for n := 1; n <= 3; n++ {
		_, h := w.readyFilm(n, "p", "a")
		hashes = append(hashes, h.ContentKey)
	}
	w.follow(m)
	b := blocks{blockOf(core.MovieKey(1), hashes[0]): w.clock.db}
	was := must(w.s.Bindings(ctx, 1))[0]
	compared(t, w.s, b.env())
	wantLosses(t, w.s, "blocked", "1 refused due")
	w.follow(m)
	w.agrees("blocked", m)
	w.exact("blocked")
	if l := w.shown(1); l.State.String() != "not-held/refused" || l.Loss == nil || l.Loss.Cause != lossRefused || l.Loss.Times != 0 || l.Warning != "" {
		t.Fatalf("shows %s, %+v, warns of %q", l.State, l.Loss, l.Warning)
	}
	if !must(w.s.HasNoCopy(ctx, 1, core.MovieKey(1))) || w.s.replaceable(ctx, 1, core.MovieKey(1)) == nil {
		t.Error("the refused copy counts as one")
	}
	// No reading ends it, nor does the account losing the copy open another.
	w.outageReading("3+", hashes)
	compared(t, w.s, b.env())
	wantLosses(t, w.s, "read", "1 refused due")
	if got := w.repairs(b.env()); len(got) != 0 {
		t.Fatalf("puts back %v", got)
	}
	wantLosses(t, w.s, "its turn", "1 refused work")
	j := atWork(t, w.s, 1)
	if _, repairs := j.Repairs(); j.Kind != JobPutBack || repairs || !must(w.s.RepairClaimed(ctx, j, false)) {
		t.Fatalf("job %+v", j)
	}
	if p := must(w.s.LostRelease(ctx, 1)); p.Content != "" {
		t.Errorf("its search tries %+v first", p)
	}
	if until := must(w.s.deadUntil(ctx, "a", hashes[0], w.clock.db)); !until.IsZero() {
		t.Error("the torrent is left out on the account")
	}
	if l := w.shown(1); l.State.String() != "not-held/looking" && l.State.String() != "not-held/looking-another" {
		t.Errorf("shows %s", l.State)
	}
	if n := w.said(EventRepairAnother); n != 1 {
		t.Errorf("told %d times", n)
	}
	if row := w.shown(2); row.State.Kind != Ready {
		t.Errorf("another film shows %s", row.State)
	}
	clear(b)
	compared(t, w.s, b.env())
	wantLosses(t, w.s, "lifted", "1 refused ended:refusal-lifted")
	now := must(w.s.Bindings(ctx, 1))[0]
	if row := w.shown(1); row.State.Kind != Ready || now.HoldID != was.HoldID || now.Revision != was.Revision || now.BoundBy != was.BoundBy {
		t.Errorf("shows %s with %+v, had %+v", row.State, now, was)
	}
	w.follow(m)
	w.agrees("lifted", m)
	w.exact("lifted")
	if j := w.shown(1).Active; j != nil {
		t.Errorf("its search goes on: %+v", j)
	}
	if w.said(EventRefused) != 1 || w.said(EventRefusalLifted) != 1 {
		t.Errorf("told %d and %d times", w.said(EventRefused), w.said(EventRefusalLifted))
	}
	var rows int
	check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_routes WHERE status='present'`).Scan(&rows))
	if rows != 3 {
		t.Errorf("%d copies are left", rows)
	}
}

// It ends too when the title gets another copy, and the block does not matter to that one.
func TestRefusedUntilAnother(t *testing.T) {
	w, hashes := lossWorld(t, 1)
	b := blocks{blockOf(core.MovieKey(1), hashes[0]): w.clock.db}
	compared(t, w.s, b.env())
	w.repairs(b.env())
	w.elsewhere(must(w.s.Get(t.Context(), 1)))
	w.ended(1, JobDone, "")
	w.repairs(b.env())
	compared(t, w.s, b.env())
	wantLosses(t, w.s, "another", "1 refused ended:back")
}

// What a refused title says is never Ready, and never that its copy is gone from the
// account.
func TestStateOfRefused(t *testing.T) {
	for _, status := range []RouteStatus{RoutePresent, RouteCached, RoutePending, RouteFailed, RouteGone} {
		for _, job := range jobOutcomes {
			for repair := RepairNone; repair <= RepairAnother; repair++ {
				in := Input{Bound: true, Refused: true, Payload: true, Job: job, Repair: repair, Losses: RepeatedLosses - 1, Routes: []FileRoute{{Status: status, Covers: true}}}
				got := StateOf(in)
				if got.Kind == Ready || got.Need == NeedGoneFromAccount || got.Need == NeedFailedOnAccount || got.Need == NeedRemovedRepeatedly {
					t.Errorf("%s, %s, %d: %s", status, jobName(job), repair, got)
				}
				if job != JobNone {
					continue
				}
				want := map[Repair]Detail{RepairQueued: Waiting, RepairAddsOff: AddsOff, RepairAnother: LookingAnother}[repair]
				if want == NoDetail {
					want = Refused
				}
				if got != (State{Kind: NotHeld, Detail: want}) {
					t.Errorf("%s, repair %d: %s", status, repair, got)
				}
				in.Rests = true
				if got := StateOf(in); got.Detail != LeftList {
					t.Errorf("%s, nobody wants it: %s", status, got)
				}
			}
		}
	}
}

// Why nothing is begun for a refused title is said as it is.
func TestRefusedAndNothingBegun(t *testing.T) {
	w, hashes := lossWorld(t, 1)
	b := blocks{blockOf(core.MovieKey(1), hashes[0]): w.clock.db}
	env := b.env()
	compared(t, w.s, env)
	env.TakesAdds = func(string) bool { return false }
	w.repairs(env)
	if row := w.shown(1); row.State.String() != "not-held/adds-off" || row.Loss.Waits != lossAddsOff {
		t.Errorf("no account takes adds: %s, %+v", row.State, row.Loss)
	}
	must(w.db.ExecContext(t.Context(), `UPDATE keep_losses SET why=?`, lossAutoOff))
	if row := w.shown(1); row.State.String() != "not-held/refused" || row.Warning != "" {
		t.Errorf("its show does nothing by itself: %s, warns of %q", row.State, row.Warning)
	}
}

// The later word of a person counts. A copy that a person picked is refused by a block from
// after that, not by one from before nor by one that has no time. What Ether chose, or an
// import brought, monitored or not, is refused by each.
func TestRefusedAndChosen(t *testing.T) {
	for _, how := range []string{"ether", "pick", "a pick from before", "import", "import of what is not monitored"} {
		for _, when := range []string{"before", "no time", "after"} {
			w, _ := newListWorld(t)
			ctx := t.Context()
			w.account("p", "cred", "a")
			chosen := w.clock.db
			w.clock.t = chosen
			var hash string
			by := BoundByMatch
			switch how {
			case "import", "import of what is not monitored":
				k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, owner))
				must(w.bindFound(w.foundTorrent(1, k.TitleKey), k.ID))
				hash = hashOf(1)
				if how != "import" { // as bindFound has it
					must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET bound_by='pick'`))
					by = BoundByPick
				}
			case "ether":
				_, h := w.readyFilm(1, "p", "a")
				hash = h.ContentKey
			default:
				_, h := w.pickedFilm(1, "p", "a")
				hash, by = h.ContentKey, BoundByPick
			}
			if how == "a pick from before" {
				must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET chosen_hold=-1,chosen_at=0`))
			}
			at := map[string]time.Time{"before": chosen.Add(-time.Hour), "after": chosen.Add(time.Hour)}[when]
			compared(t, w.s, blocks{blockOf(core.MovieKey(1), hash): at}.env())
			want := ""
			if how == "ether" || strings.HasPrefix(how, "import") || when == "after" {
				want = "1 refused due"
			}
			if got := losses(t, w.s); got != want {
				t.Errorf("%s, the block %s: %q, want %q", how, when, got, want)
			}
			compared(t, w.s, blocks{}.env())
			if got := must(w.s.Bindings(ctx, 1))[0].BoundBy; got != by {
				t.Errorf("%s: it is by %s now", how, got)
			}
		}
	}
}

// A copy keeps the time it was chosen at while it is put back or bound again, and another
// copy that Ether chooses has none.
func TestWhenItWasChosen(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	w.clock.t = w.clock.db
	k, h := w.pickedFilm(1, "p", "a")
	at := func(name string, want time.Time) {
		t.Helper()
		var hold, chosen int64
		check(t, w.db.QueryRowContext(ctx, `SELECT chosen_hold,chosen_at FROM keep_bindings WHERE keep_id=?`, k.ID).Scan(&hold, &chosen))
		if chosen != ms(want) || (hold != 0) == want.IsZero() {
			t.Errorf("%s: chosen at %v of %d, want %v", name, fromMS(chosen), hold, want)
		}
	}
	first := w.clock.t
	at("picked", first)
	w.clock.t = first.Add(time.Hour)
	w.bind(k, h, true)
	at("bound again", first)
	other := must(w.s.PutHold(ctx, Hold{ReleaseID: "o", Protocol: core.ProtocolTorrent, ContentKey: hashOf(9), Name: "Other"}))
	w.bind(k, other, false)
	at("another", time.Time{})
	w.bind(k, h, true)
	at("the first again, by itself", time.Time{})
}

// A person refuses the copy that they picked: the title takes another. Lifted, the pick is
// what it was. Any other pick stays with its release.
func TestRefusedPick(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	w.clock.t = w.clock.db
	_, h := w.pickedFilm(1, "p", "a")
	w.pickedFilm(2, "p", "a")
	b := blocks{blockOf(core.MovieKey(1), h.ContentKey): w.clock.db.Add(time.Minute)}
	compared(t, w.s, b.env())
	w.repairs(b.env())
	wantLosses(t, w.s, "blocked", "1 refused work")
	if _, repairs := atWork(t, w.s, 1).Repairs(); repairs {
		t.Fatal("it is put back")
	}
	clear(b)
	compared(t, w.s, b.env())
	got := must(w.s.Bindings(ctx, 1))[0]
	if row := w.shown(1); row.State.Kind != Ready || got.BoundBy != BoundByPick || got.HoldID != h.ID {
		t.Errorf("shows %s, bound by %s to %d", row.State, got.BoundBy, got.HoldID)
	}
}

// A strict pin whose release is blocked for the title chooses nothing while the block
// stands, and does again after it. One that counts keeps the title to its release.
func TestRefusedAndPinned(t *testing.T) {
	w, hashes := lossWorld(t, 1)
	ctx, key := t.Context(), core.MovieKey(1)
	must(w.db.ExecContext(ctx, `INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'rel1',?,1)`, key, `{"id":"rel1","protocol":"torrent","infoHash":"`+hashes[0]+`"}`))
	if row := w.shown(1); row.State.Kind != Ready {
		t.Fatalf("pinned: %s", row.State)
	}
	b := blocks{blockOf(key, hashes[0]): w.clock.db}
	env, blocked := b.env(), true
	env.PinBlocked = func(core.RatingKey) bool { return blocked }
	compared(t, w.s, env)
	w.repairs(env)
	wantLosses(t, w.s, "blocked", "1 refused work")
	w.elsewhere(must(w.s.Get(ctx, 1)))
	if pinned := must(w.s.strictPin(ctx, key)); pinned || w.shown(1).Pin != PinNone {
		t.Error("the blocked pin counts")
	}
	w.ended(1, JobDone, "")
	blocked = false
	if pinned := must(w.s.strictPin(ctx, key)); !pinned || w.shown(1).Pin == PinNone {
		t.Error("the pin does not count again")
	}
	if row := w.shown(1); row.State.Kind == Ready {
		t.Error("a copy that is not the pinned one is Ready")
	}
}

// One episode of a pack is bad: its season gets that one another, and the others stay
// Ready with the pack.
func TestRefusedEpisodeOfAPack(t *testing.T) {
	h := newHousehold(t)
	ctx := t.Context()
	k := h.keep(1, 3)
	h.work()
	first := h.sent[0]
	var content string
	for c, name := range h.names {
		if name == first {
			content = c
		}
	}
	h.clock.db = h.clock.db.Add(30 * 24 * time.Hour)
	h.clock.t = h.clock.db
	bad := h.of(1, 1, 2)
	b := blocks{blockOf(bad.TitleKey, content): h.clock.db}
	compared(t, h.s, b.env())
	wantLosses(t, h.s, "blocked", fmt.Sprint(bad.ID, " refused due"))
	p := must(h.s.showProgress(ctx, k.ID, h.inUse()))
	if s := p.seasons[1]; s.Held != 2 || s.Wanted != 3 || p.lost {
		t.Errorf("the season has %d of %d, lost %v", s.Held, s.Wanted, p.lost)
	}
	repairs(t, h.s, h.db)
	wantLosses(t, h.s, "its season", fmt.Sprint(bad.ID, " refused another"))
	h.files = func(release string, e core.ListedEpisode) bool { return release == "q" || e.Key != bad.TitleKey }
	h.offers = func(core.ListedEpisode) string { return "q:2*" }
	sent := len(h.sent)
	h.work()
	repairs(t, h.s, h.db)
	if got := h.sent[sent:]; !slices.Equal(got, []string{"q"}) {
		t.Fatalf("sent %v, waits for %q", got, h.waits(1, 1))
	}
	if got := losses(t, h.s); !strings.Contains(got, "ended:") || strings.Contains(got, "due") {
		t.Error(got)
	}
	for e := 1; e <= 3; e++ {
		hold := must(h.s.Hold(ctx, must(h.s.Bindings(ctx, h.of(1, 1, e).ID))[0].HoldID))
		if (hold.ContentKey == content) != (e != 2) {
			t.Errorf("episode %d has %s", e, h.names[hold.ContentKey])
		}
	}
	if p := must(h.s.showProgress(ctx, k.ID, h.inUse())); p.seasons[1].Held != 3 {
		t.Errorf("the season has %d", p.seasons[1].Held)
	}
}

// The search for a pack was begun for the episode whose copy is blocked, and ends with the
// block. That says nothing of the pack nor of the season: the others that miss it get it at
// once, whether its add was sent by then or not.
func TestLiftedWhileASeasonIsAtWork(t *testing.T) {
	for _, sent := range []bool{false, true} {
		h := newHousehold(t)
		ctx := t.Context()
		h.offers = func(e core.ListedEpisode) string { return map[bool]string{true: "one:1"}[e.Episode == 1] }
		h.files = func(release string, e core.ListedEpisode) bool { return release != "one" || e.Episode == 1 }
		h.keep(1, 3)
		h.work()
		if h.missing() != 2 {
			t.Fatal(h.has())
		}
		bad := h.of(1, 1, 1)
		var content string
		for c, name := range h.names {
			if name == "one" {
				content = c
			}
		}
		h.clock.db = h.clock.db.Add(30 * 24 * time.Hour)
		h.clock.t = h.clock.db
		b := blocks{blockOf(bad.TitleKey, content): h.clock.db}
		h.offers = func(core.ListedEpisode) string { return "p:2*" }
		compared(t, h.s, b.env())
		repairs(t, h.s, h.db)
		lead := func() (j Job) {
			for turned(h.seasons.Next(ctx)) {
			}
			for _, j := range must(h.s.DueJobs(ctx, 9)) {
				if j.Kind == JobSeason {
					return j
				}
			}
			t.Fatalf("no search for a pack: %s", h.waits(1, 1))
			return j
		}
		j := lead()
		if j.KeepID != bad.ID {
			t.Fatalf("it is for %d", j.KeepID)
		}
		if sent {
			j.Adds++
			j = must(h.s.UpdateJob(ctx, j))
		}
		delete(b, blockOf(bad.TitleKey, content))
		compared(t, h.s, b.env())
		if j = must(h.s.Job(ctx, j.ID)); j.Status != JobCancelled {
			t.Fatalf("it is %s", j.Status)
		}
		if err := validateJob(j, h.clock.db, j.Adds); err != nil { // its add may still have to be settled
			t.Error(err)
		}
		check(t, h.s.AskShow(ctx, bad.ID))
		h.work()
		if st := must(h.s.readSeason(ctx, seasonKey{core.ShowKey(1), 1})); countOf(st.counts, "").Misses != 0 || h.missing() != 0 || h.has() != "auto one 1, auto p 2" {
			t.Errorf("sent %v: %d misses, they have %s, wait for %q", sent, countOf(st.counts, "").Misses, h.has(), st.waits)
		}
		b[blockOf(bad.TitleKey, content)] = h.clock.db // blocked again: it is not put off
		compared(t, h.s, b.env())
		if off := must(h.s.putOff(ctx, []int64{bad.ID}, h.clock.db)); len(off) != 0 {
			t.Errorf("sent %v: put off until %v", sent, off)
		}
	}
}

// Two rows of a title that have one copy lose it in one turn.
func TestRefusedVersions(t *testing.T) {
	w, _ := newListWorld(t)
	ctx, key := t.Context(), core.MovieKey(1)
	w.account("p", "cred", "a")
	first, h := w.readyFilm(1, "p", "a")
	keptIn(t, w.s, key, threeOf)
	others := must(w.s.readIDs(ctx, `SELECT id FROM keep_titles WHERE version_of=? ORDER BY id`, first.ID))
	w.bind(must(w.s.Get(ctx, others[0])), h, true)
	b := blocks{blockOf(key, h.ContentKey): w.clock.db}
	compared(t, w.s, b.env())
	due := must(w.s.DueLosses(ctx, 9))
	if len(due) != 1 {
		t.Fatalf("%d turns", len(due))
	}
	w.repairs(b.env())
	wantLosses(t, w.s, "blocked", fmt.Sprintf("%d refused work, %d refused work", first.ID, others[0]))
}

// 200 copies that blocks from before cover: each gets one search for another release, in
// their order and whoever leads. What the accounts and the sources take paces those.
func TestManyRefused(t *testing.T) {
	const films = 200
	w, hashes := lossWorld(t, films)
	ctx := t.Context()
	b := blocks{}
	for i, hash := range hashes {
		b[blockOf(core.MovieKey(int64(i+1)), hash)] = time.Time{}
	}
	compared(t, w.s, b.env())
	var begun []int64
	for round, want := range []int{films, 0} {
		w.restart()
		compared(t, w.s, b.env())
		before := len(begun)
		w.repairs(b.env())
		begun = must(w.s.readIDs(ctx, `SELECT keep_id FROM keep_jobs ORDER BY id`))
		if n := len(begun) - before; n != want {
			t.Fatalf("round %d: %d began, want %d", round+1, n, want)
		}
	}
	for i, id := range begun {
		if id != int64(i+1) {
			t.Fatalf("in the order %v", begun)
		}
	}
	page := must(w.s.Page(ctx, 0, films, w.evidence()))
	if n := page.Counts[State{Kind: NotHeld, Detail: LookingAnother}] + page.Counts[State{Kind: NotHeld, Detail: Looking}]; n != films || page.Counts[State{Kind: Ready}] != 0 {
		t.Errorf("%v", page.Counts)
	}
	if n := w.said(EventRefused); n != films {
		t.Errorf("told %d times", n)
	}
}

// Another leader goes on wherever the one before stopped, and nothing is there twice.
func TestRefusedAndNewLeader(t *testing.T) {
	w, hashes := lossWorld(t, 2)
	b := blocks{blockOf(0, hashes[0]): w.clock.db, blockOf(0, hashes[1]): w.clock.db}
	first := blocks{blockOf(0, hashes[0]): w.clock.db} // it stopped after that one
	compared(t, w.s, first.env())
	w.restart()
	compared(t, w.s, b.env())
	wantLosses(t, w.s, "compared", "1 refused due, 2 refused due")
	w.repairs(b.env())
	w.restart()
	compared(t, w.s, b.env())
	w.repairs(b.env())
	wantLosses(t, w.s, "begun", "1 refused work, 2 refused work")
	if n := w.said(EventRefused); n != 2 {
		t.Errorf("told %d times", n)
	}
}

// A server that does not know the cause sees that the account has the copy. What it writes
// makes the title no Ready one, and what it ended begins anew.
func TestRefusedBesideAnOlderServer(t *testing.T) {
	w, hashes := lossWorld(t, 1)
	ctx := t.Context()
	b := blocks{blockOf(0, hashes[0]): w.clock.db}
	compared(t, w.s, b.env())
	must(w.db.ExecContext(ctx, `UPDATE keep_losses SET due=0,why='back'`))
	if row := w.shown(1); row.State.String() != "not-held/refused" || row.Loss.Waits != "" {
		t.Errorf("shows %s, waits for %q", row.State, row.Loss.Waits)
	}
	w.repairs(b.env())
	wantLosses(t, w.s, "its turn", "1 refused work")
	must(w.db.ExecContext(ctx, `UPDATE keep_losses SET due=NULL,why='back',ended=1`))
	compared(t, w.s, b.env())
	if got := losses(t, w.s); !strings.HasPrefix(got, "1 refused ended:back, 1 refused ") {
		t.Error(got)
	}
	// Without the columns nothing is compared.
	must(w.db.ExecContext(ctx, `DELETE FROM keep_losses`))
	must(w.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE component='keep' AND version=?`, refusedStep))
	appliedSteps.Clear()
	t.Cleanup(appliedSteps.Clear)
	compared(t, w.s, b.env())
	wantLosses(t, w.s, "not there yet", "")
}

// The copy went first and is refused then: that takes the place of the other loss, and what
// the account says counts again when the block goes.
func TestRefusedAfterItWent(t *testing.T) {
	for _, back := range []bool{false, true} {
		w, hashes := lossWorld(t, 5)
		for range 2 {
			w.outageReading("1- 4+", hashes)
		}
		b := blocks{blockOf(0, hashes[0]): w.clock.db}
		if got := w.repairs(RepairEnv{}); len(got) != 1 {
			t.Fatalf("puts back %v", got)
		}
		compared(t, w.s, b.env())
		// What put it back gives way to what gets another.
		w.repairs(b.env())
		wantLosses(t, w.s, "blocked", "1 gone ended:refused, 1 refused work")
		if _, repairs := atWork(t, w.s, 1).Repairs(); repairs {
			t.Error("it is put back")
		}
		if back {
			w.outageReading("5+", hashes)
		}
		clear(b)
		compared(t, w.s, b.env())
		if row := w.shown(1); back != (row.State.Kind == Ready) {
			t.Errorf("back %v: %s, %s", back, row.State, losses(t, w.s))
		}
		if n := strings.Count(losses(t, w.s), "gone due"); n != map[bool]int{false: 1}[back] {
			t.Errorf("back %v: %s", back, losses(t, w.s))
		}
	}
}

// A copy that is blocked while its title gets another already changes nothing of that.
func TestRefusedWhileItGoesOn(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	for range 2 {
		w.outageReading("1! 4+", hashes)
	}
	w.repairs(RepairEnv{})
	j := atWork(t, w.s, 1)
	b := blocks{blockOf(0, hashes[0]): w.clock.db}
	compared(t, w.s, b.env())
	w.repairs(b.env())
	if now := atWork(t, w.s, 1); now.ID != j.ID || !must(w.s.RepairClaimed(t.Context(), now, false)) {
		t.Errorf("job %+v, had %d", now, j.ID)
	}
}

// A block that is lifted takes its job along, one that waits or one that found nothing, and
// the next block begins anew.
func TestRefusedAgain(t *testing.T) {
	for _, failed := range []bool{false, true} {
		w, hashes := lossWorld(t, 1)
		b, none := blocks{blockOf(0, hashes[0]): w.clock.db}, blocks{}
		compared(t, w.s, b.env())
		w.repairs(b.env())
		first := atWork(t, w.s, 1)
		if failed {
			w.ended(1, JobFailed, "")
			if row := w.shown(1); row.Warning == "" {
				t.Fatal("no warning of it")
			}
		}
		compared(t, w.s, none.env())
		if row := w.shown(1); row.State.Kind != Ready || row.Active != nil || row.Warning != "" {
			t.Errorf("failed %v, lifted: %s with %+v, warns of %q", failed, row.State, row.Active, row.Warning)
		}
		w.clock.db = w.clock.db.Add(time.Minute)
		compared(t, w.s, b.env())
		w.repairs(b.env())
		j := atWork(t, w.s, 1)
		if j.ID == first.ID || !must(w.s.RepairClaimed(t.Context(), j, false)) {
			t.Errorf("failed %v: job %+v, had %d; %s", failed, j, first.ID, losses(t, w.s))
		}
	}
}

// A copy that was gone when it was blocked is there again, and then it is let in: the title
// keeps it, and the job that began for the one that was gone ends too.
func TestLostRefusedAndThereAgain(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	for range 2 {
		w.outageReading("1- 4+", hashes)
	}
	wantLosses(t, w.s, "gone", "1 gone due")
	w.repairs(RepairEnv{})
	atWork(t, w.s, 1)
	w.clock.db = w.clock.db.Add(time.Minute)
	b := blocks{blockOf(0, hashes[0]): w.clock.db}
	compared(t, w.s, b.env())
	atWork(t, w.s, 1)
	w.clock.db = w.clock.db.Add(time.Minute)
	w.outageReading("5+", hashes)
	clear(b)
	compared(t, w.s, b.env())
	if row := w.shown(1); row.State.Kind != Ready || row.Active != nil {
		t.Errorf("%s with %+v; %s", row.State, row.Active, losses(t, w.s))
	}
}

// The account loses the refused copy, and then it is let in: the title still misses one,
// so what looks for another goes on.
func TestLiftedAndLost(t *testing.T) {
	w, hashes := lossWorld(t, 5)
	b := blocks{blockOf(0, hashes[0]): w.clock.db}
	compared(t, w.s, b.env())
	w.repairs(b.env())
	j := atWork(t, w.s, 1)
	for range 2 {
		w.outageReading("1! 4+", hashes)
	}
	clear(b)
	compared(t, w.s, b.env())
	if got := losses(t, w.s); !strings.Contains(got, "1 failed due") {
		t.Fatal(got)
	}
	if now := atWork(t, w.s, 1); now.ID != j.ID || !must(w.s.permitted(t.Context(), now)) {
		t.Errorf("job %+v, had %d", now, j.ID)
	}
}

// Whatever binds a title asks whether a person refuses the copy. The one it has can be
// bound again once it was chosen after the block, and is refused no more then.
func TestRefusedAtTheMomentOfBinding(t *testing.T) {
	w, hashes := lossWorld(t, 1)
	ctx := t.Context()
	h, k := must(w.s.Hold(ctx, 1)), must(w.s.Get(ctx, 1))
	b := blocks{blockOf(0, hashes[0]): w.clock.db}
	compared(t, w.s, b.env())
	bind := func(h Hold, by BoundBy) error {
		now := must(w.s.Bindings(ctx, 1))[0]
		var chosen time.Time
		if by == BoundByPick {
			chosen = w.clock.db
		}
		return w.s.Bind(ctx, Binding{KeepID: k.ID, TitleKey: k.TitleKey, HoldID: h.ID, KeepRevision: must(w.s.Get(ctx, 1)).Revision, Revision: now.Revision, FilePath: now.FilePath, FileSize: now.FileSize, BoundBy: by, ChosenAt: chosen})
	}
	if err := bind(h, BoundByMatch); !errors.Is(err, ErrStale) {
		t.Errorf("bound to it again: %v", err)
	}
	other := must(w.s.PutHold(ctx, Hold{ReleaseID: "o", Protocol: core.ProtocolTorrent, ContentKey: hashOf(9), Name: "Other"}))
	b[blockOf(k.TitleKey, hashOf(9))] = w.clock.db
	if err := bind(other, BoundByMatch); !errors.Is(err, ErrStale) {
		t.Errorf("bound to another that is refused too: %v", err)
	}
	wantLosses(t, w.s, "nothing was bound", "1 refused due")
	w.clock.db = w.clock.db.Add(time.Minute)
	check(t, bind(h, BoundByPick))
	wantLosses(t, w.s, "chosen since", "1 refused ended:refusal-lifted")
	compared(t, w.s, b.env())
	wantLosses(t, w.s, "compared again", "1 refused ended:refusal-lifted")
}

// A block that knows only the name of the copy keeps it from being bound again when its
// source calls it something else now, also by an import: that lifts no block.
func TestRefusedUnderItsOldName(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, owner))
	must(w.bindFound(w.foundTorrent(1, k.TitleKey), k.ID))
	was := must(w.s.Hold(ctx, 1))
	must(w.db.ExecContext(ctx, `UPDATE keep_bindings SET chosen_hold=-1,chosen_at=0`)) // Ether chose it
	at := w.clock.db
	env := RepairEnv{Refused: func(_ core.RatingKey, r core.Release, chosen time.Time) bool {
		return r.Name == was.Name && (chosen.IsZero() || at.After(chosen))
	}}
	compared(t, w.s, env)
	wantLosses(t, w.s, "blocked", "1 refused due")
	must(w.db.ExecContext(ctx, `UPDATE keep_holds SET name='Renamed' WHERE id=?`, was.ID))
	now := must(w.s.Bindings(ctx, 1))[0]
	if err := w.s.Bind(ctx, Binding{KeepID: k.ID, TitleKey: k.TitleKey, HoldID: was.ID, KeepRevision: must(w.s.Get(ctx, 1)).Revision, Revision: now.Revision, FilePath: now.FilePath, FileSize: now.FileSize, BoundBy: BoundByMatch}); !errors.Is(err, ErrStale) {
		t.Errorf("bound again: %v", err)
	}
	w.clock.db = w.clock.db.Add(time.Minute)
	w.clock.t = w.clock.db
	w.repairs(env)
	must(w.db.ExecContext(ctx, `UPDATE keep_jobs SET status='cancelled' WHERE status IN ('queued','waiting')`)) // an import waits for none
	must(w.db.ExecContext(ctx, `UPDATE keep_losses SET due=0`))
	if bound := must(w.bindFound(w.foundTorrent(1, k.TitleKey), k.ID)); len(bound) != 0 {
		t.Errorf("the import bound %v", bound)
	}
	wantLosses(t, w.s, "imported since", "1 refused due")
}

// The file of an NZB that is refused stays described for as long as the title is bound to
// it: what others need of the NZB is written anew, the block goes, and it is Ready.
func TestRefusedFileOfAnNZB(t *testing.T) {
	p := newPosts(t)
	ctx := t.Context()
	key, films := p.keep("set", "one.mkv", "two.mkv")
	b := blocks{blockOf(films[0].TitleKey, string(key)): p.clock.db}
	compared(t, p.s, b.env())
	wantLosses(t, p.s, "blocked", fmt.Sprint(films[0].ID, " refused due"))
	// It is opened again for the other film.
	check(t, p.v.SetLayout(ctx, key, vault.Layout{Container: "raw", Members: []vault.Member{postedFile("two.mkv", 1<<20)}}))
	var files []string
	check(t, p.s.tx(ctx, func(tx *sql.Tx) (err error) { files, err = p.s.NZBFiles(ctx, tx, key); return err }))
	if !slices.Equal(files, []string{"one.mkv", "two.mkv"}) {
		t.Errorf("needs %v", files)
	}
	clear(b)
	compared(t, p.s, b.env())
	for _, k := range films {
		rows, _, err := p.s.readRows(ctx, Evidence{Configured: map[string]string{UsenetProvider: "set"}}, oneBinding, k.ID, k.TitleKey)
		if check(t, err); rows[0].State.Kind != Ready {
			t.Errorf("film %d shows %s", k.ID, rows[0].State)
		}
	}
}

// Nothing is read of the blocks where nobody asks for them, and nothing is written where
// nothing is kept.
func TestNothingToCompare(t *testing.T) {
	s, _, _ := newTestStore(t)
	asked := 0
	compared(t, s, RepairEnv{Refused: func(core.RatingKey, core.Release, time.Time) bool { asked++; return true }})
	if asked != 0 {
		t.Error("asked of nothing")
	}
	if _, more, err := s.CompareRefused(context.Background(), 0); more || err != nil {
		t.Error(more, err)
	}
}

// An episode goes by the number that its copy was chosen for, whatever its key says and
// whatever else the torrent has.
func TestRefusedByTheNumberOfTheStory(t *testing.T) {
	for _, c := range []struct {
		title       core.RatingKey
		name, story string
		want        core.ReleaseTarget
	}{
		{sxe(1, 5), "Show.S01E03.1080p", "s1e3", core.ReleaseTarget{Season: 1, Episode: 3}},
		{sxe(1, 5), "Show.S01.1080p", "s1e3", core.ReleaseTarget{Season: 1, Episode: 3}},
		{sxe(1, 5), "a1b2c3", "", core.ReleaseTarget{Season: 1, Episode: 5}},
	} {
		got := keptCopy{title: c.title, protocol: core.ProtocolTorrent, content: hashOf(1), name: c.name, story: c.story}.asRelease().Target
		if got == nil || got.Season != c.want.Season || got.Episode != c.want.Episode {
			t.Errorf("%s of %s: %+v", c.name, c.story, got)
		}
	}
}

// A row says from the beginning that nobody wrote down yet when its copy was chosen, and a
// picked NZB stays picked when it turns out to be one that is held already.
func TestWhenItWasChosenStays(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, owner))
	var hold int64
	check(t, w.db.QueryRowContext(ctx, `SELECT chosen_hold FROM keep_bindings WHERE keep_id=?`, k.ID).Scan(&hold))
	if hold != -1 {
		t.Errorf("a new row says %d", hold)
	}
	known := must(w.s.PutHold(ctx, Hold{ReleaseID: "known", Protocol: UsenetProtocol, ContentKey: "nzb:" + strings.Repeat("a", 64), Name: "Film"}))
	first := must(w.s.PutHold(ctx, Hold{ReleaseID: "first", Protocol: UsenetProtocol, ContentKey: "pre:1|a|b", Name: "Film"}))
	b, at := must(w.s.Bindings(ctx, k.ID))[0], w.clock.db.Add(-time.Hour)
	b.HoldID, b.ReleaseID, b.BoundBy, b.ChosenAt, b.FilePath, b.FileSize = first.ID, "first", BoundByPick, at, "f", 1
	check(t, w.s.Bind(ctx, b))
	must(w.s.RekeyUsenet(ctx, first.ID, known.ContentKey))
	if c := must(w.s.keptCopies(ctx, `b.keep_id=?`, k.ID)); len(c) != 1 || c[0].hold != known.ID || !c[0].chosen().Equal(at) {
		t.Errorf("%+v, want hold %d chosen at %v", c, known.ID, at)
	}
}
