package runner_test

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

var (
	roundsSeed  = flag.Uint64("rounds-seed", 0, "run TestRandomRounds with this seed alone")
	roundsMany  = flag.Uint64("rounds-seeds", 6, "run it with so many seeds")
	roundsFrom  = flag.Uint64("rounds-from", 1, "from this one on")
	roundsTurns = flag.Int("rounds-turns", 0, "and for so many turns of the leader")
	roundsTell  = flag.Bool("rounds-tell", false, "and say all that happens")
)

// crowd is a household in which titles are kept in one to five versions, for persons and for
// lists, with two accounts and four sources. The runner, the matcher, the resolver, the lists and
// the store are the real ones; the sources, the accounts and the clock are not.
//
// Its judge knows nothing of rounds, nor of which jobs search. It goes by what can be seen from
// outside: each question that a source has (when, for which title, on whose share), each add and
// fetch that is sent, the versions that are wanted at that moment, their copies, when each is to be
// looked for next, and whether a version had a step. That a job ended is no reason for a missing
// copy: the judge has to know one by itself.
type crowd struct {
	*testing.T
	r        *rand.Rand
	now      time.Time
	db       *sql.DB
	st       *keep.Store
	service  keep.Service
	rules    *resolver.Service
	cfg      config.Config
	accounts []*crowdAccount
	sources  []*crowdSource
	usenet   bool
	run      runner.Runner
	matches  *match.Sources
	turn     func(context.Context) error

	trace  []string
	wrong  map[string]int
	titles []core.RatingKey
	films  int64 // so many there were
	// What the household keeps: the profile of each version, how many of them a new title gets,
	// and the titles that are on its list.
	house  [crowdVersions]int
	many   map[core.RatingKey]int
	listed map[core.RatingKey]bool
	stamps int

	// seq counts all that happens, for much of it happens at the same instant.
	seq  int
	step *crowdStep  // the one at work
	asks []*crowdAsk // of the turn at work
	last map[core.RatingKey]*crowdAsk
	// answer is the last one whose answer other versions can go by.
	answer map[core.RatingKey]*crowdAsk
	vain   map[core.RatingKey][]time.Time
	// Of each version: when it had a step last, when it was changed, let go or pressed for, and
	// when a person last had it searched for.
	stepped, changed, pressed map[int64]int
	lastPress                 map[core.RatingKey]time.Time
	person                    map[int64]bool          // jobs that are a person's since a press
	sends                     map[int64]int           // the adds that left for a job
	picks                     map[int64][2]string     // the content that a version has to have, or had before
	chose                     map[int64]bool          // the versions that a person picked a release for at some time
	walked                    map[core.RatingKey]bool // the titles that a person had searched for with others

	claims, searches, vains int
	lefts                   int    // turns that left something that is due
	calm                    bool   // nothing happens any more
	then                    func() // happens in the middle of the next step, in place of an event
	// loads, if set, is how long an account loads a release that is sent there; zero: it refuses it.
	loads func(core.Release) time.Duration
	// journal are the adds that an account took, by their claims. What became of one is read there
	// if its step did not write it down.
	journal map[string]debrid.KeepClaim
	tries   int  // how many a job may try
	few     bool // it is one, or was until the leader looks, who has those go on that ended with it
}

type crowdStep struct {
	job    keep.Job
	within bool
}

// crowdAsk is one search, as the sources saw it.
type crowdAsk struct {
	seq    int
	at     time.Time
	key    core.RatingKey
	by     int64 // the version whose step it was
	pick   bool  // it is for the release that a person picked, and of use to no other version
	to     []crowdPart
	wants  []crowdRow     // the versions at that moment
	turns  map[int64]bool // the versions that had their turn in it
	came   bool           // an add or a fetch was sent in one of these
	closed bool           // it is counted, or somebody pressed since
}

// crowdPart is the part of one source.
type crowdPart struct {
	source string
	person bool // on whose share
	asked  bool // it had the question
	spared bool // it had nothing left for lists
}

func (a *crowdAsk) reached() bool {
	return slices.ContainsFunc(a.to, func(p crowdPart) bool { return p.asked })
}

type crowdAccount struct {
	id        string
	full      time.Time
	surprises bool      // it says only at the add that it is full, and never until when
	said      time.Time // until when it asked to be left alone
	refuses   time.Time // until when it takes no torrent, whatever is sent
	items     map[string]*crowdItem
}

type crowdItem struct {
	id    string
	until time.Time // of its download
	fails bool
}

type crowdSource struct {
	core.IndexerSource
	lists, all time.Time // until when its day is over for lists, and for all
	fails      bool
	rows       map[string]bool // the releases that it has, by their id
}

const crowdInstall = "0123456789abcdef0123456789abcdef"

// crowdVersions is how many versions a title can have. The profile of each is one of two, its own
// number or that and five.
const crowdVersions = 5

// crowdVersion is what the profile of that number wants: its height and its sources.
func crowdVersion(n int) (height int, sources string) {
	return []int{1080, 2160, 1080, 720, 1080, 720, 1080, 1080, 720, 2160}[n], []string{"", "ab", "a", "bn", "bc", "ac", "b", "bc", "a", "bn"}[n]
}

func crowdSlot(n int) string { return []string{keep.AutoSlot, "v1", "v2", "v3", "v4"}[n%crowdVersions] }

func crowdProfile(n int) string { return fmt.Sprint("crowd", n) }

func crowdNumber(profile string) int { return int(profile[len(profile)-1] - '0') }

func crowdMay(n int, source string) bool {
	_, of := crowdVersion(n)
	return of == "" || strings.Contains(of, source[:1])
}

// crowdKey is title number n: every other one is an episode.
func crowdKey(n int64) core.RatingKey {
	if n%2 == 0 {
		return core.EpisodeKey(n, 1, 2)
	}
	return core.MovieKey(n)
}

var crowdBegins = time.UnixMilli(1_900_000_000_000)

// crowdInCinemas reports whether that title is a film that is not out on disc yet.
func crowdInCinemas(key core.RatingKey) bool {
	return key.Kind() != core.KindEpisode && key.TMDB()%3 == 0
}

// crowdTitle is that title. Some films are in cinemas still: Ether does not search for them by
// itself, but does so when somebody asks for it.
func crowdTitle(key core.RatingKey) *core.Title {
	n := int(key.TMDB())
	name := "The " + []string{"Amber", "Bitter", "Copper", "Distant", "Empty", "Frozen", "Golden"}[n%7] + " " + []string{"Harbor", "Island", "Jungle", "Kitchen", "Lantern"}[n%5]
	t := &core.Title{Key: key, Type: core.TypeMovie, IDs: core.IDs{TMDB: key.TMDB()}, ShowIDs: core.IDs{TMDB: key.TMDB()}, Title: name, Year: 1970 + n%50, Runtime: 100 * time.Minute, Released: time.Date(1970+n%50, 3, 1, 0, 0, 0, 0, time.UTC)}
	switch {
	case key.Kind() == core.KindEpisode:
		t.Type, t.ShowTitle, t.ShowKey, t.Season, t.Episode = core.TypeEpisode, name, core.ShowKey(key.TMDB()), 1, 2
	case crowdInCinemas(key):
		t.Released, t.HomeReleaseChecked = crowdBegins.AddDate(0, 0, -20), true
		t.Year = t.Released.Year()
	}
	return t
}

