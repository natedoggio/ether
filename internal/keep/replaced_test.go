package keep

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// had is how many times a title was bound to the hold, -1 if that is not known.
func (w *readyWorld) had(hold int64) (n int64) {
	w.t.Helper()
	check(w.t, w.db.QueryRowContext(w.t.Context(), `SELECT COALESCE(attached,-1) FROM keep_holds WHERE id=?`, hold).Scan(&n))
	return n
}

// Every way that a title gets a copy counts, and none that it loses one.
func TestAttachedIsCounted(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "c", "a")
	k, h := w.readyFilm(1, "p", "a")
	if n := w.had(h.ID); n != 1 {
		t.Fatalf("bound once, counted %d", n)
	}
	if w.bind(k, h, true); w.had(h.ID) != 1 {
		t.Errorf("bound to what it has: %d", w.had(h.ID))
	}
	second := must(w.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(2), Profile: "4K"}, owner))
	if w.bind(second, h, true); w.had(h.ID) != 2 {
		t.Errorf("two titles: %d", w.had(h.ID))
	}
	w.exec(`DELETE FROM keep_titles WHERE id=?`, second.ID)
	other := must(w.s.PutHold(t.Context(), Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(9), VaultKey: w.descriptor(9, 109)}))
	check(t, w.s.PutRoute(t.Context(), Route{HoldID: other.ID, ProviderID: "p", AccountFP: "a", ItemID: "item9", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	if w.had(other.ID) != 0 {
		t.Errorf("a new hold has %d", w.had(other.ID))
	}
	w.bind(k, other, true)
	w.bind(k, h, true)
	if w.had(h.ID) != 3 || w.had(other.ID) != 1 {
		t.Errorf("it came back: %d and %d", w.had(h.ID), w.had(other.ID))
	}
	if again := must(w.s.PutHold(t.Context(), Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), Name: "x"})); again.ID != h.ID || w.had(h.ID) != 3 {
		t.Errorf("written again: %d", w.had(h.ID))
	}
	// What was not counted from its beginning, or restored, is never known again.
	check(t, ForgetAttached(t.Context(), w.db))
	w.bind(k, other, true)
	w.bind(k, h, true)
	if w.had(h.ID) != -1 || w.had(other.ID) != -1 {
		t.Errorf("after a restore: %d and %d", w.had(h.ID), w.had(other.ID))
	}
}

// A version that is switched on again has the copy it had, which counts like any other.
func TestAttachedCountsAVersionThatIsOnAgain(t *testing.T) {
	w, film, h := firstOff(t)
	before := w.had(h.ID)
	keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
	if n := w.had(h.ID); before < 1 || n != before+1 {
		t.Errorf("counted %d, and %d before", n, before)
	}
}

// The database counts, not the server: a binding that is written again or gets another title does
// not count, one that has the copy again does. A copy of the database, also in the other kind of
// database, has the counts and goes on with them. A restored one knows none.
func TestAttachedInTheDatabase(t *testing.T) {
	ctx := t.Context()
	src, err := store.OpenMemory(ctx)
	check(t, err)
	defer src.Close()
	do := func(db *sql.DB, query string) {
		t.Helper()
		must(db.ExecContext(ctx, query))
	}
	count := func(db *sql.DB, what string, want int) {
		t.Helper()
		var n int
		if check(t, db.QueryRowContext(ctx, `SELECT COALESCE(attached,-1) FROM keep_holds`).Scan(&n)); n != want {
			t.Errorf("%s: %d, want %d", what, n, want)
		}
	}
	const (
		has  = `UPDATE keep_bindings SET hold_id=5 WHERE keep_id=1`
		none = `UPDATE keep_bindings SET hold_id=NULL WHERE keep_id=1`
	)
	do(src, `INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) VALUES(1,21,'HD',0,0),(2,22,'HD',0,0)`)
	do(src, `INSERT INTO keep_bindings(keep_id,title_key) VALUES(1,21),(2,22)`)
	do(src, `INSERT INTO keep_holds(id,protocol,content_key,created_at,verified_at,attached) VALUES(5,'torrent','x',0,0,0)`)
	do(src, `UPDATE keep_bindings SET hold_id=5`)
	count(src, "two at once", 2)
	do(src, has)
	do(src, `UPDATE keep_bindings SET title_key=23,hold_id=hold_id,revision=revision+1 WHERE keep_id=1`)
	count(src, "written again", 2)
	do(src, none)
	count(src, "without it", 2)
	do(src, has)
	count(src, "it came back", 3)
	for _, backup := range []bool{false, true} {
		var dump bytes.Buffer
		check(t, store.ExportLogical(ctx, src, &dump))
		dst, into, want := store.OpenTest(t), ctx, 3
		if backup {
			into, want = store.WithBackupRestore(ctx), -1
		}
		check(t, store.ImportLogical(into, dst, &dump))
		count(dst, fmt.Sprint("copied, from a backup ", backup), want)
		do(dst, none)
		do(dst, has)
		if want > 0 {
			want++
		}
		count(dst, fmt.Sprint("and bound there, from a backup ", backup), want)
	}
}

