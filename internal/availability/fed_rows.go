package availability

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// FedRows is the component that keeps what a feed brought as it was brought,
// apart from what only a cached search did, with the keys it is found by, and
// the hashes of private torrents for good. A server whose binary does not know
// it writes rows without a mark and without keys: they count as a feed's and get
// their keys from the worker (keyRows), as those from before the update do. Until
// all have them, what feeds brought is not known (FedRows), no feed is polled, no
// search writes over such a row and none is pruned: it can be the only one that says
// that a torrent is private.
const (
	FedRows = "availability_fed_rows"
	// FedRowsStep is the version a server has to know: the columns and tables.
	FedRowsStep = 1
)

func init() {
	// feed_searched is 1 for a row that only a cached search brought. feed_keys
	// is the version of the rules (releaseparse.FeedKeyRules) its keys were made
	// by, 0 for none. feed_first_at is when a feed listed the row first, which does
	// not change when it lists it again; of a row from before it is seen_at.
	store.RegisterAfter(FedRows, "availability")
	tables := func(rowid string) string {
		return `
ALTER TABLE availability_feed_items ADD COLUMN feed_searched INTEGER NOT NULL DEFAULT 0;
ALTER TABLE availability_feed_items ADD COLUMN feed_keys INTEGER NOT NULL DEFAULT 0;
ALTER TABLE availability_feed_items ADD COLUMN feed_first_at BIGINT NOT NULL DEFAULT 0;
CREATE TABLE availability_feed_keys (
 key TEXT NOT NULL, id TEXT NOT NULL, source_id TEXT NOT NULL,
 PRIMARY KEY(key,id,source_id),
 FOREIGN KEY(id,source_id) REFERENCES availability_feed_items(id,source_id) ON DELETE CASCADE
)` + rowid + `;
CREATE INDEX availability_feed_keys_row ON availability_feed_keys(id,source_id);
CREATE TABLE availability_private_hashes (hash TEXT NOT NULL PRIMARY KEY, seen_at BIGINT NOT NULL)` + rowid + `;`
	}
	store.Register(FedRows, FedRowsStep, tables(" WITHOUT ROWID"))
	store.RegisterDialect(FedRows, FedRowsStep, store.Postgres, tables(""))
	store.Register(FedRows, 2, `
CREATE INDEX availability_feed_items_first ON availability_feed_items(feed_first_at,id,source_id) WHERE feed_searched=0;
CREATE INDEX availability_feed_items_kind ON availability_feed_items(feed_searched,seen_at);
CREATE INDEX availability_feed_items_unkeyed ON availability_feed_items(feed_keys,seen_at) WHERE feed_searched=0;`)
}

// retainedRows is how many rows that feeds brought are kept: what ten busy feeds of
// 2,000 releases a day bring in the seven days for which Keep offers a release, for a row
// that goes sooner is lost to every title it is for. searchedRows is how many beside them
// that only a cached search did.
const (
	retainedRows = 150_000
	searchedRows = 30_000
)

const feedItemInsert = `INSERT INTO availability_feed_items(id,source_id,generation,match_title,payload,seen_at,policy_digest`

const feedItemUpdate = ` ON CONFLICT(id,source_id) DO UPDATE SET generation=excluded.generation,match_title=excluded.match_title,payload=CASE WHEN availability_feed_items.policy_digest=excluded.policy_digest THEN availability_feed_items.payload ELSE excluded.payload END,seen_at=excluded.seen_at,policy_digest=excluded.policy_digest`

// feedItemPlain stores a row as long as an upgrade has not built the columns.
const feedItemPlain = feedItemInsert + `) VALUES(?,?,?,?,?,?,?)` + feedItemUpdate

