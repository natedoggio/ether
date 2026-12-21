package resolver

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/flight"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releasehealth"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/transcode"
	"github.com/braedonsaunders/ether/internal/vault"
)

const (
	defaultMaxTraces  = 50
	maxHealthAttempts = 32
	// speculativeHealthAttempts caps a warm-up nobody has pressed Play on:
	// every health check downloads an NZB, and indexers count grabs. A Play
	// that takes the warm-up over lifts the cap (#224).
	speculativeHealthAttempts = 4
	defaultSearchCacheTTL     = 6 * time.Hour
	defaultUnavailableTTL     = 24 * time.Hour
	defaultMaxCandidates      = 3
	// Newly aired episodes and releases (<72h since release date) use a short
	// unavailable cooloff and empty-search TTL so checking at 8 PM before an
	// upload drops never blocks playback at 10 PM.
	freshReleaseWindow  = 72 * time.Hour
	freshReleaseCooloff = 3 * time.Minute
	// unavailableRecheck bounds how long a remembered "unavailable" answer
	// is trusted when debrid cached-only is off: an uncached torrent sent
	// to download may become ready after the remembered failure. The
	// decision is based on lastUnavailableChecked, which peeks at the
	// checked time of the most recent unavailable entry even after that
	// entry has expired: within this window the remembered answer still
	// serves in the fast-path shape (no Exclude, Prefer, pin or
	// discovered releases), and past it that shape does one fresh search,
	// bypassing the search cache — which may queue the download or serve
	// it ready. Availability entries keep their own TTLs (the
	// health-failed write is capped at failedHealthTTL, fresh releases
	// use freshReleaseCooloff), so Available/KnownUnavailableSince stop
	// hiding a title when the entry expires, without losing the recheck
	// timestamp. With cached-only on, or in the other request shapes, the
	// remembered answer stands until its entry expires. The resolver
	// itself never polls: the recheck runs only when a caller invokes
	// Resolve for preparation or a watchlist check. Interactive playback
	// can retry a remembered miss immediately within its indexer limits.
	unavailableRecheck = 5 * time.Minute
	ReasonSetAsideSlow = "set aside: slow last time"
)

// AnimeCour maps an offset TMDB anime season episode to its 1-based cour
// (part) number, cour-relative episode, and anime-lists TVDB season/episode.
type AnimeCour interface {
	LookupCour(ctx context.Context, req core.SearchRequest) (core.CourMapping, bool, error)
}

// LibraryProfiles answers library membership for quality rules: whether a
// title is in a library a rule names. Implementations cache per title and
// read only the libraries asked about (one indexed read each on a miss).
type LibraryProfiles interface {
	InLibrary(ctx context.Context, t *core.Title, id core.LibraryID) bool
}

// Options tunes a Service. Zero values get sensible defaults.
type Options struct {
	// ForgetRejected forgets the vault's rejected verdict on the content a
	// release id names, on the owner's Unblock (nil: Unblock leaves the
	// vault). It returns how many records it forgot.
	ForgetRejected   func(ctx context.Context, releaseID string) (int, error)
	OfflineLocalFile func(ctx context.Context, search core.SearchRequest, reprobe bool) (offline, recovered bool)
	ReleaseHealth    *releasehealth.Service
	Vault            vault.Store
	Verifier         vault.Verifier
	// ProviderScope names the enabled Usenet providers' article stores
	// (vault.ProviderScope); locked reports a provider in a credential
	// lockout, when a check proves nothing about the set.
	ProviderScope func() (scope string, locked bool)
	// DeadHereKey names the stored record behind an indexer release that an
	// article check proved dead on the current providers, "" otherwise,
	// without downloading anything (the newznab manager's).
	DeadHereKey func(context.Context, core.Release) (vault.Key, error)
	// EpisodeNumbering reads independent release numbering. cachedOnly forbids upstream work.
	EpisodeNumbering func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error)
	EpisodeCrosswalk func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error)
	// SeasonSplits loads split metadata in the background when a search needs
	// it. A nil loader disables split discovery.
	SeasonSplits func(context.Context, int64) ([]core.SeasonSplit, error)
	// LocalSeasonSplit checks already mirrored episode orders without upstream work.
	LocalSeasonSplit func(context.Context, core.SearchRequest) (core.SeasonSplit, error)
	// EpisodeIdentity must read only bounded local catalogue data; no upstream calls.
	BroadcastEpisodes    func(context.Context, core.SearchRequest) map[string][]core.EpisodeNumber
	EpisodeIdentity      func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error)
	SpecialTitles        func(context.Context, int64) []string
	SearchObserved       func(context.Context, *core.Title, []core.Release)
	Discovered           func(context.Context, *core.Title) []core.Release
	Observed             func(context.Context, *core.Title, core.Release)
	BeginObservation     func(context.Context, *core.Title, core.Release) func(context.Context, core.Release) error
	PersistSearch        func(context.Context, *core.Title, []core.Release) error
	Invalidated          func(context.Context, string)
	PinVisibilityChanged func()

	// SavedVersionCandidates reads verified or provider-cached descriptors locally.
	SavedVersionCandidates func(context.Context, *core.Title) []core.Release

	// PinsChanged is called when the set of torrents preferred pin upkeep
	// checks (UpkeepHash of each pin) gains or loses a hash, after the
	// change is stored: a preferred torrent pin added, replaced or removed
	// on this node, or seen in a reload of another node's change. Strict
	// pins, Usenet pins, a torrent already checked for another title and
	// status notes do not call it. A reload that fails calls it once a
	// later read sees the change; a change whose cluster notification is
	// lost is seen only at such a read. It must not block.
	PinsChanged func()
	// PinChanged is called with a title whose strict or preferred pin may
	// have changed (zero: every title): after this node's pin writes and
	// before a reload of pins another node changed. It must not block.
	PinChanged func(core.RatingKey)
	// KeptCopy reads the kept copy of a title the Kept page calls Ready
	// (keep.Mirror.Lookup in the Auto slot); nil: kept titles play the
	// ordinary way.
	KeptCopy func(core.RatingKey) (keep.Held, bool)
	// KeptCredentials is the live debrid provider to credential map the
	// kept copy's routes are checked against.
	KeptCredentials func() map[string]string
	// FetchHeld opens a recorded debrid item, never acquiring.
	FetchHeld func(context.Context, core.Release, debrid.HeldItem) ([]byte, error)
	// KeptNote hands over, without waiting, that a kept copy did not open
	// for reason, or opened (reason empty); nil: nothing is noted.
	KeptNote func(keep.Held, string)
	// SeriesNamesake reports a same-name show with a different premiere year.
	SeriesNamesake func(ctx context.Context, show core.RatingKey, title string, year int) (bool, error)
	// SeriesYearConflict reports whether the catalogue holds a different
	// show titled title that first aired in year (see series_year.go).
	SeriesYearConflict func(ctx context.Context, show core.RatingKey, title string, year int) (bool, error)
	// MovieTitleConflict checks an unmatched movie name against the local catalogue.
	MovieTitleConflict func(ctx context.Context, wanted core.RatingKey, title string, year int) (bool, error)
	// ReleaseTitleIDs independently resolves unmatched names; ambiguity returns no IDs.
	ReleaseTitleIDs func(context.Context, core.MediaType, string) (core.IDs, error)
	// VerifyTitleIDs verifies conflicting indexer title IDs against TMDB/TVDB
	// external ID mappings when title/alias and episode/air-date already match.
	VerifyTitleIDs func(context.Context, core.MediaType, core.IDs, core.IDs) (TitleIDVerdict, error)
	// AnimeCour maps multi-cour TMDB anime season episodes to their cour
	// and cour-relative episode number; nil disables cour mapping.
	AnimeCour AnimeCour
	// AnimeIDs maps anime titles to AniList IDs for SeaDex release ranking;
	// nil disables SeaDex lookups.
	AnimeIDs AnimeIDs
	// SeaDexURL overrides DefaultSeaDexURL; empty uses DefaultSeaDexURL.
	SeaDexURL string
	// SeaDexClient queries SeaDex; nil builds a public-only safefetch client.
	SeaDexClient *http.Client
	// SeaDexTTL bounds how long a SeaDex entry stays fresh before background refresh (0 = 24h).
	SeaDexTTL time.Duration
	// LibraryProfiles resolves a title's per-library quality profile; nil
	// leaves selection to the existing home/away defaults.
	LibraryProfiles LibraryProfiles
	// UsenetServing reports whether at least one primary Usenet provider is
	// able to serve new picks right now (false when all are in backoff).
	UsenetServing func() bool
	// BeginNZBOpening overlaps the first foreground descriptor fetch with
	// connection and article setup. The returned cleanup ends that work.
	BeginNZBOpening func(context.Context, string) (context.Context, func())
	// ProbedMedia returns cached probed MediaInfo for a release from memory
	// (no I/O) so ranking and variant lists can use real tracks when available.
	ProbedMedia   func(core.Release) (core.MediaInfo, bool)
	Logger        *slog.Logger
	Now           func() time.Time
	MaxTraces     int
	RetentionDays int // posts older than this are penalised; 0 = no extra penalty
	// HealthTTL is how long a passed health check is trusted before the
	// release is sampled again (default 6h; negative disables the cache).
	HealthTTL time.Duration
	// HistoryMax bounds the persisted resolution history (default 5000
	// rows); HistoryMaxAge drops older rows (default 90 days).
	HistoryMax    int
	HistoryMaxAge time.Duration
	// Events receives non-blocking resolver.* domain events when set.
	Events *events.Bus
}

// CandidateTrace explains one candidate's fate in a resolution.
type CandidateTrace struct {
	origin        *core.ReleaseOrigin
	Outcome       core.AttemptOutcome   `json:"outcome,omitzero"`
	IndexerID     string                `json:"indexerId,omitempty"`
	PackID        string                `json:"packId,omitempty"`
	Preferences   *releasepolicy.Result `json:"preferences,omitempty"`
	ReleaseID     string                `json:"releaseId"`
	Name          string                `json:"name"`
	Indexer       string                `json:"indexer"`
	Score         float64               `json:"score"`
	CustomFormats []FormatMatch         `json:"customFormats,omitempty"`
	// MinimumFormatScore records a soft score shortfall, including accepted releases.
	MinimumFormatScore  *int   `json:"minimumFormatScore,omitempty"`
	CompatibilityReason string `json:"compatibilityReason,omitempty"`
	// Route explains a move by source routing (routing.go), e.g. "faster
	// source: cached on debrid".
	DevicePreference string        `json:"devicePreference,omitempty"`
	Route            string        `json:"route,omitempty"`
	Rejected         bool          `json:"rejected"`
	Reason           string        `json:"reason,omitempty"`
	CacheBlock       string        `json:"cacheBlock,omitempty"`
	CachePromoted    bool          `json:"cachePromoted,omitempty"`
	Size             int64         `json:"size,omitempty"`
	Height           int           `json:"height,omitempty"`    // parsed resolution, 0 unknown
	Pinned           bool          `json:"pinned,omitempty"`    // the owner's pin for the title
	Attempted        bool          `json:"attempted,omitempty"` // fetch or health validation actually ran
	HealthChecked    bool          `json:"healthChecked"`
	Healthy          bool          `json:"healthy"`
	AudioUnverified  bool          `json:"audioUnverified,omitempty"`
	FetchDuration    time.Duration `json:"fetchDuration"`
	HealthDuration   time.Duration `json:"healthDuration"`
	// err is the validation error behind Reason (uncached.go).
	err            error
	grabAttempted  bool
	rangeFit       int
	hybridDV       bool
	reusedVerified bool
	localFile      bool
	animeDeferred  bool
	stagedHealth   *core.StagedHealth
	// src feeds the stored search (search_history.go).
	src candidateSource
}

// Trace is one recorded resolution attempt, for the admin UI.
type Trace struct {
	Outcome                   core.AttemptOutcome `json:"outcome,omitzero"`
	preferredRelease          string
	Played                    bool             `json:"played,omitempty"`
	PlaybackDevice            string           `json:"playbackDevice,omitempty"`
	PlaybackReason            string           `json:"playbackReason,omitempty"`
	PluginKind                bool             `json:"pluginKind,omitempty"`
	Discovery                 []DiscoveryTrace `json:"discovery,omitempty"`
	Limits                    *TraceLimits     `json:"limits,omitempty"`
	TitleKey                  core.RatingKey   `json:"titleKey"`
	ShowKey                   core.RatingKey   `json:"showKey,omitempty"` // an episode's show
	TitleName                 string           `json:"titleName"`
	Profile                   string           `json:"profile"`
	ProfileSource             ProfileSource    `json:"profileSource,omitempty"`
	ProfileRuleID             string           `json:"profileRuleId,omitempty"`
	LimitRuleIDs              []string         `json:"limitRuleIds,omitempty"`
	At                        time.Time        `json:"at"`
	Candidates                []CandidateTrace `json:"candidates"`
	Winner                    string           `json:"winner,omitempty"` // release id
	Err                       string           `json:"err,omitempty"`
	SearchDuration            time.Duration    `json:"searchDuration"`
	RescueTrigger             string           `json:"rescueTrigger,omitempty"`
	RescueDuration            time.Duration    `json:"rescueDuration,omitempty"`
	SourcePreparationDuration time.Duration    `json:"sourcePreparationDuration"`
	TotalDuration             time.Duration    `json:"totalDuration"`
	// Failover marks a resolution that excluded already-tried releases.
	Failover bool `json:"failover,omitempty"`
	// Pinned is the owner-pinned release id considered for the title;
	// PinStatus says what became of it ("used", "unhealthy: …", …).
	Pinned    string `json:"pinned,omitempty"`
	PinStatus string `json:"pinStatus,omitempty"`
	// Omitted counts candidates dropped from a persisted trace.
	Omitted int `json:"omitted,omitempty"`
	// Routing summarises the source-routing decision (routing.go).
	Routing string `json:"routing,omitempty"`
	// Downgrade explains a winner well below the best quality on offer
	// (failover.go): what failed and what plays instead.
	Downgrade string `json:"downgrade,omitempty"`
	// Ceiling explains a winner below 4K (explain.go): the profile or
	// client limit, or why each 4K release lost.
	Ceiling string `json:"ceiling,omitempty"`
	// Chooser is who selected the winner: "auto" (Ether's ranking) or
	// "viewer" (an explicit Play Version pick that played). Empty on
	// traces recorded before this field, and when nothing was picked.
	Chooser string `json:"chooser,omitempty"`
	// ChosenVersion is the release name when Chooser is "viewer".
	ChosenVersion string `json:"chosenVersion,omitempty"`
	// Unverified marks a winner played after every health check timed
	// out without a confirmed failure (unverified.go).
	Unverified bool `json:"unverified,omitempty"`
	// Queries are the indexer requests this resolution made (capped),
	// QueriesDropped counts the ones past the cap. A support capture
	// exports them with the indexer names replaced.
	Queries        []core.SearchQuery `json:"queries,omitempty"`
	QueriesDropped int                `json:"queriesDropped,omitempty"`
	// ClientID and UserID tie the resolution to the device and viewer
	// that asked, so a support capture includes only that device's
	// searches. Speculative marks warm-ups and detail discovery.
	ClientID    string `json:"clientId,omitempty"`
	UserID      int64  `json:"userId,omitempty"`
	Speculative bool   `json:"speculative,omitempty"`
	// ranked is the order validation was offered candidates in, handed to
	// the history worker as is (search_history.go traceRanks); rankedLead is
	// its first entry as offered when an optimistic start replaced it.
	ranked     []candidate
	rankedLead *candidate
}

// DiscoveryTrace records only the origin and number of returned releases.
type DiscoveryTrace struct {
	Path   string `json:"path"`
	Count  int    `json:"count"`
	Rescue bool   `json:"rescue,omitempty"`
}
type TraceLimits struct {
	ProfileMinHeight int `json:"profileMinHeight"`
	// ProfileMaxHeight is the source ceiling after owner rules or offline limits.
	// ProfileConfiguredMaxHeight is the ceiling in the selected profile.
	ProfileMaxHeight int `json:"profileMaxHeight"`
	// ProfileConfiguredMaxHeight carries presence: nil means the
	// trace predates the field (configured ceiling unknown), while a
	// pointer to 0 is an explicitly unlimited ("Any") profile.
	ProfileConfiguredMaxHeight *int   `json:"profileConfiguredMaxHeight,omitempty"`
	ProfileConfiguredMinHeight *int   `json:"profileConfiguredMinHeight,omitempty"`
	SourceLimitReason          string `json:"sourceLimitReason,omitempty"`
	BroadcastBitrateKbps       int    `json:"broadcastBitrateKbps,omitempty"`
	BroadcastSourceMaxHeight   int    `json:"broadcastSourceMaxHeight,omitempty"`
	ClientMaxHeight            int    `json:"clientMaxHeight"`
	ClientMaxBitrateKbps       int    `json:"clientMaxBitrateKbps"`
	// ClientPreferredSourceHeight is the declared height the request ranks for.
	ClientPreferredSourceHeight int `json:"clientPreferredSourceHeight,omitempty"`
	// AllowHDR and AllowDolbyVision are the profile's HDR policy after
	// the client clamp. A support capture uses them to show an SDR-only
	// ceiling without reading the owner's settings file.
	AllowHDR         bool `json:"allowHdr,omitempty"`
	AllowDolbyVision bool `json:"allowDolbyVision,omitempty"`
}

// effectiveSourceMaxHeight includes the independent scheduled-channel source ceiling.
func (l TraceLimits) effectiveSourceMaxHeight() int {
	if l.BroadcastSourceMaxHeight > 0 && (l.ProfileMaxHeight == 0 || l.BroadcastSourceMaxHeight < l.ProfileMaxHeight) {
		return l.BroadcastSourceMaxHeight
	}
	return l.ProfileMaxHeight
}

type searchCacheEntry struct {
	forgotten       bool
	incomplete      bool
	incompleteScope string
	sharedSearch    bool
	titlePage       bool
	pageGather      *core.SearchGather
	refreshed       time.Time
	results         []core.Release
	// private holds the private copies the search saw
	// (core.PrivateHashes), some of which a de-duplication may have
	// dropped from results.
	private []string
	expires time.Time
	// req is the request the results answer, with the enrichment its
	// writer applied.
	req core.SearchRequest
	// gapUntil is set on an answer that lacks only indexers Ether refused
	// without a request (core.NoteSearchGap): the earliest time one of
	// them can be asked again, when the entry expires.
	gapUntil time.Time
}

func (e searchCacheEntry) emptyFromSharedSearch() bool {
	return e.sharedSearch && len(e.results) == 0
}

func (e searchCacheEntry) completeForVersionSlots() bool {
	return !e.incomplete && !e.emptyFromSharedSearch()
}

// serves reports whether e answers req. Each part of the enrichment a
// request carries (release numbering, cour mapping) must be the one the
// results were searched with; a part it lacks takes what the entry has,
// because the enriched search only adds queries.
func (e searchCacheEntry) serves(req core.SearchRequest) bool {
	if e.req.EffectiveEpisodeOrder() != req.EffectiveEpisodeOrder() {
		return false
	}
	if req.Daily && req.CanSearchByAirDate() &&
		(!e.req.Daily || e.req.Released.UTC().Format(time.DateOnly) != req.Released.UTC().Format(time.DateOnly)) {
		return false
	}
	if n := numberingEnrichment(req); n != "" && n != numberingEnrichment(e.req) {
		return false
	}
	if c := courEnrichment(req); c != "" && c != courEnrichment(e.req) {
		return false
	}
	if tokens := releaseparse.AnimeSearchEpisodeTokens(req); len(tokens) > 0 && !slices.Equal(tokens, releaseparse.AnimeSearchEpisodeTokens(e.req)) {
		return false
	}
	return true
}

type inflight struct {
	done     chan struct{}
	res      *core.Resolution
	err      error
	play     func() // marks the shared resolution as an explicit Play
	playback bool   // the leader started under foreground playback rules
	cancel   context.CancelFunc
	waiters  int // guarded by flightMu
}

// Service implements core.Resolver.
type Service struct {
	forgetRejected            func(context.Context, string) (int, error)
	dailyShows                dailyShowCache
	vault                     vault.Store
	verifier                  vault.Verifier
	providerScope             func() (string, bool)
	deadHereKey               func(context.Context, core.Release) (vault.Key, error)
	releaseTitles             releaseTitleCache
	releaseTitleIDs           func(context.Context, core.MediaType, string) (core.IDs, error)
	titleIDs, keepTitleIDs    titleIDVerifications
	verifyTitleIDs            func(context.Context, core.MediaType, core.IDs, core.IDs) (TitleIDVerdict, error)
	episodeCrosswalk          func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error)
	episodeNumbering          func(context.Context, core.SearchRequest, bool) (core.ReleaseNumbering, error)
	seasonSplits              func(context.Context, int64) ([]core.SeasonSplit, error)
	localSeasonSplit          func(context.Context, core.SearchRequest) (core.SeasonSplit, error)
	splitMetadata             map[int64]splitMetadata // guarded by bgMu
	splitLoads                int                     // guarded by bgMu
	broadcastEpisodes         func(context.Context, core.SearchRequest) map[string][]core.EpisodeNumber
	episodeIdentity           func(context.Context, core.RatingKey, core.EpisodeOrder, int, int, []string) (core.EpisodeIdentity, error)
	specialTitles             func(context.Context, int64) []string
	years, keepYears          seriesYears
	seriesNamesake            func(context.Context, core.RatingKey, string, int) (bool, error)
	seriesYearConflict        func(ctx context.Context, show core.RatingKey, title string, year int) (bool, error)
	movieTitleConflict        func(ctx context.Context, wanted core.RatingKey, title string, year int) (bool, error)
	animeCour                 AnimeCour
	animeIDs                  AnimeIDs
	seaDexURL                 string
	seaDexClient              *http.Client
	seaDexTTL                 time.Duration
	libProfiles               LibraryProfiles
	availabilityGeneration    uint64
	availabilityDeadlines     availabilityDeadlines
	availabilityDeadlineByKey map[int64]*availabilityDeadline

	subtitleChecks       map[string]bool
	subMiss              map[string]time.Time
	subVerdicts          map[string]bool
	rejectionWriteMu     sync.Mutex
	rejections           map[core.RatingKey][]core.Release
	titleBlocks          map[core.RatingKey]map[string]string
	searchObserved       func(context.Context, *core.Title, []core.Release)
	discovered           func(context.Context, *core.Title) []core.Release
	offlineLocalFile     func(context.Context, core.SearchRequest, bool) (offline, recovered bool)
	observed             func(context.Context, *core.Title, core.Release)
	beginObservation     func(context.Context, *core.Title, core.Release) func(context.Context, core.Release) error
	persistSearch        func(context.Context, *core.Title, []core.Release) error
	invalidated          func(context.Context, string)
	pinVisibilityChanged func()
	pinsChanged          func()
	pinChanged           func(core.RatingKey)
	keptCopy             func(core.RatingKey) (keep.Held, bool)
	keptCredentials      func() map[string]string
	fetchHeld            func(context.Context, core.Release, debrid.HeldItem) ([]byte, error)
	keptNote             func(keep.Held, string)
	kept                 keptStats

	savedVersionCandidates func(context.Context, *core.Title) []core.Release

	// relSets holds titles' release sets (release_set.go).
	relSets releaseSetState
	// descriptorPools memoizes positional menu pools (positional_menu.go).
	descriptorPools descriptorPoolCache
	// detailGeneration counts InvalidateDetailVariants calls. A positional
	// snapshot's stamp carries it, so a snapshot a worker built from inputs
	// an invalidation replaced (a local file found, a pin set) is never
	// taken for current.
	detailGeneration atomic.Uint64

	// pinRecovery holds the pin reads that failed and wait for the one
	// recovery in flight (recoverPins).
	pinRecovery pinRecovery
	// onPinRecovery, when set by a test, runs before each recovery round
	// with what it reads: these titles, or every pin.
	onPinRecovery func(titles []core.RatingKey, all bool)
	// afterPinRead, when set by a test, runs between a pin reload's read
	// and its update of the cache.
	afterPinRead    func()
	usenetServing   func() bool
	beginNZBOpening func(context.Context, string) (context.Context, func())
	indexer         core.Indexer
	health          core.HealthChecker
	releaseHealth   *releasehealth.Service
	db              *sql.DB
	log             *slog.Logger
	now             func() time.Time

	cfgMu                sync.RWMutex
	rcfg                 config.Resolver
	quality              config.Quality
	catalogLang          string // catalogue metadata language ("en-US"): the server's language
	debridCachedOnly     bool
	debridOrder          map[string]int // provider id to its place in the debrid config
	slowPlaybackPaths    playbackSourcePaths
	directSourceAccounts bool
	pinUpkeep            bool // config.Availability.PinUpkeep (pin_upkeep.go)
	stagedHealth         bool // config.Usenet.StagedHealth (staged_health.go)
	videoTranscodingOff  bool
	videoUnavailable     func() bool
	remoteMaxBitrateKbps int
	probedMedia          func(context.Context, core.Release) (core.MediaInfo, bool)
	probePage            func(context.Context, []core.Release) context.Context
	localCacheHas        func(releaseID string) bool
	localCacheStates     func(context.Context, []string) map[string]core.ReleaseCacheState
	activeCachedReleases func([]string) map[string]bool
	playingCopies        func(core.RatingKey) []core.PlayingCopy
	cachedCopyAllowed    func(context.Context, *core.User, *core.Title) bool
	cachedCopySubtitles  func(context.Context, *core.Title, *core.User, core.MediaInfo, core.Release) []core.StreamInfo
	cachedCopyViewer     func(context.Context, core.ResolveRequest) (*core.User, error)
	scorer               *FormatScorer
	indexerPriority      map[string]int  // indexer id → Priority (lower ranks first)
	indexerAddonOrder    map[string]bool // indexer id → keep Stremio add-on's own result order
	indexerSourceBand    map[string]int  // indexer id → priority band when any add-on keeps its own order
	defaultSourceBand    int             // band for sources not listed in cfg.Indexers
	scorerErr            error
	sources              string // sourcesKey of the applied config

	mu                   sync.RWMutex
	bad                  map[string]badMark     // release id -> blocklist mark
	badContent           map[string]badMark     // cross-indexer content id -> blocklist mark
	contentByRelease     map[string]contentLink // release id -> learned content identities
	failedGrabs          map[string]failedGrabMark
	reps                 map[string]reputation
	avail                map[int64]availEntry
	searchCache          map[string]searchCacheEntry
	seasonReleaseNumbers map[seasonReleaseKey]seasonReleaseNumbers
	runtimeAllowances    map[runtimeAllowanceKey]bool
	searchWrites         map[string]*searchWrite
	poolRevisions        map[core.RatingKey]poolRevision // last ranked pool per title (candidate_revision.go)
	recentWarmPicks      map[warmPickKey]recentWarmPick
	forgotPlaybackAt     map[string]time.Time
	recentAutoSelections map[autoSelectionKey]recentAutoSelection
	retentionDays        int
	verified             map[string]verificationEntry
	verificationScopes   map[string]*verificationGeneration
	verificationEpoch    uint64
	verificationRevoking map[string]int
	failedHealth         map[string]time.Time // confirmed source failures, briefly skipped on subsequent resolves
	failedUncached       map[string]time.Time // confirmed debrid cache misses, demoted behind ready candidates
	healthTTL            time.Duration
	seaDexMem            map[int64]*seaDexEntry
	seaDexDBMiss         map[int64]time.Time
	seaDexKeys           map[string]seaDexKeyCache
	seaDexKeyMiss        map[string]time.Time
	seaDexFail           map[int64]time.Time

	// sourceWait counts, per source ID, recent Play searches a slow source
	// added nothing playable to (slow_source.go).
	sourceWaitMu     sync.Mutex
	sourceWait       map[string]sourceWaitState
	discoveryHistory map[discoveryHistoryKey][]discoveryAnswer // guarded by sourceWaitMu

	chapters chapterLearning

	tracesMu  sync.Mutex
	traces    []Trace
	maxTraces int

	// liveMu is a leaf lock guarding in-flight search streaming for
	// concurrent version-slot observation (WatchVersionSlots). Never acquire
	// s.mu, s.bgMu, or ls.mu while holding s.liveMu.
	liveMu       sync.Mutex
	liveSearches map[string]*liveSearch
	liveWaiters  map[string][]chan struct{}

	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgMu     sync.Mutex
	// availPersistMu orders queued availability writes against invalidation
	// so a revoked verdict is never written back after it was cleared.
	availPersistMu           sync.Mutex
	bgClosed                 bool
	bookkeeping              []bookkeepingJob
	bookkeepingSize          int
	historyDropped           atomic.Int64 // history writes lost since the last written row
	bookkeepingRunning       bool
	bookkeepingIdle          chan struct{}
	bookkeepingCtx           context.Context
	bookkeepingCancel        context.CancelFunc
	bgWG                     sync.WaitGroup
	versionRankings          map[[32]byte]versionRanking
	detailVariants           map[[32]byte]*detailVariantSnapshot        // bgMu; lazy detail labels
	detailVariantWorkers     int                                        // bgMu
	refills                  map[string]chan struct{}                   // search key -> in-flight cache refill; guarded by bgMu
	refillRetryAfter         map[string]time.Time                       // next cache refill allowed; guarded by bgMu
	speculativeBudgetUntil   map[string]time.Time                       // purpose -> cooloff after discovery-share exhaustion; guarded by bgMu
	seaDexPlay, seaDexKeep   seaDexWork                                 // guarded by bgMu
	keepSeaDexAttempts       map[int64]time.Time                        // owned by the single Keep consumer
	releaseTitleQueue        []releaseTitleWarmJob                      // guarded by bgMu
	releaseTitlePending      map[releaseTitleKey]bool                   // guarded by bgMu
	releaseTitleRunning      bool                                       // guarded by bgMu
	releaseTitleIdle         chan struct{}                              // guarded by bgMu
	releaseTitleWarmInterval time.Duration                              // 0 = defaultReleaseTitleWarmInterval
	releaseTitleWarmWait     func(context.Context, time.Duration) error // nil = timer wait
	releaseTitleMaxEntries   int                                        // 0 = maxReleaseTitleEntries

	flightMu      sync.Mutex
	flights       map[string]*inflight
	healthFlights flight.Group[playbackHealthKey, bool]

	delivery       deliveryState
	clientDelivery clientDeliveryState

	route routingState // source routing: startup measurements and signals

	con consoleState // pins, release memory, health results, history (console.go)

	extend extendState // descriptor registry for ranking/rules (extend_registry.go)

	invalMu sync.Mutex
	inval   *clusterbus.Invalidator // nil on a standalone server

	usenetVerdicts *UsenetVerdictCache

	versionPrechecks versionPrecheckState // picked-version checks run ahead of Play (version_precheck.go)

	events *events.Bus
}

var _ core.Resolver = (*Service)(nil)

// New builds a resolver Service. indexer is the aggregate indexer
// (typically *newznab.Manager); health may be nil (health checks are
// then skipped); db may be nil (state then lives in memory).
func New(indexer core.Indexer, health core.HealthChecker, db *sql.DB, cfg config.Config, opts Options) *Service {
	s := &Service{vault: opts.Vault, verifier: opts.Verifier, providerScope: opts.ProviderScope, deadHereKey: opts.DeadHereKey, forgetRejected: opts.ForgetRejected, releaseTitleIDs: opts.ReleaseTitleIDs, verifyTitleIDs: opts.VerifyTitleIDs, episodeNumbering: opts.EpisodeNumbering, episodeCrosswalk: opts.EpisodeCrosswalk, seasonSplits: opts.SeasonSplits, localSeasonSplit: opts.LocalSeasonSplit, episodeIdentity: opts.EpisodeIdentity, broadcastEpisodes: opts.BroadcastEpisodes, specialTitles: opts.SpecialTitles, seriesNamesake: opts.SeriesNamesake, seriesYearConflict: opts.SeriesYearConflict, animeCour: opts.AnimeCour, libProfiles: opts.LibraryProfiles, searchObserved: opts.SearchObserved, persistSearch: opts.PersistSearch, discovered: opts.Discovered, offlineLocalFile: opts.OfflineLocalFile, observed: opts.Observed, beginObservation: opts.BeginObservation, invalidated: opts.Invalidated, usenetServing: opts.UsenetServing,
		movieTitleConflict: opts.MovieTitleConflict, beginNZBOpening: opts.BeginNZBOpening, savedVersionCandidates: opts.SavedVersionCandidates,
		indexer: indexer, health: health, db: db, releaseHealth: opts.ReleaseHealth,
		bad: map[string]badMark{}, badContent: map[string]badMark{},
		contentByRelease: map[string]contentLink{}, failedGrabs: map[string]failedGrabMark{},
		reps:  map[string]reputation{},
		avail: map[int64]availEntry{}, searchCache: map[string]searchCacheEntry{}, poolRevisions: map[core.RatingKey]poolRevision{},
		flights:              map[string]*inflight{},
		retentionDays:        opts.RetentionDays,
		maxTraces:            opts.MaxTraces,
		verified:             map[string]verificationEntry{},
		verificationScopes:   map[string]*verificationGeneration{},
		healthTTL:            opts.HealthTTL,
		usenetVerdicts:       NewUsenetVerdictCache(),
		events:               opts.Events,
		pinVisibilityChanged: opts.PinVisibilityChanged,
		pinsChanged:          opts.PinsChanged,
		pinChanged:           opts.PinChanged,
		keptCopy:             opts.KeptCopy,
		keptCredentials:      opts.KeptCredentials,
		fetchHeld:            opts.FetchHeld,
		keptNote:             opts.KeptNote,
		kept:                 keptStats{openFailed: newKeptOpenCounters()},
	}
	s.SetProbedMedia(opts.ProbedMedia)
	s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	s.bookkeepingCtx, s.bookkeepingCancel = context.WithCancel(context.Background())
	if s.healthTTL == 0 {
		s.healthTTL = 6 * time.Hour
	}
	s.log = opts.Logger
	if s.log == nil {
		s.log = slog.Default()
	}
	s.now = opts.Now
	if s.now == nil {
		s.now = time.Now
	}
	if s.maxTraces <= 0 {
		s.maxTraces = defaultMaxTraces
	}
	s.UpdateConfig(cfg)
	s.con.init(opts)
	s.initSeaDex(opts)
	s.loadPersisted(context.Background())
	if s.db != nil {
		// An upgrade reconsiders legacy runtime rejections after the server
		// listens; reload what it changed once it is done.
		store.WhenApplied(s.bgCtx, s.db, runtimeRejectionsBackfill, 1, func(ctx context.Context) {
			s.applyRemote(ctx, nil, true)
		})
	}
	s.queueChapterRefresh()
	return s
}

// SetProbedMedia supplies a cache lookup for callers without a batched reader.
func (s *Service) SetProbedMedia(fn func(core.Release) (core.MediaInfo, bool)) {
	if fn == nil {
		s.SetProbedMediaPage(nil, nil)
		return
	}
	s.SetProbedMediaPage(func(_ context.Context, rel core.Release) (core.MediaInfo, bool) {
		return fn(rel)
	}, nil)
}

func (s *Service) SetProbedMediaPage(fn func(context.Context, core.Release) (core.MediaInfo, bool), page func(context.Context, []core.Release) context.Context) {
	if s == nil {
		return
	}
	s.cfgMu.Lock()
	s.probedMedia, s.probePage = fn, page
	s.cfgMu.Unlock()
}

// ContentIDForRelease returns the known W116 content ID for releaseID from
// in-memory links without touching the database.
func (s *Service) ContentIDForRelease(releaseID string) string {
	if s == nil || releaseID == "" {
		return ""
	}
	s.mu.RLock()
	link, ok := s.contentByRelease[releaseID]
	s.mu.RUnlock()
	if !ok {
		return ""
	}
	if link.contentID != "" {
		return link.contentID
	}
	return link.preFetchID
}

