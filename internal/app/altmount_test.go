package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// fakeAltMount has NZBs and sizes of files by their names. It fails the test at every request that is
// no GET of these two or its login.
type fakeAltMount struct {
	*testing.T
	*httptest.Server
	mu      sync.Mutex
	nzbs    map[string]string
	sizes   map[string]string // the answer about a file
	login   bool
	fails   map[string]bool // names at which it cannot make the NZB
	asked   []string        // the names, in their order
	logins  int
	expires int // requests until the login is over, 0 for never
	answer  func(w http.ResponseWriter, r *http.Request) bool
}

const altMountPassword, altMountCookie = "topsecretpassword", "topsecretcookie"

func newFakeAltMount(t *testing.T) *fakeAltMount {
	m := &fakeAltMount{T: t, nzbs: map[string]string{}, sizes: map[string]string{}}
	m.Server = httptest.NewServer(m)
	t.Cleanup(m.Close)
	return m
}

func (m *fakeAltMount) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	at, ok := strings.CutPrefix(r.URL.Path, "/mount/api/")
	if !ok || r.Method != http.MethodGet && (r.Method != http.MethodPost || at != "auth/login") {
		m.Errorf("%s %s", r.Method, r.URL.Path)
		return
	}
	if m.answer != nil && m.answer(w, r) {
		return
	}
	switch at {
	case "auth/config":
		fmt.Fprintf(w, `{"data":{"login_required":%t},"success":true}`, m.login)
		return
	case "auth/login":
		m.logins++
		var is struct{ Username, Password string }
		if !m.login || json.NewDecoder(r.Body).Decode(&is) != nil || is.Username != "me" || is.Password != altMountPassword {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "JWT", Value: altMountCookie, Path: "/", HttpOnly: true})
		fmt.Fprint(w, `{"success":true}`)
		return
	}
	if c, err := r.Cookie("JWT"); m.login && (err != nil || c.Value != altMountCookie) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if m.expires > 0 {
		if m.expires--; m.expires == 0 {
			m.login = true
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	name := r.URL.Query().Get("path")
	switch at {
	case "files/export-nzb":
		m.asked = append(m.asked, name)
		if m.fails[name] {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if m.nzbs[name] != "" {
			fmt.Fprint(w, m.nzbs[name])
			return
		}
	case "files/info":
		if m.asked = append(m.asked, "size of "+name); m.sizes[name] != "" {
			fmt.Fprint(w, m.sizes[name])
			return
		}
	default:
		m.Errorf("GET %s", r.URL.Path)
	}
	w.WriteHeader(http.StatusNotFound)
}

func (m *fakeAltMount) address() string { return m.URL + "/mount/" }

func (m *fakeAltMount) names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.asked)
}

// altMountNZB is an NZB of so many files.
func altMountNZB(name string, files int) string {
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0"?><nzb><head><meta type="password">pw</meta></head>`)
	for n := range files {
		fmt.Fprintf(&doc, `<file subject="&quot;%s.%d.mkv&quot; yEnc (1/1)" poster="A" date="1"><groups><group>test</group></groups><segments><segment bytes="900" number="1">%s-%d@test</segment></segments></file>`, name, n, name, n)
	}
	return doc.String() + `</nzb>`
}

