package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

var ErrForbidden = errors.New("keep: permission denied")

// errNoHomeProfile: nothing can be kept, for there is no profile to choose by.
var errNoHomeProfile = errors.New("keep: missing home profile")

// Principal comes from console authentication. The zero role grants nothing.
type Principal struct {
	ID    int64
	Owner bool
	Role  admins.Role
}

func (p Principal) allows(permission string) bool {
	return p.Owner || p.ID > 0 && p.Role.Has(permission)
}

// MayView reports whether p may see what is kept.
func (p Principal) MayView() bool { return p.allows("sources.view") }

func (p Principal) reason() Reason {
	return Reason{Reason: "owner", Source: strconv.FormatInt(p.ID, 10)}
}

// ProfileFor resolves the effective library profile for a principal and title.
// An empty result requests fallback to the home profile (user ID zero).
type ProfileFor func(context.Context, int64, core.RatingKey) (string, error)

type Service struct {
	Store *Store
	// Enabled is the owner's switch for Keep as a whole; nil is off.
	Enabled    func() bool
	ProfileFor ProfileFor
	// Configured is the current credential fingerprint of each enabled
	// debrid provider, read for each page (Evidence.Configured).
	Configured func() map[string]string
	// Titles names catalogued titles from the local mirror; optional.
	Titles func(context.Context, []core.RatingKey) ([]core.Title, error)
	// HomeWaits are those of the films, as Titles names them, that are in
	// cinemas and not searched for before they are out at home; optional.
	HomeWaits func(context.Context, []core.Title) (map[core.RatingKey]HomeWait, error)
	// NoSources reports whether the settings leave nobody to ask for a title in the
	// version; optional.
	NoSources func(core.KeepAsker) bool
	// Tracks reads the stored probes of files (Media); optional.
	Tracks func(context.Context, []vault.TrackTarget) (map[vault.TrackTarget]core.MediaInfo, error)
	// CatalogTitle, Review and HeldOn serve a candidate review (candidates.go):
	// the catalogued title, Keep's own search with what it ruled out, and one
	// reading of the accounts: which have each listed info hash, and whether one
	// missing from on is proven to be on no account (debrid.Service.KeepHeldOn).
	// Without CatalogTitle or Review a review fails.
	CatalogTitle func(context.Context, core.RatingKey) (*core.Title, error)
	// StoredTitle is the title as the catalogue has it stored, also one it does
	// not show: which episode a key is. Without it that is not known.
	StoredTitle func(context.Context, core.RatingKey) (*core.Title, error)
	Review      func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error)
	// ReviewVersions is Review for several versions of a title with one search. Without it none
	// is looked for at one indexer.
	ReviewVersions func(context.Context, *core.Title, []core.KeepAsker) ([]core.KeepSeasonReview, error)
	HeldOn         func(context.Context) (on map[string][]Place, proven bool)
	// SavedNZBs says of each release whether its NZB is stored; nil: unknown.
	SavedNZBs func(context.Context, []core.Release) ([]bool, error)
	// Later is an NZB with its GUID and link as they are written down, false for one that
	// Keep could not save later (newznab.Manager.KeepLater); nil: none.
	Later func(core.Release) (core.Release, bool)
	// NZBsKnown reports whether every live server knows kept NZBs as this one does
	// (NZBCheckStep); nil for yes.
	NZBsKnown func(context.Context) (bool, error)
	// UpgradesKnown reports that for upgrades (UpgradeStep); nil for yes. Until then
	// none is started.
	UpgradesKnown func(context.Context) (bool, error)
	// ImportKnown reports that for imports (ImportedStep); nil for yes. Until then none
	// begins or is confirmed.
	ImportKnown func(context.Context) (bool, error)
	// ImportVersionsKnown reports that for imports into a version that a person names
	// (ImportVersionStep); nil for yes. Until then none of them begins or is confirmed.
	ImportVersionsKnown func(context.Context) (bool, error)
	// RequestsKnown reports that for requests (RequestStep); nil for yes. Until then none
	// is answered with yes.
	RequestsKnown func(context.Context) (bool, error)
	// MaySee is whether a viewer may see a title, whether it can be played yet or not.
	// Without it nobody can ask for one.
	MaySee func(ctx context.Context, viewer int64, key core.RatingKey) (bool, error)
	// VersionsKnown reports that for further versions (VersionStep); nil for yes. Until
	// then no title gets one.
	VersionsKnown func(context.Context) (bool, error)
	// VersionSourcesKnown reports that for sources of its own at a further version
	// (VersionSourcesStep); nil for yes.
	VersionSourcesKnown func(context.Context) (bool, error)
	// Further are the versions beside the first one that the household keeps a new title
	// with this key in; optional.
	Further func(core.RatingKey) []Version
	// VersionToGive is a further version by its id while the household gives it to titles;
	// optional.
	VersionToGive func(id string) (Version, bool)
	// ListVersionsKnown reports that for lists that name versions (ListVersionsStep); nil for
	// yes. Until then none does.
	ListVersionsKnown func(context.Context) (bool, error)
	// WalksKnown reports that for lists of titles that are searched for (WalkStep); nil for
	// yes. Until then none begins.
	WalksKnown func(context.Context) (bool, error)
	// AddsOn reports whether anything can be added anywhere; nil for yes. While nothing
	// can, such a list rests: what was found would only wait.
	AddsOn func() bool
	// ListShares is what such a list may ask of each source in a day, of those that have a
	// limit that is known; optional. For one version it is of those alone that may be asked
	// for it.
	ListShares func(context.Context, ...core.KeepAsker) ([]SourceShare, error)
	// Source is an indexer that titles can be looked for at, by its ID; ErrNotFound for none.
	// Without it no list for one source begins.
	Source func(ctx context.Context, id string) (OneSource, error)
	// Takers are the accounts that take adds, as in Seasons; optional.
	Takers func() []string
	// Takes says when an account takes a new title of a list of titles; the leader's alone,
	// and optional.
	Takes WhoTakes
	// Compare has the leader compare the show of a kept title with the
	// catalogue at once, and does not wait for it. Nil: when it next does.
	Compare func(core.RatingKey)
	// Season and ReviewSeason serve a season search (seasons.go) besides those:
	// the season an episode can be searched by, and one search ranked for each
	// kept episode, in their order, whose review use is given; its error ends that.
	// EpisodeNumbers has the number of each stored episode in the
	// order the show is set to, without a request, which its key need not say;
	// without it the keys count. PackEpisodes reads a stored file list: rows are one torrent
	// as it was ranked for each of titles; optional. Without Season or
	// ReviewSeason a season search fails.
	Season func(*core.Title) (int, bool)
	// Covers reports whether a search for the versions of asked asks all that may be asked
	// for as too; nil: nobody knows, and then it does not (resolver.KeepCovers).
	Covers         func(asked []core.KeepAsker, as core.KeepAsker) bool
	ReviewSeason   func(ctx context.Context, of []core.KeepSeasonEpisode, use func(core.KeepSeasonReview) error) error
	EpisodeNumbers func(ctx context.Context, show core.RatingKey) (map[core.RatingKey]core.EpisodeNumber, error)
	PackEpisodes   func(ctx context.Context, rows []core.Release, titles []*core.Title) (has []bool, known bool, err error)
	// Target is where a copy with that release name is with what its profile upgrades to; optional.
	Target func(t *core.Title, profile string, release string) (core.KeepTarget, error)
	// Work admits a review to the server's lifetime work: shutdown cancels
	// it and waits for it, and admits none after it begins. Nil runs a
	// review detached (tests).
	Work func(context.Context) (context.Context, func(), bool)
	// Episodes is what the catalogue has stored of a show's episodes, for a
	// preview. It asks no provider.
	Episodes func(context.Context, core.RatingKey) (core.EpisodeList, error)
	// KnownProfile reports whether there is a library profile of that name; nil: any.
	KnownProfile func(string) bool
	// FurtherVersion is a further version of the household by its id.
	FurtherVersion func(id string) (Version, bool)
	// ReadSource is what a list has (Lists.Read), for its preview.
	ReadSource func(ctx context.Context, source string) (ListReading, error)
	// ViewerOf is the viewer whose own list a source is, 0 for none: what another
	// viewer wants is not for everybody (sees, mayRead). Optional.
	ViewerOf func(source string) int64
	// MayTarget is whether somebody who is not the owner may see what is another
	// viewer's, or change it, whatever their permissions. Without it nobody may.
	MayTarget func(ctx context.Context, viewer int64, change bool) bool
	// Person is what somebody is called who switched a list on, empty for one who is
	// gone. Optional.
	Person func(ctx context.Context, id int64) (string, error)
	// ListNeeds is what is missing before a list can be switched on. Without it
	// none can.
	ListNeeds func(context.Context) ([]ListNeed, error)
	version   string // OfVersion
}

