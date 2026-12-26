package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const storedRelease = `INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,?,'n','t',0,0,0,0,0,0,'',0,0,7,'','',0,0,0,'','{}')`

// openWorld has titles with copies as every part of the server writes them.
type openWorld struct {
	t    *testing.T
	s    *Store
	db   *sql.DB
	n    int64
	conf map[string]string
}

func newOpenWorld(t *testing.T) *openWorld {
	s, db, _ := newTestStore(t)
	w := &openWorld{t: t, s: s, db: db, conf: map[string]string{"p": "cred", UsenetProvider: "set"}}
	w.exec(`CREATE TABLE IF NOT EXISTS resolver_pins(rating_key BIGINT PRIMARY KEY, release_id TEXT NOT NULL, release_json TEXT NOT NULL,
 pinned_at BIGINT NOT NULL, last_status TEXT NOT NULL DEFAULT '', fallback INTEGER NOT NULL DEFAULT 0)`)
	w.exec(`INSERT INTO keep_identities(provider_id,credential_fp,account_fp) VALUES('p','cred','acct'),('old','cred','acct')`)
	return w
}

func (w *openWorld) exec(query string, args ...any) {
	w.t.Helper()
	must(w.db.ExecContext(w.t.Context(), query, args...))
}

// kept keeps a title without a copy. In another slot it is a further version of a title that
// is kept, whose reasons it has none of.
func (w *openWorld) kept(key core.RatingKey, slot string) int64 {
	w.t.Helper()
	w.n++
	w.exec(`INSERT INTO keep_titles(id,title_key,slot,created_at,updated_at) VALUES(?,?,?,0,0)`, w.n, key, slot)
	if slot == AutoSlot {
		w.exec(`INSERT INTO keep_reasons(keep_id,reason,created_at) VALUES(?,'owner',0)`, w.n)
	} else {
		w.exec(`UPDATE keep_titles SET version_of=(SELECT f.id FROM keep_titles f WHERE f.title_key=? AND f.slot=?) WHERE id=?`, key, AutoSlot, w.n)
	}
	w.exec(`INSERT INTO keep_bindings(keep_id,title_key,file_path,payload_crc,release_id) VALUES(?,?,'a.mkv',7,'r')`, w.n, key)
	return w.n
}

// has gives a kept title a copy that is ready.
func (w *openWorld) has(id int64) int64 {
	w.t.Helper()
	hash := fmt.Sprintf("%040x", 0xaa0000+id)
	w.exec(`INSERT INTO keep_holds(id,protocol,content_key,vault_key,created_at) VALUES(?,'torrent',?,?,0)`, id, hash, "bt:"+hash)
	w.exec(storedRelease, "bt:"+hash, "torrent")
	w.exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,updated_at) VALUES(?,'p','acct','{"all":true}',?,'matched','present',0)`, id, fmt.Sprint(id))
	w.exec(`UPDATE keep_bindings SET hold_id=? WHERE keep_id=?`, id, id)
	return id
}

func (w *openWorld) posted(id int64) int64 {
	w.t.Helper()
	key := fmt.Sprintf("%064x", id)
	w.exec(`INSERT INTO keep_holds(id,protocol,content_key,vault_key,created_at) VALUES(?,'usenet',?,?,0)`, id, key, key)
	w.exec(storedRelease, key, "usenet")
	w.exec(`INSERT INTO vault_members(key,member,season,episode,size,file_sum) VALUES(?,0,0,0,1,7)`, key)
	w.exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,checked_set,selection,item_id,origin,status,updated_at) VALUES(?,' usenet','set','set','{"paths":["a.mkv"]}',?,'matched','present',0)`, id, NZBItem("a.mkv"))
	w.exec(`UPDATE keep_bindings SET hold_id=? WHERE keep_id=?`, id, id)
	return id
}

func (w *openWorld) open() map[core.RatingKey]bool {
	w.t.Helper()
	out := map[core.RatingKey]bool{}
	check(w.t, w.s.openTitles(w.t.Context(), w.conf, out))
	return out
}