func (s *Service) probedMediaIn(ctx context.Context, rel core.Release) (core.MediaInfo, bool) {
	if copies, _ := ctx.Value(playingCopyMediaKey{}).(map[string]core.MediaInfo); copies != nil {
		if info, ok := copies[rel.ID]; ok {
			return info, true
		}
	}
	if s == nil {
		return core.MediaInfo{}, false
	}
	s.cfgMu.RLock()
	fn := s.probedMedia
	s.cfgMu.RUnlock()
	if fn == nil {
		return core.MediaInfo{}, false
	}

	info, ok := fn(ctx, s.probeReleaseBinding(rel))
	if !ok || info.Estimated || len(info.Streams) == 0 {
		return core.MediaInfo{}, false
	}
	return info, true
}

func (s *Service) probeReleaseBinding(rel core.Release) core.Release {
	if rel.ContentID == "" && rel.ID != "" {
		if cid := s.ContentIDForRelease(rel.ID); strings.HasPrefix(cid, nzb.ContentIDPrefix) && !strings.Contains(cid, "|file:") {
			rel.ContentID = cid
		}
	}
	return rel
}

func (s *Service) withProbePage(ctx context.Context, releases []core.Release) context.Context {
	s.cfgMu.RLock()
	page := s.probePage
	s.cfgMu.RUnlock()
	if page == nil || len(releases) == 0 {
		return ctx
	}
	pool := make([]core.Release, len(releases))
	for i, release := range releases {
		pool[i] = s.probeReleaseBinding(release)
	}
	return page(ctx, pool)
}

// probedAudioLanguagesIn reads a release's probed audio languages through
// the request's probe pages, like probedMediaIn.
func (s *Service) probedAudioLanguagesIn(ctx context.Context, rel core.Release) []string {
	info, ok := s.probedMediaIn(ctx, rel)
	if !ok {
		return nil
	}
	return releasepolicy.ProbedAudioLanguages(info.Streams)
}

func withProbedAudioLanguages(rel core.Release, probedLangs []string) core.Release {
	if len(probedLangs) == 0 {
		return rel
	}
	out := rel
	out.Info.Languages = probedLangs
	return out
}

// UpdateConfig swaps the resolver/quality config snapshot. When the owner
// changes where releases come from (indexers, Usenet or debrid accounts,
// debrid's cached-only switch), cached searches and "not available"
// answers describe the old sources and are forgotten.
func (s *Service) UpdateConfig(cfg config.Config) {
	key := sourcesKey(cfg)
	s.cfgMu.Lock()
	s.rcfg = cfg.Resolver
	s.quality = cfg.Quality
	s.catalogLang = cfg.Catalog.Language
	s.debridCachedOnly = cfg.Debrid.CachedOnly
	s.debridOrder = make(map[string]int, len(cfg.Debrid.Providers))
	for i, p := range cfg.Debrid.Providers {
		s.debridOrder[p.ID] = i
	}
	s.slowPlaybackPaths = configuredPlaybackPaths(cfg)
	s.directSourceAccounts = slices.ContainsFunc(cfg.Debrid.Providers, func(p config.DebridProvider) bool { return p.Enabled }) ||
		slices.ContainsFunc(cfg.Usenet.Providers, func(p config.UsenetProvider) bool { return p.Enabled })
	s.pinUpkeep = cfg.Availability.PinUpkeep
	s.stagedHealth = cfg.Usenet.StagedHealth
	s.videoTranscodingOff = cfg.Transcode.VideoTranscodingOff() || cfg.Transcode.VideoEncodeBlocked()
	s.remoteMaxBitrateKbps = cfg.Transcode.RemoteMaxBitrateKbps
	s.scorer, s.scorerErr = NewFormatScorer(cfg.Resolver.CustomFormats)
	s.indexerPriority = make(map[string]int, len(cfg.Indexers))
	for _, ix := range cfg.Indexers {
		s.indexerPriority[ix.ID] = ix.Priority
	}
	s.indexerAddonOrder, s.indexerSourceBand, s.defaultSourceBand = computeSourceBands(cfg.Indexers)
	changed := s.sources != "" && s.sources != key
	s.sources = key
	s.cfgMu.Unlock()
	s.descriptorPools.reset()
	s.mu.Lock()
	clear(s.recentAutoSelections)
	s.mu.Unlock()
	s.InvalidateDetailVariants()
	if changed {
		s.forgetSourceResults(context.Background())
	}
}

// sourcesKey fingerprints the settings that decide which releases a search
// can find and which of them can play.
func sourcesKey(cfg config.Config) string {
	var b strings.Builder
	for _, ix := range cfg.Indexers {
		fmt.Fprintf(&b, "i|%s|%t|%s|%s|%s|%t|%q|%v|%v\n",
			ix.ID, ix.Enabled, ix.URL, ix.Kind, ix.Protocol, ix.UseAddonOrder, ix.Name, ix.MovieCategories, ix.TVCategories)
	}
	for _, p := range cfg.Usenet.Providers {
		fmt.Fprintf(&b, "u|%s|%t\n", p.ID, p.Enabled)
	}
	fmt.Fprintf(&b, "hardsub|%s\n", cfg.Resolver.HardSubtitles)
	if usenetOnlyConfigured(cfg.Resolver) {
		b.WriteString("usenet-only\n")
	}
	fmt.Fprintf(&b, "d|%t\n", cfg.Debrid.CachedOnly)
	for _, d := range cfg.Debrid.Providers {
		fmt.Fprintf(&b, "d|%s|%s|%t\n", d.ID, d.Kind, d.Enabled)
	}
	return b.String()
}

// forgetSourceResults drops cached searches, "not available" answers and
// briefly-skipped failed sources, so the next play searches the current
// sources afresh.
func (s *Service) forgetSourceResults(ctx context.Context) {
	s.availPersistMu.Lock()
	defer s.availPersistMu.Unlock()
	s.mu.Lock()
	for k, e := range s.avail {
		if !e.available {
			s.forgetAvailabilityEpochLocked(k)
			delete(s.avail, k)
		}
	}
	clear(s.searchCache)
	clear(s.seasonReleaseNumbers)
	clear(s.poolRevisions)
	clear(s.recentWarmPicks)
	clear(s.recentAutoSelections)
	clear(s.failedHealth)
	clear(s.failedUncached)
	clear(s.failedGrabs)
	s.mu.Unlock()
	s.usenetVerdicts.Clear()
	if s.db != nil {
		if err := s.clearSourceRows(ctx, "resolver_availability WHERE available = 0"); err != nil {
			s.log.Warn("forget unavailable titles", "err", err)
		}
		if err := s.clearSourceRows(ctx, "resolver_failed_grabs"); err != nil {
			s.log.Warn("forget failed grabs", "err", err)
		}
	}
	s.log.Info("sources changed: cleared cached searches and unavailable titles")
}

func (s *Service) clearSourceRows(ctx context.Context, from string) error {
	var found bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+from+`)`).Scan(&found); err != nil || !found {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM `+from)
	return err
}

// VODCatalogChanged is called when an IPTV provider's VOD catalogue changed.
// VOD items join search results, so cached searches and "not available"
// answers may be stale; failed grabs, health failures and Usenet verdicts
// are about indexer and Usenet releases and stay, so a catalogue change does
// not make Ether re-grab NZBs it already knows are broken.
func (s *Service) VODCatalogChanged(ctx context.Context) {
	s.availPersistMu.Lock()
	defer s.availPersistMu.Unlock()
	s.mu.Lock()
	for k, e := range s.avail {
		if !e.available {
			s.forgetAvailabilityEpochLocked(k)
			delete(s.avail, k)
		}
	}
	clear(s.searchCache)
	clear(s.seasonReleaseNumbers)
	clear(s.poolRevisions)
	s.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM resolver_availability WHERE available = 0`); err != nil {
			s.log.Warn("forget unavailable titles", "err", err)
		}
	}
	s.log.Info("IPTV VOD catalogue changed: cleared cached searches and unavailable titles")
}

func (s *Service) resolverCfg() config.Resolver {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.rcfg
}

func (s *Service) qualityCfg() config.Quality {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.quality
}

// profileAllowsCam reports whether any quality profile plays pre-release
// copies (cinema recordings, screeners).
func (s *Service) profileAllowsCam() bool {
	for _, p := range s.qualityCfg().Profiles {
		if p.AllowCam {
			return true
		}
	}
	return false
}

func (s *Service) cachedOnly() bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.debridCachedOnly
}

func (s *Service) searchTTL() time.Duration {
	if d := s.resolverCfg().SearchCacheTTL.D(); d > 0 {
		return d
	}
	return defaultSearchCacheTTL
}

func (s *Service) cooloff() time.Duration {
	if d := s.resolverCfg().UnavailableCooloff.D(); d > 0 {
		return d
	}
	return defaultUnavailableTTL
}

func isFreshRelease(t *core.Title, now time.Time) bool {
	if t == nil || t.Released.IsZero() {
		return false
	}
	age := now.Sub(t.Released)
	return age >= -24*time.Hour && age <= freshReleaseWindow
}

func (s *Service) cooloffFor(t *core.Title) time.Duration {
	d := s.cooloff()
	if isFreshRelease(t, s.now()) && d > freshReleaseCooloff {
		return freshReleaseCooloff
	}
	return d
}

func (s *Service) maxCandidates() int {
	if n := s.resolverCfg().MaxCandidates; n > 0 {
		return n
	}
	return defaultMaxCandidates
}

// Available implements core.Resolver.
func (s *Service) Available(ctx context.Context, key core.RatingKey) (bool, bool) {
	if s.HasPlaybackPin(key) {
		return true, true
	}
	e, ok := s.getAvailability(ctx, int64(key))
	if !ok {
		return false, false
	}
	return true, e.available
}

// MarkBad implements core.Resolver.
func (s *Service) MarkBad(ctx context.Context, releaseID string, reason string) error {
	if releaseID == "" {
		return fmt.Errorf("resolver: empty release id")
	}
	s.con.mu.Lock()
	pinned := len(s.con.pinsByRelease[releaseID]) != 0
	s.con.mu.Unlock()
	if pinned {
		return nil
	}
	contentKeys := s.idContentKeysDB(ctx, releaseID)
	s.mu.Lock()
	m := badMark{reason: reason, at: s.now()}
	if prev, ok := s.bad[releaseID]; ok && prev.manual {
		// An automatic mark never downgrades an owner block (persistBad
		// keeps the owner's reason too); it only refreshes the clock.
		m.reason, m.manual = prev.reason, true
	}
	s.bad[releaseID] = m
	s.markBadContentLocked(contentKeys, m)
	s.mu.Unlock()
	if err := s.forgetVerifiedWithContent(ctx, releaseID, contentKeys...); err != nil {
		return err
	}
	if urlKey, nzbHash, contentID := s.usenetKeysForReleaseID(releaseID, contentKeys); urlKey != "" || nzbHash != "" || contentID != "" {
		s.usenetVerdicts.RecordPlaybackFailure(s.now(), urlKey, nzbHash, contentID, reason, false)
	}
	e := s.blockEntryFor(releaseID, reason, false)
	if e.ContentID == "" {
		e.ContentID = preferredContentKey(contentKeys)
	}
	if err := s.persistBad(ctx, e); err != nil {
		return err
	}
	s.emitReleaseBlocklisted(e, BlockAuto)
	return nil
}

func (s *Service) isBad(id string) bool {
	_, ok := s.badReason(id)
	return ok
}

// badMark is one in-memory blocklist mark. Automatic marks expire
// badRetention after they were last marked; owner (manual) blocks never do.
type badMark struct {
	reason string
	at     time.Time // when it was (last) marked
	manual bool
}

func (m badMark) live(now time.Time) bool {
	return m.manual || now.Sub(m.at) < badRetention
}

// badReason reports whether a release is on the live blocklist and why.
func (s *Service) badReason(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	now := s.now()
	s.mu.RLock()
	if m, ok := s.bad[id]; ok && m.live(now) {
		s.mu.RUnlock()
		return m.reason, true
	}
	if m, ok := s.badContent[id]; ok && m.live(now) {
		s.mu.RUnlock()
		return m.reason, true
	}
	s.mu.RUnlock()
	keys := s.idContentKeys(id)
	if len(keys) == 0 {
		return "", false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, k := range keys {
		if m, ok := s.badContent[k]; ok && m.live(now) {
			return m.reason, true
		}
	}
	return "", false
}

// Traces returns the most recent resolution traces, newest first.
func (s *Service) Traces() []Trace {
	s.tracesMu.Lock()
	defer s.tracesMu.Unlock()
	out := make([]Trace, len(s.traces))
	for i, tr := range s.traces {
		out[len(s.traces)-1-i] = tr
	}
	return out
}

func (s *Service) addTrace(tr Trace) {
	s.tracesMu.Lock()
	defer s.tracesMu.Unlock()
	tr.ranked, tr.rankedLead = nil, nil // the in-memory ring keeps no candidates alive
	s.traces = append(s.traces, tr)
	if len(s.traces) > s.maxTraces {
		s.traces = append([]Trace(nil), s.traces[len(s.traces)-s.maxTraces:]...)
	}
}

// ProfileFor exposes SelectProfile against the live config.
func (s *Service) ProfileFor(caps core.ClientCaps, user *core.User) core.QualityProfile {
	return SelectProfile(s.qualityCfg(), caps, user)
}

func searchRequestFor(t *core.Title) core.SearchRequest {
	if t.ManualType != "" && t.Type != core.TypeEpisode {
		req := core.SearchRequest{ItemKey: t.Key, Type: t.Type, Title: t.Title, Year: t.Year, ArrTitleKey: t.Key, AttachedKey: t.Key, AttachedOnly: t.ManualSearch == ""}
		return withManualSearch(req, t.ManualSearch)
	}
	if t.AttachedSource && t.Type == core.TypeMovie {
		return core.SearchRequest{ItemKey: t.Key, Type: t.Type, IDs: t.IDs, Title: t.Title, Year: t.Year, ArrTitleKey: t.Key, AttachedKey: t.Key, Released: t.Released}
	}
	if t.Type == core.TypeEpisode || t.Key.Kind() == core.KindEpisode {
		title := t.ShowTitle
		if title == "" {
			title = t.Title
		}
		showKey := t.EpisodeShowKey()
		if showKey == 0 && t.Key.Kind() == core.KindEpisode {
			showKey = t.Key.Parent().Parent()
		}
		req := core.SearchRequest{ItemKey: t.Key, Type: core.TypeEpisode, ArrTitleKey: showKey, ArrEpisodeTVDB: t.IDs.TVDB, IDs: t.ShowIDs, EpisodeSource: t.EpisodeOrder.Source, EpisodeOrder: t.EpisodeOrder, Title: title, OriginalTitle: t.ShowOriginalTitle, EnglishTitle: t.ShowEnglishTitle, Year: t.ShowYear, Season: t.Season, Episode: t.Episode, EpisodeTitle: t.Title,
			AbsoluteEpisode: t.AbsoluteEpisode, ShowEpisodeCount: t.ShowEpisodeCount, Anime: t.IsAnime(), AlternativeTitles: t.ShowAlternativeTitles, Released: cmp.Or(t.EpisodeAirDate, t.Released)}
		// Some MY5 releases of Surgeons omit "or Death" from the series title (#961).
		if req.Season > 0 && req.Episode > 0 && (req.IDs.TVDB == 437453 || (req.IDs.TVDB == 0 && req.IDs.TMDB == 231082)) {
			req.AlternativeTitles = append([]string{"Surgeons A Matter of Life"}, req.AlternativeTitles...)
		}
		req.Daily = req.CanSearchByAirDate() && releaseparse.HasBroadcastMetadata(t)
		if t.ManualType == "episode" || t.AttachedSource {
			req.AttachedKey = t.Key
		}
		if t.ManualType == "episode" {
			req.AttachedOnly = t.ManualSearch == ""
			return withManualSearch(req, t.ManualSearch)
		}
		return req
	}
	return core.SearchRequest{ItemKey: t.Key, Type: core.TypeMovie, ArrTitleKey: t.Key, IDs: t.IDs, Title: t.Title, OriginalTitle: t.OriginalTitle, EnglishTitle: t.EnglishTitle, Year: t.Year, Anime: t.IsAnime(), AlternativeTitles: t.AlternativeTitles, Released: t.Released}
}

func withManualSearch(req core.SearchRequest, terms string) core.SearchRequest {
	if terms == "" {
		return req
	}
	info := releaseparse.Parse(terms)
	req.ManualQuery, req.Title, req.Year = terms, info.Title, info.Year
	if req.Type == core.TypeEpisode {
		req.Year = releaseparse.EpisodeSeriesYear(terms, info.Year)
		if len(info.Seasons) == 1 && len(info.Episodes) == 1 {
			req.Season, req.Episode = info.Seasons[0], info.Episodes[0]
			req.AbsoluteEpisode = 0
		}
	}
	return req
}

// titleSearchRequest identifies the search shared by playback and detail readers.
func (s *Service) titleSearchRequest(t *core.Title) core.SearchRequest {
	req := searchRequestFor(t)
	req.UsenetOnly = usenetOnlyConfigured(s.resolverCfg())
	return req
}

func (s *Service) searchRequest(ctx context.Context, t *core.Title) core.SearchRequest {
	req := searchRequestFor(t)
	if route, _ := ctx.Value(usenetRoutingKey{}).(*usenetRouting); route != nil {
		req.UsenetOnly = route.only
	}
	if s != nil && s.specialTitles != nil && req.Type == core.TypeEpisode && req.Season == 0 && req.EpisodeSource != core.MetadataTVDB && req.IDs.TMDB > 0 {
		req.SpecialTitles = s.specialTitles(ctx, req.IDs.TMDB)
		if len(req.SpecialTitles) == 0 {
			core.NoteKeepEvidenceGap(ctx)
		}
	}
	if s != nil && s.animeCour != nil && req.EffectiveEpisodeOrder() == (core.EpisodeOrder{Source: core.MetadataTMDB, Kind: core.OrderAired}) && req.Anime && req.Type == core.TypeEpisode && req.Season > 0 && req.Episode > 1 && req.IDs.TMDB > 0 {
		if m, ok, err := s.animeCour.LookupCour(ctx, req); err == nil && ok {
			req.Cour, req.CourEpisode = m.Cour, m.Episode
			req.CourTVDBSeason, req.CourTVDBEpisode = m.TVDBSeason, m.TVDBEpisode
		} else if err != nil {
			core.NoteKeepEvidenceGap(ctx)
		}
	}
	if s != nil {
		req.Daily = req.Daily || s.dailyShows.known(req, s.now)
	}
	return s.withAnimeNames(ctx, req, t)
}

// isAnime reports a title whose releases follow anime conventions
// (absolute episode numbers, fansub groups): TMDB's "anime" keyword, or
// Japanese-language animation.
// absoluteEpisode is the requested episode's number counted from the
// series start: the catalogue's count, or the episode number itself in
// the first season. 0 when unknown.
func absoluteEpisode(sreq core.SearchRequest) int {
	switch {
	case sreq.AbsoluteEpisode > 0:
		return sreq.AbsoluteEpisode
	case sreq.Season == 1:
		return sreq.Episode
	}
	return 0
}

func excludedByRelease(excluded []core.Release, rel core.Release) bool {
	for _, ex := range excluded {
		if core.SameReleaseContent(ex, rel) {
			return true
		}
	}
	return false
}

func flightKey(req core.ResolveRequest, profile core.QualityProfile) string {
	ex := append([]string(nil), req.Exclude...)
	for _, id := range req.SetAsideSlow {
		ex = append(ex, "slow:"+id)
	}
	sort.Strings(ex)
	var exRel []string
	if len(req.ExcludeReleases) > 0 {
		exRel = make([]string, len(req.ExcludeReleases))
		for i, r := range req.ExcludeReleases {
			exRel[i] = r.ReleaseContentKey()
		}
		sort.Strings(exRel)
	}
	capsJSON, _ := json.Marshal(req.Client)
	profileJSON, _ := json.Marshal(profile)
	// Viewers with different audio or subtitle rules can pick different
	// releases from the same search results.
	var audio, subtitles, libs []string
	if req.User != nil {
		audio, subtitles = req.User.AudioLanguages, req.User.SubtitleLanguages
		if !req.User.IsOwner && len(req.User.AllowedLibraries) > 0 {
			libs = make([]string, len(req.User.AllowedLibraries))
			for i, id := range req.User.AllowedLibraries {
				libs[i] = strconv.FormatInt(int64(id), 10)
			}
			sort.Strings(libs)
		}
	}
	return fmt.Sprintf("%d|%s|%s|%s|%s|%s|%s|%t|%s|%s|%t|%s", req.Title.Key, profile.Name, strings.Join(ex, ","), strings.Join(exRel, ","), capsJSON, profileJSON, req.Prefer+"|"+req.PreferVideoCodec+"|"+req.PlayedRelease+"|"+req.PlayedSelector, req.PreferredOnly, strings.Join(audio, ","), strings.Join(subtitles, ","), releasepolicy.PrefersOriginalAudio(profile, req.User), strings.Join(libs, ","))
}

func playbackSearch(ctx context.Context) bool {
	return (core.IndexerPurpose(ctx) == core.IndexerPurposePlayback || core.ExplicitPlay(ctx)) &&
		!core.SpeculativeIndexerWork(ctx) && !core.UnattendedIndexerSearch(ctx)
}

// A remembered miss must not delay an interactive lookup. Cached candidates
// can still be reused when there is no negative verdict.
func (s *Service) searchNeedsRefresh(ctx context.Context, title *core.Title, req core.SearchRequest) bool {
	if known, available := s.Available(ctx, title.Key); known {
		return !available
	}
	if _, unavailable := s.lastUnavailableChecked(ctx, int64(title.Key)); unavailable {
		return true
	}
	results, _ := s.peekSearchCacheFor(req)
	return len(results) == 0
}

func (s *Service) logger() *slog.Logger {
	if s != nil && s.log != nil {
		return s.log
	}
	return slog.Default()
}

// Resolve implements core.Resolver. Concurrent calls for the same
// title+profile share one search via a singleflight.
func (s *Service) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	ctx = withAndroidOpeningHealth(ctx, req)
	if s.beginNZBOpening != nil && core.ExplicitPlay(ctx) && playbackSearch(ctx) &&
		!req.Client.Download && !req.Client.OriginalDownload && req.Client.BroadcastBitrateKbps == 0 &&
		!core.IsBackgroundCheck(ctx) && !core.IsSpeculative(ctx) && !core.DiscNavigation(ctx) {
		ctx = context.WithValue(ctx, nzbOpeningBudgetKey{}, &atomic.Bool{})
	}
	resolved, err := s.resolveRequest(ctx, req)
	if resolved != nil || s.offlineLocalFile == nil || req.Title == nil || ctx.Err() != nil ||
		!core.IsAutoVersionSelector(req.Prefer) ||
		!(errors.Is(err, core.ErrNoSources) || errors.Is(err, core.ErrNoCopyFound) || err == core.ErrNotAvailable) {
		return resolved, err
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	reprobe := playbackSearch(ctx) && !core.PrerollPreparation(ctx) && !core.IsPlaybackProbe(ctx) && !core.IsBackgroundAnalysis(ctx)
	offline, recovered := s.offlineLocalFile(ctx, searchRequestFor(req.Title), reprobe)
	if recovered {
		return s.resolveRequest(ctx, req)
	}
	if offline {
		return nil, core.ErrLocalRootOffline
	}
	return resolved, err
}

func (s *Service) resolveRequest(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	if core.IndexerPurpose(ctx) == core.IndexerPurposeDetail {
		ctx = core.WithCachedIndexerSearch(ctx)
	}
	if req.Prefer == core.MoreVersionsSelector && (core.LocalResponse(ctx) || !playbackSearch(ctx)) {
		return nil, core.ErrForegroundOnly
	}
	if playbackSearch(ctx) {
		// A title's live search may share another Play's requests. Work
		// admitted under an unattended or detail allowance can't lead it.
		ctx = core.WithOwnSourceRequests(ctx)
	}
	ctx = catalog.WithEpisodeTitleReads(ctx)
	if core.IsAutoVersionSelector(req.Prefer) && !req.PreferredOnly && !core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx) {
		ctx = context.WithValue(reqmemo.With(ctx), cacheAutoKey{}, &autoCacheStates{})
	}
	if req.User != nil {
		ctx = core.WithCatalogViewer(ctx, req.User)
	}
	if req.Title == nil {
		return nil, fmt.Errorf("resolver: nil title")
	}
	if s.indexer == nil && s.vault == nil && req.Prefer != core.MoreVersionsSelector {
		return nil, fmt.Errorf("resolver: no indexer configured")
	}
	q := s.qualityCfg()
	inLib := s.membershipFor(ctx, req.Title)
	dec := decideProfile(q, req.Client, req.User, titleTarget(req.Title, inLib))
	req.Client = s.playbackRankingCaps(dec.caps)
	if h := req.RecoveryMaxHeight; h > 0 {
		if dec.profile.MaxHeight == 0 || dec.profile.MaxHeight > h {
			dec.profile.MaxHeight = h
			dec.profile.CeilingSource = "playback stall recovery"
		}
		dec.profile.MinHeight = min(dec.profile.MinHeight, dec.profile.MaxHeight)
	}
	profile := dec.profile
	if core.OnDemandPlayFrom(ctx) == nil && core.OnDemandStreamsAllowed(ctx) {
		ctx = core.WithOnDemandPlay(ctx, &core.OnDemandPlay{})
	}
	req = s.withClientDeliveryBudget(req)
	// Continuations, concrete offers and negotiated decisions are request-specific.
	selection, _ := core.PlaybackSourceDecision(ctx)
	if previous, final := core.ValidationPass(ctx); previous != nil || final || core.PlaybackAudioSearch(ctx) != nil || preparedAutoSource(ctx) != nil || core.PlaybackVersionOffer(ctx, req.Prefer).ID != "" || selection.Decide != nil || selection.DirectPlayCheck != nil {
		return s.resolve(context.WithValue(core.WithFetchTitle(ctx, req.Title), observationTitleKey{}, req.Title), req, profile, q, dec)
	}
	videoOff, _ := s.transcodeSettingsFor(req.Client)
	key := fmt.Sprintf("%s|pin:%s|vc:%s|vt:%t|link:%d", flightKey(req, profile), s.pinFlightKey(req), s.viewerChoiceFlightKey(ctx, req), videoOff, req.ClientDeliveryBudgetKbps)
	if req.Client.NoDeviceFit {
		key += "/no-device-fit"
	}
	if core.HasPlaybackIdentityCheck(ctx) {
		key += "/playback-identity"
	}
	if core.PlexDecision(ctx) {
		key += "/plex-decision"
	}
	if channelAvailabilityCheck(ctx) {
		key += "/channel-availability"
	}
	if core.AutomaticVersion(ctx) {
		key += "/automatic-version"
	}
	if core.KeptBackground(ctx) && core.KeepWork(ctx) {
		key += "/kept-background"
	} else if core.KeepWork(ctx) {
		// A Keep press yields to anyone playing; a Play must never wait
		// behind it by joining its flight, nor hand it Play's priority.
		key += "/keep"
	}
	if core.CachedIndexerSearch(ctx) {
		key += "/cached"
	} else if core.SpeculativeIndexerWork(ctx) {
		// A detail lookup has a different allowance from a Play.
		key += "/detail"
	} else if core.IsPlaybackProbe(ctx) {
		// A play-time metadata probe can share the indexer search with
		// delivery while its release validation runs independently.
		key += "/play-probe"
	}
	playback := playbackSearch(ctx)
	if !core.CachedIndexerSearch(ctx) && core.IsAutoVersionSelector(req.Prefer) && s.MayHaveLocalFile(ctx, req) {
		key += "/local-file-admission"
	}
	if playback && core.IsAutoVersionSelector(req.Prefer) && !req.PreferredOnly && req.User != nil {
		// Scoped track preferences and content access belong to this viewer.
		key += fmt.Sprintf("/viewer:%d", req.User.ID)
	} else if warmKey, ok := recentWarmKey(req); ok {
		key += fmt.Sprintf("/viewer:%d", warmKey.viewer)
	}

	for retry := false; ; retry = true {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.flightMu.Lock()
		f := s.flights[key]
		if f == nil {
			s.bgMu.Lock()
			if s.bgClosed {
				s.bgMu.Unlock()
				s.flightMu.Unlock()
				return nil, context.Canceled
			}
			s.bgWG.Add(1)
			s.bgMu.Unlock()
			// One waiter leaving must not cancel another viewer's resolve.
			// The last waiter and resolver shutdown both cancel the work.
			work, cancel := context.WithCancel(context.WithoutCancel(ctx))
			work, play := core.WithExplicitPlayLatch(work)
			f = &inflight{done: make(chan struct{}), playback: playback, cancel: cancel, play: play}
			s.flights[key] = f
			stop := context.AfterFunc(s.bgCtx, cancel)
			go func() {
				defer s.bgWG.Done()
				defer stop()
				defer cancel()
				f.res, f.err = s.resolve(context.WithValue(core.WithFetchTitle(work, req.Title), observationTitleKey{}, req.Title), req, profile, q, dec)
				s.flightMu.Lock()
				if s.flights[key] == f {
					delete(s.flights, key)
				}
				close(f.done)
				s.flightMu.Unlock()
			}()
		}
		f.waiters++
		if core.ExplicitPlay(ctx) {
			f.play()
		}
		s.flightMu.Unlock()

		select {
		case <-f.done:
			if !retry && playback && !f.playback && !req.PreferredOnly && ctx.Err() == nil &&
				(errors.Is(f.err, core.ErrNotAvailable) || errors.Is(f.err, core.ErrForegroundOnly)) {
				// The passive leader may have returned a local miss before
				// it saw the Play mark. Retry once with Play's own policy.
				continue
			}
			return f.res, f.err
		case <-ctx.Done():
			s.flightMu.Lock()
			f.waiters--
			last := f.waiters == 0
			if last && s.flights[key] == f {
				delete(s.flights, key)
				f.cancel()
			}
			s.flightMu.Unlock()
			if last {
				// The final waiter owns cancellation and waits for resolve
				// to join preparation. With other waiters the work still
				// belongs to them, including any Play that joined it.
				<-f.done
			}
			return nil, ctx.Err()
		}
	}
}

// playbackRankingCaps keeps mobile Auto's delivery limits out of source
// ranking whenever its request can convert the chosen video.
func (s *Service) playbackRankingCaps(caps core.ClientCaps) core.ClientCaps {
	if caps.Protocol != "plex" && mobileAuto(caps) && clientreg.AndroidMobile(caps) {
		if videoOff, _ := s.transcodeSettingsFor(caps); !videoOff {
			if !caps.ExplicitMaxBitrate && !caps.OwnerPlayback.Bitrate && caps.MaxBitrateKbps > 0 {
				caps.MaxBitrateKbps = caps.QualityRuleMaxBitrateKbps
			}
			caps.PreferredSourceHeight = 0
		}
	}
	return caps
}