// replacedFilm is film 1, whose copy that Keep added got a better one.
func replacedFilm(t *testing.T) (w *readyWorld, c ReplacedCopy, goes ReplacedGoes) {
	t.Helper()
	w, _ = newListWorld(t)
	k, old := w.readyFilm(1, "p", "a")
	w.exec(`UPDATE keep_routes SET origin='added',claim_id='claim' WHERE hold_id=?`, old.ID)
	w.better(k, 2)
	c, ok, _ := w.s.NextReplaced(w.clock.db)
	if !ok || c.Old != old.ID || len(c.Titles) != 1 {
		t.Fatalf("handed on %+v", c)
	}
	return w, c, func(provider string) (bool, bool) { return provider == "p", true }
}

// better has an upgrade bind k to torrent n.
func (w *readyWorld) better(k Keep, n int) Hold {
	w.t.Helper()
	ctx := w.t.Context()
	h := must(w.s.PutHold(ctx, Hold{ReleaseID: "new", Protocol: core.ProtocolTorrent, ContentKey: hashOf(n), VaultKey: w.descriptor(n, int64(100+n)), Name: "New"}))
	check(w.t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "new", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
	check(w.t, w.upgradeTo(k, h))
	return h
}

func (w *readyWorld) upgradeTo(k Keep, h Hold) error {
	ctx := w.t.Context()
	return w.s.tx(ctx, func(tx *sql.Tx) error {
		st := w.s.WithTx(tx)
		former, err := st.lockChoices(ctx, k.ID, k.TitleKey)
		if err != nil {
			return err
		}
		if err := st.lockHolds(ctx, former.hold, h.ID); err != nil {
			return err
		}
		var crc int64
		if err := tx.QueryRowContext(ctx, `SELECT crc FROM vault_releases WHERE key=?`, h.VaultKey).Scan(&crc); err != nil {
			return err
		}
		return st.replaceChoice(ctx, Binding{KeepID: k.ID, TitleKey: k.TitleKey, Revision: former.revision, HoldID: h.ID, FilePath: "movie", FileSize: 1024, BoundBy: BoundByMatch, BoundAt: testEpoch,
			Better: core.KeepWhyQuality, Beside: former.revision, upgrades: true, proof: &frameProof{key: h.VaultKey, path: "movie", size: 1024, crc: crc}}, former, nil)
	})
}

func nothingElse(context.Context) error { return nil }

// A show that is stopped, or that wants the episode no more, holds its copies until it is looked
// through. Nothing is removed in that time either.
func TestTakeReplacedOfAShow(t *testing.T) {
	ctx := t.Context()
	for name, do := range map[string]func(*readyWorld, Service, Keep, Keep){
		"the show is stopped": func(w *readyWorld, svc Service, show, _ Keep) { must(svc.UnkeepShow(ctx, keeper, show.TitleKey)) },
		"another season is kept": func(w *readyWorld, svc Service, show, _ Keep) {
			must(svc.EditShow(ctx, keeper, show.ID, show.Revision, ShowEdit{Policy: &Policy{Seasons: []int{2}}}))
		},
		"the episode is left out": func(w *readyWorld, svc Service, show, k Keep) {
			must(svc.ChooseEpisode(ctx, keeper, show.TitleKey, k.TitleKey, "", false))
		},
	} {
		w, _ := newListWorld(t)
		svc := wishes(w.s)
		show := must(svc.KeepShow(ctx, keeper, core.ShowKey(9), &Policy{All: true}))
		k, old := w.readyTitle(core.EpisodeKey(9, 1, 1), 1, "p", "a")
		byShow(t, w.s, show, 1)
		if must(w.s.RemoveReason(ctx, k.ID, owner)) || !must(w.s.wanted(ctx, k.ID)) {
			t.Fatal("the show does not keep it")
		}
		w.exec(`UPDATE keep_routes SET origin='added',claim_id='claim' WHERE hold_id=?`, old.ID)
		w.better(k, 2)
		goes := func(provider string) (bool, bool) { return provider == "p", true }
		c, ok, _ := w.s.NextReplaced(w.clock.db)
		ask, why, _, none, err := w.s.AskReplaced(ctx, c, "", goes)
		if !ok || why != "" || none || err != nil {
			t.Fatal(ok, why, none, err)
		}
		do(w, svc, show, k)
		var stays *ErrReplacedStays
		if err := w.s.TakeReplaced(ctx, c, ask, "", goes, nothingElse); !errors.As(err, &stays) || stays.Waits || stays.Why != StaysNotKept && stays.Why != StaysNewGone {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Only what is known to be committed is handed on, and only to this process.
func TestReplacedIsHandedOnAfterItsCommit(t *testing.T) {
	w, _ := newListWorld(t)
	k, _ := w.readyFilm(1, "p", "a")
	h := must(w.s.PutHold(t.Context(), Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(2), VaultKey: w.descriptor(2, 102)}))
	lost := errors.New("the answer was lost")
	w.s.commit = func(tx *sql.Tx) error { return errors.Join(tx.Commit(), lost) }
	if err := w.upgradeTo(k, h); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	w.s.commit = nil
	if c, ok, at := w.s.NextReplaced(w.clock.db); ok || !at.IsZero() {
		t.Errorf("handed on without a known commit: %+v", c)
	}
	third := must(w.s.PutHold(t.Context(), Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf(3), VaultKey: w.descriptor(3, 103)}))
	check(t, w.upgradeTo(k, third))
	if c, ok, _ := w.s.AsLeader("n", 4).NextReplaced(w.clock.db); !ok || c.Old != h.ID || c.New != third.ID {
		t.Errorf("handed on %+v", c)
	}
	if _, ok, _ := w.clock.store(w.db).NextReplaced(w.clock.db); ok {
		t.Error("it is there after a restart")
	}
	w.s.ForgetReplaced()
	if _, ok, _ := w.s.NextReplaced(w.clock.db); ok {
		t.Error("another leader goes on with it")
	}
}

// What an import binds takes the place of no copy: it goes to a title without one, or that has
// lost it, and that one is not handed on. It counts for the copy that it binds.
func TestImportReplacesNothing(t *testing.T) {
	w := newReadyWorld(t)
	w.account("p", "c", "a")
	k, old := w.readyFilm(1, "p", "a")
	for _, n := range []int{2, 3} {
		bound, err := w.bindFound(w.foundTorrent(n, k.TitleKey), k.ID)
		if check(t, err); len(bound) != n-2 {
			t.Fatalf("torrent %d is bound to %v", n, bound)
		}
		if c, ok, at := w.s.NextReplaced(w.clock.db); ok || !at.IsZero() {
			t.Errorf("handed on %+v", c)
		}
		if n == 2 {
			w.lose(1)
			w.exec(`UPDATE keep_losses SET due=1,why=?`, lossAnother) // it does not come back
		}
	}
	if is := must(w.s.BoundCopy(t.Context(), k.ID, k.TitleKey)); is.Hold.ID == old.ID || w.had(is.Hold.ID) != 1 || w.had(old.ID) != 1 {
		t.Errorf("bound to %+v, counted %d and %d", is.Hold, w.had(is.Hold.ID), w.had(old.ID))
	}
}

// A service without items has nothing that could be removed, and nobody hears of it. What it has
// cached is lent: an old copy goes for a new one that an account holds, and for no other.
func TestReplacedAtAServiceWithoutItems(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name, item, why string // of the new copy, where it is; what the old one stays for
	}{
		{"cached and an item", "present", ""},
		{"only cached", "gone", StaysNewLent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, c, goes := replacedFilm(t)
			w.account("cache", "c2", "c")
			for n, hold := range map[int]int64{1: c.Old, 2: c.New} {
				w.exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,item_id,selection,origin,status,seen_at,updated_at) VALUES(?,'cache','c',?,'{"all":true}','served','present',1,1)`, hold, core.ServedItem(hashOf(n)))
			}
			w.exec(`UPDATE keep_routes SET status=? WHERE item_id='new'`, tc.item)
			ask, why, waits, none, err := w.s.AskReplaced(ctx, c, "", goes)
			if err != nil || why != tc.why || waits || none || why == "" && (ask.Old.ItemID != "item1" || ask.New.ItemID != "new") {
				t.Fatalf("%+v %q %v", ask, why, err)
			}
			if tc.why != "" {
				return
			}
			check(t, w.s.EndReplacedItem(ctx, c, ask.Old, EventOldRemoved, ""))
			c, _, _ = w.s.NextReplaced(w.clock.db)
			if ask, why, _, none, err = w.s.AskReplaced(ctx, c, "", goes); !none || why != "" || err != nil {
				t.Errorf("then it is asked about %+v %q %v", ask, why, err)
			}
		})
	}
}

// The last question takes the item from its hold, once, and refuses when anything has changed
// since the first. It writes under the leadership alone.
func TestTakeReplaced(t *testing.T) {
	ctx := t.Context()
	take := func(w *readyWorld, s *Store, c ReplacedCopy, goes ReplacedGoes, meanwhile func()) (string, error) {
		t.Helper()
		ask, why, _, none, err := w.s.AskReplaced(ctx, c, "", goes)
		if err != nil || none || why != "" || ask.Claim != "claim" || ask.Old.ItemID != "item1" || ask.New.ItemID != "new" || ask.OldHash != hashOf(1) || ask.NewHash != hashOf(2) {
			t.Fatalf("%+v, %q, %v", ask, why, err)
		}
		meanwhile()
		err = s.TakeReplaced(ctx, c, ask, "", goes, nothingElse)
		var status string
		check(t, w.db.QueryRowContext(ctx, `SELECT status FROM keep_routes WHERE item_id='item1'`).Scan(&status))
		return status, err
	}
	w, c, goes := replacedFilm(t)
	if status, err := take(w, w.s, c, goes, func() {}); err != nil || status != "gone" {
		t.Errorf("taken: %s, %v", status, err)
	}
	// Whoever is asked again, because the delete did not leave, still finds it.
	w.s.ReplacedLater(c, Route{}, StaysBusy, w.clock.db.Add(time.Minute))
	c, _, _ = w.s.NextReplaced(w.clock.db.Add(time.Minute))
	if ask, why, _, none, err := w.s.AskReplaced(ctx, c, "", goes); why != "" || none || err != nil || ask.Old.ItemID != "item1" {
		t.Errorf("asked again: %+v %q %v", ask, why, err)
	}

	for _, tc := range []struct {
		name, why string
		do        func(*readyWorld)
	}{
		{"another title is bound to it", StaysUsed, func(w *readyWorld) {
			w.bind(must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(3), Profile: "4K"}, owner)), Hold{ID: 1, VaultKey: "bt:" + hashOf(1)}, true)
		}},
		{"another title had it", StaysElse, func(w *readyWorld) { w.exec(`UPDATE keep_holds SET attached=attached+1 WHERE id=1`) }},
		{"the title lost the new one", StaysNewGone, func(w *readyWorld) {
			w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,at,cause) SELECT keep_id,hold_id,'a',1,'gone' FROM keep_bindings WHERE keep_id=1`)
		}},
		{"nobody keeps it any more", StaysNotKept, func(w *readyWorld) { w.exec(`DELETE FROM keep_reasons`) }},
		{"its day is over", StaysWaited, func(w *readyWorld) { w.clock.db = w.clock.db.Add(ReplacedFor) }},
		{"its item is another one", StaysBusy, func(w *readyWorld) { w.exec(`UPDATE keep_routes SET item_id='newer' WHERE item_id='new'`) }},
	} {
		w, c, goes := replacedFilm(t)
		var stays *ErrReplacedStays
		if status, err := take(w, w.s, c, goes, func() { tc.do(w) }); !errors.As(err, &stays) || stays.Why != tc.why || status != "present" {
			t.Errorf("%s: %s, %v", tc.name, status, err)
		}
	}
	// What everybody but Keep has to say is asked last, and an error of that changes nothing.
	w, c, goes = replacedFilm(t)
	ask, _, _, _, err := w.s.AskReplaced(ctx, c, "", goes)
	check(t, err)
	somebody := errors.New("somebody has it")
	if err := w.s.TakeReplaced(ctx, c, ask, "", goes, func(context.Context) error { return somebody }); !errors.Is(err, somebody) {
		t.Error(err)
	}
	if status, err := take(w, w.s, c, goes, func() {}); err != nil || status != "gone" {
		t.Errorf("taken after that: %s, %v", status, err)
	}
	w, c, goes = replacedFilm(t)
	w.exec(`INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,5,'b',0)`)
	if status, err := take(w, w.s.AsLeader("a", 4), c, goes, func() {}); !errors.Is(err, ErrNotLeader) || status != "present" {
		t.Errorf("another server leads: %s, %v", status, err)
	}
}

