package debrid

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

const cleanupOwner = 44

// turn is what a change of the settings does.
func (r *cleanupRig) turn(on bool) {
	cfg := r.Config()
	cfg.AccountCleanup = on
	r.UpdateConfig(cfg)
}

// inLastLook runs do while the check right before the delete reads.
func (r *cleanupRig) inLastLook(p *CleanupPreview, do func()) {
	asked := 0
	src := p.sources.Held
	p.sources.Held = func(ctx context.Context, items []KeepRemoval) ([]bool, error) {
		if asked++; asked == 2 { // the first look comes after the record
			do()
		}
		return src(ctx, items)
	}
}

func (r *cleanupRig) previewed() *CleanupPreview {
	r.t.Helper()
	p, _, _, err := r.PreviewCleanup(r.t.Context(), "account", r.sources())
	if err != nil {
		r.t.Fatal(err)
	}
	return p
}

// stored is a backup that spoils what it was given: none of it is the preview's.
func stored(_ context.Context, o Observation, items []ObservedItem) error {
	clear(o.Rows)
	clear(o.Display)
	clear(items)
	return nil
}

// confirm goes the whole way an owner goes.
func (r *cleanupRig) confirm(p *CleanupPreview, chosen ...CleanupChoice) *CleanupPermit {
	r.t.Helper()
	token, _, err := p.Confirm(r.t.Context(), cleanupOwner, chosen)
	if err != nil {
		r.t.Fatal(err)
	}
	permit, err := p.Use(r.t.Context(), cleanupOwner, token, stored)
	if err != nil {
		r.t.Fatal(err)
	}
	return permit
}

