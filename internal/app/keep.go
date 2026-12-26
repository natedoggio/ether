package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Build the store before debrid so even startup cleanup sees Keep's
// references. Only a full server runs the leader loop.
func (a *App) initKeep(installID string) {
	a.keepNZBTurn = match.NewNZBTurn()
	store := keep.NewStore(a.db, nil)
	store.IndexList(a.keptAccounts)
	store.SetProfiles(a.profileLeads)
	store.SetTries(func() int { return a.cfg.Read().Keep.Tries }, a.keptTriesKnown)
	store.SetSeasonSources(func(as core.KeepAsker) (bool, bool) { return a.resolver.KeepSeasonSources(as) }) // made later
	store.SetSeasonMeans(func() (adds, nzbs bool) { return a.debridKeeps(), a.keepSet() != "" })
	store.SetUsenetSources(func(as core.KeepAsker) bool { return a.resolver.KeepTakesNZBs(as) })
	store.SetRepairs(keep.RepairEnv{
		Takes: func(provider string) bool { return a.debrid != nil && a.debrid.KeepTakes(provider) },
		Takers: func() []string {
			if a.debrid == nil {
				return nil
			}
			return a.debrid.KeepTakers()
		},
		Proves: func(provider string) bool { return a.debrid != nil && a.debrid.KeepProvesAbsence(provider) },
		Bars:   func(key core.RatingKey, r core.Release) bool { return a.resolver.KeepBars(key, r) }, // made later
		Refused: func(key core.RatingKey, r core.Release, chosen time.Time) bool {
			return a.resolver.KeptRefused(key, r, chosen)
		},
		PinBlocked: func(key core.RatingKey) bool { return a.resolver.PinBlocked(key) },
		RemovalStarted: func(ctx context.Context, credential, item, hash string) (bool, error) {
			return a.debrid.KeepAdoptionRemovalStarted(ctx, credential, item, hash)
		},
	})
	if a.keepMirror != nil {
		// Before any writer can commit: no change goes unheard.
		bus, tp, _ := a.keepBus()
		a.keepMirror.Attach(store, bus, tp)
	}
	storedPrivates := &match.TermNote{Note: a.noteStoredPrivate}
	kept := a.keptCatalogue()
	sources := func() match.Sources {
		return match.Sources{
			Usenet: a.keepUsenet(),
			Title:  a.keptTitle, Search: a.resolver.SearchForKeep, Home: a.homeRules, Stored: a.resolver.StoredForKeep, Review: a.resolver.ReviewForKeep, NoSources: a.resolver.KeepNobodyServes, WithinLimits: a.resolver.KeepWithinLimits, MayCome: a.resolver.KeepMayCome, On: a.keepOn, Vault: a.vault,
			Inventories: a.debrid.KeepInventories, Add: a.debrid.AcquireForKeep,
			ResumeSelection: a.debrid.ResumeKeepSelection, StoredPrivate: a.storedPrivate, StoredPrivates: storedPrivates,
			Claim: a.debrid.ReadKeepClaim, RemovalStarted: a.debrid.KeepAdoptionRemovalStarted,
			InstallID: installID, Download: func() bool { return !a.cfg.Read().Debrid.CachedOnly },
			RankHeld: a.resolver.RankHeldForKeep, Episodes: a.showEpisodes, Stories: kept.Stories, SearchSeason: a.resolver.SearchSeasonForKeep, Offered: a.resolver.OfferedForKeep, Version: a.resolver.ReviewVersionForKeep, Pinned: a.resolver.KeepPinned, Bars: a.resolver.KeepBars, Better: a.betterForKeep, AddIn: a.debrid.KeepAddIn,
		}
	}
	a.keepRunner = runner.Runner{Store: store, Catalogue: &kept, Cluster: a.cluster, Enabled: a.keepOn,
		// It reads the accounts and rewrites what it knows of them, and what it did not
		// finish waits as while the server was off. A kept copy plays without it.
		Begin:    a.awaitSnapshot,
		NewPass:  func(leader *keep.Store) runner.Step { return sources().LeaderPass(leader) },
		AddsOn:   a.canKeep,
		Profiles: a.formerProfiles,
		Versions: a.keptVersions,
		Shows: &runner.Shows{Known: a.keptShowsKnown, Episodes: func(ctx context.Context, show core.RatingKey) (core.EpisodeList, error) {
			return a.catalog.PlainEpisodeList(ctx, show)
		}},
		Repairs: &runner.Repairs{Known: a.keptLossesKnown, RefusedKnown: a.keptRefusalsKnown},
		Alerts:  &runner.Alerts{Configured: func() map[string]string { return a.keptAccounts().Configured }, Announce: a.announceKept},
		Replaced: &runner.Replaced{Playing: a.somebodyPlays, Set: a.keepSet,
			Goes: func(provider string) (bool, bool) { return a.debrid.ReplacedGoes(provider) },
			Remove: func(ctx context.Context, c debrid.Replaced) (debrid.CleanupResult, error) {
				return a.debrid.RemoveReplaced(ctx, c, a.replacedSources())
			}},
		Lists: func(leader *keep.Store) *keep.Lists { return a.keptLists(leader, sources()) },
		Checks: &runner.Checks{Set: a.keepSet, Playing: a.usenetPlays, Known: a.keptNZBsKnown, Look: func(ctx context.Context, leader *keep.Store, c keep.NZBCheck, set string) (keep.NZBResult, bool, error) {
			with := sources()
			with.Store = leader
			return with.CheckNZB(ctx, c, set)
		}},
		Seasons: &runner.Seasons{Term: func(leader *keep.Store) *keep.Seasons {
			service, held := *a.keptService(), sources()
			service.Store, held.Store = leader, leader
			return &keep.Seasons{Store: leader, Search: service.SearchSeasonAuto, Bind: held.BindEpisodes, Searchable: a.seasonSearchable, AddsOn: a.debridKeeps, Takers: a.debrid.KeepTakers, Unread: a.debrid.KeepUnread, Pauses: a.debrid.KeepPauses, Indexers: a.indexers.KeepIndexers, Known: a.keptShowsKnown, Feeds: a.keptFeeds, Turns: a.resolver.KeepSeasonTurns,
				NZBs: a.keepSet, NZBsKnown: a.seasonNZBsKnown, TitleNZBsKnown: a.titleNZBsKnown, Stored: a.indexers.StoredNZBs,
				Better: a.betterForKeep, UpgradesKnown: a.keptUpgradesKnown, BindBetter: held.BetterEpisodes, BindBeside: held.BindBeside, OtherNumbers: a.otherNumbers,
				One: &keep.AtOne{Service: service, When: a.fedNow, Later: a.keptLater}}
		}, Updates: a.showUpdates},
		Imports: a.keptImports(sources),
		Walks: func(leader *keep.Store) *keep.Walks {
			service, with := *a.keptService(), sources()
			service.Store, with.Store = leader, leader
			service.Takes = with.Takes(true) // nobody waits for one of them (keep.Job.Unattended)
			return &keep.Walks{Service: service, Better: a.betterForKeep, Later: a.keptLater, NZBsKnown: a.seasonNZBsKnown}
		},
	}
}