func altMountVault(t *testing.T) vault.Store {
	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := vault.Open(t.Context(), vault.Options{DB: store.OpenTest(t), Dir: t.TempDir(), Sealer: sealer})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Which NZB each file of a download gets, and what is asked for that.
func TestAltMountFiles(t *testing.T) {
	const at = "/mnt/mount/complete/tv/Signal.S01-GRP/"
	const there = "/complete/tv/Signal.S01-GRP/"
	file := func(n int, size int64, paths ...string) keep.UnstoredCopy {
		if paths == nil {
			paths = []string{fmt.Sprintf("%s%d.mkv", at, n)}
		}
		return keep.UnstoredCopy{Row: 1, File: n, Size: size, Name: "Signal.S01-GRP", At: paths}
	}
	info := func(n int64) string {
		return fmt.Sprintf(`{"data":{"file_size":%d,"segments":[`, n) + strings.Repeat(`{},`, 20_000)
	}
	pack, one := altMountNZB("pack", 3), altMountNZB("one", 1)
	repaired := func(name string) string { // as AltMount makes one anew
		file, _, _ := strings.Cut(altMountNZB(name+"-par", 2)[strings.Index(altMountNZB(name+"-par", 2), "<file"):], "</nzb>")
		return strings.Replace(altMountNZB(name, 1), "</nzb>", strings.ReplaceAll(strings.Replace(file, ".0.mkv", ".mkv.par2", 1), ".1.mkv", ".mkv.vol0+1.par2")+"</nzb>", 1)
	}
	for _, tc := range []struct {
		name  string
		nzbs  map[string]string
		sizes map[string]string
		files []keep.UnstoredCopy
		want  string // file:size of the NZB of the first of its name
		asked int
	}{
		{"a file", map[string]string{there + "1.mkv": one}, nil, []keep.UnstoredCopy{file(1, 9)}, "1:0:one", 3},
		{"a pack is asked for once", map[string]string{there + "1.mkv": pack, there + "2.mkv": pack, there + "3.mkv": pack}, nil, []keep.UnstoredCopy{file(1, 9), file(2, 9), file(3, 9)}, "1:0:pack 2:0:pack 3:0:pack", 3},
		{"a pack of which it does not know the first file", map[string]string{there + "2.mkv": pack}, nil, []keep.UnstoredCopy{file(1, 9), file(2, 9), file(3, 9)}, "2:0:pack 3:0:pack 1:0:pack", 8},
		{"one that it made anew from a file is of that file", map[string]string{there + "1.mkv": one, there + "2.mkv": altMountNZB("two", 1)}, nil, []keep.UnstoredCopy{file(1, 9), file(2, 9)}, "1:0:one 2:0:two", 4},
		{"a pack, made anew from each file with its files for repair", map[string]string{there + "1.mkv": repaired("one"), there + "2.mkv": repaired("two")}, nil, []keep.UnstoredCopy{file(1, 9), file(2, 9)}, "1:0:one 2:0:two", 4},
		{"a .strm goes by the name in it", map[string]string{there + "1.mkv": one}, map[string]string{there + "1.mkv": info(77)}, []keep.UnstoredCopy{file(1, 0, there+"1.mkv")}, "1:77:one", 2},
		{"each .strm of a pack by its own", map[string]string{there + "1.mkv": pack, there + "2.mkv": pack}, map[string]string{there + "1.mkv": info(71), there + "2.mkv": info(72)}, []keep.UnstoredCopy{file(1, 0, there+"1.mkv"), file(2, 0, there+"2.mkv"), file(3, 0, there+"3.mkv")}, "1:71:pack 2:72:pack", 5},
		{"a .strm by the whole name alone", map[string]string{"/Title/1.mkv": one}, map[string]string{"/Title/1.mkv": info(77)}, []keep.UnstoredCopy{file(1, 0, "/original/Title/1.mkv")}, "", 1},
		{"a .strm, nothing that was learned", map[string]string{there + "1.mkv": pack, there + "2.mkv": pack}, map[string]string{there + "2.mkv": info(72)}, []keep.UnstoredCopy{file(1, 9), file(2, 0, at+"2.mkv")}, "1:0:pack", 4},
		{"a size and an NZB of two names", map[string]string{"/old/1.mkv": one}, map[string]string{"/new/1.mkv": info(77)}, []keep.UnstoredCopy{file(1, 0, "/new/1.mkv", "/old/1.mkv")}, "", 0},
		{"an answer that does not begin with the size", map[string]string{there + "1.mkv": one}, map[string]string{there + "1.mkv": `{"data":{"segments":[` + strings.Repeat(`{},`, 3000) + `],"file_size":77}}`}, []keep.UnstoredCopy{file(1, 0, there+"1.mkv")}, "", 1},
		{"one made anew, whose dates are in milliseconds", map[string]string{there + "1.mkv": strings.ReplaceAll(one, `date="1"`, `date="1798271141618"`), there + "2.mkv": altMountNZB("two", 1)}, nil, []keep.UnstoredCopy{file(1, 9), file(2, 9)}, "1:0:one 2:0:two", 4},
		{"what is no NZB is still that file's", map[string]string{there + "1.mkv": "<html>", "/tv/Signal.S01-GRP/1.mkv": one}, nil, []keep.UnstoredCopy{file(1, 9)}, "", 3},
		{"and one with a program in it", map[string]string{there + "1.mkv": strings.ReplaceAll(one, ".mkv", ".exe"), "/tv/Signal.S01-GRP/1.mkv": one}, nil, []keep.UnstoredCopy{file(1, 9)}, "", 3},
		{"and one that is too large", map[string]string{there + "1.mkv": one + strings.Repeat(" ", altMountNZBBytes), "/tv/Signal.S01-GRP/1.mkv": one}, nil, []keep.UnstoredCopy{file(1, 9)}, "", 3},
		{"and it gets no other file's of its download", map[string]string{there + "1.mkv": "<html>", there + "2.mkv": pack}, nil, []keep.UnstoredCopy{file(1, 9), file(2, 9)}, "2:0:pack", 4},
		{"no bare name behind a folder that was learned", map[string]string{"/tv/1.mkv": one, "/2.mkv": pack}, nil, []keep.UnstoredCopy{file(1, 9, "/mnt/tv/1.mkv"), file(2, 9, "/mnt/2.mkv")}, "1:0:one", 3},
		{"the path of the link before that of the history", map[string]string{"/tv/a.mkv": one, there + "1.mkv": pack}, nil, []keep.UnstoredCopy{file(1, 9, "/tv/a.mkv", at+"1.mkv")}, "1:0:one", 1},
		{"the next path if it does not know the first", map[string]string{there + "1.mkv": one}, nil, []keep.UnstoredCopy{file(1, 9, "/tv/a.mkv", at+"1.mkv")}, "1:0:one", 4},
		{"a path of another system", map[string]string{"/tv/Signal/1.mkv": one}, nil, []keep.UnstoredCopy{file(1, 9, `T:\mount\tv\Signal\1.mkv`)}, "1:0:one", 3},
		{"a second mount below the first one's folder", map[string]string{"/mount/tv/A/1.mkv": one, "/tv/B/2.mkv": altMountNZB("two", 1)}, nil, []keep.UnstoredCopy{file(1, 9, "/mnt/mount/tv/A/1.mkv"), file(2, 9, "/mnt/mount/tv/B/2.mkv")}, "1:0:one 2:0:two", 5},
		{"never by the name of a file alone", map[string]string{"/1.mkv": one}, nil, []keep.UnstoredCopy{file(1, 9)}, "", 5},
		{"what is no NZB", map[string]string{there + "1.mkv": "<html>Sign in</html>"}, nil, []keep.UnstoredCopy{file(1, 9)}, "", 3},
		{"one with a program in it", map[string]string{there + "1.mkv": strings.ReplaceAll(one, ".mkv", ".exe")}, nil, []keep.UnstoredCopy{file(1, 9)}, "", 3},
		{"one that is too large", map[string]string{there + "1.mkv": one + strings.Repeat(" ", altMountNZBBytes)}, nil, []keep.UnstoredCopy{file(1, 9)}, "", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeAltMount(t)
			m.nzbs, m.sizes = tc.nzbs, tc.sizes
			from, err := newAltMount(m.address())
			if err != nil {
				t.Fatal(err)
			}
			r := newAltMountRead(from, altMountVault(t))
			got, err := r.files(t.Context(), tc.files)
			if err != nil {
				t.Fatal(err)
			}
			var said []string
			for _, c := range got {
				rec, err := r.store.Get(t.Context(), vault.Key(c.Key))
				if err != nil {
					t.Fatal(err)
				}
				if pw := rec.NZB.Meta["password"]; !slices.Equal(pw, []string{"pw"}) {
					t.Errorf("password %q", pw)
				}
				name, _, _ := strings.Cut(rec.NZB.Files[0].Name, ".")
				said = append(said, fmt.Sprintf("%d:%d:%s", c.File, c.Size, name))
			}
			if got := strings.Join(said, " "); got != tc.want || len(m.asked) != tc.asked {
				t.Errorf("%q, want %q; asked %q, want %d", got, tc.want, m.asked, tc.asked)
			}
		})
	}
}

