package arrdownload

import (
	"context"
	"database/sql"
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

// SentNZB is a download from Usenet that Ether gave a server.
type SentNZB struct{ job Job }

// Sent is the download id of a connection, nil if Ether did not send it. Whether the server has
// removed it since does not matter. Nil it is too if the same id stood for another NZB at some
// time, by the links that each download got for good: nobody can tell then which one a file was.
func (s *Service) Sent(ctx context.Context, conn, id string) (*SentNZB, error) {
	if !strings.HasPrefix(id, usenetIDPrefix) {
		return nil, nil
	}
	job, err := scanJob(s.DB.QueryRowContext(ctx, jobSelect+` AND protocol=? AND id=?`, conn, core.ProtocolUsenet, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT descriptor FROM arr_download_streams WHERE connection_id=? AND protocol=? AND id=?`, conn, core.ProtocolUsenet, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := map[vault.Key]bool{}
	for rows.Next() {
		var data string
		var rel core.Release
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(data), &rel) != nil {
			return nil, nil
		}
		keys[vault.KeyOf(rel)] = true
	}
	for _, f := range job.Files {
		keys[vault.KeyOf(f.Release)] = true
	}
	if err := rows.Err(); err != nil || len(keys) != 1 || keys[""] {
		return nil, err
	}
	return &SentNZB{job}, nil
}

// File is the release that the server imported from path, with the target that names its file in
// the NZB. The server can have the folder under another name than Ether.
func (d *SentNZB) File(path string) (rel core.Release, ok bool) {
	path = strings.ReplaceAll(path, "\\", "/")
	i := slices.IndexFunc(d.job.Files, func(f File) bool {
		return strings.HasSuffix(path, "/"+d.job.ID+"/"+d.job.Name+"/"+filepath.ToSlash(streamFilename(f.Name)))
	})
	if i < 0 {
		return rel, false
	}
	return d.job.Files[i].Release, true
}
