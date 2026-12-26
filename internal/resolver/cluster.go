package resolver

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
)

// Cluster cache coherence. The resolver mirrors resolver_bad and
// resolver_reputation in memory and reads resolver_availability and
// resolver_verified through a cache; when another node writes them it
// publishes a hint and this node drops or reloads the affected entries:
//
//	bad:<release id>   reload that release's bad mark, forget its verification
//	grabfail:<cid>     reload cross-indexer failed-grab mark
//	avail:<rating key> forget the cached availability (re-read on demand)
//	reps               reload indexer reputations
//	chapters           refresh learned chapter groups
//	pin:<rating key>   reload that title's owner pin (pinned, unpinned or
//	                   its last status changed)
//	vchoice:<uid>:<rk> reload that viewer's remembered version choice
//	relset:<rating key> reload that title's release set (release_set.go)

// SetBus connects the cluster bus (nil disconnects). A standalone server
// never calls it.
func (s *Service) SetBus(bus clusterbus.Bus) {
	iv := clusterbus.NewInvalidator(bus, "resolver", s.log, s.applyRemote)
	s.invalMu.Lock()
	old := s.inval
	s.inval = iv
	s.invalMu.Unlock()
	old.Close()
}

func (s *Service) notify(hint string) {
	s.invalMu.Lock()
	iv := s.inval
	s.invalMu.Unlock()
	iv.Notify(hint)
}

// notifyPin tells the other nodes, and this node's PinChanged, that a
// title's pin changed. It follows the pin's database write.
func (s *Service) notifyPin(key core.RatingKey) {
	s.notePinChanged(key)
	s.notify("pin:" + strconv.FormatInt(int64(key), 10))
}

func (s *Service) applyRemote(ctx context.Context, hints []string, all bool) {
	var pins map[core.RatingKey]bool // that a block keeps from counting
	if all || slices.ContainsFunc(hints, func(h string) bool {
		kind, _, _ := strings.Cut(h, ":")
		return kind == "title-blocks" || kind == "bad" || kind == "rejections"
	}) {
		pins = s.blockedPins()
	}
	if all {
		s.mu.Lock()
		s.subVerdicts = nil
		s.subMiss = nil
		s.bad = map[string]badMark{}
		s.badByID = nil
		s.badContent = map[string]badMark{}
		s.contentByRelease = map[string]contentLink{}
		s.failedGrabs = map[string]failedGrabMark{}
		s.reps = map[string]reputation{}
		s.avail = map[int64]availEntry{}
		clear(s.limitedAvail)
		s.clearAvailabilityEpochLocked()
		clear(s.verified)
		clear(s.verificationScopes)
		s.verificationEpoch++
		clear(s.seaDexMem)
		clear(s.seaDexDBMiss)
		clear(s.seaDexKeys)
		clear(s.seaDexKeyMiss)
		s.mu.Unlock()
		s.relSets.mu.Lock()
		s.relSets.epoch++
		for k, v := range s.relSets.sets {
			if !v.unwritten() {
				delete(s.relSets.sets, k)
			}
		}
		s.relSets.mu.Unlock()
		s.clearReleaseTitlesMem()
		s.loadPersisted(ctx)
		s.noteBlocksAndPins(pins)
		s.queueChapterRefresh()
		return
	}
	reps, chapters, blocks := false, false, slices.Contains(hints, "title-blocks")
	for _, h := range hints {
		kind, arg, _ := strings.Cut(h, ":")
		switch kind {
		case "sub":
			s.mu.Lock()
			delete(s.subVerdicts, arg)
			delete(s.subMiss, arg)
			s.mu.Unlock()
		case "rejections":
			if key, err := strconv.ParseInt(arg, 10, 64); err == nil {
				s.loadRejectionsFor(ctx, core.RatingKey(key))
				blocks = blocks || s.rejectedByBlock(core.RatingKey(key))
			} else {
				s.loadRejections(ctx)
				blocks = true // of any title
			}
		case "title-blocks":
			s.loadTitleBlocks(ctx)
			s.InvalidateDetailVariants()
		case "verification":
			s.mu.Lock()
			s.dropVerificationScopeLocked(arg)
			s.mu.Unlock()
		case "forget-pass":
			stamp, scope, _ := strings.Cut(arg, ":")
			if ns, err := strconv.ParseInt(stamp, 10, 64); err == nil && scope != "" {
				s.noteForgotPlayback(scope, time.Unix(0, ns))
				urlKey, nzbHash, contentID := s.usenetKeysForReleaseID(scope, []string{scope})
				s.usenetVerdicts.forgetAvailable(urlKey, nzbHash, contentID)
			}
		case "bad":
			before := s.ownersBlock(arg)
			s.reloadBad(ctx, arg)
			blocks = blocks || before || s.ownersBlock(arg)
		case "grabfail":
			s.reloadFailedGrab(ctx, arg)
		case "avail":
			if k, err := strconv.ParseInt(arg, 10, 64); err == nil {
				s.mu.Lock()
				delete(s.avail, k)
				delete(s.limitedAvail, k)
				s.forgetAvailabilityEpochLocked(k)
				s.mu.Unlock()
			}
		case "chapters":
			chapters = true
		case "reps":
			reps = true
		case "pin":
			if k, err := strconv.ParseInt(arg, 10, 64); err == nil {
				s.reloadPin(ctx, core.RatingKey(k))
			}
		case "vchoice":
			s.reloadViewerChoice(ctx, arg)
		case "seadex":
			if k, err := strconv.ParseInt(arg, 10, 64); err == nil {
				s.invalidateSeaDex(ctx, k)
			}
		case "reltitle":
			s.loadReleaseTitles(ctx)
		case "relset":
			if k, err := strconv.ParseInt(arg, 10, 64); err == nil {
				s.dropReleaseSet(core.RatingKey(k))
				s.InvalidateDetailVariants()
			}
		}
	}
	if blocks {
		s.noteBlocksAndPins(pins)
	}
	if chapters {
		s.queueChapterRefresh()
	}
	if reps {
		s.reloadReps(ctx)
	}
}