// Where the mount is for the server is learned once. A folder of which AltMount knows nothing is not
// asked for at every file.
func TestAltMountPlaces(t *testing.T) {
	p := newAltMountRead(nil, nil).places
	if got, want := p.names("/mnt/mount/tv/Rel/a.mkv"), []string{"/mnt/mount/tv/Rel/a.mkv", "/mount/tv/Rel/a.mkv", "/tv/Rel/a.mkv", "/Rel/a.mkv"}; !slices.Equal(got, want) {
		t.Errorf("at first %q", got)
	}
	p.is("/mnt/mount/tv/Rel/a.mkv", "/tv/Rel/a.mkv")
	if got := p.names("/mnt/mount/films/B/b.mkv"); got[0] != "/films/B/b.mkv" {
		t.Errorf("then %q", got)
	}
	if got := p.names("/mnt/other/B/b.mkv"); len(got) != 3 {
		t.Errorf("beside it %q", got)
	}
	p.is("/tv/Rel/a.mkv", "/tv/Rel/a.mkv")
	if got := p.names("/tv/Else/c.mkv"); got[0] != "/tv/Else/c.mkv" {
		t.Errorf("without one in front %q", got)
	}
	if got := p.names("/mnt/mount/../../etc/x/y"); slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, "..") }) {
		t.Errorf("%q", got)
	}
	for range altMountTries {
		if len(p.names("/data/x/y.mkv")) == 0 {
			t.Fatal("given up too early")
		}
		p.isNot("/data/x/y.mkv")
	}
	if got := p.names("/data/z/y.mkv"); len(got) != 0 {
		t.Errorf("still asked for: %q", got)
	}
	p.misses["mnt"] = altMountTries
	if got := p.names("/mnt/mount/films/B/b.mkv"); !slices.Equal(got, []string{"/films/B/b.mkv"}) {
		t.Errorf("only as it is known: %q", got)
	}
}

// What an address can be, and what answers there.
func TestAltMountOpens(t *testing.T) {
	for address, ok := range map[string]bool{"mount:8080": true, "http://mount/altmount/": true, " https://mount ": true, "": false, "ftp://mount": false, "http://me:pw@mount": false, "http://mount?key=1": false, "http://mount#x": false, "http://": false} {
		if _, err := newAltMount(address); (err == nil) != ok {
			t.Errorf("%q: %v", address, err)
		}
	}
	for _, tc := range []struct {
		name       string
		login      bool
		user, pass string
		answer     func(w http.ResponseWriter, r *http.Request) bool
		want       error
		logins     int
	}{
		{name: "without a login"},
		{name: "a login that nobody asked for is not sent", user: "me", pass: altMountPassword},
		{name: "it asks for one", login: true, want: errAltMountLogin},
		{name: "a wrong one", login: true, user: "me", pass: "x", want: errAltMountLogin, logins: 1},
		{name: "one that it cannot read", login: true, user: "me", pass: "x", answer: func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodPost {
				w.WriteHeader(400)
			}
			return r.Method == http.MethodPost
		}, want: errAltMountLogin},
		{name: "it answers with errors", answer: func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(500); return true }, want: errAltMountBroken},
		{name: "the right one", login: true, user: "me", pass: altMountPassword, logins: 1},
		{name: "another program", answer: func(w http.ResponseWriter, _ *http.Request) bool { fmt.Fprint(w, "<html>"); return true }, want: errAltMountOther},
		{name: "nothing of the kind", answer: func(w http.ResponseWriter, r *http.Request) bool { http.NotFound(w, r); return true }, want: errAltMountOther},
		{name: "it leads elsewhere", answer: func(w http.ResponseWriter, r *http.Request) bool { http.Redirect(w, r, "/login", 302); return true }, want: errAltMountOther},
		{name: "a proxy without it", answer: func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(502); return true }, want: errAltMountAway},
	} {
		m := newFakeAltMount(t)
		m.login, m.answer = tc.login, tc.answer
		from, err := newAltMount(m.address())
		if err != nil {
			t.Fatal(err)
		}
		if err := from.open(t.Context(), tc.user, tc.pass); !errors.Is(err, tc.want) || m.logins != tc.logins {
			t.Errorf("%s: %v, %d logins", tc.name, err, m.logins)
		}
	}
	m := newFakeAltMount(t)
	m.Close()
	from, err := newAltMount(m.address())
	if err != nil {
		t.Fatal(err)
	}
	if err := from.open(t.Context(), "me", altMountPassword); !errors.Is(err, errAltMountAway) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("off: %v", err)
	}
}

