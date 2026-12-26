package debrid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lane"
)

// AllDebrid API v4 / v4.1 (https://api.alldebrid.com). Bearer API key plus
// the agent parameter. AllDebrid answers HTTP 200 with
// {"status":"error","error":{"code":...}} on failure.
//
// Its torrent API changed in 2024-2025 (the instant-availability endpoint
// was removed; magnet status no longer carries links, which moved to
// /v4/magnet/files). Endpoints used:
//
//	POST /v4/magnet/upload   magnets[]=            -> data.magnets[{id,hash,ready}]
//	GET  /v4.1/magnet/status id=                   -> data.magnets{id,hash,statusCode} (4 = ready)
//	GET  /v4.1/magnet/status                       -> data.magnets[...] (reuse by hash)
//	POST /v4/magnet/files    id[]=                 -> data.magnets[{id,files:[{n,s,l}|{n,e:[...]}]}]
//	POST /v4/link/unlock     link=                 -> data{link,filesize}
//	POST /v4/magnet/delete   id=
//	GET  /v4/user                                  -> data.user{username,isPremium,premiumUntil}
const (
	allDebridBase        = "https://api.alldebrid.com"
	allDebridAgent       = "ether"
	allDebridLinkTTL     = 6 * time.Hour
	adStatusReady        = 4
	adRemovalBaselineAge = 2 * time.Second
	adListTakes          = 5 * time.Second // a list that takes longer is older than its end (upload)
)

type allDebrid struct {
	pace *accountPacer
	key  string
	opts ProviderOptions
	list listCache
}

func newAllDebrid(key string, opts ProviderOptions) *allDebrid {
	return &allDebrid{pace: opts.paces.forAccount("alldebrid", key, opts.Now), key: key, opts: opts.withDefaults(allDebridBase)}
}

func (p *allDebrid) accountPace() *accountPacer { return p.pace }

func (p *allDebrid) Kind() string { return "alldebrid" }

type adEnvelope struct {
	Status string          `json:"status"`
	Data   json.RawMessage `json:"data"`
	Error  struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type adMagnet struct {
	ID         json.Number `json:"id"`
	Hash       string      `json:"hash"`
	Ready      *bool       `json:"ready"`
	StatusCode int         `json:"statusCode"`
	UploadDate string      `json:"-"` // as it came (addedStatus)
	Error      *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func (p *allDebrid) do(ctx context.Context, r apiRequest) (_ json.RawMessage, retErr error) {
	defer scrubProviderError(ctx, &retErr, p.key)
	return pacedCall(ctx, p.pace, r, endpointClass(r) == "add", func(ctx context.Context, r apiRequest) (json.RawMessage, error) {
		return p.request(ctx, r)
	})
}

func (p *allDebrid) request(ctx context.Context, r apiRequest) (json.RawMessage, error) {
	if r.query == nil {
		r.query = url.Values{}
	}
	r.query.Set("agent", allDebridAgent)
	status, body, err := call(ctx, p.opts.HTTPClient, p.opts.BaseURL, r, func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+p.key)
	})
	if err != nil {
		if status != 0 {
			logProviderHTTPError(ctx, p.key, status, body)
		}
		return nil, err
	}
	var env adEnvelope
	derr := decodeJSON("alldebrid", body, &env)
	if status >= 200 && status < 300 && derr == nil && env.Status == "success" {
		if endpointClass(r) == "add" {
			ms := adMagnets(env.Data)
			if keepSent(ctx) {
				var err error
				ms, err = keepADUpload(env.Data)
				if err := keepUploaded(ctx, ms, err); err != nil {
					return nil, err
				}
			}
			if len(ms) > 0 && ms[0].Error != nil {
				e := ms[0].Error
				logProviderResponse(ctx, p.key, status, e.Code, e.Message)
				return nil, adRequestError(r.path, status, e.Code, cleanProviderDiagnostic(ctx, e.Message, p.key))
			}
		}
		return env.Data, nil
	}
	if derr != nil && status >= 200 && status < 300 {
		return nil, derr
	}
	logProviderResponse(ctx, p.key, status, env.Error.Code, env.Error.Message)
	return nil, adRequestError(r.path, status, env.Error.Code, cleanProviderDiagnostic(ctx, env.Error.Message, p.key))
}

func adRequestError(path string, status int, code, msg string) error {
	err := adError(status, code, msg)
	if errors.Is(err, ErrBlocked) {
		if path == "/v4/link/unlock" {
			return ErrBlockedFile
		}
		return ErrBlockedHash
	}
	return err
}

