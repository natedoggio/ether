package resolver

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	store.Register("resolver", 16, `CREATE TABLE resolver_title_blocks (
		rating_key INTEGER NOT NULL, release_id TEXT NOT NULL, name TEXT NOT NULL,
		PRIMARY KEY (rating_key, release_id)
	);`)
	store.Register("resolver", 29, `ALTER TABLE resolver_title_blocks ADD COLUMN content_key TEXT NOT NULL DEFAULT '';`)
}

// titleBlock is an owner's block of one release for one title. torrent is the
// release's torrent when it was blocked, or what an NZB held that was read by then
// (contentKeyOf), empty for a release of which neither is known and in blocks from
// before it was stored. at is when it was blocked last, zero in one from before that was.
type titleBlock struct {
	name, torrent string
	at            time.Time
}

// torrentKeyOf names a release's torrent as the library does, "" when neither
// its hash nor the library's own ID for it is known.
func torrentKeyOf(r core.Release) string {
	if hash := r.TorrentInfoHash(); hash != "" {
		return string(vault.TorrentKey(hash))
	}
	id := r.ID
	if r.Target != nil && r.Target.PackID != "" {
		id = r.Target.PackID
	}
	if key, ok := strings.CutPrefix(id, "vault-"); ok && strings.HasPrefix(key, "bt:") {
		return key
	}
	return ""
}

func (s *Service) titleReleaseBlocked(key core.RatingKey, rel core.Release) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.titleReleaseBlockedLocked(key, rel)
}

func (s *Service) titleReleaseBlockedLocked(key core.RatingKey, rel core.Release) bool {
	return len(titleBlocksOf(s.titleBlocks[key], rel)) > 0
}

// titleBlocksOf returns the release IDs of a title's blocks that rel falls
// under: the one of its ID and those of its torrent.
func titleBlocksOf(blocks map[string]titleBlock, rel core.Release) (ids []string) {
	if len(blocks) == 0 {
		return nil
	}
	torrent := contentKeyOf(rel)
	for id, b := range blocks {
		if id == rel.ID || torrent != "" && b.torrent == torrent {
			ids = append(ids, id)
		}
	}
	return ids
}

