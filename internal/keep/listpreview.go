package keep

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ListNeed is something without which no list can be switched on.
type ListNeed string

const (
	ListNeedKeep    ListNeed = "keep"     // Keep is switched off on this server
	ListNeedServers ListNeed = "servers"  // a live server does not know lists, or does not use feeds for them
	ListNeedMonitor ListNeed = "monitor"  // the household does not watch its feeds
	ListNeedFeed    ListNeed = "feed"     // no source gives a feed
	ListNeedAccount ListNeed = "accounts" // no account takes an add, and there is no Usenet
)

// ErrListsNotReady is returned while something is missing for lists (ListNeeds).
var ErrListsNotReady = errors.New("keep: something is missing before a list can be switched on")

// ErrListChanged is returned when a list has more than a person saw: it grew suddenly
// since its preview, or more titles have left it.
var ErrListChanged = errors.New("keep: the list has more titles than when it was shown")

// ErrListUnread is for ReadSource to return, with why, for a source that is no list
// or not one yet.
var ErrListUnread = errors.New("keep: the list cannot be read")

// ErrListSource is ErrListUnread for a source that is written in no known way.
var ErrListSource = fmt.Errorf("%w: no such kind of source", ErrListUnread)

// ErrListNotBuilt is an UnreadError of a collection that has to be built first.
var ErrListNotBuilt = errors.New("keep: the collection is not built")

// UnreadError is ErrListUnread for a source that is there, with why for a page.
type UnreadError struct {
	Why ListWhy
	Err error
}

func (e *UnreadError) Error() string   { return "keep: the list cannot be read: " + e.Err.Error() }
func (e *UnreadError) Unwrap() []error { return []error{ErrListUnread, e.Err} }
func (e *UnreadError) Is(target error) bool {
	return target == ErrListNotBuilt && e.Why == ListNotBuilt
}

// ListWhy is why a source is no list that can be kept now, as the API says it.
type ListWhy string

const (
	ListNotBuilt      ListWhy = "not-built"
	ListPrivate       ListWhy = "private"
	ListOtherSources  ListWhy = "other-sources"
	ListPerViewer     ListWhy = "per-viewer"
	ListChanging      ListWhy = "changing"
	ListWatchlistsOff ListWhy = "watchlists-off"
	ListGone          ListWhy = "gone"
	ListNotRead       ListWhy = "unread" // for another reason
)

// ErrListNeverRead is returned for the first titles of a list, and for what is added to
// it from now on, while some source of it was never read to its end: nobody can tell yet
// which those are.
var ErrListNeverRead = errors.New("keep: a source of the list was never read")

// ErrListGone is ErrListUnread for a source that is not there any more, and will not be
// again: its list is switched off. Never for one that could not be asked.
var ErrListGone = fmt.Errorf("%w: its source is gone", ErrListUnread)

// ErrOtherViewer is returned for the watchlist of a viewer to whoever may not see
// it, or not change it.
var ErrOtherViewer = errors.New("keep: another viewer's watchlist")

// maxPreviewShows is of how many shows a preview reads the episodes.
const maxPreviewShows = 300

// ListPreview is what a choice for a list would begin, from what is stored. It is a
// help for whoever chooses: nothing is searched for, so nothing says what is found.
type ListPreview struct {
	Titles  int // on the list
	Counts  int // of them that the choice counts
	Stopped int // of those that count, by a person: they stay so, and are in nothing below
	Films   int // of those that count, as is all that follows
	Shows   int
	// Kept are kept already, and FilmsHeld those films of them that have a copy or
	// had one. Nothing below counts what is kept.
	FilmsKept, FilmsHeld, ShowsKept int
	// Without are those kept that lack a version which the choice names. They stay as they are.
	Without      int
	FilmsWaiting int // not out yet, without a date, or only in cinemas
	// Of the shows: Seasons have episodes to search for now, Episodes; Upcoming are
	// kept once they are out, and Unknown not stored. ShowsUnknown have nothing
	// stored, and ShowsUncounted are beyond those that were looked at.
	Seasons, Episodes, Upcoming, Unknown int
	ShowsUnknown, ShowsUncounted         int
}