func (s *Service) resolvePass(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, q config.Quality, dec profileDecision, route *usenetRouting) (resolved *core.Resolution, resolveErr error) {
	ctx = context.WithValue(ctx, requestBookkeepingKey{}, true)
	callerCtx := ctx
	if route != nil && route.qualityFallback != nil && !route.discoveryDeadline.IsZero() {
		// The optional comparison spends only what remains of the first
		// pass's play-start budget, including validation.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(callerCtx, route.discoveryDeadline)
		defer cancel()
	}
	ctx = context.WithValue(ctx, autoVersionResolveKey{}, core.IsAutoVersionSelector(req.Prefer))
	if route != nil {
		ctx = context.WithValue(ctx, usenetRoutingKey{}, route)
	}
	if s.releaseHealth != nil {
		ctx = releasehealth.WithLookupBudget(ctx)
	}
	ctx = withAlternateTVDBLookupBudget(ctx)
	streamOnly := req.Prefer == core.MoreVersionsSelector
	if streamOnly {
		ctx = context.WithValue(ctx, streamingVersionKey{}, true)
	}
	var fp string
	if s.vault != nil {
		fp = ProfileFingerprint(profile, wantedAudio(profile, req.User, s.catalogLanguage()))
		choiceFP := fp
		if req.Prefer != "" && !autoVersion(req.Prefer) {
			choiceFP = ""
		}
		defer func() {
			if resolved != nil && (route == nil || !route.compareQuality) {
				r := resolved.Release
				var payload []byte
				if r.Protocol == core.ProtocolTorrent {
					payload = resolved.NZB
				}
				write := func(ctx context.Context) error {
					if err := s.recordChoice(ctx, r, choiceFP, payload); err != nil {
						return err
					}
					return s.recordLibraryTitle(ctx, req.Title, r, payload)
				}
				if p, err := debrid.DecodePayload(payload); err == nil &&
					debrid.StagePlayVault(callerCtx, p.InfoHash, "choice", func(ctx context.Context) { _ = write(ctx) }) {
					return
				}
				s.persistChoice(callerCtx, write)
			}
		}()
	}
	var selector, slotRelease string
	var slotAutoFulfilled bool
	var failedReleases []string
	var failedPreference string
	var pinFailure *core.PinnedReleaseError
	defer func() {
		if resolved == nil && pinFailure != nil && errors.Is(resolveErr, core.ErrNotAvailable) {
			resolveErr = pinFailure
		}
		if resolved != nil {
			copy := *resolved
			copy.VersionSelector = ""
			if (slotRelease != "" && copy.Release.ID == slotRelease) || (slotAutoFulfilled && selector != "") {
				copy.VersionSelector = selector
			}
			if len(failedReleases) > 0 {
				copy.FailedReleases = failedReleases
			}
			copy.PreferenceFailed = failedPreference
			resolved = &copy
		}
	}()
	ctx = context.WithValue(ctx, speculativeChecksKey{}, new(atomic.Int64))
	started := time.Now()
	// An indexer that was paused or did not answer leaves the search
	// incomplete; nothing found then does not prove the title unavailable.
	ctx, coverage := core.WithSearchCoverage(ctx)
	ctx, queryLog := core.WithSearchLog(ctx)
	// The private copies every search of this resolve saw, so a rescue's
	// cache-hint ask also leaves out those of the primary search.
	ctx, _ = core.WithPrivateHashes(ctx)
	t := req.Title
	if req.Client.Protocol == "vela" && req.PreferredOnly && !core.SpeculativeIndexerWork(ctx) {
		ctx = context.WithValue(ctx, exactVersionCheckKey{}, t.Key)
	}
	exclusions := req.ReleaseExclusions()
	hasFailoverExclude, hasExclude := exclusions.IsFailover(), !exclusions.Empty()
	if hasExclude {
		ctx = context.WithValue(ctx, releaseExclusionsKey{}, exclusions)
	}
	if !hasExclude {
		// This resolve may answer without ranking the whole pool (a feed or
		// library hit, a pin); an older pool's revision must not outlive it.
		s.dropPoolRevision(req.Title.Key)
	}
	warmKey, shareWarmPick := recentWarmKey(req)
	profileIdentity := profile.SelectionIdentity()
	warming := core.IndexerPurpose(ctx) == core.IndexerPurposeWarmup &&
		!core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx)
	profSource, profRuleID, limitRuleIDs := dec.ruleDecision(q)
	// A title with a repeated problem gets its decision trace logged.
	ctx = debuggate.WithScope(ctx, "title:"+t.Key.String())
	trace := Trace{TitleKey: t.Key, ShowKey: t.EpisodeShowKey(), TitleName: consoleTitleName(t), Profile: profile.Name,
		ProfileSource: profSource, ProfileRuleID: profRuleID, LimitRuleIDs: limitRuleIDs,
		preferredRelease: req.Prefer, At: s.now(), Failover: hasFailoverExclude,
		ClientID: req.Client.ClientID, Speculative: warming || core.SpeculativeIndexerWork(ctx) || core.UnattendedIndexerSearch(ctx)}
	if req.User != nil {
		trace.UserID = req.User.ID
	}
	var choiceReason string
	var rememberedVersion bool
	allowScreenEncodeLimit := core.IsAutoVersionSelector(req.Prefer) && !req.Client.Download &&
		req.Client.BroadcastBitrateKbps == 0 && req.PreferVideoCodec == "" && req.Client.PreferredSourceHeight == 0 &&
		dec.effect.choice.source != ProfileFromRule && req.Client.QualityRuleMaxHeight == 0 && req.Client.QualityRuleMaxBitrateKbps == 0
	optimisticPick := false
	requestedPreference, preferredOnly := req.Prefer, req.PreferredOnly
	if core.IsAutoVersionSelector(requestedPreference) &&
		!preferredOnly && !req.Client.Download && req.Client.BroadcastBitrateKbps == 0 && req.RecoveryMaxHeight == 0 &&
		core.IndexerPurpose(ctx) != core.IndexerPurposeDetail && !warming && !core.IsPlaybackProbe(ctx) && !core.KeepWork(ctx) &&
		!core.IsSpeculative(ctx) && !core.SpeculativeIndexerWork(ctx) && !core.UnattendedIndexerSearch(ctx) &&
		!core.IsBackgroundCheck(ctx) && !core.IsBackgroundAnalysis(ctx) && !channelAvailabilityCheck(ctx) && !core.DiscNavigation(ctx) {
		key := s.slotAutoSelectionKey(ctx, req, profile)
		defer func() {
			if resolved != nil && callerCtx.Err() == nil && (route == nil || !route.compareQuality) {
				s.rememberSlotAuto(key, resolved, trace.PinStatus == "used", choiceReason != "")
			}
		}()
	}
	trace.Limits = &TraceLimits{ProfileMinHeight: profile.MinHeight, ProfileMaxHeight: profile.MaxHeight, ProfileConfiguredMaxHeight: traceConfiguredMaxHeight(profile), ClientMaxHeight: req.Client.MaxHeight, ClientPreferredSourceHeight: req.Client.PreferredSourceHeight, ClientMaxBitrateKbps: req.Client.MaxBitrateKbps, AllowHDR: profile.AllowHDR, AllowDolbyVision: profile.AllowDolbyVision}
	if trace.Limits.ProfileConfiguredMaxHeight != nil {
		trace.Limits.ProfileConfiguredMinHeight = &profile.ConfiguredMinHeight
	}
	switch profile.CeilingSource {
	case "quality rule", "mobile device ceiling", "playback stall recovery":
		trace.Limits.SourceLimitReason = profile.CeilingSource
	default:
		if req.Client.Download && profile.CeilingSource != "" {
			trace.Limits.SourceLimitReason = "offline download profile"
		}
	}
	if req.Client.BroadcastBitrateKbps > 0 {
		trace.Limits.BroadcastBitrateKbps = req.Client.BroadcastBitrateKbps
		trace.Limits.BroadcastSourceMaxHeight = releasepolicy.ChannelSourceMaxHeight
	}
	if debuggate.Enabled(ctx, s.logger()) {
		s.logger().Debug("resolver: resolve start",
			"title_key", t.Key,
			"speculative", trace.Speculative,
			"failover", hasFailoverExclude,
			"excluded_ids", len(req.Exclude),
			"set_aside_slow_ids", len(req.SetAsideSlow),
			"excluded_content", len(req.ExcludeReleases),
			"has_preference", req.Prefer != "",
			"preferred_only", req.PreferredOnly,
		)
	}
	defer func() {
		if route != nil {
			if route.only {
				trace.Routing = "Always Usenet"
			} else {
				trace.Routing = "Usenet first"
			}
			if route.fallback {
				if held := route.qualityFallback; held != nil {
					if callerCtx.Err() != nil {
						if resolved != nil {
							resolved.StagedHealth.Cancel()
						}
						held.StagedHealth.Cancel()
						resolved, resolveErr = nil, callerCtx.Err()
					} else if ctx.Err() != nil || resolveErr != nil || resolved == nil || resolved.ValidationFallback ||
						resolved.Release.Info.ResolutionTier() < profile.MinHeight {
						if resolved != nil {
							resolved.StagedHealth.Cancel()
						}
						resolved, resolveErr = held, nil
						optimisticPick = route.firstOptimistic
						selector, slotRelease = held.VersionSelector, held.Release.ID
						trace.Winner, trace.Err = held.Release.ID, ""
						trace.Unverified, trace.Downgrade = route.first.Unverified, route.first.Downgrade
						trace.PlaybackReason = route.first.PlaybackReason
					} else {
						held.StagedHealth.Cancel()
					}
				}
				trace.Candidates = append(route.first.Candidates, trace.Candidates...)
				trace.Discovery = append(route.first.Discovery, trace.Discovery...)
				trace.SearchDuration += route.first.SearchDuration
				trace.TotalDuration += route.first.TotalDuration
			}
		}
		if resolved != nil && (req.Client.Protocol == "vela" || failedPreference != "") {
			copy := *resolved
			if choiceReason == "" && core.IsExplicitVersionSlotSelector(selector) && slotRelease == resolved.Release.ID {
				choiceReason = "the version you picked"
			}
			copy.SelectionDetail = sourceSelectionDetail(&trace, req, resolved, choiceReason)
			copy.Release.RememberedVersion = rememberedVersion
			if !preferredOnly && choiceReason == "" && copy.AutoSelectionReason == "" &&
				trace.Pinned != copy.Release.ID && selectedBelow4K(&trace, copy.Release, requestedPreference) {
				copy.AutoSelectionReason = core.AutoSourceBelow4K
			}
			resolved = &copy
		}
		trace.TotalDuration += time.Since(started)
		trace.Queries, trace.QueriesDropped = queryLog.Queries()
		if route != nil && route.fallback {
			trace.Queries = append(route.first.Queries, trace.Queries...)
			trace.QueriesDropped += route.first.QueriesDropped
		}
		if resolved == nil && route.retry(ctx, resolveErr) {
			route.first = trace
			route.failedPreference = failedPreference
			route.pinStatus = trace.PinStatus
			return
		}
		if resolved != nil {
			copy := *resolved
			copy.ProfileIdentity = profileIdentity
			copy.AllowScreenEncodeLimit = allowScreenEncodeLimit && choiceReason == "" && trace.Pinned != copy.Release.ID
			resolved = &copy
			failedReleases = rejectedAttemptedReleaseIDs(&trace, resolved.Release.ID)
			// Use the original selector: a configured Auto slot can already
			// have been rewritten to a concrete release by this point.
			if resolveErr == nil && core.IsAutoVersionSelector(requestedPreference) && (!preferredOnly || requestedPreference != "") &&
				choiceReason == "" && !rememberedVersion && trace.Pinned != resolved.Release.ID &&
				!req.Client.Download && req.Client.BroadcastBitrateKbps == 0 && !core.DiscNavigation(ctx) &&
				!channelAvailabilityCheck(ctx) && route.canCompareQuality(ctx, resolved, profile) {
				route.compareQuality, route.first, route.firstOptimistic = true, trace, optimisticPick
				route.failedPreference, route.pinStatus = failedPreference, trace.PinStatus
				return
			}
			// A Plex playQueue probe and its decision request are separate
			// foreground resolves. Preserve the verified first pick across that
			// short handoff just as we do for a speculative warm-up; the reuse
			// path re-ranks it under the current owner/client rules before use.
			if shareWarmPick && callerCtx.Err() == nil && (warming || playbackSearch(ctx)) {
				s.rememberWarmPick(warmKey, resolved, trace.Unverified, optimisticPick)
			}
		}
		if !core.IsSpeculative(ctx) && !channelAvailabilityCheck(ctx) {
			s.logPlayDecision(ctx, &trace)
		}
		trace.Ceiling = s.explainCeiling(&trace, profile, req)
		noteChooser(&trace, req)
		if trace.Ceiling != "" && debuggate.Enabled(ctx, s.logger()) {
			s.logger().Debug("resolver: below 4K", "title_key", trace.TitleKey)
		}
		s.logResolveEnd(ctx, &trace, resolved, resolveErr)
		trace.Outcome = resolveAttemptOutcome("resolve", t, trace, resolveErr)
		recordCandidateOutcomes(&trace)
		retained := trace
		if resolved == nil && !core.SourceRetryAt(resolveErr).IsZero() {
			retained = compactTrace(trace)
			retained.Candidates = slices.Clone(retained.Candidates)
			for i := range retained.Candidates {
				retained.Candidates[i].err = nil
			}
		}
		s.addTrace(retained)
		// Background searches keep one row per title (search_history.go).
		s.queueResolveHistory(ctx, trace, nil)
		s.emitResolveOutcome(req, profile, trace, resolved, resolveErr)
	}()

	exclude := make(map[string]bool, len(req.Exclude))
	for _, id := range req.Exclude {
		exclude[id] = true
	}
	if route != nil && route.fallback && route.failedPreference != "" {
		exclude[route.failedPreference] = true
		failedPreference = route.failedPreference
	}
	skipIDs := exclude
	if len(req.SetAsideSlow) > 0 {
		skipIDs = make(map[string]bool, len(exclude)+len(req.SetAsideSlow))
		for id := range exclude {
			skipIDs[id] = true
		}
		for _, id := range req.SetAsideSlow {
			skipIDs[id] = true
		}
	}

	// A preferred pin leads Auto unless it already failed. A strict pin
	// retains its existing precedence relative to saved viewer choices.
	pin, pinNote := s.pinForResolve(req)
	if pin != nil && !route.allowsExplicit(pin.Release) {
		pin, pinNote = nil, ""
	}
	if pin == nil && pinNote == pinSkippedByRoutingNote {
		s.notePinSkippedByRouting(ctx, req, pinNote)
	}
	if route != nil && route.fallback && route.pinStatus != "" && pinNote == "" {
		pinNote = route.pinStatus
	}
	if pin != nil {
		core.NotePrivate(ctx, []core.Release{pin.Release}) // a stored pin's privacy counts after a restart
	}
	allowScreenEncodeLimit = allowScreenEncodeLimit && (pin == nil || pin.Fallback)
	trace.PinStatus = pinNote
	if pin != nil && pin.Fallback && (exclude[pin.Release.ID] || exclusions.MatchesContent(pin.Release)) {
		// This playback already tried the preference; do not record a
		// second outcome for it.
		trace.PinStatus = "skipped: preferred release already tried"
		failedPreference = pin.Release.ID
		pin = nil
	}
	pinID := ""
	resolveOwnerPin := func() (*core.Resolution, error) {
		pinID = pin.Release.ID
		trace.Pinned = pinID
		// A stored pin already has the complete source. Do not search, rescue,
		// race other releases or return alternates for automatic failover.
		var pinRelease core.Release
		reason := releasepolicy.MoviePublicationFor(t, s.now()).Reject(pin.Release)
		if reason == "" {
			sreq := s.numberedRequest(ctx, s.searchRequest(ctx, t), true)
			sreq = s.withBroadcastEpisodes(ctx, sreq, []core.Release{pin.Release})
			_, reason = releaseparse.BroadcastMatch(pin.Release, sreq)
			if reason == "" {
				pinRelease = pinPlaybackTarget(pin.Release, sreq)
			}
		}
		if reason != "" {
			trace.PinStatus = "rejected: " + reason
			s.notePinForClient(ctx, t.Key, pinID, PinRejected, reason, clientDisplayName(req.Client))
			failure := &core.PinnedReleaseError{Release: logredact.String(cmp.Or(pin.Release.Name, pinID)), Reason: reason, Cause: core.ErrReleaseIdentity}
			trace.Err = failure.Error()
			return nil, failure
		}
		trace.Candidates = append(trace.Candidates, pinCandidateTrace(pinRelease))
		cands := []candidate{{rel: pinRelease, trace: len(trace.Candidates) - 1, langOK: true}}
		if autoVersion(req.Prefer) {
			selector, slotRelease = req.Prefer, pinID
		}
		req.Prefer, req.PreferredOnly = pinID, true
		pinCtx := ctx
		if route != nil && !route.only {
			pinCtx = context.WithValue(ctx, usenetRoutingKey{}, (*usenetRouting)(nil))
		}
		out, err := s.resolvePreferred(pinCtx, req, pin, cands, &trace, 1)
		if err != nil || out.resolution == nil {
			if ctx.Err() != nil || errors.Is(err, core.ErrForegroundOnly) || errors.Is(err, core.ErrPreparing) {
				return nil, err
			}
			reason := candidateReason(&trace, pinID)
			if err != nil && !errors.Is(err, core.ErrNotAvailable) {
				reason = candidateErrorReason(err)
			}
			switch reason {
			case core.ErrNotAvailable.Error():
				reason = "could not fetch the release file"
			case "health: unhealthy":
				reason = "the provider could not read the file"
			}
			failure := &core.PinnedReleaseError{Release: logredact.String(cmp.Or(pin.Release.Name, pinID)), Reason: logredact.Source(reason), Cause: err}
			trace.Err = failure.Error()
			return nil, failure
		}
		return out.resolution, nil
	}
	// preferOwnerPin tries a preferred release exactly as resolveOwnerPin
	// tries a strict one. done reports an answer: the preference played,
	// the request was cancelled, or a warm-up stopped at a source only a
	// Play may open. Otherwise the outcome is on the pin and the request
	// continues, unchanged, as ordinary Auto that skips the preference.
	preferOwnerPin := func() (res *core.Resolution, err error, done bool) {
		origReq, origSelector, origSlot := req, selector, slotRelease
		res, err = resolveOwnerPin()
		if err == nil || ctx.Err() != nil || errors.Is(err, core.ErrForegroundOnly) {
			return res, err, true
		}
		errors.As(err, &pinFailure)
		id := pin.Release.ID
		reason := candidateReason(&trace, id)
		if trace.PinStatus != "" {
			reason = trace.PinStatus
		}
		req, selector, slotRelease = origReq, origSelector, origSlot
		trace.Err, trace.Pinned = "", ""
		trace.PinStatus = "fell back: " + reason
		failedPreference = id
		pin, pinID = nil, ""
		ctx = context.WithValue(ctx, skipPreferenceKey{}, id)
		return nil, nil, false
	}
	// The owner's pin leads Auto, including preferred pins before local files.
	// Saved viewer choices remain fallbacks.
	if pin != nil && !pin.Fallback {
		return resolveOwnerPin()
	}
	if pin != nil {
		if res, err, done := preferOwnerPin(); done {
			return res, err
		}
	}
	if failedPreference != "" {
		exclude[failedPreference] = true
		skipIDs[failedPreference] = true
	}
	if autoFastStart(ctx, req, &trace, savedChoices{pin: pin != nil,
		title: func() bool { return s.viewerTitleChoiceForResolve(ctx, req, skipIDs) != nil },
		show:  func() bool { return s.viewerShowChoiceForResolve(req) != nil }}) && knownCopyOnly(ctx, req, profile) {
		search := s.cachedSearchRequest(t)
		readLocalFiles := func(ctx context.Context) []core.Release {
			if !s.mayHaveLocalFileFor(ctx, search) {
				return nil
			}
			return s.localFilesFor(ctx, search)
		}
		if res := s.resolveCachedCopyFit(ctx, req, search, profile, readLocalFiles, &trace); res != nil {
			if req.Prefer != "" {
				selector, slotRelease = req.Prefer, res.Release.ID
			}
			return res, nil
		}
	}
	sreq := s.explicitNumberedRequest(ctx, s.searchRequest(ctx, t))
	mayHaveLocal := !streamOnly && s.mayHaveLocalFileFor(ctx, sreq)
	needArr := !req.PreferredOnly || req.Prefer == "" || strings.HasPrefix(req.Prefer, "arr:") || strings.HasPrefix(req.Prefer, "local:") || strings.HasPrefix(req.Prefer, core.VersionSelectorPrefix)
	var localFiles []core.Release
	if needArr && mayHaveLocal {
		localFiles = s.localFilesFor(ctx, sreq)
	}

	preferLocal := core.IsAutoVersionSelector(req.Prefer)
	waitForLocal := false
	if preferLocal && mayHaveLocal && localFirstPreparation(ctx) && !req.PreferredOnly && !core.DiscNavigation(ctx) &&
		!channelAvailabilityCheck(ctx) && (route == nil || !route.fallback) {
		res, complete, failedLocal := s.resolveLocalFileFirst(ctx, req, sreq, profile, localFiles, &trace)
		waitForLocal = !complete
		if res != nil {
			if req.Prefer != "" {
				selector, slotRelease = req.Prefer, res.Release.ID
			}
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if len(failedLocal) > 0 {
			req.Exclude = slices.Clone(req.Exclude)
			for _, id := range failedLocal {
				if !exclude[id] {
					exclude[id] = true
					skipIDs[id] = true
					req.Exclude = append(req.Exclude, id)
				}
			}
			localFiles = slices.DeleteFunc(localFiles, func(rel core.Release) bool {
				return skipIDs[rel.ID] || exclusions.MatchesContent(rel)
			})
		}
	}

	effectiveThreeD := releaseparse.EffectiveThreeDMode(profile.ThreeDMode, req.Client)
	titleVC := s.viewerTitleChoiceForResolve(ctx, req, skipIDs)
	if titleVC != nil && (streamOnly || !route.allowsExplicit(titleVC.Release) || effectiveThreeD == core.ThreeDRequire ||
		exclusions.MatchesContent(titleVC.Release)) {
		titleVC = nil
	}
	if titleVC != nil && effectiveThreeD == core.ThreeDOff {
		sreq := s.numberedRequest(ctx, s.searchRequest(ctx, t), true)
		if s.rememberedChoiceRejectReason(titleVC.Release, s.withBroadcastEpisodes(ctx, sreq, []core.Release{titleVC.Release}), exclude) == "" {
			vResults := withRelease(nil, titleVC.Release)
			vReq := req
			vReq.Prefer, vReq.PreferredOnly = titleVC.Release.ID, true
			vCtx := ctx
			if route != nil && !route.only {
				vCtx = context.WithValue(ctx, usenetRoutingKey{}, (*usenetRouting)(nil))
			}
			// Keep the Auto profile and its eligibility checks. Vela's
			// playback decisions already clear the SDR viewport for this
			// release, so skip only the soft Auto copy ranking here.
			env := rankEnv{skipAutoCopyPreference: req.Client.Protocol == "vela"}
			if cands, _, rankErr := s.rankCandidatesWith(vCtx, req, sreq, profile, vResults, &trace, "", env); rankErr == nil && len(cands) > 0 {
				if out, vErr := s.resolvePreferred(vCtx, vReq, nil, cands, &trace, 1); vErr == nil && out.resolution != nil {
					if out.optimistic {
						optimisticPick = true
					}
					if autoVersion(req.Prefer) {
						selector, slotRelease = req.Prefer, titleVC.Release.ID
					}
					choiceReason = "your saved version choice"
					rememberedVersion = true
					return out.resolution, nil
				}
			}
		}
	}

	showVC := s.viewerShowChoiceForResolve(req)
	if streamOnly || effectiveThreeD == core.ThreeDRequire {
		showVC = nil
	}
	// A saved series version taller than the height this client now declares
	// (a cap it set after that pick) yields to the declared height; a series
	// row only ever records an uncapped pick.
	if showVC != nil && req.Client.PreferredSourceHeight >= 720 && showVC.Profile.Height > req.Client.PreferredSourceHeight {
		showVC = nil
	}

	ctx, inconclusive := withUnverifiedPool(ctx)
	if preferredOnly && !core.IsAutoVersionSelector(requestedPreference) && !core.AutomaticVersion(ctx) && !core.SpeculativeIndexerWork(ctx) {
		ctx = context.WithValue(ctx, manualHealthFallbackKey{}, true)
	}
	defer func() {
		if resolved != nil {
			if payloads := inconclusive.verifiedAlternates(resolved.Alternates); len(payloads) > 0 {
				copy := *resolved
				copy.VerifiedAlternates = payloads
				resolved = &copy
			}
		}
		if errors.Is(resolveErr, errHealthBudget) && ctx.Err() == nil {
			resolveErr = inconclusive.continuation(resolveErr, &trace)
		}
	}()
	forgotten := false
	if s.vault != nil {
		key := searchCacheKey(searchRequestFor(t))
		s.mu.Lock()
		if s.searchCache[key].forgotten {
			forgotten = true
			delete(s.searchCache, key)
		}
		s.mu.Unlock()
	}
	prepared := preparedAutoSource(ctx)
	var playPick recentWarmPick
	if playbackSearch(ctx) {
		if key, ok := playPickKey(req); ok {
			playPick = s.peekWarmPick(key)
		}
	}
	// Preserve a verified play's exact payload as ranking input even when
	// its profile has changed or another release now ranks ahead of it.
	if prepared == nil && len(playPick.nzb) > 0 && rememberedVersionEligible(req.Client.Protocol, playPick.release) &&
		(playPick.verified && playPick.profile != profileIdentity ||
			playPick.optimistic && s.recentlyVerifiedKeys(ctx, s.allVerificationKeys(playPick.release))) {
		prepared = &core.Resolution{Title: t.Key, Release: playPick.release, NZB: playPick.nzb,
			HealthVerified: true, ProfileIdentity: playPick.profile, ResolvedAt: playPick.resolvedAt}
		ctx = context.WithValue(ctx, preparedAutoKey{}, prepared)
	}
	var preparedAlternates []core.Release
	if prepared != nil && !route.allows(prepared.Release) {
		preparedAlternates = routedReleases(ctx, prepared.Alternates)
		ctx = context.WithValue(ctx, preparedAutoKey{}, (*core.Resolution)(nil))
		prepared = nil
	}
	if prepared != nil {
		core.NotePrivate(ctx, []core.Release{prepared.Release})
		core.NotePrivate(ctx, prepared.Alternates)
		defer func() {
			if resolved != nil && resolved.HealthVerified && preparedMatchesRelease(prepared, resolved.Release) &&
				bytes.Equal(resolved.NZB, prepared.NZB) && slices.ContainsFunc(trace.Candidates, func(c CandidateTrace) bool {
				return c.ReleaseID == resolved.Release.ID && c.reusedVerified
			}) {
				trace.PlaybackReason = verifiedReuseReason
				copy := *resolved
				copy.SelectionDetail = verifiedReuseReason
				resolved = &copy
			}
		}()
	}
	kept, keptFailed := s.resolveKept(ctx, req, sreq, profile, keptRequest{warming: warming, excluded: hasExclude, forgotten: forgotten,
		routed: route != nil, playing: prepared != nil || len(playPick.nzb) > 0, local: len(localFiles) > 0 || waitForLocal,
		showFits: s.showChoiceFits(ctx, showVC), saved: savedChoices{pin: pin != nil, title: func() bool { return titleVC != nil }}}, &trace)
	if kept != nil {
		if req.Prefer != "" {
			selector, slotRelease = req.Prefer, kept.Release.ID
		}
		return kept, nil
	}
	if keptFailed != nil {
		ctx = withKeptExcluded(ctx, *keptFailed)
	}
	hdrAuto := req.Client.Protocol == "vela" && deviceHDRSourcePreference(req.Client, profile) && core.IsAutoVersionSelector(req.Prefer)
	finishLibrary := core.SourceSelectionStage(ctx, "library_sources")
	library, hit, retry, libErr := s.libraryCandidates(ctx, req, sreq, profile, fp, &trace, forgotten || hdrAuto || prepared != nil || preferLocal && (playbackSearch(ctx) || len(localFiles) > 0))
	finishLibrary()
	library = append(library, localFiles...)
	if libErr != nil {
		trace.Err = libErr.Error()
		return nil, libErr
	}
	if hit != nil && (showVC == nil || s.profileMatchesRelease(ctx, showVC.Profile, hit.Release)) {
		rememberedVersion = showVC != nil
		return hit, nil
	}
	if core.ExplicitPlay(ctx) && playbackSearch(ctx) && core.IsAutoVersionSelector(req.Prefer) && !req.PreferredOnly &&
		pin == nil && titleVC == nil && showVC == nil && !req.Client.Download && !req.Client.OriginalDownload &&
		req.Client.BroadcastBitrateKbps == 0 && !core.IsSpeculative(ctx) && !core.IsBackgroundCheck(ctx) && !core.DiscNavigation(ctx) {
		checks := &autoPlayChecks{slots: make(chan struct{}, coldPlayCheckWidth(s.resolverCfg().HealthRace))}
		ctx = context.WithValue(ctx, autoPlayChecksKey{}, checks)
		defer func() {
			var winner *core.StagedHealth
			if resolved != nil {
				winner = resolved.StagedHealth
			}
			checks.cancelLosingStages(winner)
		}()
	}
	recheckingProbe, _ := ctx.Value(playProbeRecheckKey{}).(bool)
	early := newSearchPreparation(ctx, s, req, sreq, profile, pinID, waitForLocal)
	profileChanged := prepared != nil && prepared.ProfileIdentity != "" && prepared.ProfileIdentity != profileIdentity
	if profileChanged {
		// Re-rank a fresh slate for the new profile, giving the fleet the
		// startup budget to produce a better match.
		early.refreshingProfile = playbackSearch(ctx) && core.IsAutoVersionSelector(req.Prefer) && !req.PreferredOnly
		early.disabled = early.disabled || !early.refreshingProfile
	}
	early.shareSearch = !profileChanged && !retry && !forgotten && !hasExclude && !req.PreferredOnly &&
		playbackSearch(ctx) && core.IsAutoVersionSelector(req.Prefer) && !core.DiscNavigation(ctx) &&
		!core.PlaybackAudioSearch(ctx).PrefersVerifiedAudio() && !core.PlaybackAudioSearch(ctx).Exhausted()
	defer early.close()
	ctx = context.WithValue(ctx, searchPreparationKey{}, early)
	var discovered []core.Release
	searchFeed := !retry && !forgotten && s.discovered != nil && pin == nil && showVC == nil && req.Prefer == "" && !hasExclude
	if searchFeed {
		discovered = filterOutPlaceholders(s.discovered(ctx, t))
		core.NotePrivate(ctx, discovered)
		if len(discovered) > 0 {
			trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: "feed", Count: len(discovered)})
		}
	}

	if !profileChanged && !retry && !forgotten && (!hasExclude || prepared != nil) && !early.disabled && !waitForLocal &&
		autoFastStart(ctx, req, &trace, savedChoices{pin: pin != nil, title: func() bool { return titleVC != nil }, show: func() bool { return showVC != nil }}) {
		if res := s.resolveReadyAuto(ctx, req, sreq, profile, prepared, library, discovered, &trace); res != nil {
			if req.Prefer != "" {
				selector, slotRelease = req.Prefer, res.Release.ID
			}
			if !recheckingProbe {
				s.startSearchRefill(t, sreq, core.IndexerPurposePlayback)
			}
			return res, nil
		}
	}

	if !retry && !forgotten && pin == nil && showVC == nil && titleVC == nil && !waitForLocal &&
		playbackSearch(ctx) && preferLocal && !req.PreferredOnly &&
		!req.Client.Download && req.Client.BroadcastBitrateKbps == 0 && !core.DiscNavigation(ctx) && !channelAvailabilityCheck(ctx) {
		if res := s.reuseVerifiedPlay(ctx, req, sreq, profile, prepared, playPick, library, discovered, &trace); res != nil {
			optimisticPick = playPick.optimistic
			if req.Prefer != "" {
				selector, slotRelease = req.Prefer, res.Release.ID
			}
			return res, nil
		}
	}

	if len(discovered) > 0 && !profileChanged {
		early.arrived(discovered)
		early.startFeed()
		// A locally verified feed answer can avoid a search. A slow feed
		// gets only 100ms head start, then keeps checking alongside search.
		if !playbackSearch(ctx) && !hdrAuto && len(library) == 0 && len(discovered) > 0 && !early.disabled && !early.deferValidation {
			deadline := time.NewTimer(100 * time.Millisecond)
			tick := time.NewTicker(5 * time.Millisecond)
		feedWait:
			for {
				if ready := early.readyResultsAfter(0); len(ready) > 0 {
					candidates, _, rankErr := s.rankCandidatesLocal(ctx, req, sreq, profile, ready, &trace, "", false)
					if rankErr == nil && len(candidates) > 0 && !candidates[0].fallback && !candidates[0].belowScore && candidates[0].videoPenalty == 0 && candidates[0].audio != audioConverts {
						early.attach(candidates)
						candidates = groupRepostCandidates(candidates)
						idx, payload, checkErr := s.validateCandidates(ctx, candidates, &trace, 0)
						if checkErr == nil && idx >= 0 {
							deadline.Stop()
							tick.Stop()
							trace.Winner = candidates[idx].rel.ID
							s.setAvailability(ctx, int64(t.Key), true, s.searchTTL())
							return s.resolution(t.Key, candidates, idx, payload, &trace), nil
						}
					}
					break feedWait
				}
				select {
				case <-deadline.C:
					break feedWait
				case <-ctx.Done():
					deadline.Stop()
					tick.Stop()
					return nil, ctx.Err()
				case <-tick.C:
				}
			}
			deadline.Stop()
			tick.Stop()
		}
	}

	// Nothing to search at all (no enabled indexer, or debrid as the only
	// source without a torrent indexer) is a setup problem: say so instead
	// of "not available", and record nothing about the title.
	offer := core.PlaybackVersionOffer(ctx, req.Prefer)
	if prepared == nil && sreq.AttachedKey == 0 && pin == nil && offer.ID == "" && len(discovered) == 0 && len(library) == 0 {
		if err := s.missingSources(); err != nil {
			trace.Err = err.Error()
			return nil, err
		}
	}

	// Passive fast path: cached unavailable answer, unless this is a failover
	// request that already knows about specific releases, the viewer
	// picked a specific version, or the owner pinned a release.
	forceFresh := retry || forgotten
	pickedSlot := core.IsExplicitVersionSlotSelector(req.Prefer)
	offerFailed := pickedSlot && req.PreferredOnly && hasExclude && offer.ID != ""
	if route != nil && route.fallback {
		// Reuse the search completed by the Usenet pass, if available.
		forceFresh = false
	} else if playbackSearch(ctx) && (!req.PreferredOnly || pickedSlot) {
		followingSearch := hasExclude && core.IsAutoVersionSelector(req.Prefer) && s.activeLiveSearch(searchCacheKey(sreq)) != nil
		// A version the viewer picked from a list names its file (the
		// offer). Once that file failed, only an equivalent copy may stand
		// in, and the known results were already checked for one. A fresh
		// fan-out waits for the slowest indexer and hid the answer for the
		// whole start budget (18 s on the lab) before failing anyway; the
		// viewer gets the plain "can't play right now" answer at once.
		forceFresh = forceFresh || (!followingSearch && !offerFailed && s.searchNeedsRefresh(ctx, t, sreq))
	} else if !forceFresh && !hasExclude && req.Prefer == "" && pin == nil && len(discovered) == 0 && len(library) == 0 && !s.hasRuntimeReprobe(ctx, t.Key) {
		if e, ok := s.getAvailability(ctx, int64(t.Key)); ok && !e.available {
			// With cached-only off, a remembered unavailable answer older
			// than unavailableRecheck may predate a download that has since
			// become ready: skip the fast path and fall through to a fresh
			// search. With cached-only on, the long cooloff stands.
			if s.cachedOnly() || s.now().Sub(e.checked) <= unavailableRecheck {
				if route != nil {
					route.cooloff = true
				}
				trace.Err = "cached unavailable (cooloff)"
				return nil, fmt.Errorf("%q: %w", t.Title, core.ErrNotAvailable)
			}
			// The ordinary search cache may still hold a long-lived
			// non-empty result whose releases were all rejected; serving
			// it would never re-ask the indexer. Bypass it too.
			forceFresh = true
		} else if !s.cachedOnly() {
			// The entry may already have expired under its own short TTL
			// (health-failed or fresh-release writes) while the search
			// cache still holds its rejected results. Peek at the last
			// unavailable check instead: within the window the remembered
			// answer still serves (without refreshing its checked time),
			// past it this Resolve rechecks with a fresh search.
			if checked, ok := s.lastUnavailableChecked(ctx, int64(t.Key)); ok {
				if s.now().Sub(checked) <= unavailableRecheck {
					if route != nil {
						route.cooloff = true
					}
					trace.Err = "cached unavailable (cooloff)"
					return nil, fmt.Errorf("%q: %w", t.Title, core.ErrNotAvailable)
				}
				forceFresh = true
			}
		}
	}

	var previousResults []core.Release
	if hdrAuto && !recheckingProbe {
		previous, refresh := s.preparedHDRRefresh(ctx, req, sreq, profile, prepared)
		forceFresh = forceFresh || refresh
		previousResults = previous
	}
	searchStart := time.Now()
	sreq.Fresh = forceFresh
	var results []core.Release
	var cached bool
	var searchErr error
	// Disc admission already resolved a concrete, title-scoped offer. Reuse
	// that release as ranking input instead of waiting for the fleet again.
	exactChoice := core.PlaybackVersionOfferDetails(ctx, req.Prefer)
	if req.PreferredOnly && exactChoice.ExactChoice {
		if core.DiscNavigation(ctx) {
			// A different result with the same content ID must not replace
			// the concrete backup attached to this disc handle.
			results = []core.Release{exactChoice.Release}
		} else {
			results, _ = s.peekSearchCacheFor(sreq)
			results = withRelease(results, exactChoice.Release)
		}
		cached = true
	} else if core.DiscNavigation(ctx) && req.PreferredOnly && req.Prefer != "" {
		if rel, key, ok := s.LookupReleaseMeta(req.Prefer); ok && key == t.Key && releaseparse.DiscBackupFormat(rel.Name) != "" {
			results = []core.Release{rel}
			cached = true
		}
	}
	searchCtx := ctx
	if pickedSlot || (!req.PreferredOnly && !hasExclude && exactChoice.Release.ID == "") {
		searchCtx = withSeasonSplit(searchCtx, wantedAudio(profile, req.User, s.catalogLanguage()), t)
	}
	// forceFresh=false still allows a cache miss or incomplete answer to
	// start a live search. After a listed Plex copy failed to open, check
	// known equivalents without leaving the player waiting on discovery.
	knownPlexCopies := req.Client.Protocol == "plex" && offerFailed && exactChoice.SameTier &&
		exclusions.ID(offer.ID) == core.ReleaseAlreadyTried
	if knownPlexCopies {
		searchCtx = core.WithCachedIndexerSearch(searchCtx)
	}
	cachedIncomplete := false
	reusedTitlePage := false
	var handoff *usenetSearchHandoff
	var newlyArrived []core.Release
	if !cached && route != nil && route.fallback && route.search != nil {
		handoff = route.search
		sreq = handoff.request
		results = slices.Clone(handoff.results)
		early.live, early.first = handoff.live, handoff.first
		if early.live != nil {
			newlyArrived = early.nextResults(ctx, results, false)
			results = append(results, newlyArrived...)
			early.partial.Store(true)
		}
		core.NotePrivateHashes(ctx, handoff.private)
		if until, gap := handoff.coverage.GapOnly(); gap {
			core.NoteSearchGap(ctx, until)
		} else if handoff.coverage.Incomplete() {
			core.NoteSearchIncomplete(ctx)
		}
	} else if !cached {
		searchCtx, hitCoverage := core.WithSearchCoverage(searchCtx)
		if profileChanged {
			if entry, ok := s.searchEntryFor(sreq); !ok || entry.incomplete {
				forceFresh = true
			}
		}
		if retry || forgotten {
			// Answers another search fetched are not what this one is for.
			searchCtx = core.WithOwnSourceRequests(searchCtx)
		}
		if recheckingProbe {
			searchCtx = core.WithCachedIndexerSearch(searchCtx)
		}
		if recheckingProbe || knownPlexCopies {
			forceFresh = false
			sreq.Fresh = false
		}
		finishSearch := core.SourceSelectionStage(ctx, "indexer_search")
		if entry, ok := s.titlePageSearchAnswer(sreq); ok && !forceFresh && playbackSearch(ctx) {
			sreq = withSearchEnrichment(sreq, entry.req)
			sreq.Daily = entry.req.Daily
			results, cached, reusedTitlePage = slices.Clone(entry.results), true, true
			core.NotePrivateHashes(searchCtx, entry.private)
			if !entry.gapUntil.IsZero() {
				core.NoteSearchGap(searchCtx, entry.gapUntil)
			}
		} else {
			results, cached, searchErr = s.searchWithNumbering(searchCtx, &sreq, forceFresh)
		}
		finishSearch()
		_, gapOnly := hitCoverage.GapOnly()
		cachedIncomplete = cached && hitCoverage.Incomplete() && !gapOnly
	}
	if os.Getenv("ETHER_TRACE_PLAYBACK") != "" {
		s.log.Info("playback trace: resolver.searchCached",
			"key", t.Key,
			"title", t.Title,
			"cached", cached,
			"results", len(results),
			"search_ms", time.Since(searchStart).Milliseconds(),
			"outcome", logredact.ErrorKind(searchErr),
		)
	}
	path := "live-complete"
	if cached {
		path = "cache"
	} else if handoff != nil {
		path = "reused-search"
	} else if early.partial.Load() {
		path = "live-early"
	}
	if searchErr == nil {
		trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: path, Count: len(results)})
	}
	trace.SearchDuration = time.Since(searchStart)
	if debuggate.Enabled(ctx, s.logger()) {
		s.logger().Debug("resolver: search completed",
			"title_key", t.Key,
			"path", path,
			"results", len(results),
			"duration_ms", trace.SearchDuration.Milliseconds(),
			"outcome", logredact.ErrorKind(searchErr),
		)
	}
	if searchErr != nil {
		core.NoteSearchIncomplete(ctx) // the search did not finish
		if prepared == nil && pin == nil && titleVC == nil && offer.ID == "" && len(discovered) == 0 && len(library) == 0 {
			trace.Err = searchErr.Error()
			return nil, searchErr
		}
		// A pin carries its full release, so it can still play while
		// the indexers are failing; the search error stands otherwise.
		results = nil
	}
	var searchedRows []core.Release
	shareDiscovery := route != nil && !route.only && !route.fallback && searchErr == nil
	if shareDiscovery {
		searchedRows = slices.Clone(results)
		defer func() {
			route.search = &usenetSearchHandoff{
				request: sreq, results: searchedRows, live: early.live, first: early.firstArrival(),
				coverage: coverage, private: core.PrivateHashesFrom(ctx).Hashes(),
			}
		}()
	}
	if handoff == nil {
		s.rememberReleases(t, results)
		s.observeSearchResults(ctx, t, results)
	} else {
		core.NotePrivate(ctx, results)
		s.rememberReleases(t, newlyArrived)
		s.observeReleaseSearch(ctx, t, newlyArrived)
	}
	results = append(results, novelReleases(results, previousResults)...)
	if offer.ID != "" {
		core.NotePrivate(ctx, []core.Release{offer})
		results = withRelease(results, offer)
	}
	for _, r := range library {
		results = withRelease(results, r)
	}
	for _, r := range discovered {
		results = withRelease(results, r)
	}
	for _, r := range preparedAlternates {
		results = withRelease(results, r)
	}
	if prepared != nil {
		// Use the current indexer record when both searches know the release.
		results = withRelease(results, prepared.Release)
		for _, alt := range prepared.Alternates {
			results = withRelease(results, alt)
		}
	}
	if titleVC != nil && s.rememberedChoiceRejectReason(titleVC.Release, s.withBroadcastEpisodes(ctx, sreq, []core.Release{titleVC.Release}), exclude) == "" {
		results = withRelease(results, titleVC.Release)
	}
	if pin != nil {
		results = withRelease(results, pin.Release)
	}

	rcfg := s.resolverCfg()
	if channelAvailabilityCheck(ctx) {
		rcfg.HealthRace = 1
		rcfg.OptimisticStart = false
	}
	finishRank := core.SourceSelectionStage(ctx, "source_ranking")
	cands, clientRejected, err := s.rankCandidates(ctx, req, sreq, profile, results, &trace, pinID)
	finishRank()
	if err != nil {
		trace.Err = err.Error()
		return nil, err
	}
	if (len(cands) == 0 || pickedSlot) && cachedIncomplete && playbackSearch(ctx) && !core.CachedIndexerSearch(searchCtx) {
		// An incomplete snapshot can omit the picked slot even when it
		// has candidates for Auto. Refresh before evaluating availability.
		freshResults, _, freshErr := s.searchWithNumbering(searchCtx, &sreq, true)
		if freshErr == nil && len(freshResults) > 0 {
			if shareDiscovery {
				searchedRows = append(slices.Clone(freshResults), novelReleases(freshResults, searchedRows)...)
			}
			s.rememberReleases(t, freshResults)
			s.observeReleaseSearch(ctx, t, freshResults)
			results = append(freshResults, novelReleases(freshResults, results)...)
			core.NotePrivate(ctx, freshResults)
			cands, clientRejected, err = s.rankCandidates(ctx, req, sreq, profile, results, &trace, pinID)
			if err != nil {
				trace.Err = err.Error()
				return nil, err
			}
		}
		cachedIncomplete = false
	}
	if cachedIncomplete && playbackSearch(ctx) && !core.CachedIndexerSearch(searchCtx) {
		s.startSearchRefill(t, sreq, core.IndexerPurposePlayback)
	}
	// Allow a failed early slate to follow the search past the startup
	// target, with one shared wait budget under the caller's play deadline.
	var tailCtx context.Context
	var cancelTail context.CancelFunc
	defer func() {
		if cancelTail != nil {
			cancelTail()
		}
	}()
	tailEligible := early.live != nil && playbackSearch(ctx) && core.IsAutoVersionSelector(req.Prefer) && !req.PreferredOnly
	lateReplacementEligible := tailEligible && core.ExplicitPlay(ctx) && pin == nil && titleVC == nil && showVC == nil &&
		!core.IsSpeculative(ctx) && !core.SpeculativeIndexerWork(ctx) && !core.IsBackgroundCheck(ctx) &&
		!core.DiscNavigation(ctx) && !channelAvailabilityCheck(ctx)
	lateReplacementTried := false
	tryLateReplacement := func(tried []candidate) *core.Resolution {
		if !lateReplacementEligible || lateReplacementTried || ctx.Err() != nil {
			return nil
		}
		autoReq := req
		autoReq.Prefer = requestedPreference
		res, attempted := s.replaceWithLateCached(ctx, autoReq, sreq, profile, early.live, results, tried, &trace)
		lateReplacementTried = attempted
		return res
	}
	nextBatch := func() ([]candidate, error) {
		if !tailEligible || pastPlayDeadlineWithUnverified(ctx) || core.PlaybackAudioSearch(ctx).Exhausted() {
			return nil, nil
		}
		if tailCtx == nil {
			deadline := time.Now().Add(lateSearchWait)
			if shared := usenetDiscoveryDeadline(ctx); !shared.IsZero() && shared.Before(deadline) {
				deadline = shared
			}
			tailCtx, cancelTail = context.WithDeadline(ctx, deadline)
		}
		core.NoteSearchIncomplete(ctx)
		for {
			start := time.Now()
			extra := early.nextResults(tailCtx, results, handoff == nil)
			trace.SearchDuration += time.Since(start)
			if len(extra) == 0 || ctx.Err() != nil {
				return nil, nil
			}
			results = append(results, extra...)
			if shareDiscovery {
				searchedRows = append(searchedRows, extra...)
			}
			core.NotePrivate(ctx, extra)
			s.rememberReleases(t, extra)
			s.observeReleaseSearch(ctx, t, extra)
			ranked, rejected, err := s.rankCandidates(ctx, req, sreq, profile, extra, &trace, pinID)
			clientRejected = clientRejected || rejected
			if autoVersion(early.req.Prefer) {
				ranked = pinFirst(acceptableVariantAudio(clearIdentityVariants(ranked)), pinID)
			}
			if len(ranked) > 0 || err != nil {
				return ranked, err
			}
		}
	}
	if len(cands) == 0 && tailEligible {
		cands, err = nextBatch()
		if err != nil {
			trace.Err = err.Error()
			return nil, err
		}
	}

	// A remembered 2D viewer choice from another profile or play yields when a
	// preferred 3D release is available, and still applies as a 2D fallback.
	hasPreferredStereo := slices.ContainsFunc(cands, func(c candidate) bool { return c.preferredStereo })
	if titleVC != nil && !hasPreferredStereo {
		for i := range cands {
			if cands[i].rel.ID != titleVC.Release.ID {
				continue
			}
			if idx, payload, verr := s.validateCandidates(ctx, cands[i:i+1], &trace, 0); verr == nil && idx >= 0 {
				trace.Winner = cands[i].rel.ID
				s.setAvailability(ctx, int64(t.Key), true, s.searchTTL())
				if autoVersion(req.Prefer) {
					selector, slotRelease = req.Prefer, cands[i].rel.ID
				}
				choiceReason = "your saved version choice"
				rememberedVersion = true
				return s.resolution(t.Key, cands[i:i+1], 0, payload, &trace), nil
			}
			break
		}
	}

	// Show-level episode preference (e.g. "4K DV" or "1080p Remux") applies in
	// the Auto slot ahead of owner quality rules. If no matching
	// healthy release exists, fall back silently.
	if showVC != nil && !hasPreferredStereo {
		showPool := acceptableVariantAudio(clearIdentityVariants(cands))
		if matched := s.matchShowChoiceCandidates(ctx, showVC, showPool, req.Client.Protocol); len(matched) > 0 {
			if idx, payload, verr := s.validateCandidates(ctx, matched, &trace, 0); verr == nil && idx >= 0 {
				trace.Winner = matched[idx].rel.ID
				s.setAvailability(ctx, int64(t.Key), true, s.searchTTL())
				if autoVersion(req.Prefer) {
					selector, slotRelease = req.Prefer, matched[idx].rel.ID
				}
				choiceReason = "your saved series version preference"
				rememberedVersion = true
				return s.resolution(t.Key, matched, idx, payload, &trace), nil
			}
		}
	}
	// Logical version selectors are resolved only after normal discovery and
	// policy gates. An authorized non-Auto slot tries all matching candidates
	// in that slot with Auto's failover machinery, stepping down only to lower
	// tiers the client allows and never up to Auto/4K.
	if slot, ok := parseVersionSlot(req.Prefer); ok {
		plan := s.configuredSlots(profile, req.Client, core.MaxVariants, nil)
		if streamOnly {
			plan = []versionSlot{slot}
		}
		if slot.Kind == "copy" {
			if !core.PlaybackVersionOfferDetails(ctx, req.Prefer).SameTier {
				return nil, core.ErrVersionUnavailable
			}
			plan = append(plan, slot)
		}
		if slot.Kind == "language" && slices.Contains(s.languageVersionLanguages(profile, req.User), slot.Language) {
			// Language offers only compete for space in the menu. A language
			// selector that was already issued can still be played.
			plan = append(plan[:1], slot)
		}
		selected := -1
		for i, configured := range plan {
			if configured == slot {
				selected = i
				break
			}
		}
		if slot.Kind != "auto" {
			if selected < 0 {
				if offer.ID != "" {
					return nil, core.PlaybackVersionOfferDetails(ctx, req.Prefer).Unavailable()
				}
				if req.PreferredOnly {
					return nil, core.ErrNotAvailable
				}
				req.Prefer = ""
			} else {
				return s.resolveVersionSlot(ctx, slotResolveParams{
					slot:         slot,
					origPrefer:   req.Prefer,
					selected:     selected,
					plan:         plan,
					req:          &req,
					sreq:         sreq,
					profile:      profile,
					results:      results,
					cands:        cands,
					pinID:        pinID,
					searchErr:    searchErr,
					hasExclude:   hasExclude,
					inconclusive: inconclusive,
					trace:        &trace,
					rcfg:         rcfg,
					early:        early,
					selector:     &selector,
					slotRelease:  &slotRelease,
				})
			}
		} else {
			cands = pinFirst(acceptableVariantAudio(clearIdentityVariants(cands)), pinID)
			pool := cands
			autoReq := req
			autoReq.Prefer = ""
			titleVC := s.viewerTitleChoiceForResolve(ctx, autoReq, nil)
			showVC := s.viewerShowChoiceForResolve(autoReq)
			auto, _ := s.slotAutoWithSource(ctx, autoReq, cands, titleVC, showVC)
			picks := s.slotPicks(ctx, plan, pool, auto, req, titleVC, false)
			if selected >= 0 && selected < len(picks) && picks[selected].ID != "" {
				selector, slotRelease = req.Prefer, picks[selected].ID
				slotAutoFulfilled = !req.PreferredOnly
				found := false
				for _, c := range cands {
					if c.rel.ID == slotRelease {
						found = true
						break
					}
				}
				if !found {
					for _, c := range pool {
						if c.rel.ID == slotRelease {
							cands = append(cands, c)
							break
						}
					}
				}
				req.Prefer = slotRelease
			} else {
				if req.PreferredOnly {
					return nil, core.ErrNotAvailable
				}
				req.Prefer = ""
			}
		}
	}

	// The Auto slot can still filter a ranked slate down to zero.
	if len(cands) == 0 && tailEligible && tailCtx == nil {
		cands, err = nextBatch()
		if err != nil {
			trace.Err = err.Error()
			return nil, err
		}
		if len(cands) > 0 && autoVersion(early.req.Prefer) {
			selector, slotAutoFulfilled = early.req.Prefer, true
		}
	}

	// Speculative work (warm-ups, detail discovery) never runs a rescue: it
	// is Play's second pass. What speculative work did not find proves
	// nothing about the title, so it is not remembered unavailable either.
	if req.PreferredOnly && len(cands) == 0 {
		if errors.Is(searchErr, core.ErrBudgetExhausted) {
			return nil, searchErr
		}
		return nil, missingPreferredError(ctx, requestedPreference, &trace)
	}
	speculative := core.SpeculativeIndexerWork(ctx)
	reqLang := profileRequiredLanguage(profile)
	requiredLangRejected := reqLang != "" && traceHasRequiredProfileLanguageRejection(&trace)
	rescueHandled, rescueSkipped := false, false
	skipLiveRescue := func(rescueCtx context.Context, search core.SearchRequest, rows []core.Release) func() bool {
		fallbackReq := req
		fallbackReq.Prefer, fallbackReq.PreferredOnly = requestedPreference, preferredOnly
		if failedPreference != "" {
			fallbackReq.Exclude = append(slices.Clone(fallbackReq.Exclude), failedPreference)
		}
		return func() bool {
			return s.fallbackHasPlayable(rescueCtx, route, fallbackReq, search, profile, rows)
		}
	}
	discoverRescue := func(rescueCtx context.Context, freshBudget bool) rescueAnswer {
		if route != nil && route.fallback && route.rescue != nil {
			answer := *route.rescue
			answer.elapsed = 0
			return answer
		}
		answer := s.discoverRescue(rescueCtx, sreq, freshBudget, skipLiveRescue(rescueCtx, sreq, searchedRows))
		if shareDiscovery && answer.shareable() {
			route.rescue = &answer
		}
		return answer
	}
	// When no candidate matched a Required profile audio language (and releases
	// for this title were already found and rejected for that language), fail
	// fast instead of running rescue searches for a language that cannot match.
	if len(cands) == 0 && searchErr == nil && ctx.Err() == nil && (speculative || requiredLangRejected) {
		rescueSkipped = true
		if speculative {
			core.NoteSearchIncomplete(ctx) // the rescue never ran
		}
	} else if len(cands) == 0 && searchErr == nil && ctx.Err() == nil {
		// An answer with only rejected releases leaves Play with no usable
		// copy. Try broader discovery within the remaining discovery budget.
		answer := discoverRescue(ctx, playbackSearch(ctx))
		rescueSkipped = answer.path == rescueSkippedPath
		rescueHandled = true
		var rejected bool
		cands, results, rejected, err = s.rankRescue(ctx, req, sreq, profile, results, &trace, pinID, "no-ranked-candidates", answer)
		clientRejected = clientRejected || rejected
		if err != nil {
			trace.Err = err.Error()
			return nil, err
		}
	}

	// Report only after ranking and source validation. Early pins, feed
	// answers and incomplete searches do not attest to the whole search.
	exhausted := false
	defer func() {
		if searchErr != nil || coverage.Incomplete() || ctx.Err() != nil {
			return
		}
		// Exclusion retries skip feed and library discovery, so their
		// subset must never overwrite the full pool's revision.
		if !hasExclude {
			revision := s.notePoolRevision(t.Key, results)
			core.ReportRankedCandidatePool(ctx, core.RankedCandidatePool{Revision: revision, Reusable: s.currentRescuePool(sreq)})
		}
		if route.retry(ctx, resolveErr) || failedPreference != "" || !settledCandidateChecks(trace.Candidates) {
			return
		}
		switch {
		case resolveErr == nil && resolved != nil && !resolved.ValidationFallback && !trace.Unverified:
			core.ReportCandidateSearchResult(ctx, core.CandidateSearchFound)
		case exhausted && (route == nil || route.qualityFallback == nil) &&
			errors.Is(resolveErr, core.ErrNotAvailable) && !errors.Is(resolveErr, core.ErrSourceUnavailable):
			core.ReportCandidateSearchResult(ctx, core.CandidateSearchExhausted)
		}
	}()

	failed := func(fallback error) error {
		if searchErr != nil {
			trace.Err = searchErr.Error()
			return searchErr
		}
		return fallback
	}

	tryIDOnly := func() (*core.Resolution, error) {
		if !sreq.AnimeEpisode() || sreq.AnimeNames() == nil || !core.IsAutoVersionSelector(requestedPreference) || preferredOnly ||
			(s.vault != nil && skipLibrarySearch(ctx, req)) ||
			!rescueHandled || searchErr != nil || cachedIncomplete || early.partial.Load() || coverage.Incomplete() || ctx.Err() != nil {
			return nil, nil
		}
		return s.finalAnimeEpisode(ctx, req, sreq, profile, results, route, &trace, searchFeed)
	}
	if len(cands) == 0 {
		if res, err := tryIDOnly(); res != nil || err != nil {
			return res, err
		}
		if pin != nil {
			s.notePinForClient(ctx, t.Key, pinID, PinRejected, candidateReason(&trace, pinID), clientDisplayName(req.Client))
			trace.PinStatus = "rejected: " + candidateReason(&trace, pinID)
		}
		// Client/profile restrictions and temporary source skips do not prove
		// that the title is unavailable for everyone.
		if !clientRejected && !rescueSkipped && !hasExclude && searchErr == nil && !coverage.Incomplete() {
			s.setAvailability(ctx, int64(t.Key), false, s.cooloffFor(t))
		}
		if isFreshRelease(t, s.now()) {
			skey := searchCacheKey(sreq)
			s.mu.Lock()
			if pe, ok := s.searchCache[skey]; ok {
				if capExp := s.now().Add(freshReleaseCooloff); pe.expires.After(capExp) {
					pe.expires = capExp
					s.searchCache[skey] = pe
				}
			}
			s.mu.Unlock()
		}
		if videoOff, _ := s.transcodeSettingsFor(req.Client); videoOff && traceHasRejectionReason(&trace, ReasonNeedsVideoTranscode) {
			trace.Err = "no release can play without a video transcode, and transcoding is off"
			return nil, failed(fmt.Errorf("%q: %w", t.Title, core.ErrVideoTranscodingDisabled))
		}
		if reqLang != "" && traceHasRequiredProfileLanguageRejection(&trace) {
			langErr := &core.RequiredAudioLanguageError{Language: releaseparse.LanguageDisplayName(reqLang)}
			trace.Err = langErr.Error()
			return nil, failed(fmt.Errorf("%q: %w", t.Title, langErr))
		}
		exhausted = !rescueSkipped && rescueHandled
		if ctx.Err() != nil {
			return nil, failed(ctx.Err())
		}
		err := emptyCandidateError(profile.Name, results, trace.Candidates)
		trace.Err = err.Error()
		return nil, failed(err)
	}

	if req.Prefer == "" && pin == nil {
		favorRequestedSource(cands, req.Client)
	}

	// Preserve normal ranking within each codec family, after policy gates.
	favorRequestedCodec := func(batch []candidate) {
		if req.PreferVideoCodec != "" {
			sort.SliceStable(batch, func(i, j int) bool {
				return strings.EqualFold(batch[i].rel.Info.VideoCodec, req.PreferVideoCodec) && !strings.EqualFold(batch[j].rel.Info.VideoCodec, req.PreferVideoCodec)
			})
		}
	}
	favorRequestedCodec(cands)
	if req.Prefer == "" && pin == nil {
		cands = s.demoteBackingOffUsenet(cands, &trace)
	}
	prioritizeOwnerTracksAt(cands, declaredHeight(req.Client))
	if pin == nil && titleVC == nil && showVC == nil {
		s.preferReadyVelaVideoCopy(ctx, req, cands, &trace)
		s.preferCachedUsenetPeers(ctx, req, cands, &trace)
	}
	early.attach(cands)
	// A viewer's pick of a listed release (Jellyfin and Emby open a picked
	// version as the exact release the menu showed) reuses a check run
	// ahead of its Play. Auto, a pin, a remembered choice, an automatic
	// version and a warm-up never come here: they did not pick this release.
	if pin == nil && req.Prefer != "" && req.Prefer == requestedPreference && !core.IsAutoVersionSelector(req.Prefer) &&
		!core.IsExplicitVersionSlotSelector(req.Prefer) && !core.AutomaticVersion(ctx) &&
		!core.UnattendedIndexerSearch(ctx) && !core.SpeculativeIndexerWork(ctx) {
		s.adoptPickedReleasePrecheck(t.Key, cands, req.Prefer)
	}
	// resolvePreferred drops the preferred release from cands in place.
	var checks candidateChecks
	defer checks.close()
	var preferredCand *candidate
	if prefer := cmp.Or(req.Prefer, pinID); prefer != "" {
		if i := slices.IndexFunc(cands, func(c candidate) bool { return c.rel.ID == prefer }); i >= 0 {
			c := cands[i]
			preferredCand = &c
			if !req.PreferredOnly {
				s.prepareUsenetBehindTorrent(ctx, c, cands, &checks)
			}
		}
	}
	preferred, err := s.resolvePreferred(ctx, req, pin, cands, &trace, rcfg.HealthRace)
	if preferred.attempted && preferred.resolution == nil && preferredCand != nil &&
		!errors.Is(err, core.ErrPreparing) && !errors.Is(err, errOnDemandForeground) {
		if res := tryLateReplacement([]candidate{*preferredCand}); res != nil {
			return res, nil
		}
	}
	// The Auto slot can promote the only early candidate to the preferred
	// position. If it fails, that preference must not end discovery.
	if err != nil && tailEligible && preferred.attempted && len(cands) == 1 && ctx.Err() == nil &&
		!errors.Is(err, core.ErrPreparing) && !errors.Is(err, errOnDemandForeground) && !errors.Is(err, errHealthBudget) {
		batch, rankErr := nextBatch()
		if rankErr != nil {
			trace.Err = rankErr.Error()
			return nil, rankErr
		}
		if len(batch) > 0 {
			if !errors.Is(err, core.ErrNotAvailable) {
				preferred.transient = err
			}
			favorRequestedCodec(batch)
			preferred.candidates = batch
			early.attach(batch)
			trace.Err = ""
			err = nil
		}
	}

	// A failed Auto-slot pick can still have a mapped episode available after rescue.
	if sreq.AnimeEpisode() && slotAutoFulfilled && pin == nil && preferred.attempted && len(preferred.candidates) == 0 &&
		sreq.AnimeNames() != nil && errors.Is(err, core.ErrNotAvailable) {
		trace.Err, err = "", nil
	}

	if err != nil {
		if req.PreferredOnly {
			return nil, err
		}
		if !errors.Is(err, errOnDemandForeground) && !errors.Is(err, core.ErrPreparing) {
			if res := s.lastResort(ctx, inconclusive, t.Key, preferred.candidates, &trace); res != nil {
				return res, nil
			}
		}
		if len(preferred.candidates) == 0 {
			return nil, failed(err)
		}
		return nil, err
	}
	if preferred.resolution != nil {
		if preferred.optimistic {
			optimisticPick = true
		}
		return preferred.resolution, nil
	}
	// Keep candidates tried before the main slate in playback order so their
	// outcomes are still available when settling a failed resolve.
	var lead []candidate
	if preferred.attempted && preferredCand != nil {
		lead = append(lead, *preferredCand)
	}
	cands = preferred.candidates
	optimisticErr := preferred.transient
	preferTried := preferred.attempted
	if !req.PreferredOnly && len(cands) > 1 {
		var readyFirst, uncachedTail []candidate
		for _, c := range cands {
			if (pinID == "" || c.rel.ID != pinID) && !preparedMatchesRelease(prepared, c.rel) && s.recentlyUncachedTorrent(c.rel) {
				uncachedTail = append(uncachedTail, c)
			} else {
				readyFirst = append(readyFirst, c)
			}
		}
		if len(readyFirst) > 0 && len(uncachedTail) > 0 {
			cands = append(readyFirst, uncachedTail...)
		}
	}

	// A viewer's Auto Play lets an already healthy equivalent source win
	// without a fresh grace on top of the time discovery already spent.
	if playbackSearch(ctx) && core.IsAutoVersionSelector(req.Prefer) && !req.PreferredOnly &&
		pin == nil && titleVC == nil && showVC == nil {
		ctx = withEquivalentGrace(ctx, early.firstArrival())
	}
	if core.IsAutoVersionSelector(req.Prefer) {
		rankAutoVideoCopy(cands)
	}
	keepAudioFallbacksLast(cands)
	favorSourceSize(cands)
	prepareStart := time.Now()
	if choose := core.PlexTapCandidateFrom(ctx).Choose; choose != nil && len(cands) > 0 {
		choose(cands[0].rel)
	}
	cands = s.prepareSources(ctx, cands, req.Title, &trace, &checks)
	if core.IsAutoVersionSelector(req.Prefer) {
		rankAutoVideoCopy(cands)
	}
	keepAudioFallbacksLast(cands)
	favorSourceSize(cands)
	if shareWarmPick && !warming && playbackSearch(ctx) && titleVC == nil && pin == nil && showVC == nil &&
		!forgotten && !retry && !channelAvailabilityCheck(ctx) && !rcfg.OptimisticStart {
		if res := s.reuseWarmPick(ctx, warmKey, cands, inconclusive, &trace, profileIdentity); res != nil {
			trace.SourcePreparationDuration = time.Since(prepareStart)
			return res, nil
		}
	}
	cands = groupRepostCandidates(cands, pinID, req.Prefer)
	trace.ranked = cands // read by the history worker, not copied here
	trace.SourcePreparationDuration = time.Since(prepareStart)
	if rcfg.OptimisticStart && !preferTried && vault.KeyOf(cands[0].rel) == "" &&
		!s.stagedHealthFor(ctx, cands[0].rel, core.IsOwnerPinnedRelease(ctx, cands[0].rel.ID)) {
		if cands[0].rel.OpensOnDemand() && !core.OnDemandAllowedAt(ctx, cands[0].rel, 0) {
			// Nothing ranked below the add-on stream may stand in for it.
			trace.Err = errOnDemandForeground.Error()
			return nil, errOnDemandForeground
		}
		// The optimistic pass will fetch its own repost-group members. Start
		// the next independent ranked backup so it can be reused if they fail.
		s.prepareUsenetBehindTorrent(ctx, cands[0], cands[1:min(len(cands), 3)], &checks)
		members := append([]candidate{cands[0]}, cands[0].fallbacks...)
		for mi, m := range members {
			if mi > 0 && (s.isBadRelease(m.rel) || s.recentlyFailedRelease(m.rel)) {
				continue
			}
			at := time.Now()
			if !reserveSpeculativeCheck(ctx) {
				if _, final := core.ValidationPass(ctx); final {
					if res := s.lastResort(ctx, inconclusive, t.Key, concat(lead, cands), &trace); res != nil {
						return res, nil
					}
				}
				return nil, errHealthBudget
			}
			var nzb []byte
			var err error
			verified := preparedMatchesRelease(prepared, m.rel) &&
				s.preparedPlaybackVerified(ctx, prepared, s.allVerificationKeys(m.rel)) &&
				s.preparedReadyValid(ctx, t.Key, m.rel, prepared.NZB)
			if verified {
				nzb = bytes.Clone(prepared.NZB)
			} else {
				nzb, err = s.fetchPlaybackCandidate(ctx, m.rel)
			}
			trace.Candidates[m.trace].Attempted = true
			trace.Candidates[m.trace].grabAttempted = !verified
			trace.Candidates[m.trace].FetchDuration = time.Since(at)
			if err == nil {
				winner := m
				winner.rel, _ = s.learnReleaseContent(ctx, t.Key, winner.rel, nzb)
				if mi > 0 && len(trace.ranked) > 0 && &trace.ranked[0] == &cands[0] {
					// The history keeps the order Play was offered.
					offered := cands[0]
					trace.rankedLead = &offered
				}
				cands[0] = winner
				trace.Winner = winner.rel.ID
				ct := &trace.Candidates[winner.trace]
				if verified {
					ct.HealthChecked, ct.Healthy, ct.reusedVerified = true, true, true
				} else {
					ct.Reason = "optimistic start: health check pending"
					if core.PlaybackAudioSearch(ctx) == nil {
						optimisticPick = true
						s.optimisticCheck(winner.rel, nzb)
					}
				}
				return s.resolution(t.Key, cands, 0, nzb, &trace), nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			trace.Candidates[m.trace].Rejected = rejectsCandidate(err)
			trace.Candidates[m.trace].Reason = "nzb fetch: " + err.Error()
			trace.Candidates[m.trace].err = err
			lead = append(lead, m)
			if permanentGrabFailure(err) {
				s.recordFailedValidation(ctx, m.rel, validation{err: err})
			} else if !permanentFailure(err) && !errors.Is(err, core.ErrReleaseIdentity) {
				if errors.Is(err, core.ErrBudgetExhausted) {
					optimisticErr = errors.Join(optimisticErr, err)
				} else if !errors.Is(optimisticErr, core.ErrBudgetExhausted) {
					optimisticErr = err
				}
			}
		}
		cands = cands[1:]
	}
	// A drastic step down (to SD or an unknown resolution when 1080p or
	// better was on offer, here or in a release this failover excludes)
	// waits until everything comparable, a rescue search included, has
	// failed. Then it plays, and the trace says why.
	referenceExclude := req.Exclude
	if len(req.SetAsideSlow) > 0 {
		referenceExclude = append(slices.Clone(req.Exclude), req.SetAsideSlow...)
	}
	reference := s.referenceHeight(cands, referenceExclude)
	var primary, downgrades []candidate
	var primaryErr, budgetErr error
	if errors.Is(optimisticErr, core.ErrBudgetExhausted) {
		budgetErr = optimisticErr
		optimisticErr = nil
	}
	// A short slate can run out of independent sources while the indexers
	// are still answering alternative queries. Start one rescue after the
	// hedge delay. Rank its rows only if the primary slate cannot play.
	var rescueReady <-chan rescueAnswer
	if coldPlay(ctx) && rcfg.HealthRace != 1 && !rescueHandled && !reusedTitlePage && searchErr == nil &&
		!core.CachedIndexerSearch(ctx) && len(cands) > 0 && len(cands) <= 2 && !cands[0].verified &&
		protocolOf(cands[0].rel) == core.ProtocolUsenet {
		rescueCtx, cancel := context.WithCancel(ctx)
		answer := make(chan rescueAnswer, 1)
		rescueReady = answer
		defer func() {
			cancel()
			if found, ok := <-answer; ok {
				if found.path == rescueSkippedPath {
					trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: found.path, Rescue: true})
				} else if shareDiscovery && len(found.releases) != 0 {
					route.rescue = &found
				}
			}
		}()
		go func(search core.SearchRequest, seen []core.Release, skipLive func() bool) {
			defer close(answer)
			defer early.recoverSearchPanic("cold rescue search", func(error) {
				answer <- rescueAnswer{path: "live-partial"}
			})
			timer := time.NewTimer(coldPlayGrabDelay)
			defer timer.Stop()
			select {
			case <-rescueCtx.Done():
			case <-timer.C:
				found := s.discoverRescue(rescueCtx, search, false, skipLive)
				if rescueCtx.Err() == nil && !pastPlayDeadlineWithUnverified(rescueCtx) {
					// Discovery checks occupy the same slots as the initial slate.
					// The rescue path will adopt checks for matching file targets.
					if extra := novelReleases(seen, found.releases); len(extra) > 0 {
						early.arrived(extra)
						early.startFeed()
					}
				}
				answer <- found
			}
		}(sreq, slices.Clone(results), skipLiveRescue(rescueCtx, sreq, slices.Clone(searchedRows)))
	}
	primaryUncached := false
	for batch := cands; ; {
		check, lower := splitDowngrades(batch, reference)
		downgrades = append(downgrades, lower...)
		if len(check) > 0 {
			index, nzb, verr := s.validateAutoSlate(ctx, check, &trace, rcfg.HealthRace)
			if verr == nil && index >= 0 {
				return s.acceptResolution(ctx, t.Key, check, index, nzb, &trace), nil
			}
			if errors.Is(verr, core.ErrPreparing) || errors.Is(verr, context.Canceled) {
				trace.Err = verr.Error()
				return nil, verr
			}
			primary = append(primary, check...)
			if primaryErr == nil {
				primaryErr = verr
			} else if verr != nil {
				primaryErr = errors.Join(primaryErr, verr)
			}
		}
		if !tailEligible || ctx.Err() != nil || errors.Is(primaryErr, errOnDemandForeground) || errors.Is(primaryErr, errHealthBudget) {
			break
		}
		if res := tryLateReplacement(concat(lead, primary)); res != nil {
			return res, nil
		}
		batch, err = nextBatch()
		if err != nil {
			trace.Err = err.Error()
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		favorRequestedSource(batch, req.Client)
		favorRequestedCodec(batch)
		batch = s.demoteBackingOffUsenet(batch, &trace)
		prioritizeOwnerTracks(batch)
		if pin == nil && titleVC == nil && showVC == nil {
			s.preferCachedUsenetPeers(ctx, req, batch, &trace)
		}
		early.attach(batch)
		at := time.Now()
		rankAutoVideoCopy(batch)
		keepAudioFallbacksLast(batch)
		batch = s.prepareSources(ctx, batch, req.Title, &trace, &checks)
		rankAutoVideoCopy(batch)
		keepAudioFallbacksLast(batch)
		favorSourceSize(batch)
		batch = groupRepostCandidates(batch)
		trace.SourcePreparationDuration += time.Since(at)
		cands = append(cands, batch...)
	}
	if !errors.Is(primaryErr, errOnDemandForeground) {
		if res := tryLateReplacement(concat(lead, primary, downgrades)); res != nil {
			return res, nil
		}
	}
	if errors.Is(primaryErr, core.ErrBudgetExhausted) && ctx.Err() == nil &&
		!errors.Is(primaryErr, errOnDemandForeground) && !errors.Is(primaryErr, errHealthBudget) {
		// A quota refusal is about the indexer. Keep discovery and lower quality
		// releases eligible, and report the refusal only if nothing plays.
		budgetErr = errors.Join(budgetErr, primaryErr)
		primaryErr = nil
	}
	// If a primary check timed out, let the remaining eligible tiers
	// validate within the existing Play budget before settling the timeout.
	deferTimeout := preferCheckedTimeoutFallback(ctx, &trace) && hasUnverified(ctx) && !errors.Is(primaryErr, errOnDemandForeground) && !errors.Is(primaryErr, errHealthBudget)
	if primaryErr != nil && !deferTimeout {
		if ctx.Err() == nil && !errors.Is(primaryErr, errOnDemandForeground) && onlyUncachedOrDead(primary, &trace) {
			primaryUncached = true
		} else {
			if !errors.Is(primaryErr, errOnDemandForeground) {
				if res := s.lastResort(ctx, inconclusive, t.Key, concat(lead, primary, downgrades), &trace); res != nil {
					return res, nil
				}
			}
			tried := concat(lead, primary)
			if i, payload, uerr, ok := s.uncachedOutcome(ctx, tried, results, &trace); ok {
				if i >= 0 {
					return s.acceptResolution(ctx, t.Key, tried, i, payload, &trace), nil
				}
				return nil, uerr
			}
			trace.Err = primaryErr.Error()
			return nil, primaryErr
		}
	}

	var rescuePrimary []candidate
	// Retry discovery once after the initially ranked releases failed health.
	if !rescueHandled && searchErr == nil && ctx.Err() == nil && core.SpeculativeIndexerWork(ctx) {
		rescueSkipped = true
		core.NoteSearchIncomplete(ctx)
	} else if !rescueHandled && searchErr == nil && ctx.Err() == nil && !pastPlayDeadlineWithUnverified(ctx) {
		var answer rescueAnswer
		if rescueReady == nil {
			answer = discoverRescue(ctx, false)
		} else {
			select {
			case answer = <-rescueReady:
				if answer.path == rescueSkippedPath {
					// Validation may have found more rows or invalidated the
					// fallback's ready state while the hedge was pending.
					answer = discoverRescue(ctx, false)
					if answer.path != rescueSkippedPath {
						trace.Discovery = append(trace.Discovery, DiscoveryTrace{Path: rescueSkippedPath, Rescue: true})
					}
				} else if shareDiscovery && answer.shareable() {
					route.rescue = &answer
				}
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		rescueSkipped = answer.path == rescueSkippedPath
		rescueHandled = true
		rescueCands, updatedResults, rejected, rerr := s.rankRescue(ctx, req, sreq, profile, results, &trace, pinID, "no-accepted-primary", answer)
		results = updatedResults
		clientRejected = clientRejected || rejected
		if rerr != nil {
			core.NoteSearchIncomplete(ctx)
		}
		if rerr == nil && len(rescueCands) > 0 {
			var rescueChecks candidateChecks
			defer rescueChecks.close()
			at := time.Now()
			early.attach(rescueCands)
			rescueCands = s.prepareSources(ctx, rescueCands, req.Title, &trace, &rescueChecks)
			rankAutoVideoCopy(rescueCands)
			keepAudioFallbacksLast(rescueCands)
			favorSourceSize(rescueCands)
			rescueCands = groupRepostCandidates(rescueCands, pinID, req.Prefer)
			trace.SourcePreparationDuration += time.Since(at)
			var rescueDowngrades []candidate
			rescuePrimary, rescueDowngrades = splitDowngrades(rescueCands, reference)
			if len(rescuePrimary) > 0 {
				index, nzb, verr := s.validateCandidates(ctx, rescuePrimary, &trace, rcfg.HealthRace)
				if verr == nil && index >= 0 {
					return s.acceptResolution(ctx, t.Key, rescuePrimary, index, nzb, &trace), nil
				}
				if verr != nil {
					if errors.Is(verr, core.ErrBudgetExhausted) {
						budgetErr = errors.Join(budgetErr, verr)
					}
					core.NoteSearchIncomplete(ctx)
				}
			}
			downgrades = append(downgrades, rescueDowngrades...)
			cands = append(cands, rescueCands...)
		}
	}
	if len(downgrades) > 0 && ctx.Err() == nil && (!deferTimeout || !pastPlayDeadlineWithUnverified(ctx)) {
		sort.SliceStable(downgrades, func(i, j int) bool {
			return compareCandidates(downgrades[i], downgrades[j])
		})
		downgrades = groupRepostCandidates(downgrades, pinID, req.Prefer)
		index, nzb, verr := s.validateCandidates(ctx, downgrades, &trace, rcfg.HealthRace)
		if verr == nil && index >= 0 {
			trace.Downgrade = downgradeNote(reference, downgrades[index].rel, len(primary) > 0)
			s.log.Info("resolver: playing a lower quality", "title", t.Title, "release_ref", logredact.Fingerprint(downgrades[index].rel.ID), "reason", trace.Downgrade)
			return s.acceptResolution(ctx, t.Key, downgrades, index, nzb, &trace), nil
		}
		if errors.Is(verr, core.ErrBudgetExhausted) {
			budgetErr = errors.Join(budgetErr, verr)
		}
	}

	// The resolver's own order: comparable quality (rescue included)
	// before any drastic downgrade, which are already sorted by quality.
	if res := tryLateReplacement(concat(lead, primary, rescuePrimary, downgrades)); res != nil {
		return res, nil
	}
	if res := s.lastResort(ctx, inconclusive, t.Key, concat(lead, primary, rescuePrimary, downgrades), &trace); res != nil {
		if res.QualityFallback == "" && slices.ContainsFunc(downgrades, func(c candidate) bool { return c.rel.ID == res.Release.ID }) {
			trace.Downgrade = downgradeNote(reference, res.Release, len(primary) > 0)
		}
		return res, nil
	}
	if deferTimeout && primaryErr != nil {
		tried := concat(lead, primary, rescuePrimary, downgrades)
		if i, payload, err, ok := s.uncachedOutcome(ctx, tried, results, &trace); ok {
			if i >= 0 {
				return s.acceptResolution(ctx, t.Key, tried, i, payload, &trace), nil
			}
			return nil, err
		}
		trace.Err = primaryErr.Error()
		return nil, primaryErr
	}
	if res, err := tryIDOnly(); res != nil || err != nil {
		return res, err
	}
	// Provider pacing is temporary and must not become an uncached or
	// unavailable title. Other providers and rescue candidates can still win.
	all := concat(lead, primary, rescuePrimary, downgrades)
	var cooldown core.EarliestSourceCooldown
	allSettled := len(all) > 0 && ctx.Err() == nil && !rescueSkipped
	inspector, _ := s.indexer.(interface {
		SourceCooldown(context.Context, core.Release) error
	})
	for _, c := range all {
		failure := trace.Candidates[c.trace].err
		if inspector != nil && !permanentFailure(failure) && core.SourceRetryAt(failure).IsZero() {
			failure = inspector.SourceCooldown(ctx, c.rel)
		}
		cooldown.Add(failure)
		allSettled = allSettled && (permanentFailure(failure) || !core.SourceRetryAt(failure).IsZero())
	}
	cooldown.Add(searchErr)
	if failure := cooldown.Failure(); failure != nil && allSettled && (!coverage.Incomplete() || !core.SourceRetryAt(searchErr).IsZero()) {
		trace.Err = failure.Error()
		return nil, failure
	}
	for _, c := range all {
		if err := trace.Candidates[c.trace].err; errors.Is(err, core.ErrDebridThrottled) || errors.Is(err, releasehealth.ErrBlocked) {
			trace.Err = err.Error()
			return nil, err
		}
	}
	if optimisticErr != nil && !debrid.IsListLookupDeferred(optimisticErr) {
		return nil, optimisticErr
	}
	if errors.Is(searchErr, core.ErrStreamLimit) {
		return nil, searchErr
	}
	if searchErr != nil {
		return nil, failed(nil)
	}
	// Every release checked was a torrent no debrid account holds (or a
	// broken Usenet release): say so, send one to download when the owner
	// allows it, and do not record the title unavailable (a download may
	// finish, or the provider may cache it, at any time).
	if i, payload, uerr, ok := s.uncachedOutcome(ctx, all, results, &trace); ok {
		if i >= 0 {
			return s.acceptResolution(ctx, t.Key, all, i, payload, &trace), nil
		}
		return nil, uerr
	}
	if primaryUncached {
		tried := concat(lead, primary)
		if i, payload, uerr, ok := s.uncachedOutcome(ctx, tried, results, &trace); ok {
			if i >= 0 {
				return s.acceptResolution(ctx, t.Key, tried, i, payload, &trace), nil
			}
			return nil, uerr
		}
		if primaryErr != nil {
			trace.Err = primaryErr.Error()
			return nil, primaryErr
		}
	}
	if optimisticErr != nil {
		trace.Err = optimisticErr.Error()
		return nil, fmt.Errorf("%w: %w", core.ErrDownloadWaiting, optimisticErr)
	}
	if budgetErr != nil {
		trace.Err = budgetErr.Error()
		return nil, budgetErr
	}
	// An unchecked add says nothing about title availability.
	for _, c := range all {
		if err := trace.Candidates[c.trace].err; errors.Is(err, core.ErrDebridAddPaced) || errors.Is(err, core.ErrPreparing) {
			trace.Err = err.Error()
			return nil, err
		}
		if err := trace.Candidates[c.trace].err; store.IsDatabaseWriteContention(err) {
			trace.Err = core.ErrPreparing.Error()
			return nil, fmt.Errorf("%w: %w", core.ErrPreparing, err)
		}
	}
	// An occupied provider is temporary; keep the title available and expose
	// the actionable busy outcome instead of remembering a failed title.
	for _, c := range all {
		ct := &trace.Candidates[c.trace]
		if c.rel.StreamProvider != "" && errors.Is(ct.err, core.ErrStreamLimit) {
			trace.Err = "provider busy"
			return nil, fmt.Errorf("provider busy: %w", ct.err)
		}
	}
	// A capped warm-up did not check every candidate, so it proves nothing.
	totalMembers := countGroupedMembers(cands)
	if !clientRejected && !rescueSkipped && !hasExclude && totalMembers <= maxHealthAttempts && !(core.IsSpeculative(ctx) && totalMembers > speculativeHealthAttempts) && !coverage.Incomplete() {
		s.setAvailability(ctx, int64(t.Key), false, min(s.cooloff(), failedHealthTTL))
	}
	trace.Err = "no healthy candidates"
	for _, c := range all {
		ct := &trace.Candidates[c.trace]
		if ct.Attempted && ct.Rejected {
			return nil, fmt.Errorf("%q: %w: %w", t.Title, core.ErrNotAvailable, core.ErrSourceUnavailable)
		}
	}
	// Nothing playable was found and some releases were only ruled out for
	// needing a video transcode: say so, rather than a bare "not available".
	// A source that was tried and failed stays a temporary failure above.
	if videoOff, _ := s.transcodeSettingsFor(req.Client); videoOff && traceHasRejectionReason(&trace, ReasonNeedsVideoTranscode) {
		return nil, fmt.Errorf("%q: %w: %w", t.Title, core.ErrNotAvailable, core.ErrVideoTranscodingDisabled)
	}
	if reqLang != "" && traceHasRequiredProfileLanguageRejection(&trace) {
		langErr := &core.RequiredAudioLanguageError{Language: releaseparse.LanguageDisplayName(reqLang)}
		trace.Err = langErr.Error()
		return nil, fmt.Errorf("%q: %w", t.Title, langErr)
	}
	return nil, fmt.Errorf("%q: %w", t.Title, core.ErrNotAvailable)
}

// sourceInventory is implemented by indexers that know whether anything is
// configured to search (debrid.Indexer, newznab.Manager).
type sourceInventory interface {
	MissingSources() error
}

// missingSources reports core.ErrNoSources (or core.ErrNoTorrentSources)
// when the indexer can tell there is nothing to search.
func (s *Service) missingSources() error {
	if s.indexer == nil {
		return fmt.Errorf("resolver: no indexer configured")
	}
	if inv, ok := s.indexer.(sourceInventory); ok {
		return inv.MissingSources()
	}
	return nil
}

// titleOriginalLanguage is the catalogue field Title.Language.
// An unknown title language stays empty. Custom-format scoring may
// assume English for an untagged release; this comparison must not.
func titleOriginalLanguage(t *core.Title) string {
	if t == nil {
		return ""
	}
	return strings.TrimSpace(t.Language)
}

// searchCacheKey names a title's search. It leaves out the enrichment
// (anime cour mapping, owner-chosen episode group) so that Play, the
// console, the detail refill, the version picker and Forget, which do
// not all know it, share one entry; the entry keeps its request
// (searchCacheEntry.req) so an enriched caller can tell whether it
// matches (searchCacheEntry.serves). The alias-only numbering search is a different search.
func searchCacheKey(req core.SearchRequest) string {
	key := fmt.Sprintf("%s|%v|%s|%d|%d|%d|only:%t", req.Type, req.IDs, strings.ToLower(req.Title), req.Year, req.Season, req.Episode, req.ReleaseAliasesOnly)
	if req.UsenetOnly {
		key += "|usenet"
	}
	if req.ManualQuery != "" {
		key += fmt.Sprintf("|manual:%q", req.ManualQuery)
	}
	if req.AttachedKey != 0 {
		key += fmt.Sprintf("|attached:%s:%t", req.AttachedKey, req.AttachedOnly)
	}
	order := req.EffectiveEpisodeOrder()
	if order.Source == core.MetadataTVDB {
		key += "|tvdb:" + order.Kind + ":" + req.Released.UTC().Format(time.DateOnly)
	} else if order.Source != core.MetadataTMDB || order.Kind != core.OrderAired {
		key += "|order:" + string(order.Source) + ":" + order.Kind
	}
	return key
}

// numberingEnrichment and courEnrichment are what a request adds to its
// title's plain request (searchRequestFor): release numbering aliases
// (an owner-chosen episode group, XEM) and the anime cour mapping. ""
// when the request has none.
func numberingEnrichment(req core.SearchRequest) string {
	aliases := core.EpisodeAliases(req)
	if len(aliases) == 0 && len(req.ReleasePackTargets) == 0 && !req.ReleaseNumberingKnown {
		return ""
	}
	return fmt.Sprintf("aliases:%v|packs:%v|known:%t|crosswalk:%+v", aliases, req.ReleasePackTargets, req.ReleaseNumberingKnown, req.EpisodeCrosswalk)
}

func courEnrichment(req core.SearchRequest) string {
	if req.Cour <= 0 && req.CourTVDBSeason <= 0 {
		return ""
	}
	return fmt.Sprintf("cour:%d:%d|tvdb:%d:%d", req.Cour, req.CourEpisode, req.CourTVDBSeason, req.CourTVDBEpisode)
}

// withSearchEnrichment copies from's enrichment onto req.
func withSearchEnrichment(req, from core.SearchRequest) core.SearchRequest {
	req.AltSeason, req.AltEpisode = from.AltSeason, from.AltEpisode
	req.EpisodeCrosswalk = from.EpisodeCrosswalk
	req.DisableSeasonSplits = req.DisableSeasonSplits || from.DisableSeasonSplits
	req.ReleaseAliases, req.ReleasePackTargets, req.ReleaseNumberingKnown = from.ReleaseAliases, from.ReleasePackTargets, from.ReleaseNumberingKnown
	req.Cour, req.CourEpisode, req.CourTVDBSeason, req.CourTVDBEpisode = from.Cour, from.CourEpisode, from.CourTVDBSeason, from.CourTVDBEpisode
	if req.ShowEpisodeCount == 0 && from.ShowEpisodeCount > 0 {
		req.ShowEpisodeCount = from.ShowEpisodeCount
	}
	return req
}

// cachedSearchRequest is t's plain search request with the enrichment of
// its cached search, so readers that cannot afford the cour lookup or the
// episode-group numbering judge the cached results as Play did.
func (s *Service) cachedSearchRequest(t *core.Title) core.SearchRequest {
	req := s.titleSearchRequest(t)
	s.mu.RLock()
	e, ok := s.searchCache[searchCacheKey(req)]
	s.mu.RUnlock()
	if ok && !e.forgotten && s.now().Before(e.expires) {
		req = withSearchEnrichment(req, e.req)
	}
	return req
}

type rescueSearcher interface {
	SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error)
}

func (s *Service) searchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, string) {
	return s.searchRescueWithPolicy(ctx, req, nil)
}

