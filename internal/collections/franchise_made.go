package collections

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// wholeFranchise is the TMDB collection that a collection is all of, 0 if it is anything else:
// beside another source, without some of the films, or of one library.
func wholeFranchise(sp core.CollectionSpec) int64 {
	if !franchiseAlone(sp) || KeepableList(sp) != nil || sp.MediaType != MediaMovie || len(sp.Rules)+len(sp.Exclude)+len(sp.ExcludeKeys) > 0 || sp.Limit != 0 || sp.RankedTop10 || sp.LocalOnly ||
		len(sp.ContentScope) > 1 || len(sp.ContentScope) == 1 && sp.ContentScope[0] != MediaMovie {
		return 0
	}
	return sp.Sources[0].ID
}

// maxName is how long the name of a collection may be, in bytes.
const maxName = 120

// CutName is as much of a name as a collection may have.
func CutName(name string) string {
	if len(name) <= maxName {
		return name
	}
	at := maxName
	for !utf8.RuneStart(name[at]) {
		at--
	}
	return name[:at]
}

type specReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// franchisesOf are the collections that are all of one of TMDB, by the id of that: of the one
// tmdb alone, or of all with 0. The words find those of a source, and no other is decoded.
func franchisesOf(ctx context.Context, db specReader, tmdb int64) (map[int64][]int64, error) {
	like := `%"kind":"tmdbCollection"%`
	if tmdb != 0 {
		like += fmt.Sprintf(`"id":%d%%`, tmdb)
	}
	rows, err := db.QueryContext(ctx, `SELECT id,spec_json,owner_user_id FROM collections_specs WHERE builtin=0 AND spec_json LIKE ? ORDER BY id`, like)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var id, owner int64
		var raw string
		var sp core.CollectionSpec
		if err := rows.Scan(&id, &raw, &owner); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(raw), &sp) != nil {
			continue // it is nobody's list
		}
		sp.OwnerUserID = owner
		if of := wholeFranchise(sp); of != 0 {
			out[of] = append(out[of], id)
		}
	}
	return out, rows.Err()
}

// WholeFranchises are the collections that are all of one TMDB collection, by the id of that.
func (s *Service) WholeFranchises(ctx context.Context) (map[int64][]int64, error) {
	return franchisesOf(ctx, s.db, 0)
}

// StillFranchise reports whether a collection is all of one of TMDB and nothing else. In a
// transaction it stays that until this ends.
func (s *Service) StillFranchise(ctx context.Context, tx *sql.Tx, id, tmdb int64) (bool, error) {
	var sp core.CollectionSpec
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT spec_json,owner_user_id FROM collections_specs WHERE id=? AND builtin=0`+store.ForUpdate(store.DialectOf(s.db)), id).Scan(&raw, &sp.OwnerUserID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	owner := sp.OwnerUserID
	if json.Unmarshal([]byte(raw), &sp) != nil {
		return false, nil
	}
	sp.OwnerUserID = owner
	return wholeFranchise(sp) == tmdb, nil
}

// MakeFranchise is the collection that is all of a TMDB collection. If there is none it makes
// one, which no app shows and which is still to be built (Rebuild).
func (s *Service) MakeFranchise(ctx context.Context, tmdb int64, name string) (id int64, err error) {
	sp := core.CollectionSpec{Name: name, MediaType: MediaMovie, Match: "all", Sort: "released", Refresh: "daily",
		Sources: []core.CollectionSource{{Kind: "tmdbCollection", ID: tmdb, Label: name}}}
	s.normalizeScope(ctx, &sp)
	if err := s.validate(&sp); err != nil {
		return 0, err
	}
	err = store.RetryPostgresDeadlock(ctx, func(ctx context.Context) error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := store.LockKey(ctx, store.DialectOf(s.db), tx, fmt.Sprintf("collections/franchise/%d", tmdb)); err != nil {
			return err
		}
		there, err := franchisesOf(ctx, tx, tmdb)
		if err != nil {
			return err
		}
		if ids := there[tmdb]; len(ids) > 0 {
			id = ids[0]
			return nil
		}
		if id, err = s.insertSpecTx(ctx, tx, sp, 0); err != nil {
			return err
		}
		return tx.Commit()
	})
	s.forgetRowMemo(ctx)
	return id, err
}

// BuildStored builds a collection now.
func (s *Service) BuildStored(ctx context.Context, id int64) error {
	_, err := s.Rebuild(ctx, idString(id))
	return err
}
