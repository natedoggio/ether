package collections

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"time"
)

var (
	// ErrNoList is returned for a collection that does not show everybody the
	// same titles of a list (KeepableList).
	ErrNoList = errors.New("the collection is not a list of titles")
	// Why it is not: it is a viewer's own; it has a chart, the catalogue or an add-on
	// among its sources, or none; it differs by viewer; or it changes by itself.
	ErrPrivateList  = fmt.Errorf("%w: it is private", ErrNoList)
	ErrOtherSources = fmt.Errorf("%w: it is not made of lists", ErrNoList)
	ErrPerViewer    = fmt.Errorf("%w: it differs by viewer", ErrNoList)
	ErrChangingList = fmt.Errorf("%w: it changes by itself", ErrNoList)
	// ErrListNotBuilt is returned while the stored members are not those of the
	// collection as it stands: it was never built, or edited since.
	ErrListNotBuilt = errors.New("the collection is not built yet")
)

// StoredList is what a collection shows by its last build.
type StoredList struct {
	Name   string
	Titles []core.RatingKey // films and shows, in the collection's order
	// Built is when the build was stored, in seconds. A build that failed or
	// was refused does not move it, one that changed nothing does, and so does one
	// from a list's answer that is still cached (cachedExternal).
	Built int64
	// Origin names the lists the titles come from. Titles picked by hand do not
	// count: one more of them is a change of the list, not another list.
	Origin string
	// Partial: for this build a list could not be read to its end, or not all of its
	// titles were matched yet. A later one has the rest.
	Partial bool
	// Longer: there are more titles than the collection has room for, or than Ether reads of
	// a list, or not all of one came. One that is not in Titles can still be on it.
	Longer bool
	// InOrder: what is not in Titles comes after all that is.
	InOrder bool
	// Gaps: not all of what Ether reads of a list came, or a build of an older version does
	// not say it, and nobody knows what is missing where.
	Gaps   bool
	ByHand bool // every title is picked by hand
	// Hidden are the films and shows picked by hand that the collection does not show, by its
	// rules or because nobody knows them just now. Unnamed: there are others, which only an
	// add-on could name.
	Hidden  []core.RatingKey
	Unnamed bool
	// Franchise: it is a TMDB collection. Said is when TMDB had said what the build has, in
	// seconds, 0 if it never had, and Later are its films that are not shown yet.
	Franchise bool
	Said      int64
	Later     []core.RatingKey
	Out       map[core.RatingKey]time.Time // when its films come out, where that is known
}

// listKinds are the sources that are lists somebody keeps.
var listKinds = map[string]bool{
	"titles": true, "traktList": true, "mdblist": true, "letterboxdList": true,
	"anilistList": true, "stevenlu": true, "tmdbUserList": true,
}

// KeepableList is nil for a collection that is made of lists only and shows every
// viewer the same titles until it is built again, else why it is not that (ErrNoList).
// A TMDB collection is a list by itself, not beside another: it has a time of its own.
// A viewer's own collection is nobody else's.
func KeepableList(sp core.CollectionSpec) error {
	perViewer := func(r core.CollectionRule) bool { return ruleFields[r.Field] == classBool }
	switch {
	case sp.OwnerUserID != 0:
		return ErrPrivateList
	case !franchiseAlone(sp) && (len(sp.Sources) == 0 || slices.ContainsFunc(sp.Sources, func(src core.CollectionSource) bool { return !listKinds[src.Kind] })):
		return ErrOtherSources
	case sp.Sort == "personal" || slices.ContainsFunc(sp.Rules, perViewer) || slices.ContainsFunc(sp.Exclude, perViewer):
		return ErrPerViewer
	case rotatingCollection(sp) || includesFuture(sp) || sp.Sort == "random":
		return ErrChangingList
	}
	return nil
}

// franchiseAlone reports whether a collection is made of a TMDB collection and nothing else.
func franchiseAlone(sp core.CollectionSpec) bool {
	return len(sp.Sources) == 1 && sp.Sources[0].Kind == "tmdbCollection"
}

// WithReader names who reads collections as lists. mayChange is asked before a
// person or an app changes which titles a collection has, or deletes it, and
// deleted is told once it is gone.
func WithReader(mayChange func(ctx context.Context, id int64) error, deleted func(ctx context.Context, id int64)) Option {
	return func(s *Service) { s.mayChange, s.deleted = mayChange, deleted }
}

// MayChange is nil if whoever reads the collection as a list lets it be changed.
func (s *Service) MayChange(ctx context.Context, id int64) error {
	if s.mayChange == nil {
		return nil
	}
	return s.mayChange(ctx, id)
}