// Without the switch and the owner's confirmation of this very row nothing is
// deleted, whoever calls and however far it had come.
func TestCleanupConfirmation(t *testing.T) {
	db := store.OpenTest(t)
	one := CleanupChoice{Row: 0, Ask: CleanupAskRemove}
	clock := func(r *cleanupRig, d time.Duration) {
		at := r.now().Add(d)
		r.stands.Store(&at)
	}
	token := func(r *cleanupRig, p *CleanupPreview) string {
		r.t.Helper()
		token, expires, err := p.Confirm(r.t.Context(), cleanupOwner, []CleanupChoice{one})
		if err != nil || token == "" || !expires.Equal(r.now().Add(cleanupConfirmLife)) {
			r.t.Fatal(token, expires, err)
		}
		return token
	}
	use := func(r *cleanupRig, p *CleanupPreview, owner int64, token string) error {
		permit, err := p.Use(r.t.Context(), owner, token, stored)
		if permit != nil {
			_, err = p.RemoveConfirmed(r.t.Context(), permit, 0)
		}
		return err
	}
	remove := func(r *cleanupRig, p *CleanupPreview, permit *CleanupPermit) error {
		_, err := p.RemoveConfirmed(r.t.Context(), permit, 0)
		return err
	}
	for i, tc := range []struct {
		name string
		want error
		try  func(r *cleanupRig) error
	}{
		{"off", ErrCleanupOff, func(r *cleanupRig) error {
			r.turn(false)
			_, _, _, err := r.PreviewCleanup(r.t.Context(), "account", r.sources())
			return err
		}},
		{"off after the preview", ErrCleanupOff, func(r *cleanupRig) error {
			p := r.previewed()
			r.turn(false)
			_, _, err := p.Confirm(r.t.Context(), cleanupOwner, []CleanupChoice{one})
			return err
		}},
		{"off after the confirmation was asked for", ErrCleanupOff, func(r *cleanupRig) error {
			p := r.previewed()
			sent := token(r, p)
			r.turn(false)
			return use(r, p, cleanupOwner, sent)
		}},
		{"off after the confirmation", ErrCleanupOff, func(r *cleanupRig) error {
			p := r.previewed()
			permit := r.confirm(p, one)
			r.turn(false)
			return remove(r, p, permit)
		}},
		{"off at the last look before the delete", ErrCleanupOff, func(r *cleanupRig) error {
			p := r.previewed()
			permit := r.confirm(p, one)
			asked := 0
			src := p.sources
			p.sources.DatabaseTime = func(ctx context.Context) (time.Time, error) {
				if asked++; asked == 1 { // the look after the record; the next one is where the delete leaves
					defer r.turn(false)
				}
				return src.DatabaseTime(ctx)
			}
			err := remove(r, p, permit)
			if asked != 1 {
				r.t.Errorf("asked %d times", asked)
			}
			return err
		}},
		{"off during the last look", ErrCleanupOff, func(r *cleanupRig) error {
			p := r.previewed()
			permit := r.confirm(p, one)
			r.inLastLook(p, func() { r.turn(false) })
			return remove(r, p, permit)
		}},
		{"off and on during the last look", ErrCleanupOff, func(r *cleanupRig) error {
			p := r.previewed()
			permit := r.confirm(p, one)
			r.inLastLook(p, func() { r.turn(false); r.turn(true) })
			return remove(r, p, permit)
		}},
		{"off and on after the confirmation", ErrCleanupOff, func(r *cleanupRig) error {
			p := r.previewed()
			permit := r.confirm(p, one)
			r.turn(false)
			r.turn(true)
			return remove(r, p, permit)
		}},
		{"off and on after the confirmation was asked for", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p := r.previewed()
			sent := token(r, p)
			r.turn(false)
			r.turn(true)
			return use(r, p, cleanupOwner, sent)
		}},
		{"off and on after the preview", ErrCleanupPreview, func(r *cleanupRig) error {
			p := r.previewed()
			r.turn(false)
			r.turn(true)
			_, _, err := p.Confirm(r.t.Context(), cleanupOwner, []CleanupChoice{one})
			return err
		}},
		{"no permit", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p := r.previewed()
			token(r, p)
			for _, permit := range []*CleanupPermit{nil, {}} {
				if err := remove(r, p, permit); !errors.Is(err, ErrCleanupUnconfirmed) {
					return err
				}
				if _, err := p.RemoveDuplicate(r.t.Context(), permit, 0); !errors.Is(err, ErrCleanupUnconfirmed) {
					return err
				}
			}
			return use(r, p, cleanupOwner, "")
		}},
		{"no choice was asked for", ErrCleanupUnconfirmed, func(r *cleanupRig) error { return use(r, r.previewed(), cleanupOwner, "x") }},
		{"another owner", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p := r.previewed()
			return use(r, p, cleanupOwner+1, token(r, p))
		}},
		{"expired", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p := r.previewed()
			sent := token(r, p)
			clock(r, cleanupConfirmLife)
			return use(r, p, cleanupOwner, sent)
		}},
		{"replaced by a newer choice", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p := r.previewed()
			sent := token(r, p)
			token(r, p)
			return use(r, p, cleanupOwner, sent)
		}},
		{"of another preview", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p, other := r.previewed(), r.previewed()
			if err := use(r, other, cleanupOwner, token(r, p)); !errors.Is(err, ErrCleanupUnconfirmed) {
				return err
			}
			return remove(r, other, r.confirm(p, one))
		}},
		{"of another row", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			r.copies = []*cleanupCopy{{id: "9", state: r.state, added: r.added}}
			p := r.previewed()
			return remove(r, p, r.confirm(p, CleanupChoice{Row: 1, Ask: CleanupAskRemove}))
		}},
		{"for a spare copy only", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			r.copies = []*cleanupCopy{{id: "9", state: r.state, added: r.added.Add(-time.Hour)}}
			p := r.previewed()
			return remove(r, p, r.confirm(p, CleanupChoice{Row: 0, Ask: CleanupAskSpare}))
		}},
		{"used", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p := r.previewed()
			sent := token(r, p)
			if permit, err := p.Use(r.t.Context(), cleanupOwner, sent, stored); err != nil || !slices.Equal(permit.Rows(), []CleanupChoice{one}) {
				return err
			}
			if _, _, err := p.Confirm(r.t.Context(), cleanupOwner, []CleanupChoice{one}); !errors.Is(err, ErrCleanupPreview) {
				r.t.Errorf("a used preview: %v", err)
			}
			return use(r, p, cleanupOwner, sent)
		}},
		{"used long ago", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p := r.previewed()
			permit := r.confirm(p, one)
			clock(r, cleanupPermitLife)
			return remove(r, p, permit)
		}},
		{"after its preview", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p := r.previewed()
			clock(r, cleanupPreviewLife-time.Minute)
			sent, expires, err := p.Confirm(r.t.Context(), cleanupOwner, []CleanupChoice{one})
			if err != nil || !expires.Equal(p.Expires()) {
				r.t.Fatal(expires, err)
			}
			clock(r, time.Minute)
			return use(r, p, cleanupOwner, sent)
		}},
		{"an old preview", ErrCleanupPreview, func(r *cleanupRig) error {
			p := r.previewed()
			clock(r, cleanupPreviewLife)
			_, _, err := p.Confirm(r.t.Context(), cleanupOwner, []CleanupChoice{one})
			return err
		}},
		{"no backup", ErrCleanupBackup, func(r *cleanupRig) error {
			p := r.previewed()
			sent := token(r, p)
			permit, err := p.Use(r.t.Context(), cleanupOwner, sent, func(_ context.Context, o Observation, items []ObservedItem) error {
				if len(items) != 1 || items[0] != p.reading.Rows[0] || o.AccountFP != p.reading.AccountFP {
					r.t.Errorf("backs up %v", items)
				}
				return errCleanupTest
			})
			if permit != nil || !errors.Is(err, errCleanupTest) {
				r.t.Error(permit, err)
			}
			if again := use(r, p, cleanupOwner, sent); !errors.Is(again, ErrCleanupUnconfirmed) {
				r.t.Errorf("the token is good after a failed backup: %v", again)
			}
			return err
		}},
		{"no way to back up", ErrCleanupUnconfirmed, func(r *cleanupRig) error {
			p := r.previewed()
			_, err := p.Use(r.t.Context(), cleanupOwner, token(r, p), nil)
			return err
		}},
	} {
		for k, kind := range cleanupKinds {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				r := newCleanupRig(t, db, kind, 60000+100*i+10*k)
				clock(r, 0) // it stands still
				if err := tc.try(r); !errors.Is(err, tc.want) || r.deletes != 0 || len(r.removed) != 0 {
					t.Fatalf("%v, want %v; %d deletes", err, tc.want, r.deletes)
				}
			})
		}
	}
}

