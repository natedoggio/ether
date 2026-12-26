package stream

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"testing"

	at "github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/par2/par2test"
)

// A video of a posting is found by the size that it has itself, whatever the NZB, an index or the
// names say, and for the usual posts that takes one article.
func TestFindPosted(t *testing.T) {
	film := mkvBytes(1, 400_000)
	episodes := []at.RARFile{{Name: "s.S01E01.mkv", Data: mkvBytes(2, 300_000)}, {Name: "s.S01E02.mkv", Data: mkvBytes(3, 310_000)}, {Name: "s.S01E03.mkv", Data: mkvBytes(4, 320_000)}}
	volumes := func(n int, o at.RAROptions, all ...at.RARFile) (files []postFile) {
		t.Helper()
		size := 0
		for _, f := range all {
			size += len(f.Data)
		}
		o.VolumeSize = int64(size/n + 200)
		vols, err := at.BuildRAR(all, o)
		if err != nil {
			t.Fatal(err)
		}
		for i, v := range vols {
			files = append(files, postFile{name: fmt.Sprintf("a.film.part%03d.rar", i+1), data: v})
		}
		return files
	}
	hidden := func(files []postFile) []postFile {
		out := slices.Clone(files)
		for i := range out {
			out[i].name = obfName(i)
		}
		return out
	}
	turned := func(files []postFile) []postFile { return append(slices.Clone(files[37:]), files[:37]...) }
	alone := at.RARFile{Name: "a.film.mkv", Data: film}
	rar5, rar4 := volumes(100, at.RAROptions{}, alone), volumes(100, at.RAROptions{Version: 4, NewNumbering: true}, alone)
	pack := volumes(100, at.RAROptions{}, episodes...)
	var loose []postFile
	for _, e := range episodes {
		loose = append(loose, postFile{name: e.Name, data: e.Data})
	}
	stale := par2Index(16_384, par2test.File{Name: "a.film.mkv", Data: film[:390_000]})
	silent := errors.New("nobody says")
	is, three := []int{len(film)}, []int{300_000, 310_000, 320_000}
	for _, tc := range []struct {
		name  string
		files []postFile
		gone  []string // files without their first article
		says  string   // of each article's size in the NZB, "" for the truth
		down  bool
		sizes []int
		want  []string
		most  int // articles
		err   error
	}{
		{name: "a file", files: []postFile{{name: "a.nfo", data: []byte("x")}, {name: "a.film.mkv", data: film}}, sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "a file of which an index says another size", files: []postFile{{name: "a.film.mkv", data: film}, {name: "a.film.par2", data: stale}}, sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "a file that an index gives the size", files: []postFile{{name: "a.film.mkv", data: film}, {name: "a.film.par2", data: stale}}, sizes: []int{390_000}, most: 1},
		{name: "a hidden file", files: hidden([]postFile{{data: film}}), sizes: is, want: []string{obfName(0) + ".mkv"}, most: 1},
		{name: "episodes", files: loose, sizes: three, want: []string{"s.S01E01.mkv", "s.S01E02.mkv", "s.S01E03.mkv"}, most: 3},
		{name: "100 volumes", files: rar5, sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "100 volumes, RAR4", files: rar4, sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "100 volumes of an NZB that says too little", files: rar5, says: "1", sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "300 volumes", files: volumes(300, at.RAROptions{}, alone), sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "100 hidden volumes", files: hidden(rar5), sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "100 hidden volumes, RAR4", files: hidden(rar4), sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "100 hidden volumes in no order", files: hidden(turned(rar5)), sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "the first volumes are gone", files: rar5, gone: []string{"a.film.part001.rar", "a.film.part002.rar"}, sizes: is, want: []string{"a.film.mkv"}, most: 3},
		{name: "small files before it", files: volumes(100, at.RAROptions{}, at.RARFile{Name: "a.nfo", Data: []byte("x")}, at.RARFile{Name: "sample.mkv", Data: mkvBytes(9, 900)}, alone), sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "compressed", files: volumes(20, at.RAROptions{}, at.RARFile{Name: "a.film.mkv", Data: film, Method: 3}), sizes: is, want: []string{"a.film.mkv"}, most: 1},
		{name: "episodes in one archive", files: pack, sizes: three, want: []string{"s.S01E01.mkv", "s.S01E02.mkv", "s.S01E03.mkv"}, most: 5},
		{name: "the last episode of one archive", files: hidden(pack), sizes: three[2:], want: []string{"s.S01E03.mkv"}, most: 5},
		{name: "two of the size in one volume", files: volumes(1, at.RAROptions{}, alone, at.RARFile{Name: "b.film.mkv", Data: film}), sizes: is, want: []string{"a.film.mkv", "b.film.mkv"}, most: 60},
		{name: "another size", files: rar5, sizes: []int{len(film) + 1}, most: 3},
		{name: "another size, hidden", files: hidden(turned(rar5)), sizes: []int{len(film) + 1}, most: 11},
		{name: "nothing that anybody can read", files: func() (files []postFile) {
			for i := range 100 {
				files = append(files, postFile{name: obfName(i), data: bytes.Repeat([]byte("text "), 20)})
			}
			return files
		}(), sizes: is, most: 10},
		{name: "it is gone", files: []postFile{{name: "a.film.mkv", data: film}}, gone: []string{"a.film.mkv"}, sizes: is, err: core.ErrArticleMissing},
		{name: "nobody answers", files: rar5, down: true, sizes: is, err: silent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeFetcher()
			doc := post(t, f, 8_000, tc.files...)
			if tc.says != "" {
				doc = regexp.MustCompile(`bytes="\d+"`).ReplaceAll(doc, []byte(`bytes="`+tc.says+`"`))
			}
			for _, name := range tc.gone {
				f.missing[postID(name, 1)] = true
			}
			f.failAll = tc.down
			var sizes []int64
			for _, n := range tc.sizes {
				sizes = append(sizes, int64(n))
			}
			got, err := newTestEngine(t, f, nil, Options{}).FindPosted(t.Context(), "posting", doc, sizes)
			if tc.err == silent && (err == nil || errors.Is(err, core.ErrArticleMissing)) || tc.err != silent && !errors.Is(err, tc.err) {
				t.Fatalf("%v, want %v", err, tc.err)
			}
			var names []string
			for _, v := range got {
				names = append(names, v.Name)
				if !slices.Contains(sizes, v.Size) {
					t.Errorf("%s has %d", v.Name, v.Size)
				}
			}
			if !slices.Equal(names, tc.want) {
				t.Errorf("%q, want %q", names, tc.want)
			}
			asked := 0
			for _, n := range f.bodyCalls {
				asked += n
			}
			if t.Logf("%d articles for %d files", asked, len(tc.files)); tc.err == nil && asked > tc.most {
				t.Errorf("%d articles, want %d at most", asked, tc.most)
			}
			if n := f.prioCalls[core.PriorityLive]; n != 0 {
				t.Errorf("%d of them before others", n)
			}
		})
	}
}

// A size that a play has reckoned from articles is none that a header says: of a file whose every
// article is wrapped by itself, nobody knows it, before a play and after.
func TestFindPostedGoesByHeaders(t *testing.T) {
	f, film := newFakeFetcher(), mkvBytes(1, 300_000)
	doc := post(t, f, 8_000, postFile{name: "a.film.mkv", data: film})
	for id, a := range f.articles {
		n := int64(len(a.data))
		a.part = core.ArticlePart{Part: 1, Total: 1, Begin: 1, End: n, FileSize: n}
		f.articles[id] = a
	}
	e := newTestEngine(t, f, nil, Options{})
	rel, err := e.acquire(doc, "posting")
	if err != nil {
		t.Fatal(err)
	}
	defer e.release(rel)
	pf := rel.files[0]
	for _, played := range []bool{false, true} {
		if played {
			pf.mu.Lock()
			pf.size, pf.known = 312_000, true
			pf.mu.Unlock()
		}
		if got, err := e.FindPosted(t.Context(), "posting", doc, []int64{312_000, pf.Size()}); err != nil || len(got) != 0 {
			t.Errorf("played %t: %+v, %v", played, got, err)
		}
	}
}
