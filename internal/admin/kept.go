package admin

import (
	"cmp"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

var (
	errKeptInput = errors.New("invalid kept request")
	// errKeptKind: milestone 1 keeps films and episodes only.
	errKeptKind = errors.New("only films and episodes can be kept")
)

var keptErrors = []struct {
	errs       []error
	status     int
	code, text string
}{
	{[]error{errKeptInput}, http.StatusBadRequest, "invalid_request", "Invalid title or parameters."},
	{[]error{errKeptKind}, http.StatusBadRequest, "kind_not_supported", "Only films and episodes can be kept for now."},
	{[]error{keep.ErrForbidden}, http.StatusForbidden, "forbidden", "This action requires Sources permission."},
	{[]error{keep.ErrNotFound, core.ErrNotFound, sql.ErrNoRows}, http.StatusNotFound, "not_found", "That title is not kept, or not by you."},
	{[]error{keep.ErrBusy}, http.StatusConflict, "busy", "This title is still being worked on. Try again when it stops."},
	{[]error{keep.ErrNotEligible}, http.StatusConflict, "not_eligible", "There is nothing to try again. Use Search instead."},
	{[]error{keep.ErrPending}, http.StatusServiceUnavailable, "keep_upgrading", "Keep is finishing an upgrade. Try again shortly."},
	{[]error{keep.ErrPinned}, http.StatusConflict, "pinned", "A strict pin chooses this title's release. Remove the pin to choose another."},
	{[]error{keep.ErrNotReleased}, http.StatusConflict, "not_released", "This title is not out yet."},
	{[]error{keep.ErrChanged}, http.StatusConflict, "changed", "This title changed while searching. Search again."},
	{[]error{keep.ErrSearchFailed}, http.StatusServiceUnavailable, "search_failed", "The search could not be completed. Try again shortly."},
	{[]error{keep.ErrClosing}, http.StatusServiceUnavailable, "keep_unavailable", "Keep is not available on this server."},
	{[]error{keep.ErrChoiceStale}, http.StatusConflict, "choice_stale", "That list is out of date. Search again and choose a release."},
	{[]error{keep.ErrNoPick}, http.StatusConflict, "no_pick", "No release was picked for this title."},
	{[]error{keep.ErrPicked}, http.StatusConflict, "picked", "A release was picked for this title. Let Ether choose again first."},
}

// handleKept serves /api/kept. The service checks the caller: the owner
// may do everything, Sources viewers read and Sources managers change.
func (h *Handler) handleKept(w http.ResponseWriter, r *http.Request) {
	if h.deps.Kept == nil {
		writeError(w, http.StatusServiceUnavailable, "keep_unavailable", "Keep is not available on this server.")
		return
	}
	access, _ := RequestAccess(r.Context())
	p := keep.Principal{Owner: access.Owner, ID: access.OwnerID}
	if !access.Owner && access.Admins {
		p.ID, p.Role = access.AdministratorID, access.AdminsRole
	}
	var out any
	var err error
	// The path decides before the method: nothing under a title's own
	// routes may reach the title's read or Unkeep.
	switch _, path, _ := strings.Cut(r.Pattern, " "); {
	case path == "/api/kept/{key}/candidates":
		out, err = h.keptCandidates(r, p)
	case path == "/api/kept/{key}/pick":
		out, err = h.keptPick(r, p)
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		out, err = h.keptRead(r, p)
	default:
		out, err = h.keptWrite(r, p)
	}
	if err == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	for _, e := range keptErrors {
		for _, target := range e.errs {
			if errors.Is(err, target) {
				writeError(w, e.status, e.code, e.text)
				return
			}
		}
	}
	writeError(w, http.StatusInternalServerError, "keep_failed", "Could not complete the Keep request.")
}

// keptKey accepts a film or an episode.
func keptKey(raw string) (core.RatingKey, error) {
	k, err := core.ParseRatingKey(raw)
	switch {
	case err != nil || k <= 0:
		return 0, errKeptInput
	case k.Kind() != core.KindMovie && k.Kind() != core.KindEpisode:
		return 0, errKeptKind
	}
	return k, nil
}

func (h *Handler) keptWrite(r *http.Request, p keep.Principal) (any, error) {
	key, err := keptKey(r.PathValue("key"))
	if err != nil || len(r.URL.Query()) != 0 || !EmptyRequestBody(r) {
		return nil, cmp.Or(err, errKeptInput)
	}
	s, ctx := h.deps.Kept, r.Context()
	switch r.Method {
	case http.MethodPut:
		k, err := s.Keep(ctx, p, key)
		return map[string]any{"keepId": k.ID, "key": key.String(), "profile": k.Profile}, err
	case http.MethodDelete:
		still, err := s.UnkeepTitle(ctx, p, key)
		return map[string]any{"removed": true, "stillKept": still}, err
	}
	batch, err := s.Act(ctx, p, key, keep.Action(r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]))
	return map[string]any{"batch": batch}, err
}

