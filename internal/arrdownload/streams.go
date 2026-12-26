package arrdownload

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	store.Register("arr_download", 5, `ALTER TABLE arr_download_jobs ADD COLUMN pin_generation BIGINT NOT NULL DEFAULT -1;`)
	const schema = `
CREATE TABLE arr_download_streams (
 connection_id TEXT NOT NULL, protocol TEXT NOT NULL, id TEXT NOT NULL,
 stream_index BIGINT NOT NULL, descriptor TEXT NOT NULL,
 PRIMARY KEY(connection_id, protocol, id, stream_index)
);
`
	// Preserve the original URL index for every file in the last known
	// descriptor list, including jobs Arr already removed from history.
	store.Register("arr_download", 4, schema+`
INSERT INTO arr_download_streams(connection_id,protocol,id,stream_index,descriptor)
SELECT j.connection_id,j.protocol,j.id,CAST(f.key AS INTEGER),json_extract(f.value,'$.Release')
FROM arr_download_jobs j CROSS JOIN json_each(j.files) f
WHERE f.type='object' AND json_type(f.value,'$.Release')='object';
`)
	store.RegisterDialect("arr_download", 4, store.Postgres, schema+`
INSERT INTO arr_download_streams(connection_id,protocol,id,stream_index,descriptor)
SELECT j.connection_id,j.protocol,j.id,f.ordinality-1,CAST(f.value->'Release' AS TEXT)
FROM arr_download_jobs j CROSS JOIN LATERAL
 jsonb_array_elements(CASE WHEN jsonb_typeof(CAST(j.files AS jsonb))='array'
                          THEN CAST(j.files AS jsonb) ELSE '[]'::jsonb END) WITH ORDINALITY AS f(value, ordinality)
WHERE jsonb_typeof(f.value->'Release')='object';
`)
}

// usenetIDPrefix is what the id of every download from Usenet begins with, as SABnzbd has it.
const usenetIDPrefix = "SABnzbd_nzo_"

func (s *Service) nextStreamIndex(ctx context.Context, conn, protocol, id string) (int, error) {
	var index int
	err := s.DB.QueryRowContext(ctx, `SELECT COALESCE((
 SELECT stream_index+1 FROM arr_download_streams
 WHERE connection_id=? AND protocol=? AND id=? ORDER BY stream_index DESC LIMIT 1
),0)`, conn, protocol, id).Scan(&index)
	return index, err
}

// Each fresh completion uses new stream indexes. Save those immutable
// descriptors and the current history entry together.
func (s *Service) saveCompleted(ctx context.Context, conn, protocol, root string, job Job, firstIndex int) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	vaultRefs := map[vault.Key]struct{}{}
	for i, file := range job.Files {
		if key := vault.KeyOf(file.Release); key != "" {
			vaultRefs[key] = struct{}{}
		}
		data, err := json.Marshal(file.Release)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO arr_download_streams(connection_id,protocol,id,stream_index,descriptor)
 VALUES(?,?,?,?,?)`, conn, protocol, job.ID, firstIndex+i, string(data)); err != nil {
			return err
		}
	}
	keys := make([]vault.Key, 0, len(vaultRefs))
	for key := range vaultRefs {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if err := vault.RetainArrStream(ctx, tx, key); err != nil {
			return err
		}
	}
	if err := saveJob(ctx, tx, conn, protocol, root, job); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE arr_download_jobs SET pin_generation=?
 WHERE connection_id=? AND protocol=? AND id=?`, firstIndex, conn, protocol, job.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// Apply pending pins only after the descriptor and history transaction commits.
// A repeat grab can finish a pin operation interrupted after that commit.
func (s *Service) applyPendingPin(ctx context.Context, conn, protocol string, job Job) {
	var generation int
	if err := s.DB.QueryRowContext(ctx, `SELECT pin_generation FROM arr_download_jobs
 WHERE connection_id=? AND protocol=? AND id=? AND failure='' AND removed=0`,
		conn, protocol, job.ID).Scan(&generation); err != nil || generation < 0 {
		return
	}
	if err := s.Source.Pin(ctx, conn, job.Files); err != nil {
		slog.Warn("Could not apply preferred release from Arr download", "connection", conn, "err", err)
		return
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE arr_download_jobs SET pin_generation=-1
 WHERE connection_id=? AND protocol=? AND id=? AND pin_generation=?`, conn, protocol, job.ID, generation); err != nil {
		slog.Warn("Could not clear pending Arr preferred release", "connection", conn, "err", err)
	}
}

func (s *Service) release(ctx context.Context, conn, id string, index int) (core.Release, error) {
	protocol := core.ProtocolTorrent
	if strings.HasPrefix(id, usenetIDPrefix) {
		protocol = core.ProtocolUsenet
	}
	var data string
	err := s.DB.QueryRowContext(ctx, `SELECT descriptor FROM arr_download_streams
 WHERE connection_id=? AND protocol=? AND id=? AND stream_index=?`, conn, protocol, id, index).Scan(&data)
	var rel core.Release
	if err != nil || json.Unmarshal([]byte(data), &rel) != nil {
		return core.Release{}, errors.New("Grabbed release not found")
	}
	return rel, nil
}

// SentNZBs are the downloads from Usenet that Ether gave a server, also those that this has removed
// since.
type SentNZBs struct {
	keys map[string][]vault.Key
	jobs map[string]Job
}

// Sent are those of a connection.
func (s *Service) Sent(ctx context.Context, conn string) (*SentNZBs, error) {
	out := &SentNZBs{map[string][]vault.Key{}, map[string]Job{}}
	rows, err := s.DB.QueryContext(ctx, `SELECT id,descriptor FROM arr_download_streams WHERE connection_id=? AND protocol=? ORDER BY id,stream_index`, conn, core.ProtocolUsenet)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, data string
		var rel core.Release
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(data), &rel) != nil {
			continue
		}
		if key := vault.KeyOf(rel); key != "" && !slices.Contains(out.keys[id], key) {
			out.keys[id] = append(out.keys[id], key)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	jobs, err := s.DB.QueryContext(ctx, jobSelect+` AND protocol=?`, conn, core.ProtocolUsenet)
	if err != nil {
		return nil, err
	}
	defer jobs.Close()
	for jobs.Next() {
		job, err := scanJob(jobs)
		if err != nil {
			return nil, err
		}
		out.jobs[job.ID] = job
	}
	return out, jobs.Err()
}

// NZBs are the stored ones that ever had this download id.
func (s *SentNZBs) NZBs(id string) []vault.Key { return s.keys[id] }

// File is the release that the server imported from path of a download, with the target that names
// its file in the NZB. The server can have the folder under another name than Ether. None if the id
// stood for another NZB at some time: nobody can tell then which one the file was from.
func (s *SentNZBs) File(id, path string) (rel core.Release, ok bool) {
	path = strings.ReplaceAll(path, "\\", "/")
	job := s.jobs[id]
	i := slices.IndexFunc(job.Files, func(f File) bool {
		return strings.HasSuffix(path, "/"+job.ID+"/"+job.Name+"/"+filepath.ToSlash(streamFilename(f.Name)))
	})
	if i < 0 || len(s.keys[id]) != 1 || vault.KeyOf(job.Files[i].Release) != s.keys[id][0] {
		return rel, false
	}
	return job.Files[i].Release, true
}