// noteStoredPrivate has this process know the torrents that are stored as private: by
// what a feed called them, and by what was played. The last are noted later, for of
// them only the release at hand is asked for again (storedPrivate).
func (a *App) noteStoredPrivate(ctx context.Context) error {
	if a.availability != nil {
		if err := a.availability.NoteStoredPrivate(ctx); err != nil {
			return err
		}
	}
	return a.debrid.NoteStoredPrivate(ctx)
}

// storedPrivate reports whether torrent hash is stored as private, by a feed or as
// played for release releaseID.
func (a *App) storedPrivate(ctx context.Context, hash, releaseID string) (bool, error) {
	if a.availability != nil {
		if private, err := a.availability.StoredPrivate(ctx, hash); private || err != nil {
			return private, err
		}
	}
	return a.debrid.StoredPrivate(ctx, hash, releaseID)
}

// storedPrivates are those of hashes that a feed called private
// (debrid.Options.StoredPrivates).
func (a *App) storedPrivates(ctx context.Context, hashes []string) (map[string]bool, error) {
	if a.availability == nil {
		return nil, nil
	}
	return a.availability.StoredPrivates(ctx, hashes)
}

// behind is the context of work that gives way to what people ask the catalogue and TMDB
// for.
func behind(ctx context.Context) context.Context {
	return tmdb.Background(store.WithBackgroundDB(ctx))
}

// showUpdates has the catalogue learn what kept shows need of it. It gives way to
// what people ask the catalogue and TMDB for.
func (a *App) showUpdates(leader *keep.Store) *keep.ShowUpdates {
	return &keep.ShowUpdates{Store: leader, Episodes: a.catalog.PlainEpisodeList,
		Refresh: func(ctx context.Context, show core.RatingKey) (time.Time, error) {
			return a.catalog.RefreshSchedule(behind(ctx), show)
		},
		Load: func(ctx context.Context, show core.RatingKey, seasons []int) (int, error) {
			return a.catalog.LoadSeasons(behind(ctx), show, seasons)
		}}
}

// keepOn is the owner's switch for Keep as a whole (config keep.enabled). The
// leader's runner, the API and Play ask it, each where its work begins. What
// protects a held item from removal does not.
func (a *App) keepOn() bool { return a.cfg.Read().Keep.Enabled }

// debridKeeps reports whether Keep gets new copies on some debrid account.
func (a *App) debridKeeps() bool { return a.debrid != nil && a.debrid.KeepAvailable() }

// canKeep reports whether anything new can be kept here, from a debrid account or from
// Usenet.
func (a *App) canKeep() bool { return a.debridKeeps() || a.keepSet() != "" }

// watchKeep tells the leader when Keep is switched on or off or gets another number of tries,
// and when the household begins to watch feeds: a loop without a season to look at sleeps
// until then.
func (a *App) watchKeep() {
	var was, watched atomic.Bool
	var tries atomic.Int64
	names, versions := profileNames(a.cfg.Read()), a.keptVersions()
	was.Store(a.keepOn())
	tries.Store(int64(a.cfg.Read().Keep.Tries))
	watched.Store(a.watchesFeeds())
	var mu sync.Mutex
	a.cfg.Subscribe(func(c config.Config) {
		// A profile came or went: titles may have one to follow, or none any more. So
		// may those of a version that got another one.
		mu.Lock()
		now, with := profileNames(c), furtherVersions(c.Keep.Further())
		moved := !slices.Equal(now, names) || !slices.Equal(with, versions)
		names, versions = now, with
		mu.Unlock()
		if moved {
			a.keepRunner.Store.Changed(context.Background())
		}
		if n := int64(c.Keep.Tries); tries.Swap(n) != n {
			a.keepRunner.Store.Changed(context.Background()) // titles that have stopped may go on
		}
		if on := a.watchesFeeds(); watched.Swap(on) != on && on {
			a.keepRunner.Store.Changed(context.Background())
		}
		if on := a.keepOn(); was.Swap(on) != on {
			a.keepRunner.Store.Changed(context.Background())
			a.keepMirror.MarkAll()
		}
	})
}

// keptLists is the work for lists, and for watchlists that ask.
func (a *App) keptLists(leader *keep.Store, with match.Sources) *keep.Lists {
	with.Store = leader
	l := &keep.Lists{Store: leader, Read: a.readStoredList, Profile: a.keepProfile, AddsOn: a.canKeep, Takes: with.Takes(true), Known: a.keptShowsKnown, MaySee: a.maySeeStored, Active: a.viewerActive, ViewerOf: keptListViewer}
	if s := a.keptService(); s != nil {
		l.InVersions, l.Waits = s.InVersions, s.ListsWait
	}
	return l
}

// furtherVersions are these versions of the household as Keep has them.
func furtherVersions(of []config.KeepVersion) (out []keep.Version) {
	for _, v := range of {
		out = append(out, keep.Version{ID: v.ID, Profile: v.Profile})
	}
	return out
}

// keptVersions are all further versions of the household, and newInVersions those that a new
// title gets.
func (a *App) keptVersions() []keep.Version { return furtherVersions(a.cfg.Read().Keep.Further()) }

// furtherVersion is a further version by its id (Service.FurtherVersion).
func (a *App) furtherVersion(id string) (keep.Version, bool) {
	of := a.keptVersions()
	i := slices.IndexFunc(of, func(v keep.Version) bool { return v.ID == id })
	if i < 0 {
		return keep.Version{}, false
	}
	return of[i], true
}

func (a *App) newInVersions(key core.RatingKey) []keep.Version {
	return furtherVersions(a.cfg.Read().Keep.FurtherFor(key.Kind() != core.KindMovie))
}

// versionToGive is a further version of the household by its id, while titles are given it.
func (a *App) versionToGive(id string) (keep.Version, bool) {
	for _, v := range a.cfg.Read().Keep.Further() {
		if v.ID == id && v.For != config.KeepForNone {
			return keep.Version{ID: v.ID, Profile: v.Profile}, true
		}
	}
	return keep.Version{}, false
}

