package admin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// Kept titles store the name of their profile. So a save may not take a name away that
// they have without saying which profile they get (config.FormerProfile).

// profileUseTime bounds what a save waits for Keep.
const profileUseTime = 10 * time.Second

var (
	// errProfileUse asks for the counts before a save that takes a name away, or that
	// makes a former one a profile again, can be judged.
	errProfileUse = errors.New("admin: what is kept with the profiles is not known yet")
	// errProfileUnread refuses it when they cannot be read.
	errProfileUnread = errors.New("admin: what is kept with the profiles cannot be read")
)

// profileInUse refuses a save that takes away names that are in use.
type profileInUse struct{ uses []keep.ProfileUse }

func (e *profileInUse) Error() string {
	parts := make([]string, len(e.uses))
	for i, u := range e.uses {
		parts[i] = fmt.Sprintf("%q (%s)", u.Name, profileUseText(u))
	}
	return "These quality profiles would be gone, and titles are kept with them: " + strings.Join(parts, ", ") + ". Nothing was saved. Choose the profile that those titles get instead. If this page does not ask for one, reload it."
}

func profileUseText(u keep.ProfileUse) string {
	var out []string
	for _, n := range []struct {
		n         int
		one, many string
	}{{u.Titles, "film or episode", "films and episodes"}, {u.Shows, "show", "shows"}, {u.Imports, "title of an import", "titles of an import"}} {
		if n.n == 1 {
			out = append(out, "1 "+n.one)
		} else if n.n > 1 {
			out = append(out, fmt.Sprintf("%d %s", n.n, n.many))
		}
	}
	return strings.Join(out, ", ")
}

// versionInUse refuses a save that takes away versions that titles are kept in.
type versionInUse struct {
	uses  []keep.VersionUse
	names map[string]string
}

func (e *versionInUse) Error() string {
	parts, imports := make([]string, len(e.uses)), ""
	for i, u := range e.uses {
		what := profileUseText(keep.ProfileUse{Titles: u.Films + u.Episodes, Shows: u.Shows})
		if u.Importing > 0 {
			what = strings.TrimPrefix(what+", an import that is running", ", ")
			imports = " Wait for the import to end, or stop it at its connection."
		}
		parts[i] = fmt.Sprintf("%q (%s)", e.names[u.ID], cmp.Or(what, "episodes of shows"))
	}
	return "Titles are still kept in versions that would be gone: " + strings.Join(parts, ", ") + ". Nothing was saved. Take the version from them first." + imports + " If this page does not show it, reload it."
}

// ProfileMoves is what kept titles with a former profile's name get in its place.
func ProfileMoves(c config.Config) (out []keep.ProfileMove) {
	for _, f := range c.Quality.Leading() {
		out = append(out, keep.ProfileMove{From: f.From, To: f.To, Renamed: f.Renamed})
	}
	return out
}

func (h *Handler) keepStore() *keep.Store {
	if h.deps.Kept == nil {
		return nil
	}
	return h.deps.Kept.Store
}

// ProfileNames is the one step by which a save settles the names of the quality
// profiles. Whoever writes them saves through it: the settings API, an import of
// profiles, their sync and the assistant.
type ProfileNames struct {
	Store *keep.Store // nil: nothing is kept
}

// ProfileCounts is what is kept with each profile once the moves of the settings it was
// asked for are finished.
type ProfileCounts struct {
	asked bool
	moves []keep.ProfileMove
	uses  map[string]keep.ProfileUse
	// versions is what is kept in each further version, asked for only where one goes.
	versions map[string]keep.VersionUse
	gone     bool
}

// Save runs try, which edits the settings and calls Settle in that same write. When
// Settle needs the counts, nothing is written; they are read outside the lock of the
// settings, and try runs again.
func (n ProfileNames) Save(try func(*ProfileCounts) error) error {
	var counts ProfileCounts
	for range 3 {
		err := try(&counts)
		if !errors.Is(err, errProfileUse) {
			return err
		}
		if err := n.count(&counts); err != nil {
			return fmt.Errorf("%w: %w", errProfileUnread, err)
		}
	}
	return errProfileUnread // the settings change all the time
}

// count finishes the moves and counts then. They are those of the settings that the
// save has read: on a cluster this server may not have them itself yet.
func (n ProfileNames) count(c *ProfileCounts) error {
	c.asked, c.uses = true, map[string]keep.ProfileUse{}
	if n.Store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), profileUseTime)
	defer cancel()
	if err := n.Store.MoveProfiles(ctx, c.moves); err != nil {
		return err
	}
	uses, err := n.Store.ProfileUses(ctx)
	for _, u := range uses {
		c.uses[u.Name] = u
	}
	if err != nil || !c.gone {
		return err
	}
	c.versions = map[string]keep.VersionUse{}
	versions, err := n.Store.VersionUses(ctx)
	for _, u := range versions {
		c.versions[u.ID] = u
	}
	return err
}