func (s *Service) searchRescueWithPolicy(ctx context.Context, req core.SearchRequest, skipLive func() bool) ([]core.Release, string) {
	req.Daily = req.Daily || s.dailyShows.known(req, s.now)
	rs, ok := s.indexer.(rescueSearcher)
	if !ok {
		return nil, ""
	}
	write := s.beginSearchWrite(req)
	defer s.endSearchWrite(write)
	primaryKey := searchCacheKey(req)
	key := primaryKey + "|rescue"
	s.mu.RLock()
	e, ok := s.searchCache[key]
	pe, primaryOK := s.searchCache[primaryKey]
	s.mu.RUnlock()
	// prior holds the private copies of the primary search: this resolve's
	// and the cached primary answer's.
	prior := core.PrivateHashesFrom(ctx).Hashes()
	if primaryOK {
		prior = append(prior, pe.private...)
	}
	if !req.Fresh && ok && e.req.Daily == req.Daily && s.now().Before(e.expires) && e.serves(req) &&
		(!req.Daily || e.req.Released.UTC().Format(time.DateOnly) == req.Released.UTC().Format(time.DateOnly)) {
		results := append([]core.Release(nil), e.results...)
		if rctx, gather, owner := core.WithSearchGather(ctx); owner {
			core.NotePrivateHashes(rctx, prior)
			core.NotePrivateHashes(rctx, e.private)
			s.finishSearch(rctx, req, results, gather)
		}
		return results, "cache"
	}
	if core.CachedIndexerSearch(ctx) {
		core.NoteSearchIncomplete(ctx)
		return nil, ""
	}
	if skipLive != nil && skipLive() {
		return nil, rescueSkippedPath
	}
	if ctx.Err() != nil {
		core.NoteSearchIncomplete(ctx)
		return nil, "budget-exhausted"
	}
	rctx, coverage := core.WithSearchCoverage(core.WithSearchRescue(ctx))
	rctx, gather, owner := core.WithSearchGather(rctx)
	core.NotePrivateHashes(rctx, prior)
	results, err := rs.SearchRescue(rctx, req)
	if coverage.Incomplete() || rctx.Err() != nil || err != nil {
		// An indexer was paused or did not answer: whatever came back
		// neither proves absence nor stands as the fleet's answer.
		core.NoteSearchIncomplete(ctx)
	}
	results = s.normalizeSearchResults(req, s.stripNativeLocalFiles(results))
	if rctx.Err() != nil {
		gather.MarkIncomplete()
	}
	if owner && (err == nil || len(results) > 0) {
		s.finishSearch(rctx, req, results, gather)
	}
	if rctx.Err() != nil || err != nil {
		return results, "live-partial"
	}
	if coverage.Incomplete() {
		return results, "live-complete"
	}
	s.mu.Lock()
	if write.forgotten {
		s.mu.Unlock()
		return results, "live-complete"
	}
	now := s.now()
	boundMap(s.searchCache, maxSearchCache, func(e searchCacheEntry) bool { return !now.Before(e.expires) })
	private := gather.PrivateHashes()
	s.searchCache[key] = searchCacheEntry{results: append([]core.Release(nil), results...), private: private, expires: s.now().Add(s.searchTTL()), refreshed: s.now(), req: req}
	// Merge rescued results into the primary search cache entry so Play
	// Version (Variants) and subsequent resolves see the full candidate set,
	// and the rescue's private copies even when it adds no row.
	var joined []core.Release
	if pe, ok := s.searchCache[primaryKey]; ok && !pe.forgotten {
		extra := novelReleases(pe.results, results)
		if len(extra) > 0 {
			pe.results = append(append([]core.Release(nil), pe.results...), extra...)
			if pe.completeForVersionSlots() {
				joined = extra
			}
		}
		pe.private = unionHashes(pe.private, private)
		s.searchCache[primaryKey] = pe
	}
	s.mu.Unlock()
	s.unionReleaseSet(req.ItemKey, joined)
	s.RefreshDetailVariants()
	return results, "live-complete"
}