func adError(status int, code, msg string) error {
	if msg == "" {
		msg = code
	}
	switch {
	case status == http.StatusUnavailableForLegalReasons || code == "LINK_INFRINGING_FILE" || code == "MAGNET_INFRINGING_FILE":
		return ErrBlocked
	case code == "MAGNET_PROCESSING":
		return fmt.Errorf("alldebrid: %s: %w", msg, errDuplicateTorrent)
	case strings.HasPrefix(code, "AUTH_") || strings.HasSuffix(code, "MUST_BE_PREMIUM") || code == "MUST_BE_PREMIUM" || code == "FREE_TRIAL_LIMIT_REACHED" || code == "ACCOUNT_INVALID":
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrAuth)
	case code == "MAGNET_INVALID_ID" || code == "LINK_DOWN" || code == "LINK_NOT_FOUND" || code == "MAGNET_NOT_FOUND" || code == "LINK_NOT_SUPPORTED" || code == "LINK_HOST_NOT_SUPPORTED" || code == "MAGNET_LINKS_REMOVED":
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrGone)
	case code == "MAGNET_TOO_MANY_ACTIVE":
		// The account's active-magnet slots are full: nothing new is added.
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrDownloadLimit)
	case code == "MAGNET_TOO_MANY":
		// AllDebrid's account-full error: the account holds as many magnets
		// as it may. Nothing new is added, but the account still answers.
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrStoredLimit)
	case strings.Contains(code, "TOO_MANY") || strings.Contains(code, "RATE") || code == "LINK_HOST_LIMIT_REACHED":
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrRateLimited)
	case code == "MAGNET_TOO_LARGE" || code == "MAGNET_MAGNET_TOO_BIG":
		return fmt.Errorf("alldebrid: %s: %w", msg, ErrTooLarge)
	case code == "MAGNET_INVALID_URI" || code == "MAGNET_NO_URI" || code == "MAGNET_INVALID_FILE":
		return fmt.Errorf("alldebrid: %s: %w", msg, core.ErrReleaseRejected)
	case code == "MAGNET_PROCESSING_FAILED" || code == "MAGNET_CANT_BOOTSTRAP" || code == "MAGNET_TOOK_TOO_LONG":
		return fmt.Errorf("alldebrid: %s: %w", msg, errItemEnded)
	}
	if status < 300 {
		status = http.StatusBadGateway
	}
	return statusError("alldebrid", status, msg)
}

func (p *allDebrid) CheckCached(context.Context, []string) (map[string]bool, error) {
	return nil, ErrUnsupported
}

// magnets decodes data.magnets as an object (single id) or an array.
func adMagnets(data json.RawMessage) []adMagnet {
	var wrap struct {
		Magnets json.RawMessage `json:"magnets"`
		Files   json.RawMessage `json:"files"` // torrent upload returns the same fields
	}
	if json.Unmarshal(data, &wrap) != nil {
		return nil
	}
	t := bytes.TrimSpace(wrap.Magnets)
	if len(t) == 0 {
		t = bytes.TrimSpace(wrap.Files)
	}
	if len(t) == 0 {
		return nil
	}
	if t[0] == '{' {
		var m adMagnet
		if json.Unmarshal(t, &m) == nil {
			return []adMagnet{m}
		}
		return nil
	}
	var ms []adMagnet
	if json.Unmarshal(t, &ms) != nil {
		return nil
	}
	return ms
}

// adListed is one magnet of the account listing, with an absent status
// told apart from 0.
type adListed struct {
	ID         json.Number      `json:"id"`
	Hash       string           `json:"hash"`
	StatusCode *int             `json:"statusCode"`
	Error      *json.RawMessage `json:"error"`
	UploadDate json.RawMessage  `json:"uploadDate"`
}

var errADList = errors.New("alldebrid: unexpected magnet list")

// adMagnetList decodes the account listing for the ownership lookup, where
// a listing it cannot fully read is an error, never a miss: data that is
// not an object, a magnets field that is not an array or object, a null
// or hashless entry, or a non-empty object that is not one magnet. A
// missing, null, [] or {} magnets field is an empty account.
func adMagnetList(data json.RawMessage) ([]adListed, error) {
	return decodeADMagnetList(data, false)
}