// A title that is bound to the old copy and the last question wait for each other, whichever
// comes first.
func TestTakeReplacedBesideABinding(t *testing.T) {
	ctx := t.Context()
	for _, first := range []string{"the binding", "the question"} {
		w, c, goes := replacedFilm(t)
		if store.DialectOf(w.db) != store.Postgres {
			t.Skip("row lock probe")
		}
		other := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(3), Profile: "4K"}, owner))
		row := must(w.s.Bindings(ctx, other.ID))[0]
		ask, why, _, _, err := w.s.AskReplaced(ctx, c, "", goes)
		if err != nil || why != "" {
			t.Fatal(why, err)
		}
		// Each on a store of its own, of which one stops before its commit.
		binds, asks := w.clock.store(w.db), w.s
		bind := func() error {
			return binds.Bind(ctx, Binding{KeepID: other.ID, KeepRevision: other.Revision, TitleKey: other.TitleKey, Revision: row.Revision, HoldID: c.Old, FilePath: "movie", FileSize: 1024, BoundBy: BoundByMatch})
		}
		take := func() error { return asks.TakeReplaced(ctx, c, ask, "", goes, nothingElse) }
		one, two, stops := bind, take, binds
		if first == "the question" {
			one, two, stops = take, bind, asks
		}
		there, goOn := make(chan struct{}), make(chan struct{})
		stops.commit = func(tx *sql.Tx) error { close(there); <-goOn; return tx.Commit() }
		firstDone := make(chan error, 1)
		go func() { firstDone <- one() }()
		<-there
		secondDone := w.waits(1, func(context.Context, *Store) error { return two() })
		close(goOn)
		check(t, <-firstDone)
		err = <-secondDone
		var stays *ErrReplacedStays
		if first == "the binding" && (!errors.As(err, &stays) || stays.Why != StaysUsed || !stays.Waits) {
			t.Errorf("bound just before: %v", err)
		}
		if first == "the question" {
			check(t, err)
			if routes := must(w.s.AllRoutes(ctx, c.Old)); len(routes) != 1 || routes[0].Status != RouteGone {
				t.Errorf("bound to %+v", routes)
			}
		}
	}
}