// crowdName is what the files and the releases of a title are called.
func crowdName(key core.RatingKey) string {
	of := crowdTitle(key)
	name := strings.ReplaceAll(of.Title, " ", ".")
	if of.Type == core.TypeEpisode {
		return name + ".S01E02"
	}
	return fmt.Sprintf("%s.%d", name, of.Year)
}

// crowdRelease is number n of a source for a title in a height.
func crowdRelease(title core.RatingKey, source string, height, n int) core.Release {
	id := fmt.Sprintf("%s%d-%d-%d", source[:1], title.TMDB(), height, n)
	r := core.Release{ID: id, GUID: id, IndexerID: source, Indexer: source, Protocol: core.ProtocolTorrent, Size: int64(height) * 4_000_000,
		Name: fmt.Sprintf("%s.%dp.WEB-DL.H264-%s%d", crowdName(title), height, strings.ToUpper(source[:1]), n)}
	if source == "news" {
		r.Protocol, r.NZBURL = core.ProtocolUsenet, "https://news.invalid/"+id
	} else {
		r.InfoHash = fmt.Sprintf("%02x%02x%04x%032x", source[0], n, height, title.TMDB())
	}
	return r
}

func newCrowd(t *testing.T, seed uint64) *crowd {
	c := &crowd{T: t, r: rand.New(rand.NewPCG(seed, 1)), now: crowdBegins, db: store.OpenTest(t), wrong: map[string]int{}, house: [crowdVersions]int{0, 1, 2, 3, 4}, journal: map[string]debrid.KeepClaim{},
		many: map[core.RatingKey]int{}, listed: map[core.RatingKey]bool{}, last: map[core.RatingKey]*crowdAsk{}, answer: map[core.RatingKey]*crowdAsk{}, vain: map[core.RatingKey][]time.Time{},
		stepped: map[int64]int{}, changed: map[int64]int{}, pressed: map[int64]int{}, lastPress: map[core.RatingKey]time.Time{}, person: map[int64]bool{}, sends: map[int64]int{}, picks: map[int64][2]string{}, chose: map[int64]bool{}, walked: map[core.RatingKey]bool{}}
	waits := rand.New(rand.NewPCG(seed, 2)).Float64 // so that a seed is the same run each time
	runner.Jitters(t, waits)
	ctx := t.Context()
	clock := func() time.Time { return c.now }
	c.st = keep.NewStore(c.db, clock)
	c.st.SetDatabaseClock(func(context.Context) (time.Time, error) { return c.now, nil })
	c.tries = keep.FirstTries
	c.st.SetTries(func() int { return c.tries }, nil)
	v, err := vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: c.db})
	check(t, err)
	c.usenet = c.r.IntN(3) == 0
	c.cfg = config.Defaults(t.TempDir())
	base := c.cfg.Quality.Profiles[0]
	for n := range 2 * crowdVersions {
		p := base
		height, of := crowdVersion(n)
		p.Name, p.MinHeight, p.MaxHeight, p.FallbackBelowMin, p.Sources = crowdProfile(n), height, height, false, nil
		p.MinSizeMBPerMin, p.MaxSizeMBPerMin = 0, 0
		if of != "" {
			p.Sources = &core.ReleaseSources{}
			for _, id := range []string{"a", "b", "c", "news"} {
				if crowdMay(n, id) {
					p.Sources.Indexers = append(p.Sources.Indexers, id)
				}
			}
		}
		c.cfg.Quality.Profiles = append(c.cfg.Quality.Profiles, p)
	}
	for _, id := range []string{"a", "b", "c", "news"} {
		protocol := core.ProtocolTorrent
		if id == "news" {
			protocol = core.ProtocolUsenet
		}
		c.sources = append(c.sources, &crowdSource{IndexerSource: core.IndexerSource{ID: id, Name: id, Protocol: protocol}, rows: map[string]bool{}})
		c.cfg.Indexers = append(c.cfg.Indexers, config.Indexer{ID: id, Name: id, Enabled: true, Protocol: protocol, URL: "https://" + id + ".invalid"})
	}
	c.rules = resolver.New(c, nil, c.db, c.cfg, resolver.Options{Now: clock, Vault: v, KeepUsenet: func() bool { return c.usenet }, KeepMayFetch: func(core.Release) bool { return true }})
	t.Cleanup(func() { _ = c.rules.Close() })
	c.accounts = []*crowdAccount{{id: "one", items: map[string]*crowdItem{}}, {id: "two", items: map[string]*crowdItem{}}}
	creds := func() map[string]string { return map[string]string{"one": "one cred", "two": "two cred"} }
	yes := func() bool { return true }
	profile := func(context.Context, int64, core.RatingKey) (string, error) { return crowdProfile(c.house[0]), nil }
	c.service = keep.Service{Store: c.st, Enabled: yes, ProfileFor: profile, Configured: creds, ListNeeds: func(context.Context) ([]keep.ListNeed, error) { return nil, nil },
		Further: func(key core.RatingKey) []keep.Version { return c.household()[1:max(1, c.many[key])] }}
	c.st.IndexList(func() keep.ListAccounts { return keep.ListAccounts{Configured: creds()} })
	sources := match.Sources{Store: c.st, Vault: v, InstallID: crowdInstall, Download: yes, Jitter: waits,
		Title:  func(_ context.Context, k core.RatingKey) (*core.Title, error) { return crowdTitle(k), nil },
		Search: c.rules.SearchForKeep, Review: c.rules.ReviewForKeep, RankHeld: c.rules.RankHeldForKeep, Offered: c.rules.OfferedForKeep, Bars: c.rules.KeepBars,
		Episodes: func(_ context.Context, show core.RatingKey) ([]core.RatingKey, error) {
			return []core.RatingKey{crowdKey(show.TMDB())}, nil
		},
		Inventories: c.inventories, Add: c.add, AddIn: c.addIn,
		Claim: func(_ context.Context, id, _, _, _, _ string) (debrid.KeepClaim, bool, error) {
			claim, ok := c.journal[id]
			return claim, ok, nil
		},
		RemovalStarted: func(context.Context, string, string, string) (bool, error) { return false, nil },
		Home: func(context.Context, *core.Title) (match.HomeRules, error) {
			if c.step != nil && !c.calm && c.r.IntN(8) == 0 {
				c.say("  before it asks:")
				c.event(c.step.job.TitleKey)
			}
			return match.HomeRules{Mode: config.ModeDigital}, nil
		},
	}
	c.joins(&sources)
	if c.usenet {
		sources.Usenet = &match.Usenet{Set: func() string { return "set" }, Playing: func() bool { return false },
			SameQuality: func(_ string, a, b core.Release) bool { return a.Size == b.Size },
			Names:       func(r core.Release) (string, []string) { return r.IndexerID, []string{r.ID} },
			Stored:      func(context.Context, core.Release) (vault.Key, error) { return "", nil },
			Later:       func(r core.Release) (core.Release, bool) { return r, true },
			Fetch: func(ctx context.Context, r core.Release) (vault.Key, error) {
				if err := c.inTx(ctx, func(tx *sql.Tx) error { return core.KeepGrabFrom(ctx).Depart(ctx, tx, r.IndexerID, []string{r.ID}) }); err != nil {
					c.say("  nothing is fetched: %v", err)
					return "", err
				}
				c.say("  %s is fetched and refused", r.ID)
				c.comes()
				return "", errors.New("refused")
			},
			End: func(error, bool) (core.KeepFetchEnd, time.Time) { return core.KeepFetchRefused, time.Time{} }}
	}
	reads := match.ReconcileSources{Configured: func(string, string, string) bool { return true }, Observe: c.observe, Lookup: c.lookup, Claim: sources.Claim, Clock: c.st.DatabaseTime, Download: yes}
	c.run = runner.Runner{Store: c.st, Enabled: yes, AddsOn: yes, Reconcile: &runner.Reconcile{Evidence: reads.Pass}, NewPass: func(leader *keep.Store) runner.Step {
		return c.watched(sources.LeaderPass(leader))
	}, Versions: func() []keep.Version { return c.household()[1:] },
		Walks: func(leader *keep.Store) *keep.Walks {
			service := c.service
			service.Store = leader
			return &keep.Walks{Service: service}
		},
		Seasons: &runner.Seasons{Term: func(leader *keep.Store) *keep.Seasons {
			with := *c.matches
			with.Store = leader
			if with.Better == nil {
				with.Better = func(*core.Title, string, core.KeepCopy, core.KeepCopy) (core.KeepComparison, error) {
					return core.KeepComparison{}, nil
				}
			}
			return &keep.Seasons{Store: leader, BindBeside: with.BindBeside}
		}},
		Lists: func(leader *keep.Store) *keep.Lists {
			return &keep.Lists{Store: leader, Profile: profile, InVersions: c.service.InVersions, AddsOn: yes, Read: func(context.Context, string) (keep.ListReading, error) {
				return keep.ListReading{Titles: slices.Sorted(maps.Keys(c.listed)), Stamp: keep.ListStamp{"a": fmt.Sprint(c.stamps)}, Settled: true, Exact: true}, nil
			}}
		}}
	_, err = c.service.SwitchOnList(ctx, crowdOwner, keep.ListChoice{Source: "a:1"})
	check(t, err)
	c.turn = runner.LedTerm(c.run, "node")
	c.titles = make([]core.RatingKey, 3)
	for i := range c.titles {
		c.another(i)
	}
	return c
}

