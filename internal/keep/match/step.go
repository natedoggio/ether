// Package match matches kept titles and optionally requests one add.
package match

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Sources supplies the catalogue, resolver.SearchForKeep and debrid.KeepInventories.
// Always supply RemovalStarted. With Add, supply the installation ID, Claim
// and Download from the inverse of the server's cached-only setting. Without
// Usenet nothing of an NZB is looked at, downloaded or checked.
type Sources struct {
	Usenet          *Usenet
	ResumeSelection func(context.Context, string, debrid.KeepResume) error
	Add             func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error)
	Claim           func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error)
	RemovalStarted  func(context.Context, string, string, string) (bool, error)
	InstallID       string
	Download        func() bool
	Jitter          func() float64 // in [0,1), for the waits; without it at random
	Store           *keep.Store
	Vault           vault.Store
	StoredPrivate   func(ctx context.Context, hash, releaseID string) (bool, error) // debrid.Service.StoredPrivate
	StoredPrivates  *TermNote                                                       // shared by the passes
	Title           func(context.Context, core.RatingKey) (*core.Title, error)
	Search          func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error)
	// SearchSeason finds a release again that was picked from a season's list
	// (keep.Pick.Season), at the source it came from and no other:
	// resolver.SearchSeasonForKeep. Nil searches for it as for any other.
	SearchSeason func(ctx context.Context, t *core.Title, as core.KeepAsker, source string) ([]core.Release, error)
	// Offered ranks the one release a season's job carries, without a search:
	// resolver.OfferedForKeep.
	Offered func(ctx context.Context, t *core.Title, as core.KeepAsker, rel core.Release) ([]core.Release, error)
	// Bars reports whether the title cannot have a torrent now for its pin or for what
	// Ether found of it: resolver.KeepBars. It must not wait: it is asked under Keep's locks.
	Bars         func(title core.RatingKey, rel core.Release) bool
	WithinLimits func(t *core.Title, as core.KeepAsker, rel core.Release) (bool, error) // resolver.KeepWithinLimits; nil allows every release
	// MayCome reports whether a release may still be got for the version from where it was
	// listed: resolver.KeepMayCome. It is asked right before anything is sent for it. Nil: it may.
	MayCome func(title core.RatingKey, as core.KeepAsker, rel core.Release) bool
	// On reports whether Keep is switched on; nil: it is.
	On          func() bool
	Inventories func(context.Context) []debrid.KeepInventory
	// An episode's job looks at the torrents its show's kept episodes hold
	// before it searches (fromHeld): RankHeld is resolver.RankHeldForKeep, and
	// Episodes reads a show's episode keys from the catalogue alone. Without
	// both it only searches.
	RankHeld func(context.Context, *core.Title, core.KeepAsker, []core.Release) ([]core.Release, error)
	Episodes func(context.Context, core.RatingKey) ([]core.RatingKey, error)
	// Stories, for the same, are the stored episodes at these keys now
	// (keep.Catalogue).
	Stories func(context.Context, []core.RatingKey) (map[core.RatingKey]keep.CatalogueStory, error)
	// Home is what decides when a film is searched for by itself (SearchFrom);
	// nil searches from its cinema date on. Stored ranks what Ether's own
	// library has for a film until then: resolver.StoredForKeep.
	Home   func(context.Context, *core.Title) (HomeRules, error)
	Stored func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error)
	// Review is Search for a film a person asked for before that, and says
	// whether a source answered: resolver.ReviewForKeep. Nil: Search, if it
	// had no error.
	Review func(context.Context, *core.Title, core.KeepAsker) (core.KeepReview, error)
	// NoSources reports whether the settings leave nobody to ask for the version, so that
	// no search is told of: resolver.KeepNobodyServes. Nil: they never do.
	NoSources func(as core.KeepAsker) bool
	// Pinned reports whether a strict pin chooses the title's release, so that no source is
	// asked for it: resolver.KeepPinned. Nil: none does.
	Pinned func(core.RatingKey) bool
	// Version is Review for one version of a title that is kept in several: with it their
	// sources are asked once in a round (resolver.ReviewVersionForKeep). Without it each
	// version searches for itself.
	Version func(context.Context, *core.Title, core.KeepRound) (core.KeepAnswer, error)
	// Better compares a release with the copy that a title is kept with:
	// resolver.CompareForKeep, and an error while Keep is off. It must not wait: it is
	// asked under Keep's locks. Without it there are no upgrades.
	Better func(t *core.Title, profile string, held, candidate core.KeepCopy) (core.KeepComparison, error)
	// AddIn is how long an account can take no add, by what it said last:
	// debrid.Service.KeepAddIn.
	AddIn func(ctx context.Context, providerID string, need debrid.KeepNeed) time.Duration
}

// stepTime bounds a job's step.
const stepTime = 90 * time.Second

// LeaderPass uses the runner's fenced store for dispatch and selection.
func (s Sources) LeaderPass(store *keep.Store) runner.Step {
	s.Store = store
	return s.NewPass()
}

// NewPass returns one sequential step for the runner's five-minute window.
func (s Sources) NewPass() runner.Step {
	return s.newPass()
}

func (s Sources) newPass() *pass {
	invalid := s.Store == nil || s.Title == nil || s.Search == nil || s.RemovalStarted == nil || s.Add != nil && (s.Claim == nil || s.InstallID == "")
	return &pass{invalid: invalid, Sources: s, results: make(map[request]decision), details: make(map[itemKey][]debrid.KeepFile), states: map[itemKey]debrid.ObservedState{}}
}

type request struct {
	title   core.RatingKey
	as      core.KeepAsker
	choice  string
	picked  bool
	episode keep.Story // the title was then, if the row says which one it is kept for
	marked  keep.Marked
}

type pass struct {
	Sources
	invalid                  bool
	older                    bool // a live server does not know kept NZBs (Usenet.Known)
	list                     bool // the job is one of a list of titles that are searched for
	nobody                   bool // nobody waits for what it gets (keep.Store.Unattended)
	reload                   map[string]bool
	loaded                   bool
	readAt                   time.Time
	accounts                 []debrid.KeepInventory
	results                  map[request]decision
	details                  map[itemKey][]debrid.KeepFile
	states                   map[itemKey]debrid.ObservedState // as the provider answered; per run
	recalled                 map[string]map[string][]string   // Store.HeldItems for a run's releases
	detailBytes, resultBytes int
	// bound is the vault key of the hold the current picked job's title is
	// bound to ("" otherwise), set by Run for every job: every path that
	// describes a payload during the run reads it (descriptor).
	bound string
	// marked is what the current job's title was marked with; zero for a title
	// that is not marked, or whose own episode is back.
	marked keep.Marked
	// refusals is what persons refuse the current job's title.
	refusals keep.Refusals
	titled   *core.Title    // the current job's title, once it is read (title)
	own      *keep.Dispatch // this job's open add; per run
	// unlisted is what an account holds only as a finished item whose files
	// are not known: an add there could only name that item; per run.
	unlisted map[keep.OpenContent]bool
	// wrong are the torrents whose file for the title is not one to bind (another),
	// as an account has them: they are sent to no account; per run.
	wrong map[string]bool
	// job is the one of this run, excluded what its accounts did not get done
	// of its releases (Store.Exclusions), now the database's time at its start.
	job      keep.Job
	repairs  bool       // it puts a lost copy back (keep.Job.Repairs),
	repair   Resume     // this one
	picked   bool       // a person picked its release for the title, or the lost one
	up       *upgrading // of an upgrade, nil for any other job
	imports  bool       // it has no job: an import looks for the copy a server knows (Finder),
	size     int64      // of this size, if the server says one,
	named    bool       // which it has to have where only a name leads to it;
	untold   untold     // what it could not tell of that title,
	renamed  renamer    // and what the torrent is called by its files, nil if it has a name
	anyLost  *bool      // whether any title has a loss, once the job has asked (somethingLost)
	lost     Resume     // what the title has lost, for a search of its own beside that (lostFirst)
	excluded map[keep.OpenContent]keep.Exclusion
	now      time.Time
	// several says that the job's title is kept in several versions, of which this one is
	// that of slot (versions.go).
	several bool
	slot    string
	as      core.KeepAsker
	beside  []keep.HeldFile           // what its other versions are bound to, nil if nobody asked (takeItem); per run
	others  map[string]bool           // keep.OthersHave; per run
	pending []core.Release            // that are on their way on an account, best first; per run
	rows    []core.Release            // what the search of this run found, best first
	loading map[string]bool           // of them, what an account loads that the job waits for no more (keep.Job.OthersUntil)
	sending bool                      // the job has an add open; per run
	sent    []core.Release            // what the open adds of its title are of; per run
	took    *decision                 // the offer that the walk through the candidates ended with
	steps   map[string]int            // the quality of what the search of this run found, by sameRelease
	stood   map[string][]accountStand // which accounts took adds when the walk began (takeNow); per run
	handed  [2]int64                  // the job that the line gave last (Line), by rank
	decided bool                      // the job has its release already: a pick, a loss, an upgrade, a season's
	round   *runner.Round             // the search that this run made
	tried   bool                      // it has downloaded an NZB
	joins   bool                      // it goes by the answer of a round (Join)
	film    Film                      // how far the job's film is (look)
	until   time.Time                 // it makes no search before that (Rest)
	spared  bool                      // a source was left out of its search to spare it for people
	over    bool                      // so it had none, or that answer holds no more
}

