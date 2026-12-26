package keep

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A kept title's copy can be replaced by a better one (JobUpgrade). keep_bindings
// says by which name its copy was chosen: that of the hold is the last one that any
// title or list called the content. keep_replaced has the copies that a title let go
// for a better one. It goes back to none of them by itself, whatever the settings
// are by then; a repair and a person may.
const upgradeStep = 52

// UpgradeStep is the version of Keep's schema a server has to know before a copy is
// replaced by a better one.
const UpgradeStep = upgradeStep

func init() {
	// named_hold is the hold that release_name is of: a server from before this step
	// changes the choice and leaves both. A name of another hold is none.
	store.Register("keep", upgradeStep, `
ALTER TABLE keep_bindings ADD COLUMN release_name TEXT NOT NULL DEFAULT '';
ALTER TABLE keep_bindings ADD COLUMN named_hold BIGINT NOT NULL DEFAULT 0;
CREATE TABLE keep_replaced(
 keep_id INTEGER NOT NULL REFERENCES keep_titles(id) ON DELETE CASCADE,
 protocol TEXT NOT NULL,
 content_key TEXT NOT NULL,
 name TEXT NOT NULL DEFAULT '',
 why TEXT NOT NULL,
 at BIGINT NOT NULL,
 PRIMARY KEY(keep_id,protocol,content_key)
);`)
}

// BoundCopy is the copy a title is bound to.
type BoundCopy struct {
	Hold     Hold
	Name     string // the name it was chosen by
	File     string
	FileSize int64
	BoundBy  BoundBy
	Revision int64 // of the binding
}

// Copy is it as a comparison sees it.
func (c BoundCopy) Copy() core.KeepCopy {
	return core.KeepCopy{Name: c.Name, File: c.File, Size: c.FileSize}
}

// namedSQL is the name that the copy of a binding b was chosen by, "" if that is not
// known: then it is that of the hold.
const namedSQL = `CASE WHEN b.named_hold=b.hold_id THEN b.release_name ELSE '' END`

// BoundCopy reads the copy a title is bound to, whether it is still there or not;
// ErrNotFound for a title without one.
func (s *Store) BoundCopy(ctx context.Context, keepID int64, title core.RatingKey) (c BoundCopy, err error) {
	named := `''`
	if ok, err := s.applied(ctx, "keep", upgradeStep); err != nil {
		return c, err
	} else if ok {
		named = namedSQL
	}
	err = s.db.QueryRowContext(ctx, `SELECT `+named+`,b.file_path,b.file_size,b.bound_by,b.revision,b.hold_id FROM keep_bindings b WHERE b.keep_id=? AND b.title_key=? AND b.hold_id IS NOT NULL`, keepID, int64(title)).
		Scan(&c.Name, &c.File, &c.FileSize, &c.BoundBy, &c.Revision, &c.Hold.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return BoundCopy{}, ErrNotFound
	}
	if err == nil {
		c.Hold, err = s.Hold(ctx, c.Hold.ID)
	}
	c.Name = cmp.Or(c.Name, c.Hold.Name)
	return c, err
}

// An upgrade (JobUpgrade) looks once for something better than the copy a title has,
// for a person who pressed Search. It is silent: the title has its copy from its
// beginning to its end, so whatever becomes of it nobody has anything to see to
// (jobOutcome). What is better the matcher says, by the title's own profile, whenever
// a copy is about to be bound. Until that is done the binding stays, and a losing copy
// stays on its account, tied to nothing.
//
// A loss comes first. The leader ends an upgrade when it looks at the loss of its title
// (repairTorrent), and nothing of one is sent or bound before that. Only an add that is
// open by then is seen through: what it brings is bound without a comparison, for there
// is nothing to compare it with.

// Nobody has to press for one. The leader makes it as well for what the feeds brought
// (copyfed.go), with the releases to try written down as the answer of its search: it
// never asks a source. It comes after everything else that is due.

// Automatic reports whether the job is an upgrade that nobody pressed for. A press has
// a batch.
func (j Job) Automatic() bool { return j.Kind == JobUpgrade && j.Batch == "" }

// upgradeTries is how many releases an upgrade tries: adds sent and NZBs looked into.
const upgradeTries = 3