var crowdOwner = keep.Principal{ID: 1, Owner: true}

// household is the versions that the household has, with the profile that each has now.
func (c *crowd) household() (out []keep.Version) {
	for slot, n := range c.house {
		out = append(out, keep.Version{ID: crowdSlot(slot), Profile: crowdProfile(n)})
	}
	return out
}

// lists has the list with or without this title, as its next reading says.
func (c *crowd) lists(key core.RatingKey, on bool) {
	if delete(c.listed, key); on {
		c.listed[key] = true
	}
	c.stamps++
	c.exec(`UPDATE keep_lists SET look_at=?`, c.now.UnixMilli())
}

func (c *crowd) say(format string, args ...any) {
	line := c.now.Format("02 15:04:05 ") + fmt.Sprintf(format, args...)
	if c.trace = append(c.trace, line); *roundsTell {
		fmt.Println(line)
	}
}

// violates notes that a sentence does not hold, and what led to it for the first time.
func (c *crowd) violates(what, format string, args ...any) {
	if c.wrong[what]++; c.wrong[what] == 1 {
		c.say("WRONG: %s: %s", what, fmt.Sprintf(format, args...))
		c.Errorf("%s: %s\n%s", what, fmt.Sprintf(format, args...), strings.Join(c.trace[max(0, len(c.trace)-45):], "\n"))
	}
}

// stock changes what the sources have for a title.
func (c *crowd) stock(key core.RatingKey) {
	for _, s := range c.sources {
		for _, height := range []int{720, 1080, 2160} {
			for n := range 2 {
				s.rows[crowdRelease(key, s.ID, height, n).ID] = c.r.IntN(3) == 0
			}
		}
	}
}

func (c *crowd) exec(q string, args ...any) {
	c.Helper()
	_, err := c.db.ExecContext(c.Context(), q, args...)
	check(c.T, err)
}

func (c *crowd) inTx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := do(tx); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.Commit()
}

// another title takes the place of number i, in one to five versions, for a person or a list.
func (c *crowd) another(i int) {
	if key := c.titles[i]; key != 0 {
		c.forget(key)
	}
	c.films++
	key := crowdKey(c.films)
	c.titles[i], c.many[key] = key, 1+c.r.IntN(crowdVersions)
	c.stock(key)
	if c.r.IntN(2) == 0 {
		c.lists(key, true)
		c.say("a list has %s, for %d versions", key, c.many[key])
		return
	}
	_, err := c.service.Keep(c.Context(), crowdOwner, key)
	check(c.T, err)
	c.lastPress[key] = c.now
	c.say("a person keeps %s in %d versions", key, c.many[key])
}

// forget drops a title and all that is known of it.
func (c *crowd) forget(key core.RatingKey) {
	c.lists(key, false)
	for _, v := range c.versions(key) {
		delete(c.picks, v.id)
		delete(c.pressed, v.id)
		c.changed[v.id] = c.seq
	}
	for _, table := range []string{"keep_list_titles", "keep_walk_titles", "keep_dispatches", "keep_jobs", "keep_bindings"} {
		c.exec(`DELETE FROM `+table+` WHERE title_key=?`, key)
	}
	c.exec(`DELETE FROM keep_reasons WHERE keep_id IN (SELECT id FROM keep_titles WHERE title_key=?)`, key)
	c.exec(`DELETE FROM keep_titles WHERE title_key=? AND version_of IS NOT NULL`, key)
	c.exec(`DELETE FROM keep_titles WHERE title_key=?`, key)
}

// setVersions has a person choose the first n versions for a title. flip is one that gets its
// other profile then, less than nothing for none.
func (c *crowd) setVersions(key core.RatingKey, n, flip int) {
	c.seq++
	of, had := c.household()[:n], c.versions(key)
	for i := range of {
		if at := slices.IndexFunc(had, func(v crowdRow) bool { return v.n%crowdVersions == i }); at >= 0 {
			of[i].Profile = crowdProfile(had[at].n)
		}
		if i == flip {
			of[i].Profile = crowdProfile((crowdNumber(of[i].Profile) + crowdVersions) % (2 * crowdVersions))
		}
	}
	check(c.T, c.service.SetVersions(c.Context(), crowdOwner, key, of, nil))
	c.say("a person has %s in %v", key, of)
	now := c.versions(key)
	if slices.ContainsFunc(now, func(v crowdRow) bool {
		return !slices.ContainsFunc(had, func(o crowdRow) bool { return o.id == v.id })
	}) {
		c.anew(key) // one more version is a person's press, and another profile none
	}
	for _, v := range had {
		if !slices.ContainsFunc(now, func(o crowdRow) bool { return o.id == v.id && o.n == v.n }) {
			c.changed[v.id] = c.seq
		}
		if !slices.ContainsFunc(now, func(o crowdRow) bool { return o.id == v.id }) {
			delete(c.picks, v.id)
		}
	}
	for _, v := range now {
		if v.job.ID != 0 && !slices.ContainsFunc(had, func(o crowdRow) bool { return o.id == v.id }) {
			c.pressed[v.id], c.person[v.job.ID] = c.seq, true
			c.anew(key)
		}
	}
}

