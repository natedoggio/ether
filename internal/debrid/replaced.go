package debrid

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/store"
)

// replacedGoes is the one table of the services where Ether by itself removes the copy of a
// kept title that a better one has taken the place of. Real-Debrid makes a new item for every
// add, so that the answer to Keep's own add names one that is nobody else's. AllDebrid and
// TorBox give everybody who adds a torrent the same item: there nothing shows who else uses
// it. The others do not say whether an add made its item, or cannot remove one item. A kind
// that serves without items (keepPolicy.serves) can never be here: nothing is there.
var replacedGoes = map[string]bool{config.DebridRealDebrid: true}

// ReplacedGoes reports a service whose replaced copies may be removed (RemoveReplaced).
func ReplacedGoes(kind string) bool { return replacedGoes[kind] }

// ReplacedGoes is that of an account's service. known is that the account is in use.
func (s *Service) ReplacedGoes(providerID string) (goes, known bool) {
	e, err := s.oneAccount(providerID)
	if err != nil {
		return false, false
	}
	return ReplacedGoes(e.config().Kind), true
}

// Why a replaced copy stays, beside the reasons of an account clean-up. No clean-up shows them.
const (
	// ReplacedNotMade: nothing shows that an add of Keep's made this very item.
	ReplacedNotMade CleanupReason = "not_by_keep"
	// ReplacedOtherFiles: it has a file, which may be a video, that was not replaced.
	ReplacedOtherFiles CleanupReason = "other_files"
	// ReplacedNewGone: the service does not have the new copy, or not whole.
	ReplacedNewGone CleanupReason = "new_copy_gone"
	// ReplacedNewUnread: the service did not say so clearly.
	ReplacedNewUnread CleanupReason = "new_copy_unread"
)

// ReplacedItem is an item of an account, with files of it.
type ReplacedItem struct {
	ProviderID, AccountFP string // the account, and its user by Keep's fingerprint
	ID, Hash              string
	Files                 []KeepFile
}

// Replaced is an item that a better copy has taken the place of.
type Replaced struct {
	Old     ReplacedItem // its files are those that were replaced
	ClaimID string       // of the add that made it
	New     ReplacedItem // its files are what the titles have now; the zero value: not a torrent
	// Last is Keep's own last question, asked where the delete leaves. In its transaction it
	// asks still, which is every other question once more, by the very functions that asked it
	// before; still reads what is stored and in memory, writes nothing and asks no service.
	// With an error, of still or of its own, nothing leaves.
	Last func(ctx context.Context, still func(context.Context) error) error

	stored time.Time // when the reading of all that is stored began
}

// errStillStays is still's answer when something keeps the item. What, the removal's result says.
var errStillStays = errors.New("debrid: something keeps the replaced copy")

// besideVideo are the files that come with a video and are none. Anything else may be one.
var besideVideo = map[string]bool{".srt": true, ".ass": true, ".ssa": true, ".sub": true, ".idx": true, ".sup": true, ".vtt": true, ".smi": true,
	".nfo": true, ".txt": true, ".jpg": true, ".jpeg": true, ".png": true, ".sfv": true, ".md5": true, ".url": true}

// covers reports that every one of an item's files that may be a video was replaced.
func (i ReplacedItem) covers(files []KeepFile) bool {
	return len(files) > 0 && !slices.ContainsFunc(files, func(f KeepFile) bool {
		return !besideVideo[strings.ToLower(path.Ext(f.Path))] && !slices.ContainsFunc(i.Files, func(was KeepFile) bool { return was.Path == f.Path && was.Size == f.Size })
	})
}

