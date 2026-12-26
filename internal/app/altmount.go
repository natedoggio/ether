package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/vault"
)

const (
	altMountNZBBytes  = 50 << 20 // as the indexers' client has it
	altMountInfoBytes = 4 << 10  // the size comes before the list of the file's articles
	altMountTries     = 25       // files of one folder at the top that it may not know before no more names are tried
	altMountErrors    = 25       // files in a row that it may answer with an error
	altMountPortion   = 50       // files whose NZBs are noted at once
)

// What can be wrong with an AltMount. None of them says its address, or what was sent there.
var (
	errAltMountAddress = errors.New("that is no address of an AltMount")
	errAltMountOther   = errors.New("there is no AltMount at that address")
	errAltMountLogin   = errors.New("AltMount asks for a login")
	errAltMountAway    = errors.New("AltMount does not answer")
	errAltMountNoFile  = errors.New("AltMount has no such file")
	errAltMountTooLong = errors.New("AltMount's answer is too long")
	errAltMountBroken  = errors.New("AltMount answers with errors")
)

// altMount asks one AltMount for the NZBs behind its files, by GET, and for nothing else but a login.
// The cookie of that is all that it keeps, in memory, for one reading.
type altMount struct {
	base   string
	client *http.Client
}

// newAltMount takes an address as a person types it.
func newAltMount(address string) (*altMount, error) {
	address = strings.TrimSpace(address)
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errAltMountAddress
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	c := egress.Client(egress.CapDirect, time.Minute)
	c.Jar = jar
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &altMount{base: strings.TrimRight(u.Scheme+"://"+u.Host+u.EscapedPath(), "/"), client: c}, nil
}

// open is nil once it can be asked. A login is sent only to one that says that it wants it.
func (m *altMount) open(ctx context.Context, user, password string) error {
	data, err := m.ask(ctx, http.MethodGet, "/api/auth/config", nil, altMountInfoBytes, true)
	if err != nil && !errors.Is(err, errAltMountNoFile) && !errors.Is(err, errAltMountTooLong) {
		return err
	}
	var said struct {
		Data struct {
			Login *bool `json:"login_required"`
		} `json:"data"`
	}
	if err != nil || json.Unmarshal(data, &said) != nil || said.Data.Login == nil {
		return errAltMountOther
	}
	if !*said.Data.Login {
		return nil
	}
	if user == "" || password == "" {
		return errAltMountLogin
	}
	body, err := json.Marshal(map[string]string{"username": user, "password": password})
	if err != nil {
		return err
	}
	if _, err = m.ask(ctx, http.MethodPost, "/api/auth/login", body, altMountInfoBytes, false); errors.Is(err, errAltMountNoFile) {
		err = errAltMountOther
	}
	return err
}

// nzb is the NZB behind a file, by its name there.
func (m *altMount) nzb(ctx context.Context, name string) ([]byte, error) {
	return m.ask(ctx, http.MethodGet, "/api/files/export-nzb?path="+url.QueryEscape(name), nil, altMountNZBBytes, true)
}

var reAltMountSize = regexp.MustCompile(`"file_size"\s*:\s*(\d{1,18})\s*[,}]`)

// size is how large a file is, 0 if the beginning of the answer does not say it.
func (m *altMount) size(ctx context.Context, name string) (int64, error) {
	data, err := m.ask(ctx, http.MethodGet, "/api/files/info?path="+url.QueryEscape(name), nil, altMountInfoBytes, false)
	if err != nil {
		return 0, err
	}
	var n int64
	if is := reAltMountSize.FindSubmatch(data); is != nil {
		n, _ = strconv.ParseInt(string(is[1]), 10, 64)
	}
	return n, nil
}

// ask reads at most limit bytes of an answer; one that is longer is none, if all of it is wanted.
func (m *altMount) ask(ctx context.Context, method, endpoint string, body []byte, limit int64, whole bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(egress.WithOperatorCredential(ctx), method, m.base+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errAltMountAddress
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", httpclient.UserAgent())
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, cmp.Or(ctx.Err(), errAltMountAway)
	}
	defer resp.Body.Close()
	switch code := resp.StatusCode; {
	case code == http.StatusOK:
	case code == http.StatusUnauthorized, code == http.StatusForbidden, code == http.StatusBadRequest && method == http.MethodPost:
		return nil, errAltMountLogin
	case code >= 300 && code < 400: // it leads elsewhere
		return nil, errAltMountOther
	case code == http.StatusNotFound:
		return nil, errAltMountNoFile
	case code == http.StatusBadRequest, code == http.StatusInternalServerError: // as it says of a file that it has and cannot read
		return nil, errAltMountBroken
	default:
		return nil, errAltMountAway
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, cmp.Or(ctx.Err(), errAltMountAway)
	}
	if int64(len(data)) > limit {
		if whole {
			return nil, errAltMountTooLong
		}
		data = data[:limit]
	}
	return data, nil
}