// begins makes this job of a version, in place of the one that it has.
func (c *crowd) begins(id int64, j keep.Job) keep.Job {
	c.exec(`UPDATE keep_jobs SET status='cancelled',park='',flag_at=NULL,wait_provider_id='',wait_account_fp='',selection_stop='',due_at=NULL,revision=revision+1,owner_node='',lease_until=0 WHERE keep_id=? AND status IN ('queued','running','waiting')`, id)
	j.KeepID = id
	j, err := c.st.AddJob(c.Context(), j)
	check(c.T, err)
	return j
}

type crowdRow struct {
	id, revision int64
	n            int  // of its profile
	wanted       bool // somebody wants its title
	hold         string
	job          keep.Job
	rank         int
	// looks: it is time that it is looked for by what it is wanted as now, or it waits for an
	// account, for which any other release may do as well. It has no copy, none on
	// its way, and none that a person chose for it.
	looks bool
}

func (c *crowd) versions(key core.RatingKey) (out []crowdRow) {
	c.Helper()
	ctx := c.Context()
	rows, err := c.db.QueryContext(ctx, `SELECT t.id,t.revision,t.profile,COALESCE((SELECT h.content_key FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE b.keep_id=t.id),''),
 COALESCE((SELECT j.id FROM keep_jobs j WHERE j.keep_id=t.id AND j.status IN ('queued','running','waiting')),0),COALESCE((SELECT j.rank FROM keep_jobs j WHERE j.keep_id=t.id AND j.status IN ('queued','running','waiting')),0),
 EXISTS(SELECT 1 FROM keep_reasons w JOIN keep_titles f ON f.id=w.keep_id WHERE f.title_key=t.title_key AND w.reason<>'left')
 FROM keep_titles t WHERE t.title_key=? AND t.scope='title' ORDER BY t.id`, key)
	check(c.T, err)
	defer rows.Close()
	for rows.Next() {
		var r crowdRow
		var profile string
		check(c.T, rows.Scan(&r.id, &r.revision, &profile, &r.hold, &r.job.ID, &r.rank, &r.wanted))
		r.n = crowdNumber(profile)
		out = append(out, r)
	}
	check(c.T, rows.Err())
	check(c.T, rows.Close())
	for i := range out {
		if id := out[i].job.ID; id != 0 {
			j, err := c.st.Job(ctx, id)
			check(c.T, err)
			at := j.Due(c.now) || j.WaitsForAccount()
			switch {
			case c.picked(j), j.KeepRevision != out[i].revision:
				at = false // for that release alone, or for what nobody wants any more
			case c.sends[id] >= c.tries:
				at = false // it is over at its next look, and nothing that is found is of use to it
			case j.Outcome == keep.JobDownloading:
				at = false // it follows the add of another version, and a question is of no use to it
			case crowdInCinemas(key) && (j.Kind == keep.JobAdd || j.Outcome == keep.JobNoRelease):
				at = false // it waits for the film, unless somebody pressed for it and had no answer yet
			case c.walked[key] && j.Outcome == keep.JobNoRelease && c.walks():
				at = false // the list of titles that are searched for says when it is its turn
			}
			out[i].job, out[i].looks = j, at && out[i].hold == "" && !c.openOf(out[i].id)
		}
	}
	return out
}

// picked reports whether j is for a release that a person picked for its version.
func (c *crowd) picked(j keep.Job) bool { return c.chose[j.KeepID] && j.Reason == keep.ReasonPicked }

// walks reports whether a list of titles is searched for.
func (c *crowd) walks() (on bool) {
	check(c.T, c.db.QueryRowContext(c.Context(), `SELECT EXISTS(SELECT 1 FROM keep_walks WHERE ended_at=0)`).Scan(&on))
	return on
}

// openOf reports whether an add of that version is open.
func (c *crowd) openOf(id int64) bool {
	var n int
	check(c.T, c.db.QueryRowContext(c.Context(), `SELECT COUNT(*) FROM keep_dispatches WHERE keep_id=?`, id).Scan(&n))
	return n > 0
}

// The accounts.

func (c *crowd) account(id string) *crowdAccount {
	return c.accounts[slices.IndexFunc(c.accounts, func(a *crowdAccount) bool { return a.id == id })]
}

func (c *crowd) state(i *crowdItem) debrid.ObservedState {
	switch {
	case c.now.Before(i.until):
		return debrid.ObservedTransfer
	case i.fails:
		return debrid.ObservedFailed
	}
	return debrid.ObservedFinished
}

func (c *crowd) files(_ context.Context, hash, _ string) ([]debrid.KeepFile, error) {
	return []debrid.KeepFile{{Path: c.fileOf(hash), Size: 2 << 30, Selected: true}}, nil
}

// fileOf is the film in a torrent.
func (c *crowd) fileOf(hash string) string {
	var n int64
	_, err := fmt.Sscanf(hash[8:], "%x", &n)
	check(c.T, err)
	return crowdName(crowdKey(n)) + ".mkv"
}

func (c *crowd) inventories(context.Context) (out []debrid.KeepInventory) {
	for _, a := range c.accounts {
		out = append(out, c.inventory(a))
	}
	return out
}

func (c *crowd) inventory(a *crowdAccount) debrid.KeepInventory {
	in := debrid.KeepInventory{ProviderID: a.id, Kind: config.DebridRealDebrid, Fingerprint: a.id + " user", CredentialFP: a.id + " cred", Items: map[string][]debrid.KeepItem{},
		Current: func() bool { return true }, Files: c.files, Refresh: func(context.Context) debrid.KeepInventory { return c.inventory(a) }}
	for hash, i := range a.items {
		if s := c.state(i); s != debrid.ObservedFailed {
			in.Items[hash] = []debrid.KeepItem{{ID: i.id, State: s}}
		}
	}
	return in
}

func (c *crowd) addIn(_ context.Context, id string, _ debrid.KeepNeed) time.Duration {
	a := c.account(id)
	until := a.full
	if a.surprises {
		until = a.said
	}
	return max(0, until.Sub(c.now))
}

func (c *crowd) observe(ctx context.Context, id string, _ func(context.Context) (time.Time, error)) debrid.Observation {
	a := c.account(id)
	o := debrid.Observation{ProviderID: id, Kind: config.DebridRealDebrid, AccountFP: id + " user", CredentialFP: id + " cred", At: c.now, Coverage: debrid.CoverageComplete, Absence: true, Current: func() bool { return true }, Files: c.files}
	for hash, i := range a.items {
		o.Rows = append(o.Rows, debrid.ObservedItem{Kind: debrid.ObservedTorrent, ID: i.id, Hash: hash, State: c.state(i)})
	}
	return o
}

func (c *crowd) lookup(_ context.Context, id, _ string, _ debrid.ItemKind, item string) debrid.KeepLookup {
	for hash, i := range c.account(id).items {
		if i.id == item {
			return debrid.KeepLookup{Kind: debrid.ObservedTorrent, Answer: debrid.KeepPresent, Hash: hash, State: c.state(i), Progress: 1, At: c.now}
		}
	}
	return debrid.KeepLookup{Kind: debrid.ObservedTorrent, Answer: debrid.KeepGone, At: c.now}
}

