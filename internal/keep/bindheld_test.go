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
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// heldShow is a show whose first episode holds torrent 1, with a file proven for
// each of the others.
func heldShow(t *testing.T, episodes int) (*showWorld, []Fill) {
	w := newShowWorld(t, Policy{All: true}, episodes)
	ctx := t.Context()
	must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: w.db}))
	w.pass(50)
	key := (&readyWorld{t: t, db: w.db}).descriptor(1, 7)
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "e1", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), VaultKey: key, Name: "Show.S01", Size: 9}))
	route := Route{ProviderID: "rd-1", AccountFP: "acct", ItemID: "T1", Origin: OriginAdded, Status: RoutePresent, Selection: Selection{Paths: []string{"e1"}}, SeenAt: testEpoch}
	route.HoldID = h.ID
	check(t, w.s.PutRoute(ctx, route))
	lead := w.find(sxe(1, 1))
	check(t, w.s.Bind(ctx, Binding{KeepID: lead.ID, KeepRevision: lead.Revision, TitleKey: lead.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: BoundByAdd, FilePath: "e1"}))
	var ids []int64
	for n := 1; n <= episodes; n++ {
		ids = append(ids, w.find(sxe(1, n)).ID)
	}
	vacant := must(w.s.Vacancies(ctx, ids))
	if len(vacant) != episodes-1 {
		t.Fatalf("%d vacancies", len(vacant))
	}
	route.Origin, route.Selection = OriginMatched, Selection{All: true}
	var fills []Fill
	for _, v := range vacant {
		path := fmt.Sprint("e", v.TitleKey.Episode())
		fills = append(fills, Fill{Vacancy: v, Route: route, Binding: Binding{ReleaseID: path, FilePath: path, FileSize: 5, Story: v.About, proof: &frameProof{key: key, path: path, size: 5, crc: 7}}})
	}
	return w, fills
}

func fine() error { return nil }

// All are bound in one transaction with one word to those who listen, which
// makes nobody read everything again, and whose item it is stays as it was.
func TestBindHeld(t *testing.T) {
	w, fills := heldShow(t, BindMost+1)
	ctx := t.Context()
	var heard []string
	defer w.s.OnEvidence(func(_ context.Context, keys []string) {
		heard = append(heard, keys...)
	})()
	bound := must(w.s.BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine))
	if len(bound) != BindMost || !slices.Equal(slices.Compact(heard), []string{EvidenceShow(w.show.ID)}) {
		t.Fatalf("%d bound, heard %v", len(bound), heard)
	}
	for n := 2; n <= BindMost+1; n++ {
		b := must(w.s.Bindings(ctx, w.find(sxe(1, n)).ID))[0]
		if b.HoldID == 0 || b.FilePath != fmt.Sprint("e", n) || b.ReleaseID != b.FilePath || b.BoundBy != BoundByMatch {
			t.Fatalf("episode %d: %+v", n, b)
		}
	}
	wantSaid(t, w.s, sxe(1, 9), "kept monitor", "tied match")
	if r := must(w.s.AllRoutes(ctx, 1)); len(r) != 1 || r[0].Origin != OriginAdded || !r[0].Selection.Covers("e65") {
		t.Errorf("routes %+v", r)
	}
	if again := must(w.s.BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)); len(again) != 0 {
		t.Errorf("bound again %v", again)
	}
	if _, err := w.s.BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), append(fills, fills[0]), fine); !errors.Is(err, errTooMany) {
		t.Errorf("too many: %v", err)
	}
}

