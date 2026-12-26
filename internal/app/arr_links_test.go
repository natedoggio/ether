package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// The text of a link is read whether what it leads to is there or not, and only below
// a mapped folder.
func TestReadArrLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating links needs a right of its own")
	}
	here, outside := t.TempDir(), t.TempDir()
	const target = "/mnt/not-here/A.Film.2020-GRP/a.film.mkv"
	for _, err := range []error{
		os.Mkdir(filepath.Join(here, "A Film"), 0o755),
		os.Symlink(target, filepath.Join(here, "A Film", "a.mkv")),
		os.WriteFile(filepath.Join(here, "A Film", "file.mkv"), nil, 0o600),
		os.Symlink(target, filepath.Join(outside, "a.mkv")),
		os.Symlink(outside, filepath.Join(here, "away")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	maps := []ArrPathMapping{{ArrRoot: "/films", EtherRoot: filepath.Join(here, "missing")}, {ArrRoot: "/films", EtherRoot: here}, {ArrRoot: "D:/films", EtherRoot: here}}
	for path, want := range map[string]string{
		"/films/A Film/a.mkv":    target,
		`d:\films\A Film\a.mkv`:  target,
		"/films/A Film/file.mkv": "", // no link
		"/films/A Film/b.mkv":    "",
		"/other/A Film/a.mkv":    "", // mapped nowhere
		"/films/../a.mkv":        "",
		"/films/away/a.mkv":      "", // the way there leaves the folder
	} {
		if got := readArrLink(maps, path); got != want {
			t.Errorf("%s: %q", path, got)
		}
	}
}

// Only a folder that is mapped for the connection is looked into, not one of the server's
// that is at the same path here.
func TestArrLinksOfMappedFoldersAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating links needs a right of its own")
	}
	const target = "/mnt/not-here/A.Film.2020-GRP/a.film.mkv"
	here := t.TempDir()
	if err := os.Symlink(target, filepath.Join(here, "a.mkv")); err != nil {
		t.Fatal(err)
	}
	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"id":1,"path":%q,"accessible":true}]`, here)
	}))
	t.Cleanup(radarr.Close)
	a := setupTestAppOwnerWith(t, Options{})
	row := config.ArrIntegration{ID: "films", Kind: "radarr", URL: radarr.URL, APIKey: "key"}
	if got, _ := a.arrLinks(t.Context(), row)(here + "/a.mkv"); got != "" {
		t.Errorf("a folder that is not mapped: %q", got)
	}
	row.ArrPath, row.EtherPath = "/films", here
	if got, _ := a.arrLinks(t.Context(), row)("/films/a.mkv"); got != target {
		t.Errorf("a mapped one: %q", got)
	}
}

// A .strm that AltMount wrote is read as it writes them: the name as it is, but for its blanks, with a
// slash in front if it is of a single file and without one if it is of a whole folder. Whatever is written
// in another way says no name, as that could be another file's. Nothing else of the address is taken.
func TestReadArrStream(t *testing.T) {
	here := t.TempDir()
	maps := []ArrPathMapping{{ArrRoot: "/films", EtherRoot: here}}
	read := func(name, text string) string {
		if err := os.WriteFile(filepath.Join(here, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return readArrStream(maps, "/films/"+name)
	}
	const at, key = "http://mount:8080/api/files/stream?path=", "&download_key=topsecretkey"
	for _, name := range []string{"tv/A/e.mkv", "tv/A+B/e.mkv", "tv/A.mkv&B.mkv", "tv/Film%2B/e.mkv", "tv/50%.mkv", "tv/No #1/e.mkv", "tv/A B & C/c+d=50%.mkv", "tv/x&download_key=y/e.mkv", "tv/a?b.mkv"} {
		for _, slash := range []string{"", "/"} {
			if got := read("a.strm", at+strings.ReplaceAll(slash+name, " ", "%20")+key); got != "/"+name {
				t.Errorf("%q: %q", slash+name, got)
			}
		}
	}
	for text, want := range map[string]string{
		"\ufeff#EXTM3U\n" + at + "/tv/b.mkv" + key + "\n":                     "/tv/b.mkv",
		"https://mount/altmount/api/files/stream?path=/tv/b.mkv" + key:        "/tv/b.mkv",
		at + "%2Ftv%2Fb.mkv" + key:                                            "", // escaped
		at + "tv%2fb.mkv" + key:                                               "",
		"http://mount/api/files/stream?download_key=topsecretkey&path=/b.mkv": "", // in another order
		at + "/tv/b.mkv": "", // without a key
		at + key:         "",
		"http://box/play/topsecretkey?path=/tv/b.mkv" + key:        "", // not AltMount's
		"http://me:pw@mount/api/files/stream?path=/tv/b.mkv" + key: "",
		"file:///api/files/stream?path=/tv/b.mkv" + key:            "",
		at + strings.Repeat("a", 9<<10) + key:                      "",
		"":                                                         "",
	} {
		if got := read("a.strm", text); got != want {
			t.Errorf("%.80q: %q, want %q", text, got, want)
		}
	}
	if got := read("a.mkv", at+"/tv/b.mkv"+key); got != "" {
		t.Errorf("a video: %q", got)
	}
	if err := os.Mkdir(filepath.Join(here, "dir.strm"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dir.strm", "gone.strm"} {
		if got := readArrStream(maps, "/films/"+name); got != "" {
			t.Errorf("%s: %q", name, got)
		}
	}
}
