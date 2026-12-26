package debrid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/store"
)

// replacedRig is an account with an item that Keep's add made, and the better copy beside it.
type replacedRig struct {
	*cleanupRig
	what   Replaced
	better *cleanupCopy
	lasts  int // times that Keep's last question was asked
}

func newReplacedRig(t *testing.T, r *cleanupRig) *replacedRig {
	t.Helper()
	x := &replacedRig{cleanupRig: r}
	x.better = &cleanupCopy{id: "9" + r.id, state: r.state, added: r.added, hash: strings.Repeat("d", 32) + r.hash[32:]}
	r.copies = append(r.copies, x.better)
	e := r.entryByID("account")
	user := x.user1()
	x.what = Replaced{
		Old:     ReplacedItem{"account", user, r.id, r.hash, []KeepFile{{"a.mkv", 5, true}}},
		ClaimID: newClaimID(),
		New:     ReplacedItem{"account", user, x.better.id, x.better.hash, []KeepFile{{"a.mkv", 5, true}}},
		Last:    func(ctx context.Context, still func(context.Context) error) error { x.lasts++; return still(ctx) },
	}
	r.exec(`INSERT INTO debrid_claims(claim_id,provider_id,provider_kind,account_fp,info_hash,install_id,lane,purpose,state,sent_at,acked_at,item_id,item_kind,origin,proof,outcome) VALUES(?,'account',?,?,?,?,?,?,?,1,1,?,?,?,?,'ready')`,
		x.what.ClaimID, r.kind, e.accountFP(), r.hash, claimTestInstall, lane.KeepAdd.String(), purposeTrial, claimAcked, r.id, itemTorrent, originCreated, proofStrong)
	return x
}

// user1 is Keep's fingerprint of the user the account has now.
func (x *replacedRig) user1() string {
	x.t.Helper()
	e, user := x.entryByID("account"), ""
	if err := x.readForKeep(x.t.Context(), e, func() bool { return true }, func(ctx context.Context) (err error) {
		user, err = keepAccountNow(ctx, e)
		return err
	}); err != nil || user == "" {
		x.t.Fatal(user, err)
	}
	return user
}

func (x *replacedRig) remove() (CleanupResult, error) {
	return x.RemoveReplaced(x.t.Context(), x.what, x.sources())
}

func (x *replacedRig) claimSet(set string, args ...any) {
	x.exec(`UPDATE debrid_claims SET `+set+` WHERE claim_id=?`, append(args, x.what.ClaimID)...)
}

// A replaced copy goes once, by one request, and only on Real-Debrid.
func TestReplacedGoes(t *testing.T) {
	db := store.OpenTest(t)
	for i, kind := range cleanupKinds {
		t.Run(kind, func(t *testing.T) {
			x := newReplacedRig(t, newCleanupRig(t, db, kind, 8000+i))
			var log bytes.Buffer
			x.log = slog.New(slog.NewTextHandler(&log, nil))
			res, err := x.remove()
			if kind != config.DebridRealDebrid {
				if ReplacedGoes(kind) || !errors.Is(err, ErrCleanupUnsupported) || res.Outcome != CleanupNotSent || x.deletes != 0 || x.lasts != 0 {
					t.Fatalf("%+v %v, %d deletes", res, err, x.deletes)
				}
				return
			}
			if !ReplacedGoes(kind) || res.Outcome != CleanupRemoved || err != nil || x.lasts != 1 || !slices.Equal(x.removed, []string{x.id}) {
				t.Fatalf("%+v %v, removed %v, asked Keep %d times", res, err, x.removed, x.lasts)
			}
			if text := log.String(); strings.Contains(text, "owner") || !strings.Contains(text, "old copy") || strings.Contains(text, x.hash) {
				t.Errorf("the log says %q", text)
			}
		})
	}
	for _, kind := range append(slices.Clone(config.DebridKinds), "plugin:x", "") {
		if ReplacedGoes(kind) != (kind == config.DebridRealDebrid) || ReplacedGoes(kind) && keepPolicies[kind].serves > 0 {
			t.Errorf("%q may remove by itself", kind)
		}
	}
}