// Keep assesses missing hashes per row so unrelated matches survive.
func decodeADMagnetList(data json.RawMessage, allowMissingHash bool) ([]adListed, error) {
	rows, err := adMagnetRows(data)
	if err != nil {
		return nil, err
	}
	ms := make([]adListed, 0, len(rows))
	for _, row := range rows {
		var m adListed
		if bytes.Equal(bytes.TrimSpace(row), []byte("null")) || json.Unmarshal(row, &m) != nil || (!allowMissingHash && m.Hash == "") {
			return nil, errADList
		}
		ms = append(ms, m)
	}
	return ms, nil
}

// adMagnetRows is the listing's magnets, one by one and not decoded.
func adMagnetRows(data json.RawMessage) ([]json.RawMessage, error) {
	if t := bytes.TrimSpace(data); len(t) == 0 || t[0] != '{' {
		return nil, errADList
	}
	var wrap struct {
		Magnets json.RawMessage `json:"magnets"`
	}
	if json.Unmarshal(data, &wrap) != nil {
		return nil, errADList
	}
	t := bytes.TrimSpace(wrap.Magnets)
	var rows []json.RawMessage
	switch {
	case len(t) == 0 || bytes.Equal(t, []byte("null")):
		return nil, nil
	case t[0] == '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(t, &obj) != nil {
			return nil, errADList
		}
		if len(obj) == 0 {
			return nil, nil
		}
		rows = []json.RawMessage{t}
	default:
		if json.Unmarshal(t, &rows) != nil {
			return nil, errADList
		}
	}
	return rows, nil
}

// adMagnetArray reports a listing that carries its magnets as an array, the
// only form that is the whole account.
func adMagnetArray(data json.RawMessage) bool {
	var wrap struct {
		Magnets json.RawMessage `json:"magnets"`
	}
	return json.Unmarshal(data, &wrap) == nil && bytes.HasPrefix(bytes.TrimSpace(wrap.Magnets), []byte("["))
}