func (c *crowd) add(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
	a := c.account(id)
	if a.full.After(c.now) {
		if a.said = a.full; a.surprises {
			a.said = c.now.Add(time.Duration(1+c.r.IntN(12)) * time.Minute)
		}
		c.say("  %s is full until %s", id, a.said.Format("15:04"))
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, &core.SourceCooldownError{Until: a.said, Cause: core.ErrWaitingForSlot}
	}
	c.claims++
	claim := fmt.Sprint("claim ", c.claims)
	if err := q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: claim, CachedOnly: !q.Download}); err != nil {
		c.say("  nothing is sent: %v", err) // somebody changed it since the step began
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, err
	}
	r := debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ProviderID: id, Kind: config.DebridRealDebrid, CredentialFP: id + " cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: claim, ItemKind: "torrent", ItemID: "item " + claim, Origin: "created", Proof: "strong"}
	item := &crowdItem{id: r.ItemID}
	c.comes()
	if c.step != nil {
		c.sends[c.step.job.ID]++
	}
	how := c.r.IntN(6)
	if a.refuses.After(c.now) {
		how = 0
	}
	loads := time.Duration(1+c.r.IntN(90)) * time.Minute
	if c.loads != nil {
		if loads, how = c.loads(q.Release), 2; loads == 0 {
			how = 0
		}
	}
	switch how {
	case 0:
		c.say("  %s refuses %s", id, q.Release.ID)
		r.Outcome, r.ItemID = debrid.KeepRejected, ""
		return r, nil
	case 1, 2:
		item.until, item.fails, r.Outcome = c.now.Add(loads), how == 1, debrid.KeepPending
	}
	c.journal[claim] = debrid.KeepClaim{ClaimID: claim, InstallID: crowdInstall, ProviderID: id, CredentialFP: r.CredentialFP, InfoHash: q.Release.InfoHash, Lane: "keep-add", State: "acked", Origin: r.Origin, Proof: r.Proof, ItemKind: r.ItemKind, ItemID: r.ItemID}
	c.say("  %s takes %s: %s", id, q.Release.ID, r.Outcome)
	a.items[q.Release.InfoHash] = item
	return r, nil
}

// comes notes that an add or a fetch was sent in a step that goes by the last answer.
func (c *crowd) comes() {
	if c.step == nil {
		return
	}
	if a := c.last[c.step.job.TitleKey]; a != nil && a.turns[c.step.job.KeepID] {
		a.came = true
	}
}

// The sources, as the one indexer that the resolver asks.

func (c *crowd) Name() string { return "crowd" }
func (c *crowd) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return nil, errors.New("no NZB")
}

func (c *crowd) Search(ctx context.Context, q core.SearchRequest) (rows []core.Release, err error) {
	c.Helper()
	if c.step == nil || crowdName(c.step.job.TitleKey) != crowdName(cmp.Or(q.ItemKey, c.step.job.TitleKey)) {
		c.Errorf("a search for %s outside its step", q.ItemKey)
		return nil, core.ErrSourceUnavailable
	}
	key := c.step.job.TitleKey
	c.seq++
	a := &crowdAsk{seq: c.seq, at: c.now, key: key, by: c.step.job.KeepID, pick: c.picked(c.step.job), wants: c.versions(key), turns: map[int64]bool{c.step.job.KeepID: true}}
	if c.step.within {
		c.violates("no turn within a round searches", "version %s of %s does", c.name(a.by), key)
	}
	said := ""
	for _, s := range c.sources {
		if s.Protocol == core.ProtocolUsenet && !c.usenet || !q.Sources.MayAsk(s.IndexerSource) {
			continue
		}
		to := crowdPart{source: s.ID, person: c.isPerson(ctx, s.IndexerSource)}
		own, part := core.WithSourceAnswers(context.Background())
		how := "answers"
		switch until := s.all; {
		case until.After(c.now) || !to.person && s.lists.After(c.now):
			// The answer to a list does not say whether a person would have had more.
			if how = "is spent"; !until.After(c.now) {
				until, how = s.lists, "is spent for lists"
				to.spared = true
			}
			core.NoteSourceAnswer(own, core.SourceHeld, until, core.KeepCoverageIndexerShare)
			core.NoteSourceMissing(own, s.IndexerSource)
			core.NoteKeepMiss(ctx, &core.KeepShareError{Kind: core.KeepCoverageIndexerShare, Until: until, Err: core.ErrBudgetExhausted})
		case s.fails:
			how, to.asked = "fails", true
			core.NoteSourceAnswer(own, core.SourceFailed, time.Time{})
			core.NoteSourceMissing(own, s.IndexerSource)
			core.NoteSearchIncomplete(ctx)
		default:
			to.asked = true
			core.NoteSourceAnswer(own, core.SourceAnswered, time.Time{})
			for _, height := range []int{720, 1080, 2160} {
				for n := range 2 {
					if rel := crowdRelease(key, s.ID, height, n); s.rows[rel.ID] {
						rows = append(rows, rel)
					}
				}
			}
		}
		a.to = append(a.to, to)
		said += fmt.Sprintf(", %s %s", s.ID, how)
		if to.person {
			said += " a person"
		}
		core.NoteSourcePart(ctx, s.IndexerSource, part)
	}
	c.searches++
	c.say("  asks for version %s of %s%s: %d rows", c.name(a.by), key, said, len(rows))
	c.ends(key)
	c.last[key], c.asks = a, append(c.asks, a)
	if !c.calm && c.r.IntN(8) == 0 {
		c.say("  while it asks:")
		c.event(key)
	}
	return rows, nil
}

// ends counts the last search of a title if it was in vain, now that all who go by it had their
// turn: nothing was sent, none of them has a copy, and one waits for an account. A search that a
// list of titles makes is for those that have one too, and whoever finds that again has an answer.
func (c *crowd) ends(key core.RatingKey) {
	a := c.last[key]
	if a == nil || a.closed || !a.reached() {
		return
	}
	a.closed = true
	waits := false
	for _, v := range c.versions(key) {
		i := slices.IndexFunc(a.wants, func(o crowdRow) bool { return o.id == v.id })
		if i < 0 || v.hold != a.wants[i].hold || a.turns[v.id] && v.hold != "" {
			a.came = a.came || i >= 0
			continue
		}
		waits = waits || a.turns[v.id] && v.job.WaitsForAccount()
	}
	if a.came || !waits {
		return
	}
	c.vains++
	at := append(c.vain[key], a.at)
	if n := len(at); n > 2 && at[n-1].Sub(at[n-3]) < time.Hour {
		c.violates("two searches in vain in an hour at most", "%s had them at %s, %s and %s", key, at[n-3].Format("15:04:05"), at[n-2].Format("15:04:05"), at[n-1].Format("15:04:05"))
	}
	c.vain[key] = at
}

// anew forgets the searches of a title: a person's press begins the hour anew, so the search that
// was under way when it came does not count against it.
func (c *crowd) anew(key core.RatingKey) {
	c.lastPress[key] = c.now
	delete(c.vain, key)
	if a := c.last[key]; a != nil {
		a.closed = true
	}
}

// answersFor holds each question of the turn against the versions that were wanted when it was
// asked: it is on the share of one of them that has work to do and may use the source, and one of
// those on that share has had its turn since, unless somebody changed it. So has each of them that
// was to be looked for by then (crowdRow.looks): one does not have it for the others.
func (c *crowd) answersFor() {
	for _, a := range c.asks {
		for _, to := range a.to {
			if !to.asked {
				continue
			}
			share, turn, whose := false, false, map[bool]string{true: "a person", false: "a list"}[to.person]
			for _, v := range a.wants {
				if !v.wanted || v.job.ID == 0 || (v.rank == 0) != to.person || !crowdMay(v.n, to.source) {
					continue
				}
				had := v.id == a.by || c.stepped[v.id] >= a.seq || c.changed[v.id] >= a.seq
				if share, turn = true, turn || had; !had && !a.pick && v.looks {
					c.violates("whoever is asked for has a turn before the clock goes on", "%s was asked for %s on the share of %s, and version %d had none: %s", to.source, a.key, whose, v.n, crowdJob(v.job))
				}
			}
			switch {
			case !share:
				c.violates("a question is on the share of somebody who may use the source", "%s was asked for %s on that of %s", to.source, a.key, whose)
			case !turn:
				c.violates("a question is on the share of somebody who has a turn with it", "%s was asked for %s on that of %s", to.source, a.key, whose)
			}
		}
	}
	c.asks = nil
}

