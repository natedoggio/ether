package admin

import (
	"cmp"
	"context"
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
	// errKeptKind: a season is not kept, and a show has no search or release.
	errKeptKind  = errors.New("not a kind of title for this route")
	errKeptOwner = errors.New("only the owner can confirm a loss")
	errKeptSet   = errors.New("the frozen set changed")
	errKeptOff   = errors.New("keep is switched off")
	// errKeptShow: a preview is of a whole show, and so are episodes switched.
	errKeptShow = errors.New("only for a show")
	// errKeptEdited: the show is not as it was shown.
	errKeptEdited = errors.New("the show changed")
)

var keptErrors = []struct {
	errs       []error
	status     int
	code, text string
}{
	{[]error{keep.ErrListSource}, http.StatusBadRequest, "invalid_request", "Invalid title or parameters."},
	{[]error{keep.ErrListNotBuilt}, http.StatusConflict, "list_not_built", "This collection has to be built first."},
	{[]error{errListStopped}, http.StatusNotFound, "not_found", "This title is not stopped for this list."},
	{[]error{keep.ErrListUnread}, http.StatusConflict, "list_unread", "This list cannot be read now. A collection has to be made of lists or of titles picked by hand."},
	{[]error{errKeptInput, keep.ErrListQuery, keep.ErrAnswer}, http.StatusBadRequest, "invalid_request", "Invalid title or parameters."},
	{[]error{errKeptKind}, http.StatusBadRequest, "kind_not_supported", "This is not possible for this kind of title."},
	{[]error{errKeptOff}, http.StatusConflict, "keep_off", "Keep is switched off on this server."},
	{[]error{errKeptOwner}, http.StatusForbidden, "owner_required", "Only the owner can confirm what an account has lost."},
	{[]error{errKeptSet}, http.StatusConflict, "changed", "What this account reports has changed since the list was loaded. Load it again."},
	{[]error{errKeptShow}, http.StatusBadRequest, "kind_not_supported", "This is only possible for a show."},
	{[]error{errKeptEdited}, http.StatusConflict, "changed", "This show was changed since it was loaded. Load it again."},
	{[]error{keep.ErrProfileGone}, http.StatusConflict, "profile_gone", "The library profile this title is kept with is not there any more. Choose another one for it under Releases, Profiles."},
	{[]error{keep.ErrNoProfile}, http.StatusBadRequest, "invalid_request", "There is no library profile of that name."},
	{[]error{keep.ErrNotLoaded}, http.StatusConflict, "not_loaded", "The episodes of this show are not known just now, so nothing can be taken away. Try again later."},
	{[]error{keep.ErrNotCatalogued}, http.StatusNotFound, "not_found", "That show is not in the catalogue."},
	{[]error{keep.ErrForbidden}, http.StatusForbidden, "forbidden", "This action requires Sources permission."},
	{[]error{keep.ErrNotFound, core.ErrNotFound, sql.ErrNoRows}, http.StatusNotFound, "not_found", "That title is not kept, or not by you."},
	{[]error{keep.ErrBusy}, http.StatusConflict, "busy", "This title is still being worked on. Try again when it stops."},
	{[]error{keep.ErrNotEligible}, http.StatusConflict, "not_eligible", "There is nothing to try again. Use Search instead."},
	{[]error{keep.ErrPending}, http.StatusServiceUnavailable, "keep_upgrading", "Keep is finishing an upgrade. Try again shortly."},
	{[]error{keep.ErrPinned}, http.StatusConflict, "pinned", "A strict pin chooses this title's release. Remove the pin to choose another."},
	{[]error{keep.ErrNotReleased}, http.StatusConflict, "not_released", "This title is not out yet."},
	{[]error{keep.ErrChanged}, http.StatusConflict, "changed", "This title changed while searching. Search again."},
	{[]error{keep.ErrRenumbered}, http.StatusConflict, "changed", "Another episode is still kept under this number, because the show's numbers changed. Try again later. If it still says this after an hour, use Search."},
	{[]error{keep.ErrSearchFailed}, http.StatusServiceUnavailable, "search_failed", "The search could not be completed. Try again shortly."},
	{[]error{keep.ErrClosing}, http.StatusServiceUnavailable, "keep_unavailable", "Keep is not available on this server."},
	{[]error{keep.ErrChoiceStale}, http.StatusConflict, "choice_stale", "That list is out of date. Search again and choose a release."},
	{[]error{keep.ErrOlderServer}, http.StatusConflict, "older_server", "Another Ether server still runs an older version. Update it, then try again."},
	{[]error{keep.ErrNoSeason}, http.StatusConflict, "season_not_supported", "This title cannot be searched by season. Use its own Search instead."},
	{[]error{keep.ErrNoPick}, http.StatusConflict, "no_pick", "No release was picked for this title."},
	{[]error{errRequestID}, http.StatusNotFound, "not_found", "There is no such request, or nobody was told no."},
	{[]error{errRequestRevision}, http.StatusConflict, "changed", "This request has changed since it was loaded. Load it again."},
	{[]error{errRequestTitle}, http.StatusConflict, "unknown_title", "This title is not in the catalogue now, so nothing can be kept."},
	{[]error{errKeptVersion}, http.StatusNotFound, "not_found", "There is no such version."},
	{[]error{errKeptVersionGone, keep.ErrListVersion}, http.StatusConflict, "version_gone", "The household does not give this version to titles any more."},
	{[]error{errKeptVersionsWere}, http.StatusConflict, "changed", "The versions of this title have changed since they were loaded. Load them again."},
	{[]error{errKeptVersionNew}, http.StatusConflict, "for_new_titles", "New titles still get this version. Say first that none does."},
	{[]error{keep.ErrNoVersion}, http.StatusBadRequest, "no_version", "A title is kept in one version at least. To keep it in none, let it go."},
	{[]error{errKeptByShow}, http.StatusConflict, "kept_by_show", "Only its show keeps this episode. Choose the versions of the show."},
	{[]error{keep.ErrOwner}, http.StatusForbidden, "owner_required", "Only the owner can change the versions of all kept titles."},
	{[]error{errListID}, http.StatusNotFound, "not_found", "There is no such list."},
	{[]error{errListRevision}, http.StatusConflict, "changed", "This list has changed since it was loaded. Load it again."},
	{[]error{keep.ErrOtherViewer}, http.StatusForbidden, "forbidden", "Another viewer's watchlist also requires Viewers and Library permission. Only the owner can open the owner's watchlist or change an administrator's."},
	{[]error{keep.ErrListsNotReady}, http.StatusConflict, "lists_not_ready", "Something is missing before lists can be switched on."},
	{[]error{keep.ErrListNeverRead}, http.StatusConflict, "never_read", "Not all of this list has been read yet. Until then only everything on it can be kept."},
	{[]error{errListLeft}, http.StatusConflict, "list_changed", "More titles have left the list than were shown. Look at them again."},
	{[]error{keep.ErrListChanged}, http.StatusConflict, "list_changed", "The list has many more titles than in the preview. Look at the preview again."},
	{[]error{keep.ErrUpgradesOff}, http.StatusConflict, "upgrades_off", "This title has its copy, and its library profile replaces none with a better one."},
	{[]error{keep.ErrUnknownTarget}, http.StatusConflict, "unknown_target", "This title has its copy, and what its library profile upgrades to is not known. Check the profile."},
	{[]error{keep.ErrUnknownCopy}, http.StatusConflict, "unknown_copy", "The name of this title's copy does not say its quality, so nothing can be told to be better."},
	{[]error{keep.ErrAccountFrozen}, http.StatusConflict, "account_frozen", "The account with this title's copy reported too much missing at once. Check it first, then search again."},
	{[]error{keep.ErrChosen}, http.StatusConflict, "picked", "This title's release was picked by hand or is pinned, so Ether does not replace it."},
	{[]error{keep.ErrWalkEmpty}, http.StatusConflict, "nothing_to_search", "There is no kept title to search for here."},
	{[]error{keep.ErrSourceGone}, http.StatusNotFound, "source_gone", "This indexer is not there any more, or it only serves its own library."},
	{[]error{keep.ErrSourceOff}, http.StatusConflict, "source_off", "This indexer is switched off."},
	{[]error{keep.ErrSourceDay}, http.StatusConflict, "source_day", "The daily limit of this indexer leaves nothing for this."},
	{[]error{keep.ErrWalkMany}, http.StatusBadRequest, "invalid_request", "These are too many titles for one search."},
	{[]error{keep.ErrPicked}, http.StatusConflict, "picked", "A release was picked for this title. Let Ether choose again first."},
}