// altMountPlaces turns paths of a server into names of AltMount's. The folder in front of them is where
// its files are for the server. That is learned from the first file that AltMount knows.
type altMountPlaces struct {
	known  map[string][]string // the folders in front, by the first folder of a path
	misses map[string]int      // files that it did not know, by the same
}

func (p *altMountPlaces) split(file string) (whole string, folders []string) {
	whole = path.Clean("/" + strings.TrimLeft(slashArrPath(file), "/"))
	return whole, strings.Split(whole[1:], "/")
}

// names are what a file can be called there, the most likely first: by the folders in front that are
// known, and then by any, as a second one can lie below the same folder.
func (p *altMountPlaces) names(file string) (out []string) {
	whole, folders := p.split(file)
	for _, front := range p.known[folders[0]] {
		if name, ok := strings.CutPrefix(whole, front+"/"); ok && strings.Contains(name, "/") {
			out = append(out, "/"+name)
		}
	}
	if p.misses[folders[0]] >= altMountTries {
		return out
	}
	for n := 0; n <= min(len(folders)-2, 8); n++ { // never by the name of the file alone
		if name := "/" + strings.Join(folders[n:], "/"); !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// is notes that name is what file is called there.
func (p *altMountPlaces) is(file, name string) {
	whole, folders := p.split(file)
	if front := strings.TrimSuffix(whole, name); !slices.Contains(p.known[folders[0]], front) {
		p.known[folders[0]] = append(p.known[folders[0]], front)
	}
}

func (p *altMountPlaces) isNot(file string) {
	_, folders := p.split(file)
	p.misses[folders[0]]++
}

// altMountRead brings the NZBs of an import's files into the vault.
type altMountRead struct {
	from   *altMount
	store  vault.Store
	places altMountPlaces
	holds  []func()
	broken int // files in a row that it answered with an error
}

func newAltMountRead(from *altMount, store vault.Store) *altMountRead {
	return &altMountRead{from: from, store: store, places: altMountPlaces{known: map[string][]string{}, misses: map[string]int{}}}
}

// release lets go of what was put, once it is noted.
func (r *altMountRead) release() {
	for _, let := range r.holds {
		let()
	}
	r.holds = nil
}

// files are those of one download of the server's, which have one NZB: it is asked for once. One that
// AltMount had to make anew from a single file is of that file alone. What is found so far is beside
// an error.
func (r *altMountRead) files(ctx context.Context, files []keep.UnstoredCopy) (out []keep.StoredCopy, _ error) {
	shared := ""
	var rest []keep.UnstoredCopy
	for _, f := range files {
		is := keep.StoredCopy{Row: f.Row, File: f.File, Key: shared}
		var err error
		if f.Size == 0 {
			is.Key, is.Size, err = r.streamed(ctx, f)
		} else if shared == "" {
			var pack, there bool
			if is.Key, pack, there, err = r.known(ctx, f); pack {
				shared = is.Key
			} else if !there {
				rest = append(rest, f)
			}
		}
		if err != nil {
			return out, err
		}
		if is.Key != "" {
			out = append(out, is)
		}
	}
	if shared != "" {
		for _, f := range rest {
			out = append(out, keep.StoredCopy{Row: f.Row, File: f.File, Key: shared})
		}
	}
	return out, nil
}

// known is the NZB of a file whose size the server knows, by any name that it can have there. Which
// video of the NZB it is, and whether it is one, is found by that size later. pack is whether other
// files can be from it. The first name with an NZB is the file's, and it has no other one then: there is
// no key if that is of no use.
func (r *altMountRead) known(ctx context.Context, f keep.UnstoredCopy) (key string, pack, there bool, _ error) {
	var names, ats []string
	for _, at := range f.At {
		for _, name := range r.places.names(at) {
			if !slices.Contains(names, name) {
				names, ats = append(names, name), append(ats, at)
			}
		}
	}
	n, err := r.try(names, func(name string) (err error) {
		key, pack, err = r.put(ctx, f, name)
		return err
	})
	if n >= 0 {
		r.places.is(ats[n], names[n])
	} else if err == nil && len(f.At) > 0 {
		r.places.isNot(f.At[0])
	}
	return key, pack, n >= 0, err
}

// streamed is the NZB and the size of a file that the server has a .strm for: by the name in that, whole,
// and by no other. As both come from AltMount, nothing would show that they are of another file.
func (r *altMountRead) streamed(ctx context.Context, f keep.UnstoredCopy) (key string, size int64, _ error) {
	if len(f.At) != 1 {
		return "", 0, nil
	}
	_, err := r.try(f.At, func(name string) (err error) {
		if size, err = r.from.size(ctx, name); err == nil && size > 0 {
			key, _, err = r.put(ctx, f, name)
		}
		return err
	})
	return key, size, err
}

// put brings the NZB behind name into the vault, where it is held for r, and goes by itself after a while
// if nobody notes it. One that is there already stays as it is. There is no key if it is none that Ether
// would play: what is wrong with one NZB is of its file alone.
func (r *altMountRead) put(ctx context.Context, f keep.UnstoredCopy, name string) (key string, pack bool, _ error) {
	data, err := r.from.nzb(ctx, name)
	if errors.Is(err, errAltMountTooLong) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	doc, err := nzb.ParseMedia(data)
	if err != nil {
		return "", false, nil
	}
	r.holds = append(r.holds, vault.Hold(r.store, string(vault.ContentKey(doc))))
	stored, err := r.store.Put(ctx, vault.PutRequest{Release: core.Release{Name: f.Name}, NZB: nzb.WithoutHints(data), Source: vault.ArrPendingSource, Private: true, OnlyNew: true})
	if errors.Is(err, vault.ErrDead) || errors.Is(err, vault.ErrUnstorable) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	parts := 0 // one made anew has the files for repair beside the video
	for _, file := range doc.Files {
		if file.Info.Kind != nzb.KindPar2 {
			parts++
		}
	}
	return string(stored), parts > 1, nil
}

// try asks for a file by these names, until AltMount has one, and says which. Only that there is no such
// file lets it ask by the next: an error is of a file that is there. One that answers so for many files
// in a row is errAltMountBroken.
func (r *altMountRead) try(names []string, ask func(name string) error) (int, error) {
	for n, name := range names {
		switch err := ask(name); {
		case errors.Is(err, errAltMountNoFile):
			continue
		case errors.Is(err, errAltMountBroken):
			if r.broken++; r.broken >= altMountErrors {
				return -1, err
			}
			return n, nil
		case err != nil:
			return -1, err
		}
		r.broken = 0
		return n, nil
	}
	r.broken = 0
	return -1, nil
}

// altMountState is how far a reading is.
type altMountState struct {
	// State is reading, done, login (it wants one again), away, other, broken (it answers with errors),
	// full (the vault), ended (the import went on or was read anew) or failed.
	State string `json:"state"`
	Done  int    `json:"done"`
	Total int    `json:"total"`
	Found int    `json:"found"`

	row int64 // the first of the files' in the import
}

// altMountReads are the readings of this server, by the connection of the import.
type altMountReads struct {
	mu   sync.Mutex
	last map[string]*altMountState
	stop map[string]context.CancelFunc
}

// of is the last one of an import whose first row is that: one of titles that were read before is over.
func (l *altMountReads) of(source string, first int64) *altMountState {
	l.mu.Lock()
	defer l.mu.Unlock()
	if is := l.last[source]; is != nil && (is.row == 0 || is.row >= first) {
		now := *is
		return &now
	}
	return nil
}

// forget ends a reading, as the import goes on without it.
func (l *altMountReads) forget(source string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if stop := l.stop[source]; stop != nil {
		stop()
	}
	delete(l.last, source)
	delete(l.stop, source)
}

// begin is the state of a new reading that stop ends, nil if one is under way. before is that of the last.
func (l *altMountReads) begin(source string, stop context.CancelFunc) (is, before *altMountState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if before = l.last[source]; before != nil && before.State == "reading" {
		return nil, nil
	}
	if l.last == nil {
		l.last, l.stop = map[string]*altMountState{}, map[string]context.CancelFunc{}
	}
	is = &altMountState{State: "reading"}
	l.last[source], l.stop[source] = is, stop
	return is, before
}

// fails puts back what was before a reading that could not begin. It is false if the import went on
// meanwhile.
func (l *altMountReads) fails(source string, is, before *altMountState) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last[source] != is {
		return false
	}
	delete(l.stop, source)
	if delete(l.last, source); before != nil {
		l.last[source] = before
	}
	return true
}

// runs has stop end the reading from now on. It is false if that was before.
func (l *altMountReads) runs(source string, is *altMountState, stop context.CancelFunc) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last[source] != is {
		return false
	}
	l.stop[source] = stop
	return true
}

