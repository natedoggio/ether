package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// The stored catalogue, with films shown once they are out at home: a Keep job
// still gets the film that waits, nothing else that is hidden, and what is shown
// and what the library has come from the same dates. No indexer is asked.
func TestKeptFilmsInCinemas(t *testing.T) {
	ctx, db := t.Context(), store.OpenTest(t)
	now := time.Now().UTC() // read once; the resolver has the real clock
	day := func(n int) time.Time { return now.Truncate(24*time.Hour).AddDate(0, 0, n) }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	unix := func(at time.Time) int64 {
		if at.IsZero() {
			return 0
		}
		return at.Unix()
	}
	film := func(id int, title string, released, home time.Time, adult int) core.RatingKey {
		key := core.MovieKey(int64(id))
		exec(`INSERT INTO catalog_titles(key,type,tmdb_id,title,sort_title,year,released_ts,runtime_sec,adult,browsable,detail) VALUES(?,'movie',?,?,?,?,?,6000,?,1,1)`,
			int64(key), id, title, title, now.Year(), unix(released), adult)
		exec(`INSERT INTO catalog_home_release(key,checked,earliest_ts,theatrical) VALUES(?,1,?,1)`, int64(key), unix(home))
		return key
	}
	dated := film(9001, "Paper Harbour", day(-40), day(30), 0)
	undated := film(9002, "Glass Orchard", day(-40), time.Time{}, 0)
	ahead := film(9003, "Winter Signal", day(20), time.Time{}, 0)
	out := film(9004, "Quiet Lantern", day(-200), day(-5), 0)
	shown := film(9006, "Morning Ferry", day(-40), day(-5), 0)
	dateless, homeOnly := film(9007, "Silver Meridian", time.Time{}, time.Time{}, 0), film(9008, "Copper Tide", time.Time{}, day(30), 0)
	// On television before it is out on disc.
	onTV := film(9009, "Amber Causeway", day(-40), day(-3), 0)
	for kind, at := range map[int]time.Time{6: day(-3), 5: day(25)} {
		exec(`INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES(?,'US',?,?)`, int64(onTV), kind, unix(at))
	}
	adult := film(9005, "Hidden Meadow", day(-40), day(30), 1)

	cfg := config.Defaults(t.TempDir())
	cfg.Catalog.ReleaseMode = config.ModeDigital
	a := &App{db: db}
	var err error
	if a.cfg, err = config.Open(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if a.catalog, err = catalog.New(db, nil, cfg.Catalog, quietLog(), catalog.WithNow(func() time.Time { return now })); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.catalog.Close)
	if a.vault, err = vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}); err != nil {
		t.Fatal(err)
	}
	index := &packIndex{}
	a.resolver = resolver.New(index, nil, db, cfg, resolver.Options{Vault: a.vault})
	t.Cleanup(func() { _ = a.resolver.Close() })

	for _, key := range []core.RatingKey{dated, undated, ahead, out, shown, dateless, homeOnly} {
		if got, err := a.keptTitle(ctx, key); err != nil || got.Key != key {
			t.Errorf("%s: %v, %v", key, got, err)
		}
	}
	for _, key := range []core.RatingKey{adult, core.MovieKey(9999)} {
		if _, err := a.keptTitle(ctx, key); !errors.Is(err, core.ErrNotFound) {
			t.Errorf("%s: %v", key, err)
		}
	}
	if _, err := a.catalog.Get(ctx, dated); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("the catalogue shows it: %v", err)
	}

	names, err := a.catalog.TitleNames(ctx, []core.RatingKey{dated, undated, ahead, out, dateless, onTV})
	if err != nil {
		t.Fatal(err)
	}
	waits, err := a.homeWaitsAt(ctx, names, now)
	if want := (keep.HomeWait{Date: day(30), From: day(30)}); err != nil || len(waits) != 3 || waits[dated] != want || waits[onTV] != (keep.HomeWait{Date: day(25), From: day(25)}) || waits[undated] != (keep.HomeWait{From: day(80)}) {
		t.Errorf("waits %+v, %v", waits, err)
	}

	// The job's own reading agrees, until a source lists a home release.
	title, err := a.keptTitle(ctx, undated)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := a.homeRules(ctx, title)
	if f := match.SearchFrom(title, rules, now); err != nil || f.Search || !f.From.Equal(day(80)) {
		t.Errorf("%+v, %v", f, err)
	}

	// A strict pin is a person's word for a release that is there, unless it is blocked.
	pinned := core.Release{ID: "pinned", Name: "A", Protocol: core.ProtocolTorrent, InfoHash: strings.Repeat("ef", 20)}
	if _, err := a.resolver.Pin(ctx, undated, title.Title, pinned, ""); err != nil {
		t.Fatal(err)
	}
	if rules, err := a.homeRules(ctx, title); err != nil || !rules.Pinned {
		t.Errorf("pinned: %+v, %v", rules, err)
	}
	if _, err := a.resolver.Block(ctx, resolver.BlockRequest{ReleaseID: pinned.ID, TitleKey: dated}, "no"); err != nil {
		t.Fatal(err)
	}
	if rules, err := a.homeRules(ctx, title); err != nil || rules.Pinned {
		t.Errorf("pinned and blocked: %+v, %v", rules, err)
	}

	for key, want := range map[core.RatingKey]match.Film{dated: {Out: true, From: day(30), Date: day(30)}, shown: {Out: true, Home: true, Search: true}, dateless: {}, onTV: {Out: true, From: day(25), Date: day(25)}, homeOnly: {From: day(30), Date: day(30)}} {
		title, err := a.keptTitle(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if !title.HomeReleaseChecked || !title.TheatricalReleaseKnown {
			t.Errorf("%s: without what the ranking judges a home release by", key)
		}
		rules, err := a.homeRules(ctx, title)
		if f := match.SearchFrom(title, rules, now); err != nil || f.Out != want.Out || f.Home != want.Home || f.Search != want.Search || !f.From.Equal(want.From) || !f.Date.Equal(want.Date) {
			t.Errorf("%s: %+v, %v", key, f, err)
		}
	}

	hash := strings.Repeat("cd", 20)
	if _, err := a.vault.Put(ctx, vault.PutRequest{Release: core.Release{ID: "own", IndexerID: "idx", Protocol: core.ProtocolTorrent, Name: "Glass.Orchard." + now.Format("2006") + ".1080p.WEB-DL.H264-GRP", InfoHash: hash, Size: 5 << 30},
		Torrent: &vault.Torrent{InfoHash: hash, Files: []vault.TorrentFile{{Path: "Glass.Orchard.mkv", Size: 5 << 30}}}}); err != nil {
		t.Fatal(err)
	}
	rows, err := a.resolver.StoredForKeep(ctx, title, core.KeepAsker{Profile: "1080p"})
	if err != nil || !slices.ContainsFunc(rows, func(r core.Release) bool { return r.TorrentInfoHash() == hash }) {
		t.Errorf("own library: %+v, %v", rows, err)
	}
	if len(index.searches) != 0 {
		t.Errorf("searched %v", index.searches)
	}
}

// A hidden film whose stored title cannot be read is tried again, not gone.
func TestKeptTitleUnread(t *testing.T) {
	unread := errors.New("database is locked")
	film := &core.Title{Key: core.MovieKey(7), Type: core.TypeMovie}
	for _, tc := range []struct {
		name   string
		stored *core.Title
		err    error
		want   error
	}{{"stored", film, nil, nil}, {"unread", nil, unread, unread}, {"not there", nil, core.ErrNotFound, core.ErrNotFound}} {
		got, err := keptTitle(t.Context(), film.Key,
			func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrNotFound },
			func(context.Context, core.RatingKey) (*core.Title, error) { return tc.stored, tc.err })
		if got != tc.stored || !errors.Is(err, tc.want) || errors.Is(err, core.ErrNotFound) != (tc.want == core.ErrNotFound) {
			t.Errorf("%s: %v, %v", tc.name, got, err)
		}
	}
}