func (s *Service) searchSeasonPacks(ctx context.Context, req core.SearchRequest, fresh bool) []core.Release {
	return s.searchRescueRows(ctx, req, fresh, "|season-packs")
}

func (s *Service) searchRescueRows(ctx context.Context, req core.SearchRequest, fresh bool, cacheSuffix string) []core.Release {
	rs, ok := s.indexer.(rescueSearcher)
	if !ok {
		return nil
	}
	write := s.beginSearchWrite(req)
	defer s.endSearchWrite(write)
	key := searchCacheKey(req) + cacheSuffix
	if !fresh {
		s.mu.RLock()
		e, ok := s.searchCache[key]
		s.mu.RUnlock()
		if ok && s.now().Before(e.expires) && e.serves(req) {
			core.NotePrivateHashes(ctx, e.private)
			return append([]core.Release(nil), e.results...)
		}
	}
	rctx, coverage := core.WithSearchCoverage(ctx)
	rctx, private := core.WithPrivateHashes(rctx)
	req.Fresh = fresh
	results, err := rs.SearchRescue(rctx, req)
	if err != nil || coverage.Incomplete() {
		core.NoteSearchIncomplete(ctx)
	}
	if err != nil && len(results) == 0 {
		return nil
	}
	results = slices.Clone(expandReleaseFallbacks(s.stripNativeLocalFiles(results)))
	for i := range results {
		if results[i].Info.Title == "" && results[i].Info.Height == 0 && results[i].Info.Source == core.SourceUnknown {
			results[i].Info = releaseparse.Parse(results[i].Name)
		}
		results[i] = withTarget(results[i], req)
	}
	s.rememberSeasonReleaseNumbers(req, results)
	if err == nil && rctx.Err() == nil && !coverage.Incomplete() {
		s.mu.Lock()
		if write.forgotten {
			s.mu.Unlock()
			return results
		}
		now := s.now()
		boundMap(s.searchCache, maxSearchCache, func(e searchCacheEntry) bool { return !now.Before(e.expires) })
		s.searchCache[key] = searchCacheEntry{results: append([]core.Release(nil), results...), private: private.Hashes(), expires: s.now().Add(s.searchTTL()), refreshed: s.now(), req: req}
		s.mu.Unlock()
		if cacheSuffix == "|rescue" {
			s.RefreshDetailVariants()
		}
	}
	return results
}

func novelReleases(existing, incoming []core.Release) []core.Release {
	seen := make(map[string]bool, len(existing))
	for _, r := range existing {
		seen[r.ID] = true
		if r.InfoHash != "" {
			seen["h:"+r.InfoHash] = true
		}
		if r.ContentID != "" {
			seen["c:"+r.ScopedContentID(r.ContentID)] = true
		}
	}
	var out []core.Release
	for _, r := range incoming {
		if seen[r.ID] || (r.InfoHash != "" && seen["h:"+r.InfoHash]) || (r.ContentID != "" && seen["c:"+r.ScopedContentID(r.ContentID)]) {
			continue
		}
		seen[r.ID] = true
		if r.InfoHash != "" {
			seen["h:"+r.InfoHash] = true
		}
		if r.ContentID != "" {
			seen["c:"+r.ScopedContentID(r.ContentID)] = true
		}
		out = append(out, r)
	}
	return out
}

// finishSearch asks the search-time cache-hint plugins about a logical
// title search its owner completed, before ranking. A candidate set reused
// from the search cache asks again: the plugin side skips, before any
// read, a title it was asked about within 30 minutes.
func (s *Service) finishSearch(ctx context.Context, req core.SearchRequest, results []core.Release, gather *core.SearchGather) {
	if f, ok := s.indexer.(interface {
		FinishSearch(context.Context, core.SearchRequest, []core.Release, *core.SearchGather)
	}); ok {
		f.FinishSearch(ctx, req, results, gather)
	}
}