// The person's clean-up being switched off, or on and off, says nothing about this.
func TestReplacedWithoutTheCleanupSwitch(t *testing.T) {
	x := newReplacedRig(t, newCleanupRig(t, store.OpenTest(t), config.DebridRealDebrid, 8010))
	x.turn(false)
	x.at, x.arrive = 2, func() { x.turn(true) }
	if res, err := x.remove(); res.Outcome != CleanupRemoved || err != nil || x.deletes != 1 {
		t.Fatalf("%+v %v, %d deletes", res, err, x.deletes)
	}
}

// An NZB took the place of the torrent: there is no item to look for.
func TestReplacedByNZB(t *testing.T) {
	x := newReplacedRig(t, newCleanupRig(t, store.OpenTest(t), config.DebridRealDebrid, 8011))
	x.what.New, x.copies = ReplacedItem{}, nil
	if res, err := x.remove(); res.Outcome != CleanupRemoved || err != nil || x.deletes != 1 {
		t.Fatalf("%+v %v, %d deletes", res, err, x.deletes)
	}
}

// Every row changes one fact, and the item stays for that and no other reason.
func TestReplacedStays(t *testing.T) {
	db := store.OpenTest(t)
	foreign := strings.Repeat("e", 40)
	files := func(list string) string {
		return `"files":[` + list + `],"links":["https://p.invalid/1","https://p.invalid/2"]`
	}
	for i, tc := range []struct {
		name string
		why  CleanupReason
		do   func(*replacedRig)
	}{
		// Did Keep's add make it?
		{"no such claim", ReplacedNotMade, func(x *replacedRig) { x.what.ClaimID = newClaimID() }},
		{"the claim is of another item", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`item_id='1'`) }},
		{"the claim is of another torrent", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`info_hash=?`, foreign) }},
		{"another installation's add", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`install_id='other'`) }},
		{"no installation named", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`install_id=''`) }},
		{"found, not made", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`origin='reused'`) }},
		{"the answer did not say", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`proof='weak'`) }},
		{"the add was not answered", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`state=?, item_id=?`, claimNotAdded, x.id) }},
		{"a Play's add", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`lane=?`, lane.Play.String()) }},
		{"a restore of the account", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`purpose=?`, purposeAccountRestore) }},
		{"removed before", ReplacedNotMade, func(x *replacedRig) { x.claimSet(`removed_at=5`) }},
		{"a person removed it", ReplacedNotMade, func(x *replacedRig) {
			x.claim("gone", string(reasonOwnerConfirmed), claimNotAdded, "", "removed", x.id, x.hash)
			x.exec(`UPDATE debrid_claims SET removed_at=5 WHERE item_id=? AND purpose=?`, x.id, string(reasonOwnerConfirmed))
		}},
		{"another add names it", ReplacedNotMade, func(x *replacedRig) { x.claim("gone", purposeTrial, claimAcked, "ready", "", x.id, x.hash) }},
		{"another torrent's add names it", ReplacedNotMade, func(x *replacedRig) { x.claim("gone", purposeTrial, claimAcked, "ready", "", x.id, foreign) }},
		// Is all of it replaced?
		{"another video", ReplacedOtherFiles, func(x *replacedRig) {
			x.files = files(`{"id":1,"path":"/a.mkv","bytes":5,"selected":1},{"id":2,"path":"/b.mkv","bytes":5,"selected":1}`)
		}},
		{"a file nobody can name", ReplacedOtherFiles, func(x *replacedRig) {
			x.files = files(`{"id":1,"path":"/a.mkv","bytes":5,"selected":1},{"id":2,"path":"/b.bin","bytes":5,"selected":1}`)
		}},
		{"another size", ReplacedOtherFiles, func(x *replacedRig) { x.what.Old.Files[0].Size = 6 }},
		{"another path", ReplacedOtherFiles, func(x *replacedRig) { x.what.Old.Files[0].Path = "x/a.mkv" }},
		{"files that cannot be read", CleanupFiles, func(x *replacedRig) { x.files = `"files":[],"links":[]` }},
		// Is the new copy there?
		{"the new copy is gone", ReplacedNewGone, func(x *replacedRig) { x.better.gone = true }},
		{"the new copy is not finished", ReplacedNewGone, func(x *replacedRig) { x.better.state = "downloading" }},
		{"the new copy's id is another torrent's", ReplacedNewGone, func(x *replacedRig) { x.better.hash = foreign }},
		{"the new copy lacks the file", ReplacedNewGone, func(x *replacedRig) { x.better.files = files(`{"id":1,"path":"/b.mkv","bytes":5,"selected":1}`) }},
		{"the new copy lacks one of two", ReplacedNewGone, func(x *replacedRig) { x.what.New.Files = append(x.what.New.Files, KeepFile{"b.mkv", 5, true}) }},
		{"the new copy left the file out", ReplacedNewGone, func(x *replacedRig) {
			x.better.files = files(`{"id":1,"path":"/a.mkv","bytes":5,"selected":0},{"id":2,"path":"/b.mkv","bytes":5,"selected":1}`)
		}},
		{"the new copy's file size is another", ReplacedNewGone, func(x *replacedRig) { x.what.New.Files[0].Size = 6 }},
		{"the new copy is on another user's account", ReplacedNewUnread, func(x *replacedRig) { x.what.New.AccountFP = "other" }},
		{"the new copy's account is not set up", ReplacedNewUnread, func(x *replacedRig) { x.what.New.ProviderID = "none" }},
		{"the new copy has no item", ReplacedNewUnread, func(x *replacedRig) { x.what.New.ID = "" }},
		{"no file of the new copy is named", ReplacedNewUnread, func(x *replacedRig) { x.what.New.Files = nil }},
		// What a person's clean-up keeps.
		{"kept", CleanupKept, func(x *replacedRig) { x.keep = func(KeepRemoval) (bool, error) { return true, nil } }},
		{"pinned", CleanupPinned, func(x *replacedRig) { x.pins = []core.Release{{InfoHash: x.hash}} }},
		{"a viewer's choice", CleanupChosen, func(x *replacedRig) { x.choices = []core.Release{{InfoHash: x.hash}} }},
		{"wanted by another title", CleanupWanted, func(x *replacedRig) { x.wanted = map[string]bool{x.hash: true} }},
		{"private", CleanupPrivate, func(x *replacedRig) { core.NotePrivateHashes(x.t.Context(), []string{x.hash}) }},
		{"a stored descriptor that cannot be read", CleanupPrivate, func(x *replacedRig) {
			x.exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,1)`, x.hash, `{"infoHash":"`+x.hash+`", broken`)
		}},
		{"no add time", CleanupUndated, func(x *replacedRig) { x.added = time.Time{} }},
		{"an unclear send", CleanupUnclearSend, func(x *replacedRig) { x.claim("gone", purposeTrial, claimUnclear, "failed", "", "", x.hash) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8100+i))
			tc.do(x)
			res, err := x.remove()
			if res.Outcome != CleanupSkipped || !slices.Equal(res.Reasons, []CleanupReason{tc.why}) || err != nil || x.deletes != 0 || x.lasts != 0 {
				t.Fatalf("%+v %v, %d deletes, asked Keep %d times", res, err, x.deletes, x.lasts)
			}
		})
	}
}

// What passes by itself: the item stays now, and goes when it is asked about again.
func TestReplacedWaits(t *testing.T) {
	db := store.OpenTest(t)
	for i, tc := range []struct {
		name     string
		do, over func(*replacedRig)
	}{
		{"an open file", func(x *replacedRig) {
			x.mediaEngine.files["file"] = &remoteFile{id: "file", refs: 1, pl: Payload{Provider: "account", TorrentID: x.id, InfoHash: x.hash}}
		}, func(x *replacedRig) { delete(x.mediaEngine.files, "file") }},
		{"a lease", func(x *replacedRig) { x.exec(`INSERT INTO debrid_leases VALUES('gone',?,?,4102444800)`, x.id, x.id) },
			func(x *replacedRig) { x.exec(`DELETE FROM debrid_leases WHERE torrent_id=?`, x.id) }},
		{"another removal of it", func(x *replacedRig) {
			x.claim("gone", string(reasonOwnerConfirmed), claimNotAdded, "", removeStarting, x.id, x.hash)
		}, func(x *replacedRig) {
			x.exec(`UPDATE debrid_claims SET remove_state=? WHERE item_id=? AND purpose=?`, removeKept, x.id, string(reasonOwnerConfirmed))
		}},
		{"added a moment ago", func(x *replacedRig) { x.added = obsTime }, func(x *replacedRig) { x.added = obsTime.Add(-24 * time.Hour) }},
		{"the account's own work", func(x *replacedRig) { x.cleaning.Store(true) }, func(x *replacedRig) { x.cleaning.Store(false) }},
		{"too many requests", func(x *replacedRig) { x.refused, x.retry = "{}", "1" }, func(x *replacedRig) {
			x.refused, x.retry = "", ""
			at := time.Now().Add(time.Minute)
			x.stands.Store(&at)
		}},
		{"an import", func(x *replacedRig) { x.keptErr = ErrCleanupImport }, func(x *replacedRig) { x.keptErr = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8200+i))
			tc.do(x)
			if res, err := x.remove(); res.Outcome != CleanupLater || err != nil || x.deletes != 0 || x.lasts != 0 {
				t.Fatalf("%+v %v, %d deletes, asked Keep %d times", res, err, x.deletes, x.lasts)
			}
			tc.over(x)
			if res, err := x.remove(); res.Outcome != CleanupRemoved || err != nil || x.deletes != 1 {
				t.Fatalf("afterwards: %+v %v, %d deletes", res, err, x.deletes)
			}
		})
	}
}

// A fact that changes while the removal is under way counts, up to where the delete leaves.
func TestReplacedChangesUnderWay(t *testing.T) {
	db := store.OpenTest(t)
	n := 8300
	for name, do := range map[string]func(*replacedRig){
		"kept again":     func(x *replacedRig) { x.keep = func(KeepRemoval) (bool, error) { return true, nil } },
		"pinned":         func(x *replacedRig) { x.pins = []core.Release{{InfoHash: x.hash}} },
		"another add":    func(x *replacedRig) { x.claim("gone", purposeTrial, claimAcked, "ready", "", x.id, x.hash) },
		"opened":         func(x *replacedRig) { x.takeUpOpen(x.kind, "login", x.id, false) },
		"another's item": func(x *replacedRig) { x.claimSet(`install_id='other'`) },
	} {
		for at := 1; at <= 2; at++ {
			n++
			t.Run(fmt.Sprint(name, " at check ", at), func(t *testing.T) {
				x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, n))
				x.at, x.arrive = at, func() { do(x) }
				if res, _ := x.remove(); res.Outcome == CleanupRemoved || res.Outcome == CleanupUnclear || x.deletes != 0 || x.lasts > 1 || x.arrive != nil {
					t.Fatalf("%+v, %d deletes, asked Keep %d times", res, x.deletes, x.lasts)
				}
			})
		}
	}
	t.Run("opened after Keep's last question", func(t *testing.T) {
		x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8390))
		x.what.Last = func(context.Context, func(context.Context) error) error {
			x.lasts++
			x.takeUpOpen(x.kind, "login", x.id, false)
			return nil
		}
		if res, err := x.remove(); res.Outcome != CleanupLater || err != nil || x.deletes != 0 || x.lasts != 1 {
			t.Fatalf("%+v %v, %d deletes", res, err, x.deletes)
		}
	})
	t.Run("Keep says no", func(t *testing.T) {
		x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8391))
		x.what.Last = func(context.Context, func(context.Context) error) error { return errCleanupTest }
		if res, err := x.remove(); res.Outcome != CleanupNotSent || !errors.Is(err, errCleanupTest) || x.deletes != 0 {
			t.Fatalf("%+v %v, %d deletes", res, err, x.deletes)
		}
	})
}

// Whatever keeps an item in a person's clean-up, by the one list of that, keeps a replaced copy
// also when it comes about after every look and right before the last question: that asks all of
// it again. What the service itself says of the item is looked at once, with the item.
func TestReplacedLastQuestionAsksAll(t *testing.T) {
	db := store.OpenTest(t)
	seen := map[CleanupReason]bool{CleanupRecent: true, CleanupUndated: true, CleanupState: true, CleanupFiles: true, // of the item itself
		CleanupStays: true, CleanupKeptUnread: true} // of other copies of it: a replaced one needs none
	for i, tc := range cleanupCases() {
		x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8600+i))
		x.what.Last = func(ctx context.Context, still func(context.Context) error) error {
			x.lasts++
			tc.use(x.cleanupRig)
			return still(ctx)
		}
		res, err := x.remove()
		seen[tc.why] = true
		switch free := tc.why == "" && tc.err == nil; {
		case x.lasts != 1:
			t.Errorf("%s: the last question was asked %d times", tc.name, x.lasts)
		case tc.why.Liftable(): // no reason here, unless it shows another add
		case free && (res.Outcome != CleanupRemoved || err != nil || x.deletes != 1):
			t.Errorf("%s: %+v %v", tc.name, res, err)
		case !free && (res.Outcome == CleanupRemoved || res.Outcome == CleanupUnclear || x.deletes != 0):
			t.Errorf("%s: %+v %v, %d deletes", tc.name, res, err, x.deletes)
		case tc.why != "" && !slices.Contains(res.Reasons, tc.why):
			t.Errorf("%s: it stays for %q, not %q", tc.name, res.Reasons, tc.why)
		}
	}
	for why := range cleanupReasons {
		if !why.Liftable() && !seen[why] {
			t.Errorf("nothing shows that the last question asks for %q", why)
		}
	}
}

// The last question reads. It asks no service, and where it cannot read in time nothing has left
// and the copy is asked about again.
func TestReplacedLastQuestionOnlyReads(t *testing.T) {
	db := store.OpenTest(t)
	x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8700))
	x.what.Last = func(ctx context.Context, still func(context.Context) error) error {
		x.before = func() { t.Error("the service was asked") }
		defer func() { x.before = nil }()
		return still(ctx)
	}
	if res, err := x.remove(); res.Outcome != CleanupRemoved || err != nil {
		t.Errorf("%+v %v", res, err)
	}
	x = newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8701))
	x.what.Last = func(ctx context.Context, still func(context.Context) error) error {
		over, cancel := context.WithDeadline(ctx, obsTime)
		defer cancel()
		return still(over)
	}
	if res, err := x.remove(); res.Outcome != CleanupLater || err != nil || x.deletes != 0 {
		t.Errorf("no time left: %+v %v, %d deletes", res, err, x.deletes)
	}
	x.what.Last = func(ctx context.Context, still func(context.Context) error) error { return still(ctx) }
	if res, err := x.remove(); res.Outcome != CleanupRemoved || err != nil {
		t.Errorf("asked again: %+v %v", res, err)
	}
}

// hearsLater is a context whose children hear of its end only once heard is closed.
type hearsLater struct {
	context.Context
	heard chan struct{}
}

func (h hearsLater) Value(any) any { return nil }

func (h hearsLater) AfterFunc(f func()) func() bool {
	return context.AfterFunc(h.Context, func() { <-h.heard; f() })
}

// A yes that comes after the time of the last question is none, as when the answer to a commit
// was held up.
func TestReplacedLastQuestionTooLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := Replaced{Last: func(ctx context.Context, still func(context.Context) error) error {
			err := still(ctx)
			<-ctx.Done()
			return err
		}}
		if err := c.last(t.Context(), func(context.Context) bool { return true }); !passing(err) {
			t.Errorf("a late yes: %v", err)
		}
		c.Last = func(ctx context.Context, _ func(context.Context) error) error {
			<-ctx.Done()
			return errors.New("interrupted") // as a database can call it
		}
		if err := c.last(t.Context(), nil); !passing(err) {
			t.Errorf("a late error: %v", err)
		}
		// Its context can hear of that later than the clock says it.
		until, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		heard := make(chan struct{})
		defer close(heard)
		c.Last = func(context.Context, func(context.Context) error) error {
			time.Sleep(time.Second + time.Millisecond)
			return nil
		}
		if err := c.last(hearsLater{until, heard}, nil); !passing(err) {
			t.Errorf("a yes that is late by the clock: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		c.Last = func(context.Context, func(context.Context) error) error { cancel(); return nil }
		if err := c.last(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("the turn ended: %v", err)
		}
	})
}

// What was added a moment ago is not looked at before it can go, and nothing is written down.
func TestReplacedTooNew(t *testing.T) {
	x := newReplacedRig(t, newCleanupRig(t, store.OpenTest(t), config.DebridRealDebrid, 8702))
	x.stands.Store(&obsTime)
	x.added = obsTime.Add(-time.Hour)
	res, err := x.remove()
	if err != nil || res.Outcome != CleanupLater || !slices.Equal(res.Reasons, []CleanupReason{CleanupRecent}) || !res.After.After(x.added.Add(cleanupMinAge+cleanupClockMargin)) || x.lasts != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	var records int
	if err := x.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM debrid_claims WHERE item_id=? AND claim_id<>?`, x.id, x.what.ClaimID).Scan(&records); err != nil || records != 0 {
		t.Errorf("%d records, %v", records, err)
	}
	at := res.After
	x.stands.Store(&at)
	src := x.sources()
	src.DatabaseTime = func(context.Context) (time.Time, error) { return at, nil }
	if res, err := x.RemoveReplaced(t.Context(), x.what, src); res.Outcome != CleanupRemoved || err != nil {
		t.Errorf("when it said: %+v %v", res, err)
	}
}

