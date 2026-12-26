package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

var (
	errRequestID       = errors.New("no such request")
	errRequestRevision = errors.New("the request changed")
	errRequestTitle    = errors.New("the title is not catalogued")
)

// keptRequests serves /api/kept-requests: the titles that people ask for. The service
// checks the caller again.
func (h *Handler) keptRequests(r *http.Request, p keep.Principal, path string) (any, error) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return h.keptRequestsRead(r, p)
	}
	if len(r.URL.Query()) != 0 {
		return nil, errKeptInput
	}
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	s, ctx := h.deps.Kept, r.Context()
	if path == "/api/kept-requests/seen" {
		var body struct {
			IDs []int64 `json:"ids"`
		}
		if decodeJSON(r, &body) != nil || len(body.IDs) == 0 || len(body.IDs) > 100 {
			return nil, errKeptInput
		}
		return map[string]any{"seen": true}, s.SeeRequests(ctx, p, body.IDs)
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return nil, errKeptInput
	}
	var out any
	if path == "/api/kept-requests/{id}/answer" {
		out, err = h.keptAnswer(r, p, id)
	} else if !EmptyRequestBody(r) {
		return nil, errKeptInput
	} else {
		out, err = map[string]any{"allowed": true}, s.AllowRequest(ctx, p, id)
	}
	switch {
	case errors.Is(err, keep.ErrNotFound):
		err = errRequestID
	case errors.Is(err, keep.ErrStale):
		err = errRequestRevision
	case errors.Is(err, core.ErrNotFound):
		err = errRequestTitle
	}
	return out, err
}

// keptAnswer says yes or no to all who ask for a title. With Keep off there is no yes:
// it would keep the title.
func (h *Handler) keptAnswer(r *http.Request, p keep.Principal, id int64) (any, error) {
	var body struct {
		Revision int64  `json:"revision"`
		Yes      *bool  `json:"yes"`
		Word     string `json:"word"`
		Profile  string `json:"profile"`
		Shows    *struct {
			Seasons  json.RawMessage `json:"seasons"`
			Future   *bool           `json:"future"`
			Specials *bool           `json:"specials"`
		} `json:"shows"`
	}
	if decodeJSON(r, &body) != nil || body.Revision < 1 || body.Yes == nil {
		return nil, errKeptInput
	}
	if *body.Yes && !h.deps.Kept.On() {
		return nil, errKeptOff
	}
	a := keep.RequestAnswer{Revision: body.Revision, Yes: *body.Yes, Word: body.Word, Profile: body.Profile}
	if body.Shows != nil {
		wish, ok := keptWish(body.Shows.Seasons, body.Shows.Future, body.Shows.Specials)
		if !ok {
			return nil, errKeptInput
		}
		a.Shows = &wish
	}
	return map[string]any{"answered": true}, h.deps.Kept.AnswerRequest(r.Context(), p, id, a)
}

// keptRequestsRead is a page of the requests that wait for an answer, or of those that
// have one.
func (h *Handler) keptRequestsRead(r *http.Request, p keep.Principal) (any, error) {
	q := r.URL.Query()
	open, limit, after, err := requestPage(q)
	if err != nil {
		return nil, err
	}
	s, ctx := h.deps.Kept, r.Context()
	e := keep.Evidence{Configured: map[string]string{}}
	if s.Configured != nil {
		e.Configured = s.Configured()
	}
	page, err := s.Requests(ctx, p, open, after, limit, e)
	if err != nil {
		return nil, err
	}
	waiting, err := s.OpenRequests(ctx, p)
	if err != nil {
		return nil, err
	}
	names := map[core.RatingKey]core.Title{}
	if s.Titles != nil && len(page) > 0 {
		var keys []core.RatingKey
		for _, q := range page {
			keys = append(keys, q.Title)
		}
		// Names are decoration, as on the kept list.
		titles, _ := s.Titles(ctx, keys)
		for _, t := range titles {
			names[t.Key] = t
		}
	}
	rows := make([]map[string]any, 0, len(page))
	for _, q := range page {
		row := keptRequestRow(q, names)
		if also := h.keptAlsoIn(q.Title.Kind() == core.KindMovie, q.Title.Kind() != core.KindMovie); open && len(also) > 0 {
			row["versions"] = also
		}
		rows = append(rows, row)
	}
	out := map[string]any{"requests": rows, "open": waiting}
	if !s.On() {
		out["off"] = true
	}
	if (p.Owner || p.Role.Has("sources.manage")) && h.deps.Config != nil {
		profiles := []string{}
		for _, profile := range h.deps.Config.Read().Quality.Profiles {
			profiles = append(profiles, profile.Name)
		}
		out["profiles"] = profiles
	}
	if len(page) == limit {
		last := page[len(page)-1]
		at := last.AnsweredAt
		if open {
			at = last.OpenedAt
		}
		out["next"] = strconv.FormatInt(at.UnixMilli(), 10) + "." + strconv.FormatInt(last.ID, 10)
	}
	return out, nil
}

