package debrid

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// serveFiles answers kind's reads of item 77, finished, with files; on
// Real-Debrid the item waits for its selection first.
func serveFiles(t *testing.T, kind string, files []File) (*lifecycleAccount, *rdSelectAccount) {
	if kind == config.DebridRealDebrid {
		a := newRDSelect(t, false, false)
		for i, f := range files {
			a.files = append(a.files, rdFile{ID: i + 1, Path: "/" + f.Path, Bytes: f.Size})
		}
		return a.f, a
	}
	f := newLifecycle(t, kind, "ready")
	list := func(format string) string {
		var out []string
		for i, x := range files {
			name, _ := json.Marshal(x.Path)
			out = append(out, fmt.Sprintf(format, i+1, name, x.Size))
		}
		return strings.Join(out, ",")
	}
	intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/v4/magnet/files":
			fmt.Fprintf(w, `{"status":"success","data":{"magnets":[{"id":"77","files":[%s]}]}}`, list(`{"l":"https://alldebrid.com/f/%d","n":%s,"s":%d}`))
		case r.URL.Path == "/torrents/mylist" && r.URL.Query().Get("id") != "":
			tbOK(w, fmt.Sprintf(`{"id":77,"hash":"%s","download_state":"completed","download_finished":true,"download_present":true,"files":[%s]}`, testHash, list(`{"id":%d,"name":%s,"size":%d}`)))
		case r.URL.Path == "/cloud/explore/77":
			fmt.Fprintf(w, `[%s]`, list(`{"id":"%d","path":%s,"size":%d,"url":"https://cdn.example/file"}`))
		default:
			return false
		}
		return true
	})
	return f, nil
}

// One file choice decides at the add, at its file selection and at the
// binding (KeepChoose), on every provider that takes Keep adds: files the
// binding refuses end the add as failed, with no selection sent, and the
// file the add returns is the one the binding takes, a disc image included.
func TestKeepAddChoosesAsBinding(t *testing.T) {
	episode := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 2}
	film := &core.Title{Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	const size = 2000000000
	show := core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "Show.S01-S02", Target: &core.ReleaseTarget{Season: 1, Episode: 2}}
	disc := core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: "The.Signal.1999.COMPLETE.BLURAY"}
	for _, tc := range []struct {
		name  string
		title *core.Title
		rel   core.Release
		files []File
		want  string
	}{
		{"file without a size", episode, show, []File{{Path: "Show.S01E02.mkv"}}, ""},
		{"unqualified episode in a multi-season pack", episode, show, []File{{Path: "Show/E01.mkv", Size: size}, {Path: "Show/E02.mkv", Size: size}}, ""},
		{"second copy of the episode", episode, show, []File{{Path: "A/Show.S01E02.mkv", Size: size}, {Path: "B/Show.S01E02.mkv", Size: size}}, ""},
		{"one episode", episode, show, []File{{Path: "Show/Show.S01E01.mkv", Size: size}, {Path: "Show/Show.S01E02.mkv", Size: size}}, "Show/Show.S01E02.mkv"},
		{"the episode in another show's folder", episode, show, []File{{Path: "Show/S01E01.mkv", Size: size}, {Path: "Harbour Lights/S01E02.mkv", Size: size}}, ""},
		{"disc image", film, disc, []File{{Path: "The.Signal.iso", Size: size}, {Path: "info.txt", Size: 100}}, "The.Signal.iso"},
		{"two disc images", film, disc, []File{{Path: "Disc1.iso", Size: size}, {Path: "Disc2.iso", Size: size}}, ""},
		{"disc folder", film, disc, []File{{Path: "BDMV/STREAM/00001.m2ts", Size: size}}, ""},
	} {
		if f, err := KeepChoose(tc.files, tc.rel, tc.title); (err == nil) != (tc.want != "") || err == nil && f.Path != tc.want {
			t.Errorf("%s: the binding takes %q, %v, want %q", tc.name, f.Path, err, tc.want)
		}
		for _, kind := range []string{config.DebridRealDebrid, config.DebridAllDebrid, config.DebridTorBox, config.DebridOffcloud} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				f, rd := serveFiles(t, kind, tc.files)
				f.cached.Store(true)
				s := keepAll(f.service(nil, nil))
				r, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: tc.rel, Title: tc.title, Download: kind != config.DebridTorBox}))
				if tc.want != "" {
					if err != nil || r.Outcome != KeepReady || r.Chosen.Path != tc.want {
						t.Fatalf("receipt %+v, %v, want %q", r, err, tc.want)
					}
					return
				}
				if !r.Sent || r.Outcome != KeepFailed || r.SelectionStop != "" || !errors.Is(err, core.ErrWrongContent) && !errors.Is(err, core.ErrNoUsableFile) {
					t.Fatalf("receipt %+v, %v", r, err)
				}
				if rd != nil && !slices.Equal(rd.selects(), nil) {
					t.Fatalf("selected %v", rd.selects())
				}
			})
		}
	}
}

// The choice reads only what an add records of its release, the name and the
// file target. A later pass, a resumed selection and a kept Play rebuild the
// release from those, so whatever else the search row said (its parsed
// fields, its GUID) must not let the add take a file they refuse, or refuse
// one they take.
func TestKeepChooseReadsRecordedFields(t *testing.T) {
	episode := &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 2}
	film := &core.Title{Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	target := &core.ReleaseTarget{Season: 1, Episode: 2}
	unqualified := []File{{Path: "Show/E01.mkv", Size: 1000}, {Path: "Show/E02.mkv", Size: 1000}}
	image := []File{{Path: "The.Signal.iso", Size: 1000}}
	folder := []File{{Path: "BDMV/STREAM/00001.m2ts", Size: 1000}}
	const disc = "The.Signal.1999.COMPLETE.BLURAY"
	for _, tc := range []struct {
		name  string
		title *core.Title
		rel   core.Release
		files []File
		want  string
	}{
		{"parsed season the name does not give", episode, core.Release{Name: "Show.S01-S02", Target: target, Info: core.ReleaseInfo{Seasons: []int{1}}}, unqualified, ""},
		{"parsed season against the name", episode, core.Release{Name: "Show.S01", Target: target, Info: core.ReleaseInfo{Seasons: []int{2}}}, unqualified, "Show/E02.mkv"},
		{"disc image, file index in the GUID", film, core.Release{Name: disc, GUID: "btih:" + testHash + "/0"}, image, "The.Signal.iso"},
		{"disc folder, file index in the GUID", film, core.Release{Name: disc, GUID: "btih:" + testHash + "/0"}, folder, ""},
		{"disc folder, parsed episode", film, core.Release{Name: disc, Info: core.ReleaseInfo{Episodes: []int{1}}}, folder, ""},
	} {
		tc.rel.Protocol, tc.rel.InfoHash = core.ProtocolTorrent, testHash
		recorded := core.Release{Protocol: core.ProtocolTorrent, InfoHash: testHash, Name: tc.rel.Name, Target: tc.rel.Target}
		for from, rel := range map[string]core.Release{"search row": tc.rel, "recorded add": recorded} {
			got, err := KeepChoose(tc.files, rel, tc.title)
			if (err == nil) != (tc.want != "") || err == nil && got.Path != tc.want {
				t.Errorf("%s, %s: %q, %v, want %q", tc.name, from, got.Path, err, tc.want)
			}
		}
	}
}