// An answer that does not say what the delete did is not asked for again, whatever it was.
func TestReplacedAskedOnce(t *testing.T) {
	db := store.OpenTest(t)
	for i, status := range []int{500, 502, 503, 429, 403} {
		x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8400+i))
		x.status = status
		if res, err := x.remove(); res.Outcome != CleanupUnclear || err == nil || x.deletes != 1 {
			t.Errorf("status %d: %+v %v, %d deletes", status, res, err, x.deletes)
		}
	}
}

// Nobody waits for this delete: who wants that very torrent meanwhile is told to go on.
func TestReplacedHoldsUpNoPlay(t *testing.T) {
	x := newReplacedRig(t, newCleanupRig(t, store.OpenTest(t), config.DebridRealDebrid, 8500))
	x.onDelete = func() {
		over, cancel := context.WithCancel(t.Context())
		cancel() // it would be the answer to who waits
		if _, err := x.beginAcquire(over, x.kind, x.hash); !errors.Is(err, core.ErrWaitingForSlot) {
			t.Error(err)
		}
		if x.takeUpOpen(x.kind, "login", x.id, false) {
			t.Error("the item was opened while it was removed")
		}
	}
	if res, err := x.remove(); res.Outcome != CleanupRemoved || err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	if end, err := x.beginAcquire(t.Context(), x.kind, x.hash); err != nil {
		t.Error(err)
	} else {
		end()
	}
}