// KeptPrincipal is who asks Keep for something.
func KeptPrincipal(access Access) keep.Principal {
	if !access.Owner && access.Admins {
		return keep.Principal{ID: access.AdministratorID, Role: access.AdminsRole}
	}
	return keep.Principal{Owner: access.Owner, ID: access.OwnerID}
}

// keptWhileOff: with Keep off what is kept can be read, previewed and let go,
// and nothing is started.
func keptWhileOff(method, path string) bool {
	switch path {
	case "/api/kept/{key}", "/api/kept-lists/{id}":
		return method != http.MethodPut
	case "/api/kept-lists/preview", "/api/kept-lists/{id}/let-go", "/api/kept-requests/seen", "/api/kept-requests/{id}/allow":
		return true
	case "/api/kept-requests/{id}/answer":
		return true // for a no; keptAnswer refuses a yes
	case "/api/kept/searches":
		return method != http.MethodPost // Stop works
	case "/api/kept/searches/preview", "/api/kept/versions/{version}/preview":
		return true
	case "/api/kept/versions/{version}/apply":
		return true // to take one away; keptVersions refuses to give one
	case "/api/kept/{key}/versions":
		return true // so does keptTitleVersions
	case "/api/kept-lists/asks":
		return true // to end it; keptAsks refuses to begin
	}
	return method == http.MethodGet || method == http.MethodHead
}

