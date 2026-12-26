package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// The leader reads what former profiles lead to from the settings as they are, the
// store what is gone. The leader is woken when a name comes or goes, and once by each edit of
// the profiles for the titles that wait for a full account.
func TestKeptProfileNames(t *testing.T) {
	a := newKeptApp(t)
	ctx, s := t.Context(), a.keepRunner.Store
	name := a.cfg.Read().Quality.Profiles[0].Name
	if _, err := s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1), Profile: name}, keep.Reason{Reason: "owner", Source: "1"}); err != nil {
		t.Fatal(err)
	}
	woken := 0
	defer s.OnChange(func(context.Context) { woken++ })()
	gone := func() int {
		t.Helper()
		out, err := s.ProfilesGone(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(out)
	}
	save := func(edit func(*config.Quality)) {
		t.Helper()
		if err := a.cfg.Update(func(c *config.Config) error { edit(&c.Quality); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.keepRunner.Profiles()) != 0 || gone() != 0 {
		t.Fatal("something to move at first")
	}
	save(func(q *config.Quality) { q.Profiles[0].MaxHeight = 720 })
	if woken != 1 { // the titles that wait for a full account search by the rules of now
		t.Errorf("woken %d times by another height", woken)
	}
	save(func(q *config.Quality) { q.Profiles[0].Name = "Other" })
	if woken != 3 || gone() != 1 { // for these, and for the name
		t.Errorf("woken %d times, %d gone", woken, gone())
	}
	save(func(q *config.Quality) { q.FormerProfiles = []config.FormerProfile{{From: name, To: "Other"}} })
	if want := []keep.ProfileMove{{From: name, To: "Other"}}; woken != 5 || gone() != 0 || !slices.Equal(a.keepRunner.Profiles(), want) {
		t.Errorf("woken %d times, %d gone, %v", woken, gone(), a.keepRunner.Profiles())
	}
}

// An import of profiles settles the names like any other save: one that comes back ends
// its entry, after the titles that had it have the other one.
func TestImportedProfileNameComesBack(t *testing.T) {
	a := newKeptApp(t)
	ctx, s := t.Context(), a.keepRunner.Store
	second := core.QualityProfile{Name: "Other"}
	name := a.cfg.Read().Quality.Profiles[0].Name
	if err := a.cfg.Update(func(c *config.Config) error {
		second.MaxHeight, second.MinHeight = c.Quality.Profiles[0].MaxHeight, c.Quality.Profiles[0].MinHeight
		c.Quality.Profiles = append(c.Quality.Profiles[1:], second)
		c.Quality.Rules, c.Quality.Default, c.Quality.DefaultAway = nil, "Other", ""
		c.Quality.FormerProfiles = []config.FormerProfile{{From: name, To: "Other"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	k, err := s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1), Profile: name}, keep.Reason{Reason: "owner", Source: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.saveValidated(func(c *config.Config) error {
		c.Quality.Profiles = append(c.Quality.Profiles, core.QualityProfile{Name: name, MaxHeight: second.MaxHeight, MinHeight: second.MinHeight})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if k, err = s.Get(ctx, k.ID); err != nil || k.Profile != "Other" || len(a.cfg.Read().Quality.FormerProfiles) != 0 {
		t.Errorf("%s, %+v, %v", k.Profile, a.cfg.Read().Quality.FormerProfiles, err)
	}
	// And one that takes a name away that is in use is refused in words.
	err = a.saveValidated(func(c *config.Config) error {
		c.Quality.Profiles = slices.DeleteFunc(c.Quality.Profiles, func(p core.QualityProfile) bool { return p.Name == "Other" })
		c.Quality.Default = name
		return nil
	})
	if !errors.Is(err, resolver.ErrImportRejected) || !strings.Contains(err.Error(), `"Other" (1 film or episode)`) {
		t.Error(err)
	}
}

// Such a save has the kept titles follow a rename at once, as one of the settings does.
func TestImportedRenameIsFollowed(t *testing.T) {
	a := newKeptApp(t)
	ctx, s := t.Context(), a.keepRunner.Store
	name := a.cfg.Read().Quality.Profiles[0].Name
	k, err := s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1), Profile: name}, keep.Reason{Reason: "owner", Source: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.saveValidated(func(c *config.Config) error {
		c.Quality.Profiles[0].Name = "Other"
		c.Quality.Rules, c.Quality.Default, c.Quality.DefaultAway = nil, "Other", ""
		c.Quality.FormerProfiles = []config.FormerProfile{{From: name, To: "Other", Renamed: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if k, err = s.Get(ctx, k.ID); err != nil || k.Profile != "Other" {
		t.Errorf("%q, %v", k.Profile, err)
	}
}