// altMountImport is an import that waits for its confirmation, of films with a file each that came from
// Usenet, by the paths of the server's history.
type altMountImport struct {
	*testing.T
	*App
	mount *fakeAltMount
	logs  *strings.Builder
}

func newAltMountImport(t *testing.T, films int) *altMountImport {
	w := &altMountImport{T: t, App: setupTestAppOwnerWith(t, Options{}), mount: newFakeAltMount(t), logs: &strings.Builder{}}
	w.log = slog.New(slog.NewTextHandler(w.logs, nil))
	if err := w.cfg.Update(func(c *config.Config) error {
		c.Keep.Enabled = true
		c.ArrIntegrations = []config.ArrIntegration{{ID: "films", Kind: "radarr", URL: "http://127.0.0.1:1", APIKey: "key"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w.read(films)
	return w
}

func (w *altMountImport) read(films int) {
	w.Helper()
	w.exec(`DELETE FROM keep_imports`)
	for n := 1; n <= films; n++ {
		detail, err := json.Marshal(keep.ImportTitle{Name: "A Film", Year: 2020, Wanted: true, Copies: []keep.ImportCopy{{File: n, Size: 9, Other: true, Name: "A.Film-GRP", Download: fmt.Sprint("nzo_", n), At: []string{fmt.Sprintf("/mnt/mount/films/A.Film-GRP/%d.mkv", n)}}}})
		if err != nil {
			w.Fatal(err)
		}
		w.exec(`INSERT INTO keep_imports(source,item,title_key,by_id,step,arr_profile,detail,created_at) VALUES('films',?,?,1,?,4,?,?)`, n, core.MovieKey(int64(70+n)), keep.ImportReady, string(detail), time.Now().UnixMilli())
	}
}

func (w *altMountImport) exec(q string, args ...any) {
	w.Helper()
	if _, err := w.db.ExecContext(w.Context(), q, args...); err != nil {
		w.Fatal(err)
	}
}

func (w *altMountImport) has(films ...int) {
	w.mount.mu.Lock()
	defer w.mount.mu.Unlock()
	for _, n := range films {
		w.mount.nzbs[fmt.Sprintf("/films/A.Film-GRP/%d.mkv", n)] = altMountNZB(fmt.Sprint("film", n), 1)
	}
}

func (w *altMountImport) ask(method, at, body string, code int) (out arrImportDTO) {
	w.Helper()
	got := doAdminAPI(w.T, w.App, method, "/api/arr-integrations/films/keep"+at, body)
	for _, secret := range []string{altMountPassword, altMountCookie, w.mount.URL, "127.0.0.1"} {
		if strings.Contains(got.Body.String(), secret) {
			w.Errorf("the answer has %s: %s", secret, got.Body)
		}
	}
	if got.Code != code || code == 200 && json.Unmarshal(got.Body.Bytes(), &out) != nil {
		w.Fatalf("%s %s: %d %s", method, at, got.Code, got.Body)
	}
	return out
}

// bring has AltMount read, and waits until that is over.
func (w *altMountImport) bring() altMountState {
	w.Helper()
	body, _ := json.Marshal(map[string]string{"address": w.mount.address(), "user": "me", "password": altMountPassword})
	w.ask("POST", "/altmount", string(body), 200)
	return w.over()
}

func (w *altMountImport) over() altMountState {
	w.Helper()
	for range 2000 {
		if is := w.altMounts.of("films", 0); is == nil || is.State != "reading" {
			if is == nil {
				return altMountState{}
			}
			return *is
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.Fatal("it does not end")
	return altMountState{}
}

func (w *altMountImport) count(q string) (n int) {
	w.Helper()
	if err := w.db.QueryRowContext(w.Context(), q).Scan(&n); err != nil {
		w.Fatal(err)
	}
	return n
}

// The summary counts anew with what AltMount has, a second reading goes on with what is left, and no
// row, log or answer has the address, the login or the cookie.
func TestAltMountInAnImport(t *testing.T) {
	w := newAltMountImport(t, 3)
	w.mount.login = true
	if got := w.ask("GET", "", "", 200); got.Unstored != 3 || got.AltMount != nil {
		t.Fatalf("at first %+v", got)
	}
	if got := doAdminAPI(t, w.App, "POST", "/api/arr-integrations/films/keep/altmount", `{"address":"`+w.mount.address()+`"}`); got.Code != 409 || !strings.Contains(got.Body.String(), `"altmount_login"`) {
		t.Errorf("without a login: %d %s", got.Code, got.Body)
	}
	w.has(1)
	if is := w.bring(); is.State != "done" || is.Done != 3 || is.Total != 3 || is.Found != 1 {
		t.Errorf("%+v", is)
	}
	if got := w.ask("GET", "", "", 200); got.Unstored != 2 || got.State != "ready" || got.AltMount == nil || got.AltMount.Found != 1 {
		t.Errorf("then %+v", got)
	}
	asked := len(w.mount.names())
	w.has(2, 3)
	if is := w.bring(); is.Total != 2 || is.Found != 2 || slices.Contains(w.mount.names()[asked:], "/films/A.Film-GRP/1.mkv") {
		t.Errorf("again: %+v, asked %q", is, w.mount.names()[asked:])
	}
	if held := w.count(`SELECT COUNT(*) FROM keep_import_nzbs`); held != 3 {
		t.Errorf("%d are held", held)
	}
	var rows strings.Builder
	for _, q := range []string{`SELECT detail FROM keep_imports`, `SELECT name||source||info FROM vault_releases`} {
		got, err := w.db.QueryContext(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		for got.Next() {
			var s string
			if err := got.Scan(&s); err != nil {
				t.Fatal(err)
			}
			rows.WriteString(s)
		}
		if err := errors.Join(got.Err(), got.Close()); err != nil {
			t.Fatal(err)
		}
	}
	for _, secret := range []string{altMountPassword, altMountCookie, w.mount.URL} {
		if strings.Contains(rows.String(), secret) || strings.Contains(w.logs.String(), secret) {
			t.Errorf("%s is written down\n%s\n%s", secret, rows.String(), w.logs.String())
		}
	}
	w.ask("DELETE", "", "", 200)
	if w.count(`SELECT COUNT(*) FROM keep_import_nzbs`) != 0 || w.altMounts.of("films", 0) != nil {
		t.Error("something of it stays after its end")
	}
	if got := doAdminAPI(t, w.App, "POST", "/api/arr-integrations/films/keep/altmount", `{"address":"`+w.mount.address()+`"}`); got.Code != 409 || !strings.Contains(got.Body.String(), `"import_moved"`) {
		t.Errorf("without an import: %d %s", got.Code, got.Body)
	}
}

// What comes in between: each ends the reading with a word, and what was noted before stays.
func TestAltMountReadingEnds(t *testing.T) {
	const films = altMountPortion + 10
	all := make([]int, films)
	for n := range all {
		all[n] = n + 1
	}
	for _, tc := range []struct {
		name  string
		event func(w *altMountImport, wr http.ResponseWriter) bool // at a file of the second portion
		state string
		found int
		left  int // files without an NZB that a new reading would ask for, -1 if there is no import to read
	}{
		{"nothing", func(*altMountImport, http.ResponseWriter) bool { return false }, "done", films, 0},
		{"an NZB that is dead", func(w *altMountImport, _ http.ResponseWriter) bool {
			key, err := w.vault.Put(w.Context(), vault.PutRequest{NZB: []byte(altMountNZB(fmt.Sprint("film", films-5), 1))})
			if err == nil {
				err = w.vault.MarkHealth(w.Context(), key, vault.HealthDead)
			}
			if err != nil {
				w.Error(err)
			}
			return false
		}, "done", films - 1, 1},
		{"it is off", func(_ *altMountImport, wr http.ResponseWriter) bool { wr.WriteHeader(503); return true }, "away", films - 6, 6},
		{"the login is over", func(_ *altMountImport, wr http.ResponseWriter) bool { wr.WriteHeader(401); return true }, "login", films - 6, 6},
		{"it cannot read one", func(_ *altMountImport, wr http.ResponseWriter) bool { wr.WriteHeader(500); return true }, "done", films - 1, 1},
		{"it leads elsewhere", func(_ *altMountImport, wr http.ResponseWriter) bool {
			wr.Header().Set("Location", "http://127.0.0.1:1/")
			wr.WriteHeader(302)
			return true
		}, "other", films - 6, 6},
		{"the vault is full", func(w *altMountImport, _ http.ResponseWriter) bool {
			w.vault.(vault.Capper).SetCapBytes(1)
			return false
		}, "full", films - 6, 6},
		{"a person confirms", func(w *altMountImport, _ http.ResponseWriter) bool {
			w.exec(`UPDATE keep_imports SET step=?`, keep.ImportConfirmed)
			return false
		}, "ended", altMountPortion, -1},
		{"a person ends the import", func(w *altMountImport, _ http.ResponseWriter) bool {
			w.exec(`DELETE FROM keep_imports`)
			return false
		}, "ended", altMountPortion, -1},
		{"it is read anew", func(w *altMountImport, _ http.ResponseWriter) bool {
			w.read(films)
			return false
		}, "ended", altMountPortion, films},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAltMountImport(t, films)
			w.has(all...)
			w.mount.answer = func(wr http.ResponseWriter, r *http.Request) bool {
				if path.Base(r.URL.Query().Get("path")) == fmt.Sprintf("%d.mkv", films-5) {
					return tc.event(w, wr)
				}
				return false
			}
			if is := w.bring(); is.State != tc.state || is.Found != tc.found || is.Total != films {
				t.Errorf("%+v", is)
			}
			left, err := w.keptService().UnstoredCopies(t.Context(), keep.Principal{Owner: true, ID: 1}, "films")
			if tc.left < 0 && !errors.Is(err, keep.ErrImportMoved) || tc.left >= 0 && (err != nil || len(left) != tc.left) {
				t.Errorf("%d are left, %v", len(left), err)
			}
			if tc.state == "full" && w.count(`SELECT COUNT(*) FROM vault_releases`) != films-6 {
				t.Error("the vault let go of something for it, or took one more")
			}
			w.mount.mu.Lock()
			w.mount.answer = nil
			w.mount.mu.Unlock()
			w.vault.(vault.Capper).SetCapBytes(0)
			if tc.left > 0 {
				finds := tc.left
				if tc.name == "an NZB that is dead" {
					finds = 0
				}
				if is := w.bring(); is.State != "done" || is.Found != finds {
					t.Errorf("again: %+v", is)
				}
			}
		})
	}
}

// One that answers every file with an error has not said that it has none.
func TestAltMountThatIsBroken(t *testing.T) {
	w := newAltMountImport(t, altMountErrors+5)
	w.mount.answer = func(wr http.ResponseWriter, r *http.Request) bool {
		if strings.HasPrefix(r.URL.Path, "/mount/api/files/") {
			wr.WriteHeader(500)
			return true
		}
		return false
	}
	if is := w.bring(); is.State != "broken" || is.Found != 0 || is.Done >= is.Total {
		t.Errorf("%+v", is)
	}
	w.mount.mu.Lock()
	w.mount.answer = nil // it knows none of them, and says so
	w.mount.mu.Unlock()
	if is := w.bring(); is.State != "done" || is.Found != 0 {
		t.Errorf("%+v", is)
	}
}

// What 5,000 files of 500 downloads cost: AltMount is asked once for each download, statements do not
// grow with the files, and no more than a portion's NZBs are held at a time.
func TestAltMountManyFiles(t *testing.T) {
	const downloads, each = 500, 10
	w := newAltMountImport(t, 0)
	w.db.SetMaxOpenConns(4)
	for d := range downloads {
		is := keep.ImportTitle{Name: "A Film", Year: 2020, Wanted: true}
		for n := range each {
			name := fmt.Sprintf("/films/Rel.%d/%d.mkv", d, n)
			is.Copies = append(is.Copies, keep.ImportCopy{File: d*each + n + 1, Size: 9, Other: true, Name: "Rel", Download: fmt.Sprint("nzo_", d), At: []string{"/mnt/mount" + name}})
			w.mount.nzbs[name] = altMountNZB(fmt.Sprint("rel", d), each)
		}
		detail, err := json.Marshal(is)
		if err != nil {
			t.Fatal(err)
		}
		w.exec(`INSERT INTO keep_imports(source,item,title_key,by_id,step,arr_profile,detail,created_at) VALUES('films',?,?,1,?,4,?,?)`, d+1, core.MovieKey(int64(70+d)), keep.ImportReady, string(detail), time.Now().UnixMilli())
	}
	s, p := w.keptService(), keep.Principal{Owner: true, ID: 1}
	ctx, stats := store.WithQueryStats(core.WithKeptBackground(t.Context()))
	var before, listed runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	files, err := s.UnstoredCopies(ctx, p, "films")
	if err != nil || len(files) != downloads*each {
		t.Fatalf("%d files, %v", len(files), err)
	}
	runtime.GC()
	runtime.ReadMemStats(&listed)
	from, err := newAltMount(w.mount.address())
	if err != nil {
		t.Fatal(err)
	}
	r, held := newAltMountRead(from, w.vault), 0
	w.mount.answer = func(http.ResponseWriter, *http.Request) bool {
		held = max(held, len(r.holds))
		return false
	}
	is, _ := w.altMounts.begin("films", func() {})
	if err := w.bringFromAltMount(ctx, s, p, "films", r, files, is); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d statements, %d requests, %d NZBs held, a list of %d KiB", stats.Queries(), len(w.mount.asked), held, (int64(listed.HeapAlloc)-int64(before.HeapAlloc))>>10)
	if is.Found != len(files) || len(w.mount.asked) > downloads+5 || held > altMountPortion || stats.Queries() > 25*downloads {
		t.Errorf("%+v", *is)
	}
	runtime.KeepAlive(files)
}

// What was put stays until it is noted, whatever else needs its room.
func TestAltMountKeepsWhatIsNotNoted(t *testing.T) {
	m := newFakeAltMount(t)
	m.nzbs["/films/A/a.mkv"] = altMountNZB("a", 1)
	from, err := newAltMount(m.address())
	if err != nil {
		t.Fatal(err)
	}
	r := newAltMountRead(from, altMountVault(t))
	got, err := r.files(t.Context(), []keep.UnstoredCopy{{Row: 1, File: 1, Size: 9, At: []string{"/films/A/a.mkv"}}})
	if err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	r.store.(vault.Capper).SetCapBytes(1)
	other := func(name string) {
		if _, err := r.store.Put(t.Context(), vault.PutRequest{Release: core.Release{Name: name}, NZB: []byte(altMountNZB(name, 1))}); err != nil {
			t.Fatal(err)
		}
	}
	if other("b"); !r.has(t, got[0].Key) {
		t.Error("it went before it was noted")
	}
	r.release()
	if other("c"); r.has(t, got[0].Key) {
		t.Error("it is held on after that")
	}
}

func (r *altMountRead) has(t *testing.T, key string) bool {
	_, err := r.store.Get(t.Context(), vault.Key(key))
	if err != nil && !errors.Is(err, vault.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// An import that goes on without it ends a reading that finds nothing, too: on this server at once,
// from another one at the next portion. Its state goes as well.
func TestAltMountOfAnImportThatIsOver(t *testing.T) {
	const films = 3 * altMountPortion
	for _, tc := range []struct {
		name  string
		event func(w *altMountImport)
		most  int // files that it is asked for after that
	}{
		{"ended", func(w *altMountImport) { w.ask("DELETE", "", "", 200) }, 0},
		{"confirmed", func(w *altMountImport) { w.ask("POST", "/confirm", "{}", 200) }, 0},
		{"ended by another server", func(w *altMountImport) { w.exec(`DELETE FROM keep_imports`) }, altMountPortion},
		{"confirmed by another server", func(w *altMountImport) { w.exec(`UPDATE keep_imports SET step=?`, keep.ImportConfirmed) }, altMountPortion},
		{"read anew by another server", func(w *altMountImport) { w.read(films) }, altMountPortion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newAltMountImport(t, films)
			var is *altMountState
			before := 0
			w.mount.answer = func(_ http.ResponseWriter, r *http.Request) bool {
				if is == nil && path.Base(r.URL.Query().Get("path")) == "3.mkv" {
					w.altMounts.mu.Lock()
					is = w.altMounts.last["films"]
					w.altMounts.mu.Unlock()
					tc.event(w)
					before = len(w.mount.asked)
				}
				return false
			}
			body, _ := json.Marshal(map[string]string{"address": w.mount.address()})
			w.ask("POST", "/altmount", string(body), 200)
			state := func() string {
				w.mount.mu.Lock()
				defer w.mount.mu.Unlock()
				w.altMounts.mu.Lock()
				defer w.altMounts.mu.Unlock()
				if is == nil {
					return "reading"
				}
				return is.State
			}
			for range 2000 {
				if state() != "reading" {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			files := map[string]bool{}
			for _, name := range w.mount.names()[before:] {
				files[path.Base(name)] = true
			}
			delete(files, "3.mkv")
			if len(files) > tc.most || state() == "reading" || state() == "done" {
				t.Errorf("%s, asked for %d more files", state(), len(files))
			}
			if got := w.ask("GET", "", "", 200); got.AltMount != nil {
				t.Errorf("the state is still there: %+v", got.AltMount)
			}
		})
	}
}

// What another server clears away before it is noted counts as not found, and is asked for again. What
// nobody notes goes by itself.
func TestAltMountNZBsThatAreNotNoted(t *testing.T) {
	w := newAltMountImport(t, 3)
	w.has(1, 2, 3)
	w.mount.answer = func(_ http.ResponseWriter, r *http.Request) bool {
		if path.Base(r.URL.Query().Get("path")) == "3.mkv" {
			w.exec(`UPDATE vault_releases SET dead=2 WHERE key IN (SELECT MIN(key) FROM vault_releases)`)
		}
		return false
	}
	if is := w.bring(); is.State != "done" || is.Found != 2 {
		t.Errorf("%+v", is)
	}
	if n := w.count(`SELECT COUNT(*) FROM keep_import_nzbs h JOIN vault_releases v ON v.key=h.vault_key WHERE v.dead<>0`); n != 0 {
		t.Errorf("%d are noted that are gone", n)
	}
	w.mount.answer = nil
	if is := w.bring(); is.State != "done" || is.Found != 1 || is.Total != 1 {
		t.Errorf("again: %+v", is)
	}

	if _, err := w.vault.Put(t.Context(), vault.PutRequest{NZB: []byte(altMountNZB("somebody's own", 1))}); err != nil {
		t.Fatal(err)
	}
	from, err := newAltMount(w.mount.address())
	if err != nil {
		t.Fatal(err)
	}
	w.has(4)
	r := newAltMountRead(from, w.vault)
	if got, err := r.files(t.Context(), []keep.UnstoredCopy{{Row: 1, File: 4, Size: 9, At: []string{"/films/A.Film-GRP/4.mkv"}}}); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	r.release() // and nobody has noted it
	w.exec(`UPDATE vault_releases SET last_used=1`)
	if err := w.vault.(vault.ReplicaStore).Compact(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT COUNT(*) FROM vault_releases WHERE dead=0`); n != 4 {
		t.Errorf("%d are left, want the three that the import holds and somebody's own", n)
	}
	w.ask("DELETE", "", "", 200)
	if err := w.vault.(vault.ReplicaStore).Compact(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT COUNT(*) FROM vault_releases WHERE dead=0`); n != 1 {
		t.Errorf("%d are left after its end", n)
	}
}

// A file whose NZB is dead gets no other one by the next of its names.
func TestAltMountOfADeadFile(t *testing.T) {
	w := newAltMountImport(t, 2)
	w.has(1, 2)
	key, err := w.vault.Put(t.Context(), vault.PutRequest{NZB: []byte(altMountNZB("film1", 1))})
	if err == nil {
		err = w.vault.MarkHealth(t.Context(), key, vault.HealthDead)
	}
	if err != nil {
		t.Fatal(err)
	}
	w.mount.nzbs["/A.Film-GRP/1.mkv"] = altMountNZB("another", 1)
	if is := w.bring(); is.State != "done" || is.Found != 1 || slices.Contains(w.mount.names(), "/A.Film-GRP/1.mkv") {
		t.Errorf("%+v, asked %q", is, w.mount.names())
	}
}

// One that AltMount has and cannot make the NZB of is that file: it gets no other one by the next of its
// names, and none of its download's.
func TestAltMountThatCannotMakeAnNZB(t *testing.T) {
	m := newFakeAltMount(t)
	m.fails = map[string]bool{"/tv/Rel/1.mkv": true}
	m.nzbs["/Rel/1.mkv"], m.nzbs["/tv/Rel/2.mkv"] = altMountNZB("another", 1), altMountNZB("pack", 2)
	from, err := newAltMount(m.address())
	if err != nil {
		t.Fatal(err)
	}
	r := newAltMountRead(from, altMountVault(t))
	defer r.release()
	got, err := r.files(t.Context(), []keep.UnstoredCopy{{Row: 1, File: 1, Size: 9, At: []string{"/tv/Rel/1.mkv"}}, {Row: 1, File: 2, Size: 9, At: []string{"/tv/Rel/2.mkv"}}})
	if err != nil || len(got) != 1 || got[0].File != 2 || !slices.Equal(m.asked, []string{"/tv/Rel/1.mkv", "/tv/Rel/2.mkv"}) {
		t.Errorf("%+v, %v, asked %q", got, err, m.asked)
	}
}

// A name that cannot be written down as it is, as it looks like an address with a key, is not asked for
// in another form.
func TestAltMountAsksByTheNameThatWasRead(t *testing.T) {
	w := newAltMountImport(t, 1)
	for _, name := range []string{"/movie/Year/Title/e.mkv", "/tv/x&download_key=y/e.mkv", "/tv/X #1/A+B/e.mkv", "/tv/A&tag=One&trailer/e.mkv"} {
		w.read(1)
		detail, err := json.Marshal(keep.ImportTitle{Name: "A Film", Wanted: true, Copies: []keep.ImportCopy{{File: 1, Other: true, At: []string{name}}}})
		if err != nil {
			t.Fatal(err)
		}
		w.exec(`UPDATE keep_imports SET detail=?`, string(detail))
		w.mount.asked = nil
		found := 0
		if name == "/movie/Year/Title/e.mkv" { // a folder of films, and no address of a film
			w.mount.nzbs[name], found = altMountNZB("it", 1), 1
			w.mount.sizes[name] = `{"data":{"file_size":77}}`
		}
		if is := w.bring(); is.State != "done" || is.Found != found {
			t.Errorf("%s: %+v", name, is)
		}
		for _, asked := range w.mount.names() {
			if strings.TrimPrefix(asked, "size of ") != name {
				t.Errorf("%q was asked for as %q", name, asked)
			}
		}
	}
}

// An import that goes on without it ends a reading that has only asked whether AltMount is there, or for
// its login: nothing more leaves for it, and nothing is written.
func TestAltMountOfAnImportThatIsOverAtTheLogin(t *testing.T) {
	for _, at := range []string{"/auth/config", "/auth/login"} {
		for name, event := range map[string]func(w *altMountImport){
			"ended":     func(w *altMountImport) { w.ask("DELETE", "", "", 200) },
			"confirmed": func(w *altMountImport) { w.ask("POST", "/confirm", "{}", 200) },
			"read anew": func(w *altMountImport) { w.read(2); w.altMounts.forget("films") },
		} {
			t.Run(name+at, func(t *testing.T) {
				w := newAltMountImport(t, 2)
				w.has(1, 2)
				w.mount.login = true
				over, after := false, 0
				w.mount.answer = func(_ http.ResponseWriter, r *http.Request) bool {
					if over {
						after++
					} else if over = strings.HasSuffix(r.URL.Path, at); over {
						event(w)
					}
					return false
				}
				err := w.readAltMount(t.Context(), w.keptService(), keep.Principal{Owner: true, ID: 1}, "films", w.mount.address(), "me", altMountPassword)
				if !errors.Is(err, keep.ErrImportMoved) {
					t.Errorf("%v", err)
				}
				is := w.over()
				w.mount.mu.Lock() // that request is over as well
				defer w.mount.mu.Unlock()
				if is.State != "" || after != 0 || w.count(`SELECT COUNT(*) FROM vault_releases`) != 0 {
					t.Errorf("%+v, %d more requests", is, after)
				}
			})
		}
	}
}

// A login that fails leaves what was said before as it was.
func TestAltMountLoginThatFails(t *testing.T) {
	w := newAltMountImport(t, 2)
	w.has(1)
	before := w.bring()
	w.mount.login = true
	for _, body := range []string{`{"address":"` + w.mount.address() + `"}`, `{"address":"` + w.mount.address() + `","user":"me","password":"x"}`} {
		if got := doAdminAPI(t, w.App, "POST", "/api/arr-integrations/films/keep/altmount", body); got.Code != 409 || !strings.Contains(got.Body.String(), `"altmount_login"`) {
			t.Errorf("%d %s", got.Code, got.Body)
		}
		if is := w.over(); is != before || is.Found != 1 {
			t.Errorf("%+v, before %+v", is, before)
		}
	}
	// A reading of the titles by another server: what was found before is not of these.
	w.read(2)
	if got := w.ask("GET", "", "", 200); got.AltMount != nil {
		t.Errorf("read anew: %+v", got.AltMount)
	}
}

// An NZB that is stored already is taken as it is: nothing of its record changes.
func TestAltMountTakesAStoredNZB(t *testing.T) {
	w := newAltMountImport(t, 1)
	w.has(1)
	key, err := w.vault.Put(t.Context(), vault.PutRequest{Release: core.Release{ID: "it", IndexerID: "news", Name: "Its own name"}, NZB: []byte(altMountNZB("film1", 1)), Source: "local", ProfileFP: "fp"})
	if err != nil {
		t.Fatal(err)
	}
	w.exec(`UPDATE vault_releases SET last_used=5,health=1,health_at=7,outcome_scope='x' WHERE key=?`, key)
	record := func() (out []any) {
		rows, err := w.db.QueryContext(t.Context(), `SELECT * FROM vault_releases WHERE key=?`, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		names, err := rows.Columns()
		if err != nil || !rows.Next() {
			t.Fatal(err)
		}
		into := make([]any, len(names))
		out = make([]any, len(names))
		for n := range into {
			into[n] = &out[n]
		}
		if err := errors.Join(rows.Scan(into...), rows.Err()); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := record()
	if is := w.bring(); is.Found != 1 || w.count(`SELECT COUNT(*) FROM keep_import_nzbs`) != 1 {
		t.Errorf("%+v", is)
	}
	if after := record(); !reflect.DeepEqual(after, before) {
		t.Errorf("%v, before %v", after, before)
	}
}