// keptCandidates reads a title's stored candidate review (GET), or runs a
// new review and returns it (POST). Neither takes a body or a query.
func (h *Handler) keptCandidates(r *http.Request, p keep.Principal) (any, error) {
	// Owner or Sources manage, here and again in the service: the role
	// layer lets Sources viewers GET under /api/kept.
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	key, err := keptKey(r.PathValue("key"))
	if err != nil || len(r.URL.Query()) != 0 || !EmptyRequestBody(r) {
		return nil, cmp.Or(err, errKeptInput)
	}
	s, ctx := h.deps.Kept, r.Context()
	if r.Method == http.MethodPost {
		return s.SearchCandidates(ctx, p, key)
	}
	return s.Candidates(ctx, p, key)
}

// keptPick picks the release a token of the title's candidate list names
// (POST {"token": "..."}) or clears the title's pick (DELETE, no body).
func (h *Handler) keptPick(r *http.Request, p keep.Principal) (any, error) {
	// Owner or Sources manage, here and again in the service.
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	key, err := keptKey(r.PathValue("key"))
	if err != nil || len(r.URL.Query()) != 0 {
		return nil, cmp.Or(err, errKeptInput)
	}
	s, ctx := h.deps.Kept, r.Context()
	if r.Method == http.MethodDelete {
		if !EmptyRequestBody(r) {
			return nil, errKeptInput
		}
		return map[string]any{"cleared": true}, s.ClearPick(ctx, p, key)
	}
	var body struct {
		Token *string `json:"token"`
	}
	if decodeJSON(r, &body) != nil || body.Token == nil || *body.Token == "" || len(*body.Token) > 64 {
		return nil, errKeptInput
	}
	batch, err := s.Pick(ctx, p, key, *body.Token)
	return map[string]any{"batch": batch}, err
}

// keptRead lists after the cursor "keepId:titleKey" (next), or reads one
// title. Only the owner and Sources managers get details; anyone else asking
// gets the plain projection.
func (h *Handler) keptRead(r *http.Request, p keep.Principal) (any, error) {
	q, raw := r.URL.Query(), r.PathValue("key")
	for name, v := range q {
		if len(v) != 1 || name != "details" && (raw != "" || name != "after" && name != "limit" && name != "attention") {
			return nil, errKeptInput
		}
	}
	if q.Has("details") && q.Get("details") != "1" || q.Has("attention") && q.Get("attention") != "1" {
		return nil, errKeptInput
	}
	details := q.Has("details") && (p.Owner || p.Role.Has("sources.manage"))
	s, ctx := h.deps.Kept, r.Context()
	e := keep.Evidence{Configured: map[string]string{}, Reviewed: details}
	if s.Configured != nil {
		maps.Copy(e.Configured, s.Configured())
	}
	var page keep.Page
	var err error
	if raw != "" {
		key, err := keptKey(raw)
		if err == nil {
			page, err = s.Title(ctx, p, key, e)
		}
		return h.keptPage(r, p, page, details), err
	}
	limit, after, title := 50, int64(0), core.RatingKey(0)
	if q.Has("limit") {
		if limit, err = strconv.Atoi(q.Get("limit")); err != nil || limit < 1 || limit > 100 {
			return nil, errKeptInput
		}
	}
	attention := q.Has("attention")
	if q.Has("after") {
		// The plain list takes a keep ID; the attention list needs both parts.
		id, key, both := strings.Cut(q.Get("after"), ":")
		after, err = strconv.ParseInt(id, 10, 64)
		if title, _ = core.ParseRatingKey(key); err != nil || after < 0 || (both || attention) && title <= 0 {
			return nil, errKeptInput
		}
	}
	if attention {
		page, err = s.Attention(ctx, p, after, title, limit, e)
	} else {
		page, err = s.List(ctx, p, after, limit, e)
	}
	if err != nil {
		return nil, err
	}
	out, rows := h.keptPage(r, p, page, details), 0
	for _, k := range page.Keeps {
		rows += len(k.Rows)
	}
	// A full page may have more after it: keeps on the list, rows on the
	// attention list.
	if n := len(page.Keeps); n > 0 && (!attention && n == limit || attention && rows >= limit) {
		k := page.Keeps[n-1]
		title := k.TitleKey
		if len(k.Rows) > 0 {
			title = k.Rows[len(k.Rows)-1].TitleKey
		}
		out["next"] = strconv.FormatInt(k.ID, 10) + ":" + title.String()
	}
	// A view an upgrade is still building leaves the signal out.
	if jobs, frozen, err := s.Store.Attention(ctx); errors.Is(err, keep.ErrPending) {
		out["attentionPending"] = true
	} else if err != nil {
		return nil, err
	} else {
		out["attention"] = jobs || frozen
	}
	return out, nil
}

