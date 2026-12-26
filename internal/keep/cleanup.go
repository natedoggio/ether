package keep

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// An account clean-up removes what nothing uses. ItemsProtected answers for the items
// Keep holds or adds, and for every automatic removal too. This file has the rest, for a
// clean-up alone: the torrents that Keep names without an item, by their hash. A new
// record that names a torrent some title is to have, or may go back to, belongs in one
// of the two; TestTorrentsOfEveryRecord lists them.

// cleanupStep has the indexes that let a clean-up ask about one torrent.
const cleanupStep = 62

// CleanupStep is the version of Keep's schema a clean-up needs. Its indexes are built
// after readiness, and a clean-up is refused until then.
const CleanupStep = cleanupStep

func init() {
	store.Register("keep", cleanupStep, `CREATE INDEX keep_jobs_failed_pick ON keep_jobs(keep_id,title_key,id) WHERE status='failed' AND reason='picked';
CREATE INDEX keep_replaced_content ON keep_replaced(content_key) WHERE protocol='torrent';`)
}

// reTorrent finds the torrents a record names, whatever shape it has: a release picked or
// put back (Pick), one a search found (WithAnswer), what the feeds brought and the record
// beside it (fedOffer.Was), the release an automatic job goes on with (match.Resume), and
// the copies of a title that is imported (ImportTitle). A shape nobody knows here is read
// as well.
var reTorrent = regexp.MustCompile(`(?i)\b[0-9a-f]{40}\b`)

// wantedSQL are the records that name a torrent some title is to have: those of the open
// jobs, and a pick that failed, which stays the title's until a person clears it. Those that
// an import names are LookedFor's to tell, which reads each of its records once.
//
// A pass of a job writes down which torrents on an account it may still bind ("waits",
// match.Resume), as far as it saw them. What the job noted of its releases counts beside
// that (mayWait).
const wantedSQL = `SELECT resume_release,attempts FROM keep_jobs WHERE status IN ('queued','running','waiting')
 UNION ALL SELECT resume_release,'' FROM keep_jobs j WHERE ` + failedPick

// failedPick is a job j whose release a person picked and that waits for that person now.
const failedPick = `status='failed' AND reason='picked' AND id=(SELECT MAX(id) FROM keep_jobs WHERE keep_id=j.keep_id AND title_key=j.title_key)`

// mayWait are the torrents that a job could wait for by what it noted of its releases
// (Job.Attempts): those it last saw as unfinished, or could not read. seen are all others
// that stand there, whatever became of them. The job can come back to one, and may have
// found it in a way that its name does not tell, such as an indexer's ID.
func mayWait(notes []byte) (out, seen []string) {
	if len(notes) == 0 {
		return nil, nil
	}
	var attempts []Attempt
	if json.Unmarshal(notes, &attempts) != nil {
		return reTorrent.FindAllString(string(notes), -1), nil
	}
	last := map[string]string{}
	for _, a := range attempts {
		last[strings.ToLower(a.Content)] = a.Outcome
	}
	for hash, outcome := range last {
		switch outcome {
		case "pending", "missing", "unreadable":
			out = append(out, hash)
		default:
			seen = append(seen, hash)
		}
	}
	return out, seen
}

// WantedTorrents are those of hashes that wantedSQL names, and seen the others that a search
// of an open job looked at. Nothing finds a record by its torrent: all are gone through, and
// for one torrent only those that name it are read. The database would take longer to look
// through them.
func (s *Store) WantedTorrents(ctx context.Context, hashes []string) (wanted, seen map[string]bool, err error) {
	asked := make(map[string]bool, len(hashes))
	one := ""
	for _, hash := range hashes {
		if one = strings.ToLower(hash); one != "" {
			asked[one] = true
		}
	}
	wanted, seen = map[string]bool{}, map[string]bool{}
	if len(asked) == 0 {
		return wanted, seen, nil
	}
	var lower []byte
	names := func(text []byte) bool {
		if len(hashes) != 1 {
			return true
		}
		lower = lowered(lower, text) // a Sonarr or Radarr writes one in capitals
		return bytes.Contains(lower, []byte(one))
	}
	take := func(in map[string]bool, found []string) {
		for _, hash := range found {
			if hash = strings.ToLower(hash); asked[hash] {
				in[hash] = true
			}
		}
	}
	err = s.each(ctx, wantedSQL, func(rows *sql.Rows) error {
		var record, notes sql.RawBytes
		if err := rows.Scan(&record, &notes); err != nil {
			return err
		}
		if names(record) {
			take(wanted, reTorrent.FindAllString(string(record), -1))
		}
		if names(notes) {
			waits, looked := mayWait(notes)
			take(wanted, waits)
			take(seen, looked)
		}
		return nil
	})
	for hash := range wanted {
		delete(seen, hash)
	}
	return wanted, seen, err
}