// All that is stored is read before the last question, which holds Keep's transaction up. That
// reads only what was stored since, by the index, however much there is.
func TestReplacedReadsWhatWasStoredSince(t *testing.T) {
	db := store.OpenTest(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at)
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000) SELECT 'old'||i,CAST(? AS TEXT),i FROM n`, string(Payload{InfoHash: strings.Repeat("c", 40), Size: 1}.Encode()))
	exec(`ANALYZE debrid_payloads`)
	explain := "EXPLAIN QUERY PLAN "
	if store.DialectOf(db) == store.Postgres {
		explain = "EXPLAIN "
	}
	rows, err := db.QueryContext(t.Context(), explain+storedSinceSQL, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var plan string
	for rows.Next() {
		var line string
		into := make([]any, len(columns))
		for i := range into {
			into[i] = new(any)
		}
		into[len(into)-1] = &line
		if err := rows.Scan(into...); err != nil {
			t.Fatal(err)
		}
		plan += line + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if !strings.Contains(plan, "debrid_payloads_updated") || strings.Contains(plan, "SCAN debrid_payloads") || strings.Contains(plan, "Seq Scan") {
		t.Errorf("not by the index:\n%s", plan)
	}
	for i, tc := range []struct {
		name  string
		early bool          // it is there before the last question
		ago   time.Duration // when it says that it was stored
		names bool          // it names the torrent
		want  CleanupOutcome
	}{
		{"long ago", true, 24 * time.Hour, true, CleanupSkipped},
		{"since", false, 0, true, CleanupSkipped},
		{"since, committed late", false, cleanupClockMargin - time.Minute, true, CleanupSkipped},
		{"since, and naming no torrent", false, 0, false, CleanupNotSent},
		{"with a time from before that, which nothing writes", false, 24 * time.Hour, true, CleanupRemoved},
	} {
		x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8800+i))
		put := func() {
			raw := `{broken`
			if tc.names {
				raw = `{"infoHash":"` + x.hash + `", broken`
			}
			exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES('new',?,?)`, raw, x.now().Add(-tc.ago).Unix())
		}
		if tc.early {
			put()
		}
		x.what.Last = func(ctx context.Context, still func(context.Context) error) error {
			if !tc.early {
				put()
			}
			return still(ctx)
		}
		res, err := x.remove()
		if res.Outcome != tc.want || (err != nil) != (tc.want == CleanupNotSent) || tc.want == CleanupSkipped && !slices.Equal(res.Reasons, []CleanupReason{CleanupPrivate}) {
			t.Errorf("%s: %+v %v", tc.name, res, err)
		}
		exec(`DELETE FROM debrid_payloads WHERE release_key='new'`)
	}
}