// searchCached answers from the search cache unless fresh is set; cached
// reports whether the answer came from the cache. Unless an enclosing
// search owns the gather, it is one logical search and finishes as one.
func (s *Service) searchCached(ctx context.Context, req core.SearchRequest, fresh bool) (results []core.Release, cached bool, err error) {
	req.Daily = req.Daily || s.dailyShows.known(req, s.now)
	defer func() {
		if err == nil && !req.Daily {
			s.dailyShows.observe(req, results, s.now)
		}
	}()
	ctx, gather, owner := core.WithSearchGather(ctx)
	if owner {
		defer func() {
			if err == nil {
				s.finishSearch(ctx, req, results, gather)
			}
		}()
	}
	// The private copies this query saw, kept with its cached results.
	ctx, private := core.WithPrivateHashes(ctx)
	key := searchCacheKey(req)
	ls, _ := ctx.Value(liveSearchContextKey{}).(*liveSearch)
	finishLive := func(published []core.Release) { s.finishLiveSearch(ls, published) }
	early, _ := ctx.Value(searchPreparationKey{}).(*searchPreparation)
	write, refill := ctx.Value(refillSearchContextKey{}).(*searchWrite)
	if refill && ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	readCache := func() (searchCacheEntry, bool) {
		if fresh {
			return searchCacheEntry{}, false
		}
		s.mu.RLock()
		entry, ok := s.searchCache[key]
		s.mu.RUnlock()
		return entry, ok && s.now().Before(entry.expires) && entry.serves(req)
	}
	fromCache := func(entry searchCacheEntry) []core.Release {
		cached := slices.Clone(entry.results)
		core.NotePrivateHashes(ctx, entry.private)
		if entry.incomplete {
			core.NoteSearchIncomplete(ctx)
			gather.MarkIncomplete()
		} else if !entry.gapUntil.IsZero() {
			core.NoteSearchGap(ctx, entry.gapUntil)
		}
		finishLive(nil)
		return cached
	}
	usableCache := func(entry searchCacheEntry, ok bool) bool {
		if !ok || ((refill || core.CompleteDetailSearch(ctx)) && !entry.completeForVersionSlots()) {
			return false
		}
		if !entry.incomplete || core.CachedIndexerSearch(ctx) {
			return true
		}
		if entry.incompleteScope != "" && (early == nil || entry.incompleteScope != early.shareKey) {
			return false
		}
		if s.activeLiveSearch(key) != nil {
			return false
		}
		if early != nil && playbackSearch(ctx) {
			if !core.IsAutoVersionSelector(early.req.Prefer) || early.req.PreferredOnly || core.PlaybackAudioSearch(ctx).PrefersVerifiedAudio() {
				return false
			}
		}
		return early == nil || early.canUsePartial(ctx, entry.results)
	}
	entry, cacheHit := readCache()
	if usableCache(entry, cacheHit) && len(entry.results) > 0 {
		return fromCache(entry), true, nil
	}
	if core.CachedIndexerSearch(ctx) {
		if usableCache(entry, cacheHit) {
			return fromCache(entry), true, nil
		}
		if s.indexer == nil {
			return nil, true, nil
		}
		// Search the per-source caches without registering a live search or
		// joining one. A cache miss cannot establish source absence.
		searchCtx, coverage := core.WithSearchCoverage(ctx)
		results, err := s.indexer.Search(core.WithCachedIndexerSearch(searchCtx), req)
		results = s.normalizeSearchResults(req, s.stripNativeLocalFiles(results))
		incomplete, gapUntil := s.searchCoverage(coverage, results)
		// A refill can publish a complete cached answer, including an
		// empty one. Source cache misses report a gap or an error and
		// leave the configured version placeholders in place.
		if refill && err == nil {
			err = ctx.Err()
		}
		if len(results) == 0 && err == nil && (!refill || incomplete) {
			err = core.ErrForegroundOnly
		}
		if incomplete || err != nil {
			core.NoteSearchIncomplete(ctx)
			gather.MarkIncomplete()
		}
		if refill && err == nil && ctx.Err() == nil {
			s.storeSearchCacheEntry(searchCacheEntry{
				req: req, results: results, private: private.Hashes(),
				incomplete: incomplete, gapUntil: gapUntil,
			}, write)
		}
		return results, true, err
	}
	if early != nil &&
		!early.disabled && !early.refreshingProfile && !fresh && playbackSearch(ctx) && core.IsAutoVersionSelector(early.req.Prefer) &&
		(len(early.req.Exclude) > 0 || len(early.req.ExcludeReleases) > 0) {
		if live := s.activeLiveSearch(key); live != nil {
			live.mu.Lock()
			serves := (searchCacheEntry{req: live.req}).serves(req)
			live.mu.Unlock()
			if results, _, _, _ := live.snapshot(); serves && len(results) > 0 && early.canUsePartial(ctx, results) {
				early.live = live
				early.partial.Store(true)
				core.NoteSearchIncomplete(ctx)
				gather.MarkIncomplete()
				core.NotePrivate(ctx, results)
				return results, false, nil
			}
		}
	}

	if usableCache(entry, cacheHit) {
		return fromCache(entry), true, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if s.speculativeBudgetPaused(ctx) {
		finishLive(nil)
		return nil, false, errSpeculativePaused
	}
	// Keep fleet coverage separate from other searches in this Resolve.
	// An early handoff marks the caller incomplete while the fleet can
	// still finish and upgrade its cache entry.
	searchCtx, coverage := core.WithSearchCoverage(ctx)
	if ls == nil {
		share := early != nil && early.shareSearch && !early.disabled && core.SeasonLookupFrom(ctx) == nil
		shareKey := ""
		if early != nil {
			shareKey = early.shareKey
		}
		for {
			var joined bool
			ls, joined = s.startLiveSearch(req, share, shareKey, core.ExplicitPlay(ctx))
			if !joined {
				break
			}
			answer, err := early.waitForPlaySearch(ctx, ls)
			if err != nil {
				return nil, false, err
			}
			if answer != nil {
				core.NotePrivateHashes(ctx, answer.private)
				core.NotePrivate(ctx, answer.results)
				if answer.incomplete {
					core.NoteSearchIncomplete(ctx)
					gather.MarkIncomplete()
				} else if !answer.gapUntil.IsZero() {
					core.NoteSearchGap(ctx, answer.gapUntil)
				}
				return answer.results, false, nil
			}
			// The leader failed before returning any candidates. Try with
			// this caller's own context.
		}
	}
	liveOwnedByBg := false
	defer func() {
		if !liveOwnedByBg {
			finishLive(nil)
		}
	}()
	if s.indexer == nil {
		return nil, false, nil
	}
	partial := false
	req.Fresh = fresh
	if early != nil {
		if streaming, ok := s.indexer.(core.StreamingIndexer); ok {
			liveOwnedByBg = !early.disabled
			results, partial, err = early.searchLive(searchCtx, streaming, req, ls)
		} else if early.shareSearch && !early.disabled {
			liveOwnedByBg = true
			results, err = early.searchShared(searchCtx, s.indexer, req, ls)
		} else {
			results, err = s.indexer.Search(searchCtx, req)
		}
	} else if streaming, ok := s.indexer.(core.StreamingIndexer); ok {
		var streamed []core.Release
		var streamedMu sync.Mutex
		season := core.SeasonLookupFrom(ctx) != nil
		results, err = streaming.SearchWith(searchCtx, req, func(batch []core.Release) {
			batch = s.stripNativeLocalFiles(batch)
			if len(batch) == 0 {
				return
			}
			ls.add(s, batch)
			if season {
				streamedMu.Lock()
				streamed = append(streamed, batch...)
				streamedMu.Unlock()
			}
		})
		if season && ctx.Err() != nil {
			// Some wrappers discard their final answer when the episode
			// deadline hits. Keep eligible rows already delivered to us.
			streamedMu.Lock()
			results = append(results, novelReleases(results, streamed)...)
			streamedMu.Unlock()
			if len(results) > 0 {
				partial, err = true, nil
				core.NoteSearchIncomplete(ctx)
			}
		}
	} else {
		results, err = s.indexer.Search(searchCtx, req)
	}
	if err != nil {
		if errors.Is(err, core.ErrBudgetExhausted) {
			s.noteSpeculativeBudgetExhausted(ctx)
		}
		return nil, false, err
	}
	results = s.normalizeSearchResults(req, s.stripNativeLocalFiles(results))
	if partial {
		core.NoteSearchIncomplete(ctx)
		gather.MarkIncomplete()
	}
	if !liveOwnedByBg {
		incomplete, gapUntil := s.searchCoverage(coverage, results)
		published := s.publishSearchAnswer(searchCtx, ls, searchCacheEntry{
			req: req, results: results, private: private.Hashes(),
			incomplete: partial || incomplete || ctx.Err() != nil, gapUntil: gapUntil,
		})
		finishLive(published)
	}
	return results, false, nil
}

// unionHashes returns a with b's hashes it lacks, sorted.
func unionHashes(a, b []string) []string {
	out := slices.Clone(a)
	for _, h := range b {
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	slices.Sort(out)
	return out
}

// rememberSearchResults normalizes a completed fleet answer and writes the
// search cache. Used when a progressive Play start left discovery running.
func (s *Service) rememberSearchResults(req core.SearchRequest, results []core.Release) {
	results = s.normalizeSearchResults(req, s.stripNativeLocalFiles(results))
	s.storeSearchCache(req, results)
}

func filterOutPlaceholders(in []core.Release) []core.Release {
	hasPlaceholder := false
	for _, r := range in {
		if releaseparse.IsPlaceholderResult(r.Name) {
			hasPlaceholder = true
			break
		}
	}
	if !hasPlaceholder {
		return in
	}
	out := make([]core.Release, 0, len(in)-1)
	for _, r := range in {
		if !releaseparse.IsPlaceholderResult(r.Name) {
			out = append(out, r)
		}
	}
	return out
}

func (s *Service) normalizeSearchResults(req core.SearchRequest, results []core.Release) []core.Release {
	// Indexers can return the same result slice to concurrent searches.
	results = slices.Clone(filterOutPlaceholders(expandReleaseFallbacks(results)))
	for i := range results {
		if results[i].Info.Title == "" && results[i].Info.Height == 0 && results[i].Info.Source == core.SourceUnknown {
			results[i].Info = releaseparse.Parse(results[i].Name)
		}
		// Target torrents at the wanted episode here, once, so every
		// consumer (ranking, pins, the console's release memory, variants)
		// sees the same per-episode release ID.
		results[i] = withTarget(results[i], req)
	}
	s.rememberSeasonReleaseNumbers(req, results)
	return results
}

func (s *Service) storeSearchCache(req core.SearchRequest, results []core.Release) {
	s.storeSearchCacheEntry(searchCacheEntry{req: req, results: results}, nil)
}

const incompleteSearchTTL = 30 * time.Second

// searchCoverage reports whether a fleet answer is incomplete. One that
// lacks only indexers Ether refused without a request (core.NoteSearchGap)
// is not: gapUntil is when the first of them can be asked again, and the
// answer is cached like a complete one until then. One that found nothing
// stays incomplete, since a refused indexer may hold the title.
func (s *Service) searchCoverage(coverage *core.SearchCoverage, results []core.Release) (incomplete bool, gapUntil time.Time) {
	if until, gapOnly := coverage.GapOnly(); gapOnly && len(results) > 0 && until.After(s.now()) {
		return false, until
	}
	return coverage.Incomplete(), time.Time{}
}

// publishSearchAnswer returns final rows safe for public live subscribers.
// Matching Auto playback followers can still use the search answer if Parts
// publication fails because playback checks the source itself.
func (s *Service) publishSearchAnswer(ctx context.Context, ls *liveSearch, entry searchCacheEntry) []core.Release {
	// A picker refill must confirm an empty shared answer against its own
	// query before removing configured slots.
	entry.sharedSearch = ls.sharePlay
	if core.CompleteDetailSearch(ctx) {
		entry.pageGather = core.SearchGatherFrom(ctx)
	}
	if core.SeasonLookupFrom(ctx) != nil && entry.req.Type == core.TypeEpisode && entry.req.Episode > 0 {
		// Season-derived episode results are returned to the drawer without
		// publishing its final answer to the per-episode cache or live feed.
		return nil
	}
	published := s.storeSearchCacheEntry(entry, ls.write)
	if ls.sharePlay {
		private := entry
		private.results = slices.Clone(entry.results)
		ls.mu.Lock()
		ls.playAnswer = &private
		ls.mu.Unlock()
	}
	return published
}

// storeSearchCacheEntry returns the rows whose Parts are ready for readers.
func (s *Service) storeSearchCacheEntry(entry searchCacheEntry, write *searchWrite) []core.Release {
	entry.results = s.stripNativeLocalFiles(entry.results)
	if !s.publishSearchParts(s.bgCtx, entry.req.ItemKey, entry.results) {
		return nil
	}
	s.storePublishedSearchCacheEntry(entry, write)
	return entry.results
}

// storePublishedSearchCacheEntry installs rows whose Parts are already durable.
func (s *Service) storePublishedSearchCacheEntry(entry searchCacheEntry, write *searchWrite) {
	if entry.incomplete && len(entry.results) == 0 {
		return
	}
	key := searchCacheKey(entry.req)
	// A completed search adds what it found to the title's release set
	// before any reader can see the entry as complete; the stored set is
	// read first, outside the lock.
	addToSet := !entry.incomplete && entry.completeForVersionSlots() && !entry.req.ReleaseAliasesOnly
	var loadedSet *releaseSet
	if addToSet {
		loadedSet = s.preloadReleaseSet(entry.req.ItemKey, entry.results)
	}
	var setWrite core.RatingKey
	defer func() { s.queueReleaseSetWrite(setWrite) }()
	s.mu.Lock()
	if write != nil && write.forgotten {
		s.mu.Unlock()
		return
	}
	now := s.now()
	old := s.searchCache[key]
	if entry.pageGather != nil && !old.forgotten && now.Before(old.expires) &&
		old.serves(entry.req) && old.pageGather != entry.pageGather {
		s.mu.Unlock()
		return
	}
	// A shared Play search can finish after the refill confirmed the empty answer.
	if entry.emptyFromSharedSearch() && old.completeForVersionSlots() && len(old.results) == 0 && now.Before(old.expires) && old.serves(entry.req) {
		s.mu.Unlock()
		return
	}
	if entry.incomplete && (old.forgotten || (!old.incomplete && len(old.results) > 0 && now.Before(old.expires) && old.serves(entry.req))) {
		s.mu.Unlock()
		return
	}
	boundMap(s.searchCache, maxSearchCache, func(e searchCacheEntry) bool { return !now.Before(e.expires) })
	ttl := s.searchTTL()
	if entry.incomplete {
		ttl = min(ttl, incompleteSearchTTL)
	} else if len(entry.results) == 0 {
		ttl = min(ttl, freshReleaseCooloff)
	}
	if !entry.incomplete && !entry.gapUntil.IsZero() {
		ttl = min(ttl, entry.gapUntil.Sub(now))
	}
	entry.results = slices.Clone(entry.results)
	if entry.incomplete && old.incomplete && len(old.results) > 0 && now.Before(old.expires) &&
		old.serves(entry.req) && entry.serves(old.req) &&
		(old.incompleteScope == entry.incompleteScope || entry.incompleteScope == "") {
		if extra := novelReleases(entry.results, old.results); len(extra) > 0 {
			entry.results = append(entry.results, extra...)
		}
		entry.private = unionHashes(entry.private, old.private)
	}
	entry.expires, entry.refreshed = now.Add(ttl), now
	if addToSet {
		setWrite = s.addToReleaseSet(entry.req.ItemKey, entry.results, loadedSet)
	}
	s.searchCache[key] = entry
	s.mu.Unlock()
	s.notifyLiveWaiters(key)
	s.RefreshDetailVariants()
}

// rankCandidates is scoreCandidates with the owner's pinned release id
// (pinID, "" for none): the pin bypasses automatic ranking gates
// instead of the profile and identity rules, and is otherwise scored and
// traced like every other result. Interactive search reads the same trace.
func (s *Service) rankCandidates(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, profile core.QualityProfile, results []core.Release, trace *Trace, pinID string) ([]candidate, bool, error) {
	return s.rankCandidatesWith(ctx, req, sreq, profile, results, trace, pinID, rankEnv{allowReleaseTitleSync: releaseTitleLastResortAllowed(ctx, req), allowReleaseTitleWarm: releaseTitleWarmAllowed(ctx, req)})
}

// rankCandidatesLocal ranks without synchronous last-resort metadata waits
// (for pre-search fast paths, incremental search arrival, detail UI and batch
// views). When allowWarm is true, releases rejected only on title mismatch may
// still queue async background verification.
func (s *Service) rankCandidatesLocal(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, profile core.QualityProfile, results []core.Release, trace *Trace, pinID string, allowWarm bool) ([]candidate, bool, error) {
	return s.rankCandidatesWith(ctx, req, sreq, profile, results, trace, pinID, rankEnv{allowReleaseTitleWarm: allowWarm && releaseTitleWarmAllowed(ctx, req)})
}

func (s *Service) rankCandidatesWith(ctx context.Context, req core.ResolveRequest, sreq core.SearchRequest, profile core.QualityProfile, results []core.Release, trace *Trace, pinID string, env rankEnv) ([]candidate, bool, error) {
	if req.Title == nil {
		return nil, false, core.ErrNotFound
	}
	policy, err := s.compileRules(profile.ReleaseRules)
	if err != nil {
		return nil, true, err
	}
	local := core.LocalResponse(ctx)
	env.policy = policy
	env.allowReleaseTitleSync = env.allowReleaseTitleSync && !local
	env.allowReleaseTitleWarm = env.allowReleaseTitleWarm && !local
	if !local && usesPluginRanking(profile) {
		// Without a plugin host every resolve ranks without plugins.
		env.hot = s.rankingSession(ctx, req.Client)
		if env.hot != nil {
			defer env.hot.Close()
		} else {
			notePluginRankingUnavailable(ctx)
		}
	}
	env.exclusions = req.ReleaseExclusions()
	env.skipPreference, _ = ctx.Value(skipPreferenceKey{}).(string)
	env.rcfg = s.resolverCfg()
	env.lang = s.catalogLanguage()
	env.audio(profile, req)
	if env.animeIDOnly != nil {
		// Keep the viewer's plugin rules above, and use cached metadata for the final check.
		ctx = core.WithLocalResponse(ctx)
	}
	env.seaDex = s.seaDexForRank(ctx, sreq, !core.LocalResponse(ctx) && seaDexFetchAllowed(ctx, req))
	return s.rankWith(ctx, env, req, sreq, profile, results, trace, pinID)
}

// rankEnv is what ranking reads besides the results: the compiled rules,
// the hosted ranking session, resolver settings and audio languages. The
// feed evidence pass prepares it once and reuses it for every release.
type rankEnv struct {
	cacheFit               bool
	keep                   bool
	consolePin             *core.Release
	animeIDOnly            *bool // records admission without title evidence for this ranking pass
	policy                 *releasepolicy.Policy
	hot                    RankingSession
	seaDex                 *seaDexEntry
	exclusions             core.ReleaseExclusions
	skipPreference         string // a preferred release this resolve already tried
	feedRejections         map[core.RatingKey][]core.Release
	rcfg                   config.Resolver
	lang                   string
	wanted, accepted       []string
	wantedSubs             []string
	skipAutoCopyPreference bool
	allowReleaseTitleSync  bool
	allowReleaseTitleWarm  bool
	movieNameConflict      func(core.Release) bool
	// descriptorOnly ranks from each release's descriptor and the owner's
	// static rules only (rankDescriptors): no probe, subtitle, health,
	// verification, runtime or title-warm verdict, no time-dependent fact,
	// no evidence one release lends another, and no reused ranking.
	descriptorOnly bool
}

// audio fills the request's wanted and accepted audio languages.
func (env *rankEnv) audio(profile core.QualityProfile, req core.ResolveRequest) {
	env.wanted = wantedAudio(profile, req.User, env.lang)
	env.accepted = acceptedAudio(profile, req.User, env.lang, req.Title)
	env.wantedSubs = wantedSubtitles(req.User)
}

// rankWith is rankCandidates with its environment already prepared.
func (s *Service) rankWith(ctx context.Context, env rankEnv, req core.ResolveRequest, sreq core.SearchRequest, profile core.QualityProfile, results []core.Release, trace *Trace, pinID string) ([]candidate, bool, error) {
	if req.Title == nil {
		return nil, false, core.ErrNotFound
	}
	env.keep = core.KeepWork(ctx)
	sreq = s.withAnimeNames(ctx, sreq, req.Title)
	sreq.Daily = sreq.Daily || s.dailyShows.known(sreq, s.now)
	results = routedReleases(ctx, results)
	sreq = s.withBroadcastEpisodes(ctx, sreq, results)
	if only, _ := ctx.Value(streamingVersionKey{}).(bool); only {
		results = streamingVersionReleases(results)
	}
	if !env.descriptorOnly {
		env.movieNameConflict = s.movieTitleCheck(ctx, req.Title, sreq)
	}
	if !core.LocalResponse(ctx) {
		s.prepareSeriesYears(ctx, req.Title, sreq, results)
		s.prepareTitleIDVerifications(ctx, req.Title, sreq, env.lang, results)
	}
	traceBase, traceRouting := 0, ""
	if trace != nil {
		traceBase = len(trace.Candidates)
		traceRouting = trace.Routing
	}
	cands, clientRejected, titleRej, err := s.rankPass(ctx, env, req, sreq, profile, results, trace, pinID)
	if err != nil {
		return nil, clientRejected, err
	}
	// Last resort only: run bounded independent TMDB verification when normal
	// ranking found nothing playable and candidates were rejected for title
	// mismatch alone. Plays with any acceptable candidate pay zero TMDB cost.
	if len(cands) == 0 && len(titleRej.playable) > 0 && env.allowReleaseTitleSync {
		if s.prepareReleaseTitlesLastResort(ctx, req.Title, sreq, titleRej.playable) {
			if trace != nil {
				trace.Candidates = trace.Candidates[:traceBase]
				trace.Routing = traceRouting
			}
			cands, clientRejected, titleRej, err = s.rankPass(ctx, env, req, sreq, profile, results, trace, pinID)
			if err != nil {
				return nil, clientRejected, err
			}
		}
	}
	if len(titleRej.identity) > 0 && env.allowReleaseTitleWarm {
		s.queueReleaseTitleWarm(req.Title, sreq, titleRej.identity)
	}
	return cands, clientRejected, nil
}

func onlyUncachedOrDead(cands []candidate, tr *Trace) bool {
	sawUncached := false
	for _, c := range cands {
		if c.trace < 0 || c.trace >= len(tr.Candidates) {
			continue
		}
		ct := &tr.Candidates[c.trace]
		if !ct.Attempted || !ct.Rejected {
			continue
		}
		switch {
		case ct.err != nil && errors.Is(ct.err, core.ErrNotCached) && protocolOf(c.rel) == core.ProtocolTorrent:
			sawUncached = true
		case errors.Is(ct.err, core.ErrDebridAddPaced), debrid.IsListLookupDeferred(ct.err), errors.Is(ct.err, core.ErrWrongContent), errors.Is(ct.err, core.ErrReleaseIdentity), ct.err == nil, permanentFailure(ct.err):
		default:
			return false
		}
	}
	return sawUncached
}

func (s *Service) rankRejection(ctx context.Context, env rankEnv, key core.RatingKey, rel core.Release) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, blocked := s.titleBlocks[key][rel.ID]; blocked {
		return "Blocked for this title by the owner"
	}
	rejections := s.rejections[key]
	if env.feedRejections != nil {
		rejections = env.feedRejections[key]
	}
	old := releaseRejection(rejections, rel)
	if old.RuntimeRejection != "" {
		if env.descriptorOnly || core.CanReprobeRuntime(ctx, key, old) {
			// A probe's verdict; admission still applies it.
			return ""
		}
		return old.RuntimeRejection
	}
	if old.ID != "" {
		return "Blocked for this title by the owner"
	}
	return ""
}

type autoVersionResolveKey struct{}

// autoRankUsesMeasuredHeight reports whether ranking should replace a
// release's title-parsed height with a cached non-estimated probe's video
// dimensions. Auto playback and cache-fit admission compare actual stream
// dimensions so mislabeled low-resolution copies do not outrank real higher
// tiers. Version-menu slot building and explicit version-slot admission keep
// title-advertised slot identity so a header-probed version offer stays in
// its configured slot.
func autoRankUsesMeasuredHeight(ctx context.Context, env rankEnv, menu bool, req core.ResolveRequest) bool {
	if env.cacheFit {
		return true
	}
	if menu {
		return false
	}
	if auto, ok := ctx.Value(autoVersionResolveKey{}).(bool); ok {
		return auto
	}
	return core.IsAutoVersionSelector(req.Prefer)
}

func (s *Service) rankPass(ctx context.Context, env rankEnv, req core.ResolveRequest, sreq core.SearchRequest, profile core.QualityProfile, results []core.Release, trace *Trace, pinID string) ([]candidate, bool, releaseTitleRejections, error) {
	var titleRej releaseTitleRejections
	t := req.Title
	if t == nil {
		return nil, false, titleRej, core.ErrNotFound
	}
	videoOff, remoteCap := s.transcodeSettingsFor(req.Client)
	if videoOff && req.Client.Download && req.Client.DownloadSourceMaxHeight > 0 {
		req.Client.NoVideoTranscode = true
	}
	menu, _ := ctx.Value(versionMenuKey{}).(bool)
	effectiveThreeD := releaseparse.EffectiveThreeDMode(profile.ThreeDMode, req.Client)
	var rankKey [32]byte
	var reuseRanking bool
	if !env.descriptorOnly && !env.cacheFit && !req.Client.NoDeviceFit && env.animeIDOnly == nil && effectiveThreeD == core.ThreeDOff && len(results) > 0 && (menu || playbackSearch(ctx) && !channelAvailabilityCheck(ctx) && !core.DiscNavigation(ctx)) {
		rankKey, reuseRanking = s.versionRankingKey(req, sreq, profile, pinID)
	}
	if menu && reuseRanking && ctx.Value(usenetRoutingKey{}) == nil {
		if ranked, ok := s.readVersionRanking(rankKey, results); ok {
			return rankDevicePlayback(ranked, env.rcfg.PreferDirectVersions, pinID, true, nil, mobileAuto(req.Client)), false, titleRej, nil
		}
	}
	policy, hot, rcfg, wanted, accepted := env.policy, env.hot, env.rcfg, env.wanted, env.accepted
	copyFirst := !env.skipAutoCopyPreference && !videoOff && !menu && pinID == "" && foregroundVideoCopy(ctx, req, rcfg.PreferDirectVersions)
	sourceDecision, hasSourceDecision := core.PlaybackSourceDecision(ctx)
	captureRanking := reuseRanking && !menu && !env.skipAutoCopyPreference && !copyFirst && env.hot == nil && env.skipPreference == "" && ctx.Value(usenetRoutingKey{}) == nil &&
		!core.PlaybackAudioSearch(ctx).HasEvidence()
	deviceCaps, deviceRemoteCap := devicePlaybackCaps(req.Client, remoteCap, videoOff)
	if !req.Client.Download && core.IsAutoVersionSelector(req.Prefer) && req.Client.PreferredSourceHeight >= 720 {
		// Judge Auto copy at the requested output limits. Keep decoder-only
		// compatibility for explicit versions.
		deviceCaps, deviceRemoteCap = req.Client, remoteCap
		if deviceCaps.MaxHeight == 0 || req.Client.PreferredSourceHeight < deviceCaps.MaxHeight {
			deviceCaps.MaxHeight = req.Client.PreferredSourceHeight
		}
	}
	var copyOptions *core.DecideOptions
	var sourceMaxWidth, sourceMaxHeight int
	if hasSourceDecision && sourceDecision.Options.AllowStreamSizeLimit && !menu && core.IsAutoVersionSelector(req.Prefer) {
		// A MediaBrowser preset constrains video copy by both dimensions,
		// even if the source is already below the preset bitrate.
		copyOptions = &sourceDecision.Options
		sourceMaxWidth, sourceMaxHeight = copyOptions.MaxWidth, copyOptions.MaxHeight
		// An output box is specific to this playback, so rankings with it
		// cannot be reused for the unbounded version menu.
		captureRanking = captureRanking && sourceMaxWidth == 0 && sourceMaxHeight == 0
	}
	if copyFirst {
		deviceCaps, deviceRemoteCap = req.Client, remoteCap
		if deviceCaps.DeviceMaxHeightCaptured && deviceCaps.DeviceMaxHeight > 0 &&
			(deviceCaps.MaxHeight == 0 || deviceCaps.DeviceMaxHeight < deviceCaps.MaxHeight) {
			deviceCaps.MaxHeight = deviceCaps.DeviceMaxHeight
		}
		if height := req.Client.PreferredSourceHeight; height >= 720 && (deviceCaps.MaxHeight == 0 || height < deviceCaps.MaxHeight) {
			deviceCaps.MaxHeight = height
		}
		opts := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
		if hasSourceDecision {
			opts = sourceDecision.Options
		}
		if req.Client.Protocol == "stremio" && opts.Protocol == "" {
			opts.Protocol = core.ProtocolHTTP
		}
		copyOptions = &opts
	}
	ids := make([]string, len(results))
	targeted := make([]core.Release, len(results))
	for i, r := range results {
		ids[i] = r.ID
		targeted[i] = withTarget(r, sreq)
	}
	verifiedIDs := map[string]bool{}
	if !env.descriptorOnly {
		verifiedIDs = s.verifiedReleases(ctx, targeted)
	}
	var subtitles map[string]bool
	if rcfg.HardSubtitles != "allow" && !env.descriptorOnly {
		subtitleIDs := ids
		if sreq.Type == core.TypeEpisode {
			// The candidate loop narrows season packs to episode identities before
			// checking subtitles. Read verdicts for those same identities.
			subtitleIDs = make([]string, len(results))
			for n, rel := range targeted {
				subtitleIDs[n] = rel.ID
			}
		}
		subtitles = s.subtitleVerdicts(ctx, subtitleIDs)
	}
	// One instant ages every candidate. Reading the clock per release made
	// identical releases differ by the nanoseconds between their scores, so
	// ties broke on scoring order and clock resolution (a single tick on
	// Windows) instead of on the ranking.
	now := s.now()
	rc := s.rankContext(profile, t, rcfg, now)
	s.cfgMu.RLock()
	directAccounts := s.directSourceAccounts
	s.cfgMu.RUnlock()
	original := titleOriginalLanguage(t)
	preferOriginal := original != "" && releasepolicy.PrefersOriginalAudio(profile, req.User)
	var cands []candidate
	prepared, _ := ctx.Value(preparedVideoKey{}).(preparedVideo)
	clientRejected := false
	identity := s.localEpisodeIdentity(ctx, t, sreq, results)
	namesake := sreq.Type == core.TypeEpisode && (identity.shared(sreq) || s.hasSeriesNamesake(ctx, t, sreq))
	var movieLangs []string
	var movieOrig string
	if sreq.Type == core.TypeMovie {
		movieLangs, movieOrig = movieTargetLanguages(profile, wanted, t)
	}

	type rankInput struct {
		rel            core.Release
		request        core.SearchRequest
		seasonEvidence bool
		identityReason string
		identityEv     string
		metadata       releaseIdentityCheck
	}
	inputs := make([]rankInput, len(results))
	corroborated := false
	publication := releasepolicy.MoviePublicationFor(t, now)
	for i, rel := range results {
		if sreq.Type == core.TypeMovie {
			rel = withMovieSourceIdentity(rel)
		}
		if reason := publication.Reject(rel); reason != "" {
			inputs[i] = rankInput{identityReason: reason}
			continue
		}
		if !env.descriptorOnly {
			rel = s.applyVerifiedTitleIDsFor(env.keep, rel, t, sreq)
		}
		candReq, seasonEvidence, seasonTitle := identity.seasonRequest(rel, t, sreq)
		var anime *animeReleaseIdentity
		if candReq.AnimeNames() != nil {
			identified := identifyAnimeRelease(ctx, rel, candReq)
			rel.Info = identified.info
			rel = identified.targetRelease(rel, candReq)
			anime = &identified
		} else {
			rel = withTarget(rel, candReq)
		}
		rel = withSeasonShowTitle(rel, candReq, seasonTitle)
		if sreq.Type == core.TypeMovie && rel.Target != nil {
			rel.Target.WantedLanguages = movieLangs
			rel.Target.OriginalLanguage = movieOrig
		}
		in := rankInput{rel: rel, request: candReq, seasonEvidence: seasonEvidence}
		if s.ExecutableRelease(rel) {
			in.identityReason = core.ReasonNotMediaFile
		} else if nonVideoRelease(rel, t, sreq) {
			in.identityReason = ReasonNotAVideoFile
		} else {
			in.identityReason = identity.reject(rel, t, candReq)
			in.identityEv = identity.evidenceAfterCheck(rel, t, candReq, in.identityReason)
			if in.identityReason == "" {
				in.metadata = s.checkReleaseIdentityEnv(env, rel, t, candReq, anime)
				// A corroborated match keeps a known namesake ambiguous even
				// when the matching copy fails a playback or profile gate.
				corroborated = corroborated || namesake && in.identityEv != "" && in.metadata.reason == "" && !in.metadata.idOnly
			}
		}
		inputs[i] = in
		targeted[i] = rel
	}
	pool := make([]core.Release, 0, len(targeted)+len(results))
	for i, input := range inputs {
		if input.identityReason == core.ReasonNotMediaFile {
			continue
		}
		pool = append(pool, input.rel, results[i])
	}
	if !env.descriptorOnly {
		ctx = s.withProbePage(ctx, pool)
	}
	var playbackHistory slowPlaybackHistory
	if !env.descriptorOnly && !env.cacheFit && !req.Client.Download && req.Client.BroadcastBitrateKbps == 0 {
		playbackHistory = s.slowPlaybackHistory(ctx, t.Key, targeted, now)
	}
	var matched []core.Release
	anyProbedAudio := false
	for i := range inputs {
		in := &inputs[i]
		rel := in.rel
		if in.identityReason == "" {
			switch {
			case namesake && in.identityEv == "" && episodeNamesakeConflict(rel, t, sreq):
				in.identityReason = identityAmbiguousReason("conflicting namesake audio/region", sreq, identity.animeIdentifiesTarget(t, sreq), true)
			case corroborated && episodeSeriesYearFor(rel, t, sreq) == 0 && in.identityEv == "":
				in.identityReason = identityAmbiguousReason("shared series title (name only)", sreq, identity.animeIdentifiesTarget(t, sreq), true)
			}
		}
		if in.identityReason != "" || in.metadata.reason != "" || in.metadata.idOnly {
			continue
		}
		matched = append(matched, rel)
		raw := results[i]
		if !env.descriptorOnly && !anyProbedAudio && (env.skipPreference == "" || raw.ID != env.skipPreference) {
			probe, ok := s.probedMediaIn(ctx, raw)
			if prepared.releaseID != "" && raw.ID == prepared.releaseID {
				probe, ok = prepared.info, true
			}
			anyProbedAudio = ok && slices.ContainsFunc(probe.Streams, func(stream core.StreamInfo) bool { return stream.Type == "audio" })
		}
	}
	upscales := discEvidence(matched)
	isAnime := t.IsAnime()
	addon := core.SingleOnDemandAddon(matched)
	inferAddonOrder := addon != "" && !directAccounts
	if env.descriptorOnly {
		// Evidence one release lends another changes when the set grows.
		upscales, inferAddonOrder = upscaleEvidence{}, false
	}
	if inferAddonOrder {
		rc.addonOrder = map[string]bool{addon: true}
	}
	// Owner profiles can still use SD fallbacks. This guard applies only
	// when the download's explicit device limit is the active ceiling.
	explicitDownloadCeiling := req.Client.Download && req.Client.ExplicitMaxHeight &&
		req.Client.MaxHeight > 0 && profile.MaxHeight == req.Client.MaxHeight
	aboveCeiling := explicitDownloadCeiling && slices.ContainsFunc(matched, func(rel core.Release) bool {
		return rel.Info.Height > profile.MaxHeight
	})
	namedUnknownHeight := false
	langActive := viewerLanguageActiveFor(wanted, profile, t)
	prefLang := profilePreferredLanguage(profile)
	route, _ := ctx.Value(usenetRoutingKey{}).(*usenetRouting)
	qualityComparison := route != nil && route.qualityFallback != nil
	autoMeasuredHeight := autoRankUsesMeasuredHeight(ctx, env, menu, req)
	for ri, rel := range results {
		if env.skipPreference != "" && rel.ID == env.skipPreference {
			// The preference attempt already traced this release.
			continue
		}
		pinned := (pinID != "" && rel.ID == pinID) || (env.consolePin != nil && sameConsoleSource(rel, *env.consolePin))
		if reason := inputs[ri].identityReason; reason == releasepolicy.PostedBeforeScreening || reason == releasepolicy.PostedBeforeHomeRelease {
			if trace != nil {
				ct := pinCandidateTrace(rel)
				ct.Rejected, ct.Reason, ct.Pinned = true, reason, pinned
				trace.Candidates = append(trace.Candidates, ct)
			}
			continue
		}
		if pinned {
			if _, reason := releaseparse.BroadcastMatch(rel, sreq); reason != "" {
				if trace != nil {
					ct := pinCandidateTrace(rel)
					ct.Rejected, ct.Reason = true, reason
					trace.Candidates = append(trace.Candidates, ct)
				}
				continue
			}
		}
		if pinned && inputs[ri].identityReason != core.ReasonNotMediaFile {
			tr := -1
			if trace != nil {
				tr = len(trace.Candidates)
				trace.Candidates = append(trace.Candidates, pinCandidateTrace(rel))
			}
			probe, probed := core.MediaInfo{}, false
			if !env.descriptorOnly {
				probe, probed = s.probedMediaIn(ctx, rel)
			}
			cands = append(cands, candidate{rel: rel, media: probe, videoProbed: probed && probe.Video() != nil, trace: tr, verified: verifiedIDs[rel.ID], langOK: true})
			continue
		}
		in := &inputs[ri]
		rel, candidateReq, seasonEvidence := in.rel, in.request, in.seasonEvidence
		identityEv := in.identityEv
		ct := CandidateTrace{origin: rel.Origin, IndexerID: rel.IndexerID, ReleaseID: rel.ID, Name: rel.Name, Indexer: rel.Indexer, Size: rel.Size, Height: rel.Info.Height, localFile: rel.GrantedLocalFile(), src: sourceOf(rel)}
		if rel.Target != nil {
			ct.PackID = rel.Target.PackID
		} else if rel.Info.FullSeason && (rel.Protocol == core.ProtocolTorrent || rel.Protocol == core.ProtocolUsenet) &&
			candidateReq.Type == core.TypeEpisode && candidateReq.Episode > 0 &&
			!candidateReq.ReleaseNumberingKnown && len(core.EpisodeAliases(candidateReq)) == 0 {
			// Keep the historical per-episode trace ID for a rejected pack.
			ct.PackID = rel.ID
			ct.ReleaseID = core.TargetReleaseID(rel.ID, core.ReleaseTarget{Season: candidateReq.Season, Episode: candidateReq.Episode})
		}
		if in.identityReason == core.ReasonNotMediaFile {
			ct.Rejected, ct.Reason, ct.Pinned = true, core.ReasonNotMediaFile, pinned
			if trace != nil {
				trace.Candidates = append(trace.Candidates, ct)
			}
			continue
		}
		if !s.ChannelSourceAllowed(ctx, sizedForEpisode(rel), req.Client, t) {
			clientRejected = true
			ct.Rejected, ct.Reason = true, "source exceeds channel delivery budget"
			if trace != nil {
				trace.Candidates = append(trace.Candidates, ct)
			}
			continue
		}
		// Catalogue language is applied here, after the search cache.
		// The cache stores indexer results only; it does not freeze a
		// previous title's original language or a custom-format guess.
		policyContext := releasepolicy.Context{OriginalLanguage: titleOriginalLanguage(t)}
		if hot != nil {
			policyContext.ExternalMatch = func(r core.Release, c core.ReleaseCondition) (bool, bool) {
				return hot.Match(r, c, verifiedIDs[r.ID])
			}
		}
		preferred := req.Prefer != "" && rel.ID == req.Prefer
		preferLocal := rel.GrantedLocalFile()
		probe, probed := core.MediaInfo{}, false
		if !env.descriptorOnly {
			probe, probed = s.probedMediaIn(ctx, rel)
			if prepared.releaseID != "" && rel.ID == prepared.releaseID {
				probe, probed = prepared.info, true
			}
		}
		if autoMeasuredHeight && probed && !probe.Estimated {
			if v := probe.Video(); v != nil {
				if tier := core.ResolutionTier(v.Width, v.Height); tier > 0 {
					if !env.cacheFit && tier != rel.Info.Height {
						// Keep version-menu slot picks on title-advertised tiers
						// instead of reusing an Auto probe-adjusted ranking.
						captureRanking = false
					}
					rel.Info.Height = tier
					ct.Height = tier
					if env.cacheFit {
						rel.Info.VideoCodec = v.Codec
						rel.Info.DolbyVision = v.DolbyVision
						rel.Info.HDR10 = v.ColorTransfer == "smpte2084" || v.ColorTransfer == "arib-std-b67"
						if v.DolbyVision {
							rel.Info.HDR10 = transcode.HasHDR10Base(v, core.ClientCaps{HDR10: true})
						}
					}
				}
			}
		}
		if rel.Info.Stereo3D == "" || probed {
			rel.Info.Stereo3D = releaseparse.StereoLayout(rel, "", probe)
		}
		isStereo := releaseparse.IsStereo(rel.Info.Stereo3D)
		explicitVersion := req.PreferredOnly && req.Prefer == rel.ID && req.Client.BroadcastBitrateKbps == 0 && !core.AutomaticVersion(ctx)
		autoStereo := releaseparse.AutoStereo(rel.Info.Stereo3D, profile.ThreeDMode, req.Client)
		if isStereo && !menu && !explicitVersion && !autoStereo {
			captureRanking = false // the menu must retain this release
			ct.Rejected, ct.Reason = true, "3D copies require Play Version"
			if trace != nil {
				trace.Candidates = append(trace.Candidates, ct)
			}
			continue
		}
		probedLangs := releasepolicy.ProbedAudioLanguages(probe.Streams)
		langRel := withProbedAudioLanguages(rel, probedLangs)
		policyResult := policy.Evaluate(langRel, policyContext)
		hardSubbed := subtitles[rel.ID] || releaseparse.HardSubbed(rel.Name)
		if rcfg.HardSubtitles != "allow" && hardSubbed {
			policyResult.Fallback += 100
		}
		ruleFallback := policyResult.Fallback
		unverifiedLangs, audioUnverified := classifyAudioVerification(policy, policyContext, &policyResult, profile, t, langRel)
		if (env.cacheFit || env.descriptorOnly) && audioUnverified {
			// Unknown audio can fit; a probe later verifies it, which must
			// not move a descriptor-ranked release either. Preserve actual rule fallbacks, while
			// omitting the ordering penalty used to ration normal probes.
			policyResult.Fallback = ruleFallback
		}
		if len(profile.ReleaseRules) > 0 {
			ct.Preferences = &policyResult
		}
		if env.animeIDOnly != nil {
			*env.animeIDOnly = false
		}
		var reason string
		titleRejection := s.rankRejection(ctx, env, t.Key, rel)
		if qualityComparison && !menu && !explicitVersion && rel.Info.ResolutionTier() < profile.MinHeight {
			reason = ReasonBelowProfileMinResolution
		} else if effectiveThreeD == core.ThreeDRequire && !isStereo && !menu && !explicitVersion {
			reason = "profile requires 3D"
		} else if env.exclusions.MatchesContent(rel) || keptExcluded(ctx, rel) || core.PlaybackAudioSearch(ctx).KnownWrong(rel) {
			reason = "excluded (already tried)"
		} else if rcfg.HardSubtitles == "exclude" && hardSubbed {
			reason = "blocked hardcoded subtitles"
		} else if titleRejection != "" {
			reason = titleRejection
		} else if in.identityReason != "" {
			reason = in.identityReason
		} else if policyResult.Rejected {
			reason = audioAbsentPolicyReason(policy, policyContext, langRel, policyResult)
		} else {
			reason = s.rejectReasonFor(ctx, rel, t, candidateReq, profile, rcfg, req.Client, preferred, req.User, probedLangs, env, &in.metadata)
			if strings.HasPrefix(reason, "audio is not in the profile's language (") {
				clientRejected = true
				reason = "audio language absent: " + reason
			}
		}
		videoPenalty, audio, native := 0, audioUnknown, false
		if !req.Client.NoDeviceFit && (reason == "" || (videoOff && reason == ReasonAboveProfileMaxResolution)) &&
			(env.cacheFit || autoStereo || videoOff || rcfg.PreferDirectVersions != "off" || menu || captureRanking || copyOptions != nil || req.Client.PreferredSourceHeight >= 720) {
			videoPenalty, audio, native = releaseDevicePenalties(rel, t, deviceCaps, deviceRemoteCap, probe, probed, rcfg.PreferDirectVersions != "off", wanted, copyOptions)
			// The original-file route needs probed media. A matching declaration
			// keeps an estimated release eligible until those facts are available.
			originalPendingProbe := (!probed || probe.Estimated) && sourceDecision.Options.DirectPlay &&
				deviceCaps.OriginalSourceVideoCandidate(rel.Info.Container, rel.Info.VideoCodec)
			velaCompatibility := req.Client.Protocol == "vela" && sourceDecision.Compatibility != nil && !originalPendingProbe
			decoderCompatibility := copyFirst && sourceDecision.VideoCompatible != nil
			directCheck := reason == "" && sourceDecision.DirectPlayCheck != nil
			if directCheck || videoPenalty == 0 && (velaCompatibility || decoderCompatibility) {
				facts := probe
				if !probed && (rel.Info.DolbyVision || rel.Info.HDR10 || rel.Info.VideoCodec != "") {
					facts = estimateVariantInfo(t, sizedForEpisode(rel), wanted)
				}
				var directRejection string
				var checked bool
				if directCheck {
					directRejection, checked = sourceDecision.DirectPlayCheck(facts, rel, deviceCaps)
				}
				if checked && directRejection != "" && !probed && rel.Info.Container == "" {
					// An estimated container defaults to MKV. Probe the source
					// before treating that guess as a direct-play rejection.
					videoPenalty, audio, native = 0, audioUnknown, false
				} else if checked && directRejection != "" {
					videoPenalty = max(2, videoPenalty)
					ct.CompatibilityReason = directRejection
				} else if checked {
					videoPenalty, audio, native = 0, audioCopies, true
				} else if v := facts.Video(); v != nil && videoPenalty == 0 {
					needsEncode := decoderCompatibility && !sourceDecision.VideoCompatible(facts, deviceCaps)
					if !needsEncode && velaCompatibility {
						d := sourceDecision.Compatibility(facts, &core.Resolution{Title: t.Key, Release: rel, HealthVerified: verifiedIDs[rel.ID]}, deviceCaps)
						native = d.Kind == core.DecisionDirectPlay
						needsEncode = d.Kind == "" || d.EncodesVideo(facts)
					}
					if needsEncode {
						videoPenalty = 2 + oversizedVideo(v.Height, deviceCaps.MaxHeight, facts.BitrateKbps, deviceCaps.MaxBitrateKbps)
					}
				}
			}
			if (videoOff || autoStereo && !explicitVersion) && videoPenalty > 0 && !menu {
				reason = ReasonNeedsVideoTranscode
			}
		}
		if reason != "" {
			if strings.HasPrefix(reason, "title mismatch") && s.releaseTitleIDs != nil && t != nil && sreq.IDs != (core.IDs{}) && (sreq.Type == core.TypeEpisode || sreq.Type == core.TypeMovie) {
				if s.titleMismatchIdentityOnly(env.keep, rel, t, sreq, env.lang) {
					titleRej.identity = append(titleRej.identity, rel)
					if s.titleMismatchPolicyOK(rel, t, profile, rcfg, req, preferred) {
						titleRej.playable = append(titleRej.playable, rel)
					}
				}
			}
			if strings.HasPrefix(reason, "release preference:") || strings.HasPrefix(reason, "audio language absent:") || strings.HasPrefix(reason, "audio language unverified:") {
				clientRejected = true
			}
			ct.Rejected = true
			switch reason {
			case ReasonAboveProfileMaxResolution, ReasonAboveClientMaxResolution, ReasonBelowProfileMinResolution, ReasonNeedsVideoTranscode, reasonDolbyVision, reasonHDR, "video codec unsupported by client", "quality excluded by imported profile", "source recently failed health check; retrying later",
				"dub audio does not match the original or preferred languages",
				// Size ranges are per profile: a remux too large for a
				// download or mobile profile still plays for others.
				"size too small for runtime", "size too large for runtime":
				clientRejected = true
			case "cam not allowed", "screener not allowed":
				// Another profile may allow pre-release copies. When none
				// do, the title is unavailable for everyone.
				if s.profileAllowsCam() {
					clientRejected = true
				}
			}
			ct.Reason = reason
			if reason == deferredAnimeEpisode {
				ct.Reason, ct.animeDeferred = "episode title mismatch", true
			}
			if reason == ReasonBelowProfileMinResolution && rel.Info.Height == 0 && floorHeight(rel.Info) > 0 {
				ct.CompatibilityReason = fmt.Sprintf("height unknown; conservative %dp floor assumed", floorHeight(rel.Info))
			}
			if trace != nil {
				trace.Candidates = append(trace.Candidates, ct)
			}
			continue
		}
		if env.movieNameConflict != nil && env.movieNameConflict(rel) {
			if trace != nil {
				ct.Rejected = true
				ct.Reason = formatTitleMismatch(rel.Info.Title, expectedTitlesFor(t, candidateReq))
				trace.Candidates = append(trace.Candidates, ct)
			}
			continue
		}
		langOK := audioAcceptable(langRel.Info, rel.SourceLanguage, accepted, t)
		localFirst := preferLocal && ruleFallback == 0 && (langOK || audioUnverified)
		var langMatch viewerLanguageMatch
		if langOK {
			langMatch = matchViewerLanguageFor(langRel.Info, rel.SourceLanguage, wanted, profile, t)
		}
		langRank := 0
		if langMatch.Matched {
			langRank = langMatch.Rank + 1
		}
		hasSubs := releaseHasWantedSubtitles(rel, probe, probed, env.wantedSubs)
		subtitlesMissing := probed && !probe.Estimated && !probe.StreamListIncomplete && len(env.wantedSubs) > 0 && !hasSubs
		trackPreference := candidateTrackPreference(langRel, probe, probed, probedLangs, anyProbedAudio, t, original, wanted, prefLang, preferOriginal, langActive, inferAddonOrder, langMatch)
		// audioKnownWrong: the release declares its audio languages and the
		// wanted one is not among them (an untagged release is not known wrong).
		audioKnownWrong := false
		if preferOriginal {
			audioKnownWrong = trackPreference == 0 && len(langRel.Info.Languages) > 0
		} else if langActive && !inferAddonOrder && len(wanted) > 0 &&
			(prefLang != "" || anyProbedAudio && titleOriginalLanguage(t) != "") {
			audioKnownWrong = !langMatch.Matched && len(langRel.Info.Languages) > 0
		}
		lowBitrate := belowBitrateFloor(sizedForEpisode(rel), t)
		upscaled := upscales.isUpscale(rel, isAnime)
		yearGuessed := seriesYearGuessed(rel, t, sreq)
		facts := formatFacts{upscaled: upscaled, lowBitrate: lowBitrate, viewerLanguage: langMatch, originalLanguage: titleOriginalLanguage(t), viewerSubs: hasSubs, yearDiffers: yearGuessed, pastRetention: !env.descriptorOnly && s.pastRetention(rel, now)}
		sc, err := s.scoreRelease(rel, profile, req.Client, t, policyResult, facts)
		if errors.Is(err, errFormatTimeout) {
			// One (possibly hostile) release name must not fail the whole
			// resolution; it only loses its own place in the ranking.
			clientRejected = true
			ct.Rejected = true
			ct.Reason = err.Error()
			if trace != nil {
				trace.Candidates = append(trace.Candidates, ct)
			}
			continue
		}
		if err != nil {
			return nil, clientRejected, titleRej, err
		}
		ct.CustomFormats = sc.matches
		// Imported packs use -10000 (TRaSH) or -999999 (Dictionarry)
		// for forbidden formats. They remain hard vetoes even if another
		// matching format would offset the penalty.
		blocked := false
		for _, match := range sc.matches {
			if core.CountsTowardMinimum(match.ID) && match.Score <= -10000 {
				ct.Rejected, ct.Reason = true, "blocked custom format: "+match.Name
				blocked = true
				break
			}
		}
		if blocked {
			clientRejected = true
			if trace != nil {
				trace.Candidates = append(trace.Candidates, ct)
			}
			continue
		}
		addonOrdered := rc.addonOrder[rel.IndexerID]
		addonPos := 0
		if addonOrdered {
			addonPos = rel.SourceOrder
			if addonPos <= 0 {
				addonPos = ri + 1
			}
		}
		belowScore := !addonOrdered && profile.MinCustomFormatScore != nil && sc.counted < *profile.MinCustomFormatScore
		belowQuality := (env.cacheFit || !localFirst) && !addonOrdered && belowPreferredQuality(rel.Info, profile)
		if belowScore {
			ct.MinimumFormatScore = profile.MinCustomFormatScore
			ct.Reason = fmt.Sprintf("Best available — below this profile's minimum (score %d of %d)", sc.counted, *profile.MinCustomFormatScore)
		} else if belowQuality {
			ct.Reason = "Best available — below this profile's preferred quality"
		}
		ct.CompatibilityReason = sc.compat
		if addonOrdered {
			ct.CustomFormats = nil
			rel.Score = 0
			ct.Score = 0
			if rel.Indexer != "" {
				ct.Route = fmt.Sprintf("add-on order #%d from %s", addonPos, rel.Indexer)
			} else {
				ct.Route = fmt.Sprintf("add-on order #%d", addonPos)
			}
		} else {
			rel.Score = float64(sc.total)
			ct.Score = rel.Score
		}
		verified := verifiedIDs[rel.ID]
		if verified {
			ct.CompatibilityReason = strings.TrimSpace(sc.compat + "; source recently verified playable")
			ct.CompatibilityReason = strings.TrimPrefix(ct.CompatibilityReason, "; ")
		}
		ct.AudioUnverified = audioUnverified
		if core.IsAutoVersionSelector(req.Prefer) && !addonOrdered {
			ct.hybridDV = (profile.AllowHDR || profile.AllowDolbyVision) && hasHybridDolbyVision(rel.Name, probe, probed)
			if videoPenalty == 0 && deviceHDRSourcePreference(req.Client, profile) {
				ct.rangeFit = deviceRangeFit(rel, t, deviceCaps, probe, probed, profile, ct.hybridDV)
			}
		}
		tr := -1
		if trace != nil {
			trace.Candidates = append(trace.Candidates, ct)
			tr = len(trace.Candidates) - 1
		}
		sized := sizedForEpisode(rel)
		bandwidth, delivery, bandwidthReason := s.deliveryFitReason(sized, req.Client, t)
		baseBandwidth := bandwidth
		slowness := playbackHistory.penalty(rel)
		var deliveryDemotion core.AutoSelectionReason
		if !req.Client.NoDeviceFit && req.Client.Protocol == "vela" && !req.Client.Download && !req.Client.NoPlaybackTelemetry {
			baseBandwidth = sourceBandwidthFit(sized, req.Client, t)
			if bandwidth < 0 && baseBandwidth >= 0 {
				deliveryDemotion = core.AutoSourceDelivery
			}
			fit := applyClientDeliveryFit(bandwidth, releaseBitsPerSecond(sized, t), req.ClientDeliveryBudgetKbps)
			if fit < bandwidth {
				deliveryDemotion = core.AutoConnectionEstimate
			}
			bandwidth = fit
		}
		if trace != nil {
			note := func(n string) {
				trace.Candidates[tr].CompatibilityReason = strings.TrimPrefix(trace.Candidates[tr].CompatibilityReason+"; "+n, "; ")
			}
			if !addonOrdered {
				switch {
				case upscaled:
					note("presumed upscale: ranked one resolution lower")
				case lowBitrate:
					note("too little bitrate for its resolution: ranked one resolution lower")
				}
			}
			if bandwidth < 0 && bandwidthReason != "" {
				note(bandwidthReason)
			}
			if !addonOrdered && yearGuessed {
				note("series year differs but names no other show: ranked after correctly-labelled releases")
			}
			if localFirst {
				note(localFilePreferred)
			} else if prefLang != "" && !addonOrdered {
				switch {
				case langMatch.Matched && langMatch.Rank == 0:
					note(fmt.Sprintf("preferred language (%s)", releaseparse.LanguageDisplayName(prefLang)))
				case !langOK:
					note("other language (fallback)")
				case !langMatch.Matched:
					if isBareDual(langRel.Info, rel.SourceLanguage, t) {
						note("bare DUAL names no dub language: other language (fallback)")
					} else {
						note("other language (fallback): original language")
					}
				}
			} else if !langOK {
				note("ranked after releases in an accepted audio language")
			} else if !addonOrdered && !langMatch.Matched && isBareDual(langRel.Info, rel.SourceLanguage, t) && langActive {
				note("bare DUAL names no dub language: ranked as original-language fallback")
			}
			if identityEv == AnimeReleaseStyleIdentityReason {
				note(AnimeReleaseStyleIdentityReason)
			} else if identity.ambiguous(rel, t, sreq) {
				note(identityAmbiguousReason("shared series title (ranked after corroborated releases)", sreq, identity.animeIdentifiesTarget(t, sreq), true))
			}
			if audioUnverified {
				if localFirst {
					note(fmt.Sprintf("audio language unverified: %s audio will be checked before playback", formatRequiredLanguages(unverifiedLangs)))
				} else {
					note(audioUnverifiedCompatNote(unverifiedLangs))
				}
			}
		}
		starved := upscaled || lowBitrate
		keys := keysFor(rel, starved, rc)
		if addonOrdered && keys.addonOrder <= 0 {
			keys.addonOrder = addonPos
		}
		cf := sc.total
		if addonOrdered {
			cf = 0
		}
		if env.animeIDOnly != nil && !*env.animeIDOnly {
			// A named candidate still qualifies after the confirmed failures were excluded.
			if !aboveCeiling || rel.Info.Height > 0 {
				return nil, clientRejected, titleRej, nil
			}
			namedUnknownHeight = true
		}
		fit := autoVideoUnranked
		if copyFirst && !inferAddonOrder {
			switch {
			case videoPenalty > 0:
				fit = autoVideoEncode
			case probed && probe.Video() != nil && probe.Video().Codec != "", rel.Info.VideoCodec != "":
				fit = autoVideoCopy
			default:
				fit = autoVideoUnknown
			}
		}
		audioSearch := core.PlaybackAudioSearch(ctx)
		sizeFit := sourceSizeFit(rel, probe, sourceMaxWidth, sourceMaxHeight)
		cands = append(cands, candidate{sizeFit: sizeFit, autoVideo: fit, nativePlayback: native, audioEvidence: audioSearch.Evidence(rel, probe), audioWithinQuality: req.Client.Protocol == "plex" && audioSearch.HasEvidence(), media: probe, rangeFit: ct.rangeFit, hybridDV: ct.hybridDV, preferredStereo: videoPenalty == 0 && autoStereo, videoPenalty: videoPenalty, videoProbed: probed && probe.Video() != nil, audio: audio, localFirst: localFirst, seasonEvidence: seasonEvidence, identityWeak: identity.ambiguous(rel, t, candidateReq), identityConflict: namesake && identityEv == "" && episodeRegionConflict(rel, t), audioUnverified: audioUnverified, unverifiedLangs: unverifiedLangs, fallback: belowQuality, belowScore: belowScore, counted: sc.counted, policy: policyResult, rel: rel, trace: tr, verified: verified, langOK: langOK, hasViewerSubtitles: hasSubs, subtitlesProbed: probed, subtitlesMissing: subtitlesMissing, trackPreference: trackPreference, audioKnownWrong: audioKnownWrong, langRank: langRank, starved: starved, bandwidth: bandwidth, playbackSlowness: slowness, preDeliveryBandwidth: baseBandwidth, deliveryDemotion: deliveryDemotion, delivery: delivery, yearGuessed: yearGuessed, cf: cf, keys: keys})
	}
	// An unknown height cannot bypass a ceiling that excludes every
	// measured option. Only matching candidates that survived the gates
	// can establish an available option within the ceiling.
	if aboveCeiling {
		withinCeiling := slices.ContainsFunc(cands, func(c candidate) bool {
			height := c.rel.Info.Height
			return (pinID == "" || c.rel.ID != pinID) && height > 0 && height <= profile.MaxHeight
		})
		if withinCeiling && namedUnknownHeight {
			return nil, clientRejected, titleRej, nil
		}
		if !withinCeiling {
			cands = slices.DeleteFunc(cands, func(c candidate) bool {
				if (pinID != "" && c.rel.ID == pinID) || c.rel.Info.Height > 0 {
					return false
				}
				clientRejected = true
				if trace != nil {
					ct := &trace.Candidates[c.trace]
					ct.Rejected, ct.Reason = true, "unknown source resolution under a resolution limit"
					ct.Score, ct.CustomFormats, ct.MinimumFormatScore = 0, nil, nil
					ct.CompatibilityReason, ct.Route = "", ""
				}
				return true
			})
		}
	}
	if env.seaDex != nil && len(cands) > 0 {
		s.addSeaDexScores(env.seaDex, cands, trace)
	}
	if hot != nil && len(cands) > 0 {
		s.addPluginScores(hot, profile, cands, trace)
	}

	if env.cacheFit {
		return cands, clientRejected, titleRej, nil
	}
	if req.Client.Protocol == "vela" && pinID == "" && core.IsAutoVersionSelector(req.Prefer) {
		markAutoDeliveryReasons(cands, t)
	}
	ordered := pinFirst(s.orderCandidates(cands, req.Title, trace), pinID)
	if inferAddonOrder {
		sort.SliceStable(ordered, func(i, j int) bool {
			return ordered[i].keys.addonOrder < ordered[j].keys.addonOrder
		})
	}
	if captureRanking && !inferAddonOrder && len(ordered) > 0 && !slices.ContainsFunc(ordered, func(c candidate) bool { return c.audioUnverified }) {
		s.storeVersionRanking(rankKey, results, ordered)
	}
	if !inferAddonOrder && len(ordered) > 0 && core.IsAutoVersionSelector(req.Prefer) {
		mode := rcfg.PreferDirectVersions
		previous := ordered[0]
		if !videoOff && !menu && playbackSearch(ctx) {
			// Encoder capacity is checked against the measured primary at open.
			// Audio conversion alone can break an otherwise playable tie.
			if !copyFirst && mode != "off" && pinID == "" && mobileAuto(req.Client) &&
				(req.Client.Protocol == "jellyfin" || req.Client.Protocol == "emby") {
				preferMobileAudioCopy(ordered)
			}
			mode = "off"
		}
		if videoOff && menu {
			// Menus keep video-ineligible candidates for display. Auto
			// playback already filtered them before applying the device's
			// chosen preference weight to audio.
			mode = "only"
		}
		if copyFirst {
			rankAutoVideoCopy(ordered)
		} else {
			ordered = rankDevicePlayback(ordered, mode, pinID, menu, trace, !videoOff && mobileAuto(req.Client))
		}
		if trace != nil && ordered[0].rel.ID != previous.rel.ID {
			picked := ordered[0]
			switch {
			case picked.audio == audioCopies && previous.audio == audioConverts && picked.videoPenalty <= previous.videoPenalty:
				trace.Candidates[picked.trace].DevicePreference = "device can play this version without audio conversion"
			case picked.videoPenalty == 0 && previous.videoPenalty > 0:
				trace.Candidates[picked.trace].DevicePreference = "device can play this version without a video encode"
			}
		}
	}
	capCtx := releasepolicy.Context{OriginalLanguage: titleOriginalLanguage(t)}
	if hot != nil {
		capCtx.ExternalMatch = func(r core.Release, c core.ReleaseCondition) (bool, bool) {
			return hot.Match(r, c, verifiedIDs[r.ID])
		}
	}
	ordered, capped := capUnverifiedAudioCandidates(ordered, results, sreq, env.exclusions, policy, capCtx, profile, t, trace)
	if capped {
		clientRejected = true
	}
	if pinID == "" && !inferAddonOrder && !menu {
		s.preferCachedUsenetPeers(ctx, req, ordered, trace)
	}
	if copyFirst && !inferAddonOrder {
		rankAutoVideoCopy(ordered)
	}
	if pinID == "" {
		keepAudioFallbacksLast(ordered)
		favorSourceSize(ordered)
	}
	return ordered, clientRejected, titleRej, nil
}

func (s *Service) orderCandidates(cands []candidate, title *core.Title, trace *Trace) []candidate {
	// Rank strict matches separately from closest matches. Keep unverified
	// audio behind confirmed audio among fetched releases. A preferred local
	// file can still be checked first when its audio is unknown.
	confirmed := make([]candidate, 0, len(cands))
	unverified := make([]candidate, 0)
	for _, c := range cands {
		if c.audioUnverified && !c.localFirst {
			unverified = append(unverified, c)
		} else {
			confirmed = append(confirmed, c)
		}
	}
	orderGroup := func(group []candidate) []candidate {
		if len(group) == 0 {
			return nil
		}
		local := make([]candidate, 0)
		strict := make([]candidate, 0, len(group))
		soft := make([]candidate, 0)
		for _, c := range group {
			switch {
			case c.localFirst:
				// A file the owner has leads even below the profile's
				// preferred quality or minimum score.
				local = append(local, c)
			case c.belowScore || c.fallback:
				soft = append(soft, c)
			default:
				strict = append(strict, c)
			}
		}
		local = s.orderPreferenceCandidates(local, title, trace)
		strict = s.orderPreferenceCandidates(strict, title, trace)
		soft = s.orderPreferenceCandidates(soft, title, trace)
		return append(append(local, strict...), soft...)
	}
	ordered := append(orderGroup(confirmed), orderGroup(unverified)...)
	ordered = s.demoteBackingOffUsenet(ordered, trace)
	prioritizeOwnerTracks(ordered)
	return ordered
}

func (s *Service) orderPreferenceCandidates(cands []candidate, title *core.Title, trace *Trace) []candidate {
	sort.SliceStable(cands, func(i, j int) bool {
		return compareCandidatesWithChapters(cands[i], cands[j])
	})
	cands = s.routeSources(cands, title, trace)
	// Source preferences may reorder quality peers, but cannot promote an
	// ambiguous namesake above evidence identifying the requested show.
	sort.SliceStable(cands, func(i, j int) bool { return !cands[i].identityWeak && cands[j].identityWeak })
	return cands
}

// rankContext gathers what the comparer keys read for one ranking pass.
func (s *Service) rankContext(profile core.QualityProfile, t *core.Title, rcfg config.Resolver, now time.Time) rankContext {
	s.cfgMu.RLock()
	scorer, priority := s.scorer, s.indexerPriority
	addonOrder, sourceBand, defaultBand := s.indexerAddonOrder, s.indexerSourceBand, s.defaultSourceBand
	s.cfgMu.RUnlock()
	var chapterGroups map[string]bool
	if groups := s.chapters.likely.Load(); groups != nil {
		chapterGroups = *groups
	}
	return rankContext{
		chapterGroups:     chapterGroups,
		profile:           profile,
		title:             t,
		now:               now,
		preferSource:      preferredSource(rcfg.SourcePreference),
		preferRevision:    !scorer.scoresRevision(profile.CustomFormatScores),
		priority:          priority,
		addonOrder:        addonOrder,
		sourceBand:        sourceBand,
		defaultSourceBand: defaultBand,
		reliability: func(indexer string) float64 {
			s.mu.RLock()
			defer s.mu.RUnlock()
			return s.reps[indexer].score()
		},
	}
}

// pastRetention reports a Usenet post older than the provider's retention.
func (s *Service) pastRetention(rel core.Release, now time.Time) bool {
	if s.retentionDays <= 0 || rel.Protocol != core.ProtocolUsenet || rel.PubDate.IsZero() {
		return false
	}
	return now.Sub(rel.PubDate).Hours()/24 > float64(s.retentionDays)
}

// addPluginScores runs the profile's plugin ranking steps over the
// candidates and adds each release's points to its custom format score. A
// step that did not finish for every candidate adds nothing.
func (s *Service) addPluginScores(hot RankingSession, profile core.QualityProfile, cands []candidate, trace *Trace) {
	releases := make([]core.Release, len(cands))
	verified := make([]bool, len(cands))
	for i := range cands {
		releases[i], verified[i] = cands[i].rel, cands[i].verified
	}
	steps := make([]string, 0, len(profile.PluginScores))
	for step := range profile.PluginScores {
		if core.IsPluginRankingStep(step) {
			steps = append(steps, step)
		}
	}
	slices.Sort(steps)
	for _, step := range steps {
		keys := hot.Rank(step, profile.PluginScores[step], releases, verified)
		if len(keys) != len(cands) {
			continue
		}
		for i, key := range keys {
			if cands[i].keys.addonOrder > 0 {
				continue
			}
			points := int(max(min(key, maxPluginPoints), -maxPluginPoints))
			if cands[i].pluginKeys == nil {
				cands[i].pluginKeys = map[string]int64{}
			}
			cands[i].pluginKeys[step] = key
			cands[i].cf += points
			cands[i].rel.Score += float64(points)
			if trace != nil && cands[i].trace >= 0 && cands[i].trace < len(trace.Candidates) && points != 0 {
				ct := &trace.Candidates[cands[i].trace]
				ct.Score = cands[i].rel.Score
				ct.CustomFormats = append(ct.CustomFormats, FormatMatch{ID: step, Name: step, Score: points})
			}
		}
	}
}

// maxPluginPoints bounds what one plugin step adds to a release's score.
const maxPluginPoints = 100000

// releaseScore is one release's custom format score and its parts.
type releaseScore struct {
	total   int // every matching format: ranks the release
	counted int // the owner's and imported formats: held to the minimum score
	matches []FormatMatch
	compat  string
}

// scoreRelease scores a release for a profile and client: the owner's and
// imported custom formats, Ether's built-in formats and the Prefer rules
// that matched, each at the profile's score.
func (s *Service) scoreRelease(rel core.Release, profile core.QualityProfile, caps core.ClientCaps, t *core.Title, policy releasepolicy.Result, facts formatFacts) (releaseScore, error) {
	s.cfgMu.RLock()
	scorer, scorerErr := s.scorer, s.scorerErr
	s.cfgMu.RUnlock()
	if scorerErr != nil {
		return releaseScore{}, scorerErr
	}
	return scoreReleaseWith(scorer, rel, profile, caps, t, policy, facts)
}

func scoreReleaseWith(scorer *FormatScorer, rel core.Release, profile core.QualityProfile, caps core.ClientCaps, t *core.Title, policy releasepolicy.Result, facts formatFacts) (releaseScore, error) {
	// A torrent season pack's total size is not the episode's
	// (sizedForEpisode), so size formats see it as unknown.
	formatRel := sizedForEpisode(rel)
	counted, matches, err := scorer.ScoreForProfile(formatRel, profile.CustomFormatScores, t)
	if err != nil {
		return releaseScore{}, err
	}
	total := counted
	revisionScored := false
	for _, m := range matches {
		revisionScored = revisionScored || (m.revision && m.Score != 0)
	}
	if facts.originalLanguage == "" && t != nil {
		facts.originalLanguage = titleOriginalLanguage(t)
	}
	codec := formatRel.Info.VideoCodec
	for _, id := range builtinFormatMatches(formatRel, profile, caps, facts) {
		// An unsupported direct codec loses its positive ranking bonus. The
		// owner's eligibility checks still see the actual source format.
		if codec != "" && id == core.CodecFormat(codec) && profile.CustomFormatScores[id] > 0 &&
			sourceCodecNeedsTranscode(formatRel.Info, caps) {
			continue
		}
		if id == core.FormatRepackProper && revisionScored {
			// The profile scores revisions with its own Repack/Proper
			// format; the built-in one would count them twice.
			continue
		}
		score, scored := profile.CustomFormatScores[id]
		if facts.lowBitrate && id == core.FormatHDR10 && score > 0 {
			continue
		}
		if id == core.FormatViewerLanguage && facts.viewerLanguage.ProfilePreferred != "" && (!scored || score == 0) {
			score, scored = defaultPreferredLanguageScore, true
		}
		if !scored || score == 0 {
			continue // a built-in format the profile doesn't use
		}
		name := BuiltinFormatName(id)
		if id == core.FormatViewerLanguage {
			score = viewerLanguageScore(score, facts.viewerLanguage.Rank)
			name = viewerLanguageFormatName(facts.viewerLanguage)
		}
		total += score
		matches = append(matches, FormatMatch{ID: id, Name: name, Score: score})
	}
	for _, r := range profile.ReleaseRules {
		if r.Action != "prefer" || r.Disabled || policy.PreferRule(r.ID) <= 0 {
			continue
		}
		id := core.RuleFormatPrefix + r.ID
		score := profile.CustomFormatScores[id]
		total += score
		matches = append(matches, FormatMatch{ID: id, Name: r.Name, Score: score})
	}
	return releaseScore{total: total, counted: counted, matches: matches, compat: compatibilityNote(formatRel, caps, t)}, nil
}

// rejectReason returns "" to accept, or the reason to drop a release.
// preferred (the viewer's explicit Play Version pick) may go below the
// profile floor (a 720p pick on a 1080p minimum). Releases above the
// ceiling — height, HDR policy, imported qualities, maximum size — stay
// rejected unless the owner has opted in to offering higher versions.
// Hard client gates and the identity/absolute-size checks always apply.
func (s *Service) rejectReason(ctx context.Context, rel core.Release, t *core.Title, sreq core.SearchRequest,
	profile core.QualityProfile, rcfg config.Resolver, caps core.ClientCaps, exclude map[string]bool, preferred bool) string {
	var env rankEnv
	for id, rejected := range exclude {
		if rejected {
			env.exclusions.AddTried(id)
		}
	}
	return s.rejectReasonFor(ctx, rel, t, sreq, profile, rcfg, caps, preferred, nil, s.probedAudioLanguagesIn(ctx, rel), env, nil)
}

func (s *Service) rejectReasonFor(ctx context.Context, rel core.Release, t *core.Title, sreq core.SearchRequest,
	profile core.QualityProfile, rcfg config.Resolver, caps core.ClientCaps, preferred bool, user *core.User, probedLangs []string, env rankEnv, identity *releaseIdentityCheck) string {
	if s.ExecutableRelease(rel) {
		return core.ReasonNotMediaFile
	}
	// Usenet passwords are supplied by NZB metadata and validated by the engine.
	if rel.Password && rel.Protocol == core.ProtocolTorrent {
		return "passworded"
	}
	switch env.exclusions.ID(rel.ID) {
	case core.ReleaseAlreadyTried:
		return "excluded (already tried)"
	case core.ReleaseSetAsideSlow:
		return ReasonSetAsideSlow
	}
	if reason := s.rankRejection(ctx, env, t.Key, rel); reason != "" {
		return reason
	}
	if env.descriptorOnly {
		// Only the owner's own marks: automatic ones expire, and health
		// failures are checked when the release is played.
		if reason, blocked := s.manualBadRelease(rel); blocked {
			if reason != "" {
				return "marked bad: " + reason
			}
			return "marked bad"
		}
	} else {
		if reason, blocked := s.badReasonRelease(rel); blocked {
			if reason != "" {
				return "marked bad: " + reason
			}
			return "marked bad"
		}
		if s.recentlyFailedRelease(rel) {
			return "source recently failed health check; retrying later"
		}
		if !preferred && s.recentlyFailedForTitle(t.Key, rel) {
			return "source cannot serve this title"
		}
	}
	lowerName := strings.ToLower(rel.Name)
	for _, term := range rcfg.BlockedTerms {
		if releaseparse.KeywordMatch(rel.Name, term) {
			return "blocked term: " + term
		}
	}
	for _, g := range rcfg.BlockedGroups {
		if g != "" && strings.EqualFold(rel.Info.Group, g) {
			return "blocked group: " + g
		}
	}
	if nonVideoRelease(rel, t, sreq) {
		return ReasonNotAVideoFile
	}
	var viewerLangs []string
	if user != nil {
		viewerLangs = user.AudioLanguages
	}
	if reason := sourceSuitabilityWithLanguages(rel, t, profile, preferred, probedLangs, viewerLangs); reason != "" {
		// The catalogue's original language is not evidence of the audio in
		// an untagged local file. Required audio is still checked at playback.
		unknownLocalAudio := rel.GrantedLocalFile() &&
			len(rel.Info.Languages) == 0 && len(probedLangs) == 0
		if !unknownLocalAudio || !strings.HasPrefix(reason, "audio is not in the profile's language (") {
			return reason
		}
	}
	// Samples ("...Sample.mkv", "-sample" parts).
	for _, tok := range strings.FieldsFunc(lowerName, func(r rune) bool {
		return r == '.' || r == '-' || r == '_' || r == ' '
	}) {
		if tok == "sample" {
			return "sample"
		}
	}
	if identity == nil {
		check := s.checkReleaseIdentityEnv(env, rel, t, sreq, nil)
		identity = &check
	}
	if env.animeIDOnly != nil {
		*env.animeIDOnly = identity.idOnly
	}
	if identity.reason != "" {
		return identity.reason
	}
	return rejectPolicy(rel, t, profile, caps, preferred || rel.GrantedLocalFile(), preferred && rcfg.OfferHigherVersions)
}

type releaseIdentityCheck struct {
	reason string
	idOnly bool
}

// checkReleaseIdentityEnv is checkReleaseIdentity for a ranking pass. A
// descriptor-only pass reads no verdict background work fills in (series
// year acceptance, title metadata matches): the release's name and the
// catalogue decide.
func (s *Service) checkReleaseIdentityEnv(env rankEnv, rel core.Release, t *core.Title, sreq core.SearchRequest, anime *animeReleaseIdentity) releaseIdentityCheck {
	if !env.descriptorOnly {
		return s.checkReleaseIdentity(env.keep, rel, t, sreq, env.animeIDOnly != nil, anime)
	}
	var check releaseIdentityCheck
	check.reason = checkIdentityMetadata(rel, t, sreq, s.catalogLanguage(), nil, false, nil, anime)
	return check
}

func (s *Service) checkReleaseIdentity(keep bool, rel core.Release, t *core.Title, sreq core.SearchRequest, allowIDOnly bool, anime *animeReleaseIdentity) releaseIdentityCheck {
	var check releaseIdentityCheck
	var idOnly *bool
	if allowIDOnly {
		idOnly = &check.idOnly
	}
	acceptYear := func(y int) bool { return t != nil && s.seriesYearAcceptedFor(keep, t.ShowKey, y) }
	check.reason = checkIdentityMetadata(rel, t, sreq, s.catalogLanguage(), acceptYear, s.metadataTitleMatches(rel, sreq), idOnly, anime)
	return check
}

// rejectIdentity checks the result's reported identity without client policy.
// catalogLang is the language catalogue episode titles are in ("en-US").
func rejectIdentity(rel core.Release, t *core.Title, sreq core.SearchRequest, catalogLang string) string {
	return rejectIdentityYears(rel, t, sreq, catalogLang, nil)
}

// rejectIdentityYears is rejectIdentity where acceptYear may accept a series
// year that differs from the show's (one that names no other show).
func rejectIdentityYears(rel core.Release, t *core.Title, sreq core.SearchRequest, catalogLang string, acceptYear func(int) bool) string {
	return rejectIdentityMetadata(rel, t, sreq, catalogLang, acceptYear, false)
}

// metadataMatch is independent metadata evidence, separate from reported IDs.
func rejectIdentityMetadata(rel core.Release, t *core.Title, sreq core.SearchRequest, catalogLang string, acceptYear func(int) bool, metadataMatch bool) string {
	return checkIdentityMetadata(rel, t, sreq, catalogLang, acceptYear, metadataMatch, nil, nil)
}

func checkIdentityMetadata(rel core.Release, t *core.Title, sreq core.SearchRequest, catalogLang string, acceptYear func(int) bool, metadataMatch bool, idOnly *bool, anime *animeReleaseIdentity) string {
	if releaseparse.IsPlaceholderResult(rel.Name) {
		return "indexer placeholder"
	}
	date, reason := releaseparse.BroadcastMatch(rel, sreq)
	if reason != "" {
		return reason
	}
	dated := !date.IsZero()
	if rel.OwnerMatch && vault.KeyOf(rel) != "" {
		return ""
	}
	isEpisode := sreq.Type == core.TypeEpisode
	if isEpisode && sreq.Season == 0 && sreq.EpisodeCrosswalk == nil && !releaseparse.SpecialMatches(rel.Name, sreq.EpisodeTitle, sreq.SpecialTitles, specialShowTitles(sreq)) {
		return "special identity mismatch"
	}
	idMatch, idConflict := releaseparse.CompareTitleIDs(rel.ReportedTitleIDs(), sreq.IDs)
	if idConflict {
		return "indexer title identifier mismatch"
	}
	// An explicit contradiction remains unsafe even when an indexer reports
	// the requested ID; reported IDs can themselves be wrong.
	if !isEpisode {
		for _, director := range t.Directors {
			if releaseparse.DisclaimsDirector(rel.Name, director.Name) {
				return "director disclaimer"
			}
		}
	}
	// Title / obfuscation.
	wantTitle := sreq.Title
	addonEpisode, lookupConflict := releaseparse.CompareTitleIDs(core.IDs{IMDB: rel.StremioEpisodeIMDb}, sreq.IDs)
	if isEpisode && lookupConflict {
		return "add-on episode lookup identifier mismatch"
	}
	addonEpisode = addonEpisode && isEpisode && sreq.Season > 0
	if addonEpisode && !sreq.Anime && releaseparse.SeriesTitleConflicts(rel.Info.Title, wantTitle, t.Countries, expectedTitlesFor(t, sreq)) {
		return formatTitleMismatch(rel.Info.Title, expectedTitlesFor(t, sreq))
	}
	mapped := sreq.AnimeEpisode() && sreq.AnimeNames() != nil
	entryMatch := false
	if mapped {
		if anime == nil {
			identified := identifyAnimeReleaseName(rel, sreq, false)
			anime = &identified
			rel.Info = anime.info
		}
		if anime.extra || anime.sibling != "" {
			return "season/episode mismatch"
		}
		entryMatch = anime.match
		if !entryMatch && (addonEpisode || idMatch) {
			entryMatch = animeStemlessMatch(rel, sreq)
			if !entryMatch && animeNamelessEpisode(rel, sreq) {
				if idOnly == nil {
					return deferredAnimeEpisode
				}
				*idOnly, entryMatch = true, true
			}
		}
		addonEpisode = addonEpisode && entryMatch && (!anime.hash || anime.title != "")
		metadataMatch = false
	}
	miniseriesPart := 0
	if isEpisode && sreq.Season == 1 && len(rel.Info.Episodes) == 0 && !rel.Info.FullSeason {
		if partTitle, partNum, ok := releaseparse.MiniseriesPart(rel.Name); ok {
			if releaseparse.TitlesMatch(partTitle, wantTitle) ||
				(sreq.OriginalTitle != "" && releaseparse.TitlesMatch(partTitle, sreq.OriginalTitle)) ||
				(t.ShowOriginalTitle != "" && releaseparse.TitlesMatch(partTitle, t.ShowOriginalTitle)) ||
				(sreq.EnglishTitle != "" && releaseparse.TitlesMatch(partTitle, sreq.EnglishTitle)) ||
				(t.ShowEnglishTitle != "" && releaseparse.TitlesMatch(partTitle, t.ShowEnglishTitle)) {
				miniseriesPart = partNum
			}
		}
	}
	matchesTitle := releaseparse.TitleMatches
	if isEpisode {
		matchesTitle = func(info core.ReleaseInfo, want string) bool {
			return releaseparse.EpisodeSeriesMatches(info.Title, want)
		}
	}
	titleOK := entryMatch || (addonEpisode && releaseparse.SeriesTitleUnknown(rel.Info.Title)) || (metadataMatch && !mapped && titleMismatchRecoverable(rel.Info.Title, t, sreq)) || miniseriesPart > 0 || (!mapped && (matchesTitle(rel.Info, wantTitle) ||
		(sreq.OriginalTitle != "" && matchesTitle(rel.Info, sreq.OriginalTitle)) ||
		(!isEpisode && t.OriginalTitle != "" && matchesTitle(rel.Info, t.OriginalTitle)) ||
		(isEpisode && t.ShowOriginalTitle != "" && matchesTitle(rel.Info, t.ShowOriginalTitle)) ||
		(sreq.EnglishTitle != "" && matchesTitle(rel.Info, sreq.EnglishTitle)) ||
		(!isEpisode && t.EnglishTitle != "" && matchesTitle(rel.Info, t.EnglishTitle)) ||
		(isEpisode && t.ShowEnglishTitle != "" && matchesTitle(rel.Info, t.ShowEnglishTitle)) ||
		matchesAlternativeTitle(rel.Info, sreq.AlternativeTitles) ||
		(!isEpisode && matchesAlternativeTitle(rel.Info, t.AlternativeTitles)) ||
		(isEpisode && matchesAlternativeTitle(rel.Info, t.ShowAlternativeTitles))))
	if !mapped && !titleOK {
		if stripped, ok := releaseparse.StripTrailingLanguage(rel.Info.Title); ok {
			for _, expected := range expectedTitlesFor(t, sreq) {
				if releaseparse.TitlesMatch(stripped, expected) {
					titleOK = true
					break
				}
			}
		}
	}
	// Korean and Asian multi-season variety releases often append the season
	// number directly to the show title before a bare episode or air date
	// ("World.Dice.Tour.4.E01.261017", "지구마불 세계여행4.E01").
	if !mapped && !titleOK && isEpisode && sreq.Season >= 2 && len(rel.Info.Seasons) == 0 && (len(rel.Info.Episodes) > 0 || rel.Info.AirDate != "") {
		if stripped, ok := stripTrailingSeasonNumber(rel.Info.Title, sreq.Season); ok {
			for _, expected := range expectedTitlesFor(t, sreq) {
				if releaseparse.TitlesMatch(stripped, expected) {
					titleOK = true
					break
				}
			}
		}
	}
	if isEpisode && sreq.Season == 0 {
		prefix := core.ReleaseInfo{Title: releaseparse.SpecialSeriesTitle(rel.Name)}
		titleOK = titleOK || releaseparse.TitleMatches(prefix, wantTitle) ||
			(sreq.OriginalTitle != "" && releaseparse.TitleMatches(prefix, sreq.OriginalTitle)) ||
			(t.ShowOriginalTitle != "" && releaseparse.TitleMatches(prefix, t.ShowOriginalTitle)) ||
			(sreq.EnglishTitle != "" && releaseparse.TitleMatches(prefix, sreq.EnglishTitle)) ||
			(t.ShowEnglishTitle != "" && releaseparse.TitleMatches(prefix, t.ShowEnglishTitle)) ||
			matchesAlternativeTitle(prefix, sreq.AlternativeTitles) ||
			matchesAlternativeTitle(prefix, t.ShowAlternativeTitles)
	}
	if titleOK && !idMatch && releaseparse.SeriesRegionConflicts(rel.Info.Title, wantTitle, t.Countries) {
		titleOK = false
	}
	if !titleOK {
		obf := releaseparse.IsObfuscated(rel.Info.Title)
		// Reported IDs can identify an opaque movie release, but cannot
		// override a readable name. Verify a new movie alias independently.
		usable := !obf || releaseparse.HasUsableInfo(rel.Info)
		if !(idMatch && !mapped && (isEpisode || (obf && usable)) && titleMismatchRecoverable(rel.Info.Title, t, sreq)) {
			if !usable {
				return "obfuscated, no usable info"
			}
			return formatTitleMismatch(rel.Info.Title, expectedTitlesFor(t, sreq))
		}
	}
	if isEpisode {
		releaseYear := episodeSeriesYearFor(rel, t, sreq)
		if !releaseparse.SeriesYearMatches(releaseYear, sreq.Year) &&
			(sreq.ManualQuery != "" || !longRunningEpisodeYear(rel, t, sreq, releaseYear) && (acceptYear == nil || !acceptYear(releaseYear))) {
			return "series year mismatch"
		}
		if sreq.EpisodeCrosswalk != nil && !rel.Info.FullSeason && !crosswalkEpisodeMatches(rel, sreq) {
			return "season/episode mismatch: crosswalk"
		}
		httpLookupMatch, httpLookupConflict := releaseparse.CompareTitleIDs(rel.StremioHTTPEpisodeLookup, sreq.IDs)
		httpEpisode := rel.Protocol == core.ProtocolHTTP && httpLookupMatch && !httpLookupConflict && episodeMatchesRequest(rel.Info, sreq)
		if sreq.Season != 0 && releaseYear == 0 && !dated && !entryMatch && !exactRequestedEpisode(rel, sreq) && !idMatch && !metadataMatch && !addonEpisode && !httpEpisode && !localizedEpisodeTitle(rel.Info, t, catalogLang) && !episodeTitleMatchesRelease(rel, sreq.EpisodeTitle) && !releaseparse.EpisodeTitleEvidence(rel.Name, sreq.EpisodeTitle) {
			return "episode title mismatch"
		}
		if rel.Info.FullSeason {
			// A pack streams the wanted episode's file (Release.Target):
			// through debrid for a torrent, from the episode's own NZB
			// files for Usenet. Other protocols cannot pick a file.
			if rel.Protocol != core.ProtocolTorrent && rel.Protocol != core.ProtocolUsenet {
				return "season pack (skipped in v1)"
			}
			if (sreq.EpisodeCrosswalk != nil || anime == nil || anime.fileEpisode == 0) && !packCoversSeasonCour(rel.Info, sreq) {
				return "season/episode mismatch"
			}
		} else if dated || sreq.EpisodeCrosswalk != nil {
			return ""
		} else if miniseriesPart > 0 {
			if miniseriesPart != sreq.Episode {
				return "season/episode mismatch"
			}
		} else if !(sreq.Season == 0 && len(rel.Info.Seasons) == 0 && len(rel.Info.Episodes) == 0 && len(rel.Info.AbsoluteEpisodes) == 0 && releaseparse.SpecialTitleEvidence(rel.Name, sreq.EpisodeTitle, specialShowTitles(sreq)...)) && !(addonEpisode && releaseparse.EpisodeNumberingUnknown(rel.Info)) && (anime == nil || anime.fileEpisode == 0) && !episodeMatchesRequest(rel.Info, sreq) && !seasonSplitTarget(rel, sreq) {
			return "season/episode mismatch"
		}
	} else {
		discBackup := len(rel.Info.Seasons) == 0 && len(rel.Info.AbsoluteEpisodes) == 0 && releaseparse.DiscBackupFormat(rel.Name) != ""
		if len(rel.Info.Episodes) > 0 || (rel.Info.FullSeason && !discBackup) {
			return "episode release for a movie request"
		}
		if !movieYearMatches(rel.Info.Year, sreq.Year, idMatch && titleOK) {
			// An ID-addressed movie stream can have a different release year.
			// The lookup only relaxes the year gate; it cannot establish a
			// match for an unrelated title returned by the add-on.
			lookupMatch, _ := releaseparse.CompareTitleIDs(rel.StremioMovieLookup, sreq.IDs)
			if !lookupMatch || !titleOK || sreq.ManualQuery != "" {
				return "year mismatch"
			}
		}
	}
	return ""
}

func expectedTitlesFor(t *core.Title, sreq core.SearchRequest) []string {
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		for _, existing := range out {
			if strings.EqualFold(existing, v) {
				return
			}
		}
		out = append(out, v)
	}
	add(sreq.Title)
	add(sreq.OriginalTitle)
	if t != nil {
		if sreq.Type == core.TypeEpisode {
			add(t.ShowOriginalTitle)
		} else {
			add(t.OriginalTitle)
		}
	}
	add(sreq.EnglishTitle)
	if t != nil {
		if sreq.Type == core.TypeEpisode {
			add(t.ShowEnglishTitle)
		} else {
			add(t.EnglishTitle)
		}
	}
	for _, alt := range sreq.AlternativeTitles {
		add(alt)
	}
	if t != nil {
		if sreq.Type == core.TypeEpisode {
			for _, alt := range t.ShowAlternativeTitles {
				add(alt)
			}
		} else {
			for _, alt := range t.AlternativeTitles {
				add(alt)
			}
		}
	}
	return out
}