// crowdHistory is how much a job keeps of what became of its releases.
const crowdHistory = 256

// stops reports whether the job j of a version may have ended for good without a copy: a person
// chose a release for it, as many adds left for it as it has tries, or it can remember no more.
// What the job itself says of its end is no reason.
func (c *crowd) stops(j keep.Job) bool {
	return c.picked(j) || c.sends[j.ID] >= keep.FirstTries || c.few && c.sends[j.ID] > 0 || len(j.Attempts) >= crowdHistory
}

// standing looks for a version that is wanted and has no copy, and of which nothing is to become.
func (c *crowd) standing() {
	there := map[int64]bool{}
	for _, key := range c.titles {
		for _, v := range c.versions(key) {
			there[v.id] = v.wanted
			if !v.wanted || v.hold != "" || v.job.ID != 0 {
				continue
			}
			jobs, err := c.st.Jobs(c.Context(), v.id)
			check(c.T, err)
			last := slices.MaxFunc(append(jobs, keep.Job{}), func(a, b keep.Job) int { return cmp.Compare(a.ID, b.ID) })
			if last.Status != keep.JobFailed || !c.stops(last) {
				c.violates("a version without a copy has a job or a reason to have none", "version %d of %s has neither: %s %s %s after %d adds and %d notes", v.n, key, last.Status, last.Outcome, last.Reason, c.sends[last.ID], len(last.Attempts))
			}
		}
	}
	maps.DeleteFunc(c.picks, func(id int64, _ [2]string) bool { return !there[id] }) // who wants it next has not picked
}

// The steps.

type watchedStep struct {
	runner.Step
	c *crowd
}

func (s watchedStep) Line(ctx context.Context, rank int, had map[int64]bool) (keep.Job, bool, time.Duration, error) {
	return s.Step.(runner.Liner).Line(ctx, rank, had)
}

func (c *crowd) begin(j keep.Job, within bool) {
	c.seq++
	c.stepped[j.KeepID] = c.seq
	c.step = &crowdStep{job: j, within: within}
	if a := c.last[j.TitleKey]; a != nil && within {
		a.turns[j.KeepID] = true
	}
	c.say(" step of job %d, version %s of %s, within %t", j.ID, c.name(j.KeepID), j.TitleKey, within)
}

func (c *crowd) name(id int64) (n string) {
	if err := c.db.QueryRowContext(c.Context(), `SELECT profile FROM keep_titles WHERE id=?`, id).Scan(&n); err != nil {
		return "gone"
	}
	return n[len(n)-1:]
}

func (c *crowd) over(r runner.Result) {
	key := c.step.job.TitleKey
	c.say("  ends %s, rests %t, waits for %q %s, %v", []string{"to try again", "matched", "downloading", "3", "4", "with no release", "6", "unread", "8", "9", "exhausted", "11", "12", "13", "14", "15"}[r.Verdict], r.Rests, r.WaitAccountFP, r.WaitNeed, r.Err)
	c.step = nil
	if then := c.then; then != nil {
		c.then = nil
		then()
	} else if !c.calm && c.r.IntN(6) == 0 {
		c.say("  meanwhile:")
		c.event(key)
	}
}

// goesBy notes that a step has its releases from an answer that was there.
func (c *crowd) goesBy(profile string) {
	key := c.step.job.TitleKey
	a, n, id := c.answer[key], crowdNumber(profile), c.step.job.KeepID
	c.say("  goes by what there is")
	if a == nil {
		c.violates("an answer is one that was given", "version %d of %s has one", n, key)
		return
	}
	i := slices.IndexFunc(c.versions(key), func(v crowdRow) bool { return v.id == id })
	if i < 0 || c.versions(key)[i].rank != 0 || c.versions(key)[i].job.Status != keep.JobRunning {
		return // or it was taken from the step meanwhile, which writes nothing any more
	}
	for _, to := range a.to {
		if to.spared && crowdMay(n, to.source) {
			c.violates("no person goes by an answer without a source that was spent for lists", "version %d of %s, without %s", n, key, to.source)
		}
	}
	if c.pressed[id] > a.seq {
		c.violates("what a person presses for is searched for anew", "version %d of %s goes by an answer of %s", n, key, a.at.Format("15:04:05"))
	}
}

// The events.