// Each of these statements finds its rows by an index, and one that is given rows
// looks them up one by one (TestFedRowPlans). A plus before a column keeps SQLite
// from walking the index of that column instead, through all rows that fit it.
const (
	unkeyedOneSQL = `SELECT feed_keys FROM availability_feed_items WHERE feed_searched=0 AND feed_keys<? ORDER BY feed_keys LIMIT 1`
	unkeyedSQL    = `SELECT id,source_id,policy_digest,payload FROM availability_feed_items WHERE feed_searched=0 AND feed_keys<? ORDER BY feed_keys DESC,seen_at DESC LIMIT ?`
	expiredSQL    = `SELECT id,source_id,seen_at FROM availability_feed_items WHERE seen_at<?`
	overLimitSQL  = `SELECT id,source_id,seen_at FROM availability_feed_items WHERE feed_searched=? ORDER BY seen_at DESC LIMIT 2147483647 OFFSET ?`
)

// feedKeysOfSQL is for n rows, dropKeysSQL for n keys of rows, setKeyedSQL for n
// rows with their digest, and deleteRowsSQL for n rows that are still as they
// were: not listed again, and of the kind.
func feedKeysOfSQL(n int) string {
	return `WITH given(id,source_id) AS (VALUES ` + values(n, `(?,?)`) + `)
 SELECT k.id,k.source_id,k.key FROM given CROSS JOIN availability_feed_keys k WHERE k.id=given.id AND k.source_id=given.source_id`
}

func dropKeysSQL(n int) string {
	return `DELETE FROM availability_feed_keys WHERE (key,id,source_id) IN (VALUES ` + values(n, `(?,?,?)`) + `)`
}

func setKeyedSQL(n int) string {
	rules := strconv.Itoa(releaseparse.FeedKeyRules)
	return `WITH given(id,source_id,digest) AS (VALUES ` + values(n, `(?,?,?)`) + `)
 UPDATE availability_feed_items SET feed_keys=` + rules + `,feed_first_at=CASE WHEN feed_first_at=0 THEN seen_at ELSE feed_first_at END FROM given
 WHERE availability_feed_items.id=given.id AND availability_feed_items.source_id=given.source_id AND policy_digest=given.digest AND +feed_searched=0 AND +feed_keys<` + rules + `
 RETURNING availability_feed_items.id,availability_feed_items.source_id`
}

func deleteRowsSQL(n int) string {
	return `DELETE FROM availability_feed_items WHERE (id,source_id) IN (VALUES ` + values(n, `(?,?)`) + `) AND +seen_at<=? AND +feed_searched BETWEEN ? AND ?`
}

// lockRowsSQL takes n rows in the one order in which all writers take them, that
// of their bytes. Only PostgreSQL has writers beside each other.
func lockRowsSQL(n int) string {
	return `WITH given(id,source_id) AS (VALUES ` + values(n, `(?,?)`) + `)
 SELECT f.id FROM given CROSS JOIN availability_feed_items f WHERE f.id=given.id AND f.source_id=given.source_id ORDER BY f.id COLLATE "C",f.source_id COLLATE "C" FOR UPDATE OF f`
}

// fedRowsSQL reads a page of the rows that have one of n keys. What the keys lead
// to is taken together first: with the limit in view PostgreSQL could walk all
// rows in their order instead, looking for the keys.
func fedRowsSQL(n int) string {
	return `WITH hits AS MATERIALIZED (SELECT id,source_id FROM availability_feed_keys WHERE key IN (` + store.Placeholders(n) + `)),
 page AS MATERIALIZED (SELECT DISTINCT id,source_id FROM hits WHERE (id,source_id)>(?,?) ORDER BY id,source_id LIMIT ?)
 SELECT f.id,f.source_id,f.generation,f.feed_first_at,f.payload FROM page CROSS JOIN availability_feed_items f WHERE f.id=page.id AND f.source_id=page.source_id ORDER BY f.id,f.source_id`
}

// lockRows takes the rows of a page before a statement writes them in an order of
// its own.
func lockRows(ctx context.Context, tx *sql.Tx, d store.Dialect, rows []core.FeedPlace) error {
	if d != store.Postgres || len(rows) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, lockRowsSQL(len(rows)), placeArgs(rows)...)
	return err
}