// titleReleaseTorrent finds the torrent of the release that has id among a
// title's: in the title's stored search results, its pin, then recent
// searches. The first that has a hash counts; "" when none does.
func (s *Service) titleReleaseTorrent(ctx context.Context, key core.RatingKey, id string) (string, error) {
	if torrent := contentKeyOf(core.Release{ID: id}); torrent != "" {
		return torrent, nil
	}
	if s.db != nil {
		var data string
		var stored core.Release
		err := s.db.QueryRowContext(ctx, `SELECT release_json FROM resolver_release_set WHERE rating_key=? AND member=?`, int64(key), id).Scan(&data)
		if err == nil {
			err = json.Unmarshal([]byte(data), &stored)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if torrent := contentKeyOf(stored); torrent != "" {
			return torrent, nil
		}
	}
	if pin, ok := s.PinFor(key); ok && pin.Release.ID == id {
		if torrent := contentKeyOf(pin.Release); torrent != "" {
			return torrent, nil
		}
	}
	rel, _ := s.LookupRelease(id)
	if torrent := contentKeyOf(rel); torrent != "" {
		return torrent, nil
	}
	keys, err := s.idContentKeysDBErr(ctx, id) // of an NZB that was read
	if err != nil {
		return "", err
	}
	for _, key := range keys {
		if torrent := contentKeyOf(core.Release{ContentID: key}); torrent != "" {
			return torrent, nil
		}
	}
	return "", nil
}

func (s *Service) loadTitleBlocks(ctx context.Context) {
	rows, err := s.db.QueryContext(ctx, `SELECT rating_key,release_id,name,content_key,blocked_at FROM resolver_title_blocks`)
	if err != nil {
		return
	}
	defer rows.Close()
	blocks := make(map[core.RatingKey]map[string]titleBlock)
	for rows.Next() {
		var key core.RatingKey
		var id string
		var b titleBlock
		var at int64
		if rows.Scan(&key, &id, &b.name, &b.torrent, &at) != nil {
			return
		}
		b.at = blockedAt(at)
		if b.torrent == "" {
			b.torrent = contentKeyOf(core.Release{ID: id})
		}
		if blocks[key] == nil {
			blocks[key] = make(map[string]titleBlock)
		}
		blocks[key][id] = b
	}
	if rows.Err() == nil {
		s.mu.Lock()
		s.titleBlocks = blocks
		s.mu.Unlock()
	}
}

// setTitleBlock blocks a release for a title, or lifts the title's blocks of
// it (liftTitleBlock).
func (s *Service) setTitleBlock(ctx context.Context, title *core.Title, id, name string, blocked bool, switchNodes []string) error {
	key, before := title.Key, s.blockedPins()
	torrent, err := s.titleReleaseTorrent(ctx, key, id)
	if err != nil {
		return err
	}
	if !blocked {
		if err := s.liftTitleBlock(ctx, key, id, torrent); err != nil {
			return err
		}
	} else {
		block := titleBlock{name: name, torrent: torrent, at: s.now()}
		if s.db != nil {
			if err := s.persistTitleBlock(ctx, key, id, block, switchNodes); err != nil {
				return err
			}
		}
		s.mu.Lock()
		if s.titleBlocks == nil {
			s.titleBlocks = make(map[core.RatingKey]map[string]titleBlock)
		}
		if s.titleBlocks[key] == nil {
			s.titleBlocks[key] = make(map[string]titleBlock)
		}
		if old, ok := s.titleBlocks[key][id]; ok {
			block.name, block.torrent = old.name, cmp.Or(torrent, old.torrent)
		}
		s.titleBlocks[key][id] = block
		s.mu.Unlock()
	}
	s.notify("title-blocks")
	s.noteBlocksAndPins(before)
	return s.Forget(ctx, title)
}

// liftTitleBlock removes a title's block of id and its blocks of the same
// torrent: the one stored with the block of id, or else the release's own.
// ErrUnknownRelease when that finds nothing, no torrent is known to look for,
// and the title has other blocks: one of them can be meant.
func (s *Service) liftTitleBlock(ctx context.Context, key core.RatingKey, id, torrent string) error {
	lifted := false
	if s.db != nil {
		var own string
		err := s.db.QueryRowContext(ctx, `SELECT content_key FROM resolver_title_blocks WHERE rating_key=? AND release_id=?`, int64(key), id).Scan(&own)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		torrent = cmp.Or(own, torrent)
		where, args := `release_id=?`, []any{int64(key), id}
		if torrent != "" {
			// The library's row blocked before the torrent was stored has only its ID.
			where += ` OR content_key=? OR release_id=?`
			args = append(args, torrent, "vault-"+torrent)
		}
		res, err := s.db.ExecContext(ctx, `DELETE FROM resolver_title_blocks WHERE rating_key=? AND (`+where+`)`, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		lifted = n > 0
	}
	s.mu.Lock()
	for blockID, b := range s.titleBlocks[key] {
		if blockID == id || torrent != "" && b.torrent == torrent {
			delete(s.titleBlocks[key], blockID)
			lifted = true
		}
	}
	if len(s.titleBlocks[key]) == 0 {
		delete(s.titleBlocks, key)
	}
	s.mu.Unlock()
	if lifted || torrent != "" || s.db == nil {
		return nil
	}
	var others bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM resolver_title_blocks WHERE rating_key=?)`, int64(key)).Scan(&others); err != nil {
		return err
	}
	if others {
		return ErrUnknownRelease
	}
	return nil
}

func (s *Service) addTitleBlocks(key core.RatingKey, releases []ConsoleRelease) []ConsoleRelease {
	s.mu.RLock()
	blocks := maps.Clone(s.titleBlocks[key])
	s.mu.RUnlock()
	unlisted := maps.Clone(blocks)
	for idx := range releases {
		for _, id := range titleBlocksOf(blocks, releases[idx].Release) {
			releases[idx].TitleBlocked = true
			delete(unlisted, id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(unlisted)) {
		releases = append(releases, ConsoleRelease{
			Release: core.Release{ID: id, Name: blocks[id].name}, Rejected: true, TitleBlocked: true,
		})
	}
	return releases
}

func (h *consoleAPI) titleBlock(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ReleaseID string `json:"releaseId"`
		Name      string `json:"name"`
		Blocked   bool   `json:"blocked"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.ReleaseID == "" || len(in.ReleaseID) > 200 || len(in.Name) > 500 {
		consoleError(w, http.StatusBadRequest, "invalid", "Invalid release")
		return
	}
	key, ok := parseKey(w, r.PathValue("key"), true)
	if !ok {
		return
	}
	title, ok := h.title(w, r.Context(), key)
	if !ok {
		return
	}
	var switchNodes []string
	if in.Blocked && h.deps.TitleBlockSwitchNodes != nil {
		var err error
		switchNodes, err = h.deps.TitleBlockSwitchNodes(r.Context())
		if err != nil {
			h.fail(w, err)
			return
		}
	}
	if err := h.s.setTitleBlock(r.Context(), title, in.ReleaseID, in.Name, in.Blocked, switchNodes); err != nil {
		h.fail(w, err)
		return
	}
	h.invalidate(key)
	if len(switchNodes) > 0 && h.deps.WakeTitleBlockSwitches != nil {
		h.deps.WakeTitleBlockSwitches()
	}
	w.WriteHeader(http.StatusNoContent)
}