// RemoveReplaced removes the old copy of c, if Keep's own add made it, all of it was replaced,
// the new copy is there now, and nothing that keeps an item in a person's clean-up keeps it:
// it is that removal of one item (CleanupPreview.remove), with its checks before and where the
// delete leaves. That it was used or kept before is no reason here. src.Kept is asked about it
// too, and leaves out what goes by a name alone.
//
// CleanupLater: something passing is in the way and nothing was sent. Reasons says what it is,
// unless that is the account's own work. After every other outcome it is not asked for again,
// least of all after CleanupUnclear.
func (s *Service) RemoveReplaced(ctx context.Context, c Replaced, src CleanupSources) (res CleanupResult, err error) {
	defer func() {
		if res.Outcome == "" || res.Outcome == CleanupNotSent {
			if res.Outcome = CleanupNotSent; err != nil && (passing(err) || errors.Is(err, ErrCleanupImport) || errors.Is(err, ErrCleanupSlow)) && ctx.Err() == nil && !s.closing() {
				at, _ := RestoreGoesOn(err, s.now())
				res = CleanupResult{Outcome: CleanupLater, After: at}
				if errors.Is(err, ErrCleanupImport) {
					res.Reasons = []CleanupReason{CleanupImport}
				}
				err = nil
			}
		}
		if res.Outcome == CleanupSkipped && (CleanupUse{res.Reasons}).ends() {
			res.Outcome = CleanupLater
		}
		if res.Outcome == CleanupLater && res.Item && len(res.Reasons) == 0 {
			res.Reasons = []CleanupReason{CleanupPlaying} // taken up at the last moment
		}
	}()
	if err := s.removalsReady(ctx); err != nil {
		return res, err
	}
	e, err := s.cleanupAccount(c.Old.ProviderID)
	if err != nil {
		return res, err
	}
	if !ReplacedGoes(e.config().Kind) {
		return res, ErrCleanupUnsupported
	}
	if c.Last == nil || src.Kept == nil || c.Old.ID == "" || c.Old.AccountFP == "" || !isInfoHashV1(c.Old.Hash) {
		return res, ErrCleanupUnavailable
	}
	stays := func(why CleanupReason) (CleanupResult, error) {
		return CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{why}}, nil
	}
	if made, err := s.keepMade(ctx, c, ""); err != nil {
		return res, err
	} else if !made {
		return stays(ReplacedNotMade)
	}
	p, res, err := s.replacedPreview(ctx, e, c, src)
	if err != nil || p == nil {
		return res, err
	}
	if young := p.reading.Display[p.reading.Rows[0]].Added.Add(cleanupMinAge + cleanupClockMargin); young.Unix() > 0 && s.now().Before(young) {
		// Nothing is written down for what is known to be too early.
		return CleanupResult{Outcome: CleanupLater, Reasons: []CleanupReason{CleanupRecent}, After: young.Add(time.Second)}, nil
	}
	// All that is stored is read here, where nothing waits for it. The last question reads only
	// what was stored since.
	p.replaced.stored = s.now()
	if private, err := s.noteAllStored(ctx); err != nil {
		return res, err
	} else if private[c.Old.Hash] {
		return stays(CleanupPrivate) // for all anybody can tell
	}
	// The new copy is looked at last before the removal, which has 20 seconds of its own.
	if c.New.ProviderID != "" || c.New.Hash != "" {
		there, err := s.itemThere(ctx, c.New)
		switch {
		case err != nil && (passing(err) || errors.Is(err, context.Canceled)):
			return res, err
		case err != nil:
			return stays(ReplacedNewUnread)
		case !there:
			return stays(ReplacedNewGone)
		}
	}
	permit := &CleanupPermit{preview: p, rows: map[int]CleanupChoice{0: {Used: true}}, until: s.now().Add(keepReadTimeout)}
	return p.remove(ctx, permit, 0, func(_ context.Context, _ *entry, files []KeepFile) (CleanupResult, error) {
		if !c.Old.covers(files) {
			return stays(ReplacedOtherFiles)
		}
		return CleanupResult{}, nil
	})
}

// replacedPreview is a preview of the old copy alone, as it is on the account now. Without one
// the result says why.
func (s *Service) replacedPreview(ctx context.Context, e *entry, c Replaced, src CleanupSources) (p *CleanupPreview, res CleanupResult, err error) {
	current := func() bool {
		now, err := s.cleanupAccount(c.Old.ProviderID)
		return err == nil && now == e && !s.closing()
	}
	at := s.now()
	err = s.readForKeep(ctx, e, current, func(ctx context.Context) error {
		if account, err := keepAccountNow(ctx, e); err != nil {
			return err
		} else if !current() || account != c.Old.AccountFP {
			return ErrRestoreAccount
		}
		k := e.keepKnown()
		got := keepLookupWhole(ctx, e.p, ObservedTorrent, c.Old.ID)
		switch {
		case got.Err != nil:
			return got.Err
		case got.Answer == KeepGone:
			s.keepGone(e, k, c.Old.ID)
			res.Outcome = CleanupGone
			return nil
		case got.Answer != KeepPresent || got.Hash != c.Old.Hash:
			res.Outcome = CleanupChanged
			return nil
		case got.State != ObservedFinished:
			res = CleanupResult{Outcome: CleanupSkipped, Reasons: []CleanupReason{CleanupState}}
			return nil
		}
		item := ObservedItem{Kind: ObservedTorrent, ID: c.Old.ID, Hash: got.Hash, State: got.State}
		p = &CleanupPreview{service: s, sources: src, replaced: &c, uses: make([]CleanupUse, 1), results: make([]CleanupResult, 1),
			reading: Observation{ProviderID: c.Old.ProviderID, Kind: e.config().Kind, AccountFP: c.Old.AccountFP, CredentialFP: e.accountFP(), At: at,
				Coverage: CoverageComplete, Rows: []ObservedItem{item}, Display: map[ObservedItem]ObservedDisplay{item: got.added}, Current: current, whole: &keepWhole{}}}
		return nil
	})
	return p, res, err
}