func placeArgs(rows []core.FeedPlace) []any {
	args := make([]any, 0, 2*len(rows))
	for _, p := range rows {
		args = append(args, p.ID, p.Source)
	}
	return args
}

type feedRow struct {
	id, name, raw, digest string
	keys                  []string
	seen, first           int64 // first: 0 for a search's
}

// writeFeedRows stores rows of different IDs, in the order of these, as a feed or
// a cached search brought them, with the keys of what a feed did. A search leaves
// alone what a feed brought, except from the source as it was before its settings
// changed, which nobody uses any more.
func writeFeedRows(ctx context.Context, tx *sql.Tx, f core.ReleaseFeed, rows []feedRow, fed bool) error {
	mark, first, onlyIf := `0,`+strconv.Itoa(releaseparse.FeedKeyRules), `CASE WHEN availability_feed_items.feed_searched=1 THEN excluded.feed_first_at WHEN availability_feed_items.feed_first_at=0 THEN availability_feed_items.seen_at ELSE availability_feed_items.feed_first_at END`, ``
	if !fed {
		mark, first, onlyIf = `1,0`, `0`, ` WHERE availability_feed_items.feed_searched=1 OR availability_feed_items.feed_keys>0 AND availability_feed_items.generation<>excluded.generation`
	}
	args := make([]any, 0, 8*len(rows))
	keys := map[core.FeedPlace][]string{}
	for _, row := range rows {
		args = append(args, row.id, f.ID, f.Generation, row.name, row.raw, row.seen, row.digest, row.first)
		keys[core.FeedPlace{ID: row.id, Source: f.ID}] = row.keys
	}
	written, err := places(tx.QueryContext(ctx, feedItemInsert+`,feed_first_at,feed_searched,feed_keys) VALUES `+values(len(rows), `(?,?,?,?,?,?,?,?,`+mark+`)`)+
		feedItemUpdate+`,feed_searched=excluded.feed_searched,feed_keys=excluded.feed_keys,feed_first_at=`+first+onlyIf+` RETURNING id,source_id`, args...))
	if err != nil {
		return err
	}
	return writeFeedKeys(ctx, tx, written, keys)
}

func values(n int, row string) string { return strings.TrimSuffix(strings.Repeat(row+`,`, n), `,`) }

