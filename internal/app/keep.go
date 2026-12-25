package app

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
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
	store.SetSeasonSources(func(profile string) (bool, bool) { return a.resolver.KeepSeasonSources(profile) }) // made later
	store.SetUsenetSources(func(profile string) bool { return a.resolver.KeepTakesNZBs(profile) })
	store.SetRepairs(keep.RepairEnv{
		TakesAdds: func(provider string) bool { return a.debrid != nil && a.debrid.KeepTakesAdds(provider) },
		Takers: func() []string {
			if a.debrid == nil {
				return nil
			}
			return a.debrid.KeepTakers()
		},
		Proves: func(provider string) bool { return a.debrid != nil && a.debrid.KeepProvesAbsence(provider) },
		Bars:   func(key core.RatingKey, r core.Release) bool { return a.resolver.KeepBars(key, r) }, // made later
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
			Title:  a.keptTitle, Search: a.resolver.SearchForKeep, Home: a.homeRules, Stored: a.resolver.StoredForKeep, Review: a.resolver.ReviewForKeep, NoSources: a.resolver.KeepNobodyServes, WithinLimits: a.resolver.KeepWithinLimits, Vault: a.vault,
			Inventories: a.debrid.KeepInventories, Add: a.debrid.AcquireForKeep, Place: a.debrid.KeepPlaceAt,
			ResumeSelection: a.debrid.ResumeKeepSelection, StoredPrivate: a.storedPrivate, StoredPrivates: storedPrivates,
			Claim: a.debrid.ReadKeepClaim, RemovalStarted: a.debrid.KeepAdoptionRemovalStarted,
			InstallID: installID, Download: func() bool { return !a.cfg.Read().Debrid.CachedOnly },
			RankHeld: a.resolver.RankHeldForKeep, Episodes: a.showEpisodes, Stories: kept.Stories, SearchSeason: a.resolver.SearchSeasonForKeep, Offered: a.resolver.OfferedForKeep, Version: a.resolver.ReviewVersionForKeep, Bars: a.resolver.KeepBars, Better: a.betterForKeep,
		}
	}
	addsOn := func() bool { return a.debrid != nil && a.debrid.KeepAddsAvailable() }
	a.keepRunner = runner.Runner{Store: store, Catalogue: &kept, Cluster: a.cluster, Enabled: a.keepOn,
		// It reads the accounts and rewrites what it knows of them, and what it did not
		// finish waits as while the server was off. A kept copy plays without it.
		Begin:    a.awaitSnapshot,
		NewPass:  func(leader *keep.Store) runner.Step { return sources().LeaderPass(leader) },
		AddsOn:   addsOn,
		Profiles: a.formerProfiles,
		Shows: &runner.Shows{Known: a.keptShowsKnown, Episodes: func(ctx context.Context, show core.RatingKey) (core.EpisodeList, error) {
			return a.catalog.StoredEpisodeList(ctx, show)
		}},
		Repairs: &runner.Repairs{Known: a.keptLossesKnown},
		Alerts:  &runner.Alerts{Configured: func() map[string]string { return a.keptAccounts().Configured }, Announce: a.announceKept},
		Lists:   func(leader *keep.Store) *keep.Lists { return a.keptLists(leader, addsOn) },
		Checks: &runner.Checks{Set: a.keepSet, Playing: a.somebodyPlays, Known: a.keptNZBsKnown, Look: func(ctx context.Context, leader *keep.Store, c keep.NZBCheck, set string) (keep.NZBResult, bool, error) {
			with := sources()
			with.Store = leader
			return with.CheckNZB(ctx, c, set)
		}},
		Seasons: &runner.Seasons{Term: func(leader *keep.Store) *keep.Seasons {
			service, held := *a.keptService(), sources()
			service.Store, held.Store = leader, leader
			return &keep.Seasons{Store: leader, Search: service.SearchSeasonAuto, Bind: held.BindEpisodes, Searchable: a.seasonSearchable, AddsOn: addsOn, Takers: a.debrid.KeepTakers, Known: a.keptShowsKnown, Feeds: a.keptFeeds,
				Better: a.betterForKeep, UpgradesKnown: a.keptUpgradesKnown, BindBetter: held.BetterEpisodes, OtherNumbers: a.otherNumbers}
		}, Updates: a.showUpdates},
		Imports: a.keptImports(sources),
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
	return &keep.ShowUpdates{Store: leader, Episodes: a.catalog.StoredEpisodeList,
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

// watchKeep tells the leader when Keep is switched on or off, and when the household
// begins to watch feeds: a loop without a season to look at sleeps until then.
func (a *App) watchKeep() {
	var was, watched atomic.Bool
	names := profileNames(a.cfg.Read())
	was.Store(a.keepOn())
	watched.Store(a.watchesFeeds())
	var mu sync.Mutex
	a.cfg.Subscribe(func(c config.Config) {
		// A profile came or went: titles may have one to follow, or none any more.
		mu.Lock()
		now := profileNames(c)
		moved := !slices.Equal(now, names)
		names = now
		mu.Unlock()
		if moved {
			a.keepRunner.Store.Changed(context.Background())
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
func (a *App) keptLists(leader *keep.Store, addsOn func() bool) *keep.Lists {
	return &keep.Lists{Store: leader, Read: a.readStoredList, Profile: a.keepProfile, AddsOn: addsOn, Known: a.keptShowsKnown, MaySee: a.maySeeStored, Active: a.viewerActive, ViewerOf: keptListViewer}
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

// keptSources tells Keep which sources can have torrents for it.
func (a *App) keptSources(c config.Config) {
	a.keepRunner.SourcesChanged(context.Background(), torrentsForKeep(c, a.indexers))
}

// torrentsForKeep names for each profile the sources that can have torrents for its kept
// titles, by the same rule that decides whether a season has one to ask (Serves).
func torrentsForKeep(c config.Config, m *newznab.Manager) map[string][]string {
	of := map[string][]string{}
	for _, p := range c.Quality.Profiles {
		of[p.Name] = m.TorrentSources(releasepolicy.Sources(p, c.Keep.Sources()))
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

// keptNZBsKnown is that for kept NZBs.
func (a *App) keptNZBsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.NZBCheckStep)
}

// keptUpgradesKnown is that for upgrades.
func (a *App) keptUpgradesKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.UpgradeStep)
}

// keptVersionsKnown is that for titles kept in several versions.
func (a *App) keptVersionsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.VersionStep)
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
		Anime: a.resolver.KeepAnimeNames, Load: a.resolver.LoadAnimeNames, Rank: a.resolver.RankFedForKeep, When: a.fedNow,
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

// keptCopy is the kept copy Play tries first. With Keep off there is none, and
// Play goes its ordinary way.
func (a *App) keptCopy(k core.RatingKey) (keep.Held, bool) {
	if !a.keepOn() {
		return keep.Held{}, false
	}
	return a.keepMirror.Lookup(k, keep.AutoSlot)
}

// keptContent is the torrent of the copy keptCopy has, for as long as that has one.
func (a *App) keptContent(k core.RatingKey) string {
	if !a.keepOn() {
		return ""
	}
	return a.keepMirror.Content(k, keep.AutoSlot)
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
// stage, notes, and where Keep adds are on with their measures.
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
		out["adds"] = keepAddStatus{AddStatus: s.AddStatus(), Kinds: a.debrid.KeepAddKinds(), Clustered: a.clustered(), Available: a.debrid.KeepAddsAvailable()}
	}
	return out
}

// keepAddStatus is where Keep adds are on here, whether an account here
// takes them now (Available: off on a cluster or for every kind, or with no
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
		Compare: a.compareKept, CatalogTitle: a.catalog.Get, StoredTitle: a.catalog.CachedTitle, Review: a.resolver.ReviewForKeep, Work: a.workers.Enter,
		NoSources: a.resolver.KeepNobodyServes,
		Season:    a.resolver.KeepSeason, EpisodeNumbers: a.episodeNumbers, ReviewSeason: a.resolver.ReviewSeasonForKeep, Target: a.resolver.KeepTargetFor}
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
	s.UpgradesKnown, s.ImportKnown = a.keptUpgradesKnown, a.keptImportsKnown
	s.RequestsKnown, s.VersionsKnown = a.keptRequestsKnown, a.keptVersionsKnown
	s.MaySee = a.maySeeStored
	if a.debrid != nil {
		s.Configured = a.keepConfigured
		store := a.keepRunner.Store
		if m, ok := a.vault.(vault.Membership); ok {
			s.SavedNZBs = m.Kept
		}
		s.NZBsKnown = a.keptNZBsKnown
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

// keepNames is what Keep's records say of torrents without an item
// (CleanupSources.Kept). They are written whether Keep is on or off.
func (a *App) keepNames(ctx context.Context, looked *keep.LookedFor, reading uint64, items []debrid.KeptItem) (out debrid.KeptNames, err error) {
	for _, version := range []int{18, keep.ImportStep, keep.CleanupStep} { // 18: keep_jobs_latest
		if ready, err := store.Applied(ctx, a.db, "keep", version); err != nil {
			return out, err
		} else if !ready {
			return out, debrid.ErrCleanupNotReady
		}
	}
	s := a.keepRunner.Store
	if under, err := s.Importing(ctx); err != nil {
		return out, err
	} else if len(under) > 0 {
		return out, a.importsInTheWay(under)
	}
	hashes, asked := make([]string, len(items)), make([]keep.LookedForItem, len(items))
	for i, item := range items {
		hashes[i], asked[i] = item.Hash, keep.LookedForItem{Torrent: item.Hash, Name: item.Name, Files: item.Files, Goes: item.Goes}
	}
	found, err := looked.Of(ctx, reading, asked)
	if err != nil {
		return out, err
	}
	out.Looking, out.Unread = found.Looking, found.Unread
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
	return &runner.Reconcile{Credentials: s.KeepCredentials, Observe: s.ObserveKeepAccount, RemovalStarted: s.KeepAdoptionRemovalStarted, Removals: s.RecoverKeepRemovals, SubscribeRemovals: s.SubscribeKeepRemovals, Evidence: match.ReconcileSources{
		ResumeStop: func(claim debrid.KeepClaim, item, hash string, known debrid.KeepContent) string {
			return s.KeepResumeStop(claim, item, hash, known, !a.cfg.Read().Debrid.CachedOnly)
		},
		Download:   func() bool { return !a.cfg.Read().Debrid.CachedOnly },
		Content:    match.Content(a.vault, a.storedPrivate),
		Configured: s.KeepAccountConfigured, Observe: s.ObserveKeepAccount, Last: s.LastKeepReading,
		Lookup: s.LookupKeepItem, Claim: s.ReadKeepClaim, Clock: a.keepRunner.Store.DatabaseTime,
	}.Pass}
}
