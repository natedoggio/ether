package config

import (
	"cmp"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// FormerProfile says what a quality profile that is gone leads to. A save that takes a
// name away gives one, and it stays: whatever outside the settings still has the name
// From belongs to the profile To.
type FormerProfile struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Renamed: it is the same profile under another name. The server says so.
	Renamed bool `json:"renamed,omitempty"`
}

// Leading are the entries that are in force. Restored settings and those written by hand
// can have others: a profile that is there is never a former one.
func (q Quality) Leading() (out []FormerProfile) {
	for _, f := range q.FormerProfiles {
		_, from := core.FindProfile(q.Profiles, f.From)
		if _, to := core.FindProfile(q.Profiles, f.To); to && !from {
			out = append(out, f)
		}
	}
	return out
}

// ProfileNameError refuses an entry of a save. Index is its place there.
type ProfileNameError struct {
	Index   int
	Field   string
	Message string
}

func (e *ProfileNameError) Error() string { return e.Message }

// eachProfileName visits every place in the settings that names a quality profile.
// Whoever stores another name adds it here.
func (c *Config) eachProfileName(visit func(*string)) {
	for i := range c.Quality.Rules {
		visit(&c.Quality.Rules[i].Profile)
	}
	visit(&c.Quality.Default)
	visit(&c.Quality.DefaultAway)
	for i := range c.Keep.Versions {
		visit(&c.Keep.Versions[i].Profile)
	}
}

// SettleFormerProfiles finishes next, which is about to take the place of prev. Its
// entries are instructions for the names that go with it; those of prev stay, for a
// client may not know them. Everything in next that names a profile that goes gets the
// one it leads to. lost are the names that go without a word of where to, back the
// former ones that are a profile again.
//
// Each entry then leads to a profile that is there and comes from one that is not, so
// none leads to another entry, and to follow one twice changes nothing.
func (next *Config) SettleFormerProfiles(prev Config) (lost, back []string, err error) {
	had := func(name string) bool { _, ok := core.FindProfile(prev.Quality.Profiles, name); return ok }
	has := func(name string) bool { _, ok := core.FindProfile(next.Quality.Profiles, name); return ok }
	all := map[string]FormerProfile{}
	for _, f := range prev.Quality.Leading() {
		all[f.From] = f
	}
	said := map[string]string{}
	for i, f := range next.Quality.FormerProfiles {
		_, leads := all[f.From]
		if (leads || has(f.From)) && slices.ContainsFunc(prev.Quality.FormerProfiles, func(old FormerProfile) bool { return old.From == f.From && old.To == f.To }) {
			continue // sent back as it was read
		}
		switch to, twice := said[f.From]; {
		case f.From == "":
			return nil, nil, &ProfileNameError{i, "from", "name the profile that goes"}
		case twice && to != f.To:
			return nil, nil, &ProfileNameError{i, "from", "is named twice"}
		case has(f.From):
			return nil, nil, &ProfileNameError{i, "from", "names a profile that is still there"}
		case !has(f.To):
			return nil, nil, &ProfileNameError{i, "to", "names a profile that does not exist"}
		}
		said[f.From] = f.To
	}
	for from, to := range said {
		all[from] = FormerProfile{From: from, To: to, Renamed: had(from) && !had(to)}
	}
	for _, p := range prev.Quality.Profiles {
		if _, ok := said[p.Name]; !ok && !has(p.Name) {
			lost = append(lost, p.Name)
		}
	}
	var out []FormerProfile
	for from, f := range all {
		if has(from) {
			back = append(back, from)
			continue
		}
		// Where it led to may have gone too, by this save alone.
		if last, ok := said[f.To]; ok && !has(f.To) {
			f.Renamed = f.Renamed && all[f.To].Renamed
			f.To = last
		}
		if has(f.To) {
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, b FormerProfile) int { return cmp.Compare(a.From, b.From) })
	slices.Sort(back)
	next.Quality.FormerProfiles = out
	next.eachProfileName(func(name *string) {
		if to, ok := said[*name]; ok {
			*name = to
		}
	})
	return lost, back, nil
}