var (
	// ErrUpgradesOff refuses a Search for a title that has its copy: its profile
	// replaces none.
	ErrUpgradesOff = errors.New("keep: the title's profile upgrades nothing")
	// ErrUnknownTarget refuses it where nobody can tell what the profile upgrades to,
	// and ErrUnknownCopy where the name of the copy does not say what it is.
	ErrUnknownTarget = errors.New("keep: what the title's profile upgrades to is not known")
	ErrUnknownCopy   = errors.New("keep: the quality of the title's copy is not known")
	// ErrReached passes over it in a list of titles: the copy is what its profile wants.
	ErrReached = errors.New("keep: the title's copy is at its profile's target")
	// ErrAccountFrozen refuses it while the account that has the copy cannot be
	// believed.
	ErrAccountFrozen = errors.New("keep: the account that has the copy is not believed now")

	// ErrChosen is ErrPicked of a title whose copy itself a person chose, or a strict
	// pin does: it is not replaced, and there is no pick to drop.
	ErrChosen = fmt.Errorf("keep: the title's copy is chosen: %w", ErrPicked)

	// ErrOff is the answer of a comparison while Keep is switched off.
	ErrOff = errors.New("keep is off")

	errNoCopy = errors.New("keep: the title has no copy to replace")
	// errUnsure is that of a title whose NZB is not known as lost, and cannot be said to be there
	// now, whatever the reason: whoever searches for what is missing passes it by, for it has a
	// copy, and a person may search for it.
	errUnsure = fmt.Errorf("%w: it is not sure that it is there", errNoCopy)
)

// Refusal says why a title may not have a better copy, "" if it may.
type Refusal string

const (
	RefusedNow  Refusal = "now"  // that passes: whoever has something for it asks again
	RefusedEver Refusal = "ever" // somebody has to change it, and then something new comes
)

// refusal is the one place that says which refusal, of upgradable or a comparison, is
// which. Any other error is one.
func refusal(err error) (Refusal, error) {
	switch {
	case err == nil:
		return "", nil
	case errors.Is(err, ErrAccountFrozen), errors.Is(err, ErrPending), errors.Is(err, errNoCopy), errors.Is(err, ErrOff):
		return RefusedNow, nil
	case errors.Is(err, ErrPicked), errors.Is(err, ErrRenumbered):
		return RefusedEver, nil
	}
	return "", err
}

// allowed takes what refuses an upgrade for a no, and any other error for one.
func allowed(err error) (bool, error) {
	no, err := refusal(err)
	return no == "" && err == nil, err
}

// upgradable is the one rule for whether the title of j, which is wanted, may get a
// better copy: when the job is made and claimed, before a send, and when a copy is
// bound. The title is Ready by its own copy (replaceable), nobody chose that by hand, no strict pin
// says which it has to be, and the title is kept for the episode at its key, as far as anybody knows. An add of
// j that is open is followed whatever has become of the copy meanwhile. Whether the
// profile replaces copies is asked with the comparison, for this runs in the
// database's transactions. nil, or why it may not.
func (s *Store) upgradable(ctx context.Context, j Job) error {
	c, err := s.BoundCopy(ctx, j.KeepID, j.TitleKey)
	if errors.Is(err, ErrNotFound) {
		return errNoCopy
	} else if err != nil {
		return err
	}
	open, err := s.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return err
	}
	var frozen error
	if j.ID == 0 || !slices.ContainsFunc(open, func(d Dispatch) bool { return d.JobID == j.ID }) {
		if frozen = s.replaceable(ctx, j.KeepID, j.TitleKey); frozen != nil && !errors.Is(frozen, ErrAccountFrozen) {
			return frozen
		}
	}
	if _, seen, err := s.about(ctx, j.KeepID, j.TitleKey); err != nil || seen != 0 {
		return cmp.Or(err, ErrRenumbered)
	}
	if c.BoundBy == BoundByPick {
		return ErrChosen
	}
	if pinned, err := s.strictPin(ctx, j.TitleKey); err != nil || pinned {
		return cmp.Or(err, ErrChosen)
	}
	if ok, err := s.applied(ctx, "keep", upgradeStep); err != nil || !ok {
		return cmp.Or(err, ErrPending)
	}
	return frozen
}

