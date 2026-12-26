package admin

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/auditlog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// The owner's routes for removing items from a debrid account. The clean-up is
// off until the owner turns it on here, and every removal is confirmed.

func (h *Handler) debridCleanupRoutes(api func(string, http.HandlerFunc)) {
	preview := func(next func(http.ResponseWriter, *http.Request, *DebridAccounts)) http.HandlerFunc {
		return withAuditOperation(auditlog.ConsolePreview, h.debridAccounts(next)) // it changes nothing
	}
	api("GET /api/debrid/cleanup/setting", h.debridAccounts(h.handleCleanupSetting))
	api("PUT /api/debrid/cleanup/setting", h.debridAccounts(h.handleCleanupSwitch))
	api("POST /api/debrid/cleanup/preview", preview(h.handleCleanupPreview))
	api("GET /api/debrid/cleanup/preview/{id}/items", h.debridAccounts(h.handleCleanupItems))
	api("POST /api/debrid/cleanup/preview/{id}/confirm", preview(h.handleCleanupConfirm))
	api("POST /api/debrid/cleanup", h.debridAccounts(h.handleCleanupStart))
	api("GET /api/debrid/cleanup", h.debridAccounts(h.handleCleanupStatus))
	api("GET /api/debrid/cleanup/rows", h.debridAccounts(h.handleCleanupRows))
	api("POST /api/debrid/cleanup/stop", h.debridAccounts(h.handleCleanupStop))
}

func (h *Handler) handleCleanupSetting(w http.ResponseWriter, _ *http.Request, _ *DebridAccounts) {
	writeJSON(w, http.StatusOK, map[string]any{"enabled": h.deps.Config.Read().Debrid.AccountCleanup})
}

// handleCleanupSwitch is the only way to turn the clean-up on: every other
// update of the settings leaves it as it is (config.SetAccountCleanup).
func (h *Handler) handleCleanupSwitch(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if decodeJSON(r, &in) != nil || in.Enabled == nil {
		h.writeAccountError(w, r, errAccountRequest)
		return
	}
	setAuditNote(r, "Debrid account clean-up", map[string]any{"enabled": *in.Enabled})
	if err := h.persistConfig(func(c *config.Config) error {
		c.SetAccountCleanup(*in.Enabled)
		return nil
	}); err != nil {
		h.writeAccountError(w, r, err)
		return
	}
	if !*in.Enabled {
		d.endWait(jobCleanup) // one that works ends before its next removal
		if d.cleaner != nil {
			_ = d.cleaner.CleanupSettled(r.Context()) // an error is a caller who left
		}
	}
	h.handleCleanupSetting(w, r, d)
}

func (h *Handler) handleCleanupPreview(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	account, _, err := d.readAccount(r)
	var snap *cleanupSnapshot
	if err == nil {
		snap, err = d.PreviewCleanup(r.Context(), account)
	}
	if err != nil {
		h.writeAccountError(w, r, err)
		return
	}
	_, _, totals, _ := snap.list(cleanupQuery{})
	unnamed := snap.preview.Unnamed()
	writeJSON(w, http.StatusCreated, map[string]any{"nameless": unnamed.Nameless, "namelessWhy": namelessNote(unnamed.Nameless),
		"partlyNamed": unnamed.PartlyNamed, "partlyNamedWhy": partlyNamedNote(unnamed.PartlyNamed), "id": snap.id, "account": snap.provider, "accountName": snap.account, "complete": snap.complete,
		"expiresAt": snap.preview.Expires().UTC(), "totals": totals, "most": debrid.CleanupChoiceMax})
}