var keptKinds = map[core.KeyKind]string{core.KindMovie: "movie", core.KindShow: "show", core.KindSeason: "season", core.KindEpisode: "episode"}

// keptTime sets name to a known time; an unknown one is left out.
func keptTime(m map[string]any, name string, at time.Time) {
	if !at.IsZero() {
		m[name] = at
	}
}

// keptPage is the keeps of a page and the progress of their batches.
func (h *Handler) keptPage(r *http.Request, p keep.Principal, page keep.Page, details bool) map[string]any {
	batches := map[string]any{}
	for id, b := range page.Batches {
		batches[id] = map[string]int{"total": b.Total, "finished": b.Finished, "adds": b.Adds}
	}
	names := map[core.RatingKey]core.Title{}
	if s := h.deps.Kept; s.Titles != nil && len(page.Keeps) > 0 {
		var keys []core.RatingKey
		for _, k := range page.Keeps {
			keys = append(keys, k.TitleKey)
		}
		// Names are decoration: the states stand without them.
		titles, _ := s.Titles(r.Context(), keys)
		for _, t := range titles {
			names[t.Key] = t
		}
	}
	// Accounts are named as the Debrid page names them.
	accounts := map[string][2]string{"usenet": {"", "Usenet"}}
	if h.deps.Config != nil {
		for _, a := range h.deps.Config.Read().Debrid.Providers {
			info, _ := debrid.LookupKind(a.Kind)
			accounts[a.ID] = [2]string{strings.TrimSpace(a.Name), info.Label}
		}
	}
	entries := []any{}
	for _, k := range page.Keeps {
		mine, others := p.Mine(k.Reasons)
		entry := map[string]any{"keepId": k.ID, "key": k.TitleKey.String(), "kind": keptKinds[k.TitleKey.Kind()], "profile": k.Profile,
			"mine": mine, "keptByOthers": others}
		if t, ok := names[k.TitleKey]; ok {
			entry["title"] = t.Title
			if t.Year != 0 {
				entry["year"] = t.Year
			}
			if t.Type == core.TypeEpisode {
				entry["showTitle"], entry["season"], entry["episode"] = t.ShowTitle, t.Season, t.Episode
			}
		}
		if details {
			keptTime(entry, "createdAt", k.CreatedAt)
		}
		titles := []any{}
		for _, row := range k.Rows {
			titles = append(titles, keptRow(row, details, accounts))
		}
		entry["titles"] = titles
		entries = append(entries, entry)
	}
	return map[string]any{"keeps": entries, "batches": batches}
}