// ReadStoredList reads the titles a collection shows and the build they are of, from what
// is stored. It builds nothing and asks no source.
func (s *Service) ReadStoredList(ctx context.Context, id int64) (StoredList, error) {
	// Titles and build from one moment: a build may be stored meanwhile.
	tx, err := store.BeginSnapshot(ctx, s.db)
	if err != nil {
		return StoredList{}, err
	}
	defer tx.Rollback()
	var out StoredList
	var raw, hash, read string
	var partial int
	var owner, items, members int64
	err = tx.QueryRowContext(ctx, `SELECT spec_json,last_built_at,build_hash,partial_build,owner_user_id,item_count,member_count,lists_read FROM collections_specs WHERE id=?`, id).Scan(&raw, &out.Built, &hash, &partial, &owner, &items, &members, &read)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredList{}, core.ErrNotFound
	}
	if err != nil {
		return StoredList{}, err
	}
	var sp core.CollectionSpec
	if err := json.Unmarshal([]byte(raw), &sp); err != nil {
		return StoredList{}, err
	}
	out.Name, sp.OwnerUserID = sp.Name, owner
	if err := KeepableList(sp); err != nil {
		return StoredList{}, err
	}
	if out.Built == 0 || hash == "" {
		return StoredList{}, ErrListNotBuilt
	}
	out.Partial = partial != 0
	out.Origin, out.ByHand = listOrigin(sp.Sources)
	lists, known := storedListsRead(read)
	out.Franchise, out.Said, out.Later, out.Out = franchiseAlone(sp), lists.At, lists.Later, map[core.RatingKey]time.Time{}
	for key, at := range lists.Out {
		out.Out[key] = time.Unix(at, 0)
	}
	// A build of an older version does not say how far it read, nor how many members it has.
	out.Gaps = lists.Gaps || !known && !out.ByHand
	goesOn := lists.GoesOn || out.Gaps
	// By another order than the list's own, or beside another list, what lies beyond the
	// read part can belong among the first ones. So can what is missing in a gap.
	out.InOrder = !goesOn || known && sp.Sort == "source" && len(sp.Sources) == 1 && !out.Gaps
	// The items are counted up to the collection's own limit: one that shows its first ten
	// has them all, if those are the first ones.
	shows := collectionReadLimit(sp)
	out.Longer = members >= 0 && items > members || goesOn && !(out.InOrder && shows < maxMembers && members >= int64(shows))
	// The members are stored before the collection's own limit.
	rows, err := tx.QueryContext(ctx, `SELECT key FROM collections_members WHERE spec_id=? AND shared=1 ORDER BY pos LIMIT ?`, id, shows)
	if err != nil {
		return StoredList{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return StoredList{}, err
		}
		if k := key.Kind(); k == core.KindMovie || k == core.KindShow {
			out.Titles = append(out.Titles, key)
		}
	}
	out.Hidden, out.Unnamed = hiddenPicks(sp, out.Titles)
	return out, rows.Err()
}

// hiddenPicks are the picked titles that are not among shown, without those that a person
// took off again: their names stay beside the pick (ExcludeKeys).
func hiddenPicks(sp core.CollectionSpec, shown []core.RatingKey) (hidden []core.RatingKey, unnamed bool) {
	seen := make(map[core.RatingKey]bool, len(shown))
	for _, key := range shown {
		seen[key] = true
	}
	for _, token := range sp.ExcludeKeys {
		if key, err := core.ParseRatingKey(strings.TrimSpace(token)); err == nil {
			seen[key] = true
		}
	}
	for _, src := range sp.Sources {
		for _, token := range src.Keys {
			key, err := core.ParseRatingKey(strings.TrimSpace(token))
			unnamed = unnamed || err != nil
			if k := key.Kind(); err == nil && !seen[key] && (k == core.KindMovie || k == core.KindShow) {
				seen[key], hidden = true, append(hidden, key)
			}
		}
	}
	return hidden, unnamed
}

// listAddress is what a source from outside is, without what a build or a person writes
// beside that: labels.
func listAddress(src core.CollectionSource) string {
	src.Label, src.Keys = "", nil
	b, _ := json.Marshal(src)
	return string(b)
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// listOrigin is a digest of the sources from outside, whatever their order.
func listOrigin(sources []core.CollectionSource) (origin string, byHand bool) {
	var lists []string
	for _, src := range sources {
		if src.Kind == "titles" {
			continue
		}
		lists = append(lists, listAddress(src))
	}
	if len(lists) == 0 {
		return "picked", true
	}
	slices.Sort(lists)
	b, _ := json.Marshal(slices.Compact(lists))
	return digest(b), false
}