// A torrent that a stored descriptor calls private stays, also where this process has seen so
// many private ones that it forgets it at once.
func TestReplacedPrivateIsNotForgotten(t *testing.T) {
	t.Cleanup(core.ForgetPrivateHashes)
	most := make([]string, 200_000)
	for i := range most {
		most[i] = fmt.Sprintf("a%039x", i)
	}
	db := store.OpenTest(t)
	for i, since := range []bool{false, true} {
		core.ForgetPrivateHashes()
		x := newReplacedRig(t, newCleanupRig(t, db, config.DebridRealDebrid, 8900+i))
		put := func() {
			for i, hash := range []string{x.hash, strings.Repeat("b", 40)} { // both readings have them in this order
				raw := string(Payload{InfoHash: hash, Size: 1, Private: true}.Encode())
				x.exec(`INSERT INTO debrid_payloads(release_key,payload,updated_at) VALUES(?,?,?)`, fmt.Sprint(i), raw, x.now().Unix()+int64(i))
			}
			// Of all that it knows this is the oldest, and the next one takes its place.
			core.NotePrivateHashes(t.Context(), []string{x.hash})
			core.NotePrivateHashes(t.Context(), most[1:])
		}
		forgotten := func() {
			if core.PrivateHashSeen(x.hash) {
				t.Errorf("stored since: %v: it was not forgotten, so this says nothing", since)
			}
		}
		if !since {
			put()
			if private, err := x.noteAllStored(t.Context()); err != nil || !private[x.hash] {
				t.Errorf("the whole reading does not say it: %v", err)
			}
			forgotten()
		}
		x.what.Last = func(ctx context.Context, still func(context.Context) error) error {
			if since {
				put()
			}
			return still(ctx)
		}
		res, err := x.remove()
		if err != nil || res.Outcome != CleanupSkipped || !slices.Equal(res.Reasons, []CleanupReason{CleanupPrivate}) || x.deletes != 0 {
			t.Errorf("stored since: %v: %+v %v", since, res, err)
		}
		if since {
			forgotten()
		}
		x.exec(`DELETE FROM debrid_payloads`)
	}
}