// profileNames are the names of c's profiles and what the former ones lead to.
func profileNames(c config.Config) (out []string) {
	for _, p := range c.Quality.Profiles {
		out = append(out, p.Name)
	}
	for _, f := range c.Quality.Leading() {
		out = append(out, f.From+"\x00"+f.To)
	}
	slices.Sort(out)
	return out
}

// formerProfiles is what kept titles with a profile that is gone get in its place.
func (a *App) formerProfiles() (out []keep.ProfileMove) { return admin.ProfileMoves(a.cfg.Read()) }

// profileLeads reports whether name is a profile's, or a former one's that leads to one.
func (a *App) profileLeads(name string) bool {
	q := a.cfg.Read().Quality
	_, ok := core.FindProfile(q.Profiles, name)
	return ok || slices.ContainsFunc(q.Leading(), func(f config.FormerProfile) bool { return f.From == name })
}

// seasonSearchable reports whether the sources can be asked for the episode's
// season, by what is stored of it.
func (a *App) seasonSearchable(ctx context.Context, episode core.RatingKey) (bool, error) {
	t, err := a.catalog.CachedTitle(ctx, episode)
	if err != nil {
		return false, err
	}
	_, ok := a.resolver.KeepSeason(t)
	return ok, nil
}

// keptSources tells Keep which sources a season can be searched at, and when anything of the
// indexers was changed. The first call that has the add-ons too only says what there is.
func (a *App) keptSources(c config.Config) {
	a.keepRunner.SourcesChanged(context.Background(), sourcesForKeep(c, a.indexers, a.debridKeeps(), a.keepSet() != ""))
	if a.extendRT == nil {
		return // the server starts, and c is without the add-ons
	}
	a.keepRunner.SearchesChanged(context.Background(), keptSearches(c, a.keepSet()))
	now := []any{c.EffectiveIndexers(), c.Keep.SourcesFor(""), a.keepSet()}
	for _, v := range c.Keep.Further() {
		if v.Sources != nil { // else it goes by the first one
			now = append(now, v.ID, v.Sources)
		}
	}
	for _, p := range c.Quality.Profiles {
		now = append(now, p.Name, p.Sources)
	}
	if before := a.keptIndexers.Swap(&now); before != nil && !reflect.DeepEqual(*before, now) && a.keepRunner.Store != nil {
		if err := a.keepRunner.Store.SourcesEdited(context.Background()); err != nil {
			slog.Warn("keep: titles that wait for a source were not told of a change", "error", err)
		}
	}
}

// keepAskers are all for whom Keep can ask the sources, with who may serve them: the first
// version with every profile, and each further one with its own.
func keepAskers(c config.Config) map[core.KeepAsker]*core.SourcePolicy {
	of := map[core.KeepAsker]*core.SourcePolicy{}
	for _, p := range c.Quality.Profiles {
		of[core.KeepAsker{Profile: p.Name}] = releasepolicy.Sources(p, c.Keep.SourcesFor(""))
	}
	for _, v := range c.Keep.Further() {
		if p, ok := core.FindProfile(c.Quality.Profiles, v.Profile); ok {
			of[core.KeepAsker{Version: v.ID, Profile: p.Name}] = releasepolicy.Sources(p, c.Keep.SourcesFor(v.ID))
		}
	}
	return of
}

// keptListShares is what a list of kept titles may ask in a day of each source that Keep
// can ask, for these versions if some are named.
func (a *App) keptListShares(ctx context.Context, only ...core.KeepAsker) ([]keep.SourceShare, error) {
	var may []*core.SourcePolicy
	for as, policy := range keepAskers(a.cfg.Read()) {
		if len(only) == 0 || slices.Contains(only, as) {
			may = append(may, policy)
		}
	}
	shares, err := a.indexers.ListShares(ctx)
	out := []keep.SourceShare{}
	for _, s := range shares {
		if slices.ContainsFunc(may, func(p *core.SourcePolicy) bool { return p.MayAsk(s.Source) }) {
			out = append(out, keep.SourceShare{ID: s.Source.ID, Name: s.Source.Name, Day: s.Day})
		}
	}
	return out, err
}

// aloneSource is an indexer that kept titles are looked for at (keep.Service.Source), an
// owner's or a plugin's. It goes by what is stored: keep.ErrSourceGone is only for one that
// neither the settings nor the plugins have any more.
func (a *App) aloneSource(ctx context.Context, id string) (keep.OneSource, error) {
	cfg, rec, err := a.storedSource(ctx, id)
	if err != nil {
		return keep.OneSource{}, err
	}
	s, err := a.indexers.AloneSource(ctx, id)
	unheard := errors.Is(err, core.ErrNotFound) || err == nil && !s.On
	if errors.Is(err, core.ErrNotFound) {
		s, err = newznab.UnsavedSource(ctx, cfg), nil
	}
	if err != nil {
		return keep.OneSource{}, err
	}
	s.On = cfg.Enabled
	if rec != nil {
		torrents, day, limited := adapters.KeepSource(ctx, a.pluginManager(), *rec)
		s.Torrents = s.Torrents && torrents
		if limited && (!s.Limit || day < s.Day) {
			s.Day, s.Limit = day, true
		}
	}
	out := a.forKeep(s)
	out.Unheard = s.On && unheard
	return out, nil
}

// storedSource is the row of an indexer that searches for titles, with the plugin whose
// source it is, or keep.ErrSourceGone. In a household of several servers another one may have
// saved an indexer that this one does not have: it hears of that by itself, and until then
// nobody can tell here.
func (a *App) storedSource(ctx context.Context, id string) (config.Indexer, *plugins.Record, error) {
	is := func(ix config.Indexer) bool { return ix.ID == id && !ix.OwnLibrary }
	if strings.HasPrefix(id, config.PluginIndexerPrefix) {
		mgr := a.pluginManager()
		if mgr == nil {
			return config.Indexer{}, nil, core.ErrSourceUnavailable // the add-ons did not start
		}
		recs, err := mgr.List(ctx)
		if err != nil {
			return config.Indexer{}, nil, err
		}
		for i := range recs {
			if rows := adapters.PluginSourceRows(recs[i:i+1], nil, true); slices.ContainsFunc(rows, is) {
				return rows[0], &recs[i], nil
			}
		}
		return config.Indexer{}, nil, keep.ErrSourceGone
	}
	rows := a.cfg.Read().EffectiveIndexers()
	if i := slices.IndexFunc(rows, is); i >= 0 && !rows[i].IsAddon() {
		return rows[i], nil, nil
	}
	if a.cfg.Clustered() {
		return config.Indexer{}, nil, fmt.Errorf("%w: this server has no such indexer", keep.ErrSearchFailed)
	}
	return config.Indexer{}, nil, keep.ErrSourceGone
}