// lowered is text with small Latin letters, written over buf.
func lowered(buf, text []byte) []byte {
	buf = buf[:0]
	for _, c := range text {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf = append(buf, c)
	}
	return buf
}

func leftSQL(n int) string {
	in := `content_key IN (` + store.Placeholders(n) + `)`
	return `SELECT content_key FROM keep_holds h WHERE protocol='torrent' AND ` + in + ` AND NOT EXISTS(SELECT 1 FROM keep_bindings b WHERE b.hold_id=h.id)
 UNION SELECT content_key FROM keep_replaced WHERE protocol='torrent' AND ` + in
}

// LeftTorrents are those of hashes that a title held once and none holds now: a hold that
// is left with its routes, and a copy that was replaced by a better one, which a person or
// a repair may go back to.
func (s *Store) LeftTorrents(ctx context.Context, hashes []string) (map[string]bool, error) {
	out := map[string]bool{}
	for part := range slices.Chunk(hashes, 200) {
		if err := s.each(ctx, leftSQL(len(part)), func(rows *sql.Rows) error {
			var hash string
			err := rows.Scan(&hash)
			out[hash] = true
			return err
		}, slices.Concat(anys(part), anys(part))...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ImportState is how far an import is that is not done.
type ImportState string

const (
	ImportIsRead  ImportState = "reading" // a person can stop it, as the next two
	ImportIsReady ImportState = "ready"   // it waits for the confirmation, and is forgotten after a week
	ImportRuns    ImportState = "running" // it looks for the copies
	ImportEnds    ImportState = "ending"  // it was stopped, and binds what it kept by then once Keep is on
)

// ImportUnderWay is an import and the connection it is from.
type ImportUnderWay struct {
	Source string
	State  ImportState
}

// Importing are the imports that may still find a title's copy on an account. One knows
// many by a name or a link alone, and those it has not read yet not at all, so meanwhile
// any item can be one of them. A title nothing of which was there, or whose copies could
// not be bound (ImportMissing), is protected by its torrents and its names (LookedFor), and a
// collection (ImportCollecting) has none. An
// import that nobody confirmed is over after a week (importOver), also while Keep is off and
// nobody forgets it.
func (s *Store) Importing(ctx context.Context) ([]ImportUnderWay, error) {
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	var out []ImportUnderWay
	err = s.each(ctx, `SELECT source,MIN(step),MIN(CASE WHEN step=? AND detail LIKE '%"stopped":true%' THEN 1 ELSE 0 END) FROM keep_imports
 WHERE step NOT IN (?,?,?,?) AND NOT `+importOver+` GROUP BY source ORDER BY source`, func(rows *sql.Rows) error {
		var i ImportUnderWay
		var step, stopped int
		err := rows.Scan(&i.Source, &step, &stopped)
		switch {
		case stopped == 1:
			i.State = ImportEnds
		case step < ImportReady:
			i.State = ImportIsRead
		case step == ImportReady:
			i.State = ImportIsReady
		default:
			i.State = ImportRuns
		}
		out = append(out, i)
		return err
	}, append([]any{ImportKept, ImportMissing, ImportCollecting, ImportGivenUp, ImportLibrary}, overBy(now)...)...)
	return out, err
}

// ImportNames reports whether an import that is not done with a title (as with ImportMissing)
// could still take its copy from this torrent. It finds one by the torrent, or by a name and the
// very size of a file. The name can be of any folder there and is not asked about: a file of such
// a size is enough. files are the sizes of the torrent's files; none if nobody knows them, and
// then it can have any.
func (s *Store) ImportNames(ctx context.Context, hash string, files []int64) (named bool, err error) {
	err = s.each(ctx, `SELECT LOWER(detail) LIKE ?,detail FROM keep_imports WHERE step<>?`, func(rows *sql.Rows) error {
		var hashed bool
		var detail sql.RawBytes
		if named {
			return nil
		}
		err := rows.Scan(&hashed, &detail)
		named = hashed || namesSize(detail, files)
		return err
	}, "%"+strings.ToLower(hash)+"%", ImportKept)
	return named, err
}

// namesSize reports whether the record of an import has one of these sizes, or any if there are
// none. It reads the text: to decode all records takes too long where this is asked, with the
// database's one writer held. In a text of the record itself a quote has a backslash before it.
func namesSize(detail []byte, files []int64) bool {
	for {
		_, rest, found := bytes.Cut(detail, []byte(`"size":`))
		if !found {
			return false
		}
		var size int64
		for detail = rest; len(detail) > 0 && detail[0] >= '0' && detail[0] <= '9'; detail = detail[1:] {
			size = size*10 + int64(detail[0]-'0')
		}
		if size > 0 && (len(files) == 0 || slices.Contains(files, size)) {
			return true
		}
	}
}