func (l *altMountReads) set(is *altMountState, change func(*altMountState)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	change(is)
}

// readAltMount begins to bring the NZBs of an import's files in from an AltMount, behind the answer.
// Only whether it can be asked is waited for. An import that goes on ends it from the first moment.
func (a *App) readAltMount(ctx context.Context, s *keep.Service, p keep.Principal, source, address, user, password string) error {
	from, err := newAltMount(address)
	if err != nil {
		return err
	}
	asks, stop := context.WithCancel(ctx)
	defer stop()
	is, before := a.altMounts.begin(source, stop)
	if is == nil {
		return nil // that one goes on
	}
	files, err := s.UnstoredCopies(asks, p, source)
	if err == nil {
		a.altMounts.set(is, func(is *altMountState) {
			if is.Total = len(files); len(files) > 0 {
				is.row = files[0].Row
			}
		})
		if err = from.open(asks, user, password); err == nil {
			err = asks.Err()
		}
	}
	if err == nil && !a.workers.Start(func(ctx context.Context) {
		ctx, stop := context.WithCancel(core.WithKeptBackground(behind(ctx)))
		defer stop()
		if !a.altMounts.runs(source, is, stop) {
			return
		}
		state := "done"
		err := a.bringFromAltMount(ctx, s, p, source, newAltMountRead(from, a.vault), files, is)
		for _, of := range []struct {
			err   error
			state string
		}{{errAltMountLogin, "login"}, {errAltMountAway, "away"}, {errAltMountOther, "other"}, {errAltMountBroken, "broken"}, {vault.ErrNoRoom, "full"}, {keep.ErrImportMoved, "ended"}, {err, "failed"}} {
			if err != nil && errors.Is(err, of.err) {
				state = of.state
				break
			}
		}
		if ctx.Err() != nil {
			state = "ended"
		} else if state == "failed" {
			a.log.Warn("NZBs from AltMount", "err", err)
		}
		a.altMounts.set(is, func(is *altMountState) { is.State = state })
	}) {
		err = context.Canceled
	}
	if err != nil && !a.altMounts.fails(source, is, before) {
		err = keep.ErrImportMoved
	}
	return err
}