// unsavedSource is that for an indexer that is not saved yet.
func (a *App) unsavedSource(ctx context.Context, cfg config.Indexer) keep.OneSource {
	return a.forKeep(newznab.UnsavedSource(ctx, cfg))
}

// forKeep is s with what is taken of it now, and for whom.
func (a *App) forKeep(s newznab.AloneSource) keep.OneSource {
	c := a.cfg.Read()
	may := keepAskers(c)
	return keep.OneSource{ID: s.Source.ID, Name: s.Source.Name, On: s.On, Day: s.Day, Limited: s.Limit,
		Torrents: s.Torrents && a.debrid != nil && a.debrid.KeepAvailable(), NZBs: s.NZBs && a.keepSet() != "", Anime: s.Anime,
		MayAsk: func(as core.KeepAsker) bool {
			policy, there := may[as]
			if !there { // titles are still kept in a version that is gone, or with its former profile
				var p core.QualityProfile
				if p, there = core.FindProfile(c.Quality.Profiles, as.Profile); there {
					policy = releasepolicy.Sources(p, c.Keep.SourcesFor(as.Version))
				}
			}
			return there && policy.MayAsk(s.Source)
		}}
}

// keptSearches names all that a search for a kept title asks and goes by. The sources can
// hold keys, so it is a hash.
func keptSearches(c config.Config, providers string) string {
	c.Keep.Enabled = false // whether it searches at all is another question
	c.Keep.Versions = slices.Clone(c.Keep.Versions)
	for i := range c.Keep.Versions {
		c.Keep.Versions[i].Name = "" // nor does a search go by what people call a version
	}
	b, _ := json.Marshal([]any{c.EffectiveIndexers(), c.Quality, c.Resolver, c.Keep, providers})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// sourcesForKeep names for each of keepAskers the sources that can have torrents for it if
// some account takes adds, and with nzbs those whose NZBs Keep saves, by the same rule that
// decides whether a season has one to ask (Serves). Without either it is the first.
func sourcesForKeep(c config.Config, m *newznab.Manager, adds, nzbs bool) map[core.KeepAsker][]string {
	of := map[core.KeepAsker][]string{}
	for as, sources := range keepAskers(c) {
		if adds || !nzbs {
			of[as] = m.TorrentSources(sources)
		}
		if nzbs {
			of[as] = append(of[as], m.NZBSources(sources)...)
		}
	}
	return of
}

// keptShowsKnown reports whether every live server of the household knows kept
// shows, by the schema versions each one's binary reports.
func (a *App) keptShowsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.ShowStep)
}

// keptLossesKnown is that for lost copies.
func (a *App) keptLossesKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.RepairStep)
}

// keptRefusalsKnown is that for the copies that a person refuses.
func (a *App) keptRefusalsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.RefusedStep)
}

// keptNZBsKnown is that for kept NZBs.
func (a *App) keptNZBsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.NZBCheckStep)
}

// titleNZBsKnown is that for NZBs of the feeds for a title that is kept by itself.
func (a *App) titleNZBsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.TitleNZBStep)
}

// seasonNZBsKnown is that for a season's jobs with NZBs.
func (a *App) seasonNZBsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.SeasonNZBStep)
}

// keptUpgradesKnown is that for upgrades.
func (a *App) keptUpgradesKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.UpgradeStep)
}

// keptVersionsKnown is that for titles kept in several versions.
func (a *App) keptVersionsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.VersionStep)
}

// keptTriesKnown is that for more than ten tries for a title.
func (a *App) keptTriesKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.TriesStep)
}

// versionSourcesKnown is that for sources of its own at a further version.
func (a *App) versionSourcesKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.VersionSourcesStep)
}

// keptListVersionsKnown is that for lists that name versions.
func (a *App) keptListVersionsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.ListVersionsStep)
}

// keptWalksKnown is that for lists of titles that are searched for.
func (a *App) keptWalksKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.WalkStep)
}

// betterForKeep compares a release with the copy a title is kept with. While Keep is
// off there is no answer, so nothing is replaced and no add ends for it.
func (a *App) betterForKeep(t *core.Title, profile string, held, candidate core.KeepCopy) (core.KeepComparison, error) {
	if !a.keepOn() {
		return core.KeepComparison{}, keep.ErrOff
	}
	return a.resolver.CompareForKeep(t, profile, held, candidate)
}

func (a *App) keepKnown(ctx context.Context, step int) (bool, error) {
	nodes, err := a.cluster.Nodes(ctx)
	return err == nil && nodesKnow(nodes, step), err
}

func nodesKnow(nodes []cluster.Node, step int) bool {
	return !slices.ContainsFunc(nodes, func(n cluster.Node) bool { return n.Live && n.Migrations["keep"] < step })
}

func (a *App) watchesFeeds() bool { return a.availability != nil && a.availability.WatchesFeeds() }

// keptFeeds is what the household's feeds brought, for kept titles; nil while it
// watches none. Nothing of it asks an indexer.
func (a *App) keptFeeds() *keep.Feeds {
	if !a.watchesFeeds() {
		return nil
	}
	feeds := &keep.Feeds{
		Rows: a.availability.FedRows, Since: a.availability.FedSince, Title: a.catalog.CachedTitle, Titles: a.catalog.FeedTitles,
		Anime: a.resolver.KeepAnimeNames, Load: a.resolver.LoadAnimeNames, Rank: a.resolver.RankFedForKeep, When: a.fedNow, Later: a.keepLater,
	}
	if a.vault != nil {
		feeds.PackEpisodes = match.PackEpisodes(a.vault)
	}
	return feeds
}

// feedsBrought tells Keep's leader that feeds brought rows. A word that is lost is
// made up for by the next one, or by the seasons' daily look.
func (a *App) feedsBrought(ctx context.Context) {
	if a.keepRunner.Store == nil {
		return
	}
	ctx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	if err := a.cluster.Publish(ctx, runner.FeedTopic, nil); err != nil {
		a.log.Debug("keep: the leader was not told of the feeds", "error", err)
	}
}

// showEpisodes are the stored show's aired episodes, without a request.
func (a *App) showEpisodes(ctx context.Context, show core.RatingKey) ([]core.RatingKey, error) {
	aired, err := a.catalog.AiredShowEpisodes(ctx, []core.RatingKey{show})
	return aired[show], err
}