// Where the answer to the last question is lost, or comes too late, nothing leaves, and the item
// is there though its route is gone. It can be asked about again. Otherwise it is found by the next
// reading of the account after some title has the copy again.
func TestTakeReplacedWithoutAnAnswer(t *testing.T) {
	ctx := t.Context()
	for _, late := range []bool{false, true} {
		w, c, goes := replacedFilm(t)
		ask, why, _, _, err := w.s.AskReplaced(ctx, c, "", goes)
		if err != nil || why != "" {
			t.Fatal(why, err)
		}
		lost := errors.New("the answer was lost")
		w.s.commit = func(tx *sql.Tx) error { return errors.Join(tx.Commit(), lost) }
		if late { // debrid.Replaced.last takes no late yes
			w.s.commit, lost = nil, nil
		}
		if err := w.s.TakeReplaced(ctx, c, ask, "", goes, nothingElse); !errors.Is(err, lost) {
			t.Fatal(err)
		}
		w.s.commit = nil
		is := func(when string, want RouteStatus) {
			t.Helper()
			var status RouteStatus
			var claim string
			check(t, w.db.QueryRowContext(ctx, `SELECT status,claim_id FROM keep_routes WHERE item_id='item1'`).Scan(&status, &claim))
			if status != want || claim != "claim" {
				t.Errorf("late %v, %s: %s by %q", late, when, status, claim)
			}
		}
		is("then", RouteGone)
		c, _, _ = w.s.NextReplaced(w.clock.db)
		if again, why, _, none, err := w.s.AskReplaced(ctx, c, "", goes); why != "" || none || err != nil || again.Old.ItemID != "item1" {
			t.Errorf("late %v, asked again: %+v %q %v", late, again, why, err)
		}
		reading := func() {
			t.Helper()
			w.clock.db = w.clock.db.Add(accountInterval)
			l := observed(nil)
			l.Items["item1"], l.Items["new"] = ListedCopy{Hash: hashOf(1), Status: RoutePresent}, ListedCopy{Hash: hashOf(2), Status: RoutePresent}
			check(t, w.s.CompleteRead(ctx, must(w.s.StartRead(ctx, "p", "a")), l))
		}
		reading()
		is("while nobody has it", RouteGone)
		w.bind(must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(3), Profile: "4K"}, owner)), Hold{ID: c.Old, VaultKey: "bt:" + hashOf(1)}, true)
		reading()
		is("once a title has it", RoutePresent)
	}
}

