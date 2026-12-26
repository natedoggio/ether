package resolver

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func init() {
	// blocked_at is when a person last said so, in milliseconds; 0 for a block from
	// before it was written down.
	store.Register("resolver", 30, `
ALTER TABLE resolver_title_blocks ADD COLUMN blocked_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE resolver_bad ADD COLUMN blocked_at BIGINT NOT NULL DEFAULT 0;`)
}

// KeptRefused is the one rule for whether a person refuses title key the release rel, which
// it is kept with or could get: a block of theirs covers it, for this title or for all. No
// mark that Ether sets by itself counts, nor what a viewer reported before an
// administrator agreed.
//
// chosen is when a person chose that copy, zero if nobody did. The later word counts
// then, and a block from before blocks had a time takes no such copy away.
//
// A block is about what the release holds, whatever ID or name it has: a torrent's hash or
// the articles of an NZB, for one title or for all. Of one episode of a pack it is about
// that episode, of the pack itself about all. It goes by the ID as well, the library's own
// for it (vault.KeyOf) and the pack's included, and by nothing else where nobody knows what
// the blocked one held. A block of the title from before blocks had a time can have lost
// its ID meanwhile: it goes by the name then.
//
// It reads memory only and may be asked under Keep's locks.
func (s *Service) KeptRefused(key core.RatingKey, rel core.Release, chosen time.Time) bool {
	if s == nil {
		return false
	}
	counts := func(at time.Time) bool { return chosen.IsZero() || at.After(chosen) }
	s.mu.RLock()
	defer s.mu.RUnlock()
	forms, marks := s.namesOfLocked(key, rel)
	for _, r := range forms {
		if m, ok := s.bad[r.ID]; ok && m.manual && counts(m.blocked) {
			return true
		}
	}
	for _, k := range marks {
		if m, ok := s.badContent[k]; ok && m.manual && counts(m.blocked) {
			return true
		}
	}
	blocks := s.titleBlocks[key]
	for _, r := range forms {
		if slices.ContainsFunc(titleBlocksOf(blocks, r), func(id string) bool { return counts(blocks[id].at) }) {
			return true
		}
	}
	for _, b := range blocks {
		if b.at.IsZero() && b.torrent == "" && rel.Name != "" && strings.EqualFold(b.name, rel.Name) && counts(b.at) {
			return true
		}
	}
	content := contentKeyOf(rel)
	return content != "" && slices.ContainsFunc(s.rejections[key], func(r core.Release) bool {
		// Written beside a block for all titles, with what the release held.
		m, ok := s.bad[r.ID]
		return ok && m.manual && counts(m.blocked) && r.RuntimeRejection == "" && contentKeyOf(r) == content
	})
}

// namesOfLocked is all by which a block can name what title key would get with rel: forms has
// the IDs, and marks what it holds. Of an episode in a pack both are there for the episode and
// for the pack, whichever of the two rel is, and whether it says so or not.
func (s *Service) namesOfLocked(key core.RatingKey, rel core.Release) (forms []core.Release, marks []string) {
	content := contentKeyOf(rel)
	// A pack that names no episode is offered for the one that is asked about.
	target, pack, one := rel.Target, "", rel
	if target != nil {
		pack = target.PackID
	}
	if (target == nil || target.Episode == 0) && key.Kind() == core.KindEpisode && !key.Allocated() {
		target = &core.ReleaseTarget{Season: key.Season(), Episode: key.Episode()}
		one.Target = target
	}
	add := func(id string) {
		forms = append(forms, core.Release{ID: id})
		if target != nil {
			forms = append(forms, core.Release{ID: core.TargetReleaseID(id, *target)})
		}
	}
	forms = append(forms, rel)
	if rel.ID != "" {
		add(rel.ID)
	}
	if pack != "" {
		add(pack)
	} else if target != nil && rel.ID != "" {
		// What is kept, or was tried, has the episode's ID alone.
		for _, id := range s.packsBlockedLocked(key) {
			if core.TargetReleaseID(id, *target) == rel.ID {
				add(id)
			}
		}
	}
	// As a whole too: an NZB is not a pack because its name has no number.
	if stored := cmp.Or(string(vault.KeyOf(rel)), content); stored != "" {
		add("vault-" + stored)
	}
	// What it holds for certain. Play also goes by who posted it, when and how large it is
	// (releaseContentKeys): a guess, which another release can fit.
	marks = []string{one.ScopedContentID(rel.ContentID), rel.ContentID, content}
	if torrent := torrentKeyOf(rel); torrent != "" {
		if marks = append(marks, torrent); target != nil {
			marks = append(marks, episodeOf(torrent, target.Season, target.Episode))
		}
	}
	for _, r := range forms {
		if link := s.contentByRelease[r.ID].contentID; link != "" {
			marks = append(marks, link, one.ScopedContentID(link))
		}
	}
	return forms, marks
}