func places(rows *sql.Rows, err error) (out []core.FeedPlace, _ error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p core.FeedPlace
		if err := rows.Scan(&p.ID, &p.Source); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// writeFeedKeys makes keys all that the rows are found by.
func writeFeedKeys(ctx context.Context, tx *sql.Tx, rows []core.FeedPlace, keys map[core.FeedPlace][]string) error {
	if len(rows) == 0 {
		return nil
	}
	stored, err := tx.QueryContext(ctx, feedKeysOfSQL(len(rows)), placeArgs(rows)...)
	if err != nil {
		return err
	}
	defer stored.Close()
	had := map[core.FeedPlace][]string{}
	for stored.Next() {
		var p core.FeedPlace
		var key string
		if err := stored.Scan(&p.ID, &p.Source, &key); err != nil {
			return err
		}
		had[p] = append(had[p], key)
	}
	if err := stored.Err(); err != nil {
		return err
	}
	stored.Close()
	var gone, added []any
	for _, p := range rows {
		for _, key := range had[p] {
			if !slices.Contains(keys[p], key) {
				gone = append(gone, key, p.ID, p.Source)
			}
		}
		for _, key := range keys[p] {
			if !slices.Contains(had[p], key) {
				added = append(added, key, p.ID, p.Source)
			}
		}
	}
	for part := range slices.Chunk(gone, 3*500) {
		if _, err := tx.ExecContext(ctx, dropKeysSQL(len(part)/3), part...); err != nil {
			return err
		}
	}
	for part := range slices.Chunk(added, 3*500) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO availability_feed_keys(key,id,source_id) VALUES `+values(len(part)/3, `(?,?,?)`)+` ON CONFLICT(key,id,source_id) DO NOTHING`, part...); err != nil {
			return err
		}
	}
	return nil
}

// privateHash is the one form a hash is stored in, "" for what is none.
func privateHash(hash string) string {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if len(hash) != 40 && len(hash) != 64 || strings.Trim(hash, "0123456789abcdef") != "" {
		return ""
	}
	return hash
}

// privateOf are the hashes of the private ones among rs.
func privateOf(rs []core.Release) (hashes []string) {
	for _, r := range rs {
		if r.Private {
			hashes = append(hashes, r.TorrentInfoHash())
		}
	}
	return hashes
}

// notePrivate stores which hashes are private torrents', for good: whatever
// becomes of the rows, and whatever else lists the same torrent as public.
func (s *Service) notePrivate(ctx context.Context, hashes []string) error {
	if len(hashes) == 0 {
		return nil
	}
	if ok, err := store.Applied(ctx, s.db, FedRows, FedRowsStep); err != nil || !ok {
		return cmp.Or(err, core.ErrSourceUnavailable)
	}
	var all []string
	for _, hash := range hashes {
		if hash = privateHash(hash); hash != "" {
			all = append(all, hash)
		}
	}
	slices.Sort(all)
	all = slices.Compact(all)
	known, err := s.privateHashes(ctx, all)
	if err != nil {
		return err
	}
	all = slices.DeleteFunc(all, func(hash string) bool { return known[hash] })
	for part := range slices.Chunk(all, 200) {
		args := make([]any, 0, 2*len(part))
		for _, hash := range part {
			args = append(args, hash, s.now().Unix())
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO availability_private_hashes(hash,seen_at) VALUES `+values(len(part), `(?,?)`)+` ON CONFLICT(hash) DO NOTHING`, args...); err != nil {
			return err
		}
	}
	return nil
}

// NoteStoredPrivate has this process know every torrent that a feed called private
// (core.PrivateHashSeen), a page at a time, as many as fit: StoredPrivate finds the
// others. Before the table is built there are none.
func (s *Service) NoteStoredPrivate(ctx context.Context) error {
	if ok, err := store.Applied(ctx, s.db, FedRows, FedRowsStep); err != nil || !ok {
		return err
	}
	for after := ""; ; {
		page, err := hashesOf(s.db.QueryContext(ctx, nextPrivateSQL, after, privatePage))
		if err != nil || !core.NoteStoredPrivateHashes(page) || len(page) < privatePage {
			return err
		}
		after = page[len(page)-1]
	}
}

// StoredPrivate reports whether a feed called the torrent hash private, on any server
// and however long ago. This process knows it from then on.
func (s *Service) StoredPrivate(ctx context.Context, hash string) (bool, error) {
	known, err := s.StoredPrivates(ctx, []string{hash})
	return len(known) > 0, err
}