// A page binds an episode to its own torrent again, whose block was lifted, before the
// leader wrote that down: it is refused no more, as when the episode is bound by itself. One
// that gets its own copy back so is not bound to another, of which nothing is said either.
func TestBindHeldAfterABlockIsLifted(t *testing.T) {
	w, fills := heldShow(t, 3)
	ctx := t.Context()
	nameTables(t, w.db)
	page := func(fills []Fill) []int64 {
		t.Helper()
		var ids []int64
		for _, f := range fills {
			ids = append(ids, f.KeepID)
		}
		for i, vacant := 0, must(w.s.Vacancies(ctx, ids)); i < len(fills); i++ {
			v, ok := vacant[fills[i].KeepID]
			if !ok {
				t.Fatalf("%d is not vacant: %s", fills[i].KeepID, losses(t, w.s))
			}
			fills[i].Vacancy = v
		}
		return must(w.s.BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine))
	}
	two, three := fills[:1], fills[1:]
	if two[0].TitleKey != sxe(1, 2) {
		two, three = three, two
	}
	if bound := page(two); len(bound) != 1 {
		t.Fatalf("bound %v", bound)
	}
	other := must(w.s.PutHold(ctx, Hold{ReleaseID: "other", Protocol: core.ProtocolTorrent, ContentKey: hashOf(2), Name: "Other"}))
	k := must(w.s.Get(ctx, three[0].KeepID))
	check(t, w.s.Bind(ctx, Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: must(w.s.Bindings(ctx, k.ID))[0].Revision, HoldID: other.ID, ReleaseID: "other", BoundBy: BoundByMatch, FilePath: "e3", FileSize: 1}))
	b := blocks{blockOf(sxe(1, 2), hashOf(1)): w.clock.db, blockOf(sxe(1, 3), hashOf(2)): w.clock.db}
	compared(t, w.s, b.env())
	repairs(t, w.s, w.db)
	if n := strings.Count(losses(t, w.s), "refused another"); n != 2 {
		t.Fatalf("%d wait for their season: %s", n, losses(t, w.s))
	}
	must(w.db.ExecContext(ctx, `UPDATE keep_routes SET selection='{"paths":["e1","e2"]}'`))
	clear(b)
	if bound := page(three); len(bound) != 0 {
		t.Errorf("bound to another: %v", bound)
	}
	if r := must(w.s.AllRoutes(ctx, 1)); r[0].Selection.Covers("e3") {
		t.Errorf("it is said to have the file: %+v", r[0].Selection)
	}
	if bound := page(two); len(bound) != 1 {
		t.Errorf("bound %v", bound)
	}
	if got := losses(t, w.s); !strings.Contains(got, fmt.Sprint(two[0].KeepID, " refused ended:refusal-lifted")) || !strings.Contains(got, fmt.Sprint(three[0].KeepID, " refused another")) {
		t.Error(got)
	}
	compared(t, w.s, b.env())
	if b := must(w.s.Bindings(ctx, three[0].KeepID))[0]; b.HoldID != other.ID || strings.Contains(losses(t, w.s), "another") {
		t.Errorf("has %d; %s", b.HoldID, losses(t, w.s))
	}
}

// foundTorrent is torrent n as an import finds it: on account a, and nobody holds it.
func (w *readyWorld) foundTorrent(n int, titles ...core.RatingKey) ImportBinding {
	w.t.Helper()
	key := w.descriptor(n, int64(100+n))
	route := Route{ProviderID: "p", AccountFP: "a", ItemID: fmt.Sprint("item", n), Selection: Selection{All: true}, SeenAt: w.clock.db}
	b := ImportBinding{Hold: Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(n), VaultKey: key, Name: "n"}, Routes: []Route{route}, Check: fine}
	for _, title := range titles {
		b.Fills = append(b.Fills, Fill{Vacancy: Vacancy{TitleKey: title}, Route: route, Binding: Binding{FilePath: "movie", FileSize: 1024, proof: &frameProof{key: key, path: "movie", size: 1024, crc: int64(100 + n)}}})
	}
	return b
}

func (w *readyWorld) bindFound(b ImportBinding, keep int64) (bound []int64, err error) {
	w.t.Helper()
	ctx := w.t.Context()
	return bound, w.s.tx(ctx, func(tx *sql.Tx) (err error) {
		st := w.s.WithTx(tx)
		bound, err = st.bindFound(ctx, 0, b, must(st.Vacancies(ctx, []int64{keep})), nil)
		return err
	})
}

