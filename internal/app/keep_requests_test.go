package app

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

// askers makes viewers with a rating limit each, "" for none, and returns their ids.
func (a *keptApp) askers(limits ...string) (ids []int64) {
	a.t.Helper()
	ctx := a.t.Context()
	for i, limit := range limits {
		var id int64
		if err := a.db.QueryRowContext(ctx, `INSERT INTO auth_users(username,title,active,origin,max_content_rating,created_at,updated_at) VALUES(?,?,1,'local',?,1,1) RETURNING id`, fmt.Sprint("asker", i), fmt.Sprint("Asker ", i), limit).Scan(&id); err != nil {
			a.t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		a.t.Fatal(err)
	}
	return ids
}

func (a *keptApp) film(id int64, rating string) core.RatingKey {
	a.t.Helper()
	t := core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: fmt.Sprint("Film ", id), ContentRating: rating, Released: time.Now().AddDate(-1, 0, 0)}
	if err := a.catalog.UpsertDetailedTitle(a.t.Context(), t); err != nil {
		a.t.Fatal(err)
	}
	return t.Key
}

// asks are who asks for what and what became of it, in the order of the titles.
func (a *keptApp) asks() string {
	a.t.Helper()
	rows, err := a.db.QueryContext(a.t.Context(), `SELECT r.title_key,p.viewer_id,p.state,r.opened_at>0 FROM keep_requests r LEFT JOIN keep_request_people p ON p.request_id=r.id ORDER BY 1,2`)
	if err != nil {
		a.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var key core.RatingKey
		var viewer int64
		var state string
		var open bool
		if err := rows.Scan(&key, &viewer, &state, &open); err != nil {
			a.t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%d:%d %s %v", key.TMDB(), viewer, state, open))
	}
	if err := rows.Err(); err != nil {
		a.t.Fatal(err)
	}
	return strings.Join(out, ", ")
}

// A viewer asks for what they may see, whether it can be played or not. The profile is
// looked up as for a play of theirs.
func TestAskForWhatAViewerMaySee(t *testing.T) {
	a := newKeptApp(t)
	ids := a.askers("PG", "")
	child, parent := ids[0], ids[1]
	hard, soft := a.film(9201, "R"), a.film(9202, "G")
	svc := a.keptService()
	for _, tc := range []struct {
		name   string
		viewer int64
		key    core.RatingKey
		want   error
	}{
		{"a child and a film above their limit", child, hard, keep.ErrNotFound},
		{"a child and a film for them", child, soft, nil},
		{"a parent and that film", parent, hard, nil},
		{"nobody", 9999, soft, keep.ErrNotFound},
		{"a title there is none of", parent, core.MovieKey(9203), core.ErrNotFound},
	} {
		if err := svc.Ask(t.Context(), tc.viewer, tc.key, keep.Asked{Via: "watchlist"}); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	if want := fmt.Sprintf("9201:%d open true, 9202:%d open true", parent, child); a.asks() != want {
		t.Errorf("asked %q, want %q", a.asks(), want)
	}
}

// A library that shows the title has to be open to the viewer, a built-in one or one of
// the household's own.
func TestAskByLibrary(t *testing.T) {
	a := newKeptApp(t)
	ctx := t.Context()
	drawn, err := a.libraries.Create(ctx, "Animation", core.TypeMovie, libraryRules(core.Filter{Type: core.TypeMovie, Genres: []string{"Animation"}}), "hide", core.Presentations{Plex: &core.PlexPresentation{Base: "movie"}})
	if err != nil {
		t.Fatal(err)
	}
	ids := a.askers("", "", "", "")
	for i, only := range [][]core.LibraryID{nil, {core.LibraryMovies}, {core.LibraryShows}, {drawn.ID}} {
		u, err := a.users.ActiveUser(ctx, ids[i])
		if err != nil {
			t.Fatal(err)
		}
		u.AllowedLibraries = only
		if err := a.users.UpdateUser(ctx, *u); err != nil {
			t.Fatal(err)
		}
	}
	film := func(id int64, genre string) core.RatingKey {
		t.Helper()
		f := core.Title{Key: core.MovieKey(id), Type: core.TypeMovie, IDs: core.IDs{TMDB: id}, Title: fmt.Sprint("Film ", id), Genres: []string{genre}, Released: time.Now().AddDate(-1, 0, 0)}
		if err := a.catalog.UpsertDetailedTitle(ctx, f); err != nil {
			t.Fatal(err)
		}
		return f.Key
	}
	animated, drama, show := film(9201, "Animation"), film(9202, "Drama"), a.show(9301, "Long Road", 1).Key
	for i, tc := range []struct {
		who  string
		sees map[core.RatingKey]bool
	}{
		{"every library", map[core.RatingKey]bool{animated: true, drama: true, show: true}},
		{"Movies alone", map[core.RatingKey]bool{animated: true, drama: true}},
		{"Shows alone", map[core.RatingKey]bool{show: true}},
		{"their own library alone", map[core.RatingKey]bool{animated: true}},
	} {
		for _, key := range []core.RatingKey{animated, drama, show} {
			if may, err := a.maySeeStored(ctx, ids[i], key); err != nil || may != tc.sees[key] {
				t.Errorf("%s, %s: %v, %v", tc.who, key, may, err)
			}
		}
	}
}

// A film that is only in cinemas can be asked for whatever is shown before it is out at
// home. Whether it is searched for is Keep's own rule.
func TestAskForAFilmInCinemas(t *testing.T) {
	for _, mode := range []string{config.ModeDigital, config.ModePlayable, config.ModeImmediate} {
		t.Run(mode, func(t *testing.T) {
			a := newKeptApp(t)
			ctx, viewer := t.Context(), a.askers("")[0]
			cfg := a.cfg.Read().Catalog
			cfg.ReleaseMode = mode
			a.catalog.UpdateConfig(cfg)
			film := core.Title{Key: core.MovieKey(9201), Type: core.TypeMovie, IDs: core.IDs{TMDB: 9201}, Title: "New Film", Released: time.Now().AddDate(0, 0, -10), HomeReleaseChecked: true, HomeReleased: time.Now().AddDate(0, 0, 60)}
			if err := a.catalog.UpsertDetailedTitle(ctx, film); err != nil {
				t.Fatal(err)
			}
			if err := a.keptService().Ask(ctx, viewer, film.Key, keep.Asked{Via: "watchlist"}); err != nil {
				t.Error(err)
			}
		})
	}
}

// Whoever may not see a title any more, or is switched off, still asks for it as far as
// the owner is concerned, who sees that beside the name. Nobody is told of a title that
// they cannot see.
func TestRequestOfOneWhoMayNotSeeIt(t *testing.T) {
	a := newKeptApp(t)
	ctx := t.Context()
	ids := a.askers("", "", "")
	film := a.film(9201, "R")
	svc, owner := a.keptService(), keep.Principal{Owner: true}
	for _, id := range ids {
		if err := svc.Ask(ctx, id, film, keep.Asked{Via: "watchlist"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE auth_users SET max_content_rating='G' WHERE id=?`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE auth_users SET active=0 WHERE id=?`, ids[1]); err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	open, err := svc.Requests(ctx, owner, true, keep.RequestsAt{}, 10, keep.Evidence{})
	if err != nil || len(open) != 1 || len(open[0].People) != 3 {
		t.Fatalf("%+v, %v", open, err)
	}
	for i, want := range []bool{true, false, true} {
		if on, err := a.viewerActive(ctx, ids[i]); err != nil || on != want {
			t.Errorf("asker %d is switched on: %v, %v", i, on, err)
		}
	}
	for i, want := range []bool{true, true, false} {
		if who := open[0].People[i]; who.Viewer != ids[i] || who.CannotSee != want {
			t.Errorf("asker %d: %+v, want %v", i, who, want)
		}
	}
	if err := svc.AnswerRequest(ctx, owner, open[0].ID, keep.RequestAnswer{Revision: open[0].Revision, Yes: true}); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("9201:%d approved false, 9201:%d approved false, 9201:%d approved false", ids[0], ids[1], ids[2]); a.asks() != want {
		t.Errorf("after a yes %q, want %q", a.asks(), want)
	}
	for i, want := range []bool{false, false, true} {
		if title, err := a.askedTitle(ctx, ids[i], film); err != nil || (title != nil) != want {
			t.Errorf("asker %d hears of %v, %v", i, title, err)
		}
	}
}

// What people ask for goes with them: to the viewer they are merged into, or away. A
// request that nobody waits for any more is over.
func TestRequestsOfViewersThatGo(t *testing.T) {
	a := newKeptApp(t)
	ctx := t.Context()
	ids := a.askers("", "", "")
	from, into, other := ids[0], ids[1], ids[2]
	one, two, three := a.film(9201, "G"), a.film(9202, "G"), a.film(9203, "G")
	svc := a.keptService()
	ask := func(viewer int64, keys ...core.RatingKey) {
		t.Helper()
		for _, key := range keys {
			if err := svc.Ask(ctx, viewer, key, keep.Asked{Via: "watchlist"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	ask(into, two)
	open, err := svc.Requests(ctx, keep.Principal{Owner: true}, true, keep.RequestsAt{}, 10, keep.Evidence{})
	if err != nil || len(open) != 1 {
		t.Fatal(open, err)
	}
	if err := svc.AnswerRequest(ctx, keep.Principal{Owner: true}, open[0].ID, keep.RequestAnswer{Revision: open[0].Revision}); err != nil {
		t.Fatal(err)
	}
	ask(from, one, two, three)
	ask(other, three)
	if err := a.users.MergeViewers(ctx, from, into); err != nil {
		t.Fatal(err)
	}
	// Of two rows of one person the one that waits stays.
	want := fmt.Sprintf("9201:%d open true, 9202:%d open true, 9203:%d open true, 9203:%d open true", into, into, into, other)
	if a.asks() != want {
		t.Fatalf("merged: %q, want %q", a.asks(), want)
	}
	if err := a.users.RemoveViewer(ctx, into); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("9203:%d open true", other); a.asks() != want {
		t.Errorf("removed: %q, want %q", a.asks(), want)
	}
}

// A request goes with its title when that gets another match.
func TestRequestGoesWithItsMatch(t *testing.T) {
	a := newKeptApp(t)
	ctx := t.Context()
	ids := a.askers("", "")
	was, is := a.film(9201, "G"), a.film(9202, "G")
	svc := a.keptService()
	for i, key := range []core.RatingKey{was, is} {
		if err := svc.Ask(ctx, ids[i], key, keep.Asked{Via: "watchlist"}); err != nil {
			t.Fatal(err)
		}
	}
	old, err := a.catalog.CachedTitle(ctx, was)
	if err != nil {
		t.Fatal(err)
	}
	next, err := a.catalog.CachedTitle(ctx, is)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.moveTitleBindings(ctx, old, next, []core.TitleKeyRange{{First: int64(was), Last: int64(was), Delta: int64(is - was)}}); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("9202:%d open true, 9202:%d open true", ids[0], ids[1]); a.asks() != want {
		t.Errorf("asked %q, want %q", a.asks(), want)
	}
}

// From the watchlist to the message that it is there: a title that a viewer adds is asked
// for, kept after a yes, and the viewer hears of it once, if they have alerts on.
func TestWatchlistAsksAndTheViewerHears(t *testing.T) {
	a := newKeptApp(t)
	ctx := t.Context()
	ids := a.askers("PG", "")
	child, other := ids[0], ids[1]
	old, film, hard := a.film(9201, "G"), a.film(9202, "G"), a.film(9203, "R")
	if err := a.watchlist.SaveSettings(ctx, watchlist.Settings{Enabled: true, CheckHours: 6}); err != nil {
		t.Fatal(err)
	}
	add := func(viewer int64, key core.RatingKey) {
		t.Helper()
		if _, err := a.watchlist.Mutate(ctx, &core.User{ID: viewer}, key, true, watchlist.MembershipWrite); err != nil {
			t.Fatal(err)
		}
	}
	feeder := a.keptLists(a.keepRunner.Store, match.Sources{})
	feeder.AddsOn = func() bool { return true }
	turn := func() {
		t.Helper()
		for range 100 {
			did, _, err := feeder.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !did {
				return
			}
		}
		t.Fatal("there is no end to it")
	}
	look := func(viewer int64) {
		t.Helper()
		if err := a.keepRunner.Store.LookAtList(ctx, keptListSource(keptWatchlist, viewer)); err != nil {
			t.Fatal(err)
		}
		turn()
	}
	svc, owner := a.keptService(), keep.Principal{Owner: true}
	add(child, old)
	for _, id := range ids {
		if err := svc.AskFromWatchlist(ctx, owner, keptListSource(keptWatchlist, id), true); err != nil {
			t.Fatal(err)
		}
	}
	turn()
	add(child, film)
	add(child, hard)
	add(other, film)
	look(child)
	look(other)
	if want := fmt.Sprintf("9202:%d open true, 9202:%d open true", child, other); a.asks() != want {
		t.Fatalf("asked %q, want %q", a.asks(), want)
	}
	open, err := svc.Requests(ctx, owner, true, keep.RequestsAt{}, 10, keep.Evidence{})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.AnswerRequest(ctx, owner, open[0].ID, keep.RequestAnswer{Revision: open[0].Revision, Yes: true, Profile: open[0].Profile}); err != nil {
		t.Fatal(err)
	}

	own, err := a.ownRequests(ctx, child)
	if err != nil || len(own) != 1 || own[0].Name != "Film 9202" || own[0].State != keep.RequestApproved || own[0].Here {
		t.Errorf("their own: %+v, %v", own, err)
	}
	heard := []string{}
	push := a.viewerPush()
	push.Send = func(_ context.Context, s notify.PushSubscription, e notify.Event) error {
		heard = append(heard, s.Endpoint+" "+e.Title+": "+e.Message)
		return nil
	}
	for _, id := range ids {
		hash := strings.Repeat(fmt.Sprint(id%10), 64)
		if _, err := a.db.ExecContext(ctx, `INSERT INTO identity_grants(hash,viewer_id,surface,device_id,client,product,version,created,last_used,expires,revoked) VALUES(?,?,'viewer-portal','','','','',0,0,99999999999999,0)`, hash, id); err != nil {
			t.Fatal(err)
		}
		if err := push.Register(ctx, &core.User{ID: id}, pushTo(t, fmt.Sprintf("https://push.test/%d", id)), hash); err != nil {
			t.Fatal(err)
		}
	}
	if err := push.Preferences.SetEnabled(ctx, &core.User{ID: child}, true); err != nil {
		t.Fatal(err)
	}
	tell := func(want ...string) {
		t.Helper()
		heard = heard[:0]
		if err := a.tellAskers(ctx, push); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(heard, want) {
			t.Errorf("heard %q, want %q", heard, want)
		}
	}
	tell()
	if _, err := a.db.ExecContext(ctx, `INSERT INTO keep_list(keep_id,status) SELECT id,? FROM keep_titles WHERE title_key=? ON CONFLICT(keep_id) DO UPDATE SET status=excluded.status`, int(keep.StatusReady), int64(film)); err != nil {
		t.Fatal(err)
	}
	year := time.Now().AddDate(-1, 0, 0).Year()
	tell(fmt.Sprintf("https://push.test/%d Film 9202 (%d): You asked for it, and it is there now.", child, year))
	tell()
	var told int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_request_people WHERE told>0`).Scan(&told); err != nil || told != 2 {
		t.Errorf("%d are over, %v: whoever has no alerts is not told later", told, err)
	}

	// Their whole watchlist is kept now: that is the yes to what is still open.
	last := a.film(9204, "G")
	add(child, last)
	look(child)
	svc.ListNeeds = func(context.Context) ([]keep.ListNeed, error) { return nil, nil }
	if _, err := svc.SwitchOnList(ctx, owner, keep.ListChoice{Source: keptListSource(keptWatchlist, child)}); err != nil {
		t.Fatal(err)
	}
	before := a.asks()
	turn()
	if want := fmt.Sprintf("9204:%d open true", child); !strings.Contains(before, want) || !strings.Contains(a.asks(), fmt.Sprintf("9204:%d approved false", child)) {
		t.Errorf("asked %q, and %q once the list keeps", before, a.asks())
	}
}

// pushTo is a browser that takes messages, with keys that nobody else has.
func pushTo(t *testing.T, endpoint string) (s notify.PushSubscription) {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s.Endpoint = endpoint
	s.Keys.P256dh = base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())
	s.Keys.Auth = base64.RawURLEncoding.EncodeToString(make([]byte, 16))
	return s
}