// packsBlockedLocked are the IDs that persons blocked for title key or for all titles, and of
// which no torrent is known: a pack among them is found by its ID alone.
func (s *Service) packsBlockedLocked(key core.RatingKey) []string {
	ids := slices.Collect(maps.Keys(s.badByID))
	for id, b := range s.titleBlocks[key] {
		if b.torrent == "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// setBadLocked marks release id.
func (s *Service) setBadLocked(id string, m badMark) {
	if s.bad[id] = m; !m.manual || m.torrent != "" {
		delete(s.badByID, id)
		return
	}
	if s.badByID == nil {
		s.badByID = map[string]struct{}{}
	}
	s.badByID[id] = struct{}{}
}

// contentKeyOf names what a release holds as the library does: its torrent, or the
// articles of an NZB that was read; "" when neither is known.
func contentKeyOf(r core.Release) string {
	if torrent := torrentKeyOf(r); torrent != "" {
		return torrent
	}
	id := r.ID
	if r.Target != nil && r.Target.PackID != "" {
		id = r.Target.PackID
	}
	for _, key := range []string{r.ContentID, strings.TrimPrefix(id, "vault-")} {
		if strings.HasPrefix(key, nzb.ContentIDPrefix) {
			return key
		}
	}
	return ""
}

// blockedTorrent is what a block for all titles keeps of the torrent of r, "" if none is
// known: its key, and of a pack the episode that r is. It stands beside the keys of NZBs
// (badContent, resolver_bad.content_id), but Play never asks for it (releaseContentKeys):
// there such a block goes by the ID.
func blockedTorrent(r core.Release) string {
	torrent := torrentKeyOf(r)
	if torrent != "" && r.Target != nil && r.Target.Episode > 0 {
		return episodeOf(torrent, r.Target.Season, r.Target.Episode)
	}
	return torrent
}

// packOf is the whole torrent that key names one episode of (blockedTorrent), else "".
func packOf(key string) string {
	if torrent, _, one := strings.Cut(storedTorrent(key), "|"); one {
		return torrent
	}
	return ""
}

func episodeOf(torrent string, season, episode int) string {
	return fmt.Sprintf("%s|s%de%d", torrent, season, episode)
}

// storedTorrent is a stored content key if it is a blockedTorrent, else "".
func storedTorrent(key string) string {
	if strings.HasPrefix(key, "bt:") {
		return key
	}
	return ""
}

// markTorrentsLocked has badContent say of a torrent, or of all ("") that the owner's blocks
// name, what the last of its blocks says.
func (s *Service) markTorrentsLocked(torrent string) {
	maps.DeleteFunc(s.badContent, func(k string, _ badMark) bool { return storedTorrent(k) != "" && (torrent == "" || k == torrent) })
	for _, m := range s.bad {
		if m.torrent == "" || !m.manual || torrent != "" && m.torrent != torrent {
			continue
		}
		if had, ok := s.badContent[m.torrent]; !ok || m.blocked.After(had.blocked) {
			if s.badContent == nil {
				s.badContent = map[string]badMark{}
			}
			s.badContent[m.torrent] = m
		}
	}
}

// forgetBadLocked takes the mark of release id away, and what it says of its torrent
// unless another block says that too.
func (s *Service) forgetBadLocked(id string) {
	torrent := s.bad[id].torrent
	delete(s.badByID, id)
	if delete(s.bad, id); torrent != "" {
		s.markTorrentsLocked(torrent)
	}
}

func (s *Service) forgetBadContentLocked(keys []string) {
	for _, k := range keys {
		if delete(s.badContent, k); storedTorrent(k) != "" {
			s.markTorrentsLocked(k)
		}
	}
}

// releaseToBlock is what is known of the release that is to be blocked: from memory, then
// from the stored search results of its title or of any other.
func (s *Service) releaseToBlock(ctx context.Context, req BlockRequest) (core.Release, error) {
	rel, ok := s.LookupRelease(req.ReleaseID)
	if !ok {
		rel = core.Release{ID: req.ReleaseID, Name: req.Name, Indexer: req.Indexer}
	}
	if s.db == nil || contentKeyOf(rel) != "" {
		return rel, nil
	}
	var data string
	var stored core.Release
	err := s.db.QueryRowContext(ctx, `SELECT release_json FROM resolver_release_set WHERE rating_key=? AND member=?`, int64(req.TitleKey), rel.ID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.db.QueryRowContext(ctx, `SELECT release_json FROM resolver_release_set WHERE member=? AND rating_key=(SELECT MIN(rating_key) FROM resolver_release_set WHERE member=?)`, rel.ID, rel.ID).Scan(&data)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return rel, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(data), &stored)
	}
	if err != nil || contentKeyOf(stored) == "" {
		return rel, err // what nobody has read is known by its ID alone
	}
	return stored, nil
}

// strictPinFor is the strict pin that chooses title key's release for Keep. One whose
// release a person refuses chooses nothing while the block stands. Play has a question of
// its own (pinForResolve).
func (s *Service) strictPinFor(key core.RatingKey) (Pin, bool) {
	pin, ok := s.PinFor(key)
	return pin, ok && !pin.Fallback && !s.KeptRefused(key, pin.Release, time.Time{})
}

// KeepPinned reports whether a strict pin chooses title key's release for Keep: no source is
// asked for it.
func (s *Service) KeepPinned(key core.RatingKey) bool {
	_, ok := s.strictPinFor(key)
	return ok
}

// PinBlocked reports whether title key has a strict pin that a block keeps from counting
// for Keep.
func (s *Service) PinBlocked(key core.RatingKey) bool {
	pin, ok := s.PinFor(key)
	return ok && !pin.Fallback && s.KeptRefused(key, pin.Release, time.Time{})
}

// blockedPins are the titles of PinBlocked.
func (s *Service) blockedPins() map[core.RatingKey]bool {
	s.con.mu.Lock()
	var keys []core.RatingKey
	for key := range s.con.pins {
		keys = append(keys, key)
	}
	s.con.mu.Unlock()
	out := map[core.RatingKey]bool{}
	for _, key := range keys {
		if s.PinBlocked(key) {
			out[key] = true
		}
	}
	return out
}

// noteBlocksAndPins is noteBlocks for a change that can also have pins count again or no
// more: before are the blockedPins from before.
func (s *Service) noteBlocksAndPins(before map[core.RatingKey]bool) {
	after := s.blockedPins()
	for key := range before {
		if !after[key] {
			s.notePinChanged(key)
		}
	}
	for key := range after {
		if !before[key] {
			s.notePinChanged(key)
		}
	}
	s.noteBlocks()
}

// noteBlocks tells that what persons block may be another now. This server's memory has it
// by then, so whoever hears of it and asks KeptRefused gets the new answer.
func (s *Service) noteBlocks() {
	if s.blocksChanged != nil {
		s.blocksChanged()
	}
}

// blockedAt is a stored blocked_at.
func blockedAt(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// ownersBlock reports whether the owner blocked release id for all titles.
func (s *Service) ownersBlock(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bad[id].manual
}

// rejectedByBlock reports whether title key has a rejection that was written beside such a
// block.
func (s *Service) rejectedByBlock(key core.RatingKey) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.ContainsFunc(s.rejections[key], func(r core.Release) bool { return s.bad[r.ID].manual })
}
