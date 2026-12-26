package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

const holdColumns = `id,release_id,protocol,content_key,vault_key,name,size,selections,created_at,verified_at`

func scanHold(row interface{ Scan(...any) error }) (Hold, error) {
	var h Hold
	var created, verified int64
	var selections string
	err := row.Scan(&h.ID, &h.ReleaseID, &h.Protocol, &h.ContentKey, &h.VaultKey, &h.Name, &h.Size, &selections, &created, &verified)
	if errors.Is(err, sql.ErrNoRows) {
		return Hold{}, ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal([]byte(selections), &h.Selections)
	}
	h.CreatedAt, h.VerifiedAt = fromMS(created), fromMS(verified)
	return h, err
}

func (s *Store) Hold(ctx context.Context, id int64) (Hold, error) {
	return scanHold(s.db.QueryRowContext(ctx, `SELECT `+holdColumns+` FROM keep_holds WHERE id=?`, id))
}

func hasID(key, prefix string) bool {
	return strings.HasPrefix(key, prefix) && len(key) > len(prefix) && !strings.Contains(key, "|file:")
}

// PutHold uses the unscoped content identity. Keep every selection
// used to add a pack separately from the file each episode plays.
func (s *Store) PutHold(ctx context.Context, h Hold) (Hold, error) {
	return s.putHold(ctx, h, 0)
}

func (s *Store) putHold(ctx context.Context, h Hold, former int64) (Hold, error) {
	h.ContentKey = strings.TrimSpace(h.ContentKey)
	switch h.Protocol {
	case core.ProtocolTorrent:
		h.ContentKey = strings.ToLower(h.ContentKey)
	case core.ProtocolUsenet, "usenet":
		h.Protocol = "usenet"
		if !hasID(h.ContentKey, "pre:") && !hasID(h.ContentKey, "nzb:") {
			return Hold{}, fmt.Errorf("keep: invalid Usenet identity")
		}
	default:
		return Hold{}, fmt.Errorf("keep: unknown protocol")
	}
	if h.ContentKey == "" || h.Size < 0 {
		return Hold{}, fmt.Errorf("keep: invalid content identity or size")
	}
	var out Hold
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := s.lockContent(ctx, tx, former, h.Protocol, h.ContentKey); err != nil {
			return err
		}
		// Of the hold's columns the Ready record reads the vault key and the
		// name (the release is the binding's): a hold on which one of them
		// changes is evidence. The row is already locked (lockContent on
		// PostgreSQL; SQLite has one writer).
		var known int64
		if h.VaultKey != "" || h.Name != "" {
			var key, name string
			err := tx.QueryRowContext(ctx, `SELECT id,vault_key,name FROM keep_holds WHERE protocol=? AND content_key=?`, h.Protocol, h.ContentKey).Scan(&known, &key, &name)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (h.VaultKey == "" || key == h.VaultKey) && (h.Name == "" || name == h.Name) {
				known = 0
			} else if err != nil {
				return err
			}
		}
		if known != 0 {
			if err := s.evidence(ctx, tx, EvidenceHold(known)); err != nil {
				return err
			}
		}
		count, none := ``, ``
		if ok, err := s.WithTx(tx).applied(ctx, "keep", attachedStep); err != nil {
			return err
		} else if ok { // nobody had it yet
			count, none = `,attached`, `,0`
		}
		got, err := scanHold(tx.QueryRowContext(ctx, `INSERT INTO keep_holds(release_id,protocol,content_key,vault_key,name,size,created_at,verified_at`+count+`) VALUES(?,?,?,?,?,?,?,?`+none+`)
ON CONFLICT(protocol,content_key) DO UPDATE SET
 release_id=CASE WHEN excluded.release_id<>'' THEN excluded.release_id ELSE keep_holds.release_id END,
 size=CASE WHEN excluded.size>0 THEN excluded.size ELSE keep_holds.size END,
 vault_key=CASE WHEN excluded.vault_key<>'' THEN excluded.vault_key ELSE keep_holds.vault_key END,
 name=CASE WHEN excluded.name<>'' THEN excluded.name ELSE keep_holds.name END,
 verified_at=CASE WHEN excluded.verified_at>keep_holds.verified_at THEN excluded.verified_at ELSE keep_holds.verified_at END RETURNING `+holdColumns,
			h.ReleaseID, h.Protocol, h.ContentKey, h.VaultKey, h.Name, h.Size, ms(s.now()), ms(h.VerifiedAt)))
		if err != nil {
			return err
		}
		s.WithTx(tx).touchHold(got.ID) // its name and size
		out, err = rememberSelections(ctx, tx, got, h.Selections)
		return err
	})
	return out, err
}