// A second account with the id of the first one, set up after the preview: nobody
// can tell which one was meant.
func TestCleanupSecondAccount(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridTorBox, 69000)
	p := r.previewed()
	permit := r.confirm(p, CleanupChoice{Row: 0, Ask: CleanupAskRemove})
	other := r.entryByID("login")
	cfg := other.config()
	cfg.ID = "account"
	other.cfg.Store(&cfg)
	if _, err := p.RemoveConfirmed(t.Context(), permit, 0); !errors.Is(err, ErrAccountAmbiguous) || r.deletes != 0 {
		t.Fatalf("%v, %d deletes", err, r.deletes)
	}
}

// Off is answered only when no delete is under way: one that has left is waited
// for, as long as the caller does.
func TestCleanupSettled(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridTorBox, 69005)
	p := r.previewed()
	permit := r.confirm(p, CleanupChoice{Row: 0, Ask: CleanupAskRemove})
	r.onDelete = func() {
		r.turn(false)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := r.CleanupSettled(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("before the answer: %v", err)
		}
	}
	if res, err := p.RemoveConfirmed(t.Context(), permit, 0); res.Outcome != CleanupRemoved || err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	if err := r.CleanupSettled(t.Context()); err != nil {
		t.Error(err)
	}
}

// The server's log is read by more people than the owner.
func TestCleanupLogNamesNothing(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridTorBox, 69010)
	var log strings.Builder
	r.log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p := r.previewed()
	if res, err := p.RemoveConfirmed(t.Context(), r.confirm(p, CleanupChoice{Row: 0, Ask: CleanupAskRemove}), 0); res.Outcome != CleanupRemoved || err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	if got := log.String(); !strings.Contains(got, "removed by the owner") || strings.Contains(got, r.hash) {
		t.Error(got)
	}
}

