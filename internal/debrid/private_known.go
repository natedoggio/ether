package debrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// PrivateHashes says which of hashes Ether knows as private: a source this
// process saw (core.PrivateHashSeen), the record of the content, or what the
// feeds stored (Options.StoredPrivates). A hash it leaves out is not known to
// be public.
func (s *Service) PrivateHashes(ctx context.Context, hashes []string) (map[string]bool, error) {
	out := map[string]bool{}
	if s.opts.StoredPrivates != nil {
		asked := make([]string, len(hashes))
		for i, hash := range hashes {
			asked[i] = torrentKey(hash)
		}
		stored, err := s.opts.StoredPrivates(ctx, asked)
		if err != nil {
			return nil, err
		}
		for hash, private := range stored {
			if private {
				out[hash] = true
			}
		}
	}
	for chunk := range store.Chunks(hashes, 128) {
		var args []any
		for _, hash := range chunk {
			for _, spelled := range hashSpellings(hash) {
				if core.PrivateHashSeen(spelled) {
					out[torrentKey(hash)] = true
				}
				args = append(args, "bt:"+spelled)
			}
		}
		if s.db == nil {
			continue
		}
		if err := s.readStored(ctx, func(rows *sql.Rows) error {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			out[torrentKey(strings.TrimPrefix(key, "bt:"))] = true
			return nil
		}, privateVaultSQL(len(args)), args...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

var errStoredRows = errors.New("debrid: more stored records than an account can hold")

// readStored scans every row of query; more rows than an account can hold
// are an error instead of being cut.
func (s *Service) readStored(ctx context.Context, scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for n := 1; rows.Next(); n++ {
		if n > keepListMaxRows {
			return errStoredRows
		}
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func privateVaultSQL(n int) string {
	return `SELECT key FROM vault_releases WHERE key IN (` + store.Placeholders(n) + `) AND private=1`
}

// storedPage is how many stored descriptors NoteStoredPrivate reads at once.
const storedPage = 1000

// NoteStoredPrivate notes every torrent the descriptors stored for playback
// call private (core.PrivateHashSeen), whatever release and however old. A
// descriptor names its torrent only inside, so this reads the whole table,
// a page at a time: once before a run of adds, never per add. What is
// stored later is noted as it is stored (savePayload), and another
// server's is found by StoredPrivate.
func (s *Service) NoteStoredPrivate(ctx context.Context) error {
	return s.noteStored(ctx, `CASE WHEN payload LIKE '%"private":true%' THEN payload ELSE '' END`, func(string, string) error { return nil })
}

// storedHash finds the torrent of a descriptor that is no longer whole.
var storedHash = regexp.MustCompile(`"infoHash"\s*:\s*"([0-9A-Za-z]+)"`)

// noteAllStored is NoteStoredPrivate for the account clean-up. A descriptor that
// cannot be read may be a private torrent's: it returns the torrents such ones
// name. One that names none could be any torrent's, and is an error.
func (s *Service) noteAllStored(ctx context.Context) (unread map[string]bool, err error) {
	unread = map[string]bool{}
	return unread, s.noteStored(ctx, `payload`, func(release, raw string) error {
		found := storedHash.FindStringSubmatch(raw)
		if found == nil || normalizeBareHash(found[1]) == "" {
			return fmt.Errorf("debrid: the stored descriptor of release %q cannot be read and names no torrent", release)
		}
		unread[normalizeBareHash(found[1])] = true
		return nil
	})
}

// noteStored notes the private ones among the stored descriptors, as column
// gives them; an empty one is passed over. unread decides about one that cannot
// be read.
func (s *Service) noteStored(ctx context.Context, column string, unread func(release, raw string) error) error {
	if s.db == nil {
		return nil
	}
	for after, n := "", storedPage; n == storedPage; {
		var err error
		if after, n, err = s.noteStoredPage(ctx, after, column, unread); err != nil {
			return err
		}
	}
	return nil
}

// noteStoredPage notes the page of descriptors after key after, and
// returns its last key and how many rows it had.
func (s *Service) noteStoredPage(ctx context.Context, after, column string, unread func(release, raw string) error) (last string, n int, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT release_key, `+column+`
FROM debrid_payloads WHERE release_key>? ORDER BY release_key LIMIT ?`, after, storedPage)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	var hashes []string
	for ; rows.Next(); n++ {
		var raw string
		if err := rows.Scan(&last, &raw); err != nil {
			return "", 0, err
		}
		if raw == "" {
			continue
		}
		p, err := DecodePayload([]byte(raw))
		if err != nil {
			err = unread(last, raw)
		} else if p.Private && p.InfoHash != "" {
			hashes = append(hashes, p.InfoHash)
		}
		if err != nil {
			return "", 0, err
		}
	}
	core.NotePrivateHashes(ctx, hashes)
	return last, n, rows.Err()
}

// StoredPrivate reports that a descriptor stored for playing release
// releaseID says torrent hash is private; the hash then counts as private
// in this process too (core.PrivateHashSeen). It outlives a restart, which
// what a source showed this process does not. Only that release's rows are
// read, of any file, viewer and age, so it is cheap enough to ask before
// every add and file selection. False without a releaseID.
func (s *Service) StoredPrivate(ctx context.Context, hash, releaseID string) (bool, error) {
	if hash == "" {
		return false, nil
	}
	private := false
	if s.db == nil || releaseID == "" {
		return false, nil
	}
	err := s.storedDescriptors(ctx, []string{releaseID}, ` AND payload LIKE '%"private":true%'`, func(_ string, p Payload, err error) error {
		private = private || err == nil && p.Private && strings.EqualFold(p.InfoHash, hash)
		return nil
	})
	if err != nil {
		return false, err
	}
	if private {
		core.NotePrivateHashes(ctx, []string{strings.ToLower(hash)})
	}
	return private, nil
}

// ReleaseTorrents says which torrents releases are, by what is stored: the
// descriptors they were played from, which stay for about a week, and the
// vault's record of a release, which stays. A release the vault knows as
// something else, as from Usenet, has an empty list. One that nothing names is
// left out. A descriptor that cannot be read is an error.
func (s *Service) ReleaseTorrents(ctx context.Context, releaseIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	if s.db == nil {
		return out, nil
	}
	add := func(release, hash string) {
		if hash = normalizeBareHash(hash); hash != "" && !slices.Contains(out[release], hash) {
			out[release] = append(out[release], hash)
		}
	}
	stored := func(release, key string) {
		if hash, torrent := strings.CutPrefix(key, "bt:"); torrent {
			add(release, hash)
		} else if out[release] == nil {
			out[release] = []string{}
		}
	}
	// A release without an ID has no name to find it by.
	releaseIDs = slices.DeleteFunc(slices.Clone(releaseIDs), func(id string) bool { return id == "" })
	for chunk := range store.Chunks(releaseIDs, 1000) { // no index has the ID first
		var args []any
		for _, id := range chunk {
			args = append(args, id)
			// A release played from the vault is named after its record.
			if key, ok := strings.CutPrefix(id, "vault-record:"); ok {
				stored(id, key)
			} else if key, ok := strings.CutPrefix(id, "vault-"); ok {
				stored(id, key)
			}
		}
		if err := s.readStored(ctx, func(rows *sql.Rows) error {
			var release, key string
			err := rows.Scan(&release, &key)
			if err == nil {
				stored(release, key)
			}
			return err
		}, `SELECT release_id,key FROM vault_aliases WHERE release_id IN (`+store.Placeholders(len(args))+`)`, args...); err != nil {
			return nil, err
		}
	}
	for chunk := range store.Chunks(releaseIDs, 100) {
		if err := s.storedDescriptors(ctx, chunk, "", func(release string, p Payload, err error) error {
			add(release, p.InfoHash)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// storedDescriptors reads what is stored for playing releases. each gets what
// is wrong with one that cannot be read, and decides about it.
func (s *Service) storedDescriptors(ctx context.Context, releaseIDs []string, and string, each func(release string, p Payload, err error) error) error {
	// payloadKey is the release ID, alone or with "|" and what was played. The
	// keys of an ID lie in one range where the database orders by bytes, as
	// SQLite does. Those of a hexadecimal ID lie between it and the next one
	// whatever place a collation gives the "|". Any other ID has no such range
	// in PostgreSQL and is compared as it is.
	bytewise := store.DialectOf(s.db) != store.Postgres
	var where []string
	var args []any
	for _, id := range releaseIDs {
		if id == "" {
			continue
		}
		if last := len(id) - 1; strings.Trim(id, "0123456789abcdef") == "" {
			next := id[last] + 1
			if id[last] == '9' {
				next = 'a'
			}
			where, args = append(where, `release_key>=? AND release_key<?`), append(args, id, id[:last]+string(rune(next)))
		} else if bytewise {
			where, args = append(where, `release_key=? OR release_key>=? AND release_key<?`), append(args, id, id+"|", id+"}")
		} else {
			where, args = append(where, `release_key=? OR substr(release_key,1,?)=?`), append(args, id, utf8.RuneCountInString(id)+1, id+"|")
		}
	}
	if len(where) == 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT release_key, payload FROM debrid_payloads
WHERE (`+strings.Join(where, " OR ")+`)`+and, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return err
		}
		for _, id := range releaseIDs {
			if key != id && !strings.HasPrefix(key, id+"|") {
				continue
			}
			p, err := DecodePayload([]byte(raw))
			if err := each(id, p, err); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}