// OfVersion is s with its presses on a title for the version id alone (Version.ID): search,
// retry, the lists to pick from, a pick and the end of one. A title that is not kept in
// that is ErrNotFound. For "" they are for the title, as they are without it: a search and
// a retry for each version that wants it, a list and a pick for the first one.
func (s Service) OfVersion(id string) Service {
	s.version = id
	return s
}

// On reports whether Keep is switched on. The API asks before every change.
func (s Service) On() bool { return s.Enabled != nil && s.Enabled() }

// HomeWait is what a film in cinemas waits for: Date is its known home release
// date, zero if none is, and From when it is searched for at the latest.
type HomeWait struct{ Date, From time.Time }

// Keep records the wish and, for a film or episode, its first job atomically.
// A show is kept with the default policy (KeepShow).
func (s Service) Keep(ctx context.Context, p Principal, key core.RatingKey) (Keep, error) {
	if !p.allows("sources.manage") {
		return Keep{}, ErrForbidden
	}
	k := Keep{TitleKey: key, Scope: ScopeTitle, Slot: AutoSlot}
	switch key.Kind() {
	case core.KindShow:
		return s.KeepShow(ctx, p, key, nil)
	case core.KindMovie, core.KindEpisode:
	default:
		return Keep{}, errors.New("keep: expected a film, episode or show")
	}
	// An episode that is not known now gets its id at the next comparison.
	at, _, err := s.episodeAt(ctx, key)
	if err != nil {
		return Keep{}, err
	}
	k.story = at.Story
	existing, err := s.Store.addExisting(ctx, k, p.reason())
	if !errors.Is(err, ErrNotFound) {
		if err != nil {
			existing = Keep{}
		}
		return existing, s.refused(key, err)
	}
	if former, err := s.keptBefore(ctx, key, at); err != nil {
		return Keep{}, err
	} else if former != 0 {
		return Keep{}, s.refused(former, ErrRenumbered)
	}
	// Resolve outside the write transaction. If another first press wins
	// meanwhile, the upsert below preserves its settings.
	if k.Profile, err = s.profile(ctx, p, key); err != nil {
		return Keep{}, err
	}
	k, err = s.Store.add(ctx, s.inVersions(ctx, k), p.reason(), rand.Text())
	return k, s.refused(key, err)
}

