package watchlist

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

// ErrDisabled is returned while the household has watchlists switched off.
var ErrDisabled = errors.New("watchlists are switched off")

// errNoAccount is a source of which nobody says whether it is connected. It is not
// taken for one that is not.
var errNoAccount = errors.New("nobody says which account the source reads")

const (
	communitySource = "plex-community:"
	communityMeta   = "community:"
)

// StoredList is a viewer's watchlist as it is stored.
type StoredList struct {
	// Titles are the films and shows, newest first as Items has them. What Items hides
	// is there: a film in cinemas is on the list, and a title is not off it because
	// what decides that could not be read. What only an RSS feed brought is left out:
	// a feed tells of the latest titles, not of the list.
	Titles []core.RatingKey
	// Sources are the connected accounts the list is read from, as far as Ether can
	// read them at all.
	Sources []ListSource
}

// ListSource is one account a watchlist is read from.
type ListSource struct {
	Name string // as the items name it
	// Account differs when another account is connected. It is no secret.
	Account string
	// Mark differs after every snapshot that was stored; empty before the first
	// one. A failed one does not change it.
	Mark string
	// Gaps: not all of the list came with that snapshot. What it lacks can be missing
	// anywhere, and what is stored of it from before can be gone.
	Gaps bool
}

// accountSource tells which account of the viewer a source reads. connected is
// false for a viewer without one. It asks nobody.
type accountSource interface {
	WatchlistAccount(ctx context.Context, userID int64) (account string, connected bool, err error)
}

// ReadStoredList reads the viewer's watchlist from what is stored; it syncs
// nothing.
func (s *Service) ReadStoredList(ctx context.Context, viewer int64) (StoredList, error) {
	cfg, err := s.settings(ctx)
	if err != nil {
		return StoredList{}, err
	}
	if !cfg.Enabled {
		return StoredList{}, ErrDisabled
	}
	u, err := s.user(ctx, viewer)
	if err != nil {
		return StoredList{}, err
	}
	out, marks, gaps, friends, err := s.storedSnapshot(ctx, viewer, cfg.Plex)
	if err != nil {
		return StoredList{}, err
	}
	// The accounts are asked after the titles: with an account that is replaced
	// meanwhile, the old one's titles pass as the new one's until its first
	// snapshot, never the new one's as additions to the old.
	add := func(name, account string) {
		out.Sources = append(out.Sources, ListSource{Name: name, Account: account, Mark: marks[name], Gaps: gaps[name]})
	}
	if cfg.Plex {
		if s.o.PlexAccount == nil || s.o.OwnerToken == nil || s.o.Users == nil {
			return StoredList{}, fmt.Errorf("plex: %w", errNoAccount)
		}
		account, connected, err := s.o.PlexAccount(ctx, viewer)
		if err != nil {
			return StoredList{}, err
		}
		if connected {
			add("plex", account)
		}
		// The owner's account reads the lists of friends.
		owner, err := s.o.OwnerToken(ctx)
		if err != nil {
			return StoredList{}, err
		}
		if len(friends) > 0 && owner != "" {
			users, err := s.o.Users(ctx)
			if err != nil {
				return StoredList{}, err
			}
			for _, f := range friends {
				if m := matchCommunityFriend(f, users); m != nil && m.ID == u.ID {
					add(communitySource+f.ID, f.ID)
				}
			}
		}
	}
	for _, src := range []struct {
		name string
		on   bool
		from Source
	}{{"trakt", cfg.Trakt, s.o.Trakt}, {"mdblist", true, s.o.MDBList}} {
		if !src.on || src.from == nil {
			continue
		}
		accounts, ok := src.from.(accountSource)
		if !ok {
			return StoredList{}, fmt.Errorf("%s: %w", src.name, errNoAccount)
		}
		account, connected, err := accounts.WatchlistAccount(ctx, viewer)
		if err != nil {
			return StoredList{}, fmt.Errorf("%s: %w", src.name, err)
		}
		if connected {
			add(src.name, account)
		}
	}
	return out, nil
}

// storedSnapshot reads the titles, every source's mark and whether it has gaps, and, with Plex, the friends
// the owner's account reads, all from one moment.
func (s *Service) storedSnapshot(ctx context.Context, viewer int64, plex bool) (out StoredList, marks map[string]string, gaps map[string]bool, friends []plextv.CommunityFriend, err error) {
	tx, err := store.BeginSnapshot(ctx, s.db)
	if err != nil {
		return out, nil, nil, nil, err
	}
	defer tx.Rollback()
	each := func(row func(*sql.Rows) error, query string, args ...any) error {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := row(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	seen := map[core.RatingKey]bool{}
	err = each(func(rows *sql.Rows) error {
		var key core.RatingKey
		if err := rows.Scan(&key); err != nil {
			return err
		}
		if k := key.Kind(); !seen[key] && (k == core.KindMovie || k == core.KindShow) {
			seen[key] = true
			out.Titles = append(out.Titles, key)
		}
		return nil
	}, `SELECT item_key FROM watchlist_items WHERE user_id=? AND source NOT IN (?,?)`+itemOrder, viewer, sourcePlexOwnerRSS, sourcePlexFriendsRSS)
	if err != nil {
		return out, nil, nil, nil, err
	}
	marks, gaps = map[string]string{}, map[string]bool{}
	err = each(func(rows *sql.Rows) error {
		var source, epoch string
		var applied int64
		var gap bool
		err := rows.Scan(&source, &epoch, &applied, &gap)
		if applied > 0 {
			marks[source], gaps[source] = fmt.Sprintf("%s:%d", epoch, applied), gap
		}
		return err
	}, `SELECT source,epoch,applied,gaps<>0 FROM watchlist_snapshot_order WHERE user_id=?`, viewer)
	if err != nil {
		return out, nil, nil, nil, err
	}
	if !plex {
		return out, marks, gaps, nil, nil
	}
	err = each(func(rows *sql.Rows) error {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return err
		}
		id := strings.TrimPrefix(key, communityMeta)
		if id == "friends" { // the reading of the friends themselves
			return nil
		}
		// One that cannot be read is a friend all the same, never read as far as is
		// known, and of no matter to the others.
		var st FriendFeedStatus
		if json.Unmarshal([]byte(raw), &st) == nil && st.LastRead > 0 {
			marks[communitySource+id], gaps[communitySource+id] = strconv.FormatInt(st.LastRead, 10), st.Gaps
		}
		friends = append(friends, plextv.CommunityFriend{ID: id, Username: st.Username})
		return nil
	}, `SELECT k,v FROM watchlist_meta WHERE k LIKE '`+communityMeta+`%' ORDER BY k`)
	return out, marks, gaps, friends, err
}