// event has something happen, to that title if one is named.
func (c *crowd) event(key core.RatingKey) {
	ctx, me := c.Context(), crowdOwner
	if c.r.IntN(2) == 0 { // else it is the same instant
		c.now = c.now.Add(time.Millisecond)
	}
	c.seq++
	during := key != 0
	if !during {
		key = c.titles[c.r.IntN(len(c.titles))]
	}
	if c.lastPress[key].Equal(c.now) { // nobody presses twice in a millisecond
		c.now = c.now.Add(time.Millisecond)
	}
	of := c.versions(key)
	if len(of) == 0 { // the list was not read since it has the title
		return
	}
	v := of[c.r.IntN(len(of))]
	switch what := c.r.IntN(26); what {
	case 0, 1:
		for _, a := range c.accounts {
			if c.r.IntN(3) > 0 {
				a.full, a.surprises = c.now.Add(time.Duration(1+c.r.IntN(400))*time.Minute), c.r.IntN(2) == 0
				c.say("%s is full until %s, says so %t", a.id, a.full.Format("02 15:04"), !a.surprises)
			}
		}
	case 2:
		a := c.accounts[c.r.IntN(2)]
		a.full = time.Time{}
		c.say("%s has room", a.id)
	case 3:
		s := c.sources[c.r.IntN(len(c.sources))]
		s.lists = c.now.Add(time.Duration(1+c.r.IntN(300)) * time.Minute)
		if c.r.IntN(4) == 0 {
			s.all = s.lists
		}
		c.say("%s is spent for lists until %s, for all until %s", s.ID, s.lists.Format("02 15:04"), s.all.Format("02 15:04"))
	case 4:
		s := c.sources[c.r.IntN(len(c.sources))]
		s.fails = c.r.IntN(3) == 0
		s.lists, s.all = time.Time{}, time.Time{}
		c.say("%s is whole again, fails %t", s.ID, s.fails)
	case 5:
		c.stock(key)
		c.say("the sources have other releases of %s", key)
	case 6: // a search for one version, or for all
		service, who := c.service, "all"
		if c.r.IntN(2) == 0 {
			service, who, of = service.OfVersion(crowdSlot(v.n)), fmt.Sprint(v.n), []crowdRow{v}
		}
		c.presses(service, key, who, of)
	case 7, 13, 14: // a pick
		if v.job.ID != 0 && v.job.Status == keep.JobRunning || c.openOf(v.id) {
			return
		}
		height, _ := crowdVersion(v.n)
		var has []core.Release
		for _, s := range c.sources[:3] {
			for n := range 2 {
				if r := crowdRelease(key, s.ID, height, n); s.rows[r.ID] && crowdMay(v.n, s.ID) {
					has = append(has, r)
				}
			}
		}
		if len(has) == 0 {
			return
		}
		r := has[c.r.IntN(len(has))]
		pick := keep.Pick{Version: 1, Source: r.IndexerID, Release: r.ID, Content: r.InfoHash, Name: r.Name, Size: r.Size}
		j := c.begins(v.id, keep.Job{Kind: keep.JobRetry, Batch: fmt.Sprint("PICK", c.claims, c.now.UnixNano()), Reason: keep.ReasonPicked, ResumeRelease: pick.Encode()})
		c.picks[v.id], c.chose[v.id] = [2]string{r.InfoHash, v.hold}, true
		c.anew(key)
		c.pressed[v.id], c.changed[v.id] = c.seq, c.seq
		c.say("a person picks %s for version %d of %s, job %d", r.ID, v.n, key, j.ID)
	case 8, 9: // it is kept in other versions
		c.setVersions(key, max(1, c.r.IntN(crowdVersions+2)-1), -1)
	case 16, 17: // one of them has another profile now
		c.setVersions(key, len(of), c.r.IntN(len(of)))
	case 18: // a version of the household has, and with that all titles
		slot := 1 + c.r.IntN(crowdVersions-1)
		c.house[slot] = (c.house[slot] + crowdVersions) % (2 * crowdVersions)
		c.say("version %d is %s for all titles", slot, crowdProfile(c.house[slot]))
	case 10, 19, 20: // some titles are searched for at once
		var some []keep.WalkTitle
		for _, k := range c.titles {
			if k == key || c.r.IntN(2) == 0 {
				some = append(some, keep.WalkTitle{Key: k})
				for _, v := range c.versions(k) {
					delete(c.picks, v.id)   // that has another search in its place
					c.changed[v.id] = c.seq // in which it has its turn
				}
			}
		}
		for _, w := range some {
			c.walked[w.Key] = true
		}
		_, n, err := c.service.SearchTitles(ctx, me, keep.SearchMany, some)
		c.say("a person has %v searched for, %d of them new: %v", some, n, err)
	case 21, 22: // it leaves its list, or is on it again
		c.lists(key, !c.listed[key])
		c.say("%s is on the list: %t", key, c.listed[key])
	case 11, 23: // somebody keeps it, who may be the first
		_, err := c.service.Keep(ctx, me, key)
		check(c.T, err)
		c.lastPress[key] = c.now
		c.say("a person keeps %s", key)
		for i, v := range c.versions(key) {
			if v.job.ID == 0 {
				continue
			}
			if c.person[v.job.ID] = true; v.rank != 0 {
				c.violates("a title that a person keeps is that person's", "job %d of version %d of %s is not", v.job.ID, v.n, key)
			}
			if i < len(of) && of[i].rank != 0 {
				c.pressed[v.id], c.changed[v.id] = c.seq, c.seq
				c.anew(key)
			}
		}
	case 15: // whatever is sent for a while is refused
		for _, a := range c.accounts {
			a.refuses = c.now.Add(time.Duration(30+c.r.IntN(120)) * time.Minute)
			c.say("%s refuses every add until %s", a.id, a.refuses.Format("02 15:04"))
		}
	case 24: // the sources of one version say nothing, and the others answer
		_, its := crowdVersion(v.n)
		if its == "" {
			return
		}
		until := c.now.Add(time.Duration(10+c.r.IntN(600)) * time.Minute)
		for _, s := range c.sources {
			s.fails, s.lists, s.all = false, time.Time{}, time.Time{}
			if crowdMay(v.n, s.ID) {
				s.lists, s.all = until, until
			}
		}
		c.say("the sources of version %d are spent until %s", v.n, until.Format("02 15:04"))
	case 25: // one try for each job, or as many as ever, and only releases that are right for one version
		if c.tries = keep.FirstTries + 1 - c.tries; c.tries == 1 {
			c.few = true
		} else { // what goes on then does so in the lists' part of the day
			for id := range c.person {
				if j, err := c.st.Job(ctx, id); err == nil && j.Status == keep.JobFailed {
					delete(c.person, id)
				}
			}
		}
		c.stock(key)
		height, _ := crowdVersion(v.n)
		for _, s := range c.sources {
			for _, other := range []int{720, 1080, 2160} {
				for n := range 2 {
					if id := crowdRelease(key, s.ID, other, n).ID; other != height || !crowdMay(v.n, s.ID) {
						s.rows[id] = false
					}
				}
			}
		}
		c.say("a job may try %d, and the sources have %s for version %d alone", c.tries, key, v.n)
	case 12:
		if c.r.IntN(2) == 0 {
			c.cfg.Debrid.CachedOnly = !c.cfg.Debrid.CachedOnly
			c.rules.UpdateConfig(c.cfg)
			c.say("the settings are saved")
		} else if !during {
			c.turn = runner.LedTerm(c.run, "node")
			clear(c.vain)
			c.say("another leader")
		}
	}
}

// presses has a person search for these versions of a title.
func (c *crowd) presses(service keep.Service, key core.RatingKey, who string, of []crowdRow) {
	_, err := service.Act(c.Context(), keep.Principal{ID: 1, Owner: true}, key, keep.ActionSearch)
	c.say("a person searches for %s, version %s: %v", key, who, err)
	if err != nil {
		return
	}
	after := c.versions(key)
	for _, v := range of {
		if i := slices.IndexFunc(after, func(o crowdRow) bool { return o.id == v.id }); i >= 0 && after[i].job.ID != 0 && after[i].job.ID != v.job.ID {
			c.pressed[v.id], c.changed[v.id], c.person[after[i].job.ID] = c.seq, c.seq, true
			c.anew(key)
		}
	}
}