// What became of an item is known until the history has it. Nobody is asked again for it.
func TestReplacedEndIsWrittenOnce(t *testing.T) {
	ctx := t.Context()
	for _, whole := range []bool{false, true} {
		w, c, goes := replacedFilm(t)
		ask, _, _, _, err := w.s.AskReplaced(ctx, c, "", goes)
		check(t, err)
		down := errors.New("the database is down")
		w.s.commit = func(tx *sql.Tx) error { return errors.Join(tx.Rollback(), down) }
		if whole {
			err = w.s.EndReplaced(ctx, c, StaysChosen, goes)
		} else {
			err = w.s.EndReplacedItem(ctx, c, ask.Old, EventOldRemoved, "")
		}
		if !errors.Is(err, down) {
			t.Fatal(err)
		}
		w.s.commit = nil
		// It is the end that it was then: of an item that is gone now, and for the title that had it.
		w.exec(`UPDATE keep_routes SET status='gone' WHERE item_id='item1'`)
		k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(3), Profile: "4K"}, owner))
		w.bind(k, Hold{ID: c.Old, VaultKey: "bt:" + hashOf(1)}, true)
		check(t, w.upgradeTo(k, Hold{ID: c.New, VaultKey: "bt:" + hashOf(2)}))
		c, ok, _ := w.s.NextReplaced(w.clock.db)
		if !ok || !c.Owes() || len(c.Titles) != 2 {
			t.Fatalf("whole %v: it is forgotten: %+v", whole, c)
		}
		check(t, w.s.SettleReplaced(ctx, c))
		if c, ok, _ = w.s.NextReplaced(w.clock.db); ok == whole || c.Owes() {
			t.Errorf("whole %v: then %+v", whole, c)
		}
		if !whole {
			if _, _, _, none, err := w.s.AskReplaced(ctx, c, "", goes); !none || err != nil {
				t.Errorf("it is asked about again: %v", err)
			}
			check(t, w.s.EndReplaced(ctx, c, StaysWaited, goes)) // no other item is left
		}
		var ends int
		check(t, w.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_history WHERE event IN ('old-removed','old-stays')`).Scan(&ends))
		if ends != 1 {
			t.Errorf("whole %v: told %d times", whole, ends)
		}
	}
}

// The end of a turn does not write back what the turn read when it began: that the last question
// gave the item out, and its answer was lost, is known still.
func TestReplacedEndAfterALostAnswer(t *testing.T) {
	ctx := t.Context()
	w, c, goes := replacedFilm(t)
	ask, _, _, _, err := w.s.AskReplaced(ctx, c, "", goes)
	check(t, err)
	lost := errors.New("the answer was lost")
	w.s.commit = func(tx *sql.Tx) error { return errors.Join(tx.Commit(), lost) }
	if err := w.s.TakeReplaced(ctx, c, ask, "", goes, nothingElse); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	w.s.commit = nil
	check(t, w.s.EndReplaced(ctx, c, StaysFailed, goes))
	var why string
	check(t, w.db.QueryRowContext(ctx, `SELECT result FROM keep_history WHERE event='old-stays'`).Scan(&why))
	if why != StaysFailed {
		t.Errorf("it stays for %q", why)
	}
}

// A copy that was lost and is put back on the hold that it had is the same one, for the title and
// for the count. So nothing took its place then, and it may go when something better does.
func TestReplacedAfterAPutBack(t *testing.T) {
	ctx := t.Context()
	w, _ := newListWorld(t)
	k, old := w.readyFilm(1, "p", "a")
	back := func(h Hold, item string) {
		t.Helper()
		w.exec(`UPDATE keep_routes SET status='gone' WHERE hold_id=?`, h.ID)
		check(t, w.s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: item, Origin: OriginAdded, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: testEpoch}))
		w.exec(`UPDATE keep_routes SET claim_id='claim of '||item_id WHERE item_id=?`, item)
		w.bind(k, h, true)
	}
	back(old, "again")
	if _, ok, at := w.s.NextReplaced(w.clock.db); ok || !at.IsZero() || w.had(old.ID) != 1 {
		t.Fatalf("put back it counts %d, and something was replaced: %v", w.had(old.ID), ok)
	}
	better := w.better(k, 2)
	back(better, "better again")
	c, ok, _ := w.s.NextReplaced(w.clock.db)
	ask, why, _, none, err := w.s.AskReplaced(ctx, c, "", func(string) (bool, bool) { return true, true })
	if check(t, err); !ok || none || why != "" || ask.Old.ItemID != "again" || ask.Claim != "claim of again" || ask.New.ItemID != "better again" {
		t.Errorf("%+v, %q", ask, why)
	}
}

// A version that is switched off can go back to the copy that it had, and has it again once it is
// switched on. In both cases the copy stays when another version leaves it.
func TestReplacedCopyOfAVersionThatIsOff(t *testing.T) {
	ctx := t.Context()
	w, film, h := firstOff(t)
	w.exec(`UPDATE keep_routes SET origin='added',claim_id='claim' WHERE hold_id=?`, h.ID)
	var uhd int64
	check(t, w.db.QueryRowContext(ctx, `SELECT id FROM keep_titles WHERE version_of=?`, film.ID).Scan(&uhd))
	other := must(w.s.Get(ctx, uhd))
	w.bind(other, h, true)
	w.better(other, 2)
	c, ok, _ := w.s.NextReplaced(w.clock.db)
	if !ok || c.Old != h.ID {
		t.Fatalf("handed on %+v", c)
	}
	asks := func(when, want string) {
		t.Helper()
		if _, why, _, none, err := w.s.AskReplaced(ctx, c, "", func(string) (bool, bool) { return true, true }); why != want || none || err != nil {
			t.Errorf("%s: %q %v, want %q", when, why, err, want)
		}
	}
	asks("it is off", StaysElse)
	keptIn(t, w.s, film.TitleKey, []Version{{AutoSlot, "4K"}, {"uhd", "4K"}})
	asks("it is on again", StaysUsed)
}
