package admin

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

var (
	errListID       = errors.New("no such list")
	errListRevision = errors.New("more titles wait")
	errListStopped  = errors.New("the title is not stopped")
	errListLeft     = errors.New("more titles left the list")
)

// maxListFirst bounds how many first titles a choice counts: a collection has no more.
const maxListFirst = 5000

// keptLists serves /api/kept-lists: the watchlists and collections whose titles are
// kept. The service checks the caller again.
func (h *Handler) keptLists(r *http.Request, p keep.Principal, path string) (any, error) {
	q := r.URL.Query()
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if path == "/api/kept-lists/{id}/titles" {
			return h.keptListTitles(r, p, q)
		}
		return h.keptListsRead(r, p, q)
	}
	if len(q) != 0 {
		return nil, errKeptInput
	}
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	s, ctx := h.deps.Kept, r.Context()
	if path == "/api/kept-lists/asks" {
		return h.keptAsks(r, p)
	}
	if r.Method == http.MethodPut || path == "/api/kept-lists/preview" {
		return h.keptListChoice(r, p)
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return nil, errKeptInput
	}
	var out any
	if path == "/api/kept-lists/{id}/answer" {
		var body struct {
			Revision *int64 `json:"revision"`
			Yes      *bool  `json:"yes"`
		}
		if decodeJSON(r, &body) != nil || body.Revision == nil || body.Yes == nil {
			return nil, errKeptInput
		}
		out, err = map[string]any{"answered": true}, s.AnswerList(ctx, p, id, *body.Revision, *body.Yes)
	} else if path == "/api/kept-lists/{id}/let-go" {
		var body struct {
			Seen *int `json:"seen"`
		}
		if decodeJSON(r, &body) != nil || body.Seen == nil || *body.Seen < 0 {
			return nil, errKeptInput
		}
		var n int
		if n, err = s.LetGoOfLeft(ctx, p, id, *body.Seen); errors.Is(err, keep.ErrListChanged) {
			err = errListLeft
		}
		out = map[string]any{"letGo": n}
	} else if !EmptyRequestBody(r) {
		return nil, errKeptInput
	} else if path == "/api/kept-lists/{id}/stopped/{key}" {
		key, err := core.ParseRatingKey(r.PathValue("key"))
		if err != nil || key <= 0 {
			return nil, errKeptInput
		}
		if err = s.AllowAgain(ctx, p, id, key); errors.Is(err, keep.ErrNotFound) {
			err = errListStopped
		}
		return map[string]any{"allowed": true}, err
	} else {
		out, err = map[string]any{"off": true}, s.SwitchOffList(ctx, p, id)
	}
	switch {
	case errors.Is(err, keep.ErrNotFound):
		err = errListID
	case errors.Is(err, keep.ErrStale):
		err = errListRevision
	}
	return out, err
}