func formatTitleMismatch(parsed string, expected []string) string {
	parsed = strings.TrimSpace(parsed)
	if parsed == "" && len(expected) == 0 {
		return "title mismatch"
	}
	quoted := make([]string, 0, min(len(expected), 3))
	for i, e := range expected {
		if i == 3 {
			break
		}
		quoted = append(quoted, fmt.Sprintf("%q", e))
	}
	// Only three titles are shown; say how many more were checked so the
	// list does not read as complete.
	more := ""
	if n := len(expected) - len(quoted); n > 0 {
		more = fmt.Sprintf(" (+%d more)", n)
	}
	switch {
	case parsed != "" && len(quoted) == 1:
		return fmt.Sprintf("title mismatch (parsed %q; expected %s)", parsed, quoted[0])
	case parsed != "" && len(quoted) > 1:
		return fmt.Sprintf("title mismatch (parsed %q; expected %s%s)", parsed, strings.Join(quoted[:len(quoted)-1], ", ")+" or "+quoted[len(quoted)-1], more)
	case parsed != "":
		return fmt.Sprintf("title mismatch (parsed %q)", parsed)
	default:
		return fmt.Sprintf("title mismatch (expected %s%s)", strings.Join(quoted, " or "), more)
	}
}

var reCourEpisodeMarker = regexp.MustCompile(`(?i)\b(?:S\d{1,2}|(?:Season|Saison|Stagione|Temporada)\s*\d{1,2}|[1-9]\d?(?:st|nd|rd|th)[\s._-]+Season)[\s._-]+(?:Part|Cour)[\s._-]*\d{1,2}(?:[\s._-]+-[\s._-]+|[\s._-]+E?)\d{1,3}(?:v\d)?\b`)