// needLists is nil if a list can be switched on.
func (s Service) needLists(ctx context.Context) error {
	if s.ListNeeds == nil {
		return ErrListsNotReady
	}
	missing, err := s.ListNeeds(ctx)
	if err == nil && len(missing) > 0 {
		err = ErrListsNotReady
	}
	return err
}

// PreviewList tells what c would begin. It writes nothing and asks no provider and
// no indexer.
func (s Service) PreviewList(ctx context.Context, p Principal, c ListChoice) (out ListPreview, err error) {
	if !p.allows("sources.manage") {
		return ListPreview{}, ErrForbidden
	}
	if c.Source == "" || c.First < 0 || c.First > 0 && c.Now {
		return ListPreview{}, ErrListQuery
	}
	if s.ReadSource == nil || s.Episodes == nil {
		return ListPreview{}, ErrClosing
	}
	if err := s.mayChoose(ctx, p, c.Source); err != nil {
		return ListPreview{}, err
	}
	if len(c.Versions) > 0 {
		was, err := s.Store.ListAt(ctx, c.Source)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return ListPreview{}, err
		}
		if _, err := s.mayName(ctx, c.Versions, was); err != nil {
			return ListPreview{}, err
		}
	}
	in, err := s.ReadSource(ctx, c.Source)
	if err != nil {
		return ListPreview{}, err
	}
	if c.part() && in.Stamp.unread() {
		return ListPreview{}, ErrListNeverRead
	}
	titles := distinct(in.Titles)
	out.Titles = len(titles)
	if c.Now {
		titles = nil
	} else if c.First > 0 {
		titles = titles[:min(c.First, len(titles))]
	}
	out.Counts = len(titles)
	stopped, err := s.Store.stoppedOf(ctx, c.Source)
	if err != nil {
		return ListPreview{}, err
	}
	titles = slices.DeleteFunc(titles, func(key core.RatingKey) bool { return stopped[key] })
	out.Stopped = out.Counts - len(titles)
	kept, err := s.Store.keptAmong(ctx, titles)
	if err != nil {
		return ListPreview{}, err
	}
	if out.Without, err = s.Store.without(ctx, slices.Collect(maps.Keys(kept)), s.left(c.Versions)); err != nil {
		return ListPreview{}, err
	}
	now, err := s.Store.DatabaseTime(ctx)
	if err != nil {
		return ListPreview{}, err
	}
	var films, shows []core.RatingKey // that nobody keeps
	for _, key := range titles {
		held, is := kept[key]
		if key.Kind() == core.KindShow {
			out.Shows++
			if is {
				out.ShowsKept++
			} else {
				shows = append(shows, key)
			}
			continue
		}
		out.Films++
		if !is {
			films = append(films, key)
			continue
		}
		out.FilmsKept++
		if held {
			out.FilmsHeld++
		}
	}
	if s.Titles != nil && s.HomeWaits != nil && len(films) > 0 {
		named, err := s.Titles(ctx, films)
		if err != nil {
			return ListPreview{}, err
		}
		waits, err := s.HomeWaits(ctx, named)
		if err != nil {
			return ListPreview{}, err
		}
		for _, film := range named {
			if _, waits := waits[film.Key]; waits || !film.IsReleased(now) {
				out.FilmsWaiting++
			}
		}
	}
	policy := c.shows()
	if policy.Since.IsZero() {
		policy.Since = now
	}
	out.ShowsUncounted = max(len(shows)-maxPreviewShows, 0)
	for _, show := range shows[:len(shows)-out.ShowsUncounted] {
		if err := s.previewListed(ctx, show, policy, now, &out); err != nil {
			return ListPreview{}, err
		}
	}
	return out, nil
}