// otherNumbers reports whether releases can number the episodes of the show in another
// way than their keys do: it is an anime, or set to another episode order.
func (a *App) otherNumbers(ctx context.Context, show core.RatingKey) (bool, error) {
	titles, err := a.catalog.FeedTitles(ctx, []core.RatingKey{show})
	if err != nil || len(titles) != 1 || titles[0].IsAnime() {
		return true, err
	}
	is, err := a.catalog.EffectiveEpisodeOrder(ctx, show)
	return is.Order.Normalized() != core.EpisodeOrder{}.Normalized(), err
}

// episodeNumbers has the number of each stored episode of the show in the
// episode order the show is set to, without a request.
func (a *App) episodeNumbers(ctx context.Context, show core.RatingKey) (map[core.RatingKey]core.EpisodeNumber, error) {
	layout, _, err := a.catalog.CachedEpisodeLayout(ctx, show)
	numbers := make(map[core.RatingKey]core.EpisodeNumber, len(layout.Episodes))
	for _, e := range layout.Episodes {
		numbers[e.Key] = core.EpisodeNumber{Season: e.Season, Episode: e.Episode}
	}
	return numbers, err
}

// A clustered node publishes the Ready record's keys inside each write.
var _ keep.TxPublisher = (*cluster.Postgres)(nil)

// keepBus is the bus the Ready record listens and publishes on: nil on a
// single server. tp sends inside a transaction on a PostgreSQL cluster,
// connected says whether its listener is up.
func (a *App) keepBus() (bus clusterbus.Bus, tp keep.TxPublisher, connected func() bool) {
	node := a.clusterNode()
	if node == nil {
		return nil, nil, nil
	}
	tp, _ = a.cluster.(keep.TxPublisher)
	if c, ok := a.cluster.(interface{ BusConnected() bool }); ok {
		connected = c.BusConnected
	}
	return node, tp, connected
}

// keptCopies are the kept copies Play tries first, one for each version. With Keep off
// there are none, and Play goes its ordinary way.
func (a *App) keptCopies(k core.RatingKey, into []keep.Held) []keep.Held {
	if !a.keepOn() {
		return into
	}
	return a.keepMirror.LookupAll(k, into)
}

// keptContents are the torrents and NZBs that a title is kept with in its versions.
func (a *App) keptContents(k core.RatingKey) []string {
	if !a.keepOn() {
		return nil
	}
	return a.keepMirror.Contents(k)
}

// keptRecord returns the Ready record's loop, which listens to the cluster
// and the database and builds the record in the background; nil where no
// store was built. The store's hooks were attached when it was built.
func (a *App) keptRecord() func(context.Context) {
	m, s := a.keepMirror, a.keepRunner.Store
	if m == nil || s == nil {
		return nil
	}
	bus, _, connected := a.keepBus()
	m.AfterRead = func(ctx context.Context) { a.keepNotes.Clocked(ctx, s) }
	m.Settled = a.settled
	return func(ctx context.Context) {
		if a.dbAvail != nil {
			// Notifications can be missed while the database is away.
			defer a.dbAvail.Subscribe(func(up bool) {
				if up {
					m.MarkAll()
				}
			})()
		}
		m.Run(ctx, s, bus, connected)
	}
}

// keptNotes returns the loop that writes the kept-open notes Play hands
// over on this node; nil where no store was built.
func (a *App) keptNotes() func(context.Context) {
	n, s := a.keepNotes, a.keepRunner.Store
	if n == nil || s == nil {
		return nil
	}
	return func(ctx context.Context) { n.Run(ctx, s) }
}

// keepConfigured is what a kept copy has to be on to count: the credential of
// each debrid account and the set of Usenet providers, as configured now. Nil
// while the accounts are not known.
func (a *App) keepConfigured() map[string]string {
	if a.debrid == nil {
		return nil
	}
	out := a.debrid.KeepCredentials()
	if set := a.keepSet(); set != "" {
		out[keep.UsenetProvider] = set
	}
	return out
}

// keptNZBFiles are the files of a stored NZB that the vault has to go on
// describing.
func (a *App) keptNZBFiles(ctx context.Context, tx *sql.Tx, k vault.Key) ([]string, error) {
	if a.keepRunner.Store == nil {
		return nil, nil
	}
	return a.keepRunner.Store.NZBFiles(ctx, tx, k)
}

// keptAccounts is what the kept list's index reads of the configuration.
// Without the debrid service no account is known, which is not the same as
// having none.
func (a *App) keptAccounts() keep.ListAccounts {
	var out keep.ListAccounts
	if a.debrid == nil {
		return out
	}
	out.Configured, out.Kinds = a.keepConfigured(), map[string]string{keep.UsenetProvider: keep.UsenetProtocol}
	providers := slices.Clone(a.cfg.Read().Debrid.Providers)
	slices.SortStableFunc(providers, func(a, b config.DebridProvider) int { return cmp.Compare(a.Priority, b.Priority) })
	for _, p := range providers {
		info, _ := debrid.LookupKind(p.Kind)
		out.Services = append(out.Services, keep.ListService{ProviderID: p.ID, Label: info.Label})
		out.Kinds[p.ID] = p.Kind
	}
	out.Services = append(out.Services, keep.ListService{ProviderID: keep.UsenetProvider, Label: "Usenet"})
	return out
}

// keptEvents returns the loop that tells open consoles, on every node, and the
// leader, for the libraries of kept titles, that the kept list changed; nil where no
// store was built.
func (a *App) keptEvents() func(context.Context) {
	s := a.keepRunner.Store
	if s == nil {
		return nil
	}
	return func(ctx context.Context) {
		announceChanges(ctx, s.OnListChange, func() {
			if a.streamRT != nil {
				_ = a.streamRT.Publish(ctx, admin.StreamKeptChanged, nil)
			}
			a.wakeKept(ctx)
		})
	}
}

// keptEventEvery is the least time between two events of the kept list.
const keptEventEvery = time.Second

// announceChanges calls publish for the changes subscribe reports, never on
// the goroutine that made one: at once for the first, then once for all
// those of each keptEventEvery. Without a change it sets no timer.
func announceChanges(ctx context.Context, subscribe func(func()) (remove func()), publish func()) {
	changed := make(chan struct{}, 1)
	defer subscribe(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
		publish()
		select {
		case <-ctx.Done():
			return
		case <-time.After(keptEventEvery):
		}
	}
}