func episodeTitleMatchesRelease(rel core.Release, want string) bool {
	if rel.Info.Cour > 0 {
		if rel.Info.FullSeason {
			return true
		}
		name := reCourEpisodeMarker.ReplaceAllString(rel.Name, "S01E01")
		return releaseparse.EpisodeTitleMatches(name, want)
	}
	return releaseparse.EpisodeTitleMatches(rel.Name, want)
}

func courTVDBEpisodeMatch(info core.ReleaseInfo, sreq core.SearchRequest) bool {
	if sreq.CourTVDBSeason <= 0 || sreq.CourTVDBEpisode <= 0 || info.Cour > 0 || len(info.Seasons) == 0 {
		return false
	}
	if len(info.AbsoluteEpisodes) > 0 {
		if abs := absoluteEpisode(sreq); abs > 0 && !releaseparse.EpisodeMatchesAbsolute(info, abs) {
			return false
		}
	}
	return releaseparse.EpisodeMatches(info, sreq.CourTVDBSeason, sreq.CourTVDBEpisode)
}

func episodeMatchesRequest(info core.ReleaseInfo, sreq core.SearchRequest) bool {
	return releaseparse.EpisodeMatchesRequest(info, sreq)
}

func packCoversSeasonCour(info core.ReleaseInfo, sreq core.SearchRequest) bool {
	_, _, ok := packNumbers(info, sreq)
	return ok
}

func preferenceReason(result releasepolicy.Result) string {
	for _, e := range result.Explanations {
		// A prefer rule can be unknown without rejecting. Only a
		// require or avoid that excluded the release, or could not
		// be judged, names the rejection.
		rejecting := e.Outcome == "exclude" || (e.Outcome == "unknown" && (e.Action == "require" || e.Action == "avoid"))
		if rejecting {
			return "release preference: " + e.Name + " (" + e.Outcome + ")"
		}
	}
	return "release preference: rejected"
}

// transcodeSettingsFor is transcodeSettings for one client: video transcoding
// is also off when the owner switched it off for this viewer.
func (s *Service) transcodeSettingsFor(caps core.ClientCaps) (videoOff bool, remoteCap int) {
	if caps.NoDeviceFit {
		return false, 0
	}
	s.cfgMu.RLock()
	videoOff, remoteCap = s.videoTranscodingOff, s.remoteMaxBitrateKbps
	unavailable := s.videoUnavailable
	s.cfgMu.RUnlock()
	return videoOff || caps.NoVideoTranscode || (unavailable != nil && unavailable()), remoteCap
}

// SetVideoUnavailable supplies node-local encoder availability to source selection.
func (s *Service) SetVideoUnavailable(fn func() bool) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.videoUnavailable = fn
}

func traceHasRejectionReason(trace *Trace, reason string) bool {
	if trace == nil {
		return false
	}
	for _, c := range trace.Candidates {
		if c.Rejected && c.Reason == reason {
			return true
		}
	}
	return false
}

func rejectPolicyWithTranscode(rel core.Release, t *core.Title, profile core.QualityProfile, caps core.ClientCaps, preferred, ceilingBypass, videoOff bool, remoteCap int) string {
	if videoOff && releaseNeedsVideoTranscode(rel, t, caps, remoteCap) {
		return ReasonNeedsVideoTranscode
	}
	return rejectPolicy(rel, t, profile, caps, preferred, ceilingBypass)
}

// rejectPolicy applies client support and quality/size policy in rejection order.
// Release rules are judged once in rankCandidates; this does not compile them again.
// preferred lets an explicit pick go below the profile floor. ceilingBypass,
// set only when the owner opted in to higher versions, is what lets that
// pick exceed the profile ceiling. Offline decoder limits still apply.
func rejectPolicy(rel core.Release, t *core.Title, profile core.QualityProfile, caps core.ClientCaps, preferred, ceilingBypass bool) string {
	if caps.QualityRuleMaxHeight > 0 && rel.Info.Height > caps.QualityRuleMaxHeight {
		return ReasonAboveProfileMaxResolution
	}
	if !ceilingBypass && mobileAuto(caps) && !caps.OwnerPlayback.Height && exceedsCodecHeight(rel.Info, caps) {
		return ReasonAboveClientMaxResolution
	}
	if (!ceilingBypass || caps.Download) && profile.MaxHeight > 0 && rel.Info.Height > profile.MaxHeight {
		// Offline playback also has a native-file ceiling:
		// name the strictly lower one as the limiter. An unlimited
		// configured profile leaves the client as the only limiter. A
		// tie keeps the profile wording, as before.
		if configured := configuredMaxHeight(profile); caps.Download && caps.MaxHeight > 0 &&
			(configured == configuredUnlimited || caps.MaxHeight < configured) &&
			rel.Info.Height > caps.MaxHeight {
			return ReasonAboveClientMaxResolution
		}
		return ReasonAboveProfileMaxResolution
	}
	if reason := releaseRangeRejection(rel.Info, profile.AllowHDR, profile.AllowDolbyVision); reason != "" {
		// Streaming can tone-map HDR10. Device-free caching follows
		// the profile range policy. Downloads enforce it even when
		// a higher version was requested.
		if caps.Download || (!ceilingBypass && (caps.NoDeviceFit || rel.Info.DolbyVision)) {
			return reason
		}
	}
	if caps.Download {
		fit := releaseVideoFit(rel, t, caps, 0)
		if fit.kind == videoUnsupported {
			return fit.reason
		}
	}
	// Size sanity against runtime. An explicit pick may be smaller than
	// the profile floor. The maximum is a ceiling unless the owner opted
	// in to higher versions. Native local files already have a library
	// match, so a byte count cannot distinguish a sample from a short film.
	// A season pack's size is the whole season's, so it is not checked.
	size := sizedForEpisode(rel).Size
	if size > 0 && size < 5<<20 && !isNativeLocalFile(rel) {
		return "implausibly small"
	}
	if size > 0 && t.Runtime > 0 {
		mbPerMin := float64(size) / (1 << 20) / t.Runtime.Minutes()
		cfgMin, cfgMax := profile.SizeBoundsFor(t)
		minMBPerMin := effectiveMinSizeMBPerMin(cfgMin, rel.Info)
		if !preferred && minMBPerMin > 0 && mbPerMin < minMBPerMin {
			return "size too small for runtime"
		}
		if !ceilingBypass {
			if maxMBPerMin := effectiveMaxSizeMBPerMin(cfgMax, rel.Info); maxMBPerMin > 0 && mbPerMin > maxMBPerMin {
				return "size too large for runtime"
			}
		}
	}
	return ""
}

// movieYearMatches allows a ±2 year festival/theatrical gap when both the
// title and an explicit indexer-reported identifier (IMDb/TMDB) agree.
func movieYearMatches(got, want int, verifiedIdentity bool) bool {
	if releaseparse.YearMatches(got, want) {
		return true
	}
	if verifiedIdentity && got > 0 && want > 0 {
		d := got - want
		return d >= -2 && d <= 2
	}
	return false
}

// floorHeight is the height a release is held to against a profile's
// minimum. Scene WEB releases name no resolution only when they are SD
// ("Title.2026.WEB-DL.H.264-GRP"), so an unlabelled WEB-DL or WEBRip counts
// as 480 and cannot pass a 4K floor while the 4K release is unplayable for
// the client. Other unlabelled releases (legacy HDTV and DVD rips, which may
// be all an older title has, and obfuscated names) stay exempt.
func floorHeight(info core.ReleaseInfo) int {
	if tier := info.ResolutionTier(); tier > 0 {
		return tier
	}
	if info.Source == core.SourceWEBDL || info.Source == core.SourceWEBRip {
		return 480
	}
	if info.Source == core.SourceUnknown && (info.VideoCodec == "xvid" || info.VideoCodec == "mpeg2") {
		return 480
	}
	return 0
}

// effectiveMinSizeMBPerMin scales a profile's size floor down for lower-resolution
// or high-efficiency legacy encodes so a 4K/1080p profile does not reject valid
// 480p/576p/720p DVDRip/PDTV/HEVC releases of older titles, while preserving the
// full floor for 1080p H.264 and 2160p releases.
func effectiveMinSizeMBPerMin(profileMin float64, info core.ReleaseInfo) float64 {
	if profileMin <= 0 {
		return 0
	}
	tier := info.ResolutionTier()
	switch {
	case tier > 0 && tier <= 576:
		return min(profileMin, 1.2)
	case info.Source == core.SourceDVD || info.VideoCodec == "xvid" || info.VideoCodec == "mpeg2":
		return min(profileMin, 1.2)
	case tier == 720:
		return min(profileMin, 2.5)
	case tier == 1080 && (info.VideoCodec == "hevc" || info.VideoCodec == "av1"):
		return min(profileMin, 2.5)
	case tier == 1080:
		return min(profileMin, 5.0)
	case info.Height == 0:
		return min(profileMin, 1.5)
	default:
		return profileMin
	}
}

// releaseNumbers keeps canonical single-episode numbers when they fit. Packs
// covering the chosen order use that order, including complete-series packs.
func releaseNumbers(rel core.Release, req core.SearchRequest) (int, int) {
	info := rel.Info
	if info.FullSeason {
		season, episode, _ := packNumbers(info, req)
		return season, episode
	}
	if req.EpisodeCrosswalk != nil {
		if n, ok := releaseparse.CrosswalkEpisodeNumber(info, req.EpisodeCrosswalk.Safe); ok {
			return n.Season, n.Episode
		}
		if crosswalkEpisodeMatches(rel, req) && len(info.Seasons) == 1 && len(info.Episodes) == 1 {
			return info.Seasons[0], info.Episodes[0]
		}
		return req.Season, req.Episode
	}
	if !releaseparse.EpisodeMatchesReleaseNumbering(info, req.Season, req.Episode, absoluteEpisode(req), req.Anime) && info.Cour == 0 {
		if courTVDBEpisodeMatch(info, req) {
			return req.CourTVDBSeason, req.CourTVDBEpisode
		}
		for _, n := range core.EpisodeAliases(req) {
			if releaseparse.EpisodeMatches(info, n.Season, n.Episode) {
				return n.Season, n.Episode
			}
		}
	}
	return req.Season, req.Episode
}

// packNumbers selects a file only when one coordinate fits the pack.
func packNumbers(info core.ReleaseInfo, req core.SearchRequest) (int, int, bool) {
	if req.EpisodeCrosswalk != nil {
		numbers, _ := crosswalkPackNumbers(info, req)
		if len(numbers) > 0 {
			return numbers[0].Season, numbers[0].Episode, true
		}
		return 0, 0, false
	}
	mappedCour := info.Cour > 0 && info.Cour == req.Cour && req.CourEpisode > 0
	seasonCounted := releaseparse.SeasonNumberingUnderCour(info.Cour, info.CourRelative, req.Cour, req.Anime)
	if info.Cour == 1 && req.Cour > 1 || !mappedCour && !seasonCounted {
		return 0, 0, false
	}

	canonical := core.EpisodeNumber{Season: req.Season, Episode: req.Episode}
	tvdb := core.EpisodeNumber{Season: req.CourTVDBSeason, Episode: req.CourTVDBEpisode}
	candidates := req.ReleasePackTargets
	if !req.ReleaseNumberingKnown {
		candidates = append(core.EpisodeAliases(req), canonical)
		if tvdb.Season > 0 && len(info.Seasons) > 0 {
			candidates = append(candidates, tvdb)
		}
	}
	var chosen core.EpisodeNumber
	for _, n := range candidates {
		if n.Episode <= 0 || !packCoversSeason(info, n.Season) {
			continue
		}
		counted := seasonCounted && (len(info.Episodes) == 0 || slices.Contains(info.Episodes, n.Episode))
		relative := mappedCour && (n == canonical || (n == tvdb && n.Episode == req.CourEpisode)) &&
			(len(info.Episodes) == 0 || slices.Contains(info.Episodes, req.CourEpisode))
		if !counted && !relative {
			continue
		}
		if chosen.Episode > 0 && chosen != n {
			return 0, 0, false
		}
		chosen = n
	}
	return chosen.Season, chosen.Episode, chosen.Episode > 0
}

// withTarget marks a torrent candidate for an episode request with the
// wanted episode, so debrid streams that file of a multi-file torrent. A
// season pack gets a per-episode release ID: health, bad marks, pins and
// cached bytes then apply to the episode file, not the whole pack.
func withTarget(rel core.Release, sreq core.SearchRequest) core.Release {
	if sreq.Type == core.TypeMovie {
		target := core.ReleaseTarget{}
		if rel.Target != nil {
			target = *rel.Target
		}
		titles := []string{sreq.Title, sreq.OriginalTitle}
		if sreq.EnglishTitle != "" {
			titles = append(titles, sreq.EnglishTitle)
		}
		target.MovieTitles = append(titles, sreq.AlternativeTitles...)
		target.MovieYear = sreq.Year
		rel.Target = &target
		return rel
	}
	date, reason := releaseparse.BroadcastMatch(rel, sreq)
	if reason != "" {
		return rel
	}
	dateMatch := !date.IsZero()
	if sreq.Type != core.TypeEpisode || sreq.Episode <= 0 || (!dateMatch && seasonSplitTarget(rel, sreq)) {
		return rel
	}
	targetSeason, targetEpisode := releaseNumbers(rel, sreq)
	if rel.Info.FullSeason && targetEpisode <= 0 {
		return rel
	}
	aliases := core.EpisodeAliases(sreq)
	if sreq.EpisodeCrosswalk != nil {
		// File selection uses the coordinate established by this particular
		// release. A different alias could name another file in a pack.
		aliases = nil
	}
	var broadcastDate string
	if dateMatch {
		broadcastDate = date.Format(time.DateOnly)
		if len(rel.Info.Seasons) == 1 && len(rel.Info.Episodes) == 1 {
			number := core.EpisodeNumber{Season: rel.Info.Seasons[0], Episode: rel.Info.Episodes[0]}
			if number.Season > 0 && number.Episode > 0 && (number.Season != sreq.Season || number.Episode != sreq.Episode) && !slices.Contains(aliases, number) {
				aliases = append(slices.Clone(aliases), number)
			}
		}
	}
	hasAliases := len(aliases) > 0
	var crosswalkPack *core.EpisodeCrosswalkMatch
	if rel.Info.FullSeason {
		aliases = nil
		if sreq.EpisodeCrosswalk != nil {
			numbers, needsEvidence := crosswalkPackNumbers(rel.Info, sreq)
			if needsEvidence {
				rules := *sreq.EpisodeCrosswalk
				rules.Possible = numbers
				crosswalkPack = &rules
				aliases = numbers[1:]
			}
		}
	}
	alternate := targetSeason != sreq.Season || targetEpisode != sreq.Episode
	keepCour := !alternate || (rel.Info.FullSeason && rel.Info.Cour > 0 && rel.Info.Cour == sreq.Cour &&
		targetSeason == sreq.CourTVDBSeason && targetEpisode == sreq.CourTVDBEpisode && targetEpisode == sreq.CourEpisode)
	// A Usenet season or range pack is narrowed to the episode's files when its NZB
	// is fetched; other non-torrent releases need no target unless aliases
	// apply at open-time file verification.
	if !alternate && len(aliases) == 0 && broadcastDate == "" && rel.Target == nil && rel.Protocol != core.ProtocolTorrent && !rel.UsenetEpisodePack() {
		return rel
	}
	if rel.Target != nil {
		target := *rel.Target
		if target.SeasonSplit {
			target.Season, target.Episode = targetSeason, targetEpisode
			target.CanonicalSeason, target.CanonicalEpisode = 0, 0
		}
		target.Aliases, target.SeasonSplit, target.EpisodeOrder = aliases, false, core.EpisodeOrder{}
		target.CrosswalkPack = crosswalkPack
		if sreq.EpisodeCrosswalk != nil {
			target.EpisodeOrder = sreq.EffectiveEpisodeOrder()
		}
		if alternate || hasAliases || sreq.EpisodeCrosswalk != nil {
			target.CanonicalSeason, target.CanonicalEpisode = sreq.Season, sreq.Episode
		}
		if alternate || sreq.EpisodeCrosswalk != nil {
			target.Season, target.Episode = targetSeason, targetEpisode
			if target.PackID != "" {
				rel.ID = core.TargetReleaseID(target.PackID, target)
			}
		}
		target.ShowYear, target.EpisodeTitle = sreq.Year, sreq.EpisodeTitle
		if !sreq.Released.IsZero() {
			target.AirDate = sreq.Released.UTC().Format("2006-01-02")
		}
		target.FileName, target.BroadcastDate = rel.FileName, broadcastDate
		if sreq.Season == 0 {
			target.ShowTitles, target.SpecialTitles = specialShowTitles(sreq), sreq.SpecialTitles
		}
		target.AbsoluteEpisode = releaseparse.AnimeSearchEpisode(sreq)
		target.Cour, target.CourEpisode, target.Anime = sreq.Cour, sreq.CourEpisode, sreq.Anime
		if !keepCour {
			target.Cour, target.CourEpisode = 0, 0
		}
		target.ExpectedIDs, target.ReportedIDs = sreq.IDs, rel.ReportedTitleIDs()
		rel.Target = &target
		return rel // enrich cached identities without deriving their ID again
	}
	var airDate string
	if !sreq.Released.IsZero() {
		airDate = sreq.Released.UTC().Format("2006-01-02")
	}
	target := core.ReleaseTarget{AbsoluteEpisode: releaseparse.AnimeSearchEpisode(sreq), Aliases: aliases, Cour: sreq.Cour, CourEpisode: sreq.CourEpisode, Anime: sreq.Anime, Season: targetSeason, Episode: targetEpisode, AirDate: airDate, BroadcastDate: broadcastDate, CrosswalkPack: crosswalkPack, ShowYear: sreq.Year, EpisodeTitle: sreq.EpisodeTitle, ExpectedIDs: sreq.IDs, ReportedIDs: rel.ReportedTitleIDs(), FileName: rel.FileName}
	if alternate || hasAliases || sreq.EpisodeCrosswalk != nil {
		target.CanonicalSeason, target.CanonicalEpisode = sreq.Season, sreq.Episode
	}
	if !keepCour {
		target.Cour, target.CourEpisode = 0, 0
	}
	if sreq.EpisodeCrosswalk != nil {
		target.EpisodeOrder = sreq.EffectiveEpisodeOrder()
	}
	if sreq.Season == 0 {
		target.ShowTitles, target.SpecialTitles = specialShowTitles(sreq), sreq.SpecialTitles
	}
	if rel.Info.FullSeason || rel.UsenetEpisodePack() {
		target.PackID = rel.ID
		rel.ID = core.TargetReleaseID(rel.ID, target)
	}
	rel.Target = &target
	return rel
}

// withSeasonShowTitle records a season-specific series title admitted by
// seasonRequest on the release target so playback open-time checks accept the
// same on-demand or debrid release without broadening the show's aliases.
func withSeasonShowTitle(rel core.Release, sreq core.SearchRequest, seasonTitle string) core.Release {
	if seasonTitle == "" || sreq.Type != core.TypeEpisode || sreq.Season <= 0 || sreq.Episode <= 0 {
		return rel
	}
	if rel.Target == nil && !rel.OpensOnDemand() && rel.StremioEpisodeIMDb == "" {
		return rel
	}
	if rel.Target == nil {
		targetSeason, targetEpisode := releaseNumbers(rel, sreq)
		var airDate string
		if !sreq.Released.IsZero() {
			airDate = sreq.Released.UTC().Format("2006-01-02")
		}
		rel.Target = &core.ReleaseTarget{
			AbsoluteEpisode: releaseparse.AnimeSearchEpisode(sreq),
			Aliases:         core.EpisodeAliases(sreq),
			Cour:            sreq.Cour,
			CourEpisode:     sreq.CourEpisode,
			Anime:           sreq.Anime,
			Season:          targetSeason,
			Episode:         targetEpisode,
			AirDate:         airDate,
			ShowYear:        sreq.Year,
			EpisodeTitle:    sreq.EpisodeTitle,
			ExpectedIDs:     sreq.IDs,
			ReportedIDs:     rel.ReportedTitleIDs(),
			FileName:        rel.FileName,
		}
	} else {
		target := *rel.Target
		rel.Target = &target
	}
	if !slices.Contains(rel.Target.ShowTitles, seasonTitle) {
		rel.Target.ShowTitles = append(slices.Clone(rel.Target.ShowTitles), seasonTitle)
	}
	return rel
}

// retargetPack targets a season pack release at another episode in the season,
// deriving that episode's stable TargetReleaseID from the original pack ID.
func retargetPack(rel core.Release, sreq core.SearchRequest) core.Release {
	if !rel.Info.FullSeason {
		return rel
	}
	if rel.Target != nil && rel.Target.PackID != "" {
		rel.ID = rel.Target.PackID
	}
	// An add-on can return a season torrent with a GUID and URL pointing
	// at just the episode it was asked for. Keep the direct episode result
	// intact and make the shared copy select from the torrent by episode.
	if guid, _, scoped := strings.Cut(rel.GUID, "/"); scoped &&
		strings.HasPrefix(guid, "btih:") && rel.InfoHash != "" && rel.MagnetURL != "" {
		rel.GUID = guid
		rel.ID = torrentPackIdentity(rel)
		rel.ContentID = ""
		rel.Size = 0
		rel.StreamURL, rel.StreamOrigin, rel.StreamProvider = "", "", ""
		rel.StreamHeaders, rel.AddonStream, rel.AddonSubtitles = nil, nil, nil
		rel.PlainAddonStream, rel.StreamOnDemand, rel.StreamUncached = false, false, false
	}
	// The new target selects files for the requested episode.
	rel.FileName = ""
	rel.Target = nil
	return withTarget(rel, sreq)
}

// packIdentity returns a stable key grouping the same season pack across episodes.
func packIdentity(rel core.Release) string {
	if !rel.Info.FullSeason {
		return ""
	}
	if id := torrentPackIdentity(rel); id != "" {
		return id
	}
	if rel.Target != nil && rel.Target.PackID != "" {
		return rel.Target.PackID
	}
	if rel.InfoHash != "" {
		return "h:" + rel.InfoHash
	}
	if rel.GUID != "" {
		return rel.Indexer + "|" + rel.GUID
	}
	return rel.ID
}

// A stream add-on's per-file GUIDs still name one shared torrent.
func torrentPackIdentity(rel core.Release) string {
	guid, _, _ := strings.Cut(rel.GUID, "/")
	if strings.HasPrefix(guid, "btih:") && rel.InfoHash != "" {
		return cmp.Or(rel.IndexerID, rel.Indexer) + "|" + guid
	}
	return ""
}

// sizedForEpisode hides a season pack's total size from per-runtime size
// checks and bitrate estimates. A combined multi-episode file ("S01E01-E02")
// holds every episode it names, so its per-episode size is the total divided
// by that count, matching the combined runtime those checks compare against.
func sizedForEpisode(rel core.Release) core.Release {
	if rel.Info.FullSeason {
		rel.Size = 0
	} else if n := len(rel.Info.Episodes); n > 1 && rel.Size > 0 {
		rel.Size /= int64(n)
	}
	return rel
}

func packCoversSeason(info core.ReleaseInfo, season int) bool {
	if len(info.Seasons) == 0 {
		return true // "Complete series": the file chooser verifies the episode
	}
	for _, s := range info.Seasons {
		if s == season {
			return true
		}
	}
	return false
}

func fallbackHeight(info core.ReleaseInfo) int {
	if info.Height == 0 && info.Source == core.SourceDVD {
		return 480
	}
	return floorHeight(info)
}

// SourcesChanged invalidates remembered results when a database-backed source changes.
func (s *Service) SourcesChanged(ctx context.Context) { s.forgetSourceResults(ctx) }

// episodeIdentityEvidence distinguishes corroboration from absence of a
// contradiction. Query IDs and a generic/missing episode subtitle prove nothing.
func episodeIdentityEvidence(rel core.Release, req core.SearchRequest) bool {
	matched, conflict := releaseparse.CompareTitleIDs(rel.ReportedTitleIDs(), req.IDs)
	if conflict {
		return false
	}
	year := episodeSeriesYearFor(rel, nil, req)
	return matched || (year > 0 && req.Year > 0 && releaseparse.SeriesYearMatches(year, req.Year)) ||
		releaseparse.EpisodeTitleEvidence(rel.Name, req.EpisodeTitle) ||
		releaseparse.EpisodeMatchesAirDate(rel.Info, req.Released)
}

func stripTrailingSeasonNumber(title string, season int) (string, bool) {
	if season < 2 {
		return "", false
	}
	suffix := strconv.Itoa(season)
	trimmed := strings.TrimSpace(title)
	if !strings.HasSuffix(trimmed, suffix) {
		return "", false
	}
	base := trimmed[:len(trimmed)-len(suffix)]
	if base == "" {
		return "", false
	}
	lastRune, _ := utf8.DecodeLastRuneInString(base)
	if lastRune == ' ' || lastRune == '-' {
		base = strings.TrimSpace(strings.TrimRight(base, "-"))
		return base, base != ""
	}
	if lastRune >= 128 && unicode.IsLetter(lastRune) {
		return strings.TrimSpace(base), true
	}
	return "", false
}

// languageConflict reports that a release names its audio languages and
// none of them is the title's original language (a dub or a different show).
// It uses the shared release-language parser, so no platform or language is
// special-cased. Multi-language releases never conflict.
func languageConflict(rel core.Release, t *core.Title) bool {
	if t == nil || t.Language == "" {
		return false
	}
	info := rel.Info
	if info.Title == "" {
		info = releaseparse.Parse(rel.Name)
	}
	named := false
	for _, l := range info.Languages {
		if l == releaseparse.LanguageMulti || l == releaseparse.LanguageDual {
			return false
		}
		named = true
		if releaseparse.LanguageMatch(l, t.Language) != releaseparse.LanguageNoMatch {
			return false
		}
	}
	return named
}

// episodeRegionConflict is language evidence used to break otherwise equal
// rankings for known namesakes.
func episodeRegionConflict(rel core.Release, t *core.Title) bool { return languageConflict(rel, t) }

// belowPreferredQuality is ranking evidence, never permission to exceed a ceiling.
func belowPreferredQuality(info core.ReleaseInfo, profile core.QualityProfile) bool {
	if h := floorHeight(info); profile.MinHeight > 0 && h > 0 && h < profile.MinHeight {
		return true
	}
	if len(profile.AllowedQualities) == 0 {
		return false
	}
	for _, quality := range profile.AllowedQualities {
		if qualityGateMatch(quality, info) {
			return false
		}
	}
	return true
}