// profile is the library profile the title is kept with for p, else the home
// profile.
func (s Service) profile(ctx context.Context, p Principal, key core.RatingKey) (string, error) {
	profile, err := s.ProfileFor(ctx, p.ID, key)
	if err == nil && profile == "" && p.ID != 0 {
		profile, err = s.ProfileFor(ctx, 0, key)
	}
	if err == nil && profile == "" {
		err = errNoHomeProfile
	}
	return profile, err
}

// keptBefore is the key of its show the episode is still kept under although
// it is not there any more; 0 if there is none. That title is on its way to
// here.
func (s Service) keptBefore(ctx context.Context, key core.RatingKey, now CatalogueStory) (core.RatingKey, error) {
	keys, err := s.Store.keptFor(ctx, now.Story, key)
	if err != nil {
		return 0, err
	}
	for _, k := range keys {
		at, linked, err := s.episodeAt(ctx, k)
		if err != nil {
			return 0, err
		}
		if same, _ := at.Same(now.Story); !same && !linked && at.Show == now.Show {
			return k, nil
		}
	}
	return 0, nil
}

// Unkeep returns true only when the last reason was removed.
func (s Service) Unkeep(ctx context.Context, p Principal, id int64) (bool, error) {
	if !p.allows("sources.manage") {
		return false, ErrForbidden
	}
	return s.Store.RemoveReason(ctx, id, p.reason())
}