// wakeKeepLeader has the leader hear, until ctx ends, of what this node's store
// changes: a node that does not run the Keep runner would tell nobody.
func (a *App) wakeKeepLeader(ctx context.Context) {
	if a.keepRunner.Store != nil {
		context.AfterFunc(ctx, a.keepRunner.WakeLeader())
	}
}

// startKeptReaders starts, on a specialist node that serves Play, its own
// Ready record (read-only) and the writer of the kept-open notes its Play
// hands over. Every specialist run path calls it, explicit or
// auto-managed: a record that is built but never run answers every kept
// Play with a miss. A Live TV node serves no Play.
func (a *App) startKeptReaders(ctx context.Context, background *backgroundGroup) {
	if a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) {
		return
	}
	a.wakeKeepLeader(ctx) // a note can warn
	for _, run := range []func(context.Context){a.keptRecord(), a.keptNotes(), a.keptEvents()} {
		if run != nil {
			background.start(func() { run(ctx) })
		}
	}
}

// keepStatus reports Keep on this node: the Ready record, the kept-copy
// stage, notes, and where Keep gets new copies, with the measures of its adds.
func (a *App) keepStatus(context.Context) any {
	if a.keepMirror == nil {
		return nil
	}
	out := map[string]any{"ready": a.keepMirror.Status()}
	if a.resolver != nil {
		out["play"] = a.resolver.KeptPlayStatus()
	}
	if a.keepNotes != nil {
		out["notes"] = a.keepNotes.Status()
	}
	if s := a.keepRunner.Store; s != nil && a.debrid != nil {
		out["adds"] = keepAddStatus{AddStatus: s.AddStatus(), Kinds: a.debrid.KeepKinds(), Clustered: a.clustered(), Available: a.debrid.KeepAvailable()}
	}
	return out
}

// keepAddStatus is where Keep gets new copies here, whether it can on an
// account here now (Available: off on a cluster or for every kind, or with no
// usable account of a kind that is on), and Keep's add measures on this
// node since it started.
type keepAddStatus struct {
	keep.AddStatus
	Kinds     []string `json:"kinds"`
	Clustered bool     `json:"clustered"`
	Available bool     `json:"available"`
}

// keptService serves the Kept API on the runner's own store, so its writes
// reach the runner's change hooks. Nil where no store was built.
func (a *App) keptService() *keep.Service {
	if a.keepRunner.Store == nil || a.catalog == nil || a.resolver == nil {
		return nil
	}
	s := &keep.Service{Store: a.keepRunner.Store, Enabled: a.keepOn, Titles: a.catalog.TitleNames, HomeWaits: a.homeWaits, ProfileFor: a.keepProfile,
		Compare: a.compareKept, CatalogTitle: a.catalog.Get, StoredTitle: a.catalog.CachedTitle, Review: a.resolver.ReviewForKeep, ReviewVersions: a.resolver.ReviewVersionsForKeep, Work: a.workers.Enter,
		NoSources: a.resolver.KeepNobodyServes,
		Season:    a.resolver.KeepSeason, EpisodeNumbers: a.episodeNumbers, ReviewSeason: a.resolver.ReviewSeasonForKeep, Covers: a.resolver.KeepCovers, Target: a.resolver.KeepTargetFor}
	s.Episodes, s.ListNeeds, s.ReadSource, s.ViewerOf = a.catalog.StoredEpisodeList, a.keptListNeeds, a.readStoredList, keptListViewer
	roles := a.administrators()
	s.MayTarget = func(ctx context.Context, viewer int64, change bool) bool {
		return admin.MayTarget(ctx, a.users.PolicyUser, roles, viewer, change)
	}
	s.KnownProfile = func(name string) bool {
		return slices.ContainsFunc(a.cfg.Read().Quality.Profiles, func(p core.QualityProfile) bool { return p.Name == name })
	}
	s.Person = func(ctx context.Context, id int64) (string, error) {
		name, _, err := a.viewerName(ctx, id)
		return name, err
	}
	if a.vault != nil {
		s.PackEpisodes = match.PackEpisodes(a.vault)
	}
	if ts, ok := a.vault.(vault.BatchTrackStore); ok {
		s.Tracks = ts.TracksMany
	}
	s.UpgradesKnown, s.ImportKnown, s.ImportVersionsKnown = a.keptUpgradesKnown, a.keptImportsKnown, a.keptImportVersionsKnown
	s.RequestsKnown, s.VersionsKnown, s.Further, s.FurtherVersion = a.keptRequestsKnown, a.keptVersionsKnown, a.newInVersions, a.furtherVersion
	s.VersionToGive, s.ListVersionsKnown = a.versionToGive, a.keptListVersionsKnown
	s.VersionSourcesKnown = a.versionSourcesKnown
	s.WalksKnown, s.ListShares, s.Source = a.keptWalksKnown, a.keptListShares, a.aloneSource
	s.AddsOn = a.canKeep
	s.MaySee = a.maySeeStored
	if a.debrid != nil {
		s.Configured, s.Takers = a.keepConfigured, a.debrid.KeepTakers
		store := a.keepRunner.Store
		if m, ok := a.vault.(vault.Membership); ok {
			s.SavedNZBs = m.Kept
		}
		s.NZBsKnown, s.Later = a.keptNZBsKnown, a.keepLater
		s.HeldOn = func(ctx context.Context) (map[string][]keep.Place, bool) {
			on, proven := a.debrid.KeepHeldOn(ctx, store.DatabaseTime)
			out := make(map[string][]keep.Place, len(on))
			for hash, places := range on {
				for _, p := range places {
					out[hash] = append(out[hash], keep.Place{Account: p.ProviderID, Finished: p.Finished})
				}
			}
			return out, proven
		}
	}
	return s
}

// debridAccounts serves the backup, the restore and the clean-up of debrid
// accounts. Work under way ends with the server's own work, before the database.
func (a *App) debridAccounts() *admin.DebridAccounts {
	if a.debrid == nil || a.auditLog() == nil {
		return nil // no change to an account goes unrecorded
	}
	start := func(run func(context.Context)) bool {
		return a.workers.Start(originated("debrid account work", run))
	}
	care := admin.NewDebridAccounts(a.opts.DataDir, a.debrid, start, a.auditLog(), a.log)
	if a.keepRunner.Store != nil && a.resolver != nil {
		care.Cleanup = admin.CleanupHost{
			Sources: a.cleanupSources(),
			KeptFor: a.keptFor, LastUsed: a.torrentsLastUsed,
		}
	}
	return care
}