func (s *Service) reloadBad(ctx context.Context, id string) {
	if s.db == nil || id == "" {
		return
	}
	var cid, reason string
	var at, blocked int64
	var manual int
	err := s.db.QueryRowContext(ctx, `SELECT content_id, reason, updated_at, manual, blocked_at FROM resolver_bad WHERE release_id=?`, id).Scan(&cid, &reason, &at, &manual, &blocked)
	contentKeys := s.idContentKeysDB(ctx, id)
	torrent := storedTorrent(cid)
	if cid != "" && torrent == "" {
		contentKeys = appendUniqueKey(contentKeys, cid)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropVerificationScopeLocked(id)
	for _, k := range contentKeys {
		s.dropVerificationScopeLocked(k)
	}
	switch {
	case err == nil:
		mark := badMark{reason: reason, at: time.Unix(at, 0), manual: manual == 1, blocked: blockedAt(blocked), torrent: torrent}
		s.forgetBadLocked(id)
		s.setBadLocked(id, mark)
		s.markTorrentsLocked(torrent)
		s.markBadContentLocked(contentKeys, mark)
	case errors.Is(err, sql.ErrNoRows):
		s.forgetBadLocked(id) // unblocked on another node
		for _, k := range contentKeys {
			delete(s.badContent, k)
		}
	}
}

func (s *Service) reloadReps(ctx context.Context) {
	if s.db == nil {
		return
	}
	rows, err := s.db.QueryContext(ctx, `SELECT indexer, successes, failures FROM resolver_reputation`)
	if err != nil {
		return
	}
	defer rows.Close()
	reps := map[string]reputation{}
	for rows.Next() {
		var name string
		var rep reputation
		if rows.Scan(&name, &rep.successes, &rep.failures) == nil {
			reps[name] = rep
		}
	}
	if rows.Err() != nil {
		return
	}
	s.mu.Lock()
	s.reps = reps
	s.mu.Unlock()
}
