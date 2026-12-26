package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestKeepLeavesHintReservationForPlay(t *testing.T) {
	c := &searchCaller{}
	h := newSearchHints(c, &fakeClock{t: time.Unix(1_800_000_000, 0)}, "plugin")
	ctx := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
	h.SearchCacheHints(ctx, "movie:1", searchCands, func(map[string][]string) {})
	if !h.SearchReady("movie:1") || len(c.calls()) != 0 {
		t.Fatal("Keep reserved playback hint")
	}
	h.askSearch(t, "movie:1")
	if len(c.calls()) != 1 {
		t.Fatal("playback hint suppressed")
	}
}
func TestKeepSearchAllowance(t *testing.T) {
	for _, name := range []string{"searchPerHour", "dailySearches", "searches"} {
		t.Run(name, func(t *testing.T) {
			s := NewStreamSources(nil)
			reserve := func(context.Context, string) error { return nil }
			clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
			s.now = clock.now
			r := plugins.Record{ID: "plugin"}
			if err := json.Unmarshal([]byte(`{"ether":{"contributes":{"source":{"limits":{"`+name+`":3}}}}}`), &r.Manifest); err != nil {
				t.Fatal(err)
			}
			keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
			play := core.WithExplicitPlay(t.Context())
			for _, tc := range []struct {
				ctx     context.Context
				allowed bool
			}{{keep, true}, {keep, false}, {play, true}, {play, true}, {play, false}} {
				err := s.spendSearch(tc.ctx, r, reserve)
				if tc.allowed && err != nil || !tc.allowed && !errors.Is(err, core.ErrBudgetExhausted) {
					t.Fatalf("keep=%t allowed=%t err=%v", core.KeepWork(tc.ctx), tc.allowed, err)
				}
				clock.add(time.Minute)
			}
			clock.add(24 * time.Hour)
			for range 3 {
				if err := s.spendSearch(play, r, reserve); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.spendSearch(keep, r, reserve); !errors.Is(err, core.ErrBudgetExhausted) {
				t.Fatal("combined limit", err)
			}
		})
	}
}

// A list of titles leaves a fifth of what Keep may use of a plugin's day. Where that is
// nothing, it never asks.
func TestKeepListSearchesShare(t *testing.T) {
	for _, tc := range []struct{ daily, slow, list, keep int }{{20, 5, 8, 10}, {3, 0, 0, 1}, {1, 0, 0, 0}} {
		s := NewStreamSources(nil)
		clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
		s.now = clock.now
		r := plugins.Record{ID: "plugin"}
		if err := json.Unmarshal(fmt.Appendf(nil, `{"ether":{"contributes":{"source":{"limits":{"dailySearches":%d}}}}}`, tc.daily), &r.Manifest); err != nil {
			t.Fatal(err)
		}
		keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
		n := 0
		for _, turn := range []struct {
			ctx  context.Context
			want int
		}{{core.WithSlowList(keep), tc.slow}, {core.WithListSearch(keep), tc.list}, {keep, tc.keep}} {
			var err error
			for ; n <= tc.daily; n++ {
				if err = s.spendSearch(turn.ctx, r, func(context.Context, string) error { return nil }); err != nil {
					break
				}
				clock.add(time.Minute)
			}
			var share *core.KeepShareError
			var never *core.KeepPolicyError
			if turn.want == 0 {
				if n != 0 || !errors.As(err, &never) || never.Kind != core.KeepCoverageSourceLimit {
					t.Errorf("%d a day: %d searches, %v", tc.daily, n, err)
				}
				continue
			}
			if n != turn.want || !errors.As(err, &share) {
				t.Errorf("%d a day: refused after %d, want %d: %v", tc.daily, n, turn.want, err)
			}
		}
	}
}

// When a plugin's hour or day is used up, whoever did it, a list of titles hears when there is
// room again, as if it was Keep's share. The rest of Keep hears what it did before.
func TestKeepListWaitsForRoom(t *testing.T) {
	for limits, wait := range map[string]time.Duration{`"dailySearches":4`: 24 * time.Hour, `"searchPerHour":4`: time.Hour} {
		s := NewStreamSources(nil)
		clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
		s.now = clock.now
		r := plugins.Record{ID: "plugin"}
		if err := json.Unmarshal(fmt.Appendf(nil, `{"ether":{"contributes":{"source":{"limits":{%s}}}}}`, limits), &r.Manifest); err != nil {
			t.Fatal(err)
		}
		sent := func(context.Context, string) error { return nil }
		for range 4 {
			if err := s.spendSearch(t.Context(), r, sent); err != nil {
				t.Fatal(err)
			}
		}
		keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
		var share *core.KeepShareError
		if err := s.spendSearch(keep, r, sent); !errors.Is(err, core.ErrBudgetExhausted) || errors.As(err, &share) {
			t.Errorf("%s: Keep hears %v", limits, err)
		}
		if err := s.spendSearch(core.WithListSearch(keep), r, sent); !errors.As(err, &share) || !share.Until.Equal(clock.now().Add(wait+time.Second)) {
			t.Errorf("%s: a list hears %v, %+v", limits, err, share)
		}
	}
}

// A search with few requests has four fifths of Keep's half of a plugin's day, as far as
// the rest of Keep has not used it, and is told when there is room again. Where that half
// is nothing, it never asks.
func TestKeepFewSearchesShare(t *testing.T) {
	for _, tc := range []struct{ daily, few, keep int }{{100, 40, 10}, {12, 4, 2}, {4, 1, 1}, {3, 0, 1}, {1, 0, 0}} {
		s := NewStreamSources(nil)
		clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
		s.now = clock.now
		r := plugins.Record{ID: "plugin"}
		if err := json.Unmarshal(fmt.Appendf(nil, `{"ether":{"contributes":{"source":{"limits":{"dailySearches":%d}}}}}`, tc.daily), &r.Manifest); err != nil {
			t.Fatal(err)
		}
		keep := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
		first := clock.now()
		for _, turn := range []struct {
			ctx  context.Context
			want int
		}{{core.WithFewRequests(keep), tc.few}, {core.WithListSearch(keep), 0}, {keep, tc.keep}} {
			n := 0
			var err error
			for ; n <= tc.daily; n++ {
				if err = s.spendSearch(turn.ctx, r, func(context.Context, string) error { return nil }); err != nil {
					break
				}
				clock.add(time.Minute)
			}
			var share *core.KeepShareError
			var never *core.KeepPolicyError
			if tc.few == 0 {
				if (core.FewRequests(turn.ctx) || core.ListSearch(turn.ctx)) && (n != 0 || !errors.As(err, &never) || never.Kind != core.KeepCoverageSourceLimit) {
					t.Errorf("%d a day: %d searches, %v", tc.daily, n, err)
				}
				continue
			}
			if n != turn.want || !errors.As(err, &share) || !share.Until.Equal(first.Add(24*time.Hour+time.Second)) {
				t.Errorf("%d a day: %d searches, want %d: %v", tc.daily, n, turn.want, err)
			}
		}
	}
}

// When a plugin can be searched again is one answer, whoever used up which of its limits:
// the refusal says the time that the next automatic search waits for.
func TestKeepSearchFreeAgain(t *testing.T) {
	keep := core.WithFewRequests(core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep)))
	play := core.WithExplicitPlay(t.Context())
	reserve := func(context.Context, string) error { return nil }
	person := core.WithKeptBackground(core.WithIndexerPurpose(t.Context(), core.IndexerPurposeKeep))
	for _, limits := range []string{`"searchPerHour":1`, `"searches":1`, `"dailySearches":1`} {
		s := NewStreamSources(nil)
		r := plugins.Record{ID: "plugin"}
		if err := json.Unmarshal([]byte(`{"ether":{"contributes":{"source":{"limits":{`+limits+`}}}}}`), &r.Manifest); err != nil {
			t.Fatal(err)
		}
		for _, used := range []bool{false, true} { // by a play
			var never *core.KeepPolicyError
			if err := s.spendSearch(person, r, reserve); !errors.As(err, &never) {
				t.Errorf("%s, used up %v: a person's title: %v", limits, used, err)
			}
			_ = s.spendSearch(play, r, reserve)
		}
	}
	for _, tc := range []struct {
		limits string
		by     context.Context
		after  time.Duration // from the first search, or never
	}{
		{`"dailySearches":4`, play, 24 * time.Hour},
		{`"dailySearches":4`, keep, 24 * time.Hour},
		{`"searchPerHour":4`, play, time.Hour},
		{`"searchPerHour":4`, keep, time.Hour},
		{`"searches":2`, play, time.Hour},
		{`"dailySearches":4,"searchPerHour":4`, play, 24 * time.Hour},
		{`"searchPerHour":1`, keep, 0},
		{`"searches":1`, keep, 0},
		{`"dailySearches":3`, keep, 0},
	} {
		s := NewStreamSources(nil)
		clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
		s.now = clock.now
		r := plugins.Record{ID: "plugin"}
		if err := json.Unmarshal([]byte(`{"ether":{"contributes":{"source":{"limits":{`+tc.limits+`}}}}}`), &r.Manifest); err != nil {
			t.Fatal(err)
		}
		first := clock.now()
		for s.spendSearch(tc.by, r, reserve) == nil {
		}
		err := s.spendSearch(keep, r, reserve)
		var never *core.KeepPolicyError
		if tc.after == 0 {
			if !errors.As(err, &never) {
				t.Errorf("%s: %v", tc.limits, err)
			}
			continue
		}
		at := first.Add(tc.after + time.Second)
		want := newznab.SpentUntil(at, core.ErrBudgetExhausted)
		if core.KeepWork(tc.by) {
			want = &core.KeepShareError{Kind: core.KeepCoverageSourceShare, Until: at, Err: core.ErrBudgetExhausted}
		}
		if next := s.usageForLocked(r.ID).keepFreeAt(keep, parseLimits(r.Manifest), clock.now()); !reflect.DeepEqual(err, want) || !next.Equal(at) {
			t.Errorf("%s: %#v, and the next search waits for %s, want %s", tc.limits, err, next, at)
		}
	}
}