// A title with two copies can be bound if one of them can, whichever is asked for first, and by
// the name that a hold has too.
func TestImportCanBind(t *testing.T) {
	w, _ := newListWorld(t)
	ctx, title := t.Context(), core.MovieKey(1)
	must(w.s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(3), Name: "blocked"}))
	w.s.SetRepairs(RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool { return r.Name == "blocked" }})
	good, bad, held := w.foundTorrent(1, title), w.foundTorrent(2, title), w.foundTorrent(3, title)
	bad.Hold.Name = "blocked"
	for _, tc := range []struct {
		name string
		of   []ImportBinding
		want bool
	}{
		{"a good one", []ImportBinding{good}, true},
		{"a blocked one", []ImportBinding{bad}, false},
		{"held by a blocked name", []ImportBinding{held}, false},
		{"the good one first", []ImportBinding{good, bad}, true},
		{"the blocked one first", []ImportBinding{bad, good}, true},
		{"both are blocked", []ImportBinding{bad, held}, false},
	} {
		can := map[core.RatingKey]bool{}
		for _, b := range tc.of {
			check(t, w.s.canBind(ctx, b, AutoSlot, can))
		}
		if can[title] != tc.want {
			t.Errorf("%s: %t", tc.name, can[title])
		}
	}
}

// A copy that was found is watched like any other: its account has its reading, and if the
// copy is not there any more it is lost and put back.
func TestBindFoundIsWatched(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	w.account("p", "cred", "a")
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, owner))
	if bound := must(w.bindFound(w.foundTorrent(1, k.TitleKey), k.ID)); !slices.Equal(bound, []int64{k.ID}) {
		t.Fatalf("bound %v", bound)
	}
	if at, provider, fp, _, err := w.s.NextAccountRead(ctx); err != nil || at.IsZero() || provider != "p" || fp != "a" {
		t.Errorf("the next reading is of %s %s at %v, %v", provider, fp, at, err)
	}
	for range 2 {
		w.clock.db = w.clock.db.Add(accountInterval)
		check(t, w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), whole(nil)))
	}
	wantLosses(t, w.s, "removed there", "1 gone due")
	if got := w.repairs(RepairEnv{TakesAdds: func(string) bool { return true }}); !slices.Equal(got, []int64{k.ID}) {
		t.Errorf("repairs %v", got)
	}
}

// A torrent that another title lost is there again where it was found.
func TestBindFoundEndsTheLossOfOthers(t *testing.T) {
	w, _ := lossWorld(t, 1)
	k := must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(2), Profile: "4K"}, owner))
	w.lose(1)
	wantLosses(t, w.s, "removed there", "1 gone due")
	w.exec(`UPDATE keep_losses SET due=?`, ms(w.clock.db.Add(24*time.Hour))) // it is not its turn
	must(w.bindFound(w.foundTorrent(1, k.TitleKey), k.ID))
	if got := w.repairs(RepairEnv{}); len(got) != 0 {
		t.Errorf("repairs %v", got)
	}
	wantLosses(t, w.s, "found", "1 gone ended:back")
}

// What binds nobody leaves nothing behind.
func TestBindFoundBindsNobody(t *testing.T) {
	w, _ := newListWorld(t)
	k := must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, owner))
	b, ctx := w.foundTorrent(1, k.TitleKey), t.Context()
	err := w.s.tx(ctx, func(tx *sql.Tx) error {
		st := w.s.WithTx(tx)
		b.Check = func() error { // what it is written over is not as it was read
			_, err := tx.ExecContext(ctx, `UPDATE keep_bindings SET revision=revision+1`)
			return err
		}
		_, err := st.bindFound(ctx, 0, b, must(st.Vacancies(ctx, []int64{k.ID})), nil)
		return err
	})
	if !errors.Is(err, errBindsNobody) {
		t.Error(err)
	}
	if n := must(w.s.readIDs(ctx, `SELECT id FROM keep_holds UNION ALL SELECT hold_id FROM keep_routes`)); len(n) != 0 {
		t.Errorf("left %v", n)
	}
}