// RekeyUsenet resolves a provisional hold after fetching the NZB. On a
// collision the known content row wins. Preserve its vault key and keep
// matched account items protected even when both holds name the same item.
func (s *Store) RekeyUsenet(ctx context.Context, id int64, key string) (Hold, error) {
	if !hasID(key, "nzb:") {
		return Hold{}, fmt.Errorf("keep: invalid content id")
	}
	var out Hold
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		parked, err := s.lockRekey(ctx, tx, id, key)
		if err != nil {
			return err
		}
		h, err := st.Hold(ctx, id)
		if err != nil {
			return err
		}
		if h.Protocol != "usenet" || !hasID(h.ContentKey, "pre:") {
			return ErrStale
		}
		out, err = scanHold(tx.QueryRowContext(ctx, `UPDATE keep_holds SET content_key=? WHERE id=? AND NOT EXISTS(
 SELECT 1 FROM keep_holds WHERE protocol='usenet' AND content_key=?) RETURNING `+holdColumns, key, id, key))
		if err == nil {
			// The same hold now names its final content: its bindings keep
			// their revisions, and their parked work gets a new attempt.
			if err := st.releaseParked(ctx, parked); err != nil {
				return err
			}
			if err := s.evidence(ctx, tx, EvidenceHold(id)); err != nil {
				return err
			}
			return s.notify(ctx, tx)
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		out, err = scanHold(tx.QueryRowContext(ctx, `INSERT INTO keep_holds(release_id,protocol,content_key,vault_key,name,size,created_at,verified_at)
VALUES(?,'usenet',?,?,?,?,?,?) ON CONFLICT(protocol,content_key) DO UPDATE SET
 size=CASE WHEN keep_holds.size=0 THEN excluded.size ELSE keep_holds.size END,
 name=CASE WHEN keep_holds.name='' THEN excluded.name ELSE keep_holds.name END,
 release_id=CASE WHEN keep_holds.release_id='' THEN excluded.release_id ELSE keep_holds.release_id END,
 vault_key=CASE WHEN keep_holds.vault_key='' THEN excluded.vault_key ELSE keep_holds.vault_key END,
 verified_at=CASE WHEN excluded.verified_at>keep_holds.verified_at THEN excluded.verified_at ELSE keep_holds.verified_at END RETURNING `+holdColumns, h.ReleaseID, key, h.VaultKey, h.Name, h.Size, ms(h.CreatedAt), ms(h.VerifiedAt)))
		if err != nil {
			return err
		}
		out, err = rememberSelections(ctx, tx, out, h.Selections)
		if err != nil {
			return err
		}
		var moved []any // bindings lockRekey locked, whose jobs lose their revision
		set, args := `hold_id=?,revision=revision+1`, []any{out.ID}
		if ok, err := st.applied(ctx, "keep", upgradeStep); err != nil {
			return err
		} else if ok { // each keeps the name it was chosen by
			set, args = set+`,named_hold=CASE WHEN named_hold=hold_id THEN ? ELSE named_hold END`, append(args, out.ID)
		}
		if ok, err := st.applied(ctx, "keep", refusedStep); err != nil {
			return err
		} else if ok { // and stays chosen when it was
			set, args = set+`,chosen_hold=CASE WHEN chosen_hold=hold_id THEN ? ELSE chosen_hold END`, append(args, out.ID)
		}
		err = st.each(ctx, `UPDATE keep_bindings SET `+set+` WHERE hold_id=? RETURNING keep_id,title_key`, func(rows *sql.Rows) error {
			var keep, title int64
			err := rows.Scan(&keep, &title)
			moved = append(moved, keep, title)
			return err
		}, append(args, id)...)
		if err == nil {
			err = st.releaseParked(ctx, parked)
		}
		for i := 0; i < len(moved) && err == nil; i += 2 {
			err = st.refreshNeeds(ctx, oneBinding, moved[i:i+2]...)
		}
		if err != nil {
			return err
		}
		if err = st.lockHoldRoutes(ctx, id, out.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at)
SELECT ?,provider_id,account_fp,selection,item_id,origin,status,misses,seen_generation,seen_at,updated_at FROM keep_routes WHERE hold_id=?
ON CONFLICT(hold_id,provider_id,account_fp,item_id) DO UPDATE SET
 selection=CASE WHEN excluded.selection<>'{}' AND (keep_routes.selection='{}' OR excluded.updated_at>keep_routes.updated_at) THEN excluded.selection ELSE keep_routes.selection END,
 origin=CASE WHEN excluded.origin='matched' THEN excluded.origin ELSE keep_routes.origin END,
 status=CASE WHEN excluded.updated_at>keep_routes.updated_at THEN excluded.status ELSE keep_routes.status END,
 misses=CASE WHEN excluded.updated_at>keep_routes.updated_at THEN excluded.misses ELSE keep_routes.misses END,
 seen_generation=CASE WHEN excluded.seen_generation>keep_routes.seen_generation THEN excluded.seen_generation ELSE keep_routes.seen_generation END,
 seen_at=CASE WHEN excluded.seen_at>keep_routes.seen_at THEN excluded.seen_at ELSE keep_routes.seen_at END,
 updated_at=CASE WHEN excluded.updated_at>keep_routes.updated_at THEN excluded.updated_at ELSE keep_routes.updated_at END`, out.ID, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM keep_routes WHERE hold_id=?`, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM keep_holds WHERE id=?`, id); err != nil {
			return err
		}
		if err := s.evidence(ctx, tx, EvidenceHold(id), EvidenceHold(out.ID)); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err == nil {
		// Moved bindings have new revisions: their running work is stale.
		s.wake(ctx)
	}
	return out, err
}

// Publish records the account evidence even if the job has lost its
// right to bind. ErrStale after an add means only the choice was refused.
// Each OriginAdded call represents one dispatch. Reload the job before
// further progress updates. WithTx callers commit that evidence on ErrStale.
func (s *Store) Publish(ctx context.Context, j Job, h Hold, r Route, b Binding) error {
	var refused error
	err := s.tx(ctx, func(tx *sql.Tx) error {
		st := s.WithTx(tx)
		k, err := lockKeep(ctx, tx, j.KeepID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		job, err := s.scanJob(tx.QueryRowContext(ctx, `UPDATE keep_jobs SET revision=revision WHERE id=? AND keep_id=? RETURNING `+jobColumns, j.ID, j.KeepID))
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		at, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if job.ID == 0 || job.Revision != j.Revision || job.KeepID != k.ID || !job.active() || job.Status == JobRunning && (job.OwnerNode != j.OwnerNode || !job.LeaseUntil.After(at)) {
			refused = ErrStale
		} else if job.Kind == JobUpgrade && r.Status != RoutePresent && r.Status != RouteCached {
			refused = ErrStale // it is not there yet, and what the title has is
		} else if job.Kind == JobSeason || job.Kind == JobUpgrade { // bindLocked asks for any other
			if ok, err := st.permitted(ctx, job); err != nil {
				return err
			} else if !ok {
				refused = ErrStale
			}
		}
		if refused != nil && r.Origin != OriginAdded {
			return refused
		}
		var former choice
		if refused == nil {
			// The publishing job is its title's one active job: no parked
			// job of the title can exist to cancel.
			former, err = st.lockChoices(ctx, k.ID, job.TitleKey)
			if err != nil {
				return err
			}
		}
		// Hold the live descriptor until retention can see the new binding.
		if b.proof != nil || h.VaultKey != "" && (r.Origin == OriginServed || r.Origin == OriginMatched && h.Protocol == core.ProtocolTorrent) {
			if live, _, err := st.lockLive(ctx, h, b); err != nil {
				return err
			} else if !live {
				return ErrStale
			}
		}
		h, err = st.publishLocked(ctx, former.hold, h, r, nil, func(h Hold) error {
			if err := st.lockHoldRoutes(ctx, former.hold, h.ID); err != nil {
				return err
			}
			if job.ID != 0 && r.Origin == OriginAdded {
				return recordAdd(ctx, tx, job, h, at)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if refused == nil {
			b.ReleaseID = h.ReleaseID
			b.KeepID, b.TitleKey, b.HoldID = k.ID, job.TitleKey, h.ID
			b.KeepRevision, b.Revision = job.KeepRevision, job.BindingRevision
			b.upgrades = job.Kind == JobUpgrade
			err = st.bindLocked(ctx, k, b, former, nil)
			if errors.Is(err, ErrStale) && r.Origin == OriginAdded {
				refused = ErrStale
			} else if err != nil {
				return err
			}
		}
		if refused == nil {
			tied := HistoryEvent{Title: job.TitleKey, Keep: k.ID, Event: EventTied, Detail: HistoryDetail{Reason: string(b.BoundBy)}, Name: h.Name, Size: h.Size, Account: r.ProviderID}
			if r.ProviderID == UsenetProvider {
				tied.Account, tied.Service = "", UsenetProtocol
			}
			if b.Unproven {
				tied.Result = NZBUnproven
			}
			if err := st.record(ctx, at, tied); err != nil {
				return err
			}
		}
		if refused != nil {
			r.HoldID = h.ID
			if err := st.sighted(ctx, r); err != nil {
				return err
			}
		}
		return s.notify(ctx, tx)
	})
	if err != nil {
		return err
	}
	s.wake(ctx)
	return refused
}

// publishLocked writes a publication's hold, then charge, then its route,
// on rows its caller locked (the live descriptor included), and returns
// the hold.
func (s *Store) publishLocked(ctx context.Context, former int64, h Hold, r Route, claimID *string, charge func(Hold) error) (Hold, error) {
	release := h.ReleaseID
	h, err := s.putHold(ctx, h, former)
	if err != nil {
		return Hold{}, err
	}
	// A previous sighting's release ID is not this attempt's ID.
	h.ReleaseID = release
	if err := charge(h); err != nil {
		return Hold{}, err
	}
	r.HoldID = h.ID
	return h, s.putRoute(ctx, r, claimID)
}

// lockLive locks the live descriptor with key, if there is one, and
// reports whether it exists and is private. ErrStale: it is not what one of bs
// was proven by. It notes the checksum of each file of an NZB that is proven.
func (s *Store) lockLive(ctx context.Context, h Hold, bs ...Binding) (live, private bool, err error) {
	var crc int64
	var kind string
	var privacy int
	q := "SELECT kind,crc,private FROM vault_releases WHERE key=? AND dead=0 AND health<>?" + store.ForUpdate(store.DialectOf(s.pool))
	if err := s.db.QueryRowContext(ctx, q, h.VaultKey, vault.HealthDead).Scan(&kind, &crc, &privacy); errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	} else if err != nil {
		return false, false, err
	}
	for _, b := range bs {
		if p := b.proof; p != nil && (cmp.Or(h.Protocol, UsenetProtocol) != kind || h.VaultKey != h.vaultKey() || p.key != h.VaultKey || p.path != b.FilePath || p.size != b.FileSize || p.crc != crc) {
			return false, false, ErrStale
		}
	}
	for _, b := range bs {
		if p := b.proof; p != nil && p.nzb {
			if err := changed(s.db.ExecContext(ctx, `UPDATE vault_members SET file_sum=? WHERE key=? AND member=? AND size=?`, p.sum, h.VaultKey, p.member, p.size)); err != nil {
				return false, false, err
			}
		}
	}
	return true, privacy == 1, nil
}

// Bind changes only the choice. Revision one is the initial empty row.
func (s *Store) Bind(ctx context.Context, b Binding) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		k, err := lockKeep(ctx, tx, b.KeepID)
		if err != nil {
			return err
		}
		st := s.WithTx(tx)
		parked, err := st.lockTitlePark(ctx, b.KeepID, b.TitleKey)
		if err != nil {
			return err
		}
		former, err := st.lockChoices(ctx, b.KeepID, b.TitleKey)
		if err != nil {
			return err
		}
		if b.proof != nil {
			h, err := st.Hold(ctx, b.HoldID)
			if err != nil {
				return err
			}
			if live, _, err := st.lockLive(ctx, h, b); err != nil {
				return err
			} else if !live {
				return ErrStale
			}
		}
		if err = st.lockHolds(ctx, former.hold, b.HoldID); err != nil {
			return err
		}
		if err = st.lockHoldRoutes(ctx, former.hold, b.HoldID); err != nil {
			return err
		}
		if err := st.bindLocked(ctx, k, b, former, parked); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err == nil {
		s.wake(ctx)
	}
	return err
}

// bindLocked replaces the choice; parked is the title's parked job, locked
// before the binding, which the change cancels.
func (s *Store) bindLocked(ctx context.Context, k Keep, b Binding, former choice, parked []int64) error {
	if b.HoldID == 0 || b.BoundBy != BoundByAdd && b.BoundBy != BoundByMatch && b.BoundBy != BoundByDelivery && b.BoundBy != BoundByPick {
		return fmt.Errorf("keep: invalid binding")
	}
	if b.BoundAt.IsZero() {
		b.BoundAt = s.now()
	}
	if k.Revision != b.KeepRevision {
		return ErrStale
	}
	if !k.covers(b.TitleKey) {
		return fmt.Errorf("keep: invalid binding title")
	}
	if ok, err := s.wanted(ctx, k.ID); err != nil || !ok {
		return cmp.Or(err, ErrStale)
	}
	return s.replaceChoice(ctx, b, former, parked)
}

// setChoice writes the choice, and tells the title's other rows whom it is for, and that there is
// a torrent to look at (markBeside), also if this row had it before: it can have been put back.
// With ErrStale it wrote nothing: the title is another episode's, or a person refuses the copy
// (refusesChoice).
func (s *Store) setChoice(ctx context.Context, b Binding, former choice) error {
	var crc any
	if b.proof != nil {
		crc = b.proof.stored()
	}
	stories, err := s.applied(ctx, "keep", renumberStep)
	if err != nil {
		return err
	}
	var chosen int64
	if b.HoldID != 0 {
		no, err := false, error(nil)
		if no, chosen, err = s.refusesChoice(ctx, b); err != nil || no {
			return cmp.Or(err, ErrStale)
		}
	}
	its := told{keep: b.KeepID}
	set, args := ``, []any{b.HoldID, b.ReleaseID, crc, b.FilePath, b.FileSize, b.BoundBy, ms(b.BoundAt)}
	if b.HoldID != 0 {
		about, marked, err := s.About(ctx, b.KeepID, b.TitleKey)
		if err != nil {
			return err
		}
		if same, _ := about.Same(b.Story); marked && !same && b.HoldID == former.hold {
			if m, err := s.Marked(ctx, b.KeepID, b.TitleKey); err != nil {
				return err
			} else if !m.Allows(m.Content, b.FilePath) && !(b.BoundBy == BoundByPick && m.Confirms(about, b.Story)) {
				return ErrStale // the file it was marked with
			}
		}
		story, ok := about.bound(b.Story, marked)
		if !ok {
			return ErrStale // the file was chosen for another episode, or in another order
		}
		if stories && b.Story != (Story{}) {
			set, args = `story=?,story_number=?,`, append(args, story.id(), story.number())
			its.of = story
		}
	} else if stories {
		// Only another copy ends the mark of a renumbered title.
		set = `renumbered_revision=CASE WHEN renumbered_revision=revision THEN revision+1 END,`
	}
	if b.HoldID != 0 || former.hold != 0 {
		if ok, err := s.applied(ctx, "keep", everHeldStep); err != nil {
			return err
		} else if ok {
			set += `ever_held=1,`
		}
	}
	if ok, err := s.applied(ctx, "keep", upgradeStep); err != nil {
		return err
	} else if ok {
		// What this title's choice calls it was written to the hold just before.
		set += `release_name=COALESCE((SELECT name FROM keep_holds WHERE id=?),''),named_hold=?,`
		args = append(args, b.HoldID, b.HoldID)
	}
	if ok, err := s.applied(ctx, "keep", refusedStep); err != nil {
		return err
	} else if ok && b.HoldID != 0 {
		hold := b.HoldID
		if chosen == 0 {
			hold = 0
		}
		set += `chosen_at=?,chosen_hold=?,`
		args = append(args, chosen, hold)
	}
	if err := changed(s.db.ExecContext(ctx, `UPDATE keep_bindings SET hold_id=NULLIF(CAST(? AS BIGINT),0),release_id=?,payload_crc=?,file_path=?,file_size=?,bound_by=?,bound_at=?,`+set+`revision=revision+1 WHERE keep_id=? AND title_key=? AND revision=?`, append(args, b.KeepID, b.TitleKey, b.Revision)...)); err != nil {
		return err
	}
	if b.HoldID != 0 && slices.ContainsFunc(former.beside, func(hold int64) bool { return hold != b.HoldID }) {
		if err := s.markBeside(ctx, []int64{b.KeepID}); err != nil {
			return err
		}
	}
	if !stories || !former.several {
		return nil
	}
	return s.tellStories(ctx, its)
}

func (s *Store) replaceChoice(ctx context.Context, b Binding, former choice, parked []int64) error {
	if b.upgrades { // while its copy, and what is known of its loss, is as it was
		if err := s.noteReplaced(ctx, b); err != nil {
			return err
		}
	}
	if err := s.setChoice(ctx, b, former); err != nil {
		return err
	}
	if err := s.evidence(ctx, s.db, EvidenceKeep(b.KeepID)); err != nil {
		return err
	}
	if err := s.cancelParked(ctx, parked); err != nil {
		return err
	}
	if b.HoldID != 0 {
		now, err := s.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		if err = s.trackHold(ctx, b.HoldID, now); err != nil {
			return err
		}
	}
	if err := s.rebound(ctx, b); err != nil {
		return err
	}
	// Its loss is one of the things that are warned of.
	if err := s.refreshNeeds(ctx, oneBinding, b.KeepID, b.TitleKey); err != nil {
		return err
	}
	switch former.hold {
	case 0:
		return nil
	case b.HoldID: // of an NZB it can be another file
		return s.scheduleNZB(ctx, former.hold)
	}
	return s.removeUnused(ctx, former.hold)
}

// rebound says of a title that got another binding, or lost its own, what that
// means for its loss and for those of its torrent.
func (s *Store) rebound(ctx context.Context, b Binding) error {
	if any, err := s.AnyLost(ctx); err != nil || !any {
		return err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	c := lossChange{at: at, where: `keep_id=?`, args: []any{b.KeepID}}
	if b.HoldID != 0 {
		if err := s.allowAgain(ctx, b.HoldID, at, b.KeepID); err != nil {
			return err
		}
		c.holds = []int64{b.HoldID}
	}
	return s.changeLosses(ctx, c)
}

// removeUnused drops a hold nothing is bound to any more, or takes its routes
// off the schedule, and of an NZB those of files nobody is bound to. Its routes
// are locked as for trackHold.
func (s *Store) removeUnused(ctx context.Context, id int64) error {
	if err := s.scheduleNZB(ctx, id); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE keep_routes SET next_due=NULL WHERE hold_id=? AND next_due IS NOT NULL AND NOT EXISTS(SELECT 1 FROM keep_bindings WHERE hold_id=?)`, id, id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_holds WHERE id=? AND NOT EXISTS(SELECT 1 FROM keep_bindings WHERE hold_id=?) AND NOT EXISTS(SELECT 1 FROM keep_routes WHERE hold_id=?)`, id, id, id)
	return err
}

func changed(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrStale
	}
	return err
}

// Unbind clears the file choice while retaining the title's history.
func (s *Store) Unbind(ctx context.Context, b Binding) error {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		k, err := lockKeep(ctx, tx, b.KeepID)
		if err != nil {
			return err
		}
		if k.Revision != b.KeepRevision {
			return ErrStale
		}
		st := s.WithTx(tx)
		parked, err := st.lockTitlePark(ctx, k.ID, b.TitleKey)
		if err != nil {
			return err
		}
		former, err := st.lockChoices(ctx, k.ID, b.TitleKey)
		if err != nil {
			return err
		}
		if err = st.lockHolds(ctx, former.hold); err != nil {
			return err
		}
		if err = st.lockHoldRoutes(ctx, former.hold); err != nil {
			return err
		}
		if err := st.replaceChoice(ctx, Binding{KeepID: k.ID, TitleKey: b.TitleKey, Revision: b.Revision}, former, parked); err != nil {
			return err
		}
		return s.notify(ctx, tx)
	})
	if err == nil {
		s.wake(ctx)
	}
	return err
}

// UpdateHistory writes a title's loss window and put-back count.
func (s *Store) UpdateHistory(ctx context.Context, b Binding) error {
	times := make([]int64, len(b.RecentLosses))
	for i, t := range b.RecentLosses {
		times[i] = ms(t)
	}
	raw, err := json.Marshal(times)
	if err != nil {
		return err
	}
	return changed(s.db.ExecContext(ctx, `UPDATE keep_bindings SET recent_losses=?,put_backs=?,history_revision=history_revision+1 WHERE keep_id=? AND title_key=? AND revision=? AND history_revision=?`, string(raw), b.PutBacks, b.KeepID, b.TitleKey, b.Revision, b.HistoryRevision))
}

// Bindings includes titles awaiting a choice.
func (s *Store) Bindings(ctx context.Context, id int64) ([]Binding, error) {
	return s.bindings(ctx, bindingQuery+` WHERE b.keep_id=? ORDER BY b.title_key`, id)
}

const bindingQuery = `SELECT b.keep_id,b.title_key,COALESCE(b.hold_id,0),b.file_path,b.file_size,b.bound_by,b.bound_at,b.revision,b.history_revision,b.recent_losses,b.put_backs,k.revision,b.release_id FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id`

func (s *Store) bindings(ctx context.Context, query string, args ...any) ([]Binding, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Binding
	for rows.Next() {
		var b Binding
		var at int64
		var raw string
		if err := rows.Scan(&b.KeepID, &b.TitleKey, &b.HoldID, &b.FilePath, &b.FileSize, &b.BoundBy, &at, &b.Revision, &b.HistoryRevision, &raw, &b.PutBacks, &b.KeepRevision, &b.ReleaseID); err != nil {
			return nil, err
		}
		var times []int64
		if err := json.Unmarshal([]byte(raw), &times); err != nil {
			return nil, err
		}
		for _, v := range times {
			b.RecentLosses = append(b.RecentLosses, fromMS(v))
		}
		b.BoundAt = fromMS(at)
		out = append(out, b)
	}
	return out, rows.Err()
}