type cleanupItemView struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	Hash  string `json:"hash"`
	Size  int64  `json:"size"`
	// AddedAt is left out when it cannot be read.
	AddedAt time.Time              `json:"addedAt,omitzero"`
	State   string                 `json:"state"`
	Group   cleanupGroup           `json:"group"`
	Reasons []debrid.CleanupReason `json:"reasons"`
	// Why says the reasons in words.
	Why    string `json:"why,omitempty"`
	Copies int    `json:"copies"`
	Spare  bool   `json:"spare"`
	// KeptFor are some of the titles Keep holds the torrent for, KeptForCount
	// all of them.
	KeptFor      []cleanupTitleView `json:"keptFor,omitempty"`
	KeptForCount int                `json:"keptForCount,omitempty"`
	LastUsedAt   time.Time          `json:"lastUsedAt,omitzero"`
}

type cleanupTitleView struct {
	Key       string `json:"key"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Year      int    `json:"year,omitempty"`
	ShowTitle string `json:"showTitle,omitempty"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
}

// cleanupTitlesMax is how many titles of one torrent the list names: a pack
// can have a whole show's.
const cleanupTitlesMax = 5

func itemView(it cleanupItem) cleanupItemView {
	out := cleanupItemView{Index: it.index, Name: it.name, Hash: it.hash, Size: it.size, AddedAt: it.added, State: it.state, Group: it.group,
		Reasons: append([]debrid.CleanupReason{}, it.reasons...), Why: cleanupWhy(it.reasons), Copies: it.copies, Spare: it.spare, KeptForCount: len(it.keptFor), LastUsedAt: it.lastUsed.UTC()}
	for _, t := range it.keptFor[:min(len(it.keptFor), cleanupTitlesMax)] {
		out.KeptFor = append(out.KeptFor, titleView(t))
	}
	return out
}

func titleView(t core.Title) cleanupTitleView {
	return cleanupTitleView{Key: t.Key.String(), Type: string(t.Type), Title: t.Title, Year: t.Year, ShowTitle: t.ShowTitle, Season: t.Season, Episode: t.Episode}
}

// handleCleanupItems reads the stored preview. The provider is not asked.
func (h *Handler) handleCleanupItems(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	snap, err := d.snapshot(r.Context(), r.PathValue("id"))
	offset, limit, bad := pageQuery(r, "offset", 0)
	if err == nil {
		err = bad
	}
	q := r.URL.Query()
	order := q.Get("order")
	if err == nil && order != "" && order != "asc" && order != "desc" {
		err = errCleanupFilter
	}
	var page []cleanupItem
	var total cleanupTotal
	var totals map[string]*cleanupTotal
	if err == nil {
		page, total, totals, err = snap.list(cleanupQuery{name: q.Get("q"), filter: q.Get("filter"), sort: q.Get("sort"), ascending: order == "asc", offset: offset, limit: limit})
	}
	if err != nil {
		h.writeAccountError(w, r, err)
		return
	}
	items := make([]cleanupItemView, len(page))
	for i, it := range page {
		items[i] = itemView(it)
	}
	out := map[string]any{"items": items, "matching": total, "totals": totals, "expiresAt": snap.preview.Expires().UTC()}
	if next := offset + len(page); next < total.Items && len(page) > 0 {
		out["next"] = next
	}
	writeJSON(w, http.StatusOK, out)
}

// cleanupChoiceView is a chosen item, in what is asked and in what is refused.
type cleanupChoiceView struct {
	Index int               `json:"index"`
	Name  string            `json:"name"`
	Hash  string            `json:"hash"`
	Size  int64             `json:"size"`
	Ask   debrid.CleanupAsk `json:"ask"`
	Used  bool              `json:"used"`
	// CopyStays: another copy of its torrent is left once the whole choice is gone (copyTold).
	CopyStays *bool `json:"copyStays,omitempty"`
	// Of an item that is refused: what keeps it, and that nothing would be left
	// of its torrent.
	Reasons  []debrid.CleanupReason `json:"reasons,omitempty"`
	Why      string                 `json:"why,omitempty"` // all of it in words
	LastCopy bool                   `json:"lastCopy,omitempty"`
	// NotLast: "last" was said although another copy stays.
	NotLast bool `json:"notLast,omitempty"`
	// NotUsed: "used" was said of an item the preview does not show as used.
	NotUsed bool `json:"notUsed,omitempty"`
}