// ConfirmLoss ends the freeze of the account a provider entry uses and accepts
// the frozen set as it was shown (FrozenAccount.Set): what is missing is gone,
// what is listed as failed is failed, and neither counts towards another
// freeze. When anything of the set has changed since, or the entry is switched
// off or has another key, it changes nothing and returns ErrStale.
func (s Service) ConfirmLoss(ctx context.Context, p Principal, provider, set string) error {
	if !p.Owner {
		return ErrForbidden
	}
	// Asked before the transaction holds a lock of the database.
	var credential string
	if s.Configured != nil {
		credential = s.Configured()[provider]
	}
	return s.confirmLoss(ctx, p, set, func(st *Store) (fp string, err error) {
		err = st.db.QueryRowContext(ctx, `SELECT account_fp FROM keep_identities WHERE provider_id=? AND credential_fp=? AND credential_fp<>''`+store.ForUpdate(store.DialectOf(st.pool)), provider, credential).Scan(&fp)
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrStale
		}
		return fp, err
	})
}

// confirmLoss confirms the set of the account that account names inside the
// transaction.
func (s Service) confirmLoss(ctx context.Context, p Principal, set string, account func(*Store) (string, error)) error {
	err := s.Store.personTx(ctx, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		if err := st.lockReadings(ctx); err != nil {
			return err
		}
		fp, err := account(st)
		if err != nil {
			return err
		}
		var at int64
		if err := tx.QueryRowContext(ctx, `DELETE FROM keep_account_freezes WHERE account_fp=? RETURNING frozen_at`, fp).Scan(&at); errors.Is(err, sql.ErrNoRows) {
			return ErrStale
		} else if err != nil {
			return err
		}
		failures, err := st.applied(ctx, "keep", failedAtStep)
		if err != nil {
			return err
		}
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		// A copy can be seen or let go beside this until its hold and route
		// are locked, so the set is compared again after that.
		shown, err := st.frozenSet(ctx, fp, at, now, failures)
		if err != nil {
			return err
		}
		if shown.id != set {
			return ErrStale
		}
		released := HistoryEvent{Event: EventAccountReleased, Result: "confirmed", Actor: p.ID}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MIN(provider_id),'') FROM keep_identities WHERE account_fp=?`, fp).Scan(&released.Account); err != nil {
			return err
		}
		holds := map[int64]string{}
		for _, r := range slices.Concat(shown.missing, shown.failed) {
			holds[r.hold] = r.provider
			released.Account = cmp.Or(released.Account, r.provider)
		}
		if err := st.lockHolds(ctx, slices.Collect(maps.Keys(holds))...); err != nil {
			return err
		}
		if err := st.noteCopies(ctx, holds); err != nil {
			return err
		}
		if err := st.lockRoutes(ctx, evidenceRoutes(failures), fp); err != nil {
			return err
		}
		if shown, err = st.frozenSet(ctx, fp, at, now, failures); err != nil {
			return err
		}
		if shown.id != set {
			return ErrStale
		}
		if err := st.writeRoutes(ctx, fp, now, shown.missing, markGone(failures), ms(now)); err != nil {
			return err
		}
		if err := st.writeRoutes(ctx, fp, now, shown.failed, markFailed, ms(now)); err != nil {
			return err
		}
		// The rest is of copies that nobody was shown.
		if err := st.wipeEvidence(ctx, fp, failures); err != nil {
			return err
		}
		if err := st.changeLosses(ctx, lossChange{holds: slices.Collect(maps.Keys(holds)), at: now, where: thawed, args: []any{fp}}); err != nil {
			return err
		}
		if failures {
			if _, err := tx.ExecContext(ctx, `UPDATE keep_account_reads SET confirmed_at=? WHERE account_fp=?`, ms(now), fp); err != nil {
				return err
			}
		}
		st.tellList()
		if err := st.record(ctx, now, released); err != nil {
			return err
		}
		if err := s.Store.evidence(ctx, tx, ""); err != nil {
			return err
		}
		// The owner is told now of titles that still wait for the account, and the kept shows go on.
		return s.Store.notify(ctx, tx)
	})
	if err == nil {
		s.Store.wake(ctx)
	}
	return err
}