// keptRow is one title's state from what Keep stored; it asks no provider.
func keptRow(row keep.TitleRow, details bool, accounts map[string][2]string) map[string]any {
	j := row.Active
	out := map[string]any{"key": row.TitleKey.String(), "kind": keptKinds[row.TitleKey.Kind()], "state": row.State.String(),
		"pinned": row.Pin != keep.PinNone, "working": j != nil && (j.Status == keep.JobQueued || j.Status == keep.JobRunning),
		"found": j != nil && keep.Found(*j),
		// A bound copy whose proof is missing: idle, not searching.
		"unverified": row.HoldID != 0 && j == nil && row.State == keep.State{Kind: keep.NotHeld, Detail: keep.Looking}}
	if j != nil && j.Batch != "" {
		out["batch"] = j.Batch
	}
	// Only a timed wait has a next run; a passive wait and "no release
	// found" have none.
	if j != nil && j.Status == keep.JobParked && j.Park == "" && j.Outcome != keep.JobNoRelease && j.Outcome != keep.JobAddsOff {
		due := j.WaitUntil
		if j.RetryAt.After(due) {
			due = j.RetryAt
		}
		keptTime(out, "nextAt", due)
	}
	if details {
		keptTime(out, "interactiveSearchAt", row.ReviewedAt)
	}
	if pk := row.Pick; pk != nil {
		pick := map[string]any{"status": pk.Status, "name": pk.Name}
		if pk.NameHidden {
			pick["nameHidden"] = true
		}
		if pk.Outcome != "" {
			pick["outcome"] = pk.Outcome
		}
		if pk.Size > 0 {
			pick["size"] = pk.Size
		}
		out["pick"] = pick
	}
	// The current binding revision's kept copy did not open at Play; a
	// hand pick's note is the one that needs the owner.
	if row.OpenFailed != "" {
		note := map[string]any{"reason": row.OpenFailed}
		keptTime(note, "at", row.OpenFailedAt)
		if row.BoundBy == keep.BoundByPick {
			note["picked"] = true
		}
		out["openFailed"] = note
	}
	if details && j != nil {
		job := map[string]any{"status": j.Status, "outcome": j.Outcome, "tried": j.Tried, "adds": j.Adds}
		for name, v := range map[string]string{"reason": j.Reason, "coverage": j.Coverage, "selectionStop": j.SelectionStop} {
			if v != "" {
				job[name] = v
			}
		}
		keptTime(job, "waitingSince", j.WaitingSince)
		keptTime(job, "updatedAt", j.UpdatedAt)
		out["job"] = job
	}
	if row.HoldID == 0 {
		return out
	}
	// Places and confirmedAt count every present or cached covering copy;
	// copies (details) are each account's latest covering route not gone.
	latest := map[string]keep.Route{}
	places, seen := []any{}, map[string]bool{}
	var confirmed time.Time
	for _, route := range row.Routes {
		if route.Status == keep.RouteGone || !route.Selection.Covers(row.FilePath) {
			continue
		}
		if route.Status == keep.RoutePresent || route.Status == keep.RouteCached {
			if route.SeenAt.After(confirmed) {
				confirmed = route.SeenAt
			}
			if service := accounts[route.ProviderID][1]; service != "" && !seen[service] {
				seen[service] = true
				places = append(places, map[string]any{"service": service})
			}
		}
		if prev, ok := latest[route.ProviderID]; details && (!ok || route.SeenAt.After(prev.SeenAt)) {
			latest[route.ProviderID] = route
		}
	}
	name, hidden := keep.ShownName(row.Hold.Name)
	release := map[string]any{"name": name, "size": row.Hold.Size}
	if hidden {
		release["nameHidden"] = true
	}
	out["release"], out["places"] = release, places
	keptTime(out, "confirmedAt", confirmed)
	if !details {
		return out
	}
	copies := []any{}
	for _, id := range slices.Sorted(maps.Keys(latest)) {
		route, name := latest[id], accounts[id]
		c := map[string]any{"account": id, "service": name[1], "origin": route.Origin, "status": route.Status}
		if name[0] != "" {
			c["name"] = name[0]
		}
		keptTime(c, "seenAt", route.SeenAt)
		copies = append(copies, c)
	}
	keptTime(out, "boundAt", row.BoundAt)
	out["boundBy"], out["releaseId"], out["matchesPin"], out["copies"] = row.BoundBy, row.ReleaseID, row.PinMet, copies
	if row.Hold.Protocol == "torrent" {
		out["infoHash"] = row.Hold.ContentKey
	}
	return out
}