func (h *Handler) handleCleanupConfirm(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	var in struct {
		Items []struct {
			Index *int              `json:"index"`
			Ask   debrid.CleanupAsk `json:"ask"`
			Used  bool              `json:"used"`
		} `json:"items"`
	}
	err := decodeJSON(r, &in)
	chosen := make([]debrid.CleanupChoice, len(in.Items))
	for i, it := range in.Items {
		if it.Index == nil {
			err = errAccountRequest
			break
		}
		chosen[i] = debrid.CleanupChoice{Row: *it.Index, Ask: it.Ask, Used: it.Used}
	}
	switch {
	case err != nil:
		h.writeAccountError(w, r, errAccountRequest)
		return
	case len(chosen) > debrid.CleanupChoiceMax:
		h.writeAccountError(w, r, errCleanupMany)
		return
	}
	snap, token, expires, err := d.ConfirmCleanup(r.Context(), r.PathValue("id"), chosen)
	view := func(c debrid.CleanupChoice) cleanupChoiceView {
		it := snap.items[c.Row]
		return cleanupChoiceView{Index: c.Row, Name: it.name, Hash: it.hash, Size: it.size, Ask: c.Ask, Used: c.Used}
	}
	var refused *debrid.CleanupChoiceError
	switch {
	case errors.As(err, &refused):
		asked := map[int]debrid.CleanupChoice{}
		for _, c := range chosen {
			asked[c.Row] = c
		}
		rows := make([]cleanupChoiceView, len(refused.Rows))
		for i, no := range refused.Rows {
			rows[i] = view(asked[no.Row])
			rows[i].Why = refusedWhy(no)
			rows[i].Reasons, rows[i].LastCopy, rows[i].NotLast, rows[i].NotUsed = no.Reasons, no.LastCopy, no.NotLast, no.NotUsed
		}
		p := problemOf(err)
		writeJSON(w, p.status, map[string]any{"error": p, "items": rows})
		return
	case err != nil:
		h.writeAccountError(w, r, err)
		return
	}
	items := make([]cleanupChoiceView, len(chosen))
	gone, stays, last, used, kept := map[string]bool{}, 0, 0, 0, 0
	copyStays := snap.preview.CopyStays(chosen)
	totals := map[string]*cleanupTotal{"all": {}, string(debrid.CleanupAskRemove): {}, string(debrid.CleanupAskSpare): {}, string(debrid.CleanupAskLast): {}, "used": {}}
	for i, c := range chosen {
		items[i] = view(c)
		switch items[i].CopyStays = copyTold(c.Ask, copyStays[i]); {
		case items[i].CopyStays == nil:
			last++
		case copyStays[i]:
			stays++
		default:
			gone[items[i].Hash] = true
		}
		totals["all"].add(snap.items[c.Row])
		totals[string(c.Ask)].add(snap.items[c.Row])
		if c.Used {
			totals["used"].add(snap.items[c.Row])
			if slices.Contains(snap.items[c.Row].reasons, debrid.CleanupUsedBefore) {
				used++
			}
			if slices.Contains(snap.items[c.Row].reasons, debrid.CleanupKeptBefore) {
				kept++
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "expiresAt": expires.UTC(), "account": snap.provider, "accountName": snap.account,
		"items": items, "totals": totals, "noCopyLeft": len(gone), "message": confirmMessage(snap.account, len(chosen), len(gone), stays, last, used, kept, snap.preview.Unnamed())})
}

// copyTold is whether the owner is told that another copy stays, nil when nothing is said:
// before one goes that may be the last, nobody looks whether the other is still there.
func copyTold(ask debrid.CleanupAsk, stays bool) *bool {
	if stays && ask == debrid.CleanupAskLast {
		return nil
	}
	return &stays
}

// confirmMessage says in one text what sending the token back does: of n items, used were
// used before, of kept Keep had a copy, and another copy of stays is left. gone counts the
// torrents no copy is left of. last may go as the last copy, and whether they are is not
// looked at again.
func confirmMessage(account string, n, gone, stays, last, used, kept int, unnamed debrid.CleanupUnnamed) string {
	text := fmt.Sprintf("%s will be deleted from %s.", plural(n, "item"), account)
	switch {
	case gone+last > 0:
		if gone > 0 {
			text += fmt.Sprintf(" %s will have no copy left there.", plural(gone, "torrent"))
		}
		if last > 0 {
			text += fmt.Sprintf(" %s may be the last copy there.", plural(last, "item"))
		}
		if stays > 0 {
			text += fmt.Sprintf(" Of %s another copy stays.", plural(stays, "item"))
		}
	case n == 1:
		text += " Another copy stays there."
	default:
		text += " Of each another copy stays there."
	}
	if used > 0 {
		text += fmt.Sprintf(" Ether has added or played %d of them before.", used)
	}
	if kept > 0 {
		text += fmt.Sprintf(" Keep had %d of them before.", kept)
	}
	for _, note := range []string{namelessNote(unnamed.Nameless), partlyNamedNote(unnamed.PartlyNamed)} {
		if note != "" {
			text += " " + note + "."
		}
	}
	return text + " They are backed up first. Each is looked at once more before it goes, now also by the names of its files, and stays if anything can need it."
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// handleCleanupStart takes the confirmation.
func (h *Handler) handleCleanupStart(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	var in struct {
		Token string `json:"token"`
	}
	if decodeJSON(r, &in) != nil || in.Token == "" {
		h.writeAccountError(w, r, errAccountRequest)
		return
	}
	run, err := d.StartCleanup(r.Context(), in.Token)
	if err != nil {
		h.writeAccountError(w, r, err)
		return
	}
	setAuditNote(r, run.account, map[string]any{"items": run.chosen, "backup": run.backup})
	writeJSON(w, http.StatusAccepted, cleanupView(run))
}

type accountCleanupView struct {
	accountRestoreView
	// Backup is of the items this clean-up may remove.
	Backup      string          `json:"backup,omitempty"`
	NotRecorded *cleanupRowView `json:"notRecorded,omitempty"`
}

type cleanupRowView struct {
	Index   int               `json:"index"`
	Name    string            `json:"name"`
	Hash    string            `json:"hash"`
	Ask     debrid.CleanupAsk `json:"ask"`
	Used    bool              `json:"used"`
	Outcome string            `json:"outcome"`
	// Reasons that kept the item, and the same in words.
	Reasons []debrid.CleanupReason `json:"reasons,omitempty"`
	Why     string                 `json:"why,omitempty"`
}

func cleanedRowView(row jobRow) cleanupRowView {
	return cleanupRowView{row.index, row.Filename, row.Hash, row.cleanup.choice.Ask, row.cleanup.choice.Used, row.Outcome, row.cleanup.reasons, cleanupWhy(row.cleanup.reasons)}
}

func cleanupView(s jobStatus) accountCleanupView {
	out := accountCleanupView{accountRestoreView: jobView(s), Backup: s.backup}
	switch s.state {
	case jobNone:
		out.Message = "No clean-up is running, and none has run since the server started."
	case jobInterrupted:
		out.Message = "The server ended while this clean-up ran, and it does not go on by itself. The audit log lists what was recorded; the last removal before the end may be missing. The chosen items were backed up first. Make a new preview to see what is left."
		if s.backup != "" {
			out.Message += " Their backup is " + s.backup + "."
		}
	case jobFinished, jobStopped, jobFailed:
		removed, unclear := s.outcomes[string(debrid.CleanupRemoved)], s.outcomes[string(debrid.CleanupUnclear)]
		out.Message = fmt.Sprintf("Removed: %d of %s.", removed, plural(s.chosen, "item"))
		if unclear > 0 {
			out.Message += fmt.Sprintf(" Not clear: %d. The service was asked to remove it and did not clearly answer, so look on the account.", unclear)
		}
		if out.Error != nil {
			// The text for a preview speaks of the whole.
			out.Error.Message = strings.TrimSuffix(out.Error.Message, " Nothing was changed.")
		}
	}
	if s.unrecorded != nil {
		row := cleanedRowView(*s.unrecorded)
		out.NotRecorded = &row
	}
	return out
}

func (h *Handler) handleCleanupStatus(w http.ResponseWriter, _ *http.Request, d *DebridAccounts) {
	writeJSON(w, http.StatusOK, cleanupView(d.jobStatus(jobCleanup)))
}

func (h *Handler) handleCleanupRows(w http.ResponseWriter, r *http.Request, d *DebridAccounts) {
	writeJobRows(h, w, r, d, jobCleanup, cleanedRowView)
}

func (h *Handler) handleCleanupStop(w http.ResponseWriter, _ *http.Request, d *DebridAccounts) {
	writeJSON(w, http.StatusOK, cleanupView(d.stop(jobCleanup)))
}

// describeCleanupOperation is describeAccountOperation for these routes.
func describeCleanupOperation(method, pattern string, operation map[string]any) (summary string, schema map[string]any) {
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	object := func(required string, properties map[string]any) map[string]any {
		return map[string]any{"type": "object", "required": []string{required}, "properties": properties, "additionalProperties": false}
	}
	integer := map[string]any{"type": "integer"}
	query := func(names map[string]map[string]any) {
		parameters := []map[string]any{}
		for _, name := range []string{"q", "filter", "sort", "order", "offset", "after", "limit"} {
			if schema := names[name]; schema != nil {
				parameters = append(parameters, map[string]any{"in": "query", "name": name, "schema": schema})
			}
		}
		operation["parameters"] = parameters
	}
	one := func(values ...string) map[string]any { return map[string]any{"type": "string", "enum": values} }
	switch method + " " + pattern {
	case "GET /api/debrid/cleanup/setting":
		return "Say whether the clean-up of debrid accounts is on", nil
	case "PUT /api/debrid/cleanup/setting":
		return "Turn the clean-up of debrid accounts on or off", object("enabled", map[string]any{"enabled": map[string]any{"type": "boolean"}})
	case "POST /api/debrid/cleanup/preview":
		return "List what a debrid account holds and what keeps each item. Nothing is removed", object("account", map[string]any{"account": text("An id of GET /ether/api/debrid/accounts.")})
	case "GET /api/debrid/cleanup/preview/{id}/items":
		query(map[string]map[string]any{"q": text("Part of a name."), "filter": one("all", string(cleanupRemovable), string(cleanupUsed), string(cleanupKept), string(cleanupOther), cleanupSpare),
			"sort": one("size", "added", "name"), "order": one("asc", "desc"), "offset": integer, "limit": integer})
		return "Search the items of a preview", nil
	case "POST /api/debrid/cleanup/preview/{id}/confirm":
		item := object("index", map[string]any{"index": integer, "ask": one(string(debrid.CleanupAskRemove), string(debrid.CleanupAskSpare), string(debrid.CleanupAskLast)),
			"used": map[string]any{"type": "boolean", "description": "Remove it although Ether added, played or kept it before."}})
		item["required"] = []string{"index", "ask"}
		return "Say what removing the chosen items would delete, and give the token that confirms it. Nothing is removed", object("items", map[string]any{"items": map[string]any{"type": "array", "minItems": 1, "maxItems": debrid.CleanupChoiceMax, "items": item}})
	case "POST /api/debrid/cleanup":
		return "Confirm: back up the chosen items and remove them from the account", object("token", map[string]any{"token": text("From the answer that said what would be deleted. It is good once.")})
	case "GET /api/debrid/cleanup":
		return "Follow the clean-up", nil
	case "GET /api/debrid/cleanup/rows":
		query(map[string]map[string]any{"after": integer, "limit": integer})
		return "List what became of the chosen items", nil
	case "POST /api/debrid/cleanup/stop":
		return "Stop the clean-up. What was removed stays removed", nil
	}
	return "", nil
}