func (p *allDebrid) Find(ctx context.Context, hash string) (string, error) {
	if !shadowed(ctx, lane.SiteADFind, lane.ListRead, lane.AddOnly, !lowPriority(ctx)) {
		return p.list.known(p.opts.Now(), hash), nil
	}
	return p.list.find(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *allDebrid) findBackground(ctx context.Context, hash string) string {
	return p.list.background(ctx, p.opts.Now(), hash, p.loadList)
}

func (p *allDebrid) loadList(ctx context.Context) (map[string]string, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status"})
	if err != nil {
		return nil, err
	}
	magnets, err := adMagnetList(data)
	if err != nil {
		return nil, err
	}
	m := make(map[string]string)
	for _, mg := range magnets {
		if mg.ID == "" || mg.StatusCode == nil || *mg.StatusCode > adStatusReady {
			continue
		}
		hash := strings.ToLower(mg.Hash)
		if m[hash] == "" || *mg.StatusCode == adStatusReady {
			m[hash] = mg.ID.String()
		}
	}
	return m, nil
}

// adListAlone is up to how many rows AllDebrid's list alone says that
// something is not on the account. The list has no pages and names no total,
// and nobody knows whether it ends somewhere. Real accounts hold more, so a
// longer one is no error: it shows what is there, and Keep asks for a missing
// item by its id (Observation.MissingLookup). What an upload made can be told
// from a longer one too (adHeld.made).
const adListAlone = 1000

type adHeld struct {
	live        string
	ready       bool
	failed      []string
	ids         map[string]bool
	hashPresent bool
	complete    bool   // every row was read, and the list alone says what is absent
	long        bool   // every row was read, of a list too long for that (Keep only, see made)
	top         string // the highest id
	active      int    // the account's magnets still moving, of any hash
}

// tells reports whether the item an upload answers with can be told from one
// that was there before.
func (h adHeld) tells() bool { return (h.complete || h.long) && !h.hashPresent }

// made reports whether the upload that followed this reading made item id: no
// row has it, and where the list may have left one out it is above every id
// there is. AllDebrid counts its ids up. An account where an answer was not above
// them once goes by that no more (adIDsFell). The date of an item never says that
// it is new: an upload of a torrent that is there gives the old id and moves its
// date to now.
func (h adHeld) made(id string) bool {
	return !h.ids[id] && (h.complete || h.long && adIDAbove(id, h.top))
}

// adIDAbove compares two ids (reKeepNumericID) as numbers of any length.
func adIDAbove(a, b string) bool {
	if len(a) != len(b) {
		return len(a) > len(b)
	}
	return a > b
}

// readHeld looks the hash up on the account in any state, bypassing the
// list cache. It returns a live match (downloading or ready, a ready one
// first, and whether it is ready) and the ids of failed ones; none of
// them was added by this upload, so none is Ether's to remove. A listing
// it cannot fully read is an error, never a miss; for a Keep add
// keepADHeld says which rows it has to read.
func (p *allDebrid) readHeld(ctx context.Context, hash string, read func(context.Context, apiRequest) (json.RawMessage, error)) (held adHeld, err error) {
	var reply apiReply
	data, err := read(ctx, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status", maxResponseBytes: 32 << 20, reply: &reply, strict: keepSent(ctx)})
	if err != nil {
		return held, err
	}
	var ms []adListed
	unread := false // a row that may be the hash asked for
	if keepSent(ctx) {
		ms, unread, err = keepADHeld(data)
	} else {
		ms, err = adMagnetList(data)
	}
	if err != nil {
		if keepSent(ctx) {
			err = fmt.Errorf("%w: %w", errKeepUnproven, err)
		}
		return held, err
	}
	// An absent/null field or a single object can be understood by old
	// clients but cannot attest to the whole account.
	listed := adMagnetArray(data)
	held.complete = reply.status == http.StatusOK && listed && !unread
	held.ids = make(map[string]bool, len(ms))
	for _, magnet := range ms {
		id := magnet.ID.String()
		if classifyKeepRow(magnet) == ObservedTransfer {
			held.active++
		}
		// Keep needs the id and the torrent of another item (keepADHeld) and no
		// more: an odd one would else be in the way of every trial for good.
		if !reKeepNumericID.MatchString(id) || !keepSent(ctx) && (held.ids[id] || magnet.Error != nil || magnet.StatusCode == nil || *magnet.StatusCode < 0 ||
			!isInfoHashV1(strings.ToLower(magnet.Hash))) {
			held.complete = false
		}
		if held.ids[id] = true; adIDAbove(id, held.top) {
			held.top = id
		}
		if !strings.EqualFold(magnet.Hash, hash) {
			continue
		}
		held.hashPresent = true
		if keepSent(ctx) && (!reKeepNumericID.MatchString(id) || classifyKeepRow(magnet) == ObservedUnknown) {
			unread, held.complete = true, false
			continue
		}
		if magnet.ID == "" {
			return held, errors.New("alldebrid: listed magnet has no id")
		}
		if magnet.StatusCode == nil {
			return held, errors.New("alldebrid: listed magnet has no status")
		}
		switch {
		case *magnet.StatusCode > adStatusReady:
			held.failed = append(held.failed, id)
		case *magnet.StatusCode == adStatusReady:
			if !held.ready {
				held.live, held.ready = id, true
			}
		case held.live == "":
			held.live = id
		}
	}
	if len(ms) > adListAlone {
		held.complete, held.long = false, held.complete && keepSent(ctx) && !p.pace.adIDsFell.Load()
	}
	if held.live == "" && (reply.status != http.StatusOK || keepSent(ctx) && (!listed || unread)) {
		// Keep adds nothing on a miss it cannot be sure of; Play may.
		if keepSent(ctx) {
			return held, errKeepUnproven
		}
		return held, ErrListIncomplete
	}
	return held, nil
}

// upload observes the account only after admitting the upload. Its read
// uses the normal read allowance without competing for a second concurrent
// slot. An older observation gets one refresh on the same upload slot.
func (p *allDebrid) upload(ctx context.Context, add apiRequest, hash string, canRemove bool) (data json.RawMessage, held adHeld, baseline time.Time, fresh bool, err error) {
	defer scrubProviderError(ctx, &err, p.key)
	var sent bool
	add.dispatched = &sent
	data, err = pacedCall(ctx, p.pace, add, true, func(ctx context.Context, add apiRequest) (json.RawMessage, error) {
		defer func() {
			if !sent && keepTicketOf(ctx) == nil {
				p.pace.unwindow(add.slot)
			}
		}()
		if canRemove && keepSent(ctx) {
			// The delete and the look before it need no place (readAt).
			if err := p.pace.holdTrialRoom(keepTicketOf(ctx), keepAddRequests(config.DebridAllDebrid, p.opts.ReadyPolls)); err != nil {
				return nil, err
			}
		}
		read := func(ctx context.Context, r apiRequest) (json.RawMessage, error) {
			return p.readOnAdmission(ctx, add, r)
		}
		for range 2 {
			baseline = p.opts.Now()
			var readErr error
			held, readErr = p.readHeld(ctx, hash, read)
			if now := p.opts.Now(); keepSent(ctx) && now.Sub(baseline) <= adListTakes {
				// A long list takes a while to arrive. Its age counts from then,
				// but for one that others had the time to add beside.
				baseline = now
			}
			if readErr != nil || held.live != "" {
				return nil, readErr
			}
			if keepSent(ctx) && held.active >= keepADActiveShare {
				// Keep adds nothing that could take one of the rest.
				return nil, keepDownloadUntil("alldebrid", p.opts.Now().Add(time.Minute))
			}
			if !canRemove || !held.tells() || adBaselineFresh(baseline, p.opts.Now()) {
				break
			}
		}
		keepUnprovenBy(ctx, func() error {
			switch now := p.opts.Now(); {
			case held.hashPresent: // by a failed item, which the answer may name
				return &core.SourceCooldownError{Account: config.DebridAllDebrid, Until: now.Add(answerHoldTTL), Cause: errKeepHeld}
			case !held.tells() || !adBaselineFresh(baseline, now):
				return errKeepUnproven
			}
			return nil
		})
		var written atomic.Pointer[time.Time]
		var reply apiReply
		if canRemove && held.tells() {
			add.reply = &reply
			add.wroteRequest = func() {
				now := p.opts.Now()
				written.CompareAndSwap(nil, &now)
			}
		}
		raw, sendErr := p.request(ctx, add)
		if at := written.Load(); at != nil && reply.status == http.StatusOK {
			fresh = adBaselineFresh(baseline, *at)
		}
		return raw, sendErr
	})
	return
}

func (p *allDebrid) readOnAdmission(ctx context.Context, mutation, read apiRequest) (json.RawMessage, error) {
	read, err := p.pace.onAdmission(ctx, mutation, read)
	if err != nil {
		return nil, err
	}
	return p.request(ctx, read)
}

func adBaselineFresh(observed, sent time.Time) bool {
	age := sent.Sub(observed)
	return !observed.IsZero() && age >= 0 && age <= adRemovalBaselineAge
}

func (p *allDebrid) status(ctx context.Context, id string) (*adMagnet, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status", query: url.Values{"id": {id}}})
	if err != nil {
		return nil, err
	}
	ms := adMagnets(data)
	if len(ms) == 0 {
		return nil, fmt.Errorf("alldebrid: magnet %s not listed: %w", id, ErrGone)
	}
	return &ms[0], nil
}

// files lists a ready magnet's files, flattening folders.
func (p *allDebrid) files(ctx context.Context, id string) ([]File, error) {
	return p.magnetFiles(ctx, id, "")
}

func (p *allDebrid) magnetFiles(ctx context.Context, id, expectedHash string) ([]File, error) {
	data, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/v4/magnet/files", form: url.Values{"id[]": {id}}})
	if err != nil {
		return nil, err
	}
	type node struct {
		N string            `json:"n"`
		S int64             `json:"s"`
		L string            `json:"l"`
		E []json.RawMessage `json:"e"`
	}
	var wrap struct {
		Magnets []struct {
			ID    json.Number       `json:"id"`
			Hash  json.RawMessage   `json:"hash"`
			Files []json.RawMessage `json:"files"`
		} `json:"magnets"`
	}
	if err := json.Unmarshal(data, &wrap); err != nil || len(wrap.Magnets) == 0 {
		return nil, fmt.Errorf("alldebrid: no files for magnet %s: %w", id, ErrGone)
	}
	if expectedHash != "" {
		m := wrap.Magnets[0]
		var hash string
		if len(wrap.Magnets) != 1 || m.ID.String() != id || len(m.Hash) > 0 && (json.Unmarshal(m.Hash, &hash) != nil || !strings.EqualFold(hash, expectedHash)) {
			return nil, ErrListIncomplete
		}
	}
	var out []File
	var walk func(prefix string, raws []json.RawMessage, depth int)
	walk = func(prefix string, raws []json.RawMessage, depth int) {
		if depth > 16 {
			return
		}
		for _, raw := range raws {
			var n node
			if json.Unmarshal(raw, &n) != nil {
				continue
			}
			p := path.Join(prefix, n.N)
			if len(n.E) > 0 {
				walk(p, n.E, depth+1)
				continue
			}
			if n.L != "" {
				out = append(out, File{ID: n.L, Path: p, Size: n.S, Link: n.L})
			}
		}
	}
	walk("", wrap.Magnets[0].Files, 0)
	return out, nil
}

// adClaimAnswer is what an upload answer proves. An upload of a held hash
// answers with the existing magnet and refreshes its date. Neither the
// date nor a baseline on its own authorizes removal.
func adClaimAnswer(id string, added bool, baselineAt time.Time, failed []string) claimAnswer {
	ans := claimAnswer{itemID: id, itemKind: itemTorrent, origin: originUnknown, proof: proofNone,
		baselineAt: baselineAt, baselineComplete: !baselineAt.IsZero(), noDate: true}
	switch {
	case !added:
		ans.origin, ans.proof = originReused, proofStrong
		ans.evidence = map[string]string{"baseline": "held as failed"}
	case !baselineAt.IsZero():
		// The list showed no live copy of the requested hash.
		ans.origin, ans.proof = originCreated, proofPartial
		ans.evidence = map[string]string{"baseline": "lacked hash"}
		if len(failed) > 0 {
			ans.evidence["baseline"] = "held only failed copies"
		}
	}
	return ans
}

func (p *allDebrid) Acquire(ctx context.Context, req AcquireRequest) (*Acquired, error) {
	req.provider = p
	return p.pace.acquireRemembered(ctx, req, p.opts.Now, p.acquire)
}

func (p *allDebrid) acquire(ctx context.Context, req AcquireRequest) (_ *Acquired, err error) {
	ctx = withTrackerRedaction(ctx, req.Magnet)
	if req.Private && !req.privateChecked {
		var perr error
		req, perr = prepareAcquire(ctx, p, req, false)
		if perr != nil {
			return nil, perr
		}
	}
	id, added := req.TorrentID, false
	ready := false
	freshProof := false
	// trial: a Keep add that is provably ours and may not download. Only its end
	// counts from here on: ready, or removed again.
	trial := false
	if id == "" {
		// An upload of a hash the account already holds can answer with the
		// existing magnet's id, indistinguishable from a fresh add. Look the
		// hash up first so another app's live magnet is reused, not removed.
		if !addAllowed(ctx, lane.SiteADAcquire, lane.AddOnly) {
			return nil, errBackgroundUndecided
		}
		add := apiRequest{method: http.MethodPost, path: "/v4/magnet/upload", form: url.Values{"magnets[]": {req.Magnet}}}
		if len(req.torrentData) > 0 {
			add = torrentUpload("/v4/magnet/upload/file", "files[]", req.torrentData)
		}
		att := req.claims.begin()
		if t := keepTicketOf(ctx); t != nil {
			defer p.pace.dropTrialRoom(t)
		}
		data, held, baselineAt, fresh, err := p.upload(att.bind(ctx), add, req.InfoHash, req.CachedOnly && req.RemoveUncached)
		id, ready = held.live, held.ready
		keepAddRejected(ctx, err)
		if errors.Is(err, errDuplicateTorrent) {
			if kerr := keepUnnamed(ctx, err); kerr != nil {
				att.fail(errDuplicateTorrent)
				return nil, kerr
			}
			held, err = p.readHeld(ctx, req.InfoHash, p.do)
			id, ready = held.live, held.ready
			if err == nil && id == "" {
				err = fmt.Errorf("alldebrid: torrent processing: %w", ErrPending)
			}
			if id != "" {
				att.ack(claimAnswer{itemID: id, itemKind: itemTorrent, origin: originReconciled, proof: proofWeak,
					evidence: map[string]string{"answer": "duplicate"}, noDate: true})
			} else {
				// A failed lookup cannot turn a duplicate into a rejected add.
				att.fail(errors.Join(errDuplicateTorrent, err))
			}
		} else if err != nil {
			att.fail(err)
		}
		if err != nil {
			return nil, err
		}
		if id == "" {
			ms := adMagnets(data)
			if keepSent(ctx) {
				ms, _ = keepADUpload(data) // checked as it came (request)
			}
			if len(ms) == 0 {
				return nil, errors.New("alldebrid: upload returned no magnet")
			}
			// A failed magnet held before the upload stays not ours, even
			// when the upload answers with its id.
			receipt := ms[0]
			id, ready = receipt.ID.String(), receipt.Ready != nil && *receipt.Ready
			added = !slices.Contains(held.failed, id)
			made := held.made(id) && !(keepSent(ctx) && p.pace.keepKnown().met(id))
			if !made && (keepSent(ctx) || !held.complete) { // it was there, or may have been
				baselineAt = time.Time{}
			}
			if held.long && !held.ids[id] && !adIDAbove(id, held.top) {
				p.pace.adIDsFell.Store(true)
			}
			answer := adClaimAnswer(id, added, baselineAt, held.failed)
			freshProof = added && req.CachedOnly && fresh && made && len(ms) == 1 && reKeepNumericID.MatchString(id) &&
				receipt.Error == nil && receipt.Ready != nil && !ready && isInfoHashV1(strings.ToLower(req.InfoHash)) && strings.EqualFold(receipt.Hash, req.InfoHash)
			if freshProof {
				answer.proof = proofADFresh
			}
			att.ack(answer)
			if trial = freshProof && keepSent(ctx); trial {
				att.arm()
			}
		}
	}
	told := false // a poll says that it is not cached, and a moment passed
	cleanup := func(reason claimReason) bool {
		if trial && !told && reason == reasonUncachedTrial {
			trialMoment(ctx, p.opts.PollInterval)
		}
		return req.cleanupAdded(ctx, reason, added, id, p.Remove)
	}
	defer func() {
		err = req.finishCancelledTrial(ctx, err, id, added && !ready, cleanup)
	}()
	read := func(ctx context.Context) (*adMagnet, error) { return p.addedStatus(ctx, id, req.InfoHash) }
	poll := func() (*adMagnet, error) { return read(ctx) }
	if trial {
		polling, stop := trialPolling(ctx, p.opts.Now(), p.opts.Now())
		defer stop()
		poll = func() (*adMagnet, error) { return pollTrial(ctx, polling, p.opts.PollInterval, read) }
	}
	var unread error
	for polls := 0; !ready && polls < p.opts.ReadyPolls; polls++ {
		st, err := poll()
		if errors.Is(err, errTrialUnread) {
			unread = err
			break
		}
		if err != nil {
			if errors.Is(err, ErrGone) {
				p.list.forget(id)
			}
			return nil, err
		}
		if freshProof && (st.ID.String() != id || !strings.EqualFold(st.Hash, req.InfoHash)) {
			return nil, ErrListIncomplete
		}
		if trial {
			req.claims.attemptFor(id).dated(st.UploadDate)
		}
		if st.StatusCode == adStatusReady {
			ready = true
			break
		}
		if st.StatusCode > adStatusReady { // 5+ are errors
			logProviderResponse(ctx, p.key, http.StatusOK, strconv.Itoa(st.StatusCode), "magnet failed")
			p.list.forget(id)
			cleanup(reasonFailedTrial)
			var verdict error
			switch st.StatusCode {
			case 7, 10, 15: // no download or peers within the provider's window
				verdict = errItemEnded
			case 8:
				verdict = ErrTooLarge
			case 11:
				verdict = ErrGone
			default: // upload, unpack, tracker, internal or processing error
				verdict = ErrTransport
			}
			if keepSent(ctx) && (st.StatusCode == 11 || errors.Is(verdict, ErrTransport)) {
				verdict = errKeepItemFailed // the magnet is there, and this is its end
			}
			return nil, keepEnded(ctx, fmt.Errorf("alldebrid: magnet failed (status %d): %w", st.StatusCode, verdict))
		}
		if err := sleep(ctx, p.opts.PollInterval); err != nil {
			return nil, err
		}
		told = true
	}
	if !ready {
		return nil, req.notReady(id, fmt.Errorf("alldebrid: magnet is not ready: %w", core.ErrNotCached), unread, cleanup)
	}
	files, err := p.addedFiles(ctx, id, req.InfoHash)
	if err != nil {
		if errors.Is(err, ErrGone) {
			p.list.forget(id)
		}
		return nil, err
	}
	chosen, err := req.Choose(files)
	if err != nil {
		if !keepUndecided(ctx, err) {
			cleanup(reasonFailedTrial)
		}
		return nil, err
	}
	p.list.remember(req.InfoHash, id)
	return &Acquired{TorrentID: id, File: chosen, Added: added}, nil
}

func (p *allDebrid) Link(ctx context.Context, h Handle) (DirectLink, error) {
	return p.pace.linkRemembered(ctx, h, p.opts.Now, p.link)
}

func (p *allDebrid) link(ctx context.Context, h Handle) (DirectLink, error) {
	link := h.Link
	if link == "" {
		if h.TorrentID == "" {
			return DirectLink{}, ErrGone
		}
		files, err := p.files(ctx, h.TorrentID)
		if err != nil {
			if errors.Is(err, ErrGone) {
				p.list.forget(h.TorrentID)
			}
			return DirectLink{}, err
		}
		f, err := sameFile(Payload{Path: h.Path, Size: h.Size})(files)
		if err != nil {
			return DirectLink{}, err
		}
		link = f.Link
	}
	data, err := p.do(ctx, apiRequest{method: http.MethodPost, path: "/v4/link/unlock", form: url.Values{"link": {link}}})
	if err != nil {
		return DirectLink{}, err
	}
	var out struct {
		Link     string          `json:"link"`
		Filesize int64           `json:"filesize"`
		Delayed  json.RawMessage `json:"delayed"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return DirectLink{}, errors.New("alldebrid: unexpected unlock response")
	}
	if out.Link == "" {
		// Delayed links need a second polling API; treat as temporarily unavailable.
		return DirectLink{}, fmt.Errorf("alldebrid: link generation delayed: %w", ErrPending)
	}
	return DirectLink{URL: out.Link, Size: out.Filesize, Expires: p.opts.Now().Add(allDebridLinkTTL)}, nil
}

func (p *allDebrid) Remove(ctx context.Context, torrentID string) (err error) {
	k := p.pace.keepKnown() // before the request: this account's
	if torrentID == "" {
		return nil
	}
	defer scrubProviderError(ctx, &err, p.key)
	var reply apiReply
	remove := apiRequest{method: http.MethodPost, path: "/v4/magnet/delete", form: url.Values{"id": {torrentID}}, reply: &reply}
	body, err := pacedCall(ctx, p.pace, remove, false, func(ctx context.Context, remove apiRequest) (json.RawMessage, error) {
		if look, ok := removalLookOf(ctx); ok {
			if err := p.lookBefore(ctx, remove, torrentID, look); err != nil {
				return nil, err
			}
		}
		return p.request(ctx, remove)
	})
	if err == nil {
		var result struct {
			Message string `json:"message"`
		}
		if reply.status != http.StatusOK || json.Unmarshal(body, &result) != nil || result.Message != "Magnet was successfully deleted" {
			return fmt.Errorf("alldebrid: removal not confirmed (HTTP %d): %w", reply.status, ErrTransport)
		}
	}
	if err == nil || errors.Is(err, ErrGone) {
		k.forget(ObservedTorrent, torrentID, p.opts.Now())
		p.list.forget(torrentID)
	}
	return err
}

// lookBefore rechecks the exact item after removal pacing. The normal wire guard
// still runs on the delete after this read returns.
func (p *allDebrid) lookBefore(ctx context.Context, remove apiRequest, id string, look removalLook) error {
	if !isInfoHashV1(strings.ToLower(look.hash)) || !reKeepNumericID.MatchString(id) {
		return errRemovalKept
	}
	if look.byDate && look.date == "" {
		return errRemovalTouched
	}
	var reply apiReply
	data, err := p.readOnAdmission(ctx, remove, apiRequest{method: http.MethodGet, path: "/v4.1/magnet/status", query: url.Values{"id": {id}}, reply: &reply, strict: true}) // every field is checked below
	if err != nil {
		return look.unread(err)
	}
	ms, err := adMagnetList(data)
	if reply.status != http.StatusOK || err != nil || len(ms) != 1 {
		return errRemovalKept
	}
	m := ms[0]
	if m.ID.String() != id || m.Error != nil || m.StatusCode == nil {
		return errRemovalKept
	}
	if look.owner {
		return look.stopsOwner(m.Hash, classifyKeepRow(m), adAdded(data))
	}
	return look.stops(m.Hash, adDate(m.UploadDate), *m.StatusCode >= 0 && *m.StatusCode < adStatusReady)
}

func (p *allDebrid) Account(ctx context.Context) (Account, error) {
	if !core.KeepWork(ctx) {
		ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeTest)
	}
	data, err := p.do(ctx, apiRequest{method: http.MethodGet, path: "/v4/user"})
	if err != nil {
		return Account{}, err
	}
	var out struct {
		User struct {
			Username     string `json:"username"`
			IsPremium    bool   `json:"isPremium"`
			PremiumUntil int64  `json:"premiumUntil"`
		} `json:"user"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return Account{}, errors.New("alldebrid: unexpected account response")
	}
	a := Account{User: out.User.Username, Premium: out.User.IsPremium}
	if out.User.PremiumUntil > 0 {
		a.Expires = time.Unix(out.User.PremiumUntil, 0)
	}
	return a, nil
}