// Resume carries source identity across a wait. Next advances through the
// ordered detail probes when a large account needs multiple bounded reads.
// A picked job's record, a season's and a repair's also carries the rest of its keep.Pick
// (protocol, content, target, name, size, private, season) under the same JSON
// names. An automatic record has the content beside the source and the release.
type Resume struct {
	Version  int    `json:"v"`
	Protocol string `json:"protocol,omitempty"`
	Source   string `json:"source"`
	Release  string `json:"release"`
	Content  string `json:"content,omitempty"`
	Target   string `json:"target,omitempty"`
	Name     string `json:"name,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Private  bool   `json:"private,omitempty"`
	Episode  string `json:"episode,omitempty"` // of a pick (keep.Pick)
	Season   bool   `json:"season,omitempty"`
	// What the source of an offered release says beside its name (keep.Pick).
	Language  string `json:"language,omitempty"`
	Audio     string `json:"audio,omitempty"`
	Posted    int64  `json:"posted,omitempty"`
	Published int64  `json:"published,omitempty"`
	Listed    int64  `json:"listed,omitempty"`
	GUID      string `json:"guid,omitempty"` // of an NZB found earlier (keep.Pick)
	Link      string `json:"link,omitempty"`
	Saved     string `json:"saved,omitempty"`
	// Of a release that is put back (keep.Pick).
	By        keep.BoundBy `json:"by,omitempty"`
	FileSize  int64        `json:"file_size,omitempty"`
	Account   string       `json:"account,omitempty"`
	Next      int          `json:"next,omitempty"`
	Offset    int          `json:"offset,omitempty"`
	Prefix    string       `json:"prefix,omitempty"`
	Pending   bool         `json:"pending,omitempty"`
	Uncertain bool         `json:"uncertain,omitempty"`
	// Waits are the torrents, with spaces between, that an account has and a later
	// pass may bind: not finished, not read, or not come to yet. The record is what
	// tells others that the title waits for them (keep.Store.WantedTorrents). A record
	// without it does not say that there are none: it can be from before the field, and
	// then an account clean-up leaves what the job noted alone until its next pass.
	Waits string `json:"waits,omitempty"`
}

func (r Resume) encode() string {
	if r == (Resume{}) {
		return ""
	}
	b, _ := json.Marshal(r)
	return string(b)
}

// waitsFor is r with one more torrent in Waits.
func (r Resume) waitsFor(hash string) Resume {
	if !strings.Contains(r.Waits, hash) {
		r.Version, r.Waits = 1, strings.TrimSpace(r.Waits+" "+hash)
	}
	return r
}

type decision struct {
	result     runner.Result
	candidates []core.Release // only for the current job, never cached
	unread     error          // an account cannot be read for long: only the NZBs among them
	hold       keep.Hold
	binding    keep.Binding
	routes     []keep.Route
	// private records how the durable torrent record was written. A
	// decision made as public is stale once the hash is seen private.
	private bool
	// seal rewrites as private the public record a private pick of the
	// bound copy kept (descriptor), and verifies the binding again; nil
	// for any other decision. Publication through a private add calls it,
	// once the item is protected: the store binds such an add only to a
	// private record.
	seal func(context.Context, *decision) error
	// put is the torrent among the candidates that no search found (lostFirst).
	put string
	// gone marks a pick that a complete search no longer lists (pass.gone
	// decides it); uncached marks a decision that depends on this job's own
	// add or on the title's binding. Neither is cached.
	gone, uncached bool
	release        core.Release // what is bound: said by addItem and getNZB
	// offers are the copies of the title in torrents that only other versions have
	// (versions.go), by the torrent, while something better may still be got.
	offers map[string]decision
}

func (d decision) publish(ctx context.Context, tx *keep.Store, j keep.Job) error {
	if err := tx.Publish(ctx, j, d.hold, d.routes[0], d.binding); err != nil {
		return err
	}
	accounts := []string{d.routes[0].AccountFP}
	if len(d.routes) > 1 {
		h, err := tx.PutHold(ctx, d.hold)
		if err != nil {
			return err
		}
		for _, r := range d.routes[1:] {
			r.HoldID = h.ID
			if err := tx.PutRoute(ctx, r); err != nil {
				return err
			}
			accounts = append(accounts, r.AccountFP)
		}
	}
	return tx.Arrived(ctx, d.hold.ContentKey, accounts)
}

func current(accounts []debrid.KeepInventory) bool {
	for _, a := range accounts {
		if a.Current != nil && !a.Current() {
			return false
		}
	}
	return true
}

var errUnbound = errors.New("keep: a copy was found and is not bound")

// orUnbound is r. But no job ends as done without a copy that its title is bound to, whatever
// way led to r: then the job tries again.
func orUnbound(r runner.Result) runner.Result {
	if r.Verdict == runner.Matched && r.Publish == nil && r.Settle == nil {
		return runner.Result{Err: errUnbound, Release: r.Release}
	}
	return r
}

// begin makes the pass one of j. It reads the accounts anew if one of them is another by now,
// and that forgets the job before with the rest, so whatever is j's own is said after it.
func (p *pass) begin(ctx context.Context, j keep.Job) (k keep.Keep, err error) {
	if !current(p.accounts) {
		*p = *p.newPass()
	}
	if k, err = p.Store.Get(ctx, j.KeepID); err != nil {
		return k, err
	}
	p.several, p.slot, p.as = k.Several, k.Slot, k.Asker()
	p.round, p.tried, p.over = nil, false, false
	p.list = j.OfList()
	p.nobody, err = p.Store.Unattended(ctx, j)
	return k, err
}

// Run is the turn of j, in which it may be searched for.
func (p *pass) Run(ctx context.Context, j keep.Job) runner.Result {
	return p.run(ctx, j, time.Time{}, false)
}

// Rest is runner.Searcher's: a turn without a search.
func (p *pass) Rest(ctx context.Context, j keep.Job, until time.Time) runner.Result {
	return p.run(ctx, j, until, false)
}

// Join is runner.Searcher's: a turn that goes by the answer of a round. It has nobody to ask.
func (p *pass) Join(ctx context.Context, j keep.Job, of *runner.Round) runner.Result {
	all := p.Sources
	defer func() { p.Sources = all }()
	p.Sources = all.answeredBy(of)
	return p.run(ctx, j, time.Time{}, true)
}

func (p *pass) run(ctx context.Context, j keep.Job, until time.Time, joins bool) (out runner.Result) {
	if p.invalid {
		return runner.Result{Err: runner.Permanent(errors.New("keep: incomplete matcher sources"))}
	}
	if core.ExplicitPlay(ctx) {
		return runner.Result{Err: core.ErrSourceUnavailable}
	}
	// A pass that saw the picked release private says so on every exit,
	// whatever result it returns (resolve stores it). Registered first, so
	// it runs after the step-timeout replacement below.
	var sawPrivate bool
	k, err := p.begin(ctx, j)
	if errors.Is(err, keep.ErrNotFound) {
		return runner.Result{Err: runner.Permanent(err)}
	}
	if err != nil {
		return runner.Result{Err: err}
	}
	p.until, p.joins = until, joins
	defer func() {
		out = orUnbound(out)
		out.Round, out.Tried = p.round, p.tried
		if sawPrivate {
			out.PickPrivate = true
		}
		if _, fed := j.Fed(); fed && p.nzbs() {
			out.Goes = true // what the feeds brought has none, but its search can
		}
	}()
	// Reads carry the read-only mark. AcquireForKeep supplies its own lane. All that this step
	// asks a source is asked under one of these, so here it is said whose part of its day that is.
	reads := func(ctx context.Context) context.Context {
		if ctx = core.WithIndexerPurpose(core.WithKeptBackground(ctx), core.IndexerPurposeKeep); p.nobody {
			ctx = core.WithListSearch(ctx)
		}
		return ctx
	}
	parent, long := ctx, reads(ctx)
	stepCtx, stop := context.WithTimeout(parent, stepTime)
	defer func() { stop() }() // after the check of stepCtx below
	ctx = reads(stepCtx)
	defer func() {
		if out.Settle != nil {
			out.Settle.Notes = out.Attempts
		}
		if out.Settle != nil && stepCtx.Err() != nil {
			// The runner still checks its own context and lease. These
			// receipts need no publication or further provider evidence.
			switch out.Settle.Receipt.Outcome {
			case keep.ReceiptUnsent, keep.ReceiptRejected, keep.ReceiptFailed:
				return
			}
			out = runner.Result{Err: stepCtx.Err(), Release: out.Release}
		}
	}()
	var lent, others bool // the job goes by what it was lent; it can wait for another version
	var over, closed bool // it was lent that for too long; no add of what it waits for is open
	defer func() {
		if others {
			out = p.waitsOrAnew(ctx, j, lent, out)
		}
		// Without an open add only this step can tell whether an account still loads it.
		out.Anew = out.Anew || over || closed && !(out.Verdict == runner.Downloading && out.Err == nil && out.Settle == nil)
	}()
	key := request{title: j.TitleKey, as: p.as}
	var prior Resume
	picked := j.Reason == keep.ReasonPicked
	_, repairs := j.Repairs()
	_, tries := j.Tries()
	exact := picked || repairs || j.Kind == keep.JobSeason && !tries // its record names the release
	key.picked = picked
	if j.ResumeRelease != "" {
		if json.Unmarshal([]byte(j.ResumeRelease), &prior) != nil {
			prior = Resume{}
		}
	}
	p.older = false
	if p.nzbs() {
		knows := true
		if known := p.Usenet.knownFor(j); known != nil {
			if knows, err = known(ctx); err != nil {
				return runner.Result{Err: err}
			}
		}
		if p.older = !knows; p.older && exact && prior.Protocol == keep.UsenetProtocol {
			return runner.Result{Err: core.ErrSourceUnavailable} // it waits, and is not lost
		}
	}
	if j.Kind == keep.JobSeason && tries && !p.nzbs() {
		return runner.Result{Err: core.ErrSourceUnavailable} // that says nothing of its NZBs
	}
	clear(p.states)
	p.titled, p.own = nil, nil
	if p.repairs, p.repair, p.anyLost, p.lost = repairs, (Resume{}), nil, (Resume{}); repairs {
		p.repair = prior
	}
	// What is put back is what the title had: that was judged then.
	p.picked = picked && j.Kind != keep.JobSeason || repairs
	if p.up, err = p.readUpgrade(ctx, j, k.Profile); err != nil {
		return runner.Result{Err: err}
	}
	p.decided = exact || p.up != nil
	if !exact && !tries && p.up == nil {
		if err := p.readLost(ctx, j); err != nil {
			return runner.Result{Err: err}
		}
	}
	// The key can have become another episode's since the title was kept or its
	// release was picked. Nothing is looked for, chosen or bound then, a
	// cached decision and a waiting selection included, until the title is
	// where its own is. A key that leads to another title since a match (title)
	// is not asked about.
	about, marked, err := p.Store.About(ctx, j.KeepID, j.TitleKey)
	if err != nil {
		return runner.Result{Err: err}
	}
	// The title is read once: what is compared here is what is searched for.
	if about.Known() || prior.Episode != "" {
		t, untitled := p.title(ctx, j.TitleKey)
		if t == nil && !runner.IsPermanent(untitled.Err) {
			if untitled.Verdict == runner.Renumbered {
				return p.elsewhere(ctx, j)
			}
			return untitled
		}
		key.episode = keep.StoryOf(t)
		if !marked && about.Other(key.episode) || keep.EpisodeOf(prior.Episode).Other(key.episode) {
			return p.elsewhere(ctx, j)
		}
	}
	if same, _ := about.Same(key.episode); marked && !same {
		if key.marked, err = p.Store.Marked(ctx, j.KeepID, j.TitleKey); err != nil {
			return runner.Result{Err: err}
		}
		if picked && key.marked.Confirms(about, key.episode) {
			key.marked = keep.Marked{}
		}
	}
	if p.refusals, err = p.Store.Refusals(ctx, j.TitleKey); err != nil {
		return runner.Result{Err: err}
	}
	if exact {
		if _, ok := keep.ParsePick(j.ResumeRelease); !ok {
			// Only a new pick or Clear can replace an unusable identity: a
			// missing or malformed source, release, content or file target.
			return runner.Result{Err: runner.Permanent(core.ErrSourceUnavailable)}
		}
	}
	// The ordinary matcher treats a torrent waiting for selection as
	// downloading. Our own selection is finished instead (selecting), with
	// the original target even if the release has left the search results,
	// unless the title finds a finished copy it can bind. A
	// picked job selects only on its pick's add, with the pick's target.
	var own, selecting *keep.Dispatch
	sending, mine := false, false // an add of the title is open; one of this job
	p.sent = nil
	if p.Add != nil || p.ResumeSelection != nil {
		open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
		if err != nil {
			return runner.Result{Err: err}
		}
		sending = len(open) != 0
		for i, d := range open {
			mine = mine || d.JobID == j.ID
			if d.Unreadable {
				continue
			}
			if rel, ok := sentRelease(d); ok {
				p.sent = append(p.sent, rel)
			}
			if d.JobID == j.ID {
				own = &open[i]
			}
			if d.Private {
				core.NotePrivateHashes(ctx, []string{d.ContentKey})
			}
			if p.ResumeSelection != nil && j.Adds > 0 && d.JobID == j.ID && d.State == keep.DispatchResumeReady && d.Charged {
				if !exact || prior.dispatched(d) {
					selecting = &open[i]
				}
			}
		}
	}

	if exact || prior.Prefix != "" {
		key.choice = j.ResumeRelease
	}
	p.marked = key.marked
	p.own, p.unlisted, p.wrong = own, map[keep.OpenContent]bool{}, map[string]bool{}
	p.beside, p.others, p.pending, p.took, p.steps, p.rows, p.loading, p.sending, p.spared = nil, nil, nil, nil, nil, nil, map[string]bool{}, sending, false
	p.job, p.excluded = j, map[keep.OpenContent]keep.Exclusion{}
	// Picking the copy the title is bound to republishes that hold as it
	// is (descriptor), on every path of this run.
	p.bound = ""
	if picked || repairs {
		if p.bound, err = p.boundKey(ctx, j); err != nil {
			return runner.Result{Err: err}
		}
	}
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return runner.Result{Err: err}
	}
	p.now = now
	if j.Lent() {
		if !j.TriesLeft(0) {
			// It has nobody to ask any more, and takes what is left of it (waitsOrAnew).
		} else if over = j.OthersOver(now); over { // it goes on as if it had never waited
			j.ResumeRelease = keep.DropLent(j.ResumeRelease)
			p.job = j
		} else if closed, err = p.addsClosed(ctx, j); err != nil {
			return runner.Result{Err: err}
		}
	}
	var d decision
	ok := false
	if p.own != nil {
		if d, ok = p.ownAdd(ctx, j, *p.own, prior, exact, now); ok && len(d.routes) == 0 {
			return d.result
		}
	}
	if selecting != nil && p.up != nil {
		return p.resume(stepCtx, j, *selecting, p.as)
	}
	if selecting != nil {
		d, ok = p.copyOf(ctx, j, prior, exact, now)
		sawPrivate = exact && d.result.PickPrivate
		if !ok {
			return p.resume(stepCtx, j, *selecting, p.as)
		}
	}
	if !ok && p.own == nil && !tries && p.up == nil {
		d, ok = p.results[key]
	}
	if !ok {
		t, untitled := p.title(ctx, j.TitleKey)
		if t == nil {
			return untitled
		}
		if tries && sending {
			return p.follow(ctx, j) // whatever its dates or the rules are by now
		}
		if j.FedNZBs() && !p.nzbs() {
			return runner.Result{Err: core.ErrSourceUnavailable} // that says nothing of them, and it waits as before
		}
		if p.up != nil && sending {
			return p.follow(ctx, j) // it has its one release now, whatever becomes of that
		}
		if p.up != nil && p.up.lost {
			return runner.Result{Verdict: runner.NoRelease} // its loss comes first
		}
		if t.IsFutureRelease(now) {
			return runner.Result{Verdict: runner.Unreleased, ReleaseDate: t.Released, ResumeRelease: keep.OnlyWaits(prior.encode())}
		}
		l, err := p.look(ctx, j, t, exact, sending, now)
		if l.waits && sending {
			return p.follow(ctx, j)
		}
		if err != nil {
			return runner.Result{Err: err}
		}
		// It asks nobody while its add is open, whatever its tries: that is its release now. The
		// one of a season's job and of a repair is in the record as it is.
		follows := sending && !p.repairs && j.Kind != keep.JobSeason && (!picked || mine)
		if _, takes := l.film.Fed(t); l.fed && takes == nil {
			return runner.Result{Verdict: runner.Unreleased, ResumeRelease: keep.OnlyWaits(prior.encode())} // its date is another now
		}
		found := false
		others = !exact && !sending && j.Kind != keep.JobSeason && !p.repairs
		if found, ok := j.Answer(); ok && j.Lent() && !exact && !l.fed && !l.waits && p.up == nil {
			lent, l.told, l.search = true, true, l.film.home(p.again(found))
		}
		if l.waits {
			var waits runner.Result
			if d, waits, found = p.wait(ctx, stepCtx, long, j, t, p.as, prior, l, now); !found {
				return waits
			}
		} else if !exact && !sending && p.up == nil && j.Kind != keep.JobSeason { // that takes what it has alone
			if d, found = p.fromHeld(ctx, j, t, p.as, false, now); !found {
				// The search has all of its time, however long the look took.
				again, stopAgain := context.WithTimeout(parent, stepTime)
				stop()
				stepCtx, ctx, stop = again, reads(again), stopAgain
			}
		}
		if follows {
			if d, found = p.has(ctx, j, t, l.film, prior, picked, now); !found && d.result.Verdict == runner.AccountUnreadable {
				return d.result
			} else if !found {
				return p.follow(ctx, j)
			}
		}
		asks := !found && !l.waits && !l.fed && !lent && !sending
		if asks && p.waitedInVain(j) { // what has come since for another version is had without a search
			d, found = p.spare(ctx, t, now)
			asks = !found
		}
		if asks && p.up == nil && !j.TriesLeft(0) { // it could try nothing that a search finds
			if d, found = p.spare(ctx, t, now); !found {
				return runner.Result{Verdict: runner.Exhausted, Coverage: j.Coverage}
			}
		} else if asks {
			if r, rests := p.rests(ctx, t); rests {
				if d, found = p.spare(ctx, t, now); !found {
					return r
				}
			}
		}
		mctx, coverage := core.WithSearchCoverage(ctx)
		if !found {
			sctx, answers := core.WithSourceAnswers(mctx)
			if d = p.match(sctx, l.search, t, p.as, prior, picked, now); l.fed || l.told {
				d.uncached, d.result.Search = true, nil // nobody was asked
			}
			core.NoteSourceAnswers(mctx, answers)
			p.spared = p.nobody && answers.SparedFor(nil)
			if p.over {
				if sending {
					return p.follow(ctx, j)
				}
				if d, found = p.spare(ctx, t, now); !found {
					return p.unsearched(j)
				}
			}
		}
		sawPrivate = exact && d.result.PickPrivate
		// Keep's own refusals the search met, recorded with the verdict.
		d.result.Coverage = strings.Join(coverage.KeepCoverage(), ",")
		if d.result.Search != nil {
			d.result.Search.Coverage = d.result.Coverage
		}
		if ctx.Err() != nil {
			return runner.Result{Err: ctx.Err()}
		}
		if !current(p.accounts) {
			return runner.Result{Verdict: runner.AccountUnreadable}
		}
		if d.gone {
			return p.gone(ctx, j, d)
		}
		if picked && d.hold.VaultKey != "" && d.hold.VaultKey == p.bound {
			d.uncached = true // it depends on the title's current binding
		}
		d.uncached = d.uncached || p.own != nil || repairs       // its item can read as progress (owns)
		d.uncached = d.uncached || picked && len(p.excluded) > 0 // it depends on the job's own attempts
		d.uncached = d.uncached || !l.film.Home                  // it depends on who asked
		d.uncached = d.uncached || p.lost != (Resume{})          // it depends on the title's loss
		d.uncached = d.uncached || p.up != nil                   // it depends on the title's copy
		d.uncached = d.uncached || p.several                     // it depends on its other versions
		if p.Add != nil && d.result.Verdict == runner.AwaitingAdd {
			r := p.execute(stepCtx, long, j, t, k.Profile, d, now)
			if p.took == nil && !p.lastResort(ctx, j, t, d.result, r, now) {
				return r
			}
			d = *p.took
		}
		// Cache decisions, never raw search responses, account links or payloads.
		// A copy is confirmed for each job: its item may be gone by the next.
		if len(d.routes) == 0 && d.candidates == nil && len(p.results) < 512 && d.result.Err == nil && !d.uncached {
			cost := len(key.as.Version) + len(key.as.Profile) + len(key.choice) + len(d.result.ResumeRelease)
			for _, a := range d.result.Attempts {
				cost += len(a.ReleaseID) + len(a.Content) + 64
			}
			if cost+p.resultBytes <= 8<<20 {
				p.results[key] = d
				p.resultBytes += cost
			}
		}
	}
	sawPrivate = sawPrivate || exact && d.result.PickPrivate // a cached decision
	r := d.result
	if len(d.routes) > 0 {
		// Bridge the gap between verification and the durable binding. A cached
		// decision can outlive its first binding, for example after Unkeep.
		r.Release = vault.Hold(p.Vault, d.hold.VaultKey)
		if !p.verified(ctx, &d) {
			r.Release()
			if selecting != nil {
				return p.resume(stepCtx, j, *selecting, p.as)
			}
			delete(p.results, key)
			return runner.Result{Err: vault.ErrPayloadMissing, ResumeRelease: d.result.ResumeRelease}
		}
		r.Settle, r.Err = p.adopt(ctx, j, &d)
		if selecting != nil && errors.Is(r.Err, keep.ErrTitleAddOpen) {
			r.Release()
			return p.resume(stepCtx, j, *selecting, p.as) // it found only the add's own item
		}
		if r.Err != nil {
			r.Verdict = runner.Retry
			return r
		}
		if r.Settle != nil {
			return r
		}
		check := p.publicationCheck(d)
		r.Publish = func(ctx context.Context, tx *keep.Store, j keep.Job) error {
			if err := check(); err != nil {
				return err
			}
			return d.publish(ctx, tx, j)
		}
	}
	return r
}

// copyOf looks for a finished copy of j's title before its open add goes on
// with its file selection, which may start a download. It leaves the
// selection its share of the step's time; anything but a copy found is
// false, and the selection goes on.
func (p *pass) copyOf(ctx context.Context, j keep.Job, prior Resume, exact bool, now time.Time) (decision, bool) {
	t, _ := p.title(ctx, j.TitleKey)
	if t == nil || t.IsFutureRelease(now) {
		return decision{}, false
	}
	if at, ok := ctx.Deadline(); ok {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, at.Add(-core.DebridProviderTimeout))
		defer stop()
	}
	l, err := p.look(ctx, j, t, exact, true, now)
	if err != nil {
		return decision{}, false
	}
	return p.has(ctx, j, t, l.film, prior, j.Reason == keep.ReasonPicked, now)
}

// has is the copy that an account has by now of what is known for the job j, whose add is open:
// of its pick, or of what is on its way and of the answer that it has already, or else of what
// Ether's library has for its title. The step goes by that as by the answer of a round, so no
// source is asked.
func (p *pass) has(ctx context.Context, j keep.Job, t *core.Title, film Film, prior Resume, picked bool, now time.Time) (decision, bool) {
	own := p.sent
	if picked {
		own = []core.Release{prior.release()}
	}
	own = slices.DeleteFunc(slices.Clone(own), func(r core.Release) bool { return p.Bars != nil && p.Bars(t.Key, r) })
	more := p.Stored
	if found, ok := j.Answer(); picked {
		more = nil
	} else if ok {
		more = p.again(found)
	}
	known := func(ctx context.Context, t *core.Title, as core.KeepAsker) (core.KeepReview, error) {
		if more == nil {
			return core.KeepReview{Eligible: own}, nil
		}
		rows, err := more(ctx, t, as)
		rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool {
			return slices.ContainsFunc(own, func(o core.Release) bool { return sameRelease(o) == sameRelease(r) })
		})
		return core.KeepReview{Eligible: append(slices.Clone(own), rows...)}, err
	}
	all, joins := p.Sources, p.joins
	defer func() { p.Sources, p.joins = all, joins }()
	p.Sources, p.joins = all.answeredBy(&runner.Round{Read: known}), true
	mctx, coverage := core.WithSearchCoverage(ctx)
	search := p.search
	if !picked {
		search = film.home(search)
	}
	d := p.match(mctx, search, t, p.as, prior, picked, now)
	d.uncached, d.result.Search = true, nil
	d.result.Coverage = strings.Join(coverage.KeepCoverage(), ",")
	return d, len(d.routes) > 0 && ctx.Err() == nil && current(p.accounts)
}

// title reads the job's title from the catalogue, once in a run; nil with what
// becomes of the job without one. An episode that is missing can be there again, under its number or
// another one, so its job waits like one whose key is another episode's. The
// job of a missing film, or of a key that a match has led to another title,
// waits for a change, not a timer.
func (p *pass) title(ctx context.Context, key core.RatingKey) (*core.Title, runner.Result) {
	if p.titled != nil && p.titled.Key == key {
		return p.titled, runner.Result{}
	}
	t, err := p.Title(ctx, key)
	switch {
	case err != nil && !errors.Is(err, core.ErrNotFound):
		return nil, runner.Result{Err: err}
	case err == nil && t != nil && t.Key == key:
		p.titled = t
		return t, runner.Result{}
	case (err != nil || t == nil) && key.Kind() == core.KindEpisode:
		return nil, runner.Result{Verdict: runner.Renumbered}
	}
	return nil, runner.Result{Err: runner.Permanent(cmp.Or(err, core.ErrNotFound))}
}

func (p *pass) verified(ctx context.Context, d *decision) bool {
	return d.binding.Verify(ctx, p.Vault, vault.Key(d.hold.VaultKey)) && p.privacyHolds(ctx, *d)
}

// publicationCheck is the decision's, and whether the title may still have what is bound
// (mayTake), however it was found. What was blocked is asked with the binding. An upgrade also has
// to be the better one still.
func (p *pass) publicationCheck(d decision) func() error {
	check := d.publicationCheck(p.accounts)
	return func() error {
		if p.mayTake(d.release) != "" {
			return keep.ErrStale
		}
		return cmp.Or(check(), p.stillBetter(d))
	}
}

// mayTake is the one rule for whether the title of the job may have r now (mayHave), a torrent or
// an NZB, whatever the job is. It is asked where something leaves (mayCome), where the files of a
// torrent are selected, and under Keep's locks where it is bound. What a person picked is theirs to
// choose: only Keep has to be on.
func (p *pass) mayTake(r core.Release) keep.Filled {
	no := p.mayHave(p.job.TitleKey, p.as, r)
	if no == keep.FilledSkipped && p.job.Reason == keep.ReasonPicked {
		return ""
	}
	return no
}

func (d decision) publicationCheck(accounts []debrid.KeepInventory) func() error {
	return func() error {
		if !current(accounts) || !d.private && core.PrivateHashSeen(d.hold.ContentKey) {
			return keep.ErrStale
		}
		return nil
	}
}

// privacyHolds rechecks a torrent decision against the current vault entry and
// hash record before it is offered for publication: a dead copy is never
// bound, and a copy decided as public is redecided once anything marks it
// private.
func (p *pass) privacyHolds(ctx context.Context, d decision) bool {
	entry, err := p.Vault.Entry(ctx, vault.Key(d.hold.VaultKey))
	if err != nil || entry.Health == vault.HealthDead {
		return false
	}
	return d.private || !entry.Private && !core.PrivateHashSeen(d.hold.ContentKey)
}

const (
	maxCandidates = 128
	maxDetails    = 16
)

// match looks for t among what search finds; a season's job and a pick from a
// season's list have searches of their own.
func (p *pass) match(ctx context.Context, search searcher, t *core.Title, as core.KeepAsker, prior Resume, picked bool, now time.Time) (d decision) {
	season := p.job.Kind == keep.JobSeason && len(p.job.NZBs()) == 0
	switch {
	case p.job.Kind == keep.JobSeason && p.Offered == nil:
		return decision{result: runner.Result{Err: runner.Permanent(errors.New("keep: incomplete matcher sources"))}}
	case season:
		search = func(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
			return p.Offered(ctx, t, as, prior.release())
		}
	case p.repairs:
		search = p.lostRelease
	case picked && prior.Season && p.SearchSeason != nil:
		search = func(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
			ctx, err := p.mayAsk(ctx, t)
			if err != nil {
				return nil, err
			}
			return p.SearchSeason(ctx, t, as, prior.Source)
		}
	case picked && prior.Source != "":
		// No other source could answer for it, nor hold it up.
		all := search
		search = func(ctx context.Context, t *core.Title, as core.KeepAsker) ([]core.Release, error) {
			return all(core.WithOnlyIndexer(ctx, prior.Source), t, as)
		}
	}
	rows, searchErr := search(ctx, t, as)
	if ctx.Err() != nil { // the step was ended, whoever has answered
		return decision{result: runner.Result{Err: ctx.Err()}}
	}
	found := len(rows)
	one := picked || season || p.repairs // the record names the one release
	put := ""                            // the torrent that no search found, but the title has lost
	if !one && p.lost != (Resume{}) {
		first, err := p.lostFirst(ctx, t, as, rows)
		if err != nil {
			return decision{result: runner.Result{Err: err}}
		}
		if len(first) > len(rows) {
			put = p.lost.Content
		}
		rows = first
	}
	// Whatever the job tries comes through here: a search, a list, what was lost.
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool { return p.refuses(t, r) })
	if one {
		if season {
			rows = prior.itself(rows)
		}
		rows, prior = prior.exact(rows)
		// Every exit says whether the release is private now (Run, resolve).
		defer func() { d.result.PickPrivate = prior.Private }()
	}
	usenet := p.nzbs()
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool {
		// Private releases match as Play would use them.
		return r.ID == "" || r.Protocol != core.ProtocolTorrent && !(usenet && r.Protocol == core.ProtocolUsenet)
	})
	// A pick waits for its own source, and is not gone while a source is missing.
	lacks, holds := missed(searchErr) && (!one || len(rows) != 0), false
	if lacks {
		if !one {
			gap := gapFor(p.list, gapOf(searchErr))
			holds = found != 0 && holdsOff(p.job, searchErr, now)
			defer func() {
				d.result.Source, d.result.Nobody, d.result.Holds, d.uncached = gap.Until, gap.Nobody, holds && errors.Is(d.result.Err, searchErr), true
			}()
		}
		if !holds {
			searchErr = nil
		}
	}
	chose := func(core.Release, string) {}
	unasked := p.job.Kind == keep.JobSeason || p.repairs || found == 0 && p.NoSources != nil && p.NoSources(as)
	if (searchErr == nil || holds) && !unasked {
		// The choice is filled in below. Every exit carries it to the history, but one
		// that holds off: that search is not over, unless an account has a copy already.
		search := &keep.HistorySearch{Found: found, Missing: lacks}
		defer func() {
			if !holds || d.result.Verdict == runner.Matched {
				d.result.Search = search
			}
		}()
		chose = func(r core.Release, why string) {
			search.Name, search.Size, search.Why = r.Name, r.Size, why
		}
	}
	if one {
		if d, decided := prior.afterSearch(len(rows) != 0, searchErr, now); decided {
			switch {
			case !d.gone:
			case !picked:
				d.result.Attempts[0].Outcome = keep.AttemptUnfit
			case p.refuses(t, prior.release()):
				d.result.Attempts[0].Outcome = "refused" // blocked since it was picked
			}
			return d
		}
	}
	var best Resume
	switch {
	case one && len(rows) != 0:
		chose(rows[0], keep.ChosePicked)
		// A pick's cursor always carries its whole identity.
		best = prior.pick()
	case len(rows) != 0:
		chose(rows[0], keep.ChoseBest)
		best = Resume{Version: 1, Source: rows[0].IndexerID, Release: rows[0].ID, Content: rows[0].TorrentInfoHash()}
	}
	var attempts []keep.Attempt
	var issue error
	var pending, missing, coming bool
	ctx = debrid.WithKeepRequests(ctx, maxDetails)
	budget := probes{prefix: sha256.New()}
	// No account holds an NZB: those have their turn in the walk (try).
	all := rows
	p.rows = rows
	rows = slices.DeleteFunc(slices.Clone(rows), func(r core.Release) bool { return r.Protocol != core.ProtocolTorrent })
	// A cursor is a performance hint, never authority to reuse a match.
	// Reject it if the ordered candidates or account items have changed.
	start := 0
	if prior.Version == 1 && prior.Prefix != "" && prior.Offset >= 0 && prior.Offset < len(rows) && prior.Next >= 0 {
		start = prior.Offset
		budget.skip = prior.Next
		budget.want = prior.Prefix
		pending = prior.Pending
		missing = prior.Uncertain
		if !one {
			best.Waits = prior.Waits
		}
	}
	waiting := false // for one of Waits
	if lacks && !one {
		// What the title waited for can be of the source that was not asked. Only a search
		// that asked all of them forgets it.
		for _, hash := range strings.Fields(prior.Waits) {
			best, waiting = best.waitsFor(hash), true
		}
	}
	// waits says of rows that the title may still get them from an account that has
	// them. A picked release, a season's and a repair's is named by its record anyway.
	waits := func(rows ...core.Release) {
		for _, r := range rows {
			if hash := r.TorrentInfoHash(); !one && torrentHash(hash) && p.onAccount(hash) {
				best, prior, waiting = best.waitsFor(hash), prior.waitsFor(hash), true
			}
		}
	}
	reset := func(left []core.Release) decision {
		waits(left...)
		// Only a complete search can invalidate a previous cursor.
		r := runner.Result{Err: searchErr}
		if searchErr == nil {
			r.ResumeRelease = best.encode()
		} else if waiting {
			r.ResumeRelease = prior.encode()
		}
		return decision{result: r}
	}
	if p.seesOthers() && p.Add != nil && len(rows) > 0 {
		var err error
		if p.others, err = p.Store.OthersHave(ctx, p.slot, hashes(rows)); err != nil {
			return decision{result: runner.Result{Err: err}}
		}
	}
	// Torrents before the first NZB that an upgrade can still try. It takes the best there is, so
	// what an account has of the others waits for its turn in the walk (next). A title that misses
	// its copy takes that at once.
	first := all
	if p.Add != nil && p.hunts(p.job, now) != misses {
		if i := slices.IndexFunc(all, func(r core.Release) bool { return r.Protocol == core.ProtocolUsenet && p.job.MayTry(r.ID, "") }); i >= 0 {
			first = all[:i]
		}
	}
	// So does what only another version has, unless nothing is before it.
	offer := func(r core.Release) bool {
		hash := r.TorrentInfoHash()
		return p.others[hash] && hash != all[0].TorrentInfoHash() || !slices.ContainsFunc(first, func(o core.Release) bool { return o.TorrentInfoHash() == hash })
	}
	offers := map[string]decision{}
	matched := func(d decision, r core.Release) decision {
		if p.boundAs(&d, r, picked); !picked && !p.repairs {
			chose(r, keep.ChoseHeld)
		}
		d.result = runner.Result{Verdict: runner.Matched, Attempts: append(attempts, keep.Attempt{ReleaseID: r.ID, Outcome: "matched", Content: r.TorrentInfoHash()})}
		return d
	}
	ready := false
	for i, r := range rows {
		if !ready {
			err := p.load(ctx, now)
			torrents := hashes(rows)
			if err == nil {
				// The items Keep has bound for these releases: an account's
				// list can end before them. Each is asked for by its id.
				if p.recalled, err = p.Store.HeldItems(ctx, torrents); err == nil && p.repairs {
					err = p.recallLost(ctx, prior.Content)
				}
			}
			if err != nil {
				return decision{result: runner.Result{Err: err}}
			}
			// A copy of the best torrent that Ether knows of is bound without
			// reading an account. Any other has to stand beside what the
			// accounts show, or a restart would cost the owner quality.
			best := func() (decision, bool) {
				if prior.Prefix != "" {
					return decision{}, false // it was looked at already
				}
				look := probes{prefix: sha256.New(), items: sha256.New()}
				d, outcome, _ := p.torrent(ctx, t, r, &look, now)
				return d, outcome == "matched" && !offer(r)
			}
			if d, ok := p.read(ctx, best); ok {
				return matched(d, r)
			}
			// Asked once every account that is read has a name. The look before
			// that takes finished copies only, and those count everywhere.
			if err := p.exclude(ctx, torrents); err != nil {
				return decision{result: runner.Result{Err: err}}
			}
			ready = true
			if (pending || missing) && prior.Waits == "" { // its cursor is from before Waits
				waits(rows[:start+1]...)
			}
		}
		budget.candidate(r, p)
		if i < start {
			continue
		}
		if i == start && budget.skip == 0 && budget.want != "" && budget.digest() != budget.want {
			return reset(rows[i:])
		}
		if i >= start+maxCandidates {
			waits(rows[i:]...)
			best.Offset, best.Prefix = i, budget.digest()
			budget.exhausted = true
			break
		}
		if ctx.Err() != nil {
			return decision{result: runner.Result{Err: ctx.Err()}}
		}
		d, outcome, err := p.torrent(ctx, t, r, &budget, now)
		coming = coming || outcome == "pending" && !p.job.OthersOver(now)
		if outcome == "matched" && !offer(r) && coming && p.hunts(p.job, now) != misses {
			continue // a better one is on its way, whoever added it
		} else if outcome == "matched" && !offer(r) {
			return matched(d, r)
		} else if outcome == "matched" {
			p.boundAs(&d, r, false)
			offers[r.TorrentInfoHash()] = d
			continue
		} else if outcome == "pending" && !p.sending && p.job.OthersOver(now) {
			p.loading[r.TorrentInfoHash()] = true
			continue // and it was waited for long enough
		} else if outcome == "pending" && offer(r) {
			continue // its add is another version's (OpenAdds), or an NZB goes before it
		}
		attempts = append(attempts, keep.Attempt{ReleaseID: r.ID, Outcome: outcome, Content: r.TorrentInfoHash()})
		if outcome == "pending" || outcome == "missing" || outcome == "unreadable" || p.isUnlisted(r.TorrentInfoHash()) {
			waits(r)
		}
		if outcome == "pending" {
			pending, p.pending = true, append(p.pending, r)
		}
		if outcome == "missing" {
			missing = true
		}
		if err != nil {
			if outcome == "missing" {
				failed := runner.Result{Attempts: attempts, Err: errors.Join(searchErr, issue, err)}
				if waits(rows[i:]...); waiting {
					failed.ResumeRelease = prior.encode()
				}
				return decision{result: failed}
			}
			issue = errors.Join(issue, err)
			// What was known of an account that cannot be read now still
			// counts: its items are read by their ids. An unread detail could
			// itself be the higher ranked match.
			if budget.detailFailed {
				waits(rows[i:]...)
				break
			}
		}
		if budget.invalid || budget.skip > 0 {
			return reset(rows[i:])
		}
		if budget.exhausted {
			waits(rows[i:]...)
			best.Offset, best.Next, best.Prefix = i, budget.position, budget.digest()
			break
		}
	}
	result := runner.Result{Attempts: attempts}
	if issue != nil || searchErr != nil {
		if waiting {
			result.ResumeRelease = prior.encode()
		}
		result.Err = errors.Join(issue, searchErr)
		if issue != nil && !errors.Is(result.Err, core.ErrWaitingForSlot) {
			result.Verdict = runner.AccountUnreadable
			// What another version has or gets needs no account.
			theirs := len(offers) > 0 || len(p.others) > 0 && !budget.detailFailed
			if searchErr == nil && !pending && p.Add != nil && (theirs || len(all) > len(rows) && p.readLong()) {
				return decision{candidates: all, put: put, offers: offers, unread: issue, result: runner.Result{Verdict: runner.AwaitingAdd, Attempts: attempts, ResumeRelease: best.encode()}}
			}
		}
		return decision{result: result}
	}
	if budget.exhausted {
		best.Pending = pending
		best.Uncertain = missing
	}
	if budget.exhausted || prior.Prefix != "" || waiting {
		result.ResumeRelease = best.encode()
	}
	switch {
	case budget.exhausted:
		result.Verdict = runner.Retry
	case pending:
		result.Verdict = runner.Downloading
	case missing:
		result.Verdict = runner.Retry
	default:
		result.Verdict = runner.AwaitingAdd
		if p.Add != nil {
			d.candidates, d.put, d.offers = all, put, offers
		}
		result.ResumeRelease = best.encode()
	}
	d.result = result
	return d
}

// A later match must see the changed account through all its aliases.
// Decisions can depend on a miss anywhere. Keep the file details of every
// torrent but hash, the one that was added or selected.
func (p *pass) changed(fp, hash string) {
	clear(p.results)
	p.resultBytes = 0
	if p.reload == nil {
		p.reload = make(map[string]bool)
	}
	p.reload[fp] = true
	for k, files := range p.details {
		if k.fp == fp && k.hash == hash {
			delete(p.details, k)
			for _, f := range files {
				p.detailBytes -= len(f.Path) + 32
			}
		}
	}
}

// load takes what Ether knows of the accounts, and again of one this pass
// changed. No account is read for the first (read).
func (p *pass) load(ctx context.Context, now time.Time) error {
	if p.loaded && len(p.reload) == 0 {
		return nil
	}
	if !p.loaded && p.Inventories != nil {
		p.accounts = p.Inventories(ctx)
		p.readAt = now
	}
	for i, a := range p.accounts {
		if p.loaded && p.reload[a.Fingerprint] {
			if a.Refresh == nil {
				return debrid.ErrListIncomplete
			}
			p.accounts[i] = a.Refresh(ctx)
		}
		if err := p.identify(ctx, &p.accounts[i]); err != nil {
			return err
		}
		if a = p.accounts[i]; a.Files == nil && p.Add != nil && a.Err == nil {
			return debrid.ErrListIncomplete
		}
	}
	if err := ctx.Err(); err != nil {
		return err // the accounts may be cut short
	}
	clear(p.reload)
	p.loaded = true
	return nil
}

// identify names the user of an account that nobody has read since the start,
// as Keep wrote it down for the same key.
func (p *pass) identify(ctx context.Context, a *debrid.KeepInventory) (err error) {
	if a.Fingerprint == "" && a.ProviderID != "" && a.CredentialFP != "" {
		a.Fingerprint, err = p.Store.AccountIdentity(ctx, a.ProviderID, a.CredentialFP)
	}
	return err
}

// read reads the accounts that are due, each when its turn comes. Before each,
// known is asked whether what is known already decides. One there is no time
// left for keeps the title waiting; those read before it need no reading then.
func (p *pass) read(ctx context.Context, known func() (decision, bool)) (decision, bool) {
	for i, a := range p.accounts {
		if !a.Due {
			continue
		}
		if d, ok := known(); ok {
			return d, true
		}
		if at, ok := ctx.Deadline(); ok && time.Until(at) < core.DebridProviderTimeout {
			p.accounts[i].Err = context.DeadlineExceeded
			continue
		}
		if a.Refresh == nil {
			p.accounts[i].Err = debrid.ErrListIncomplete
			continue
		}
		a = a.Refresh(ctx)
		if err := p.identify(ctx, &a); err != nil {
			a.Err = errors.Join(a.Err, err)
		}
		p.accounts[i] = a
	}
	return decision{}, false
}

// hashes are the torrents of rows.
func hashes(rows []core.Release) (out []string) {
	for _, r := range rows {
		if h := r.TorrentInfoHash(); r.Protocol == core.ProtocolTorrent && torrentHash(h) {
			out = append(out, h)
		}
	}
	return out
}

// exclude reads which of these torrents an account did not get done.
func (p *pass) exclude(ctx context.Context, torrents []string) (err error) {
	var accounts []string
	for _, a := range p.accounts {
		if a.Fingerprint != "" {
			accounts = append(accounts, a.Fingerprint)
		}
	}
	p.excluded, err = p.Store.Exclusions(ctx, p.job, accounts, torrents, p.now)
	maps.DeleteFunc(p.excluded, func(on keep.OpenContent, x keep.Exclusion) bool {
		// One that is private is never downloaded, and a pick's own holds.
		return x.Reason == keep.NoUncached && !x.Until.IsZero() && p.downloads() && !core.PrivateHashSeen(on.ContentKey)
	})
	return err
}

// items are those a has of the torrent, by its list and by Keep's own record.
func (p *pass) items(a debrid.KeepInventory, hash string) []debrid.KeepItem {
	out := a.Items[hash]
	for _, id := range p.recalled[a.Fingerprint][hash] {
		if !slices.ContainsFunc(out, func(it debrid.KeepItem) bool { return it.ID == id }) {
			out = append(slices.Clone(out), debrid.KeepItem{ID: id})
		}
	}
	return out
}

// onAccount reports that an account has an item of the torrent, as far as this run
// knows, or one whose state it does not say.
func (p *pass) onAccount(hash string) bool {
	return slices.ContainsFunc(p.accounts, func(a debrid.KeepInventory) bool { return a.Uncertain[hash] || len(p.items(a, hash)) > 0 })
}

// isUnlisted reports that an account has the torrent finished, without its files yet.
func (p *pass) isUnlisted(hash string) bool {
	return slices.ContainsFunc(p.accounts, func(a debrid.KeepInventory) bool {
		return p.unlisted[keep.OpenContent{ContentKey: hash, AccountFP: a.Fingerprint}]
	})
}

// stands reports that a has an unfinished item of the torrent, a queue entry
// included, as far as this run has read.
func (p *pass) stands(a debrid.KeepInventory, hash string) bool {
	return slices.ContainsFunc(p.items(a, hash), func(it debrid.KeepItem) bool {
		state, asked := p.states[itemKey{a.ProviderID, a.Fingerprint, hash, it.ID}]
		if !asked {
			state = it.State
		}
		return state == debrid.ObservedTransfer
	})
}

type itemKey struct{ provider, fp, hash, id string }

// probes goes through the items of the candidates one by one. Its position
// counts those that were answered, and a later run goes on from there.
type probes struct {
	skip, position                   int
	exhausted, invalid, detailFailed bool
	prefix, items                    hash.Hash
	want                             string
}

func (b *probes) candidate(r core.Release, p *pass) {
	b.position = 0
	// Bind even a skipped release to all relevant inventory rows. Include
	// empty lists, pending downloads and partial reads, not just detail hits.
	b.items = sha256.New()
	enc := json.NewEncoder(b.prefix)
	hash := r.TorrentInfoHash()
	_ = enc.Encode([]string{r.IndexerID, r.ID, r.Protocol, hash, r.ContentID})
	if r.Protocol == core.ProtocolTorrent && p != nil {
		for _, a := range p.accounts {
			_ = enc.Encode([]string{a.ProviderID, a.Fingerprint})
			_ = enc.Encode(a.Err != nil || a.Uncertain[hash])
			_ = enc.Encode(p.items(a, hash))
		}
	}
}

func (b *probes) note(k itemKey) {
	_ = json.NewEncoder(b.items).Encode([]string{k.provider, k.fp, k.hash, k.id})
}
func (b *probes) digest() string {
	data := b.prefix.Sum(nil)
	if b.position > 0 {
		data = b.items.Sum(data)
	}
	return hex.EncodeToString(data)
}

// itemState is the state of an item as the provider says in this run. The list
// may be hours old, so each item is asked for by its id. A finished one whose
// files are not read yet is not: the read of its files answers for it. So it does for each item
// at a service without items, for only of what is cached it has files.
func (p *pass) itemState(ctx context.Context, a debrid.KeepInventory, hash string, it debrid.KeepItem, b *probes) (debrid.ObservedState, error) {
	if a.Cached != nil {
		it.State = debrid.ObservedFinished
	}
	state, key := it.State, itemKey{a.ProviderID, a.Fingerprint, hash, it.ID}
	if _, read := p.details[key]; a.State != nil && (state != debrid.ObservedFinished || read) {
		var ok bool
		if state, ok = p.states[key]; !ok {
			l := a.State(ctx, hash, it.ID)
			switch {
			case errors.Is(l.Err, debrid.ErrKeepRequestsSpent):
				b.exhausted = true
				return state, nil
			case debrid.IsKeepUnnamed(l.Err) && (it.State == debrid.ObservedTransfer || it.State == debrid.ObservedAwaitSelection):
				state = it.State // a whole answer without the item decides nothing: the list does
			case l.Err != nil:
				return debrid.ObservedUnknown, l.Err
			case l.Ended(hash):
				state = debrid.ObservedFailed
			default:
				state = l.State
			}
			p.states[key] = state
		}
	}
	if state == debrid.ObservedUnknown {
		return state, fmt.Errorf("keep: an account shows this release in an unknown state: %w", debrid.ErrListIncomplete)
	}
	return state, nil
}

func (p *pass) files(ctx context.Context, a debrid.KeepInventory, hash, id string, b *probes) ([]debrid.KeepFile, error) {
	key := itemKey{a.ProviderID, a.Fingerprint, hash, id}
	if b.skip > 0 {
		b.skip--
		b.position++
		b.note(key)
		if b.skip == 0 && b.digest() != b.want {
			b.invalid = true
		}
		return nil, nil
	}
	if f, ok := p.details[key]; ok {
		b.note(key)
		b.position++
		return p.asBound(ctx, hash, f)
	}
	var f []debrid.KeepFile
	err := error(debrid.ErrListIncomplete)
	if a.Files != nil {
		f, err = a.Files(ctx, hash, id)
	}
	if errors.Is(err, debrid.ErrKeepRequestsSpent) {
		b.exhausted = true
		return nil, nil
	}
	b.note(key)
	b.position++
	if err == nil {
		p.states[key] = debrid.ObservedFinished
	}
	if err == nil && len(p.details) < 1024 {
		size := 0
		for _, file := range f {
			size += len(file.Path) + 32
		}
		if size+p.detailBytes <= 8<<20 {
			p.details[key] = f
			p.detailBytes += size
		}
	}
	if err != nil {
		return f, err
	}
	return p.asBound(ctx, hash, f)
}

func torrentHash(hash string) bool { return keep.TorrentHash(hash) }

func (p *pass) torrent(ctx context.Context, t *core.Title, r core.Release, b *probes, now time.Time) (decision, string, error) {
	hash := r.TorrentInfoHash()
	if !torrentHash(hash) {
		return decision{}, "no-hash", nil
	}
	var issue error
	var pending bool
	var d decision
	var payload []debrid.KeepFile
	// The torrent a title was marked with is only used where it is held with
	// another file. Where it is not there yet or cannot be read it is passed
	// over; only an account that cannot be read at all counts against that.
	wanted := p.marked.Allows(hash, "")
	for _, a := range p.accounts {
		// What keeps this account from being known keeps the title waiting,
		// unless another account can take it and nobody waits for this one.
		held := !(a.Left || a.NoAdds) || !slices.ContainsFunc(p.accounts, func(o debrid.KeepInventory) bool { return !o.Left && !o.NoAdds })
		waits := func(err error) {
			if p.imports {
				p.untold.note(a, err)
			} else if held {
				issue = errors.Join(issue, err)
			}
		}
		if a.Err != nil {
			waits(a.Err)
		} else if a.Uncertain[hash] && wanted {
			waits(fmt.Errorf("keep: an account shows this release in an unknown state: %w", debrid.ErrListIncomplete))
		}
		if a.Fingerprint == "" || a.ProviderID == "" {
			if issue == nil {
				waits(debrid.ErrListIncomplete)
			}
			continue
		}
		for _, it := range p.items(a, hash) {
			if ctx.Err() != nil {
				return decision{}, "unreadable", ctx.Err()
			}
			if b.skip == 0 {
				var err error
				if it.State, err = p.itemState(ctx, a, hash, it, b); b.exhausted {
					break
				}
				if wanted {
					waits(err)
				}
				// An item waiting for its file selection is progress only for
				// the open add that owns it. For anyone else it is not held
				// and not downloading: the add path decides. A failed one
				// ended since it was listed. Nobody waits for a torrent the
				// account does not get done.
				own := p.owns(a, hash, it.ID)
				x, out := p.excluded[keep.OpenContent{ContentKey: hash, AccountFP: a.Fingerprint}]
				out = out && !x.SendOnly()
				pending = pending || wanted && (it.State == debrid.ObservedTransfer && (own || !out) || it.State == debrid.ObservedAwaitSelection && own)
				if it.State != debrid.ObservedFinished {
					b.note(itemKey{a.ProviderID, a.Fingerprint, hash, it.ID}) // one step of the cursor, as a file read is
					b.position++
					continue
				}
			}
			files, err := p.files(ctx, a, hash, it.ID, b)
			if b.exhausted || b.invalid {
				break
			}
			if errors.Is(err, debrid.ErrGone) {
				continue
			}
			if errors.Is(err, debrid.ErrFilesIncomplete) {
				// Only an open add waits for the files of its finished item.
				// Here such an item does not hold the title, and it matches
				// once its files are known.
				p.unlisted[keep.OpenContent{ContentKey: hash, AccountFP: a.Fingerprint}] = true
				if p.imports {
					waits(err)
				}
				continue
			}
			if err != nil && !wanted {
				continue
			}
			if err != nil {
				b.detailFailed = b.detailFailed || held
				waits(err)
				continue
			}
			if p.renamed != nil {
				named, ok, err := p.renamed(r, files)
				if err != nil {
					p.untold.torrent = errors.Join(p.untold.torrent, err)
				}
				if err != nil || !ok {
					return decision{}, "not-held", ctx.Err()
				}
				r = named
			}
			why, took, err := p.takeItem(ctx, &d, t, r, a, it.ID, files, now)
			if err != nil {
				return decision{}, "missing", err // nothing else is taken in its place
			}
			if why != "" {
				if len(d.routes) == 0 && !p.repairs {
					p.wrong[hash] = true // it has the same files everywhere
					return decision{}, why, nil
				}
				continue
			}
			if took && len(d.routes) == 1 {
				payload = files
			}
		}
		if b.exhausted || b.invalid {
			break
		}
	}
	if len(d.routes) > 0 {
		err := p.describe(ctx, &d, r, payload, now)
		if errors.Is(err, vault.ErrDead) {
			return decision{}, "not-held", nil
		}
		if errors.Is(err, vault.ErrPayloadMissing) {
			return decision{}, "missing", nil
		}
		if err != nil {
			// A failed vault read is retryable and must not let a lower
			// ranked candidate bind in its place.
			return decision{}, "missing", err
		}
		return d, "matched", nil
	}
	if !wanted && !b.exhausted && !b.invalid {
		return decision{}, keep.WrongFile, issue
	}
	if pending {
		// An item of dead content is no progress: it could never be bound.
		c, err := Content(p.Vault, nil)(ctx, hash, "")
		if err != nil {
			return decision{}, "unreadable", errors.Join(issue, err)
		}
		if !c.Dead {
			return decision{}, "pending", issue
		}
	}
	if issue != nil {
		return decision{}, "unreadable", issue
	}
	return decision{}, "not-held", nil
}

// owns reports the item of this job's open add.
func (p *pass) owns(a debrid.KeepInventory, hash, id string) bool {
	item, queue := id, ""
	if q, ok := debrid.KeepQueued(id); ok {
		item, queue = "", q
	}
	return p.own != nil && p.own.Owns(keep.Claim{}, item, queue) && p.own.ContentKey == hash && p.own.ProviderID == a.ProviderID && p.own.AccountFP == a.Fingerprint
}

// addItem takes the copy of t in the item id of the account a for d, a file of the torrent r. No
// torrent is bound but by this, so what is bound (release) is said here.
func (d *decision) addItem(t *core.Title, r core.Release, a debrid.KeepInventory, id string, files []debrid.KeepFile, now time.Time, marked keep.Marked, picked bool) bool {
	if len(files) == 0 {
		return false
	}
	choice, selection, ok := choose(t, r, files, picked)
	if !ok || !marked.Allows(r.TorrentInfoHash(), choice.Path) {
		return false
	}
	if len(d.routes) == 0 {
		d.binding = keep.Binding{FilePath: choice.Path, FileSize: choice.Size, BoundBy: keep.BoundByMatch, Story: keep.StoryOf(t)}
	}
	if choice.Path != d.binding.FilePath || choice.Size != d.binding.FileSize {
		return false
	}
	origin := keep.OriginMatched
	if core.IsServedItem(id) {
		origin = keep.OriginServed
	}
	d.routes = append(d.routes, keep.Route{ProviderID: a.ProviderID, AccountFP: a.Fingerprint, ItemID: id, Origin: origin, Status: keep.RoutePresent, Selection: selection, SeenAt: now})
	d.release = r
	return true
}

func (p *pass) describe(ctx context.Context, d *decision, r core.Release, files []debrid.KeepFile, now time.Time) error {
	r.InfoHash = r.TorrentInfoHash()
	key, private, err := p.descriptor(ctx, r, files, d.binding, p.bound)
	if err != nil {
		return err
	}
	d.private = private
	if private && p.bound != "" && string(key) == p.bound {
		d.seal = func(ctx context.Context, d *decision) error {
			if _, _, err := p.descriptor(ctx, r, files, d.binding, ""); err != nil {
				return err
			}
			if !p.verified(ctx, d) {
				return keep.ErrStale
			}
			return nil
		}
	}
	d.hold = keep.Hold{ReleaseID: r.ID, Protocol: core.ProtocolTorrent, ContentKey: r.InfoHash, Name: r.Name, Size: r.Size, VaultKey: string(key), VerifiedAt: now}
	return nil
}

// pick is r's pick identity without its probe cursor.
func (r Resume) pick() Resume {
	return Resume{Version: r.Version, Protocol: r.Protocol, Source: r.Source, Release: r.Release, Content: r.Content, Target: r.Target, Name: r.Name, Size: r.Size, Private: r.Private, Episode: r.Episode, Season: r.Season, Language: r.Language, Audio: r.Audio, Posted: r.Posted, Published: r.Published, Listed: r.Listed, GUID: r.GUID, Link: r.Link, By: r.By, FileSize: r.FileSize, Account: r.Account}
}

// exact keeps the rows of the picked release (picks) and makes each one the
// release the review chose: its file target is the stored one, so hints
// that changed since cannot move the file, and it is private when the pick
// or any sighting says so. The returned record is r, private once any row
// is (the flag is sticky).
func (r Resume) exact(rows []core.Release) ([]core.Release, Resume) {
	want, _ := keep.TargetKey(r.Target)
	var out []core.Release
	for _, row := range rows {
		if !r.picks(row, want) {
			continue
		}
		r.Private = r.Private || row.Private
		out = append(out, row)
	}
	for i := range out {
		out[i].Target = r.target()
		out[i].Private = r.Private
	}
	return out, r
}

// itself makes the row of the offered release what was found or what the season's job
// carries: a strict pin gives a torrent as another source listed it.
func (r Resume) itself(rows []core.Release) []core.Release {
	var out []core.Release
	for _, row := range rows {
		same := row.Protocol == core.ProtocolTorrent && row.TorrentInfoHash() == r.Content
		if r.Protocol == keep.UsenetProtocol {
			same = row.Protocol == core.ProtocolUsenet && row.IndexerID == r.Source && row.GUID == r.GUID
		}
		if same && len(out) == 0 {
			row.ID, row.IndexerID, row.Name, row.Size = r.Release, r.Source, r.Name, r.Size
			if mine := r.target(); mine != nil && row.Target != nil {
				target := *row.Target
				target.PackID, target.FileName = mine.PackID, mine.FileName // its source's own words
				row.Target = &target
			}
			out = append(out, row)
		}
	}
	return out
}

// offered is an offered release as the record of a job.
func offered(p keep.Pick) (r Resume) {
	_ = json.Unmarshal([]byte(p.Encode()), &r) // the same names
	return r
}

// release is what was found, what a season's job carries, or what is offered a job, as
// its source listed it.
func (r Resume) release() core.Release {
	rel := core.Release{Protocol: core.ProtocolTorrent, IndexerID: r.Source, ID: r.Release, InfoHash: r.Content, Name: r.Name, Size: r.Size, Private: r.Private, SourceLanguage: r.Language, Target: r.target()}
	if r.Protocol == keep.UsenetProtocol {
		rel.Protocol, rel.InfoHash, rel.GUID, rel.NZBURL, rel.ContentID = core.ProtocolUsenet, "", r.GUID, r.Link, r.Saved
	}
	if r.Posted != 0 {
		rel.PubDate = time.UnixMilli(r.Posted)
	}
	if r.Published != 0 {
		rel.UsenetDate, rel.PubDate = rel.PubDate, time.UnixMilli(r.Published)
	}
	if r.Audio != "" {
		rel.Info = releaseparse.Parse(r.Name)
		rel.Info.Languages = releaseparse.MergeStatedAudio(rel.Info, strings.Split(r.Audio, ","))
	}
	return rel
}

// target is a fresh copy of the pick's stored file target; nil when it is
// empty.
func (r Resume) target() *core.ReleaseTarget {
	var t *core.ReleaseTarget
	if r.Target != "" && json.Unmarshal([]byte(r.Target), &t) != nil {
		return nil
	}
	return t
}

// afterSearch is the one decision a picked search leads to. With the exact
// row present the pass goes on (decided false). Without it, a complete search is
// gone (Run decides it against the title's open adds); anything else (a source
// that is missing, an error) waits with the identity kept. A picked job never goes
// on without its row, so it never executes an empty candidate list.
func (r Resume) afterSearch(found bool, searchErr error, now time.Time) (decision, bool) {
	kept := r.pick()
	switch {
	case found:
		return decision{}, false
	case searchErr == nil:
		return decision{gone: true, result: runner.Result{Verdict: runner.NoRelease, ResumeRelease: kept.encode(),
			Attempts: []keep.Attempt{{ReleaseID: r.Release, Outcome: "gone", Content: r.Content}}}}, true
	}
	if at := gapOf(searchErr).Until; !at.IsZero() { // at most a day
		if day := now.Add(24 * time.Hour); at.After(day) {
			at = day
		}
		searchErr = &core.KeepGapError{Until: at, Err: searchErr}
	}
	return decision{result: runner.Result{Err: searchErr, ResumeRelease: kept.encode()}}, true
}

// dispatched reports whether the add d is this pick's: the same release,
// content and file target key.
func (r Resume) dispatched(d keep.Dispatch) bool {
	want, okW := keep.TargetKey(r.Target)
	got, okG := keep.TargetKey(d.Target)
	return okW && okG && want == got && d.ReleaseID == r.Release && d.ContentKey == r.Content
}

// boundKey is the vault key of the hold j's title is bound to, "" when
// it is unbound.
func (p *pass) boundKey(ctx context.Context, j keep.Job) (string, error) {
	bindings, err := p.Store.Bindings(ctx, j.KeepID)
	if err != nil {
		return "", err
	}
	for _, b := range bindings {
		if b.TitleKey != j.TitleKey || b.HoldID == 0 {
			continue
		}
		h, err := p.Store.Hold(ctx, b.HoldID)
		if errors.Is(err, keep.ErrNotFound) {
			return "", nil
		}
		return h.VaultKey, err
	}
	return "", nil
}

// picks reports whether rel is the picked release: version 1, the same
// protocol, source, release ID and normalized hash, and file target key want.
func (r Resume) picks(rel core.Release, want string) bool {
	usenet := rel.Protocol == core.ProtocolUsenet
	return r.Version == 1 && usenet == (r.Protocol == keep.UsenetProtocol) && rel.ID == r.Release && rel.IndexerID == r.Source && rel.TorrentInfoHash() == r.Content && keep.TargetKeyOf(rel.Target) == want
}

// gone ends a pick that a complete search no longer lists (d, NoRelease
// with a "gone" note), unless the title has an open add. This job's own add
// waits for its item or its settlement (Downloading): a finished item was
// decided before the search (ownAdd). Any other add waits as execute would
// (keep.ErrTitleAddOpen).
func (p *pass) gone(ctx context.Context, j keep.Job, d decision) runner.Result {
	open, err := p.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey)
	switch {
	case err != nil:
		return runner.Result{Err: err}
	case len(open) == 0:
		return d.result
	case !open[0].Downloading(j.ID):
		return runner.Result{Err: keep.ErrTitleAddOpen}
	}
	return runner.Result{Verdict: runner.Downloading, ResumeRelease: d.result.ResumeRelease, Coverage: d.result.Coverage}
}
