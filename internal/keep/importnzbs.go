package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// UnstoredCopy is a file from Usenet of an import that waits for its confirmation, and that Ether has
// no NZB of.
type UnstoredCopy struct {
	Row      int64 // of its title in the import
	File     int   // the server's
	Size     int64 // 0 if the server does not know it
	Name     string
	Download string
	At       []string
}

// StoredCopy is such a file once it was asked for. Without a Key there is no NZB of it. Size is what was
// learned of a file whose size the server does not know.
type StoredCopy struct {
	Row  int64
	File int
	Key  string
	Size int64
}

// UnstoredCopies are the files from Usenet that Ether has no NZB of, of the titles that the summary
// counts.
func (s Service) UnstoredCopies(ctx context.Context, p Principal, source string) (out []UnstoredCopy, _ error) {
	if !p.allows("sources.manage") {
		return nil, ErrForbidden
	}
	if err := s.Store.importReady(ctx); err != nil {
		return nil, err
	}
	return out, s.Store.snapshot(ctx, func(st *Store) error {
		if err := st.waitsForConfirm(ctx, source); err != nil {
			return err
		}
		return st.each(ctx, `SELECT id,detail FROM keep_imports i WHERE source=? AND title_key<>0 AND NOT `+importKeptSQL+` AND NOT `+importStoppedSQL+` ORDER BY id`, func(rows *sql.Rows) error {
			var id int64
			var detail string
			var t ImportTitle
			if err := rows.Scan(&id, &detail); err != nil {
				return err
			} else if err := json.Unmarshal([]byte(detail), &t); err != nil || t.Problem != "" {
				return err
			}
			for _, c := range t.Copies {
				if c.unstored() {
					out = append(out, UnstoredCopy{Row: id, File: c.File, Size: c.Size, Name: c.Name, Download: c.Download, At: c.At})
				}
			}
			return nil
		}, source)
	})
}

// waitsForConfirm is ErrImportMoved unless all of an import is read and nobody has confirmed it.
func (s *Store) waitsForConfirm(ctx context.Context, source string) error {
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	var all, ready int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN step=? THEN 1 ELSE 0 END),0) FROM keep_imports WHERE source=? AND step<>? AND NOT `+importOver, append([]any{ImportReady, source, ImportLibrary}, overBy(now)...)...).Scan(&all, &ready); err != nil {
		return err
	} else if all == 0 || ready != all {
		return ErrImportMoved
	}
	return nil
}

// NoteStored notes the NZBs of files that UnstoredCopies has told of, and says of how many. From then on
// the import goes by them as by any that Ether had before, and the vault keeps them for it. A file whose
// NZB the vault has let go of by now stays as it is. It is ErrImportMoved, and nothing is noted, if a
// person has confirmed or ended the import since, or had it read anew.
func (s Service) NoteStored(ctx context.Context, p Principal, source string, copies []StoredCopy) (noted int, _ error) {
	of := map[int64][]StoredCopy{}
	var keys []vault.Key
	for _, c := range copies {
		if of[c.Row] = append(of[c.Row], c); c.Key != "" {
			keys = append(keys, vault.Key(c.Key))
		}
	}
	err := s.changeImport(ctx, p, source, func(st *Store, _ time.Time) error {
		noted = 0
		if err := st.waitsForConfirm(ctx, source); err != nil {
			return err
		}
		there, err := vault.Settle(ctx, store.DialectOf(st.pool), st.db.(*sql.Tx), keys)
		if err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(of)) {
			r, err := scanImport(st.db.QueryRowContext(ctx, `SELECT `+importColumns+` FROM keep_imports WHERE id=? AND source=?`, id, source))
			if errors.Is(err, sql.ErrNoRows) {
				return ErrImportMoved
			} else if err != nil {
				return err
			}
			before := noted
			for _, c := range of[id] {
				if !there[vault.Key(c.Key)] {
					continue
				}
				n := slices.IndexFunc(r.Copies, func(is ImportCopy) bool { return is.File == c.File && is.unstored() })
				if n < 0 {
					continue
				}
				is := &r.Copies[n]
				is.NZBs, is.Download, is.At = []ImportNZB{{Key: c.Key}}, "", nil
				if is.Size == 0 {
					is.Size = c.Size
				}
				noted++
			}
			if noted == before {
				continue
			}
			if err := errors.Join(st.stepImport(ctx, r, ImportReady), st.holdNZBs(ctx, r)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return noted, nil
}