// Settle watches the names of a save that is about to replace prev with next.
func (c *ProfileCounts) Settle(next *config.Config, prev config.Config) ([]FieldError, error) {
	if slices.ContainsFunc(next.Quality.Profiles, func(p core.QualityProfile) bool { return strings.TrimSpace(p.Name) == "" }) {
		return nil, nil // the validation refuses it, at its field
	}
	lost, back, err := next.SettleFormerProfiles(prev)
	var bad *config.ProfileNameError
	if errors.As(err, &bad) {
		return []FieldError{{Field: fmt.Sprintf("quality.formerProfiles[%d].%s", bad.Index, bad.Field), Message: bad.Message}}, nil
	} else if err != nil {
		return nil, err
	}
	gone := goneVersions(prev.Keep, next.Keep)
	if len(lost)+len(back)+len(gone) == 0 {
		return nil, nil
	}
	if moves := ProfileMoves(prev); !c.asked || !slices.Equal(moves, c.moves) || len(gone) > 0 && !c.gone {
		c.moves, c.gone = moves, len(gone) > 0
		return nil, errProfileUse
	}
	if refused := (&versionInUse{names: prev.Keep.VersionNames()}); len(gone) > 0 {
		for _, id := range gone {
			if u, ok := c.versions[id]; ok {
				refused.uses = append(refused.uses, u)
			}
		}
		if len(refused.uses) > 0 {
			return nil, refused
		}
	}
	var refused profileInUse
	for _, name := range lost {
		if u, ok := c.uses[name]; ok {
			refused.uses = append(refused.uses, u)
		}
	}
	if len(refused.uses) > 0 {
		return nil, &refused
	}
	for _, name := range back {
		if _, ok := c.uses[name]; ok {
			return nil, errProfileUnread // written just now with the old name: it would get the new profile
		}
	}
	return nil, nil
}

// goneVersions are the ids of the further versions that prev has and next has not.
func goneVersions(prev, next config.Keep) (ids []string) {
	for _, v := range prev.Further() {
		if !slices.ContainsFunc(next.Versions, func(n config.KeepVersion) bool { return n.ID == v.ID }) {
			ids = append(ids, v.ID)
		}
	}
	return ids
}

const profileUnreadText = "Ether cannot tell just now what is kept with a quality profile or in a version that goes or comes back. Nothing was saved. Try again shortly."

// ProfileRefusal is the words of a save that the names refuse, or empty.
func ProfileRefusal(err error) string {
	var used *profileInUse
	var kept *versionInUse
	switch {
	case errors.As(err, &used):
		return used.Error()
	case errors.As(err, &kept):
		return kept.Error()
	case errors.Is(err, errProfileUnread):
		return profileUnreadText
	}
	return ""
}

// Follow gives kept titles the profile that took the place of theirs, after a save that
// left c. With an error it could not be done now, and Keep's leader does it.
func (n ProfileNames) Follow(c config.Config) error {
	if n.Store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), profileUseTime)
	defer cancel()
	return n.Store.MoveProfiles(ctx, ProfileMoves(c))
}

// moveProfiles is Follow after a save of the settings. later: Keep's leader does it.
func (h *Handler) moveProfiles() (later bool) {
	if err := (ProfileNames{Store: h.keepStore()}).Follow(h.deps.Config.Read()); err != nil {
		h.log.Warn("admin: kept titles get their new profile later", "err", err)
		return true
	}
	return false
}

// writeProfileError answers a save that the names refuse, and reports whether it was one.
func writeProfileError(w http.ResponseWriter, err error) bool {
	var used *profileInUse
	var kept *versionInUse
	switch {
	case errors.As(err, &kept):
		versions := make([]map[string]any, len(kept.uses))
		for i, u := range kept.uses {
			versions[i] = keptUse(u)
			versions[i]["id"], versions[i]["name"] = u.ID, kept.names[u.ID]
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "version_in_use", "message": kept.Error(), "versions": versions}})
	case errors.As(err, &used):
		profiles := make([]map[string]any, len(used.uses))
		for i, u := range used.uses {
			profiles[i] = profileUseJSON(u)
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "profile_in_use", "message": used.Error(), "profiles": profiles}})
	case errors.Is(err, errProfileUnread):
		writeError(w, http.StatusServiceUnavailable, "profile_use_unknown", profileUnreadText)
	default:
		return false
	}
	return true
}

func profileUseJSON(u keep.ProfileUse) map[string]any {
	return map[string]any{"name": u.Name, "titles": u.Titles, "shows": u.Shows, "imports": u.Imports}
}

// keptProfiles lists what is kept with each profile (GET /api/kept/profiles), and the ids of the
// further versions that something is kept in, if there are any.
func (h *Handler) keptProfiles(r *http.Request, p keep.Principal) (any, error) {
	if len(r.URL.Query()) != 0 {
		return nil, errKeptInput
	}
	uses, err := h.deps.Kept.ProfileUses(r.Context(), p)
	if err != nil {
		return nil, err
	}
	profiles := make([]map[string]any, len(uses))
	for i, u := range uses {
		profiles[i] = profileUseJSON(u)
		profiles[i]["gone"] = u.Gone
	}
	out := map[string]any{"profiles": profiles}
	versions, err := h.deps.Kept.Store.VersionsInUse(r.Context())
	if len(versions) > 0 {
		out["versions"] = versions
	}
	return out, err
}