// keptListsRead lists what is kept by list, and what is missing before one can be
// switched on. With source it is that one alone, and what it is now.
func (h *Handler) keptListsRead(r *http.Request, p keep.Principal, q url.Values) (any, error) {
	s, ctx := h.deps.Kept, r.Context()
	if len(q) > 1 || len(q) == 1 && len(q["source"]) != 1 {
		return nil, errKeptInput
	}
	out := map[string]any{}
	var lists []keep.List
	if q.Has("source") {
		now, err := s.SourceNow(ctx, p, q.Get("source"))
		if err != nil {
			return nil, err
		}
		if now.List != nil {
			lists = append(lists, *now.List)
		}
		source := map[string]any{"source": now.Source, "keepable": now.Why == ""}
		if now.Name != "" {
			source["name"] = now.Name
		}
		if now.Why != "" {
			source["why"] = string(now.Why)
		} else {
			source["titles"] = now.Titles
		}
		if now.NeverRead {
			source["neverRead"] = true
		}
		out["source"] = source
	} else {
		var err error
		if lists, err = s.Lists(ctx, p); err != nil {
			return nil, err
		}
	}
	asking, err := s.Asking(ctx, p, q.Get("source"))
	if err != nil {
		return nil, err
	}
	asks := make([]map[string]any, 0, len(asking))
	for _, l := range asking {
		row := map[string]any{"source": l.Source, "viewer": l.Viewer, "waiting": l.Waiting}
		if l.Name != "" {
			row["name"] = l.Name
		}
		keptTime(row, "readAt", l.ReadAt)
		if l.Gathering {
			row["gathering"] = true
		}
		if l.Trouble != keep.ListFine {
			row["trouble"] = string(l.Trouble)
		}
		asks = append(asks, row)
	}
	out["asking"] = asks
	missing := []keep.ListNeed{}
	if s.ListNeeds != nil {
		found, err := s.ListNeeds(ctx)
		if err != nil {
			return nil, err
		}
		missing = append(missing, found...)
	}
	if versions := h.keptListVersions(lists); versions != nil {
		out["versions"] = versions
	}
	rows := make([]map[string]any, 0, len(lists))
	for _, l := range lists {
		row, err := h.keptListRow(ctx, l)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	out["lists"], out["missing"], out["ready"] = rows, missing, s.ListNeeds != nil && len(missing) == 0
	return out, nil
}

// keptAsks has a watchlist ask for what its viewer adds to it, or ends that.
func (h *Handler) keptAsks(r *http.Request, p keep.Principal) (any, error) {
	var body struct {
		Source string `json:"source"`
		Asks   *bool  `json:"asks"`
	}
	if decodeJSON(r, &body) != nil || body.Source == "" || len(body.Source) > 100 || body.Asks == nil {
		return nil, errKeptInput
	}
	if *body.Asks && !h.deps.Kept.On() {
		return nil, errKeptOff
	}
	return map[string]any{"asks": *body.Asks}, h.deps.Kept.AskFromWatchlist(r.Context(), p, body.Source, *body.Asks)
}

// keptListStates are those whose titles a page shows.
var keptListStates = []keep.ListState{keep.ListKept, keep.ListAsking, keep.ListWaiting, keep.ListLeft, keep.ListBefore, keep.ListStopped}

// keptListTitles is a page of the titles of a list in one state.
func (h *Handler) keptListTitles(r *http.Request, p keep.Principal, q url.Values) (any, error) {
	for name, v := range q {
		if len(v) != 1 || name != "state" && name != "limit" && name != "after" {
			return nil, errKeptInput
		}
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	state, limit, after := keep.ListState(q.Get("state")), 50, core.RatingKey(0)
	if err != nil || id <= 0 || !slices.Contains(keptListStates, state) {
		return nil, errKeptInput
	}
	if q.Has("limit") {
		if limit, err = strconv.Atoi(q.Get("limit")); err != nil || limit < 1 || limit > 100 {
			return nil, errKeptInput
		}
	}
	if q.Has("after") {
		if after, err = core.ParseRatingKey(q.Get("after")); err != nil || after <= 0 {
			return nil, errKeptInput
		}
	}
	s, ctx := h.deps.Kept, r.Context()
	keys, err := s.ListTitles(ctx, p, id, state, after, limit)
	if errors.Is(err, keep.ErrNotFound) {
		err = errListID
	}
	if err != nil {
		return nil, err
	}
	names := map[core.RatingKey]core.Title{}
	if s.Titles != nil && len(keys) > 0 {
		// Names are decoration, as on the kept list.
		titles, _ := s.Titles(ctx, keys)
		for _, t := range titles {
			names[t.Key] = t
		}
	}
	rows := make([]map[string]any, 0, len(keys))
	for _, key := range keys {
		row := map[string]any{"key": key.String(), "kind": keptKinds[key.Kind()]}
		if t, ok := names[key]; ok {
			row["title"] = t.Title
			if t.Year != 0 {
				row["year"] = t.Year
			}
		}
		rows = append(rows, row)
	}
	out := map[string]any{"titles": rows}
	if len(keys) == limit {
		out["next"] = keys[len(keys)-1].String()
	}
	return out, nil
}

// keptListVersions are the versions that a list can name, by their ids and names: the first one
// and those that titles are given. Nil in a household with the first one alone, unless one of
// the lists names it.
func (h *Handler) keptListVersions(lists []keep.List) (out []map[string]any) {
	if h.deps.Config == nil {
		return nil
	}
	first := ""
	settings := h.deps.Config.Read().Keep
	for _, v := range settings.Versions {
		if v.ID == config.KeepVersionHousehold {
			first = v.Name
		}
	}
	out = append(out, map[string]any{"id": config.KeepVersionHousehold, "name": first})
	for _, v := range settings.Further() {
		if v.For != config.KeepForNone {
			out = append(out, map[string]any{"id": v.ID, "name": v.Name})
		}
	}
	if len(out) == 1 && !slices.ContainsFunc(lists, func(l keep.List) bool { return l.On && len(l.Versions) > 0 }) {
		return nil
	}
	return out
}

// keptNamesOfVersions are the names of the household's further versions by their ids.
func (h *Handler) keptNamesOfVersions() map[string]string {
	if h.deps.Config == nil {
		return nil
	}
	return h.deps.Config.Read().Keep.VersionNames()
}

// listShows is how much of a show a list keeps, as a choice takes it.
func listShows(p keep.Policy) map[string]any {
	seasons := "none"
	if p.All {
		seasons = "all"
	}
	return map[string]any{"seasons": seasons, "future": p.Future, "specials": p.Specials}
}

func (h *Handler) keptListRow(ctx context.Context, l keep.List) (map[string]any, error) {
	titles := map[string]int{}
	for state, n := range l.Titles {
		titles[string(state)] = n
	}
	out := map[string]any{"id": l.ID, "source": l.Source, "on": l.On, "shows": listShows(l.Shows), "first": l.First, "now": l.Now,
		"revision": l.Revision, "has": l.Had, "titles": titles}
	if !l.Releases.IsZero() {
		out["releases"] = true
	}
	if l.Name != "" {
		out["name"] = l.Name
	}
	keptTime(out, "readAt", l.ReadAt)
	keptTime(out, "newAt", l.NewAt)
	if l.By != 0 { // whoever asks may know it
		by := map[string]any{"id": l.By}
		if h.deps.Kept.Person != nil {
			name, err := h.deps.Kept.Person(ctx, l.By)
			if err != nil {
				return nil, err
			}
			if name != "" {
				by["name"] = name
			}
		}
		out["by"] = by
	}
	if l.On && l.SettledAt.IsZero() {
		out["gathering"] = true
	}
	if l.Trouble != keep.ListFine {
		out["trouble"] = string(l.Trouble)
	}
	if len(l.Versions) > 0 && (l.On || h.keptListVersions(nil) != nil) {
		ids := make([]string, len(l.Versions))
		for i, v := range l.Versions {
			if ids[i] = v.ID; v.ID == keep.AutoSlot {
				ids[i] = config.KeepVersionHousehold
			}
		}
		out["versions"] = ids
		if gone, _ := h.deps.Kept.VersionsGone(l.Versions); len(gone) > 0 {
			names := h.keptNamesOfVersions()
			rows := make([]map[string]any, len(gone))
			for i, v := range gone {
				rows[i] = map[string]any{"id": v.ID, "name": cmp.Or(names[v.ID], v.Name)}
			}
			out["versionsGone"] = rows
		}
	}
	return out, nil
}

// keptListChoice previews what a choice for a list would begin (POST), or makes it
// (PUT) with the number of titles its preview had.
func (h *Handler) keptListChoice(r *http.Request, p keep.Principal) (any, error) {
	var body struct {
		Source string `json:"source"`
		First  int    `json:"first"`
		Now    bool   `json:"now"`
		Shows  *struct {
			Seasons  any  `json:"seasons"`
			Future   bool `json:"future"`
			Specials bool `json:"specials"`
		} `json:"shows"`
		Versions []string `json:"versions"`
		Seen     *int     `json:"seen"`
		Revision *int64   `json:"revision"`
	}
	put := r.Method == http.MethodPut
	if decodeJSON(r, &body) != nil || body.Source == "" || len(body.Source) > 100 || body.First < 0 || body.First > maxListFirst || body.Now && body.First > 0 ||
		put != (body.Seen != nil) || put && *body.Seen < 0 || !put && body.Revision != nil {
		return nil, errKeptInput
	}
	c := keep.ListChoice{Source: body.Source, First: body.First, Now: body.Now}
	if body.Shows != nil {
		c.Shows = &keep.Policy{Future: body.Shows.Future, Specials: body.Shows.Specials}
		// A list has many shows: a season by its number would be another one of each.
		switch body.Shows.Seasons {
		case "all":
			c.Shows.All = true
		case "none":
		default:
			return nil, errKeptInput
		}
	}
	names := h.keptNamesOfVersions()
	for _, id := range body.Versions {
		if id == keep.AutoSlot {
			return nil, errKeptInput
		}
		c.Versions = append(c.Versions, keep.ListVersion{ID: keptVersionID(id), Name: names[id]})
	}
	s, ctx := h.deps.Kept, r.Context()
	if put {
		// Without a revision it is a list that was never switched on.
		if c.Seen, c.Revision = body.Seen, body.Revision; c.Revision == nil {
			c.Revision = new(int64)
		}
		l, err := s.SwitchOnList(ctx, p, c)
		if errors.Is(err, keep.ErrStale) {
			err = errListRevision
		}
		if err != nil {
			return nil, err
		}
		row, err := h.keptListRow(ctx, l)
		return map[string]any{"list": row}, err
	}
	v, err := s.PreviewList(ctx, p, c)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"titles": v.Titles, "counts": v.Counts, "stopped": v.Stopped,
		"films": map[string]int{"counts": v.Films, "kept": v.FilmsKept, "held": v.FilmsHeld, "waiting": v.FilmsWaiting},
		"shows": map[string]int{"counts": v.Shows, "kept": v.ShowsKept, "unknown": v.ShowsUnknown, "uncounted": v.ShowsUncounted,
			"seasons": v.Seasons, "episodes": v.Episodes, "upcoming": v.Upcoming, "episodesUnknown": v.Unknown}}
	if v.Without > 0 {
		out["without"] = v.Without
	}
	_, household := s.VersionsGone(c.Versions)
	household = household || len(c.Versions) == 0
	if also := h.keptAlsoIn(v.Films > 0, v.Shows > 0); household && len(also) > 0 {
		out["versions"] = also
	}
	return out, nil
}

// keptStop ends what the caller, every list and requests want of a film, an episode
// or a show (DELETE ?for=all). Another person's wish stays.
func (h *Handler) keptStop(r *http.Request, p keep.Principal, q url.Values) (any, error) {
	key, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil || key <= 0 || len(q) != 1 || len(q["for"]) != 1 || q.Get("for") != "all" || !EmptyRequestBody(r) {
		return nil, errKeptInput
	}
	switch key.Kind() {
	case core.KindMovie, core.KindEpisode, core.KindShow:
	default:
		return nil, errKeptKind
	}
	still, err := h.deps.Kept.Stop(r.Context(), p, key)
	return map[string]any{"removed": true, "stillKept": still}, err
}