// ends reports a row that only something passing keeps: a use, an add or a removal, what they
// leave until they are settled, or that it is new. It is asked about again. No list that a
// person looks at waits for these, but nobody waits here (passes).
func (u CleanupUse) ends() bool {
	return u.Protected() && !slices.ContainsFunc(u.Reasons, func(why CleanupReason) bool {
		switch why {
		case CleanupPlaying, CleanupLeased, CleanupAcquiring, CleanupPending, CleanupOpenClaim, CleanupRemoving, CleanupRecent:
			return false
		}
		return true
	})
}

// keepMade reports that Keep's own add, by this installation, made the old copy, by what the
// service answered to it, and that no other record of an add names the item. own is the
// removal's record. A claim under any login of the service counts against it.
func (s *Service) keepMade(ctx context.Context, c Replaced, own string) (made bool, err error) {
	accounts, err := s.claimAccounts(ctx, config.DebridRealDebrid)
	if err != nil || len(accounts) == 0 || s.opts.InstallID == "" || c.ClaimID == "" {
		return false, err
	}
	against := false
	err = s.readStored(ctx, func(rows *sql.Rows) error {
		var claim, hash, install, by, purpose, state, origin, proof, removing string
		var removed int64
		if err := rows.Scan(&claim, &hash, &install, &by, &purpose, &state, &origin, &proof, &removing, &removed); err != nil {
			return err
		}
		switch stands := removed == 0 && (removing == "" || removing == removeKept); {
		case claim == own:
		case removalAlone(purpose):
			against = against || removed != 0 // given up it says nothing, and under way it is CleanupRemoving
		case claim == c.ClaimID && stands && strings.EqualFold(hash, c.Old.Hash) && install == s.opts.InstallID && purpose != purposeAccountRestore &&
			(by == lane.KeepAdd.String() || by == lane.KeptPutBack.String()) && state == claimAcked && origin == originCreated && proof == proofStrong:
			made = true
		default:
			against = true
		}
		return nil
	}, `SELECT claim_id,info_hash,install_id,lane,purpose,state,origin,proof,remove_state,removed_at FROM debrid_claims
 WHERE account_fp IN (`+store.Placeholders(len(accounts))+`) AND item_kind='`+itemTorrent+`' AND item_id=?`, append(accounts, c.Old.ID)...)
	return made && !against, err
}

// itemThere asks the service at this moment whether the item is there, on the account of that
// user, is that torrent, is finished and has every one of the files. An answer that leaves one
// of them open is an error.
func (s *Service) itemThere(ctx context.Context, i ReplacedItem) (there bool, err error) {
	if i.ID == "" || i.AccountFP == "" || !isInfoHashV1(i.Hash) || len(i.Files) == 0 {
		return false, ErrListIncomplete // nothing says where it is
	}
	e, err := s.oneAccount(i.ProviderID)
	if err != nil {
		return false, err
	}
	current := func() bool {
		now, err := s.oneAccount(i.ProviderID)
		return err == nil && now == e && !s.closing()
	}
	err = s.readForKeep(ctx, e, current, func(ctx context.Context) error {
		if account, err := keepAccountNow(ctx, e); err != nil {
			return err
		} else if account != i.AccountFP {
			return ErrRestoreAccount
		}
		k := e.keepKnown()
		got := keepLookupWhole(ctx, e.p, ObservedTorrent, i.ID)
		switch {
		case got.Err != nil:
			return got.Err
		case got.Answer == KeepGone:
			s.keepGone(e, k, i.ID)
			return nil
		case got.Answer != KeepPresent:
			return ErrListIncomplete
		case !strings.EqualFold(got.Hash, i.Hash) || got.State != ObservedFinished:
			return nil
		}
		facts, err := keepCopyFacts(ctx, e.p, i.Hash, i.ID, i.Files)
		switch {
		case errors.Is(err, ErrGone):
			return nil
		case err != nil:
			return err
		case !current():
			return ErrRestoreAccount
		case slices.Contains(facts, KeepCopyLacks):
			return nil
		case slices.Contains(facts, KeepCopyUnknown):
			return ErrListIncomplete
		}
		there = true
		return nil
	})
	return there && err == nil, err
}

// last asks Keep's last question of a replaced copy, as its delete is about to leave. What
// Keep's transaction holds up waits no longer than any last check does.
func (c *Replaced) last(ctx context.Context, still func(context.Context) bool) error {
	ctx, cancel := context.WithTimeout(ctx, lastCheckTimeout)
	defer cancel()
	err := c.Last(ctx, func(ctx context.Context) error {
		if !still(ctx) {
			return errStillStays
		}
		return nil
	})
	if deadline, _ := ctx.Deadline(); errors.Is(ctx.Err(), context.DeadlineExceeded) || !time.Now().Before(deadline) {
		// Whatever a database makes of that. A yes that comes too late is none, by the clock:
		// ctx can hear of it later.
		return errors.Join(errCleanupUndecided, err)
	}
	return cmp.Or(err, ctx.Err())
}
