package admin

import (
	"errors"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// errKeptByShow: only its show keeps the episode, and the show has the versions.
var errKeptByShow = errors.New("the episode goes with its show")

// keptVersionID is what the rows of a title have for a version of the settings.
func keptVersionID(id string) string {
	if id == config.KeepVersionHousehold {
		return keep.AutoSlot
	}
	return id
}

// keptOf is the service for a press on one version of a title, which ?version= names as the
// settings do. Without it the press is for the title. Another parameter is refused.
func (h *Handler) keptOf(r *http.Request) (keep.Service, error) {
	q := r.URL.Query()
	id := q["version"]
	switch {
	case len(q) == 0:
		return *h.deps.Kept, nil
	case len(q) != 1 || len(id) != 1 || id[0] != config.KeepVersionHousehold && !config.ValidKeepVersionID(id[0]):
		return keep.Service{}, errKeptInput
	}
	return h.deps.Kept.OfVersion(keptVersionID(id[0])), nil
}

// keptTitleVersions has a title be kept in the versions that a person says (PUT
// {"versions": [...]}), or in those of the household again (DELETE), and returns them.
func (h *Handler) keptTitleVersions(r *http.Request, p keep.Principal) (any, error) {
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	key, ok := keptShowKey(r)
	if !ok {
		var err error
		if key, err = keptKey(r.PathValue("key")); err != nil {
			return nil, err
		}
	}
	var body struct {
		Versions []string `json:"versions"`
		Was      []string `json:"was"` // what whoever asks for it saw, or nil
	}
	household := r.Method == http.MethodDelete
	if len(r.URL.Query()) != 0 || !(household && EmptyRequestBody(r)) && decodeJSON(r, &body) != nil || household && body.Versions != nil {
		return nil, errKeptInput
	}
	for i, id := range body.Was {
		if id == keep.AutoSlot || slices.Contains(body.Was[:i], id) {
			return nil, errKeptInput
		}
	}
	s, ctx, settings := h.deps.Kept, r.Context(), h.deps.Config.Read().Keep
	may := func(now, want []keep.Version) error {
		if body.Was != nil && (len(body.Was) != len(now) || slices.ContainsFunc(body.Was, func(id string) bool { return !keptHas(now, keptVersionID(id)) })) {
			return errKeptVersionsWere
		}
		further, off := settings.Further(), false
		for _, v := range want {
			if keptHas(now, v.ID) {
				continue
			}
			if v.ID != keep.AutoSlot && !slices.ContainsFunc(further, func(f config.KeepVersion) bool { return f.ID == v.ID && f.For != config.KeepForNone }) {
				return errKeptVersionGone
			}
			off = !s.On()
		}
		if off {
			return errKeptOff
		}
		return nil
	}
	of := func(has func(string) bool) (out []keep.Version) {
		for _, v := range settings.FurtherOf(key.Kind() != core.KindMovie, has) {
			out = append(out, keep.Version{ID: v.ID, Profile: v.Profile})
		}
		return out
	}
	var err error
	if household {
		err = s.AsHousehold(ctx, p, key, of, may)
	} else {
		var want []keep.Version
		if want, err = keptAsChosen(settings, body.Versions); err == nil {
			err = s.SetVersions(ctx, p, key, want, may)
		}
	}
	switch {
	case errors.Is(err, keep.ErrNotEligible):
		err = errKeptByShow
	case errors.Is(err, keep.ErrStale):
		err = errKeptVersionsWere
	}
	if err != nil {
		return nil, err
	}
	is, err := s.VersionsOf(ctx, p, key)
	if err != nil {
		return nil, err
	}
	return map[string]any{"versions": h.keptVersionsOf(key, is, nil)}, nil
}

// keptIn adds to the answer for one title in which versions it is kept, if there are several.
func (h *Handler) keptIn(r *http.Request, p keep.Principal, of []keep.Entry, out map[string]any) error {
	if len(of) != 1 || h.deps.Config == nil {
		return nil
	}
	further := of[0].InVersions != nil || slices.ContainsFunc(of[0].Rows, func(r keep.TitleRow) bool { return r.Version != "" })
	if !further && len(h.deps.Config.Read().Keep.Further()) == 0 {
		return nil
	}
	key := of[0].TitleKey
	is, err := h.deps.Kept.VersionsOf(r.Context(), p, key)
	if err == nil {
		out["versions"] = h.keptVersionsOf(key, is, of[0].InVersions)
	}
	return err
}

func keptHas(of []keep.Version, id string) bool {
	return slices.ContainsFunc(of, func(v keep.Version) bool { return v.ID == id })
}

// keptAsChosen are the versions with those ids of the settings, without a profile if they do
// not have one any more: only a title that is kept in it can be then.
func keptAsChosen(settings config.Keep, ids []string) (out []keep.Version, err error) {
	further := settings.Further()
	for _, id := range ids {
		v := keep.Version{ID: keptVersionID(id)}
		i := slices.IndexFunc(further, func(f config.KeepVersion) bool { return f.ID == id })
		switch {
		case id == keep.AutoSlot || keptHas(out, v.ID):
			return nil, errKeptInput
		case id == config.KeepVersionHousehold:
		case i >= 0:
			v.Profile = further[i].Profile
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, keep.ErrNoVersion
	}
	return out, nil
}

// keptVersionsOf says in which versions a title is kept and could be: those of the household,
// and what else it has. of has the episodes of a show by the version.
func (h *Handler) keptVersionsOf(key core.RatingKey, is keep.TitleVersions, of map[string]keep.SeasonProgress) map[string]any {
	settings := h.deps.Config.Read().Keep
	has := func(id string) bool { return keptHas(is.Now, id) }
	household := map[string]bool{keep.AutoSlot: true}
	for _, v := range settings.FurtherOf(key.Kind() != core.KindMovie, has) {
		household[v.ID] = true
	}
	for _, v := range is.Show { // that keeps it too
		household[v.ID] = true
	}
	all, goes, further := []map[string]any{}, []string{}, settings.Further()
	add := func(id, name, profile string) {
		slot := keptVersionID(id)
		v := map[string]any{"id": id, "name": name, "profile": profile, "kept": has(slot)}
		if id != config.KeepVersionHousehold && has(slot) && !slices.ContainsFunc(further, func(f config.KeepVersion) bool { return f.ID == id && f.For != config.KeepForNone }) {
			v["final"] = true // it cannot be given again
		}
		if i := slices.IndexFunc(is.Now, func(v keep.Version) bool { return v.ID == slot }); i >= 0 {
			v["profile"] = is.Now[i].Profile
		}
		if n, ok := of[slot]; ok {
			v["held"], v["wanted"] = n.Held, n.Wanted
		}
		all = append(all, v)
		if has(slot) && !household[slot] {
			goes = append(goes, id)
		}
	}
	first := ""
	if i := slices.IndexFunc(settings.Versions, func(v config.KeepVersion) bool { return v.ID == config.KeepVersionHousehold }); i >= 0 {
		first = settings.Versions[i].Name
	}
	add(config.KeepVersionHousehold, first, "")
	for _, v := range further {
		if v.For != config.KeepForNone || has(v.ID) {
			add(v.ID, v.Name, v.Profile)
		}
	}
	for _, v := range is.Now {
		if v.ID != keep.AutoSlot && !slices.ContainsFunc(further, func(f config.KeepVersion) bool { return f.ID == v.ID }) {
			add(v.ID, v.Profile, v.Profile)
		}
	}
	return map[string]any{"all": all, "chosen": is.Chosen, "byShow": is.ByShow, "goes": goes}
}
