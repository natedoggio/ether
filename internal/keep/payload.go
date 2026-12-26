package keep

import (
	"cmp"
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

// frameProof lives only between reading the file and publishing the
// binding. The transaction compares it with the locked record.
type frameProof struct {
	key, path string
	size, crc int64 // crc: of the stored record that was read
	// Of an NZB, the file's place in the layout and its checksum
	// (vault.FileSum), which is what the binding is proven by from then on:
	// a play may write the record anew without a change to the file.
	nzb    bool
	member int
	sum    int64
}

// stored is what the binding keeps of the proof (payload_crc).
func (p *frameProof) stored() int64 {
	if p.nzb {
		return p.sum
	}
	return p.crc
}

// DescribedBy reports whether the file of an NZB was proven to be the one with this
// description (vault.FileSum).
func (b Binding) DescribedBy(sum int64) bool {
	return b.proof != nil && b.proof.nzb && b.proof.sum == sum
}

// CoveredBy requires one unambiguous match for the bound file: of a torrent
// in its file list, of an NZB among the files its layout names.
func (b Binding) CoveredBy(rec *vault.Record, key vault.Key) bool {
	if rec == nil || rec.Key != key || recordKey(rec) != key || b.FilePath == "" || strings.Contains(b.FilePath, "://") || b.FileSize <= 0 {
		return false
	}
	found := 0
	file := func(name string, size int64) bool {
		if name != b.FilePath {
			return true
		}
		found++
		return size == b.FileSize && found == 1
	}
	if rec.Torrent != nil {
		for _, f := range rec.Torrent.Files {
			if !file(f.Path, f.Size) {
				return false
			}
		}
	} else if rec.Layout != nil {
		for _, m := range rec.Layout.Members {
			if !file(m.Name, m.Size) {
				return false
			}
		}
	}
	return found == 1
}

// recordKey is the vault key the content of rec has, "" for a record that
// cannot be kept.
func recordKey(rec *vault.Record) vault.Key {
	switch {
	case rec.Kind == vault.KindTorrent && rec.Torrent != nil && validHash(rec.Torrent.InfoHash):
		return vault.TorrentKey(rec.Torrent.InfoHash)
	case rec.Kind == vault.KindUsenet && rec.NZB != nil:
		return vault.ContentKey(rec.NZB)
	}
	return ""
}

// protocol is the one of h as it is stored.
func (h Hold) protocol() string { return cmp.Or(h.Protocol, UsenetProtocol) }

// vaultKey is the key of the vault record that describes h's content.
func (h Hold) vaultKey() string {
	if h.Protocol == core.ProtocolTorrent {
		return string(vault.TorrentKey(h.ContentKey))
	}
	return h.ContentKey
}

// Verify reads outside the publishing transaction. A missing
// frame leaves no evidence, even if the index row survived a restore.
func (b *Binding) Verify(ctx context.Context, v vault.Store, key vault.Key) bool {
	rec, crc, err := vault.ReadRecordFrame(ctx, v, key)
	return b.Prove(rec, crc, key) && err == nil
}

// Prove is Verify with the record as it was read before, crc its checksum: the
// binding is then only made while that very record is stored.
func (b *Binding) Prove(rec *vault.Record, crc int64, key vault.Key) bool {
	b.proof = nil
	if !b.CoveredBy(rec, key) {
		return false
	}
	p := &frameProof{key: string(key), path: b.FilePath, size: b.FileSize, crc: crc}
	if rec.NZB != nil {
		if p.member, p.sum, p.nzb = vault.FileSum(rec, b.FilePath); !p.nzb {
			return false
		}
	}
	b.proof = p
	return true
}

// ProveNZB is the file of a kept NZB as the record rec, crc its checksum, has it now,
// proven by that. Its size is a part of the description, as where its bytes are is
// (vault.FileSum): no title's own says which file it is, only the name does. ok is false
// if the record has no such file.
func ProveNZB(rec *vault.Record, crc int64, key vault.Key, file string) (b Binding, ok bool) {
	b.FilePath = file
	if rec != nil && rec.Layout != nil {
		for _, m := range rec.Layout.Members {
			if m.Name == file {
				b.FileSize = m.Size
			}
		}
	}
	return b, b.Prove(rec, crc, key)
}

// Verify is Binding.Verify for files of one record, which it reads once. All
// of them have to be in it.
func Verify(ctx context.Context, v vault.Store, key vault.Key, bs ...*Binding) bool {
	rec, crc, err := vault.ReadRecordFrame(ctx, v, key)
	all := err == nil
	for _, b := range bs {
		all = b.Prove(rec, crc, key) && all
	}
	return all
}

// CarryProofs keeps the bindings on torrent record key proven when the
// record was rewritten: each one proven by the former frame (its checksum)
// whose exact path and size the present frame still covers is proven by the
// present one. Every other binding stays as it is, unproven. The writer
// calls it right after its write; a record rewritten once more meanwhile, or
// a crash in between, leaves the bindings to proof renewal.
func (s *Store) CarryProofs(ctx context.Context, v vault.Store, key vault.Key, former int64) error {
	rec, crc, err := vault.ReadTorrentFrame(ctx, v, key)
	if err != nil || crc == former {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		lock := store.ForUpdate(store.DialectOf(s.pool))
		rows, err := tx.QueryContext(ctx, `SELECT keep_id,title_key,file_path,file_size FROM keep_bindings
 WHERE hold_id IN (SELECT id FROM keep_holds WHERE protocol=? AND content_key=? AND vault_key=?) AND payload_crc=? ORDER BY keep_id,title_key`+lock,
			core.ProtocolTorrent, rec.Torrent.InfoHash, key, former)
		if err != nil {
			return err
		}
		defer rows.Close()
		var covered []Binding
		for rows.Next() {
			var b Binding
			if err := rows.Scan(&b.KeepID, &b.TitleKey, &b.FilePath, &b.FileSize); err != nil {
				return err
			}
			if b.CoveredBy(rec, key) {
				covered = append(covered, b)
			}
		}
		if err := rows.Err(); err != nil || len(covered) == 0 {
			return err
		}
		var live int64
		if err := tx.QueryRowContext(ctx, `SELECT crc FROM vault_releases WHERE key=?`+lock, key).Scan(&live); err != nil {
			return err
		}
		if live != crc {
			return ErrStale
		}
		for _, b := range covered {
			// The choice is the same: its revision stays.
			if err := changed(tx.ExecContext(ctx, `UPDATE keep_bindings SET payload_crc=? WHERE keep_id=? AND title_key=? AND payload_crc=?`, crc, b.KeepID, b.TitleKey, former)); err != nil {
				return err
			}
			if err := st.evidence(ctx, tx, EvidenceKeep(b.KeepID)); err != nil {
				return err
			}
		}
		return nil
	})
}

// NZBFiles is vault.Options.NeededFiles: the files of a stored NZB that kept
// titles are bound to and have not lost, read without a lock. One that a person refuses is
// still there, and is the title's copy again when the block goes.
func (s *Store) NZBFiles(ctx context.Context, tx *sql.Tx, key vault.Key) (files []string, err error) {
	err = s.WithTx(tx).each(ctx, `SELECT DISTINCT b.file_path FROM keep_holds h JOIN keep_bindings b ON b.hold_id=h.id
 WHERE h.protocol='usenet' AND h.content_key=? AND b.payload_crc IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.hold_id=h.id AND l.ended IS NULL AND l.why<>'back' AND l.cause<>'`+lossRefused+`') ORDER BY b.file_path`, func(rows *sql.Rows) error {
		var name string
		err := rows.Scan(&name)
		files = append(files, name)
		return err
	}, key)
	return files, err
}