// requestPage reads state, limit and after, the next of the page before.
func requestPage(q url.Values) (open bool, limit int, after keep.RequestsAt, err error) {
	for name, v := range q {
		if len(v) != 1 || name != "state" && name != "limit" && name != "after" {
			return false, 0, after, errKeptInput
		}
	}
	open, limit = q.Get("state") == "open", 50
	if !open && q.Get("state") != "answered" {
		return false, 0, after, errKeptInput
	}
	if q.Has("limit") {
		if limit, err = strconv.Atoi(q.Get("limit")); err != nil || limit < 1 || limit > 100 {
			return false, 0, after, errKeptInput
		}
	}
	if q.Has("after") {
		at, id, _ := strings.Cut(q.Get("after"), ".")
		ms, err := strconv.ParseInt(at, 10, 64)
		if after.ID, _ = strconv.ParseInt(id, 10, 64); err != nil || ms <= 0 || after.ID <= 0 {
			return false, 0, after, errKeptInput
		}
		after.At = time.UnixMilli(ms)
	}
	return open, limit, after, nil
}

// OwnRequest is one of a viewer's own requests, with what the title is called.
type OwnRequest struct {
	keep.OwnRequest
	Name string
	Year int
}

// ownRequests serves /api/me/requests: what became of what the viewer asked for.
func (h *Handler) ownRequests(w http.ResponseWriter, r *http.Request) {
	viewer, err := h.portalViewer(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Sign in to see your requests.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var asked []OwnRequest
	if h.deps.OwnRequests != nil {
		if asked, err = h.deps.OwnRequests(r.Context(), viewer.ID); err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "Couldn't load your requests.")
			return
		}
	}
	rows := make([]map[string]any, 0, len(asked))
	for _, q := range asked {
		row := map[string]any{"key": q.Title.String(), "kind": keptKinds[q.Title.Kind()], "title": q.Name, "state": string(q.State), "askedAt": q.AskedAt}
		if q.Here {
			row["state"] = "here"
		}
		if q.Year != 0 {
			row["year"] = q.Year
		}
		if q.Word != "" {
			row["word"] = q.Word
		}
		rows = append(rows, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{"requests": rows})
}

func keptRequestRow(q keep.Request, names map[core.RatingKey]core.Title) map[string]any {
	row := map[string]any{"id": q.ID, "key": q.Title.String(), "kind": keptKinds[q.Title.Kind()], "revision": q.Revision}
	if t, ok := names[q.Title]; ok {
		row["title"] = t.Title
		if t.Year != 0 {
			row["year"] = t.Year
		}
	}
	keptTime(row, "openedAt", q.OpenedAt)
	keptTime(row, "answeredAt", q.AnsweredAt)
	if q.New {
		row["new"] = true
	}
	if q.Profile != "" {
		row["profile"] = q.Profile
	}
	if q.Kept != 0 {
		row["kept"] = q.Kept.String()
	}
	people := make([]map[string]any, 0, len(q.People))
	for _, a := range q.People {
		one := map[string]any{"via": a.Via, "state": string(a.State), "askedAt": a.AskedAt}
		if a.Viewer != 0 {
			one["id"] = a.Viewer
		}
		if a.Name != "" {
			one["name"] = a.Name
		}
		if a.CannotSee {
			one["cannotSee"] = true
		}
		if q.Title.Kind() == core.KindShow {
			one["shows"] = keptPolicy(a.Wish)
		}
		keptTime(one, "answeredAt", a.AnsweredAt)
		if a.By != 0 {
			one["answeredBy"] = a.By
		}
		if a.Word != "" {
			one["word"] = a.Word
		}
		people = append(people, one)
	}
	row["people"] = people
	return row
}
