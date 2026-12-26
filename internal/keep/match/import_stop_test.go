package match

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// What a person does while a title is looked for holds as it is kept: one that is stopped does
// not come, nor does one whose import is, and one that is stopped and allowed again does.
func TestImportGoesByAStopMeanwhile(t *testing.T) {
	film, a := core.MovieKey(70), hashOf("a")
	for _, title := range []struct {
		name  string
		key   core.RatingKey
		scope keep.Scope
		there bool // its copy is on the account
		item  keep.ImportItem
	}{
		{"a film that is there", film, keep.ScopeTitle, true, arrFilm(7, 70, true, keep.ImportCopy{File: 1, Size: 9})},
		{"a film that is not", film, keep.ScopeTitle, false, arrFilm(7, 70, true, keep.ImportCopy{File: 1, Size: 9})},
		{"a show", arrShow, keep.ScopeShow, true, signalItem(true, keep.Policy{Seasons: []int{1}})},
	} {
		for _, does := range []struct {
			name  string
			do    func(w *arrWorld)
			comes bool
		}{
			{"nothing", func(*arrWorld) {}, true},
			{"stops it", func(w *arrWorld) { must(w.service.Stop(w.Context(), arrOwner, title.key)) }, false},
			{"stops the import", func(w *arrWorld) { check(w.T, w.service.StopImport(w.Context(), arrOwner, "one")) }, false},
			{"stops it and allows it again", func(w *arrWorld) {
				must(w.service.Stop(w.Context(), arrOwner, title.key))
				check(w.T, w.service.AllowAgain(w.Context(), arrOwner, 1, title.key))
			}, true},
		} {
			t.Run(fmt.Sprintf("%s/%s", title.name, does.name), func(t *testing.T) {
				w := newArrWorld(t)
				w.signal(1)
				w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 1)}
				w.came[1] = keep.ImportCopy{Hash: a}
				if title.there {
					w.has(a, "x", sized("a.mkv", 9))
				}
				must(dbOf(w.Store).ExecContext(t.Context(), `INSERT INTO keep_lists(id,source,policy,created_at) VALUES(1,'c:1','{"seasons":"all","future":true}',1)`))
				must(dbOf(w.Store).ExecContext(t.Context(), `INSERT INTO keep_list_titles(list_id,title_key,place,state) VALUES(1,?,1,'waiting')`, title.key))
				w.begin("one", title.item)
				find, did := w.turn.Find, false
				w.turn.Find = func(ctx context.Context, wants []keep.ImportWant) (keep.ImportFound, error) {
					found, err := find(ctx, wants)
					if !did {
						did = true
						does.do(w)
					}
					return found, err
				}
				w.confirm("one", keep.ImportConfirm{})
				_, err := w.Store.Find(t.Context(), title.key, title.scope, keep.AutoSlot)
				if err != nil && !errors.Is(err, keep.ErrNotFound) {
					t.Fatal(err)
				}
				if !did || err == nil != does.comes || w.left("one") != 0 {
					t.Errorf("looked for %t, %v, %d left", did, err, w.left("one"))
				}
			})
		}
	}
}