// handleKept serves /api/kept. The service checks the caller: the owner
// may do everything, Sources viewers read and Sources managers change.
func (h *Handler) handleKept(w http.ResponseWriter, r *http.Request) {
	if h.deps.Kept == nil {
		writeError(w, http.StatusServiceUnavailable, "keep_unavailable", "Keep is not available on this server.")
		return
	}
	access, _ := RequestAccess(r.Context())
	p := KeptPrincipal(access)
	var out any
	var err error
	// The path decides before the method: nothing under a title's own
	// routes may reach the title's read or Unkeep.
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch _, path, _ := strings.Cut(r.Pattern, " "); {
	case !h.deps.Kept.On() && !keptWhileOff(r.Method, path):
		err = errKeptOff
	case strings.HasPrefix(path, "/api/kept-lists"):
		out, err = h.keptLists(r, p, path)
	case strings.HasPrefix(path, "/api/kept-requests"):
		out, err = h.keptRequests(r, p, path)
	case strings.HasPrefix(path, "/api/kept/searches"):
		out, err = h.keptSearches(r, p, path)
	case strings.HasPrefix(path, "/api/kept/versions"):
		out, err = h.keptVersions(r, p, path)
	case path == "/api/kept/{key}/versions":
		out, err = h.keptTitleVersions(r, p)
	case path == "/api/kept/{key}/preview":
		out, err = h.keptPreview(r, p)
	case path == "/api/kept/{key}/episodes/{episode}":
		out, err = h.keptSwitch(r, p)
	case path == "/api/kept/{key}/candidates":
		out, err = h.keptCandidates(r, p)
	case path == "/api/kept/{key}/season-candidates":
		out, err = h.keptSeasonCandidates(r, p)
	case path == "/api/kept/{key}/pick":
		out, err = h.keptPick(r, p)
	case path == "/api/kept/profiles":
		out, err = h.keptProfiles(r, p)
	case path == "/api/kept/confirm-loss":
		out, err = h.keptConfirmLoss(r, p)
	case read:
		out, err = h.keptRead(r, p)
	default:
		out, err = h.keptWrite(r, p)
	}
	if err == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	if goes := (*keep.LetGo)(nil); errors.As(err, &goes) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "lets_go",
			"message": "Episodes that have a copy would not be kept any more. Send set to agree to that.", "letsGo": goes.Episodes, "set": goes.Set}})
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
	if q := r.URL.Query(); r.Method == http.MethodDelete && q.Has("for") {
		return h.keptStop(r, p, q)
	}
	if show, ok := keptShowKey(r); ok && r.Method != http.MethodPost {
		return h.keptShowWrite(r, p, show)
	}
	key, err := keptKey(r.PathValue("key"))
	if err != nil || r.Method != http.MethodPost && len(r.URL.Query()) != 0 || !EmptyRequestBody(r) {
		return nil, cmp.Or(err, errKeptInput)
	}
	s, err := h.keptOf(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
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
// new review and returns it (POST), for the version that ?version= names or for the first one.
func (h *Handler) keptCandidates(r *http.Request, p keep.Principal) (any, error) {
	// Owner or Sources manage, here and again in the service: the role
	// layer lets Sources viewers GET under /api/kept.
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	key, err := keptKey(r.PathValue("key"))
	if err != nil || !EmptyRequestBody(r) {
		return nil, cmp.Or(err, errKeptInput)
	}
	s, err := h.keptOf(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if r.Method == http.MethodPost {
		return s.SearchCandidates(ctx, p, key)
	}
	return s.Candidates(ctx, p, key)
}

// keptSeasonCandidates reads an episode's list from its season's last search
// (GET), or searches the season first (POST), with ?version= as keptCandidates.
func (h *Handler) keptSeasonCandidates(r *http.Request, p keep.Principal) (any, error) {
	// Owner or Sources manage, here and again in the service.
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	key, err := keptKey(r.PathValue("key"))
	if err != nil || !EmptyRequestBody(r) {
		return nil, cmp.Or(err, errKeptInput)
	}
	s, err := h.keptOf(r)
	if err != nil {
		return nil, err
	}
	read := s.SeasonCandidates
	if r.Method == http.MethodPost {
		read = s.SearchSeason
	}
	out, err := read(r.Context(), p, key)
	if err != nil {
		return nil, err
	}
	accounts := h.keptAccounts()
	for _, rows := range [][]keep.Candidate{out.Eligible, out.RuledOut} {
		for _, c := range rows {
			if c.Pack == nil {
				continue
			}
			on := []keep.Place{}
			for _, a := range c.Pack.Accounts {
				// One that was removed since is nobody's account.
				if name, ok := accounts[a.Account]; ok {
					a.Name, a.Service = name[0], name[1]
					on = append(on, a)
				}
			}
			c.Pack.Accounts = on
		}
	}
	return out, nil
}

// keptPick picks the release a token of the title's candidate list names
// (POST {"token": "..."}) or clears the title's pick (DELETE, no body), with ?version= as
// keptCandidates.
func (h *Handler) keptPick(r *http.Request, p keep.Principal) (any, error) {
	// Owner or Sources manage, here and again in the service.
	if !p.Owner && !p.Role.Has("sources.manage") {
		return nil, keep.ErrForbidden
	}
	key, err := keptKey(r.PathValue("key"))
	if err != nil {
		return nil, err
	}
	s, err := h.keptOf(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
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

// keptConfirmLoss ends an account's freeze: the owner accepts the copies that
// the list showed as missing or failed, which set names.
func (h *Handler) keptConfirmLoss(r *http.Request, p keep.Principal) (any, error) {
	if !p.Owner {
		return nil, errKeptOwner
	}
	var body struct {
		Account string `json:"account"`
		Set     string `json:"set"`
	}
	if len(r.URL.Query()) != 0 || decodeJSON(r, &body) != nil || body.Account == "" || body.Set == "" || len(body.Set) > 64 {
		return nil, errKeptInput
	}
	err := h.deps.Kept.ConfirmLoss(r.Context(), p, body.Account, body.Set)
	if errors.Is(err, keep.ErrStale) {
		err = errKeptSet
	}
	return map[string]any{"confirmed": true}, err
}

// keptPaged are the parameters of the paged list, keptWalked those of the
// two older ones, which go on from a cursor. They do not mix.
var (
	keptPaged  = []string{"page", "q", "status", "warning", "sort", "dir"}
	keptWalked = []string{"after", "attention"}
)

// keptRead answers a page of the list (keptPaged), lists after the cursor
// "keepId:titleKey" (next), or reads one title. Only the owner and Sources managers get details; anyone else asking
// gets the plain projection.
func (h *Handler) keptRead(r *http.Request, p keep.Principal) (any, error) {
	q, raw := r.URL.Query(), r.PathValue("key")
	for name, v := range q {
		if len(v) != 1 || name != "details" && (raw != "" || name != "limit" && !slices.Contains(keptPaged, name) && !slices.Contains(keptWalked, name)) {
			return nil, errKeptInput
		}
	}
	for _, name := range []string{"details", "attention", "warning"} {
		if q.Has(name) && q.Get(name) != "1" {
			return nil, errKeptInput
		}
	}
	for _, name := range keptPaged {
		if name != "q" && q.Has(name) && q.Get(name) == "" {
			return nil, errKeptInput
		}
	}
	paged := slices.ContainsFunc(keptPaged, q.Has)
	if paged && slices.ContainsFunc(keptWalked, q.Has) {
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
	if show, ok := keptShowKey(r); ok {
		return h.keptShow(r, p, show, details, e)
	}
	if raw != "" {
		key, err := keptKey(raw)
		if err == nil {
			page, err = s.Title(ctx, p, key, e)
		}
		out := h.keptPage(r, p, page, details, true)
		out["enabled"] = s.On()
		if err == nil {
			err = h.keptIn(r, p, page.Keeps, out)
		}
		if err == nil && details {
			err = h.keptHistory(ctx, p, key, out)
		}
		return out, err
	}
	limit, after, title := 50, int64(0), core.RatingKey(0)
	if q.Has("limit") {
		if limit, err = strconv.Atoi(q.Get("limit")); err != nil || limit < 1 || limit > 100 {
			return nil, errKeptInput
		}
	}
	if paged {
		return h.keptList(r, p, limit, details, e)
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
	out, rows := h.keptPage(r, p, page, details, false), 0
	out["enabled"] = s.On()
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
	if jobs, frozen, err := s.Store.AttentionFor(ctx, e.Configured); errors.Is(err, keep.ErrPending) {
		out["attentionPending"] = true
	} else if err != nil {
		return nil, err
	} else {
		out["attention"] = jobs || frozen
	}
	asks, err := s.ListsAsk(ctx, p)
	if err != nil {
		return nil, err
	}
	out["attentionLists"] = asks
	gone, err := s.Store.ProfilesGone(ctx)
	if err != nil {
		return nil, err
	}
	out["attentionProfiles"] = len(gone)
	if asks+len(gone) > 0 && out["attention"] != nil {
		out["attention"] = true
	}
	return out, nil
}

// keptList is one page of the searched, filtered and sorted list.
func (h *Handler) keptList(r *http.Request, p keep.Principal, limit int, details bool, e keep.Evidence) (any, error) {
	q, n := r.URL.Query(), 1
	if q.Has("page") {
		var err error
		if n, err = strconv.Atoi(q.Get("page")); err != nil || n < 1 || n > maxKeptPage {
			return nil, errKeptInput
		}
	}
	query, err := keep.NewListQuery(q.Get("q"), q.Get("status"), q.Get("sort"), q.Get("dir"), q.Has("warning"))
	if err != nil {
		return nil, err
	}
	list, err := h.deps.Kept.Query(r.Context(), p, query, n, limit, e)
	if err != nil {
		return nil, err
	}
	out := h.keptPage(r, p, list.Page, details, false)
	counts := map[string]int{"warning": list.Warnings}
	for s := keep.StatusProblem; s <= keep.StatusReady; s++ {
		counts[s.String()] = list.Statuses[s]
	}
	asks, err := h.deps.Kept.ListsAsk(r.Context(), p)
	if err != nil {
		return nil, err
	}
	out["attentionLists"] = asks
	gone, err := h.deps.Kept.Store.ProfilesGone(r.Context())
	if err != nil {
		return nil, err
	}
	out["attentionProfiles"] = len(gone)
	accounts, frozen := h.keptAccounts(), []any{}
	for _, a := range list.Frozen {
		account := map[string]any{"service": accounts[a.ProviderID][1], "missing": a.Missing, "failed": a.Failed}
		keptTime(account, "at", a.At)
		if p.Owner || p.Role.Has("sources.manage") {
			account["account"], account["set"] = a.ProviderID, a.Set
			if name := accounts[a.ProviderID][0]; name != "" {
				account["name"] = name
			}
		}
		frozen = append(frozen, account)
	}
	out["page"], out["limit"], out["total"], out["counts"], out["frozen"] = n, limit, list.Total, counts, frozen
	out["enabled"] = h.deps.Kept.On()
	return out, nil
}

// maxKeptPage bounds page, and with it the rows a request can skip.
const maxKeptPage = 100_000

var keptKinds = map[core.KeyKind]string{core.KindMovie: "movie", core.KindShow: "show", core.KindSeason: "season", core.KindEpisode: "episode"}

// keptHistory adds one title's saved history to its details: every event,
// the adds among them as attempts, both newest first, and the last search.
func (h *Handler) keptHistory(ctx context.Context, p keep.Principal, key core.RatingKey, out map[string]any) error {
	events, err := h.deps.Kept.TitleHistory(ctx, p, key)
	if err != nil {
		return err
	}
	accounts, version := h.keptAccounts(), h.keptVersionNames()
	row := func(e keep.HistoryEvent) map[string]any {
		m := map[string]any{"key": e.Title.String()}
		keptTime(m, "at", e.At)
		if e.Name != "" {
			m["name"] = e.Name
		}
		if e.NameHidden {
			m["nameHidden"] = true
		}
		if e.Size > 0 {
			m["size"] = e.Size
		}
		service := accounts[e.Account][1]
		if service == "" {
			// The account is no longer configured: its kind was saved.
			service = e.Service
			if info, ok := debrid.LookupKind(e.Service); ok {
				service = info.Label
			} else if service == keep.UsenetProtocol {
				service = accounts[keep.UsenetProvider][1]
			}
		}
		for name, v := range map[string]string{"account": e.Account, "accountName": accounts[e.Account][0], "service": service, "result": e.Result, "attempt": e.Attempt} {
			if v != "" {
				m[name] = v
			}
		}
		version(m, e.Version, "")
		return m
	}
	attempts, history := []any{}, []any{}
	for _, e := range keep.HistoryAttempts(events) {
		m := row(e)
		keptTime(m, "endAt", e.EndAt)
		attempts = append(attempts, m)
	}
	for _, e := range events {
		m := row(e)
		m["event"] = e.Event
		if e.Times > 1 {
			m["times"] = e.Times
			keptTime(m, "firstAt", e.FirstAt)
		}
		if e.Event == keep.EventSearched {
			m["found"] = e.Detail.Found
			if e.Detail.Missing {
				m["sourceMissing"] = true
			}
			if out["search"] == nil {
				search := map[string]any{"at": m["at"], "found": e.Detail.Found, "result": e.Result}
				if e.Detail.Missing {
					search["sourceMissing"] = true
				}
				version(search, e.Version, "")
				out["search"] = search
			}
		}
		if e.Event == keep.EventSeasonSearched || e.Event == keep.EventSeasonLead {
			m["season"] = e.Detail.Season
		}
		for name, v := range map[string]string{"why": e.Detail.Why, "coverage": e.Detail.Coverage, "reason": e.Detail.Reason, "was": e.Detail.Was, "now": e.Detail.Now, "replacement": e.Detail.Replacement} {
			if v != "" {
				m[name] = v
			}
		}
		who := map[string]int64{"userId": e.Actor, "listId": e.List, "askedBy": e.AskedBy, "approvedBy": e.ApprovedBy}
		for name, v := range e.Later {
			_, known := m[name]
			if _, private := who[name]; !known && !private {
				m[name] = v
			}
		}
		for name, id := range who {
			if id != 0 {
				m[name] = id
			}
		}
		history = append(history, m)
	}
	out["attempts"], out["history"] = attempts, history
	return nil
}

// keptTime sets name to a known time; an unknown one is left out.
func keptTime(m map[string]any, name string, at time.Time) {
	if !at.IsZero() {
		m[name] = at
	}
}

// keptAccounts are the name and the service of each account, as the Debrid
// page names them.
func (h *Handler) keptAccounts() map[string][2]string {
	accounts := map[string][2]string{keep.UsenetProvider: {"", "Usenet"}}
	if h.deps.Config != nil {
		for _, a := range h.deps.Config.Read().Debrid.Providers {
			info, _ := debrid.LookupKind(a.Kind)
			accounts[a.ID] = [2]string{strings.TrimSpace(a.Name), info.Label}
		}
	}
	return accounts
}

// keptPage is the keeps of a page and the progress of their batches; one
// is the read of a single title, with everything known of its file.
func (h *Handler) keptPage(r *http.Request, p keep.Principal, page keep.Page, details, one bool) map[string]any {
	batches := map[string]any{}
	for id, b := range page.Batches {
		batches[id] = map[string]int{"total": b.Total, "finished": b.Finished, "adds": b.Adds}
	}
	names := map[core.RatingKey]core.Title{}
	if s := h.deps.Kept; s.Titles != nil && len(page.Keeps) > 0 {
		var keys []core.RatingKey
		for _, k := range page.Keeps {
			keys = append(keys, k.TitleKey)
			for _, row := range k.Rows {
				if row.TitleKey != k.TitleKey {
					keys = append(keys, row.TitleKey)
				}
			}
		}
		// Names are decoration: the states stand without them.
		titles, _ := s.Titles(r.Context(), keys)
		for _, t := range titles {
			names[t.Key] = t
		}
	}
	accounts, version := h.keptAccounts(), h.keptVersionNames()
	// So are the facts of the files; an episode's file is found by its number.
	media := h.deps.Kept.Media(r.Context(), page.Keeps, names)
	waits := h.keptHomeWaits(r.Context(), page.Keeps, names)
	entries := []any{}
	for _, k := range page.Keeps {
		mine, others := p.Mine(k.Reasons)
		entry := map[string]any{"keepId": k.ID, "key": k.TitleKey.String(), "kind": keptKinds[k.TitleKey.Kind()], "profile": k.Profile,
			"mine": mine, "keptByOthers": others, "keptByShow": keep.ShowOf(k.Reasons) != 0}
		if k.Left {
			entry["left"] = true
		}
		if k.Warnings > 0 {
			entry["warnings"] = k.Warnings
		}
		if sum := k.Sum; sum != nil {
			entry["show"] = map[string]any{"status": sum.Status.String(), "held": sum.Held, "wanted": sum.Wanted}
		}
		if t, ok := names[k.TitleKey]; ok {
			entry["title"] = t.Title
			if t.Year != 0 {
				entry["year"] = t.Year
			}
			if t.Type == core.TypeEpisode {
				entry["showTitle"], entry["season"], entry["episode"] = t.ShowTitle, t.Season, t.Episode
			}
		}
		keptTime(entry, "createdAt", k.CreatedAt)
		titles := []any{}
		for _, row := range k.Rows {
			title := keptRow(row, details, accounts)
			if row.Version != "" {
				version(title, row.Version, row.Profile)
				title["profile"] = row.Profile
			}
			if t, ok := names[row.TitleKey]; ok && row.TitleKey != k.TitleKey { // an episode under its show
				title["title"], title["season"], title["episode"] = t.Title, t.Season, t.Episode
			}
			if w, ok := waits[row.TitleKey]; ok && row.State.Detail == keep.NotReleased {
				wait := map[string]any{"searchFrom": w.From}
				keptTime(wait, "date", w.Date)
				title["homeRelease"] = wait
			}
			if m, ok := media[keep.MediaKey{KeepID: row.KeepID, TitleKey: row.TitleKey}]; ok {
				title["media"] = keptMedia(m, one)
			}
			if one {
				if target, ok := h.deps.Kept.UpgradeTarget(r.Context(), k.Keep, row); ok {
					upgrade := map[string]any{"state": target.State}
					if target.Why != "" {
						upgrade["why"] = target.Why
					}
					// While Keep is off nothing works at it. If it cannot be read, the title
					// says the rest.
					if h.deps.Kept.On() {
						if looks, err := h.deps.Kept.LooksForBetter(r.Context(), row); err == nil && looks {
							upgrade["searching"] = true
						}
					}
					title["upgrade"] = upgrade
				}
			}
			if nobody := h.deps.Kept.NoSources; nobody != nil && (row.State == keep.State{Kind: keep.NotHeld, Detail: keep.NoRelease}) && nobody(core.KeepAsker{Version: row.Version, Profile: cmp.Or(row.Profile, k.Profile)}) {
				title["noSources"] = true
			}
			titles = append(titles, title)
		}
		entry["titles"] = titles
		if k.Sum == nil && len(k.Rows) > 1 {
			entry["versions"] = map[string]any{"ready": k.ReadyVersions(), "of": len(k.Rows), "status": k.Lead().Status().String()}
		}
		entries = append(entries, entry)
	}
	return map[string]any{"keeps": entries, "batches": batches}
}

// keptHomeWaits are the page's films that wait for their home release. What is
// not known now is left out, as a name is.
func (h *Handler) keptHomeWaits(ctx context.Context, keeps []keep.Entry, names map[core.RatingKey]core.Title) map[core.RatingKey]keep.HomeWait {
	var films []core.Title
	for _, k := range keeps {
		for _, row := range k.Rows {
			if t, ok := names[row.TitleKey]; ok && row.State.Detail == keep.NotReleased && row.TitleKey.Kind() == core.KindMovie {
				films = append(films, t)
			}
		}
	}
	if h.deps.Kept.HomeWaits == nil || len(films) == 0 {
		return nil
	}
	waits, _ := h.deps.Kept.HomeWaits(ctx, films)
	return waits
}

// keptMedia is what is known of the file: for a row of the list what it
// shows, for a single title everything.
func keptMedia(m keep.Media, one bool) map[string]any {
	out := map[string]any{"hdr10": m.HDR10, "dolbyVision": m.DolbyVision}
	set := func(name string, known bool, v any) {
		if known {
			out[name] = v
		}
	}
	set("measured", m.Measured, true)
	set("height", m.Height > 0, m.Height)
	set("source", m.Source != "", m.Source)
	if !one {
		return out
	}
	out["atmos"] = m.Atmos
	set("videoCodec", m.VideoCodec != "", m.VideoCodec)
	set("audioCodec", m.AudioCodec != "", m.AudioCodec)
	set("channels", m.Channels != "", m.Channels)
	set("bitrate", m.Bitrate > 0, m.Bitrate)
	set("audioLanguages", len(m.AudioLanguages) > 0, m.AudioLanguages)
	set("subtitleLanguages", len(m.SubtitleLanguages) > 0, m.SubtitleLanguages)
	return out
}

// copyRank orders the copies of a title: one that makes it ready, one on its
// way, one that failed.
func copyRank(r keep.Route) int {
	switch r.Status {
	case keep.RoutePresent, keep.RouteCached:
		return 2
	case keep.RoutePending:
		return 1
	}
	return 0
}

// keptRow is one title's state from what Keep stored; it asks no provider.
func keptRow(row keep.TitleRow, details bool, accounts map[string][2]string) map[string]any {
	j := row.Active
	out := map[string]any{"key": row.TitleKey.String(), "kind": keptKinds[row.TitleKey.Kind()], "state": row.State.String(), "status": row.Status().String(),
		"pinned": row.Pin != keep.PinNone, "working": j != nil && (j.Status == keep.JobQueued || j.Status == keep.JobRunning),
		"found": j != nil && keep.Found(*j),
		"retry": j != nil && keep.OffersRetry(*j, row.AddOpen),
		// A bound copy whose proof is missing: idle, not searching.
		"unverified": row.HoldID != 0 && j == nil && row.State == keep.State{Kind: keep.NotHeld, Detail: keep.Looking}}
	if j != nil && j.Batch != "" {
		out["batch"] = j.Batch
	}
	if row.ForVersion { // a Search takes its place
		out["follows"] = true
	}
	// A timed wait has a next run. A title stopped at the file selection of
	// its add goes on when the add ends at the latest. Any other passive
	// wait and "no release found" have no time, unless a source was missing and the
	// title is looked at once more for that. Nor has one in line for an account: nobody knows.
	again := j != nil && j.LooksAgain()
	if j != nil && j.Status == keep.JobParked && j.Park == "" && !j.InLine() && (again || j.Outcome != keep.JobNoRelease && j.Outcome != keep.JobAddsOff) {
		due := j.WaitUntil
		if j.RetryAt.After(due) {
			due = j.RetryAt
		}
		keptTime(out, "nextAt", due)
	} else if j != nil && j.Status == keep.JobParked {
		keptTime(out, "nextAt", keep.StopEndsBy(*j, row.AddSentAt))
	}
	// A copy from Usenet that has to be asked for again: why, and when. One that is ready
	// though nobody could prove it says that.
	unconfirmed := row.State == keep.State{Kind: keep.NotHeld, Detail: keep.Unconfirmed} && row.NZB != nil
	if unconfirmed || row.State.Kind == keep.Ready && row.NZB != nil && row.NZB.Why == keep.NZBWhyUnproven {
		check := map[string]any{"reason": row.NZB.Why}
		keptTime(check, "at", row.NZB.CheckedAt)
		out["check"] = check
	}
	if unconfirmed {
		keptTime(out, "nextAt", row.NZB.Next)
	}
	if details {
		keptTime(out, "interactiveSearchAt", row.ReviewedAt)
	}
	if pk := row.Pick; pk != nil {
		pick := map[string]any{"status": pk.Status, "name": pk.Name}
		if pk.NameHidden {
			pick["nameHidden"] = true
		}
		if pk.Protocol != "" {
			pick["protocol"] = pk.Protocol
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
	// Its copy is gone or failed, and nothing has replaced it yet.
	if l := row.Loss; l != nil {
		loss := map[string]any{"cause": l.Cause}
		keptTime(loss, "at", l.At)
		if l.Times > 0 {
			loss["times"] = l.Times
		}
		if l.Waits != "" {
			loss["waits"] = l.Waits
			keptTime(loss, "nextAt", l.Next)
		}
		out["loss"] = loss
	}
	// What the title gives the owner to see to; it can be ready all the same.
	if row.Warning != "" {
		warning := map[string]any{"code": row.Warning}
		keptTime(warning, "at", row.WarningAt)
		if by := row.BlockedBy; by != 0 && row.Warning == "renumbered" {
			blocked := map[string]any{"key": by.String()}
			if by.Kind() == core.KindEpisode && !by.Allocated() {
				blocked["season"], blocked["episode"] = by.Season(), by.Episode()
			}
			warning["blockedBy"] = blocked
		}
		if pk := row.EndedPick; pk != nil {
			picked := map[string]any{"name": pk.Name}
			if pk.NameHidden {
				picked["nameHidden"] = true
			}
			warning["picked"] = picked
		}
		out["warning"] = warning
	}
	if details && j != nil {
		job := map[string]any{"status": j.Status, "outcome": j.Outcome, "tried": j.Tried, "adds": j.Adds}
		for name, v := range map[string]string{"reason": j.Reason, "coverage": j.Coverage, "selectionStop": j.SelectionStop} {
			if v != "" {
				job[name] = v
			}
		}
		if again {
			job["sourceMissing"] = true
		}
		keptTime(job, "waitingSince", j.WaitingSince)
		keptTime(job, "updatedAt", j.UpdatedAt)
		out["job"] = job
	} else if pk := row.Pick; details && pk != nil && pk.SelectionStop != "" {
		out["job"] = map[string]any{"status": keep.JobFailed, "selectionStop": pk.SelectionStop}
	}
	if row.HoldID == 0 {
		return out
	}
	// Places and confirmedAt count every present or cached covering copy;
	// copies (details) are each account's covering route not gone that can best
	// be used (copyRank), the latest of those alike.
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
			if service := accounts[route.ProviderID][1]; service != "" && !seen[service] && !unconfirmed {
				seen[service] = true
				places = append(places, map[string]any{"service": service})
			}
		}
		prev, ok := latest[route.ProviderID]
		if better := cmp.Compare(copyRank(route), copyRank(prev)); details && (!ok || better > 0 || better == 0 && route.SeenAt.After(prev.SeenAt)) {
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
		c := map[string]any{"service": name[1], "origin": route.Origin, "status": route.Status}
		if id != keep.UsenetProvider { // on no account
			c["account"] = id
		}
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