// StoredPrivates is StoredPrivate for many: those of hashes that are.
func (s *Service) StoredPrivates(ctx context.Context, hashes []string) (map[string]bool, error) {
	var asked []string
	for _, hash := range hashes {
		if hash = privateHash(hash); hash != "" {
			asked = append(asked, hash)
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}
	if ok, err := store.Applied(ctx, s.db, FedRows, FedRowsStep); err != nil || !ok {
		return nil, err
	}
	known, err := s.privateHashes(ctx, asked)
	if err == nil && len(known) > 0 {
		core.NotePrivateHashes(ctx, slices.Collect(maps.Keys(known)))
	}
	return known, err
}

// RunStoredPrivate does NoteStoredPrivate at the start of a server and every hour, for
// what another one's feeds said meanwhile. After an error it tries again in a minute.
func (s *Service) RunStoredPrivate(ctx context.Context) {
	for {
		wait := time.Hour
		if err := s.NoteStoredPrivate(store.WithBackgroundDB(ctx)); err != nil {
			wait = time.Minute
			if !benign(err) {
				s.log.Warn("the stored private torrents cannot be read", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// privatePage is how many hashes NoteStoredPrivate reads at once.
const privatePage = 5000

const nextPrivateSQL = `SELECT hash FROM availability_private_hashes WHERE hash>? ORDER BY hash LIMIT ?`

func privateHashesSQL(n int) string {
	return `SELECT hash FROM availability_private_hashes WHERE hash IN (` + store.Placeholders(n) + `)`
}

// privateHashes are those of hashes, each in its one form, that are stored.
func (s *Service) privateHashes(ctx context.Context, hashes []string) (map[string]bool, error) {
	out := map[string]bool{}
	for part := range slices.Chunk(hashes, 500) {
		stored, err := hashesOf(s.db.QueryContext(ctx, privateHashesSQL(len(part)), anys(part)...))
		if err != nil {
			return nil, err
		}
		for _, hash := range stored {
			out[hash] = true
		}
	}
	return out, nil
}

func hashesOf(rows *sql.Rows, err error) (hashes []string, _ error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		hashes = append(hashes, hash)
	}
	return hashes, rows.Err()
}

func anys(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

const keyedEach = 200 // rows that get their keys in one transaction

// fedBuilt reports whether an upgrade has built all of the component.
func (s *Service) fedBuilt(ctx context.Context) (bool, error) {
	for _, step := range []int{FedRowsStep, 2} {
		if ok, err := store.Applied(ctx, s.db, FedRows, step); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// fedReady reports whether every row that counts as a feed's has its keys.
func (s *Service) fedReady(ctx context.Context) (bool, error) {
	if ok, err := s.fedBuilt(ctx); err != nil || !ok {
		return false, err
	}
	var older int
	err := s.db.QueryRowContext(ctx, unkeyedOneSQL, releaseparse.FeedKeyRules).Scan(&older)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return false, err
}

// keyRows gives keys to all rows that have none, or by older rules: those from
// before the update and those an older server stored. Nobody can tell any more
// which of them a feed brought, so all count as that. Which are private is noted
// first. One that cannot be read is marked as done and is found by nothing. ready
// says that there are no others.
func (s *Service) keyRows(ctx context.Context) (ready bool, err error) {
	if ok, err := s.fedBuilt(ctx); err != nil || !ok {
		return false, err
	}
	unread := 0
	defer func() {
		if unread > 0 {
			s.log.Warn("some retained releases cannot be read", "rows", unread)
		}
	}()
	for ctx.Err() == nil {
		page, digests, keys, private, bad, err := s.unkeyedRows(ctx)
		if err != nil || len(page) == 0 {
			return err == nil, err
		}
		unread += bad
		if err := s.notePrivate(ctx, private); err != nil {
			return false, err
		}
		if err := store.RunBackgroundTx(ctx, s.db, func(tx *sql.Tx) error {
			if err := lockRows(ctx, tx, store.DialectOf(s.db), page); err != nil {
				return err
			}
			// Not those that were written meanwhile.
			done, err := places(tx.QueryContext(ctx, setKeyedSQL(len(page)), digests...))
			if err != nil {
				return err
			}
			return writeFeedKeys(ctx, tx, done, keys)
		}); err != nil {
			return false, err
		}
	}
	return false, ctx.Err()
}

// unkeyedRows are some rows without keys, their IDs, sources and digests one after
// the other, the keys they should have, the private hashes among them and how many
// cannot be read.
func (s *Service) unkeyedRows(ctx context.Context) (page []core.FeedPlace, digests []any, keys map[core.FeedPlace][]string, private []string, unread int, err error) {
	rows, err := s.db.QueryContext(ctx, unkeyedSQL, releaseparse.FeedKeyRules, keyedEach)
	if err != nil {
		return nil, nil, nil, nil, 0, err
	}
	defer rows.Close()
	keys = map[core.FeedPlace][]string{}
	for rows.Next() {
		var p core.FeedPlace
		var digest, raw string
		if err := rows.Scan(&p.ID, &p.Source, &digest, &raw); err != nil {
			return nil, nil, nil, nil, 0, err
		}
		page, digests = append(page, p), append(digests, p.ID, p.Source, digest)
		r, err := s.decode(raw)
		if err != nil {
			unread++
			continue
		}
		if keys[p] = releaseparse.FeedKeys(r); r.Private {
			private = append(private, r.TorrentInfoHash())
		}
	}
	return page, digests, keys, private, unread, rows.Err()
}

// WatchesFeeds reports whether the household watches any feed now.
func (s *Service) WatchesFeeds() bool { return len(s.watchedFeeds()) > 0 }

// watchedFeeds are those, by their IDs: the polled ones, while it watches at all.
func (s *Service) watchedFeeds() map[string]core.ReleaseFeed {
	feeds := map[string]core.ReleaseFeed{}
	if s.cfg().Availability.Monitor {
		for _, f := range s.PolledFeeds() {
			feeds[f.ID] = f
		}
	}
	return feeds
}

// FedRows are up to n rows that feeds brought and that have one of the keys
// (releaseparse.TitleFeedKeys), after a place and in no order that means
// anything, and the place to go on from, nil at the end. Only rows of sources
// that are in use now as they are set are among them. A torrent that was ever
// private is so here, whoever lists it. No request is made. Before every old row
// has its keys it is not known what there is, and the error says so.
func (s *Service) FedRows(ctx context.Context, keys []string, after *core.FeedPlace, n int) (out []core.FedRelease, next *core.FeedPlace, err error) {
	if after == nil {
		if ok, err := s.fedReady(ctx); err != nil || !ok {
			return nil, nil, cmp.Or(err, core.ErrSourceUnavailable)
		}
	}
	feeds := s.watchedFeeds()
	if len(keys) == 0 || len(feeds) == 0 {
		return nil, nil, nil
	}
	if after == nil {
		after = &core.FeedPlace{}
	}
	rows, err := s.db.QueryContext(ctx, fedRowsSQL(len(keys)), append(anys(keys), after.ID, after.Source, n)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	read, unread := 0, 0
	var hashes []string
	for rows.Next() {
		var id, source, generation, raw string
		var first int64
		if err := rows.Scan(&id, &source, &generation, &first, &raw); err != nil {
			return nil, nil, err
		}
		read, next = read+1, &core.FeedPlace{ID: id, Source: source}
		f, ok := feeds[source]
		if !ok || f.Generation != generation {
			continue
		}
		r, err := s.decode(raw)
		if err != nil {
			unread++
			continue
		}
		r.Protocol, r.IndexerID = cmp.Or(r.Protocol, f.Protocol), source
		if hash := privateHash(r.TorrentInfoHash()); hash != "" {
			hashes = append(hashes, hash)
		}
		out = append(out, core.FedRelease{Release: r, First: time.Unix(first, 0)})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows.Close()
	if read < n {
		next = nil
	}
	if unread > 0 {
		s.log.Warn("some retained releases cannot be read", "rows", unread)
	}
	private, err := s.privateHashes(ctx, hashes)
	if err != nil {
		return nil, nil, err
	}
	for i := range out {
		if r := &out[i].Release; private[privateHash(r.TorrentInfoHash())] {
			r.Private = true
		}
	}
	return out, next, nil
}

// pruneFeedRows deletes the rows that are older than cutoff and what is over the
// limit of each kind, the oldest first.
func (s *Service) pruneFeedRows(ctx context.Context, cutoff int64) (pruned bool, err error) {
	if ok, err := s.fedReady(ctx); err != nil || !ok {
		return false, err
	}
	pruned, err = s.deleteFeedRows(ctx, 0, 1, expiredSQL, cutoff)
	for searched := 0; err == nil && searched <= 1; searched++ {
		var over bool
		limit := s.rowLimit
		if searched == 1 {
			limit = s.searchedLimit
		}
		over, err = s.deleteFeedRows(ctx, searched, searched, overLimitSQL, searched, limit)
		pruned = pruned || over
	}
	return pruned, err
}

// deleteFeedRows deletes the rows that query finds, in parts. One that was listed
// again meanwhile, or is of another kind now, stays.
func (s *Service) deleteFeedRows(ctx context.Context, from, to int, query string, args ...any) (some bool, err error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var gone []core.FeedPlace
	var last int64
	for rows.Next() {
		var p core.FeedPlace
		var seen int64
		if err := rows.Scan(&p.ID, &p.Source, &seen); err != nil {
			return false, err
		}
		gone, last = append(gone, p), max(last, seen)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	rows.Close()
	slices.SortFunc(gone, func(a, b core.FeedPlace) int {
		return cmp.Or(strings.Compare(a.ID, b.ID), strings.Compare(a.Source, b.Source))
	})
	for part := range slices.Chunk(gone, 500) {
		if err := store.RunBackgroundTx(ctx, s.db, func(tx *sql.Tx) error {
			if err := lockRows(ctx, tx, store.DialectOf(s.db), part); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, deleteRowsSQL(len(part)), append(placeArgs(part), last, from, to)...)
			return err
		}); err != nil {
			return true, err
		}
	}
	return len(gone) > 0, nil
}

// broughtSQL is whether a feed listed a row first since a time. fedSinceSQL is a
// page of those after a mark, with a line for each key.
const (
	broughtSQL  = `SELECT EXISTS(SELECT 1 FROM availability_feed_items WHERE feed_searched=0 AND feed_first_at>=?)`
	fedSinceSQL = `WITH page AS MATERIALIZED (SELECT id,source_id,feed_first_at FROM availability_feed_items
 WHERE feed_searched=0 AND feed_first_at>=? AND (feed_first_at,id,source_id)>(?,?,?) ORDER BY feed_first_at,id,source_id LIMIT ?)
 SELECT page.id,page.source_id,page.feed_first_at,COALESCE(k.key,'') FROM page LEFT JOIN availability_feed_keys k ON k.id=page.id AND k.source_id=page.source_id
 ORDER BY page.feed_first_at,page.id,page.source_id`
)

// FedSince are up to n rows that feeds listed for the first time after a mark, in
// that order, with their keys. It is by the clock of the server that stored them,
// and a transaction with an earlier time can commit later: who goes on from the
// last one has to go back a little.
func (s *Service) FedSince(ctx context.Context, after core.FeedMark, n int) (out []core.FeedNews, err error) {
	if ok, err := s.fedReady(ctx); err != nil || !ok {
		return nil, cmp.Or(err, core.ErrSourceUnavailable)
	}
	first := after.First.Unix()
	rows, err := s.db.QueryContext(ctx, fedSinceSQL, first, first, after.ID, after.Source, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p core.FeedPlace
		var key string
		if err := rows.Scan(&p.ID, &p.Source, &first, &key); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].FeedPlace != p {
			out = append(out, core.FeedNews{FeedMark: core.FeedMark{First: time.Unix(first, 0), FeedPlace: p}})
		}
		if row := &out[len(out)-1]; key != "" {
			row.Keys = append(row.Keys, key)
		}
	}
	return out, rows.Err()
}

// tellBrought tells that feeds listed something new since a time, if they did.
func (s *Service) tellBrought(ctx context.Context, since int64) error {
	if s.d.FeedsBrought == nil {
		return nil
	}
	var brought bool
	if err := s.db.QueryRowContext(ctx, broughtSQL, since).Scan(&brought); err != nil || !brought {
		return err
	}
	s.d.FeedsBrought(ctx)
	return nil
}