// bringFromAltMount goes over the files, a download at a time, and notes them in portions, also those that
// are not found: so it hears that the import has gone on. What is noted stays, whatever comes after it.
func (a *App) bringFromAltMount(ctx context.Context, s *keep.Service, p keep.Principal, source string, r *altMountRead, files []keep.UnstoredCopy, is *altMountState) error {
	defer r.release()
	var downloads [][]keep.UnstoredCopy
	at := map[string]int{}
	for _, f := range files {
		if n, ok := at[f.Download]; ok && f.Download != "" {
			downloads[n] = append(downloads[n], f)
			continue
		}
		at[f.Download] = len(downloads)
		downloads = append(downloads, []keep.UnstoredCopy{f})
	}
	var asked []keep.StoredCopy
	done := 0
	note := func() error {
		if len(asked) == 0 {
			return nil
		}
		found, err := s.NoteStored(ctx, p, source, asked)
		if err != nil {
			return err
		}
		a.altMounts.set(is, func(is *altMountState) { is.Done, is.Found = done, is.Found+found })
		asked = nil
		r.release()
		return nil
	}
	for _, of := range downloads {
		got, err := r.files(ctx, of)
		asked = append(asked, got...)
		if err != nil {
			return errors.Join(note(), err)
		}
		for _, f := range of {
			if !slices.ContainsFunc(got, func(is keep.StoredCopy) bool { return is.Row == f.Row && is.File == f.File }) {
				asked = append(asked, keep.StoredCopy{Row: f.Row, File: f.File})
			}
		}
		if done += len(of); len(asked) >= altMountPortion {
			if err := note(); err != nil {
				return err
			}
			continue
		}
		a.altMounts.set(is, func(is *altMountState) { is.Done = done })
	}
	return note()
}