// A title is open unless its state is one of two, and that state is the one its page shows:
// StateOf's. A new state is open.
func TestOpenTitles(t *testing.T) {
	left := func(w *openWorld, id int64) {
		w.exec(`UPDATE keep_reasons SET reason=?,source='l' WHERE keep_id=?`, ReasonLeft, id)
	}
	film := func(set func(w *openWorld, id int64)) func(*openWorld) {
		return func(w *openWorld) { set(w, w.kept(core.MovieKey(1), "auto")) }
	}
	ready := func(set func(w *openWorld, id int64)) func(*openWorld) {
		return film(func(w *openWorld, id int64) { set(w, w.has(id)) })
	}
	route := func(set string) func(*openWorld) {
		return ready(func(w *openWorld, id int64) { w.exec(`UPDATE keep_routes SET ` + set) })
	}
	pin := func(release, status string) func(*openWorld) {
		return ready(func(w *openWorld, id int64) {
			w.exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at,last_status) VALUES(?,?,'{}',0,?)`, core.MovieKey(1), release, status)
		})
	}
	job := func(kind JobKind, status, resume string) func(*openWorld) {
		return ready(func(w *openWorld, id int64) {
			w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,resume_release,created_at,updated_at) VALUES(?,?,1,1,?,?,?,0,0)`, id, core.MovieKey(1), kind, status, resume)
		})
	}
	show := func(set string, also func(*openWorld)) func(*openWorld) {
		return func(w *openWorld) {
			w.exec(`INSERT INTO keep_titles(id,title_key,scope,order_by,look_at,created_at,updated_at) VALUES(900,?,'show','tmdb',?,0,0)`, core.ShowKey(1), ms(testEpoch.Add(time.Hour)))
			w.exec(`INSERT INTO keep_reasons(keep_id,reason,created_at) VALUES(900,'owner',0)`)
			w.has(w.kept(core.EpisodeKey(1, 1, 1), "auto"))
			if set != "" {
				w.exec(`UPDATE keep_titles SET ` + set + ` WHERE id=900`)
			}
			if also != nil {
				also(w)
			}
		}
	}
	blocked := func(also func(w *openWorld, id int64)) func(*openWorld) {
		return ready(func(w *openWorld, id int64) {
			w.exec(`INSERT INTO keep_losses(keep_id,hold_id,account_fp,cause,at,times,why) VALUES(?,?,?,?,1,0,'')`, id, id, lossRefused, lossRefused)
			if also != nil {
				also(w, id)
			}
		})
	}
	type row struct {
		open bool
		set  func(*openWorld)
		// own: it is open for more than the state of a title.
		own bool
	}
	cases := map[string]row{
		"ready":                             {false, ready(func(*openWorld, int64) {}), false},
		"without a copy":                    {true, film(func(*openWorld, int64) {}), false},
		"on an account that is not set up":  {true, route(`provider_id='old'`), false},
		"on another account of the service": {true, route(`account_fp='before'`), false},
		"with its file":                     {false, route(`selection='{"paths":["a.mkv","b.mkv"]}'`), false},
		"without its file":                  {true, route(`selection='{"paths":["b.mkv"]}'`), false},
		"without any file":                  {true, route(`selection='{}'`), false},
		"cached":                            {false, route(`status='cached'`), false},
		"downloading":                       {true, route(`status='pending'`), false},
		"failed":                            {true, route(`status='failed'`), false},
		"gone":                              {true, route(`status='gone'`), false},
		"in a state nobody knows":           {true, route(`status='new'`), false},
		"gone there, and here": {false, ready(func(w *openWorld, id int64) {
			w.exec(`INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,updated_at) SELECT hold_id,'old',account_fp,selection,item_id,origin,'gone',0 FROM keep_routes`)
		}), false},
		"nothing stored of it": {true, ready(func(w *openWorld, _ int64) { w.exec(`DELETE FROM vault_releases`) }), false},
		"another file stored":  {true, ready(func(w *openWorld, _ int64) { w.exec(`UPDATE vault_releases SET crc=8`) }), false},
		"dead":                 {true, ready(func(w *openWorld, _ int64) { w.exec(`UPDATE vault_releases SET dead=1`) }), false},
		"with another number": {true, ready(func(w *openWorld, _ int64) {
			w.exec(`UPDATE keep_bindings SET renumbered_revision=revision,renumbered_at=1`)
		}), false},
		"with a copy that is blocked": {true, blocked(nil), false},
		"with a copy that was blocked": {false, blocked(func(w *openWorld, _ int64) {
			w.exec(`UPDATE keep_losses SET ended=1`)
		}), false},
		"blocked, and it left its list":   {false, blocked(left), false},
		"pinned":                          {false, pin("r", ""), false},
		"pinned to another release":       {true, pin("x", ""), false},
		"its pin cannot be had":           {true, pin("r", "unavailable"), false},
		"a second version without a copy": {true, ready(func(w *openWorld, _ int64) { w.kept(core.MovieKey(1), "uhd") }), false},
		"a second version with one":       {false, ready(func(w *openWorld, _ int64) { w.has(w.kept(core.MovieKey(1), "uhd")) }), false},
		"a second version, whose first row stands for none": {false, film(func(w *openWorld, id int64) {
			w.exec(`UPDATE keep_titles SET has_version=0 WHERE id=?`, id)
			w.has(w.kept(core.MovieKey(1), "uhd"))
		}), false},
		"a second version, whose first row stands for none and is pinned": {false, film(func(w *openWorld, id int64) {
			w.exec(`UPDATE keep_titles SET has_version=0 WHERE id=?`, id)
			w.has(w.kept(core.MovieKey(1), "uhd"))
			w.exec(`INSERT INTO resolver_pins(rating_key,release_id,release_json,pinned_at) VALUES(?,'r','{}',0)`, core.MovieKey(1))
		}), false},
		"a second version without a copy, whose first row stands for none": {true, film(func(w *openWorld, id int64) {
			w.exec(`UPDATE keep_titles SET has_version=0 WHERE id=?`, id)
			w.kept(core.MovieKey(1), "uhd")
		}), false},
		"a second version without a copy, and it left its list": {false, ready(func(w *openWorld, id int64) { w.kept(core.MovieKey(1), "uhd"); left(w, id) }), false},
		"a second version with a job at work": {true, ready(func(w *openWorld, _ int64) {
			w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at) VALUES(?,?,1,1,'retry','waiting',0,0)`, w.has(w.kept(core.MovieKey(1), "uhd")), core.MovieKey(1))
		}), true},
		"an NZB":                         {false, film(func(w *openWorld, id int64) { w.posted(id) }), false},
		"an NZB with an article missing": {true, film(func(w *openWorld, id int64) { w.posted(id); w.exec(`UPDATE keep_routes SET first_miss_at=1`) }), false},
		"an NZB missed by the providers before": {false, film(func(w *openWorld, id int64) {
			w.posted(id)
			w.exec(`UPDATE keep_routes SET first_miss_at=1,checked_set='before'`)
		}), false},
		"an NZB on other providers":           {true, film(func(w *openWorld, id int64) { w.posted(id); w.exec(`UPDATE keep_routes SET account_fp='before'`) }), false},
		"it left its list, without a copy":    {false, film(left), false},
		"it left its list, with one":          {false, ready(left), false},
		"it left its list and is downloading": {true, ready(func(w *openWorld, id int64) { left(w, id); w.exec(`UPDATE keep_routes SET status='pending'`) }), false},
		"it left its list, and a person wants it": {true, film(func(w *openWorld, id int64) {
			left(w, id)
			w.exec(`INSERT INTO keep_reasons(keep_id,reason,created_at) VALUES(?,'request',0)`, id)
		}), false},
		"it left its list, and another list wants": {true, film(func(w *openWorld, id int64) {
			left(w, id)
			w.exec(`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,'m',0)`, id, ReasonList)
		}), false},

		"a better copy is looked for": {false, job(JobUpgrade, "queued", ""), false},
		"a better copy is chosen":     {true, job(JobUpgrade, "queued", `{"v":1}`), true},
		"in line in a list of titles": {false, ready(func(w *openWorld, _ int64) {
			w.exec(`INSERT INTO keep_walk_titles(source,title_key) VALUES('',?)`, core.MovieKey(1))
		}), false},
		"in line in a list of titles, without a copy": {true, film(func(w *openWorld, _ int64) {
			w.exec(`INSERT INTO keep_walk_titles(source,title_key) VALUES('',?)`, core.MovieKey(1))
		}), false},
		"a job at work beside a copy": {true, job(JobRetry, "waiting", ""), true},
		"a job that nobody knows":     {true, job(JobRetry, "new", ""), true},
		"a pick that failed": {true, ready(func(w *openWorld, id int64) {
			w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,reason,resume_release,created_at,updated_at) VALUES(?,?,1,1,'retry','failed','picked','{"cut',0,0)`, id, core.MovieKey(1))
		}), true},
		"a pick that failed, and a job since": {false, ready(func(w *openWorld, id int64) {
			w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,reason,created_at,updated_at) VALUES(?,?,1,1,'retry','failed','picked',0,0)`, id, core.MovieKey(1))
			w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at) VALUES(?,?,1,1,'retry','cancelled',0,0)`, id, core.MovieKey(1))
		}), true},
		"a job whose record is damaged": {true, job(JobRetry, "queued", `{"cut`), true},
		"a better copy is looked for, and its notes are damaged": {true, ready(func(w *openWorld, id int64) {
			w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,attempts,created_at,updated_at) VALUES(?,?,1,1,'upgrade','waiting','[{"cut',0,0)`, id, core.MovieKey(1))
		}), true},
		"a better copy is looked for, with notes": {false, ready(func(w *openWorld, id int64) {
			w.exec(`INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,attempts,created_at,updated_at) VALUES(?,?,1,1,'upgrade','waiting','[{"outcome":"x"}]',0,0)`, id, core.MovieKey(1))
		}), true},
		"a job that ended": {false, job(JobRetry, "failed", ""), false},

		"a show with its episodes":              {false, show(``, nil), false},
		"a show nobody listed":                  {true, show(`order_by=''`, nil), true},
		"a show without a time to look":         {true, show(`look_at=NULL`, nil), true},
		"a show that is due":                    {true, show(fmt.Sprintf(`look_at=%d`, ms(testEpoch)), nil), true},
		"a show whose look failed":              {true, show(fmt.Sprintf(`look_at=%d`, ms(testEpoch.Add(ShowRetry))), nil), true},
		"a show due that nothing wants":         {false, show(`look_at=0`, func(w *openWorld) { left(w, 900) }), false},
		"a show one of whose episodes has none": {true, show(``, func(w *openWorld) { w.kept(core.EpisodeKey(1, 1, 2), "auto") }), false},
		"a show in a second version": {false, show(``, func(w *openWorld) {
			w.exec(`INSERT INTO keep_titles(id,title_key,scope,slot,version_of,created_at,updated_at) VALUES(901,?,'show','uhd',900,0,0)`, core.ShowKey(1))
			w.has(w.kept(core.EpisodeKey(1, 1, 1), "uhd"))
		}), false},
		"a show in a second version, one of whose episodes has none in it": {true, show(``, func(w *openWorld) { w.kept(core.EpisodeKey(1, 1, 1), "uhd") }), false},
		"a title without its row": {true, func(w *openWorld) { w.kept(core.MovieKey(1), "auto"); w.exec(`DELETE FROM keep_bindings`) }, true},
	}
	for state, open := range map[ListState]bool{ListWaiting: true, ListAsking: true, "new": true, ListBeyond: false, ListKept: false, ListLeaving: false, ListLeft: false, ListStopped: false, ListBefore: false} {
		cases["on a list, "+string(state)] = row{open, func(w *openWorld) {
			w.exec(`INSERT INTO keep_lists(id,source,policy,created_at) VALUES(1,'l','{}',0)`)
			w.exec(`INSERT INTO keep_list_titles(list_id,title_key,place,state) VALUES(1,?,1,?)`, core.MovieKey(1), state)
		}, true}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := newOpenWorld(t)
			tc.set(w)
			open := w.open()
			if (len(open) == 1) != tc.open || len(open) > 1 || tc.open && !open[core.MovieKey(1)] && !open[core.ShowKey(1)] {
				t.Errorf("open: %v, want %t", open, tc.open)
			}
			page := must(w.s.Page(t.Context(), 0, 50, Evidence{Configured: w.conf}))
			shown := true
			for _, k := range page.Keeps {
				for _, r := range k.Rows {
					shown = shown && settled(r.State)
				}
			}
			if !tc.own && shown == tc.open {
				t.Errorf("its page has it settled: %t (%+v)", shown, page.Counts)
			}
		})
	}
	for _, made := range []State{{}, {Kind: 77}, {Kind: Ready, Detail: 99}, {Kind: Ready, Need: 99}, {Kind: NotHeld, Detail: 99}, {Kind: NeedsYou}} {
		if settled(made) {
			t.Errorf("%+v is settled", made)
		}
	}
	// What StateOf goes by is read in openTitles too, or it cannot make a title Ready there.
	// A field that is new has to be looked at for that.
	var fields []string
	for i := range reflect.TypeFor[Input]().NumField() {
		fields = append(fields, reflect.TypeFor[Input]().Field(i).Name)
	}
	if want := []string{"Bound", "Routes", "Job", "Pin", "Payload", "Losses", "Repair", "Unconfirmed", "Refused", "Renumbered", "Rests"}; !slices.Equal(fields, want) {
		t.Errorf("Input has %v: does openTitles see what makes a title no longer ready?", fields)
	}
}

// Whoever is not protected in full is counted: a title with no name that anything can be
// compared with, and one that may have more names than are known.
func TestLookedForCounts(t *testing.T) {
	missing := func(key core.RatingKey, title string) func(*openWorld) {
		return func(w *openWorld) {
			w.n++
			w.exec(`INSERT INTO keep_imports(id,source,item,title_key,by_id,step,detail,created_at) VALUES(?,'s',?,?,1,?,?,0)`, w.n, w.n, key, ImportMissing, string(must(json.Marshal(ImportTitle{Name: title}))))
		}
	}
	both := func(sets ...func(*openWorld)) func(*openWorld) {
		return func(w *openWorld) {
			for _, set := range sets {
				set(w)
			}
		}
	}
	film := func(w *openWorld) { w.kept(core.MovieKey(1), "auto") }
	show := func(w *openWorld) { w.kept(core.EpisodeKey(1, 1, 1), "auto") }
	named := core.Title{Type: core.TypeMovie, Title: "Glass Harbour"}
	for name, tc := range map[string]struct {
		set              func(*openWorld)
		title            core.Title // "": the catalogue does not know it
		shown            bool
		nameless, partly int
	}{
		"details read":                              {film, named, false, 0, 0},
		"only shown":                                {film, named, true, 0, 1},
		"only signs":                                {film, core.Title{Type: core.TypeMovie, Title: "?!...", OriginalTitle: "*"}, false, 1, 0},
		"only signs, and shown":                     {film, core.Title{Type: core.TypeMovie, Title: "?!..."}, true, 1, 0},
		"only spaces":                               {film, core.Title{Type: core.TypeMovie, Title: "  "}, false, 1, 0},
		"nobody knows it":                           {film, core.Title{}, false, 1, 0},
		"a show nobody knows for an anime yet":      {show, core.Title{Type: core.TypeShow, Title: "Hoshi no Mori"}, true, 0, 1},
		"an anime whose names are still loaded":     {show, core.Title{Type: core.TypeShow, Title: "Hoshi no Mori", Genres: []string{"Animation"}, Language: "ja"}, false, 0, 1},
		"imports without a key":                     {both(missing(0, "Glass Harbour"), missing(0, "Tin Rider"), missing(0, ""), missing(0, " "), missing(0, "?!")), core.Title{}, false, 3, 2},
		"an import of one that is known":            {missing(core.MovieKey(1), "Glass Harbour"), named, false, 0, 0},
		"an import of one that nobody else knows":   {missing(core.MovieKey(1), "Glass Harbour"), core.Title{}, false, 0, 1},
		"without a name, and by signs in an import": {both(film, missing(core.MovieKey(1), "?!")), core.Title{}, false, 1, 0},
	} {
		w := newOpenWorld(t)
		tc.set(w)
		l := &LookedFor{Store: w.s, NameKey: func(name string) string { return name }, Configured: func() map[string]string { return w.conf },
			Titles: func(_ context.Context, keys []core.RatingKey) (out, shown []core.Title, _ error) {
				if tc.title.Type == "" {
					return nil, nil, nil
				}
				title := tc.title
				title.Key = keys[0]
				if tc.shown {
					return nil, []core.Title{title}, nil
				}
				return []core.Title{title}, nil, nil
			},
			Anime: func(*core.Title) ([]string, bool) { return nil, false }, Load: func(*core.Title) {}}
		for range 2 { // what is known already counts no other way
			if got := must(l.Of(t.Context(), 1, []LookedForItem{{Name: "Another.Thing.2011"}})); got.Nameless != tc.nameless || got.PartlyNamed != tc.partly {
				t.Errorf("%s: %d without a name, %d not with all, want %d and %d", name, got.Nameless, got.PartlyNamed, tc.nameless, tc.partly)
			}
		}
	}
}

// A list that a person is shown is read beside the removals of another: it neither waits for
// them nor holds them up, and what they have read stays theirs.
func TestLookedForBesideAList(t *testing.T) {
	w := newOpenWorld(t)
	w.kept(core.MovieKey(1), "auto")
	reads := 0
	during := func() {}
	l := &LookedFor{Store: w.s, NameKey: func(name string) string { return name }, Configured: func() map[string]string { return w.conf },
		Titles: func(context.Context, []core.RatingKey) ([]core.Title, []core.Title, error) {
			reads++
			during()
			return []core.Title{{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Glass Harbour"}}, nil, nil
		}}
	looks := func(ctx context.Context, reading uint64, want int) {
		t.Helper()
		reads = 0
		got, err := l.Of(ctx, reading, []LookedForItem{{Name: "Glass.Harbour.2011"}})
		if err != nil || !got.Looking[0] || reads != want {
			t.Errorf("reading %d: %+v %v, %d reads", reading, got, err, reads)
		}
	}
	looks(t.Context(), 7, 1)
	looks(t.Context(), 0, 1)
	looks(t.Context(), 7, 0)
	during = func() { during = func() {}; looks(t.Context(), 7, 0) }
	looks(t.Context(), 0, 0) // it read, and then the removals did not
	during = func() { during = func() {}; looks(t.Context(), 0, 1) }
	looks(t.Context(), 8, 1)
	// Whoever does wait for them waits no longer than it may.
	during = func() {
		gone, stop := context.WithCancel(t.Context())
		stop()
		if _, err := l.Of(gone, 9, []LookedForItem{{Name: "a"}}); !errors.Is(err, context.Canceled) {
			t.Errorf("beside another removal: %v", err)
		}
	}
	looks(t.Context(), 9, 1)
}

// Whose name says of a title that is open, whoever it is known to.
func TestLookedForByName(t *testing.T) {
	w := newOpenWorld(t)
	s, ctx := w.s, t.Context()
	stored := map[core.RatingKey]core.Title{
		core.MovieKey(1): {Type: core.TypeMovie, Title: "Glass Harbour", OriginalTitle: "Hafen aus Glas", AlternativeTitles: []string{"Port de verre"}, Year: 2011},
		core.ShowKey(4):  {Type: core.TypeShow, Title: "Copper & Moss", Year: 2003},
		core.ShowKey(5):  {Type: core.TypeShow, Title: "Hoshi no Mori", Year: 2015, Genres: []string{"Animation"}, Language: "ja"},
		core.MovieKey(6): {Type: core.TypeMovie, Title: "Another Thing", Year: 2011},
	}
	if anime := stored[core.ShowKey(5)]; !anime.IsAnime() {
		t.Fatal("not an anime")
	}
	known, loaded, reads := true, 0, 0
	listed := map[core.RatingKey]bool{} // only a list showed them
	l := &LookedFor{Store: s, NameKey: func(name string) string { return name }, Configured: func() map[string]string { return w.conf },
		Titles: func(_ context.Context, keys []core.RatingKey) (out, shown []core.Title, _ error) {
			reads++
			for _, key := range keys {
				if title, ok := stored[key]; ok { // nobody knows the ninth
					if title.Key = key; listed[key] {
						shown = append(shown, title)
						continue
					}
					out = append(out, title)
				}
			}
			return out, shown, nil
		},
		Anime: func(*core.Title) ([]string, bool) {
			if !known {
				return nil, false
			}
			return []string{"Forest of Stars"}, true
		},
		Load: func(*core.Title) { loaded++ },
	}
	const torrent = "c0dec0dec0dec0dec0dec0dec0dec0dec0dec0de"
	reading := uint64(1)
	of := func(names ...string) LookedForItems {
		t.Helper()
		items := make([]LookedForItem, len(names))
		for i, name := range names {
			items[i].Name = name
		}
		items[len(names)-1].Torrent = torrent
		return must(l.Of(ctx, reading, items))
	}
	if got := of("Glass.Harbour.2011.1080p", "x264", ""); slices.Contains(got.Looking, true) || reads != 0 {
		t.Errorf("nothing is kept: %+v, %d reads", got, reads)
	}
	for _, key := range []core.RatingKey{core.MovieKey(1), core.EpisodeKey(4, 2, 1), core.EpisodeKey(5, 1, 1), core.MovieKey(9)} {
		w.kept(key, "auto")
	}
	imported := func(id int64, title ImportTitle) {
		w.exec(`INSERT INTO keep_imports(id,source,item,title_key,by_id,step,detail,created_at) VALUES(?,'s',?,0,1,?,?,0)`, id, id, ImportMissing, string(must(json.Marshal(title))))
	}
	imported(1, ImportTitle{Name: "Lowland Signal", Year: 1988, Copies: []ImportCopy{{Name: "lls-xv1d", From: []string{`D:\library\odd folder\Season 01\a.mkv`, "/downloads/one more/b.mkv"}}}})
	known = false
	if got := of("Another.Thing.2011.1080p"); !got.Unread || got.Nameless != 1 || got.Looking[0] || loaded != 1 {
		t.Errorf("an anime whose names are not known: %+v, loaded %d times", got, loaded)
	}
	known = true
	cases := []struct {
		name string
		want bool
	}{
		{"Glass.Harbour.1975.DVDRip", true}, {"Hafen.aus.Glas.2011.German.1080p", true}, {"[Grp] Port de verre (2011) [1080p].mkv", true},
		{"Copper.and.Moss.S01E02.1080p", true}, {"Hoshi no Mori - 07 [1080p]", true}, {"[Grp] Forest of Stars - 07 [1080p].mkv", true},
		{"Lowland.Signal.1995.1080p", true}, {"lls-xv1d", true}, {"odd folder", true}, {"one more", true}, {"a.mkv", true}, {"library", true}, {"downloads", true}, {"elsewhere", false},
		{"", true}, {"9f8a7b6c5d4e3f2a1b0c", true}, {"S01E02.mkv", true}, {"Special 01.mkv", true},
		{"Another.Thing.2011.1080p", false}, {"Another.Thing.S01E01.1080p", false}, {"Up.2009.1080p", false},
	}
	names := make([]string, len(cases))
	for i, tc := range cases {
		names[i] = tc.name
	}
	got := of(names...)
	for i, tc := range cases {
		if got.Looking[i] != tc.want {
			t.Errorf("%q: %t, want %t", tc.name, got.Looking[i], tc.want)
		}
	}
	if got.Nameless != 1 || got.PartlyNamed != 1 { // the import has one name of its title
		t.Errorf("%d titles without a name, %d not with all", got.Nameless, got.PartlyNamed)
	}
	partly := got.PartlyNamed
	// A file of an item counts as the item does, but for one that says no title.
	for file, want := range map[string]bool{"A24 Box/Glass Harbour (2011)/film.mkv": true, "x/odd folder/film.mkv": true, "x/film.mkv": false, "Season 01/S01E02.mkv": false, "Box/Another.Thing.2011.mkv": false} {
		if got := must(l.Of(ctx, reading, []LookedForItem{{Name: "Elsewhere.Box.1080p", Files: []string{"readme.txt", file}}})); got.Looking[0] != want {
			t.Errorf("with the file %q: %t", file, got.Looking[0])
		}
	}
	// In one reading only what is new is asked for, and a title that nobody knew a name of.
	n := reads
	if got := of("Sister.Falcon.2011"); got.Looking[0] || got.Unread || reads != n+1 {
		t.Errorf("nobody knows it: %+v, %d reads", got, reads-n)
	}
	// Nor is one known whose names are empty, or that only a list showed: more can come.
	stored[core.MovieKey(9)] = core.Title{Type: core.TypeMovie, Title: " "}
	if got := of("Sister.Falcon.2011"); got.Looking[0] || got.Nameless != 1 || reads != n+2 {
		t.Errorf("without a name: %+v, %d reads", got, reads-n)
	}
	stored[core.MovieKey(9)], listed[core.MovieKey(9)] = core.Title{Type: core.TypeMovie, Title: "Sister Falcon"}, true
	if got := of("Sister.Falcon.2011", "Schwester.Falke.2011"); !got.Looking[0] || got.Looking[1] || got.Nameless != 0 || got.PartlyNamed != partly+1 || reads != n+3 {
		t.Errorf("as a list showed it: %+v, %d reads", got, reads-n)
	}
	stored[core.MovieKey(9)] = core.Title{Type: core.TypeMovie, Title: "Sister Falcon", OriginalTitle: "Schwester Falke"}
	delete(listed, core.MovieKey(9))
	if got := of("Schwester.Falke.2011"); !got.Looking[0] || got.Nameless != 0 || got.PartlyNamed != partly || reads != n+4 {
		t.Errorf("all its names are known now: %+v, %d reads", got, reads-n)
	}
	n += 2
	renamed := stored[core.MovieKey(1)]
	renamed.AlternativeTitles = append(renamed.AlternativeTitles, "Velvet Quarry")
	stored[core.MovieKey(1)] = renamed
	if got := of("Velvet.Quarry.2011"); got.Looking[0] || reads != n+2 {
		t.Errorf("read again: %+v, %d reads", got, reads-n)
	}
	reading++
	if got := of("Velvet.Quarry.2011"); !got.Looking[0] || reads != n+3 {
		t.Errorf("another reading: %+v, %d reads", got, reads-n)
	}
	n = reads
	w.kept(core.MovieKey(6), "auto")
	if got := of("Another.Thing.2011.1080p"); !got.Looking[0] || reads != n+1 {
		t.Errorf("kept since: %+v, %d more reads", got, reads-n)
	}
	// In one reading an import's record is read when it is new, and again when its row says
	// that it was written anew.
	w.exec(`UPDATE keep_imports SET detail='{'`)
	if got := of("lls-xv1d"); !got.Looking[0] || got.Imported[0] {
		t.Errorf("read before: %+v", got)
	}
	w.exec(`UPDATE keep_imports SET tries=1,detail=?`, string(must(json.Marshal(ImportTitle{Name: "Lowland Signal", Copies: []ImportCopy{{Hash: "C0DEC0DEC0DEC0DEC0DEC0DEC0DEC0DEC0DEC0DE"}}}))))
	if got := of("Thing.One.2011"); got.Looking[0] || !got.Imported[0] {
		t.Errorf("a torrent named since: %+v", got)
	}
	w.exec(`INSERT INTO keep_imports(id,source,item,by_id,step,detail,created_at) VALUES(2,'s',2,1,?,'{',0)`, ImportMissing)
	if _, err := l.Of(ctx, reading, []LookedForItem{{Name: "a"}}); err == nil {
		t.Error("a record that cannot be read holds nothing back")
	}
	w.exec(`DELETE FROM keep_imports WHERE id=2`)
	w.exec(`UPDATE keep_imports SET detail='{'`)
	reading++
	if _, err := l.Of(ctx, reading, []LookedForItem{{Name: "a"}}); err == nil {
		t.Error("another reading goes by the record it had")
	}
	w.exec(`DELETE FROM keep_imports`)
	w.exec(`DELETE FROM keep_titles`)
	if got := of(names...); slices.Contains(got.Looking, true) || slices.Contains(got.Imported, true) {
		t.Errorf("nothing is kept any more: %+v", got)
	}
}

// Before an item goes, what a search would take for an open title is asked too, of its
// name and of its files and folders. That finds spellings that the list misses.
func TestLookedForAsASearch(t *testing.T) {
	w := newOpenWorld(t)
	stored := map[core.RatingKey]core.Title{core.ShowKey(4): {Type: core.TypeShow, Title: "Mon Été"}, core.ShowKey(5): {Type: core.TypeShow, Title: "２ Mori no Hoshi"}, core.ShowKey(6): {Type: core.TypeShow, Title: "Nuit Été"}, core.ShowKey(7): {Type: core.TypeShow, Title: "Glass Harbour"},
		core.ShowKey(8): {Type: core.TypeShow, Title: "Family Evening", ManualType: "show", ManualSearch: "tin rider s01e01 1080p"}}
	l := &LookedFor{Store: w.s, NameKey: func(name string) string { return name }, Configured: func() map[string]string { return w.conf },
		Titles: func(_ context.Context, keys []core.RatingKey) (out, shown []core.Title, _ error) {
			for _, key := range keys {
				title := stored[key]
				title.Key = key
				out = append(out, title)
			}
			return out, nil, nil
		},
		Anime: func(*core.Title) ([]string, bool) { return nil, true }, Load: func(*core.Title) {},
	}
	w.kept(core.EpisodeKey(4, 4, 1), "auto")
	const spelled, other = "Mon.Été4.E01.1080p", "Another.Thing.2011.1080p"
	for _, tc := range []struct {
		name string
		item LookedForItem
		want bool
	}{
		{"in a list", LookedForItem{Name: spelled}, false},
		{"it goes", LookedForItem{Name: spelled, Goes: true}, true},
		{"it goes, asked again", LookedForItem{Name: spelled, Goes: true}, true},
		{"another", LookedForItem{Name: other, Goes: true}, false},
		{"another, asked again", LookedForItem{Name: other, Goes: true}, false},
		{"a file of it", LookedForItem{Name: other, Files: []string{"a/readme.txt", "a/" + spelled + ".mkv"}, Goes: true}, true},
		{"a folder of it", LookedForItem{Name: other, Files: []string{spelled + "/a.mkv"}, Goes: true}, true},
		{"no file of it", LookedForItem{Name: other, Files: []string{"Tin.Rider/a.mkv"}, Goes: true}, false},
	} {
		if got := must(l.Of(t.Context(), 1, []LookedForItem{tc.item})); got.Looking[0] != tc.want {
			t.Errorf("%s: %t", tc.name, got.Looking[0])
		}
	}
	// A title that is new since then is asked about too, one with wide digits by plain ones,
	// and in the list's way as well.
	for _, tc := range []struct {
		show int64
		item LookedForItem
	}{
		{5, LookedForItem{Name: "2 Mori no Hoshi - 07 [1080p]", Goes: true}},
		{6, LookedForItem{Name: "Nuit.Été4.E01.1080p", Goes: true}},
		{7, LookedForItem{Name: other, Files: []string{"Glass Harbour (2011)/a.mkv"}}},
		{8, LookedForItem{Name: "Tin.Rider.S01E04.720p"}}, // by the search words a person gave it
	} {
		if got := must(l.Of(t.Context(), 1, []LookedForItem{tc.item})); got.Looking[0] {
			t.Errorf("nobody keeps show %d yet", tc.show)
		}
		w.kept(core.EpisodeKey(tc.show, 1, 1), "auto")
		if got := must(l.Of(t.Context(), 1, []LookedForItem{tc.item})); !got.Looking[0] {
			t.Errorf("show %d is kept since", tc.show)
		}
	}
	w.exec(`DELETE FROM keep_titles`)
	if got := must(l.Of(t.Context(), 1, []LookedForItem{{Name: spelled, Goes: true}})); got.Looking[0] {
		t.Error("it goes, and nothing is kept any more")
	}
}