// keptFor names the titles Keep holds torrents for. A title the catalogue does
// not have keeps its key.
func (a *App) keptFor(ctx context.Context, hashes []string) (map[string][]core.Title, error) {
	held, err := a.keepRunner.Store.HeldFor(ctx, hashes)
	if err != nil {
		return nil, err
	}
	names := map[core.RatingKey]core.Title{}
	for _, keys := range held {
		for _, key := range keys {
			names[key] = core.Title{Key: key}
		}
	}
	if a.catalog != nil {
		titles, err := a.catalog.TitleNames(ctx, slices.Collect(maps.Keys(names)))
		if err != nil {
			return nil, err
		}
		for _, t := range titles {
			names[t.Key] = t
		}
	}
	out := make(map[string][]core.Title, len(held))
	for hash, keys := range held {
		for _, key := range keys {
			out[hash] = append(out[hash], names[key])
		}
	}
	return out, nil
}

// torrentsLastUsed is when each torrent was last used, as the vault recorded
// it. An import is no use.
func (a *App) torrentsLastUsed(ctx context.Context, hashes []string) (map[string]time.Time, error) {
	out := map[string]time.Time{}
	for chunk := range store.Chunks(hashes, 200) {
		var keys []any
		for _, hash := range chunk {
			keys = append(keys, string(vault.TorrentKey(hash)))
		}
		rows, err := a.db.QueryContext(ctx, `SELECT key,last_used FROM vault_releases WHERE key IN (`+store.Placeholders(len(keys))+`) AND last_used>0 AND (uses>1 OR source NOT LIKE 'import:%')`, keys...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key string
			var at int64
			if err = rows.Scan(&key, &at); err != nil {
				break
			}
			out[strings.TrimPrefix(key, "bt:")] = time.Unix(at, 0)
		}
		err = cmp.Or(err, rows.Err())
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// keepProfile is the library profile user id (zero: the home profile) would
// play the catalogued title with.
func (a *App) keepProfile(ctx context.Context, id int64, key core.RatingKey) (string, error) {
	t, err := a.catalog.CachedTitle(ctx, key)
	if err != nil {
		return "", err
	}
	if t == nil || t.Key != key {
		return "", core.ErrNotFound
	}
	var user *core.User
	if id != 0 && a.users != nil {
		if user, err = a.users.User(ctx, id); errors.Is(err, core.ErrNotFound) {
			return "", nil
		} else if err != nil {
			return "", err
		}
	}
	return a.resolver.ProfileForTitle(withoutKeptLibraries(ctx), core.ClientCaps{}, user, t).Name, nil
}

func (a *App) keepProtected(ctx context.Context, item debrid.KeepRemoval) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	held, err := a.keepProtectedItems(ctx, []debrid.KeepRemoval{item})
	return err == nil && held[0], err
}

// keepProtectedItems is keepProtected for many items (CleanupSources.Held),
// in their order.
func (a *App) keepProtectedItems(ctx context.Context, items []debrid.KeepRemoval) ([]bool, error) {
	// A negative lookup must not scan all routes or running adoptions
	// during an online upgrade. Successful migration checks are cached.
	for _, version := range []int{5, 8} {
		ready, err := store.Applied(ctx, a.db, "keep", version)
		if err != nil {
			return nil, err
		}
		if !ready {
			return nil, errors.New("keep: protection index pending")
		}
	}
	refs := make([]keep.ItemRef, len(items))
	for i, item := range items {
		// Removal supplies one ID for either namespace. A collision keeps both.
		refs[i] = keep.ItemRef{
			ClaimID: item.ClaimID, ProviderID: item.ProviderID, CredentialFP: item.CredentialFP,
			InfoHash: item.InfoHash, ItemID: item.ItemID, QueueID: item.ItemID,
			OnAccount: item.OnAccount, Configured: item.Configured, PossibleAliases: item.PossibleAliases, ThisItem: item.ThisItem,
		}
	}
	held, err := a.keepRunner.Store.ItemsProtected(ctx, refs)
	if err == nil {
		err = ctx.Err()
	}
	return held, err
}

// cleanupSources is what an account clean-up asks this server before an item goes. Every
// question is answered from what is stored at that moment, but for what LookedFor keeps for
// one reading.
func (a *App) cleanupSources() debrid.CleanupSources {
	looked := &keep.LookedFor{Store: a.keepRunner.Store, Configured: a.keepConfigured, Titles: a.catalog.AllTitleNames, Anime: a.resolver.AnimeNamesHeld, Load: a.resolver.LoadAnimeNames, NameKey: debrid.KeepNameKey}
	kept := func(ctx context.Context, reading uint64, items []debrid.KeptItem) (debrid.KeptNames, error) {
		return a.keepNames(ctx, looked, reading, items)
	}
	return debrid.CleanupSources{DatabaseTime: a.keepRunner.Store.DatabaseTime, Kept: kept, Choices: a.cleanupChoices, Held: a.keepProtectedItems}
}

// replacedSources is cleanupSources for a copy that a better one took the place of. Whose it is
// Keep knows by its own add, and that all of it was replaced by its files: so nothing is asked
// of the names of titles, by which it could be of one that has no copy yet, nor of what
// searches looked at. An import that still looks for a file of such a size keeps it.
func (a *App) replacedSources() debrid.CleanupSources {
	src := a.cleanupSources()
	src.Kept = func(ctx context.Context, _ uint64, items []debrid.KeptItem) (out debrid.KeptNames, err error) {
		if err := a.keepNamesReady(ctx); err != nil {
			return out, err
		}
		hashes := make([]string, len(items))
		for i, item := range items {
			hashes[i] = item.Hash
		}
		out.Looking = make([]bool, len(items))
		if out.Wanted, _, err = a.keepRunner.Store.WantedTorrents(ctx, hashes); err != nil {
			return out, err
		}
		for _, item := range items {
			var sizes []int64
			for _, f := range item.Files {
				sizes = append(sizes, f.Size)
			}
			if named, err := a.keepRunner.Store.ImportNames(ctx, item.Hash, sizes); err != nil {
				return out, err
			} else if named {
				out.Wanted[item.Hash] = true
			}
		}
		return out, nil
	}
	return src
}

// cleanupChoices are the pins and the choices of viewers for an account clean-up
// (debrid.CleanupSources.Choices): those of the asked torrents, each once, and every pin
// that could be of any.
func (a *App) cleanupChoices(ctx context.Context, hashes []string) (pins, choices []core.Release, err error) {
	asked := make(map[string]bool, len(hashes))
	for _, hash := range hashes {
		asked[hash] = hash != ""
	}
	pinned, chosen := map[string]bool{}, map[string]bool{}
	one := ""
	if len(hashes) == 1 {
		one = hashes[0]
	}
	if err := a.resolver.StoredChoices(ctx, one, func(rel core.Release, pin bool) {
		hash := cmp.Or(newznab.NormalizeInfoHash(rel.TorrentInfoHash()), newznab.InfoHashFromMagnet(rel.MagnetURL))
		switch {
		case asked[hash] && pin:
			pinned[hash] = true
		case asked[hash]:
			chosen[hash] = true
		case hash != "" || !pin || rel.PlaybackSourceKind() == core.PlaybackSourceUsenet || rel.GrantedLocalFile() && rel.Size > 0:
			// A pin that names no torrent stops the clean-up, unless it is of
			// Usenet (debrid.ErrCleanupUnknownPin). A file of this server is on no
			// account. What a viewer remembers is a preference that gives way by
			// itself, and stops nothing.
		default:
			pins = append(pins, rel)
		}
	}); err != nil {
		return nil, nil, err
	}
	// The owner's own pins of the disk cache name a release, not a torrent.
	cached, err := a.cachePinsWhole(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", debrid.ErrCleanupPins, err)
	}
	maps.DeleteFunc(cached, func(_ string, reasons []string) bool { return !slices.Contains(reasons, "owner") })
	torrents, err := a.debrid.ReleaseTorrents(ctx, slices.Collect(maps.Keys(cached)))
	if err != nil {
		return nil, nil, err
	}
	for id := range cached {
		of, known := torrents[id]
		for _, hash := range of {
			if asked[hash] {
				pinned[hash] = true
			}
		}
		if !known {
			title, _, _, _ := a.cache.EvictionTarget(id)
			pins = append(pins, core.Release{Name: cmp.Or(title, id)})
		}
	}
	list := func(named map[string]bool) (out []core.Release) {
		for hash := range named {
			out = append(out, core.Release{Protocol: core.ProtocolTorrent, InfoHash: hash})
		}
		return out
	}
	return append(pins, list(pinned)...), list(chosen), nil
}

// cachePinsWhole are all pins of the disk cache, or an error. When the folder of
// the cache could not be opened at the start, another one took its place, and
// the pins are in the first. A shared cache has them in the database.
func (a *App) cachePinsWhole(ctx context.Context) (map[string][]string, error) {
	if a.cache == nil {
		return nil, errors.New("there is no disk cache")
	}
	if issue := a.cacheStartupIssue; issue != nil && !a.cache.Shared() {
		return nil, fmt.Errorf("the folder of the disk cache was not opened: %w", issue.reason)
	}
	return a.cache.PinsWhole(ctx)
}

// importsInTheWay names imports by their connections, also those that are switched off.
func (a *App) importsInTheWay(under []keep.ImportUnderWay) error {
	out := &debrid.CleanupImportError{}
	rows := a.cfg.Read().ArrIntegrations
	for _, i := range under {
		name := ""
		if at := slices.IndexFunc(rows, func(row config.ArrIntegration) bool { return row.ID == i.Source }); at >= 0 {
			name = rows[at].Name
		}
		out.Imports = append(out.Imports, debrid.ImportUnderWay{Connection: i.Source, Name: name, State: string(i.State)})
	}
	return out
}

// keepNamesReady is an error while Keep's records cannot say what it has a use for: an upgrade
// has not finished, or an import of titles is under way.
func (a *App) keepNamesReady(ctx context.Context) error {
	for _, version := range []int{18, keep.ImportStep, keep.CleanupStep} { // 18: keep_jobs_latest
		if ready, err := store.Applied(ctx, a.db, "keep", version); err != nil {
			return err
		} else if !ready {
			return debrid.ErrCleanupNotReady
		}
	}
	if under, err := a.keepRunner.Store.Importing(ctx); err != nil {
		return err
	} else if len(under) > 0 {
		return a.importsInTheWay(under)
	}
	return nil
}

// keepNames is what Keep's records say of torrents without an item
// (CleanupSources.Kept). They are written whether Keep is on or off.
func (a *App) keepNames(ctx context.Context, looked *keep.LookedFor, reading uint64, items []debrid.KeptItem) (out debrid.KeptNames, err error) {
	if err := a.keepNamesReady(ctx); err != nil {
		return out, err
	}
	s := a.keepRunner.Store
	hashes, asked := make([]string, len(items)), make([]keep.LookedForItem, len(items))
	for i, item := range items {
		hashes[i], asked[i] = item.Hash, keep.LookedForItem{Torrent: item.Hash, Name: item.Name, Goes: item.Goes}
		for _, f := range item.Files {
			asked[i].Files = append(asked[i].Files, f.Path)
		}
	}
	found, err := looked.Of(ctx, reading, asked)
	if err != nil {
		return out, err
	}
	out.Looking, out.Unread, out.Unnamed = found.Looking, found.Unread, debrid.CleanupUnnamed{Nameless: found.Nameless, PartlyNamed: found.PartlyNamed}
	if out.Wanted, out.Seen, err = s.WantedTorrents(ctx, hashes); err != nil {
		return out, err
	}
	for i, hash := range hashes {
		if found.Imported[i] {
			out.Wanted[hash] = true
		}
	}
	out.Left, err = s.LeftTorrents(ctx, hashes)
	return out, err
}

func (a *App) keepReconcile() *runner.Reconcile {
	s := a.debrid
	return &runner.Reconcile{Credentials: s.KeepCredentials, Observe: s.ObserveKeepAccount, Serves: s.KeepServes, Ask: s.AskKeepAccount, RemovalStarted: s.KeepAdoptionRemovalStarted, Removals: s.RecoverKeepRemovals, SubscribeRemovals: s.SubscribeKeepRemovals, Evidence: match.ReconcileSources{
		ResumeStop: func(claim debrid.KeepClaim, item, hash string, known debrid.KeepContent) string {
			return s.KeepResumeStop(claim, item, hash, known, !a.cfg.Read().Debrid.CachedOnly)
		},
		Download:   func() bool { return !a.cfg.Read().Debrid.CachedOnly },
		Takers:     s.KeepTakers,
		Content:    match.Content(a.vault, a.storedPrivate),
		Configured: s.KeepAccountConfigured, Observe: s.ObserveKeepAccount, Last: s.LastKeepReading,
		Lookup: s.LookupKeepItem, Claim: s.ReadKeepClaim, Clock: a.keepRunner.Store.DatabaseTime,
	}.Pass}
}
