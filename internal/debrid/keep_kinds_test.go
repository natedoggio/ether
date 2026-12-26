package debrid

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

// keepMay is all that Keep may do on accounts of one kind, as the service answers for it.
type keepMay struct {
	keeps, adds       bool // it gets new copies there; by adds
	matched, listed   bool // the matcher sees the account; its torrents can be backed up
	restored, opened  bool // a backup can be put back; Play opens what is recorded
	watched, provesNo bool // a copy is looked at; the list alone proves that one is gone
}

// What Keep may do on every kind, written out apart from the table that decides it. A
// kind that is not here may nothing: a new one gets its line with its row.
var keepMayOn = map[string]keepMay{
	config.DebridRealDebrid: {keeps: true, adds: true, matched: true, listed: true, restored: true, opened: true, watched: true, provesNo: true},
	config.DebridAllDebrid:  {keeps: true, adds: true, matched: true, listed: true, restored: true, opened: true, watched: true, provesNo: true},
	config.DebridTorBox:     {keeps: true, adds: true, matched: true, listed: true, restored: true, opened: true, watched: true},
	config.DebridOffcloud:   {keeps: true, adds: true, matched: true, listed: true, opened: true, watched: true},
	config.DebridDebridLink: {matched: true, listed: true, opened: true, watched: true},
	config.DebridTorrin:     {matched: true, listed: true, opened: true, watched: true},
	config.DebridPremiumize: {keeps: true, matched: true, opened: true, watched: true},
	config.DebridDebridge:   {keeps: true, matched: true, opened: true, watched: true},
	config.DebridEasyDebrid: {keeps: true, matched: true, opened: true, watched: true},
}

func TestWhatKeepMayDoOnEveryKind(t *testing.T) {
	for _, clustered := range []bool{false, true} {
		for _, kind := range slices.Concat(config.DebridKinds, []string{"plugin"}) {
			name := kind
			if clustered {
				name += " on a cluster"
			}
			t.Run(name, func(t *testing.T) {
				want := keepMayOn[kind]
				if clustered {
					want.keeps, want.adds, want.restored = false, false, false
				}
				if got := keepMayHere(t, kind, clustered); got != want {
					t.Errorf("Keep may %+v, want %+v", got, want)
				}
			})
		}
	}
}

func keepMayHere(t *testing.T, kind string, clustered bool) (got keepMay) {
	t.Helper()
	s := newLifecycle(t, kind, "ready").service(nil, nil)
	s.ActivateKeep(clustered)
	e := s.active()[0]
	id := e.config().ID
	got.keeps, got.adds = s.KeepAvailable(), s.keepAdds.enabled(keepClass(e.config().Kind))
	if takes := s.KeepTakes(id); takes != got.keeps || slices.Contains(s.KeepTakers(), e.accountFP()) != takes {
		t.Errorf("new copies there: %t, but asked for the one account %t, and the accounts are %v", got.keeps, takes, s.KeepTakers())
	}
	for _, a := range s.KeepInventories(t.Context()) {
		if got.matched = true; a.NoAdds == got.keeps {
			t.Errorf("the matcher is told that no title waits for it: %t", a.NoAdds)
		}
	}
	got.listed, got.restored = s.CanList(id) == nil, s.RestoreReady(id) == nil
	noClock := func(context.Context) (time.Time, error) { return time.Time{}, errors.New("no clock") } // before any request
	got.watched = !errors.Is(s.ObserveKeepAccount(t.Context(), id, noClock).Err, ErrUnsupported) || !errors.Is(s.AskKeepAccount(t.Context(), id, nil, noClock).Err, ErrUnsupported)
	got.provesNo = s.KeepProvesAbsence(id)
	_, err := s.OpenHeld(t.Context(), keepRelease(), HeldItem{ProviderID: id, CredentialFP: e.accountFP(), ItemID: "77", InfoHash: keepRelease().InfoHash, Path: "film.mkv", Size: 1})
	got.opened = !errors.Is(err, ErrUnsupported)
	return got
}

// A kind that has no row may nothing, whatever it is called.
func TestKeepMayNothingOnAnUnknownKind(t *testing.T) {
	for _, kind := range []string{"", "plugin", "plugin:x", "usenet", "Real-Debrid", "a new one"} {
		if policy := keepPolicies[kind]; policy != (keepPolicy{}) || keepGap(kind, policy) == nil {
			t.Errorf("%q: %+v, gap %v", kind, policy, keepGap(kind, policy))
		}
	}
}

// Where a service serves without items, Keep gets copies and yet adds nothing: every place
// that asks whether it can keep there says yes, and the add, the restore and the backup no.
// On a cluster all say no.
func TestKeepServesWithoutAdds(t *testing.T) {
	const kind = config.DebridPremiumize
	for _, clustered := range []bool{false, true} {
		t.Run(fmt.Sprintf("clustered %t", clustered), func(t *testing.T) {
			s, keeps := servingAccount(t, kind), !clustered
			s.ActivateKeep(clustered)
			credential := s.entryByID("served").accountFP()
			if s.KeepTakes("served") != keeps || slices.Contains(s.KeepTakers(), credential) != keeps || slices.Contains(s.KeepKinds(), kind) != keeps {
				t.Errorf("takes %t, takers %v, kinds %v; want %t", s.KeepTakes("served"), s.KeepTakers(), s.KeepKinds(), keeps)
			}
			if !errors.Is(s.SetKeepAdds(true, kind), ErrKeepUnmeasured) || s.keepAdds.enabled(kind) {
				t.Error("its adds can be switched on")
			}
			rcpt, err := s.AcquireForKeep(t.Context(), "served", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepRelease()}))
			if !errors.Is(err, ErrKeepAddsOff) || rcpt.Outcome != KeepUnsent {
				t.Errorf("an add: %v, %+v", err, rcpt)
			}
			if s.CanRestore("served") == nil || s.RestoreReady("served") == nil {
				t.Error("a whole account can be put back there")
			}
		})
	}
}

// A row that has both ways, no way to open, or questions for too few, switches nothing on.
func TestKeepGapOfAServingKind(t *testing.T) {
	for name, tc := range map[string]struct {
		row  keepPolicy
		fits bool
	}{
		"served":            {keepServingPolicy, true},
		"nothing opens it":  {keepPolicy{on: true, serves: 50}, false},
		"with items too":    {keepPolicy{on: true, serves: 50, lists: true, opens: true}, false},
		"with adds too":     {keepPolicy{on: true, serves: 50, adds: true, opens: true}, false},
		"49 in a question":  {keepPolicy{on: true, serves: 49, opens: true}, false},
		"one in a question": {keepPolicy{on: true, serves: 1, opens: true}, false},
	} {
		if err := keepGap(config.DebridPremiumize, tc.row); (err == nil) != tc.fits {
			t.Errorf("%s: %v", name, err)
		}
	}
}