// What the owner sets aside for a row is that it was used before, and nothing
// else: every other reason keeps the item as it did.
func TestCleanupUsedSetAside(t *testing.T) {
	db := store.OpenTest(t)
	serial, aside := 70000, 0
	for _, kind := range cleanupKinds {
		for _, tc := range cleanupCases() {
			serial += 10
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				r := newCleanupRig(t, db, kind, serial)
				tc.use(r)
				p, _, uses, err := r.PreviewCleanup(t.Context(), "account", r.sources())
				if tc.err != nil {
					if !errors.Is(err, tc.err) {
						t.Fatal(err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				used := tc.why == CleanupUsedBefore || tc.why == CleanupKeptBefore
				if uses[0].OnlyUsed() != used {
					t.Fatalf("shown as %v", uses[0].Reasons)
				}
				var no *CleanupChoiceError
				if used {
					// Not without the owner's word for it.
					if _, _, err := p.Confirm(t.Context(), cleanupOwner, []CleanupChoice{{Row: 0, Ask: CleanupAskRemove}}); !errors.As(err, &no) || len(no.Rows) != 1 || !slices.Contains(no.Rows[0].Reasons, tc.why) {
						t.Fatalf("%v", err)
					}
				}
				choice := CleanupChoice{Row: 0, Ask: CleanupAskRemove, Used: true}
				if _, _, err := p.Confirm(t.Context(), cleanupOwner, []CleanupChoice{choice}); used {
					if err != nil {
						t.Fatal(err)
					}
				} else if !errors.As(err, &no) || !no.Rows[0].NotUsed || tc.why != "" && !slices.Contains(no.Rows[0].Reasons, tc.why) {
					t.Fatalf("%v, want %q and that it was not used", err, tc.why)
				}
				// The removal asks again, whatever the choice was checked against.
				res, err := p.RemoveConfirmed(t.Context(), p.permitted(choice), 0)
				if goes := used || tc.why == ""; (res.Outcome == CleanupRemoved) != goes || err != nil || (r.deletes == 1) != goes {
					t.Fatalf("%+v %v, %d deletes", res, err, r.deletes)
				}
				if used {
					aside++
				}
			})
		}
	}
	if aside == 0 {
		t.Fatal("no case was used before")
	}
	// It is the row's own word, and what comes up meanwhile counts.
	for name, tc := range map[string]struct {
		set, later func(*cleanupRig)
		choice     CleanupChoice
		want       []CleanupReason
	}{
		"used meanwhile": {func(*cleanupRig) {}, func(r *cleanupRig) { r.claim("gone", purposeTrial, claimAcked, "ready", "", r.id, r.hash) },
			CleanupChoice{Ask: CleanupAskRemove}, []CleanupReason{CleanupUsedBefore}},
		"kept meanwhile": {func(r *cleanupRig) { r.claim("gone", purposeTrial, claimAcked, "ready", "", r.id, r.hash) },
			func(r *cleanupRig) { r.keep = func(KeepRemoval) (bool, error) { return true, nil } },
			CleanupChoice{Ask: CleanupAskRemove, Used: true}, []CleanupReason{CleanupKept}},
		"another copy kept meanwhile": {func(r *cleanupRig) { r.claim("gone", purposeTrial, claimAcked, "ready", "", r.id, r.hash) },
			func(r *cleanupRig) { r.keep = func(i KeepRemoval) (bool, error) { return !i.ThisItem, nil } },
			CleanupChoice{Ask: CleanupAskRemove, Used: true}, []CleanupReason{CleanupKept}},
	} {
		t.Run(name, func(t *testing.T) {
			serial += 10
			r := newCleanupRig(t, db, config.DebridTorBox, serial)
			tc.set(r)
			p := r.previewed()
			permit := r.confirm(p, tc.choice)
			tc.later(r)
			if res, err := p.RemoveConfirmed(t.Context(), permit, 0); res.Outcome != CleanupSkipped || !slices.Equal(res.Reasons, tc.want) || err != nil || r.deletes != 0 {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

// A choice that cannot be done as asked is refused whole, and says for each such
// row why.
func TestCleanupChoice(t *testing.T) {
	db := store.OpenTest(t)
	r := newCleanupRig(t, db, config.DebridTorBox, 80000)
	many := r.previewed()
	many.uses, many.results, many.reading.Rows = make([]CleanupUse, CleanupChoiceMax+1), make([]CleanupResult, CleanupChoiceMax+1), nil
	var each []CleanupChoice
	for i := range many.uses {
		many.reading.Rows = append(many.reading.Rows, ObservedItem{Kind: ObservedTorrent, ID: fmt.Sprint(i), Hash: fmt.Sprintf("%040x", i), State: ObservedFinished})
		each = append(each, CleanupChoice{Row: i, Ask: CleanupAskRemove})
	}
	if rows, err := many.choose(each[1:]); err != nil || len(rows) != CleanupChoiceMax {
		t.Errorf("as many as one confirmation covers: %d %v", len(rows), err)
	}
	if _, err := many.choose(each); !errors.Is(err, ErrCleanupChoice) {
		t.Errorf("one more: %v", err)
	}
	// Where copies can have different files the other one may lack some of this one's.
	real := newCleanupRig(t, db, config.DebridRealDebrid, 81000)
	real.copies = []*cleanupCopy{{id: "91", state: real.state, added: real.added.Add(-time.Hour)}}
	for _, row := range []int{0, 1} {
		if _, err := real.previewed().choose([]CleanupChoice{{Row: row, Ask: CleanupAskLast}}); err != nil {
			t.Errorf("row %d as the last, on Real-Debrid: %v", row, err)
		}
	}
	// Three copies of one torrent. The oldest stays.
	r.copies = []*cleanupCopy{{id: "91", state: r.state, added: r.added.Add(-time.Hour)}, {id: "92", state: r.state, added: r.added}}
	const stays = 1
	remove := func(rows ...int) (out []CleanupChoice) {
		for _, i := range rows {
			out = append(out, CleanupChoice{Row: i, Ask: CleanupAskRemove})
		}
		return out
	}
	ask := func(row int, ask CleanupAsk) CleanupChoice { return CleanupChoice{Row: row, Ask: ask} }
	for name, tc := range map[string]struct {
		chosen   []CleanupChoice
		order    []int // removed in this order; nil: refused
		last     []int // refused as the last copy
		stays    []int // refused as the copy that stays
		needless []int // refused since another copy stays
	}{
		"nothing":                             {},
		"no such row":                         {chosen: remove(3)},
		"below the first":                     {chosen: remove(-1)},
		"twice":                               {chosen: remove(0, 0)},
		"an unknown ask":                      {chosen: []CleanupChoice{ask(0, "")}},
		"one of them":                         {chosen: remove(1), order: []int{1}},
		"all":                                 {chosen: remove(2, 0, 1), last: []int{1}},
		"all, one of them as the last":        {chosen: []CleanupChoice{ask(2, CleanupAskLast), ask(0, CleanupAskRemove), ask(1, CleanupAskRemove)}, order: []int{0, 1, 2}},
		"as the last, while others stay":      {chosen: []CleanupChoice{ask(0, CleanupAskLast)}, needless: []int{0}},
		"two of three, one as the last":       {chosen: []CleanupChoice{ask(0, CleanupAskRemove), ask(2, CleanupAskLast)}, needless: []int{2}},
		"the spares":                          {chosen: []CleanupChoice{ask(2, CleanupAskSpare), ask(0, CleanupAskSpare)}, order: []int{2, 0}},
		"a spare that stays":                  {chosen: []CleanupChoice{ask(stays, CleanupAskSpare)}, stays: []int{stays}},
		"the spares and the one that stays":   {chosen: []CleanupChoice{ask(0, CleanupAskSpare), ask(2, CleanupAskSpare), ask(stays, CleanupAskRemove)}, last: []int{stays}},
		"the spares, and last what stays too": {chosen: []CleanupChoice{ask(stays, CleanupAskLast), ask(0, CleanupAskSpare), ask(2, CleanupAskSpare)}, order: []int{0, 2, stays}},
	} {
		p := r.previewed()
		_, _, err := p.Confirm(t.Context(), cleanupOwner, tc.chosen)
		var got []int
		if p.asked != nil {
			for _, c := range p.asked.rows {
				got = append(got, c.Row)
			}
		}
		if (err == nil) != (tc.order != nil) || err != nil && !errors.Is(err, ErrCleanupChoice) || !slices.Equal(got, tc.order) {
			t.Errorf("%s: %v in the order %v, want %v", name, err, got, tc.order)
		}
		var last, stay, needless []int
		if no := new(CleanupChoiceError); errors.As(err, &no) {
			for _, row := range no.Rows {
				if row.LastCopy {
					last = append(last, row.Row)
				}
				if row.NotLast {
					needless = append(needless, row.Row)
				}
				if slices.Contains(row.Reasons, CleanupStays) {
					stay = append(stay, row.Row)
				}
			}
		}
		if !slices.Equal(last, tc.last) || !slices.Equal(stay, tc.stays) || !slices.Equal(needless, tc.needless) {
			t.Errorf("%s: refused as last %v, as staying %v, since another stays %v", name, last, stay, needless)
		}
	}
	// A torrent that is there once is an ordinary removal.
	r.copies = nil
	for _, how := range []CleanupAsk{CleanupAskRemove, CleanupAskLast} {
		if permit := r.confirm(r.previewed(), ask(0, how)); len(permit.Rows()) != 1 {
			t.Error("one item", permit)
		}
	}
	if r.deletes != 0 {
		t.Errorf("%d deletes", r.deletes)
	}
}

// A removal has its own data: what a confirmation reads beside it does not
// change. The race detector is what looks here.
func TestCleanupConfirmBesideRemoval(t *testing.T) {
	r := newCleanupRig(t, store.OpenTest(t), config.DebridTorBox, 80500)
	r.copies = []*cleanupCopy{{id: "95", state: r.state, added: r.added.Add(-time.Hour)}}
	p := r.previewed()
	one := []CleanupChoice{{Row: 0, Ask: CleanupAskRemove}}
	permit := r.confirm(p, one...)
	r.keep = func(KeepRemoval) (bool, error) { return true, nil } // it is skipped, for a reason the preview did not show
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			if _, err := p.choose(one); err != nil {
				t.Error(err)
			}
			p.CopyStays(one)
			p.Over(r.now())
		}
	}()
	res, err := p.RemoveConfirmed(t.Context(), permit, 0)
	<-done
	if res.Outcome != CleanupSkipped || err != nil || p.uses[0].Protected() {
		t.Fatalf("%+v %v, the preview shows %v", res, err, p.uses[0].Reasons)
	}
}

// An owner's whole way with the simulated providers: every copy of one torrent,
// the last one by its own word.
func TestCleanupConfirmedRun(t *testing.T) {
	db := store.OpenTest(t)
	for k, kind := range cleanupKinds {
		t.Run(kind, func(t *testing.T) {
			r := newCleanupRig(t, db, kind, 81000+10*k)
			other := &cleanupCopy{id: fmt.Sprint(81005 + 10*k), state: r.state, added: r.added.Add(-time.Hour)}
			r.copies = []*cleanupCopy{other}
			r.claim("gone", purposeTrial, claimAcked, "ready", "", r.id, r.hash)
			p := r.previewed()
			permit := r.confirm(p, CleanupChoice{Row: 1, Ask: CleanupAskLast, Used: true}, CleanupChoice{Row: 0, Ask: CleanupAskRemove, Used: true})
			for i, c := range permit.Rows() {
				if res, err := p.RemoveConfirmed(t.Context(), permit, c.Row); res.Outcome != CleanupRemoved || err != nil || len(r.removed) != i+1 {
					t.Fatalf("row %d: %+v %v, removed %v", c.Row, res, err, r.removed)
				}
			}
			if !slices.Equal(r.removed, []string{r.id, other.id}) {
				t.Fatal(r.removed)
			}
		})
	}
}