// previewListed adds a show that nobody keeps, by the rule of Preview.
func (s Service) previewListed(ctx context.Context, show core.RatingKey, p Policy, now time.Time, out *ListPreview) error {
	list, err := s.Episodes(ctx, show)
	if errors.Is(err, core.ErrNotFound) || err == nil && len(list.Seasons)+len(list.Episodes) == 0 {
		out.ShowsUnknown++
		return nil
	}
	if err != nil {
		return err
	}
	all, err := s.Store.previewShow(ctx, list, p, showRow{}, now)
	if err != nil {
		return err
	}
	out.Upcoming += all.Upcoming
	out.Unknown += all.Unknown
	season := -1 // of the last one counted: they are in order
	for _, e := range all.Episodes {
		if e.State != PreviewIncluded || e.keep != 0 {
			continue
		}
		out.Episodes++
		if e.Season != season {
			season = e.Season
			out.Seasons++
		}
	}
	return nil
}

// distinct are the films and shows of a reading, each once.
func distinct(keys []core.RatingKey) []core.RatingKey {
	seen := make(map[core.RatingKey]bool, len(keys))
	return slices.DeleteFunc(slices.Clone(keys), func(k core.RatingKey) bool {
		twice := seen[k]
		seen[k] = true
		return twice || k.Kind() != core.KindMovie && k.Kind() != core.KindShow
	})
}

// stoppedOf are the titles of a source that a person stopped.
func (s *Store) stoppedOf(ctx context.Context, source string) (map[core.RatingKey]bool, error) {
	out := map[core.RatingKey]bool{}
	if err := s.listsReady(ctx); err != nil {
		return out, err
	}
	return out, s.each(ctx, `SELECT title_key FROM keep_list_titles WHERE state='stopped' AND list_id=(SELECT id FROM keep_lists WHERE source=?)`, func(rows *sql.Rows) error {
		var key core.RatingKey
		err := rows.Scan(&key)
		out[key] = true
		return err
	}, source)
}

// keptAmong are those of the films and shows that somebody or something keeps, and
// whether they have a copy or had one, which is told of films only. A show that only
// has what is held of it from a list wants nothing, and a list begins it anew.
func (s *Store) keptAmong(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	out := map[core.RatingKey]bool{}
	for part := range store.Chunks(keys, 200) {
		if err := s.each(ctx, `SELECT k.title_key,`+titleHeldSQL("k.id")+`
 FROM keep_titles k WHERE k.title_key IN (`+marks(len(part))+`) AND k.slot=? AND EXISTS(SELECT 1 FROM keep_reasons WHERE keep_id=k.id AND reason<>'monitor' AND (reason<>'left' OR k.scope<>'show'))`, func(rows *sql.Rows) error {
			var key core.RatingKey
			var held bool
			err := rows.Scan(&key, &held)
			out[key] = held
			return err
		}, append(anys(part), AutoSlot)...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// left are the ids of the versions that a list names and that are left (named).
func (s Service) left(list []ListVersion) (ids []string) {
	of, _ := s.named(list, "")
	for _, v := range of {
		ids = append(ids, v.ID)
	}
	return ids
}

// without is how many of the films and shows, which are kept, lack one of the versions.
func (s *Store) without(ctx context.Context, keys []core.RatingKey, versions []string) (int, error) {
	if len(versions) == 0 {
		return 0, nil
	}
	all := 0 // that have each of them
	for part := range store.Chunks(keys, 200) {
		if err := s.each(ctx, withAllSQL(len(part), len(versions)), func(*sql.Rows) error {
			all++
			return nil
		}, append(append(anys(part), anys(versions)...), len(versions))...); err != nil {
			return 0, err
		}
	}
	return len(keys) - all, nil
}

func withAllSQL(titles, versions int) string {
	return `SELECT title_key FROM keep_titles WHERE title_key IN (` + marks(titles) + `) AND slot IN (` + marks(versions) + `) AND has_version=1 GROUP BY title_key HAVING COUNT(*)=?`
}

// ListAt is the list of a source, if one was ever switched on for it.
func (s *Store) ListAt(ctx context.Context, source string) (List, error) {
	if err := s.listsReady(ctx); err != nil {
		return List{}, err
	}
	return scanList(s.db.QueryRowContext(ctx, `SELECT `+listColumns+` FROM keep_lists WHERE source=?`, source))
}