// works has the leader take a turn, and checks what became of it.
func (c *crowd) works() {
	c.standing()
	c.say("turn")
	c.seq++
	began := c.seq
	before := map[int64]string{}
	for _, key := range c.titles {
		for _, v := range c.versions(key) {
			before[v.id] = v.hold
		}
	}
	few := c.few
	c.few = c.tries == 1 // the leader looks at the beginning; what changes in the middle is for its next turn
	if err := c.turn(c.Context()); err != nil {
		c.say("turn: %v", err)
		c.lefts++
		c.few = c.few || few
	}
	c.answersFor()
	c.standing()
	for _, key := range c.titles {
		c.ends(key)
		all := c.versions(key)
		for _, v := range all {
			if j := v.job; c.pressed[v.id] > 0 && c.stepped[v.id] > max(began, c.pressed[v.id]) && v.rank == 0 && v.hold == "" && j.Kind == keep.JobRetry && j.Status == keep.JobParked && (j.Outcome == keep.JobNoRelease || j.Outcome == keep.JobUnreleased) && c.last[key] != nil {
				for _, to := range c.last[key].to {
					if to.spared && crowdMay(v.n, to.source) {
						c.violates("what a person presses for is asked of all his sources", "version %d of %s waits, and %s was only asked for a list", v.n, key, to.source)
					}
				}
			}
			if c.person[v.job.ID] && v.job.ID != 0 && v.rank != 0 {
				c.violates("a title that a person keeps is that person's", "job %d of version %d of %s is not, after a turn", v.job.ID, v.n, key)
			}
			if of, picked := c.picks[v.id]; picked && v.hold != of[0] && v.hold != of[1] {
				c.violates("a pick is bound as picked or not at all", "version %d of %s has %.8s, picked was %.8s", v.n, key, v.hold, of[0])
			}
			if v.hold != before[v.id] {
				c.say(" version %d of %s has %.10s", v.n, key, v.hold)
			}
			// One that is over has what another version has just got, if that is right for it.
			if v.hold == "" && v.wanted && v.job.ID == 0 && !c.pickFailed(v.id) {
				for _, o := range all {
					if height, _ := crowdVersion(v.n); o.hold != "" && o.hold != before[o.id] && strings.HasPrefix(o.hold[4:], fmt.Sprintf("%04x", height)) && crowdMay(v.n, string(rune(crowdByte(o.hold)))) {
						c.violates("what comes for one version is had by another whatever became of its job", "version %d of %s has none, and version %d has %.8s", v.n, key, o.n, o.hold)
					}
				}
			}
			// A version whose job has made no choice takes what another has, before it waits.
			if j := v.job; v.hold == "" && j.ID != 0 && c.stepped[v.id] > max(began, c.changed[v.id]) && j.WaitsForAccount() && j.Reason == "" && j.Adds == 0 && j.Searches() && !c.openOf(v.id) {
				for _, o := range all {
					height, _ := crowdVersion(v.n)
					if o.hold == "" || o.hold != before[o.id] || !strings.HasPrefix(o.hold[4:], fmt.Sprintf("%04x", height)) || !crowdMay(v.n, string(rune(crowdByte(o.hold)))) || keep.Spent(j.Attempts, "", o.hold) {
						continue
					}
					c.violates("a version takes the copy of another before it waits", "version %d of %s waits, and version %d has %.8s", v.n, key, o.n, o.hold)
				}
			}
		}
	}
}

// pickFailed reports whether the last job of a version was for a release that a person chose: that
// person has the next word.
func (c *crowd) pickFailed(id int64) bool {
	jobs, err := c.st.Jobs(c.Context(), id)
	check(c.T, err)
	last := slices.MaxFunc(append(jobs, keep.Job{}), func(a, b keep.Job) int { return cmp.Compare(a.ID, b.ID) })
	return last.Reason == keep.ReasonPicked
}

// crowdByte is the source that a torrent is from.
func crowdByte(hash string) (b byte) {
	_, _ = fmt.Sscanf(hash[:2], "%02x", &b)
	return b
}

// A press in the middle of a round that is in vain begins the hour anew: the title is searched for
// two more times in it, and not again before it is over. Without the press it is two in all.
func TestPressInTheMiddleOfARound(t *testing.T) {
	for _, press := range []bool{true, false} {
		t.Run(fmt.Sprint(press), func(t *testing.T) {
			c := newCrowd(t, 1)
			for seed := uint64(2); c.usenet; seed++ { // that needs no account
				c = newCrowd(t, seed)
			}
			key := c.titles[0]
			for _, other := range c.titles[1:] {
				c.forget(other)
			}
			c.titles = c.titles[:1]
			c.calm = true
			for _, s := range c.sources {
				for id := range s.rows {
					s.rows[id] = true
				}
			}
			c.sources[0].fails = true // else the answer would serve for the hour
			if len(c.versions(key)) == 0 {
				c.lists(key, false)
				_, err := c.service.Keep(t.Context(), crowdOwner, key)
				check(t, err)
			}
			c.setVersions(key, 3, -1)
			for _, a := range c.accounts { // they seem to have room, and say no to each add
				a.full, a.surprises = c.now.Add(48*time.Hour), true
			}
			c.works()
			c.now, c.searches = c.now.Add(2*time.Hour), 0
			want := 2
			if press {
				want = 3
				c.then = func() { // the others have their turn in the round next
					c.now = c.now.Add(time.Millisecond)
					c.presses(c.service, key, "all", c.versions(key))
				}
			}
			for from := c.now; c.now.Before(from.Add(55 * time.Minute)); c.now = c.now.Add(time.Minute) {
				c.works()
			}
			if c.searches != want {
				t.Errorf("%d searches in the hour, want %d\n%s", c.searches, want, strings.Join(c.trace, "\n"))
			}
			for range 75 {
				c.works()
				c.now = c.now.Add(time.Minute)
			}
			if c.searches <= want {
				t.Errorf("%d searches after the hour\n%s", c.searches, strings.Join(c.trace, "\n"))
			}
		})
	}
}

func TestRandomRounds(t *testing.T) {
	var seeds []uint64
	for seed := range *roundsMany {
		seeds = append(seeds, *roundsFrom+seed)
	}
	turns := 400
	if *roundsSeed != 0 {
		seeds = []uint64{*roundsSeed}
	}
	if turns = cmp.Or(*roundsTurns, turns); testing.Short() {
		turns /= 4
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			c := newCrowd(t, seed)
			busy := false
			for turn := range turns {
				if turn%50 == 0 { // for a while no account has room, and the leader looks often
					if busy = !busy; busy {
						for _, a := range c.accounts {
							a.full, a.surprises = c.now.Add(time.Duration(2+c.r.IntN(5))*time.Hour), c.r.IntN(2) == 0
						}
						c.say("the accounts are full")
					}
				}
				for i, key := range c.titles {
					all := c.versions(key)
					done := len(all) > 0 && !slices.ContainsFunc(all, func(v crowdRow) bool { return v.hold == "" })
					if done && c.r.IntN(3) == 0 || c.r.IntN(40) == 0 {
						c.another(i)
					}
				}
				for range c.r.IntN(3) {
					if !busy || c.r.IntN(5) == 0 {
						c.event(0)
					}
				}
				c.works()
				waits := []time.Duration{0, time.Second, 20 * time.Second, time.Minute, 3 * time.Minute, 11 * time.Minute, 40 * time.Minute, 5 * time.Hour}
				if busy {
					waits = waits[2:6]
				}
				c.now = c.now.Add(waits[c.r.IntN(len(waits))])
			}
			// With room and all sources nobody goes on waiting for an account.
			for _, a := range c.accounts {
				a.full, a.surprises, a.refuses = time.Time{}, false, time.Time{}
			}
			for _, s := range c.sources {
				s.fails, s.lists, s.all = false, time.Time{}, time.Time{}
			}
			c.calm = true
			for range 3 * 48 {
				c.works()
				c.now = c.now.Add(30 * time.Minute)
			}
			for _, key := range c.titles {
				for _, v := range c.versions(key) {
					if v.hold == "" && v.job.WaitsForAccount() && !c.openOf(v.id) {
						c.violates("with room nobody waits for an account", "job %d of version %d of %s does", v.job.ID, v.n, key)
					}
				}
			}
			t.Logf("seed %d (-rounds-seed): %d turns, %d of them left something, %d searches, %d adds, %d in vain, %v", seed, turns, c.lefts, c.searches, c.claims, c.vains, slices.Sorted(maps.Keys(c.wrong)))
			for what, n := range c.wrong {
				t.Logf("%d times: %s", n, what)
			}
		})
	}
}

// crowdJob is what a job says of itself.
func crowdJob(j keep.Job) string {
	return fmt.Sprintf("job %d %s %s %s %q, due at %s and %s, waits for %q", j.ID, j.Kind, j.Status, j.Outcome, j.Reason, j.RetryAt.Format("02 15:04:05"), j.WaitUntil.Format("02 15:04:05"), j.WaitAccountFP)
}
