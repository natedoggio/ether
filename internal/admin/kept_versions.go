package admin

import (
	"errors"
	"net/http"
	"slices"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// errKeptVersion: neither the settings nor any title has the version.
var errKeptVersion = errors.New("no such version")

// errKeptVersionGone: no title can be given the version any more. errKeptVersionsWere: the title
// is in others than those that were seen.
var (
	errKeptVersionGone  = errors.New("the version is not given any more")
	errKeptVersionsWere = errors.New("the versions of the title changed")
)

// errKeptVersionNew: new titles still get the version that is to be taken away.
var errKeptVersionNew = errors.New("new titles still get this version")

// keptVersions serves /api/kept/versions: the further versions of the household with what is
// kept in them, and what a change of one does to the titles that are kept already.
func (h *Handler) keptVersions(r *http.Request, p keep.Principal, path string) (any, error) {
	s, ctx := h.deps.Kept, r.Context()
	if len(r.URL.Query()) != 0 {
		return nil, errKeptInput
	}
	var uses []keep.VersionUse
	use := func(id string) (u keep.VersionUse, some bool) {
		if i := slices.IndexFunc(uses, func(u keep.VersionUse) bool { return u.ID == id }); i >= 0 {
			return uses[i], true
		}
		return u, false
	}
	var err error
	further := h.deps.Config.Read().Keep.Further()
	if path == "/api/kept/versions" {
		if uses, err = s.VersionUses(ctx, p); err != nil {
			return nil, err
		}
		out := []map[string]any{}
		row := func(id, name, profile, titles string) map[string]any {
			u, _ := use(id)
			m := keptUse(u)
			m["id"], m["name"], m["profile"], m["for"] = id, name, profile, titles
			return m
		}
		for _, v := range further {
			m := row(v.ID, v.Name, v.Profile, v.For)
			m["without"] = 0
			if v.For != config.KeepForNone {
				if m["without"], err = s.WithoutVersion(ctx, p, v.ID, keptFor(v)); err != nil {
					return nil, err
				}
			}
			out = append(out, m)
		}
		for _, u := range uses {
			if !slices.ContainsFunc(further, func(v config.KeepVersion) bool { return v.ID == u.ID }) {
				m := row(u.ID, u.Profile, u.Profile, config.KeepForNone)
				m["gone"] = true
				out = append(out, m)
			}
		}
		return map[string]any{"versions": out}, nil
	}
	var body struct {
		Do     string   `json:"do"`
		Titles []string `json:"titles"`
	}
	id := r.PathValue("version")
	bad := decodeJSON(r, &body) != nil || body.Do != "add" && body.Do != "remove"
	if !p.Owner && (bad || body.Titles == nil) {
		return nil, keep.ErrOwner
	}
	if bad {
		return nil, errKeptInput
	}
	i := slices.IndexFunc(further, func(v config.KeepVersion) bool { return v.ID == id })
	apply := path == "/api/kept/versions/{version}/apply"
	if body.Titles != nil {
		if !apply {
			return nil, errKeptInput
		}
		titles, err := keptTitleKeys(body.Titles)
		if err != nil {
			return nil, err
		}
		v, give := keep.Version{ID: id}, body.Do == "add"
		switch {
		case give && (i < 0 || further[i].For == config.KeepForNone):
			return nil, errKeptVersion
		case give && !s.On():
			return nil, errKeptOff
		case give:
			v.Profile = further[i].Profile
		case i < 0: // it can go from the titles that have it all the same
			if used, err := s.Store.VersionsInUse(ctx); err != nil {
				return nil, err
			} else if !slices.Contains(used, id) {
				return nil, errKeptVersion
			}
		}
		did, err := s.VersionForTitles(ctx, p, v, give, titles)
		if errors.Is(err, keep.ErrNotFound) {
			err = errKeptVersion
		}
		out := map[string]any{"left": did.Left, "more": did.More}
		if !give {
			out["only"] = did.Only
		}
		return out, err
	}
	more := false
	if body.Do == "remove" {
		if uses, err = s.VersionUses(ctx, p); err != nil {
			return nil, err
		}
		if _, some := use(id); !some && i < 0 {
			return nil, errKeptVersion
		}
		if apply {
			if i >= 0 && further[i].For != config.KeepForNone {
				return nil, errKeptVersionNew
			}
			if more, err = s.LeaveVersion(ctx, p, id); err != nil {
				return nil, err
			}
			if uses, err = s.VersionUses(ctx, p); err != nil {
				return nil, err
			}
		}
		u, _ := use(id)
		out := keptUse(u)
		out["left"], out["only"], out["more"] = u.Films+u.Episodes+u.Shows-u.Chosen-u.Only+u.Left, u.Only, more
		return out, nil
	}
	if i < 0 {
		return nil, errKeptVersion
	}
	v := keep.Version{ID: id, Profile: further[i].Profile}
	gets := keptFor(further[i])
	if apply {
		if !s.On() {
			return nil, errKeptOff
		}
		if more, err = s.GiveVersion(ctx, p, v, gets); err != nil {
			return nil, err
		}
	}
	is, err := s.PreviewVersion(ctx, p, v, gets)
	return map[string]any{"films": is.Search.Films, "episodes": is.Search.Episodes, "shows": is.Shows, "seasons": is.Seasons, "showEpisodes": is.Episodes, "notAuto": is.NotAuto,
		"chosen": is.Chosen, "left": is.Search.Films + is.Search.Episodes + is.Shows, "more": more, "sources": keptShares(is.Search)}, err
}

// keptTitleKeys are the films, episodes and shows that a person selected, each once.
func keptTitleKeys(raw []string) (keys []core.RatingKey, err error) {
	if len(raw) == 0 || len(raw) > keep.MaxVersionTitles {
		return nil, errKeptInput
	}
	for _, one := range raw {
		key, err := core.ParseRatingKey(one)
		if err != nil || key.Kind() != core.KindShow {
			if key, err = keptKey(one); err != nil {
				return nil, err
			}
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return slices.Compact(keys), nil
}

// keptFor says which titles a version is for.
func keptFor(v config.KeepVersion) func(core.RatingKey) bool {
	return func(key core.RatingKey) bool { return v.Gets(key.Kind() != core.KindMovie) }
}

// keptAlsoIn are the further versions that new films, or new shows, are kept in, by their
// names and with the titles they are for.
func (h *Handler) keptAlsoIn(films, shows bool) (out []map[string]any) {
	if h.deps.Config == nil {
		return nil
	}
	for _, v := range h.deps.Config.Read().Keep.Further() {
		if films && v.Gets(false) || shows && v.Gets(true) {
			out = append(out, map[string]any{"name": v.Name, "for": v.For})
		}
	}
	return out
}

func keptUse(u keep.VersionUse) map[string]any {
	m := map[string]any{"films": u.Films, "episodes": u.Episodes, "shows": u.Shows, "chosen": u.Chosen}
	if u.Importing > 0 {
		m["importing"] = u.Importing
	}
	return m
}

// keptVersionNames returns what adds the name of a further version beside its id: what the
// household calls it, or else its profile, if that is known. The first version has neither.
func (h *Handler) keptVersionNames() func(m map[string]any, id, profile string) {
	names := map[string]string{}
	if h.deps.Config != nil {
		names = h.deps.Config.Read().Keep.VersionNames()
	}
	return func(m map[string]any, id, profile string) {
		if id == "" {
			return
		}
		m["version"] = id
		if name := names[id]; name != "" {
			m["versionName"] = name
		} else if profile != "" {
			m["versionName"] = profile
		}
	}
}