// It takes the content before any hold and any hold before a route, as Publish does, and
// each once: two that find the same torrent wait for each other at the content.
func TestBindFoundLocksTheContentFirst(t *testing.T) {
	w, _ := lossWorld(t, 1)
	if store.DialectOf(w.db) != store.Postgres {
		t.Skip("row lock probe")
	}
	ctx := t.Context()
	w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,why) VALUES(1,1,'a','gone',1,1,'')`)
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(2), Profile: "4K"}, owner))
	b := w.foundTorrent(1, k.TitleKey)
	for _, tc := range []struct {
		name, block string
		id          int64
		free        []string
	}{
		{"content", `SELECT pg_advisory_xact_lock(CAST(? AS BIGINT))`, store.LockHash("keep/hold/torrent/" + hashOf(1)), []string{"keep_holds", "keep_routes", "keep_losses"}},
		{"hold", `SELECT 1 FROM keep_holds WHERE id=? FOR UPDATE`, 1, []string{"keep_routes", "keep_losses"}},
		{"routes", `SELECT 1 FROM keep_routes WHERE hold_id=? FOR UPDATE`, 1, []string{"keep_losses"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blocker, done := blockedWriter(t, w.db, tc.block, tc.id, func(ctx context.Context, tx *sql.Tx) error {
				st := w.s.WithTx(tx)
				if _, err := st.bindFound(ctx, 0, b, must(st.Vacancies(ctx, []int64{k.ID})), nil); err != nil {
					return err
				}
				return errStop
			})
			for _, table := range tc.free {
				rows := 0
				check(t, w.s.WithTx(blocker).each(ctx, `SELECT 1 FROM `+table+` FOR UPDATE SKIP LOCKED`, func(*sql.Rows) error { rows++; return nil }))
				if rows != 1 {
					t.Errorf("%d rows of %s are free, want 1", rows, table)
				}
			}
			check(t, blocker.Rollback())
			if err := <-done; !errors.Is(err, errStop) {
				t.Fatal(err)
			}
		})
	}
}

var errStop = errors.New("enough")

// Of a title the show does not keep, and that is bound to the same torrent, is
// told by itself.
func TestBindHeldTellsOthers(t *testing.T) {
	w, fills := heldShow(t, 3)
	ctx := t.Context()
	lead := w.find(sxe(1, 1))
	w.person()
	w.exec(`DELETE FROM keep_reasons WHERE keep_id=? AND reason='monitor'`, lead.ID)
	var heard []string
	defer w.s.OnEvidence(func(_ context.Context, keys []string) { heard = append(heard, keys...) })()
	must(w.s.BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine))
	slices.Sort(heard)
	if !slices.Equal(slices.Compact(heard), []string{EvidenceKeep(lead.ID), EvidenceShow(w.show.ID)}) {
		t.Errorf("heard %v", heard)
	}
}

// What came between is left out, or everything is, and nothing is half done.
func TestBindHeldMeanwhile(t *testing.T) {
	job := func(j Job) func(*showWorld) {
		return func(w *showWorld) {
			j.KeepID = w.find(sxe(1, 3)).ID
			must(w.s.AddJob(w.t.Context(), j))
		}
	}
	boom := errors.New("cut")
	off := false
	for _, tc := range []struct {
		name   string
		change func(*showWorld)
		bound  int
		err    error
	}{
		{"nothing", func(*showWorld) {}, 4, nil},
		{"a job", job(Job{Kind: JobAdd}), 3, nil},
		{"a pick", job(Job{Kind: JobRetry, Reason: ReasonPicked, ResumeRelease: offered.Encode()}), 3, nil},
		{"a pick that failed", job(Job{Kind: JobRetry, Status: JobFailed, Reason: ReasonPicked, ResumeRelease: offered.Encode()}), 3, nil},
		{"a search that found nothing", job(Job{Kind: JobAdd, Status: JobFailed, Outcome: JobExhausted}), 4, nil},
		{"a copy", func(w *showWorld) { w.hold(sxe(1, 3)) }, 3, nil},
		{"another profile", func(w *showWorld) {
			k := w.find(sxe(1, 3))
			k.Profile = "4K"
			must(w.s.Update(w.t.Context(), k))
		}, 3, nil},
		{"its own off", func(w *showWorld) { w.choose(sxe(1, 3), choiceOff) }, 3, nil},
		{"its own off, and a person's", func(w *showWorld) {
			w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,0)`, w.find(sxe(1, 3)).ID, owner.Reason, owner.Source)
			w.choose(sxe(1, 3), choiceOff)
		}, 3, nil},
		{"a person's, and no more the show's", func(w *showWorld) {
			k := w.find(sxe(1, 3))
			w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,0)`, k.ID, owner.Reason, owner.Source)
			w.exec(`DELETE FROM keep_reasons WHERE keep_id=? AND reason='monitor'`, k.ID)
		}, 3, nil},
		{"the show stopped", (*showWorld).stop, 0, nil},
		{"the show does nothing by itself", func(w *showWorld) { w.change(ShowEdit{Auto: &off}) }, 0, nil},
		{"the lead let go", func(w *showWorld) { w.exec(`UPDATE keep_bindings SET hold_id=NULL WHERE title_key=?`, sxe(1, 1)) }, 0, ErrStale},
		{"the item under another provider of the account", func(w *showWorld) { w.exec(`UPDATE keep_routes SET provider_id='rd-0'`) }, 4, nil},
		{"the item was failed before it was read", func(w *showWorld) { w.exec(`UPDATE keep_routes SET status='failed'`) }, 4, nil},
		{"the item gone", func(w *showWorld) { w.exec(`UPDATE keep_routes SET status='gone'`) }, 0, ErrStale},
		{"the record rewritten", func(w *showWorld) { w.exec(`UPDATE vault_releases SET crc=8`) }, 0, ErrStale},
		{"the record dead", func(w *showWorld) { w.exec(`UPDATE vault_releases SET dead=1`) }, 0, ErrStale},
		{"cut before the commit", func(w *showWorld) {
			w.s.commit = func(tx *sql.Tx) error { _ = tx.Rollback(); return boom }
		}, 0, boom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, fills := heldShow(t, 5)
			ctx := t.Context()
			tc.change(w)
			before := snapshot(t, w.db)
			bound, err := w.s.BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)
			if len(bound) != tc.bound || !errors.Is(err, tc.err) || tc.err == nil && err != nil {
				t.Fatalf("bound %v, %v", bound, err)
			}
			if tc.bound == 0 && snapshot(t, w.db) != before {
				t.Error("something was written")
			}
			if tc.err == boom {
				w.s.commit = nil
				if again := must(w.s.BindHeld(ctx, w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)); len(again) != 4 {
					t.Errorf("then bound %v", again)
				}
			}
		})
	}
	w, fills := heldShow(t, 3)
	fills[0].Allowed = func() bool { return false }
	if bound := must(w.s.BindHeld(t.Context(), w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)); len(bound) != 1 || bound[0] == fills[0].KeepID {
		t.Errorf("one is blocked meanwhile: bound %v", bound)
	}
	w, fills = heldShow(t, 3)
	if _, err := w.s.BindHeld(t.Context(), w.show.ID, SeasonSeen{}, hashOf(1), fills, func() error { return ErrStale }); !errors.Is(err, ErrStale) {
		t.Errorf("a private torrent chosen as public: %v", err)
	}
}

// A page is bound only while the season is as it was seen.
func TestBindHeldSeasonSeen(t *testing.T) {
	w, fills := heldShow(t, 5)
	seen := SeasonSeen{1, must(w.s.readSeason(t.Context(), seasonKey{w.show.TitleKey, 1})).marks}
	must(w.s.askSeason(t.Context(), seasonKey{w.show.TitleKey, 1}, w.clock.db))
	if bound, err := w.s.BindHeld(t.Context(), w.show.ID, seen, hashOf(1), fills, fine); !errors.Is(err, ErrStale) || len(bound) != 0 {
		t.Errorf("bound %v, %v", bound, err)
	}
	seen.Marks++
	if bound := must(w.s.BindHeld(t.Context(), w.show.ID, seen, hashOf(1), fills, fine)); len(bound) != len(fills) {
		t.Errorf("bound %v", bound)
	}
}
