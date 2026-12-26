package admin

import (
	"net/http"
	"net/url"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// keptSearches serves /api/kept/searches: many kept titles that are searched for, one
// after the other, or looked for at one indexer (source). The service checks the rights.
func (h *Handler) keptSearches(r *http.Request, p keep.Principal, path string) (any, error) {
	s, ctx, q := h.deps.Kept, r.Context(), r.URL.Query()
	switch {
	case len(q) != 0 && (r.Method != http.MethodDelete || !onlySource(q)):
		return nil, errKeptInput
	case r.Method == http.MethodDelete:
		if !EmptyRequestBody(r) {
			return nil, errKeptInput
		}
		return map[string]any{"stopped": true}, s.StopWalk(ctx, p, q.Get("source"))
	case r.Method != http.MethodPost:
		lists, err := s.Walks(ctx, p)
		out := []map[string]any{}
		for _, l := range lists {
			out = append(out, keptWalk(l))
		}
		return map[string]any{"searches": out}, err
	}
	preview := path == "/api/kept/searches/preview"
	of, err := h.keptSearchFor(r, preview)
	if err != nil {
		return nil, err
	}
	if preview {
		is, err := s.PreviewSearch(ctx, p, of)
		return map[string]any{"films": is.Films, "episodes": is.Episodes, "seasons": is.Seasons, "searches": is.Searches(), "listed": is.Listed,
			"notKept": is.Gone, "notAuto": is.NotAuto, "passed": is.Passed, "unread": is.Unread, "sources": keptShares(is)}, err
	}
	w, added, err := s.BeginSearch(ctx, p, of)
	return map[string]any{"added": added, "total": w.Total, "left": w.Left()}, err
}

// keptShares says how long the list takes at each source with a daily limit.
func keptShares(is keep.SearchPreview) []map[string]any {
	sources := []map[string]any{}
	for _, l := range is.Sources {
		// Without a share nothing is asked there, on any day.
		row := map[string]any{"id": l.ID, "name": l.Name, "perDay": l.Day}
		if l.Day > 0 {
			row["days"] = is.Days(l)
		}
		sources = append(sources, row)
	}
	return sources
}

func onlySource(q url.Values) bool {
	return len(q) == 1 && len(q["source"]) == 1 && q.Get("source") != keep.SearchMany
}

// keptSearchFor reads which titles are meant: their keys, a filter of the kept list, or what
// misses its copy, to be looked for at an indexer. A preview can have the settings of one
// that is not saved yet.
func (h *Handler) keptSearchFor(r *http.Request, preview bool) (of keep.SearchFor, err error) {
	var body struct {
		Titles []string `json:"titles"`
		Filter *struct {
			Q       string `json:"q"`
			Status  string `json:"status"`
			Warning bool   `json:"warning"`
		} `json:"filter"`
		Source  string          `json:"source"`
		Indexer *config.Indexer `json:"indexer"`
	}
	if decodeJSON(r, &body) != nil {
		return of, errKeptInput
	}
	ways := 0
	for _, is := range []bool{len(body.Titles) > 0, body.Filter != nil, body.Source != "", body.Indexer != nil} {
		if is {
			ways++
		}
	}
	switch {
	case ways != 1, body.Indexer != nil && (!preview || h.deps.KeptUnsaved == nil):
		return of, errKeptInput
	case body.Source != "":
		return keep.SearchFor{Source: body.Source}, nil
	case body.Indexer != nil:
		one := h.deps.KeptUnsaved(r.Context(), *body.Indexer)
		return keep.SearchFor{Unsaved: &one}, nil
	}
	if f := body.Filter; f != nil {
		q, err := keep.NewListQuery(f.Q, f.Status, "", "", f.Warning)
		of.Query = &q
		return of, err
	}
	for _, raw := range body.Titles {
		key, err := core.ParseRatingKey(raw)
		if err != nil || key <= 0 {
			return of, errKeptInput
		}
		switch key.Kind() {
		case core.KindMovie, core.KindShow, core.KindSeason, core.KindEpisode:
		default:
			return of, errKeptKind
		}
		of.Titles = append(of.Titles, key)
	}
	return of, nil
}

func keptWalk(l keep.WalkNow) map[string]any {
	passed := l.Passed
	if passed == nil {
		passed = map[keep.Passed]int{}
	}
	m := map[string]any{"source": l.Source, "state": l.State, "total": l.Total, "left": l.Left(), "searched": l.Searched, "began": l.Began, "waiting": l.Waits, "passed": passed}
	keptTime(m, "at", l.At)
	keptTime(m, "ended", l.Ended)
	keptTime(m, "until", l.Until)
	return m
}