// replaceable is nil for a title that its row calls Ready (StateOf), so that whoever sees
// it as anything else searches for it as ever: nothing has written down that its copy is
// lost, and an account that is believed has it.
func (s *Store) replaceable(ctx context.Context, keep int64, title core.RatingKey) error {
	if lost, err := s.HasNoCopy(ctx, keep, title); err != nil || lost {
		return cmp.Or(err, errNoCopy)
	}
	configured, ok := s.configuredNow()
	if !ok {
		return errNoCopy // no row says anything
	}
	rows, _, err := s.readRows(ctx, Evidence{Configured: configured}, oneBinding, keep, title)
	if err != nil {
		return err
	}
	if len(rows) == 1 && rows[0].NZB != nil && !rows[0].NZB.gone && rows[0].State.Kind != Ready {
		return errUnsure
	}
	if len(rows) != 1 || rows[0].State.Kind != Ready {
		return errNoCopy
	}
	frozen, err := s.frozenNow(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows[0].Routes {
		if !frozen[r.AccountFP] && r.Selection.Covers(rows[0].FilePath) && (r.Status == RoutePresent || r.Status == RouteCached) {
			return nil
		}
	}
	return ErrAccountFrozen
}

// giveWay ends the upgrade j for other work of its title, whose keep and jobs are
// locked. ErrNotFound: nothing is at work for the title now. While an add of the title
// is open j stays, for that is followed.
func (s *Store) giveWay(ctx context.Context, j Job) error {
	open, err := s.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	if err != nil || len(open) > 0 {
		return err
	}
	if _, err := s.byIDs(ctx, cancelActive+` WHERE id`, []int64{j.ID}); err != nil {
		return err
	}
	return ErrNotFound
}

// upgradeAsk is what is read, before the transaction that makes an upgrade, of the
// copy it is to replace: which binding it was and with which profile, and what keeps
// the profile from replacing it.
type upgradeAsk struct {
	revision int64
	profile  string
	no       error
	reached  bool // the copy is at the profile's target
}

// askUpgrade reads that for the title at key, for each row that is pressed (pressedRows) by
// its ID. It asks no provider.
func (s Service) askUpgrade(ctx context.Context, key core.RatingKey) (map[int64]upgradeAsk, error) {
	rows, err := s.Store.pressedRows(ctx, key, s.version)
	if errors.Is(err, ErrNotFound) {
		return nil, nil // the press itself says so
	} else if err != nil {
		return nil, err
	}
	known := sync.OnceValues(func() (bool, error) {
		if s.UpgradesKnown == nil {
			return true, nil
		}
		return s.UpgradesKnown(ctx)
	})
	out := make(map[int64]upgradeAsk, len(rows))
	for _, k := range rows {
		out[k.ID] = s.askUpgradeOf(ctx, k, known)
	}
	return out, nil
}

// askUpgradeOf is askUpgrade for the row k. known is UpgradesKnown.
func (s Service) askUpgradeOf(ctx context.Context, k Keep, known func() (bool, error)) (a upgradeAsk) {
	c, err := s.Store.BoundCopy(ctx, k.ID, k.TitleKey)
	if err != nil {
		return upgradeAsk{no: err}
	}
	target, ok := s.UpgradeTarget(ctx, k, TitleRow{Binding: Binding{KeepID: k.ID, TitleKey: k.TitleKey, HoldID: c.Hold.ID}})
	a = upgradeAsk{revision: c.Revision, profile: k.Profile, reached: ok && target.State == core.KeepTargetReached}
	switch {
	case c.BoundBy == BoundByPick:
		a.no = ErrChosen
	case !ok:
		a.no = ErrUnknownTarget
	case target.State == core.KeepTargetOff:
		a.no = ErrUpgradesOff
	case target.State == core.KeepTargetUnknown && target.Why == core.KeepWhyUnknownCopy:
		a.no = ErrUnknownCopy
	case target.State == core.KeepTargetUnknown:
		a.no = ErrUnknownTarget
	default:
		if known, err := known(); err != nil || !known {
			a.no = cmp.Or(err, ErrOlderServer)
		}
	}
	return a
}

// startUpgrade makes the upgrade next, that a Search asks for or the leader, in place of the title's job
// cur if it has one, in the transaction that has the title locked. made is false for a
// title without a copy to replace, for which Search is what it always was. One at its
// target is looked for as well if a person pressed for it: its group may have repaired
// the release.
func (s *Store) startUpgrade(ctx context.Context, k Keep, key core.RatingKey, ask searchAsk, cur *Job, next Job) (j Job, made bool, err error) {
	a := ask.better[k.ID]
	if _, givenUp, err := s.asks(ctx, k.ID, ask.now); err != nil || givenUp {
		return Job{}, false, err
	}
	switch err := s.upgradable(ctx, Job{KeepID: k.ID, TitleKey: key}); {
	case errors.Is(err, errNoCopy), errors.Is(err, ErrRenumbered):
		return Job{}, false, nil
	case err != nil:
		return Job{}, true, err
	}
	c, err := s.BoundCopy(ctx, k.ID, key)
	switch {
	case err != nil:
		return Job{}, true, err
	case c.Revision != a.revision || k.Profile != a.profile:
		return Job{}, true, ErrChanged
	case a.no != nil:
		return Job{}, true, a.no
	case ask.list && a.reached:
		return Job{}, true, ErrReached
	}
	if cur != nil {
		j, err = s.supersede(ctx, *cur, next)
	} else {
		j, err = s.addJob(ctx, next)
	}
	return j, true, err
}

const looksForBetterSQL = `SELECT batch FROM keep_jobs WHERE keep_id=? AND title_key=? AND status IN ('queued','running','waiting') AND kind=?`

// LooksForBetter reports whether a better copy of the title of row is looked for: a
// person asked for it, and it works or waits, or an add of one that nobody pressed for
// is open. Before that such a one gives way to a Search and is not worth a word.
func (s Service) LooksForBetter(ctx context.Context, row TitleRow) (bool, error) {
	var batch string
	err := s.Store.db.QueryRowContext(ctx, looksForBetterSQL,
		row.KeepID, int64(row.TitleKey), string(JobUpgrade)).Scan(&batch)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && (batch != "" || row.AddOpen), err
}

// nzbsTried are the releases of the NZBs that the job has looked into.
func (j Job) nzbsTried() map[string]bool {
	nzbs := map[string]bool{}
	for _, a := range j.Attempts {
		if a.Content == "" && (a.nzb() || a.Outcome == NZBUnproven || a.Outcome == AttemptUnfit || a.Account == UsenetProvider) {
			nzbs[a.ReleaseID] = true
		}
	}
	return nzbs
}

// MayTry reports whether the upgrade j may still try the release id of the torrent
// content, "" for an NZB: it has a try left, or began with that NZB, and said nothing
// of it yet but when to look again.
func (j Job) MayTry(id, content string) bool {
	return (j.TriesLeft(0) || content == "" && j.nzbsTried()[id]) && !Spent(j.Attempts, id, content) && !slices.ContainsFunc(j.Attempts, func(a Attempt) bool {
		return a.about(id, content) && (a.Outcome == AttemptUnfit || a.Outcome == AttemptNoFile || a.Outcome == NZBUnproven)
	})
}

// EndUpgrade ends the upgrade j, with an outcome that warns nobody on an older server
// either.
func (j *Job) EndUpgrade() {
	j.Status, j.Outcome, j.Reason, j.Park, j.SelectionStop, j.Found = JobFailed, JobNoRelease, "", "", "", false
	j.RetryAt, j.WaitUntil, j.WaitingSince = time.Time{}, time.Time{}, time.Time{}
	j.WaitProviderID, j.WaitAccountFP, j.FlagAt = "", "", time.Time{}
}

// Replaced are the contents that the title of a keep let go for better ones.
func (s *Store) Replaced(ctx context.Context, keep int64) (map[string]bool, error) {
	out := map[string]bool{}
	return out, s.each(ctx, `SELECT content_key FROM keep_replaced WHERE keep_id=?`, func(rows *sql.Rows) error {
		var content string
		err := rows.Scan(&content)
		out[content] = true
		return err
	}, keep)
}

// noteReplaced writes down the copy that the choice b of an upgrade is to replace, in
// the transaction that replaces it. If the title has lost it since, nothing better took
// its place, and it may come back. ErrStale: b was not compared with a copy that is
// there, as it is now.
func (s *Store) noteReplaced(ctx context.Context, b Binding) error {
	if lost, err := s.HasNoCopy(ctx, b.KeepID, b.TitleKey); err != nil || lost {
		return err
	}
	was, err := s.BoundCopy(ctx, b.KeepID, b.TitleKey)
	if err != nil {
		return err
	}
	if b.Better == "" || b.Beside != was.Revision || was.Hold.ID == b.HoldID {
		return ErrStale
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_replaced(keep_id,protocol,content_key,name,why,at) VALUES(?,?,?,?,?,?)
ON CONFLICT(keep_id,protocol,content_key) DO UPDATE SET name=excluded.name,why=excluded.why,at=excluded.at`,
		b.KeepID, was.Hold.Protocol, was.Hold.ContentKey, was.Name, string(b.Better), ms(at)); err != nil {
		return err
	}
	if err := s.displaced(ctx, b, was, at); err != nil {
		return err
	}
	return s.record(ctx, at, HistoryEvent{Title: b.TitleKey, Keep: b.KeepID, Event: EventReplaced, Result: string(b.Better), Name: was.Name, Size: was.FileSize,
		Detail: HistoryDetail{Replacement: replacement(was.Hold.ID, b.HoldID, at)}})
}
