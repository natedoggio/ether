package match

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/vault"
)

// upload is one release at the fixture's indexer, whole and with the title's
// file unless it says otherwise.
type upload struct {
	refuse   error  // the indexer client's error; an unsent one writes no receipt
	files    string // of the posting; default the title's file
	layout   string // outcome of reading the layout
	verdict  core.CopyVerdict
	why      error
	size     int64     // of its files; default 1 GiB
	posted   time.Time // as the NZB says; zero: it does not
	unlisted bool      // what is missing the NZB leaves out: nobody is asked
	damaged  bool      // a provider has what is missing, and nobody can read it
}

// fetchError is an error of the fixture's indexer client.
type fetchError struct {
	sent  bool
	end   core.KeepFetchEnd
	until time.Time
	none  bool // it has none on any day for whom this is
}

func (fetchError) Error() string { return "fixture" }
func (e fetchError) Unwrap() error {
	if e.none {
		return &core.KeepPolicyError{Kind: core.KeepCoverageSourceLimit, Err: core.ErrBudgetExhausted}
	}
	return nil
}

// news is an indexer and a set of providers that hold uploads by release ID.
type news struct {
	t       *testing.T
	s       *Sources
	uploads map[string]upload
	fetched []string
	checked int
	learned int
	named   string // the file the last layout was read for
	playing bool
	set     string
	during  func(id string) // while an NZB is downloaded
	before  func(id string) // while it waits to leave
}

func usenet(t *testing.T, s *Sources, uploads map[string]upload) *news {
	n := &news{t: t, s: s, uploads: uploads, set: "set"}
	s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
		t.Error("an add")
		return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
	}
	kept := func(ctx context.Context) {
		t.Helper()
		if lane.Of(ctx).Lane != lane.BackgroundKept {
			t.Error("not in Keep's lane")
		}
	}
	s.Usenet = &Usenet{
		Set: func() string { return n.set }, Playing: func() bool { return n.playing },
		SameQuality: func(_ string, a, b core.Release) bool { return a.Info.Height == b.Info.Height },
		Names:       func(r core.Release) (string, []string) { return r.IndexerID, []string{r.ID} },
		Stored: func(ctx context.Context, r core.Release) (vault.Key, error) {
			key, _, err := s.Vault.ByAlias(ctx, r.IndexerID, r.ID)
			return key, err
		},
		StoredAll: func(ctx context.Context, rows []core.Release) ([]bool, error) {
			out := make([]bool, len(rows))
			for i, r := range rows {
				key, _, err := s.Vault.ByAlias(ctx, r.IndexerID, r.ID)
				if out[i] = key != ""; err != nil {
					return nil, err
				}
			}
			return out, nil
		},
		Fetch: func(ctx context.Context, r core.Release) (vault.Key, error) {
			kept(ctx)
			n.fetched = append(n.fetched, r.ID)
			if n.before != nil {
				n.before(r.ID)
			}
			up := n.uploads[r.ID]
			var failed fetchError
			if refused := errors.As(up.refuse, &failed); !refused || failed.sent {
				if err := n.depart(ctx, r); err != nil {
					return "", err
				}
			}
			if n.during != nil {
				n.during(r.ID)
			}
			if err := errors.Join(up.refuse, ctx.Err()); err != nil {
				return "", err
			}
			return n.put(r), nil
		},
		End: func(err error, sent bool) (core.KeepFetchEnd, time.Time) {
			var failed fetchError
			if !errors.As(err, &failed) {
				return core.KeepFetchUnclear, time.Time{}
			}
			if sent != failed.sent {
				t.Errorf("sent %v", sent)
			}
			return failed.end, failed.until
		},
		Layout: func(ctx context.Context, rec *vault.Record, r core.Release, file string, _ func() bool) (*vault.Layout, string, error) {
			kept(ctx)
			n.learned++
			n.named = file
			up := n.uploads[r.ID]
			if up.layout != "" {
				return nil, up.layout, errors.Join(errors.New(up.layout), up.why)
			}
			var l vault.Layout
			files := up.files
			if files == "" {
				files = member
			}
			for name := range strings.FieldsSeq(files) {
				l.Members = append(l.Members, vault.Member{Name: name, Size: cmp.Or(up.size, 1<<30)})
			}
			return &l, "", nil
		},
		Check: func(ctx context.Context, rec *vault.Record, m vault.Member) (core.CopyResult, error) {
			kept(ctx)
			n.checked++
			up := n.uploads[rec.NZB.Files[0].Segments[0].MessageID[2:]]
			got := core.CopyResult{Verdict: up.verdict, Asked: 1, Damaged: up.damaged, Why: up.why, Providers: n.set}
			if up.unlisted {
				got.Asked = 0
			}
			if up.verdict == core.CopyUnclear && up.why == nil {
				got.Verdict = core.CopyOK
			}
			return got, nil
		},
	}
	return n
}

// depart writes the receipt, as the indexer client does before the request.
func (n *news) depart(ctx context.Context, r core.Release) error {
	n.t.Helper()
	db, _ := testDBs.Load(n.s.Store)
	tx := must(db.(*sql.DB).BeginTx(ctx, nil))
	defer tx.Rollback()
	_, names := n.s.Usenet.Names(r)
	if err := core.KeepGrabFrom(ctx).Depart(ctx, tx, r.IndexerID, names); err != nil {
		return err
	}
	return tx.Commit()
}

func (n *news) put(r core.Release) vault.Key {
	date := ""
	if at := n.uploads[r.ID].posted; !at.IsZero() {
		date = fmt.Sprintf(` date="%d"`, at.Unix())
	}
	raw := fmt.Sprintf(`<nzb><file subject="post" poster="A"%s><groups><group>test</group></groups><segments><segment bytes="512" number="1">a@%s</segment></segments></file></nzb>`, date, r.ID)
	key := must(n.s.Vault.Put(n.t.Context(), vault.PutRequest{Release: r, NZB: []byte(raw), Private: true}))
	must(dbOf(n.s.Store).ExecContext(n.t.Context(), `UPDATE vault_releases SET added=? WHERE key=?`, must(n.s.Store.DatabaseTime(n.t.Context())).Unix(), string(key)))
	return key
}

// nzbRow is a release at the indexer, private as those of any indexer that is
// not a public site.
func nzbRow(id string, height int) core.Release {
	return core.Release{ID: id, IndexerID: "news", Name: "Signal.S01E02." + id, Private: true, Target: &core.ReleaseTarget{Season: 1, Episode: 2},
		Info: core.ReleaseInfo{Height: height, Episodes: []int{2}}}
}

func torrentRow(n, height int) core.Release {
	r := rankedRows(n + 1)[n]
	r.Info.Height = height
	return r
}

// turn runs one step of j and stores it as the runner does.
func turn(t *testing.T, s Sources, j keep.Job) (keep.Job, runner.Result) {
	t.Helper()
	return turnIn(t.Context(), t, s, j, nil, nil)
}

// turnIn is turn with a context of its own and within the bound of the searches in vain, if
// there is one. With a round it is j's turn in that.
func turnIn(ctx context.Context, t *testing.T, s Sources, j keep.Job, vain *runner.Vain, of *runner.Round) (keep.Job, runner.Result) {
	t.Helper()
	s = remembers(s)
	if of != nil { // whatever it waits for
		j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "node", must(s.Store.DatabaseTime(ctx)).Add(time.Hour)
		j = must(s.Store.UpdateJob(ctx, j))
	} else {
		j = leaseJob(t, s, j)
	}
	return steppedBy(ctx, t, s, j, vain, of)
}

// steppedBy is turnIn for a job that runs already.
func steppedBy(ctx context.Context, t *testing.T, s Sources, j keep.Job, vain *runner.Vain, of *runner.Round) (keep.Job, runner.Result) {
	t.Helper()
	var r runner.Result
	if of != nil {
		r = of.Join(ctx, s.NewPass(), j)
	} else {
		r = vain.Run(ctx, s.NewPass(), j, j.PressedAt(must(s.Store.Unattended(ctx, j))), must(s.Store.DatabaseTime(ctx)))
	}
	if r.Release != nil {
		defer r.Release()
	}
	defer func() { doneHasACopy(t, s, must(s.Store.Job(ctx, j.ID))) }()
	if r.Settle != nil {
		must(s.Store.SettleDispatch(ctx, keep.Settler{Node: j.OwnerNode, Owner: j}, *r.Settle, runner.Continuation(r)))
		return must(s.Store.Job(ctx, j.ID)), r
	}
	finish := func(r runner.Result) (keep.Job, error) {
		return s.Store.Advance(ctx, j, j.OwnerNode, 0, func(tx *keep.Store, j keep.Job, now time.Time, _ bool) (keep.Job, error) {
			next, err := runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now)
			if err == nil {
				err = tx.RecordStep(ctx, j, next, runner.SearchSaid(next, r), now)
			}
			if err == nil && r.Publish != nil {
				err = r.Publish(ctx, tx, j)
			}
			return next, err
		})
	}
	next, err := finish(r)
	if r.Publish != nil && errors.Is(err, keep.ErrStale) { // what it found is not right any more
		next, err = finish(runner.Result{Verdict: runner.Retry, PickPrivate: r.PickPrivate})
	}
	return must(next, err), r
}

// doneHasACopy: whichever way a job ends as done, its title is bound to a copy.
func doneHasACopy(t *testing.T, s Sources, j keep.Job) {
	t.Helper()
	if b := must(s.Store.Bindings(t.Context(), j.KeepID)); j.Status == keep.JobDone && (len(b) == 0 || b[0].HoldID == 0) {
		t.Errorf("done without a copy: %+v", j)
	}
}

// follow takes turns until j ends or waits.
func follow(t *testing.T, s Sources, j keep.Job) keep.Job {
	t.Helper()
	for range 40 {
		j, _ = turn(t, s, j)
		if now := must(s.Store.DatabaseTime(t.Context())); j.Status != keep.JobParked || goesAt(t, s, j).After(now) {
			return j
		}
	}
	t.Fatalf("no end: %+v", j)
	return j
}

// bound is the release the title of j is bound to.
func bound(t *testing.T, s Sources, j keep.Job) string {
	t.Helper()
	return must(s.Store.Bindings(t.Context(), j.KeepID))[0].ReleaseID
}

func tried(j keep.Job) string {
	var out []string
	for _, a := range j.Attempts {
		if a.Outcome != "not-held" {
			out = append(out, a.ReleaseID+" "+a.Outcome)
		}
	}
	return strings.Join(out, ", ")
}

// The walk down the ranking, torrents and NZBs in one list.
func TestNZBWalk(t *testing.T) {
	day := executionTime.Add(9 * time.Hour)
	used := upload{refuse: fetchError{end: core.KeepFetchDay, until: day}}
	locked := upload{why: errors.New("a provider is locked")}
	again := func(end core.KeepFetchEnd, sent bool) upload { return upload{refuse: fetchError{sent: sent, end: end}} }
	denies := upload{why: core.ErrCopyProviderContradicts}
	other := func(r core.Release) core.Release {
		r.IndexerID = "other"
		return r
	}
	refused := func(end core.KeepFetchEnd) upload { return upload{refuse: fetchError{sent: true, end: end}} }
	noAdds := func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
	}
	for _, tc := range []struct {
		name    string
		asked   [2]int // searches, and NZBs of which every article was asked for
		rows    []core.Release
		uploads map[string]upload
		add     func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error)
		fetched string
		bound   string
		tried   string
		waits   time.Time
	}{
		{name: "the best one", asked: [2]int{1, 1}, rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, fetched: "a", bound: "a", tried: "a matched"},
		{
			name: "bad ones", asked: [2]int{6, 3}, rows: []core.Release{nzbRow("a", 2160), nzbRow("b", 1080), nzbRow("c", 1080), nzbRow("d", 1080), nzbRow("e", 1080), nzbRow("f", 720)},
			uploads: map[string]upload{"a": refused(core.KeepFetchRefused), "b": {verdict: core.CopyMissing}, "c": {files: "Signal.S01E03.mkv"}, "d": {layout: keep.NZBNotMedia}, "e": {why: core.ErrCopyArticleUncertain}},
			fetched: "a b c d e f", bound: "f", tried: "a no-nzb, b articles-missing, c wrong-file, d not-media, e articles-missing, f matched",
		},
		{
			name: "NZBs that cannot be used", asked: [2]int{4, 1}, rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 1080), nzbRow("c", 1080), nzbRow("d", 1080)},
			uploads: map[string]upload{"a": refused(core.KeepFetchUnusable), "b": refused(core.KeepFetchIncomplete), "c": refused(core.KeepFetchUnclear)},
			fetched: "a b c d", bound: "d", tried: "a not-media, b articles-missing, c unclear, d matched",
		},
		{name: "never from here", asked: [2]int{2, 1}, rows: []core.Release{nzbRow("a", 2160), nzbRow("b", 720)}, uploads: map[string]upload{"a": {refuse: fetchError{end: core.KeepFetchNever}}}, fetched: "a b", bound: "b", tried: "a refused, b matched"},
		{name: "torrent first", asked: [2]int{1, 0}, rows: []core.Release{torrentRow(0, 1080), nzbRow("a", 1080)}, add: arrives, bound: "r000", tried: "r000 arrived"},
		{name: "NZB first", asked: [2]int{1, 1}, rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 1080)}, add: arrives, fetched: "a", bound: "a", tried: "a matched"},
		{name: "no account takes torrents", asked: [2]int{1, 1}, rows: []core.Release{torrentRow(0, 2160), torrentRow(1, 2160), nzbRow("a", 1080)}, add: noAdds, fetched: "a", bound: "a", tried: "a matched"},
		{name: "day used, nothing alike", asked: [2]int{1, 0}, rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 720), torrentRow(0, 720)}, uploads: map[string]upload{"a": used}, fetched: "a", waits: executionTime.Add(24 * time.Hour)},
		{name: "none on any day", asked: [2]int{1, 0}, rows: []core.Release{nzbRow("a", 2160), nzbRow("b", 720)}, uploads: map[string]upload{"a": {refuse: fetchError{end: core.KeepFetchNever, none: true}}}, fetched: "a", waits: executionTime.Add(24 * time.Hour)},
		{name: "none on any day, another indexer", asked: [2]int{1, 1}, rows: []core.Release{nzbRow("a", 2160), other(nzbRow("c", 720))}, uploads: map[string]upload{"a": {refuse: fetchError{end: core.KeepFetchNever, none: true}}}, fetched: "a c", bound: "c", tried: "c matched"},
		{name: "day used, another indexer", asked: [2]int{1, 1}, rows: []core.Release{nzbRow("a", 1080), nzbRow("d", 1080), nzbRow("b", 720), other(nzbRow("c", 1080))}, uploads: map[string]upload{"a": used}, fetched: "a c", bound: "c", tried: "c matched"},
		{name: "day used, a torrent", asked: [2]int{1, 0}, rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 1080)}, uploads: map[string]upload{"a": used}, add: arrives, fetched: "a", bound: "r000", tried: "r000 arrived"},
		{name: "provider locked, another NZB", asked: [2]int{2, 2}, rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, uploads: map[string]upload{"a": locked}, fetched: "a b", bound: "b", tried: "a held, b matched"},
		{name: "provider locked, a lesser NZB", asked: [2]int{2, 1}, rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 720)}, uploads: map[string]upload{"a": locked}, fetched: "a", tried: "a held", waits: executionTime.Add(nzbAgain)},
		{name: "provider locked, a torrent", asked: [2]int{2, 1}, rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 1080)}, uploads: map[string]upload{"a": locked}, add: arrives, fetched: "a", bound: "r000", tried: "a held, r000 arrived"},
		{name: "asked to wait", asked: [2]int{2, 0}, rows: []core.Release{nzbRow("a", 1080)}, uploads: map[string]upload{"a": again(core.KeepFetchLater, true)}, fetched: "a", tried: "a held", waits: executionTime.Add(nzbAgain)},
		{name: "asked to wait until then", asked: [2]int{2, 0}, rows: []core.Release{nzbRow("a", 1080)}, uploads: map[string]upload{"a": {refuse: fetchError{sent: true, end: core.KeepFetchLater, until: day}}}, fetched: "a", tried: "a held", waits: day},
		{name: "not sent", asked: [2]int{2, 0}, rows: []core.Release{nzbRow("a", 1080)}, uploads: map[string]upload{"a": again(core.KeepFetchLater, false)}, fetched: "a", tried: "a held", waits: executionTime.Add(nzbAgain)},
		{name: "provider locked, a lesser torrent", asked: [2]int{2, 1}, rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 720)}, uploads: map[string]upload{"a": locked}, add: arrives, fetched: "a", tried: "a held", waits: executionTime.Add(nzbAgain)},
		{name: "cannot be proven, another", asked: [2]int{2, 2}, rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 1080), nzbRow("c", 720)}, uploads: map[string]upload{"a": denies}, fetched: "a b", bound: "b", tried: "a unproven, b matched"},
		{name: "cannot be proven, a lesser one can", asked: [2]int{2, 2}, rows: []core.Release{nzbRow("a", 1080), nzbRow("c", 720)}, uploads: map[string]upload{"a": denies}, fetched: "a c", bound: "c", tried: "a unproven, c matched"},
		{name: "cannot be proven, a lesser torrent", asked: [2]int{2, 1}, rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 720)}, uploads: map[string]upload{"a": denies}, add: arrives, fetched: "a", bound: "r000", tried: "a unproven, r000 arrived"},
		{name: "cannot be proven, a lesser one is missing", asked: [2]int{3, 3}, rows: []core.Release{nzbRow("a", 1080), nzbRow("c", 720)}, uploads: map[string]upload{"a": denies, "c": {verdict: core.CopyMissing}}, fetched: "a c", bound: "a", tried: "a unproven, c articles-missing, a matched"},
		{name: "none can be proven", asked: [2]int{3, 3}, rows: []core.Release{nzbRow("a", 1080), nzbRow("c", 720)}, uploads: map[string]upload{"a": denies, "c": denies}, fetched: "a c", bound: "a", tried: "a unproven, c unproven, a matched"},
		{name: "cannot be proven, a lesser one waits for its day", asked: [2]int{2, 1}, rows: []core.Release{nzbRow("a", 1080), nzbRow("c", 720)}, uploads: map[string]upload{"a": denies, "c": used}, fetched: "a c", tried: "a unproven", waits: executionTime.Add(24 * time.Hour)},
		{name: "cannot be proven, the last", asked: [2]int{2, 2}, rows: []core.Release{nzbRow("a", 1080)}, uploads: map[string]upload{"a": denies}, fetched: "a", bound: "a", tried: "a unproven, a matched"},
		{name: "cannot be proven, a torrent nobody takes", asked: [2]int{2, 2}, rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 1080), torrentRow(1, 720)}, uploads: map[string]upload{"a": denies}, add: noAdds, fetched: "a", bound: "a", tried: "a unproven, a matched"},
		{name: "cannot be proven, another one after a lesser", asked: [2]int{2, 2}, rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 720), nzbRow("c", 1080)}, uploads: map[string]upload{"a": denies}, fetched: "a c", bound: "c", tried: "a unproven, c matched"},
		{name: "cannot be proven, another waits for its day", asked: [2]int{2, 1}, rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, uploads: map[string]upload{"a": denies, "b": used}, fetched: "a b", tried: "a unproven", waits: executionTime.Add(24 * time.Hour)},
		{name: "claims could not all be read", asked: [2]int{2, 1}, rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 720)}, uploads: map[string]upload{"a": {why: core.ErrCopyClaimsUnread}}, add: arrives, fetched: "a", tried: "a held", waits: executionTime.Add(nzbAgain)},
		{name: "list exhausted", asked: [2]int{2, 1}, rows: []core.Release{nzbRow("a", 1080)}, uploads: map[string]upload{"a": {verdict: core.CopyMissing}}, fetched: "a", tried: "a articles-missing", waits: executionTime.Add(24 * time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			n := usenet(t, &s, tc.uploads)
			searches := 0
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				searches++
				return slices.Clone(tc.rows), nil
			}
			if tc.add != nil {
				s.Add = tc.add
			}
			j = follow(t, s, j)
			if got := strings.Join(n.fetched, " "); got != tc.fetched {
				t.Errorf("fetched %q, want %q", got, tc.fetched)
			}
			if got := tried(j); got != tc.tried {
				t.Errorf("tried %q, want %q", got, tc.tried)
			}
			if got := [2]int{searches, n.checked}; got != tc.asked {
				t.Errorf("searched and checked %v times, want %v", got, tc.asked)
			}
			if got := bound(t, s, j); got != tc.bound || (tc.bound != "") != (j.Status == keep.JobDone) {
				t.Errorf("bound to %q, want %q: %+v", got, tc.bound, j)
			}
			if tc.bound == "" && !j.WaitUntil.Equal(tc.waits) {
				t.Errorf("waits until %v, want %v: %+v", j.WaitUntil, tc.waits, j)
			}
			if tc.bound == "" && len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) != 0 {
				t.Error("an open add")
			}
			// Every bad one is told once, with its name and as Usenet's.
			var told []string
			for _, e := range must(keep.Service{Store: s.Store}.TitleHistory(ctx, keep.Principal{Owner: true}, j.TitleKey)) {
				if e.Event == keep.EventAddEnded && e.Service == keep.UsenetProtocol {
					told = append(told, strings.TrimPrefix(e.Name, "Signal.S01E02.")+" "+e.Result)
				}
			}
			slices.Reverse(told)
			want := slices.DeleteFunc(strings.Split(tc.tried, ", "), func(s string) bool {
				return !slices.ContainsFunc([]string{"no-nzb", "articles-missing", "wrong-file", "not-media", "unclear"}, func(end string) bool { return strings.HasSuffix(s, " "+end) })
			})
			if !slices.Equal(told, want) {
				t.Errorf("told %q, want %q", told, want)
			}
		})
	}
}

// An NZB that is no good is a try like an add: after the tenth the job ends, and asks for
// its owner. One that the indexer does not hand over is none.
func TestNZBsAreTries(t *testing.T) {
	for _, tc := range []struct {
		adds, had int
		refused   bool
	}{{adds: 0, had: 10}, {adds: 7, had: 3}, {adds: 7, had: 4, refused: true}} {
		s, j := execution(t)
		n := usenet(t, &s, map[string]upload{})
		var rows []core.Release
		for i := range 13 {
			id := string(rune('a' + i))
			rows = append(rows, nzbRow(id, 1080))
			n.uploads[id] = upload{verdict: core.CopyMissing}
			if tc.refused && i == 0 {
				n.uploads[id] = upload{refuse: fetchError{sent: true, end: core.KeepFetchRefused}}
			}
		}
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
		j.Adds = tc.adds
		j = must(s.Store.UpdateJob(t.Context(), j))
		for range 20 {
			if j, _ = turn(t, s, j); j.Status != keep.JobParked {
				break
			}
		}
		state := must(s.Store.Page(t.Context(), 0, 1, keep.Evidence{})).Keeps[0].Rows[0].State
		if j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || j.Adds != keep.FirstTries || len(n.fetched) != tc.had || state.Kind != keep.NeedsYou {
			t.Errorf("%+v: %d fetched, %v, %+v", tc, len(n.fetched), state, j)
		}
	}
}

// The tenth add ends the job, and no NZB is had after it. An account that was full got none.
func TestTenthAddAndThenAnNZB(t *testing.T) {
	for _, tc := range []struct {
		answer error
		adds   int
	}{
		{debrid.ErrAddRefused, keep.FirstTries},
		{core.ErrDownloadLimit, keep.FirstTries - 1},
	} {
		s, j := execution(t)
		n := usenet(t, &s, nil)
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{torrentRow(0, 1080), nzbRow("a", 1080)}, nil
		}
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			check(t, authorize(ctx, id, q))
			return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, tc.answer
		}
		j.Adds = keep.FirstTries - 1
		j, _ = turn(t, s, must(s.Store.UpdateJob(t.Context(), j)))
		if j.Adds != tc.adds || j.Status != keep.JobParked || len(n.fetched) != 0 {
			t.Fatal(tc.answer, j)
		}
		if j = follow(t, s, j); tc.adds < keep.FirstTries {
			if bound(t, s, j) != "a" {
				t.Error(tc.answer, j)
			}
		} else if j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || len(n.fetched) != 0 {
			t.Errorf("%v: %+v, %v", tc.answer, j, n.fetched)
		}
	}
}

// While it is held back nothing of an NZB is touched, whatever a search
// brings.
func TestNoUsenetWhileHeldBack(t *testing.T) {
	for _, on := range []bool{false, true} {
		s, j := execution(t)
		n := usenet(t, &s, nil)
		if !on {
			s.Usenet = nil
		}
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080)}, nil
		}
		s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
		}
		n.put(nzbRow("a", 1080)) // also not one the server has
		j = follow(t, s, j)
		if got := n.checked + n.learned; (got != 0) != on || (j.Status == keep.JobDone) != on {
			t.Errorf("on %v: %d reads, %+v", on, got, j)
		}
	}
}

// Somebody plays from Usenet: the NZB is downloaded, as no play waits for that, once and
// one alone. Nothing is checked, and nothing is said, until the play is over. The looks
// for that get fewer.
func TestNZBWaitsForPlay(t *testing.T) {
	s, j := execution(t)
	n := usenet(t, &s, nil)
	n.playing = true
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, nil
	}
	j = follow(t, s, j)
	if len(n.fetched) != 1 || n.checked+n.learned != 0 || !j.WaitUntil.Equal(executionTime.Add(playAgain)) || tried(j) != "" {
		t.Fatal(n.fetched, n.checked, j)
	}
	now, looks := executionTime, 0
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
	for ; now.Sub(executionTime) < 2*time.Hour; looks++ {
		now = j.WaitUntil
		if j = follow(t, s, j); len(n.fetched) != 1 || n.checked+n.learned != 0 || j.WaitUntil.Sub(now) < playAgain || j.WaitUntil.Sub(now) > playLonger {
			t.Fatal(n.fetched, n.checked, j)
		}
	}
	if looks > 30 {
		t.Errorf("%d looks in two hours", looks)
	}
	n.playing, now = false, j.WaitUntil
	if j = follow(t, s, j); j.Status != keep.JobDone || len(n.fetched) != 1 {
		t.Errorf("after the play: %v, %+v", n.fetched, j)
	}
}

// Play begins at each point of the work on an NZB. The step asks for nothing
// more, a torrent may still go, and the wait is no round on the release.
func TestPlayBeginsMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name             string
		begins           func(*news)
		learned, checked int
	}{
		{"with the download", func(n *news) { n.during = func(string) { n.playing = true } }, 0, 0},
		{"with the layout", func(n *news) {
			layout := n.s.Usenet.Layout
			n.s.Usenet.Layout = func(ctx context.Context, rec *vault.Record, r core.Release, file string, yield func() bool) (*vault.Layout, string, error) {
				_, _, _ = layout(ctx, rec, r, file, yield)
				n.playing = true
				return nil, "", core.ErrPlaybackFirst
			}
		}, 1, 0},
		{"with the check", func(n *news) {
			n.s.Usenet.Check = func(context.Context, *vault.Record, vault.Member) (core.CopyResult, error) {
				n.playing = true
				return core.CopyResult{Asked: 5, Why: core.ErrPlaybackFirst, Providers: "set"}, nil
			}
		}, 1, 0},
	} {
		s, j := execution(t)
		n := usenet(t, &s, nil)
		tc.begins(n)
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, nil
		}
		j = follow(t, s, j)
		if len(n.fetched) != 1 || n.learned != tc.learned || n.checked != tc.checked || tried(j) != "" || !j.WaitUntil.Equal(executionTime.Add(playAgain)) {
			t.Errorf("%s: fetched %v, learned %d, checked %d, %+v", tc.name, n.fetched, n.learned, n.checked, j)
		}
	}
}

// No provider answers: nothing is said of any NZB, and none is tried.
func TestNoProviderAnswers(t *testing.T) {
	s, j := execution(t)
	n := usenet(t, &s, nil)
	s.Usenet.Check = func(context.Context, *vault.Record, vault.Member) (core.CopyResult, error) {
		return core.CopyResult{Why: errors.New("all locked"), Providers: "set"}, nil
	}
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, nil
	}
	if j = follow(t, s, j); len(n.fetched) != 1 || tried(j) != "" || !j.WaitUntil.Equal(executionTime.Add(nzbAgain)) {
		t.Fatal(n.fetched, j)
	}
}

// sibling is the job of another kept title for which the same posting is
// listed.
func sibling(t *testing.T, s *Sources) keep.Job {
	t.Helper()
	k := must(s.Store.Add(t.Context(), keep.Keep{TitleKey: core.EpisodeKey(3, 1, 2), Profile: "HD"}, keep.Reason{Reason: "owner"}))
	title := episode
	title.Key = k.TitleKey
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &title, nil }
	return must(s.Store.AddJob(t.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
}

// rounds takes n waits of j, each to its end, and says how long they were.
func rounds(t *testing.T, s Sources, j keep.Job, n int) (keep.Job, []time.Duration) {
	t.Helper()
	var out []time.Duration
	now := must(s.Store.DatabaseTime(t.Context()))
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
	for range n {
		if j = follow(t, s, j); j.Status != keep.JobParked {
			break
		}
		out = append(out, j.WaitUntil.Sub(now))
		now = j.WaitUntil
	}
	return j, out
}

// What an indexer leaves for those that nobody waits for holds a title up only until somebody
// does: then its job goes on at once, with what it leaves for people. That is so as well if he
// comes while the job is just being refused, and nothing of it stays with the title, no time
// either. An indexer can also have none for a list on any day.
func TestAPersonOpensTheIndexer(t *testing.T) {
	for n := range 4 {
		meanwhile, refusal := n%2 == 1, fetchError{end: core.KeepFetchDay, until: executionTime.Add(10 * time.Hour)}
		if n > 1 {
			refusal = fetchError{end: core.KeepFetchNever, none: true}
		}
		s, j := execution(t)
		n := usenet(t, &s, map[string]upload{"a": {}})
		joins := func() {
			must(s.Store.Add(t.Context(), keep.Keep{TitleKey: episode.Key, Profile: "HD"}, keep.Reason{Reason: keep.ReasonOwner, Source: "2"}))
		}
		fetch := s.Usenet.Fetch
		s.Usenet.Fetch = func(ctx context.Context, r core.Release) (vault.Key, error) {
			if core.KeepGrabFrom(ctx).Unattended() {
				if meanwhile {
					joins()
				}
				return "", refusal
			}
			return fetch(ctx, r)
		}
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080)}, nil
		}
		must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_reasons SET reason=?`, keep.ReasonList))
		must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET rank=1`))
		if j = must(s.Store.Job(t.Context(), j.ID)); !meanwhile {
			j, _ = turn(t, s, j)
		} else { // he takes the job from its step, of which nothing is written
			if r := remembers(s).NewPass().Run(t.Context(), leaseJob(t, s, j)); r.Release != nil {
				r.Release()
			}
			j = must(s.Store.Job(t.Context(), j.ID))
		}
		if len(j.Attempts) != 0 || len(n.fetched) != 0 {
			t.Fatalf("it says of the release %q, fetched %v", tried(j), n.fetched)
		}
		if !meanwhile {
			if !goesAt(t, s, j).Equal(executionTime.Add(24*time.Hour)) || j.Outcome != keep.JobNoRelease { // as after any search
				t.Fatalf("for the list it waits until %v: %+v", goesAt(t, s, j), j)
			}
			joins()
			j = must(s.Store.Job(t.Context(), j.ID))
		}
		if goesAt(t, s, j).After(executionTime) {
			t.Fatalf("while it is refused %t: it still waits: %+v", meanwhile, j)
		}
		if j = follow(t, s, j); bound(t, s, j) != "a" {
			t.Errorf("while it is refused %t: %+v", meanwhile, j)
		}
	}
}

// An indexer whose day is used up each time it is asked holds a title up for a day, and no longer:
// then the best that can be had is taken, at a look of its own. Of a title that waits for longer
// nothing is held up, and without a lesser one it is looked at as after any search.
func TestUsedUpIndexerHoldsUpOneDay(t *testing.T) {
	for name, tc := range map[string]struct {
		rows   []core.Release
		age    time.Duration
		bound  string
		waited string
	}{
		"a lesser NZB":     {rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 720)}, bound: "b", waited: "[24h0m0s]"},
		"a lesser torrent": {rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 720)}, bound: "r000", waited: "[24h0m0s]"},
		"an older title":   {rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 720)}, age: 24 * time.Hour, bound: "r000", waited: "[]"},
		"nothing lesser":   {rows: []core.Release{nzbRow("a", 1080)}, waited: "[24h0m0s 24h0m0s 24h0m0s 24h0m0s]"},
	} {
		t.Run(name, func(t *testing.T) {
			s, j := execution(t)
			n := usenet(t, &s, map[string]upload{"b": {}})
			if tc.bound == "r000" {
				s.Add = arrives
			}
			fetch := s.Usenet.Fetch
			s.Usenet.Fetch = func(ctx context.Context, r core.Release) (vault.Key, error) {
				if r.IndexerID == "news" {
					return "", fetchError{end: core.KeepFetchDay, until: must(s.Store.DatabaseTime(ctx)).Add(time.Hour)}
				}
				return fetch(ctx, r)
			}
			for i := range tc.rows {
				if tc.rows[i].ID == "b" {
					tc.rows[i].IndexerID = "other"
				}
			}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return slices.Clone(tc.rows), nil
			}
			must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET created_at=?`, executionTime.Add(-tc.age).UnixMilli()))
			j, waited := rounds(t, s, must(s.Store.Job(t.Context(), j.ID)), 4)
			if fmt.Sprint(waited) != tc.waited || bound(t, s, j) != tc.bound {
				t.Errorf("waited %v, bound to %q, fetched %v: %+v", waited, bound(t, s, j), n.fetched, j)
			}
		})
	}
}

// An article that is missing says nothing of a post of the last two hours, for it may not be on
// all servers yet: the NZB is kept, and looked at once more when it is two hours old, without
// another download. How old the post is the NZB says, or else its indexer.
func TestNewPostLacksAnArticle(t *testing.T) {
	ago := func(d time.Duration) time.Time { return executionTime.Add(-d) }
	hour, old, ahead := ago(time.Hour), ago(3*time.Hour), ago(-time.Hour)
	missing := func(posted time.Time) upload { return upload{verdict: core.CopyMissing, posted: posted} }
	for name, tc := range map[string]struct {
		up    upload
		dated time.Time // by its indexer
		held  bool
	}{
		"new":                                  {up: missing(hour), held: true},
		"old":                                  {up: missing(old)},
		"two hours old":                        {up: missing(ago(2 * time.Hour))},
		"new, and an article that may be none": {up: upload{why: core.ErrCopyArticleUncertain, posted: hour}, held: true},
		"new, and its files cannot be told":    {up: upload{layout: keep.NZBIncomplete, why: core.ErrArticleAbsent, posted: hour}, held: true},
		"old, and its files cannot be told":    {up: upload{layout: keep.NZBIncomplete, why: core.ErrArticleAbsent, posted: old}},
		"the NZB leaves out a part of it":      {up: upload{layout: keep.NZBIncomplete, why: core.ErrArticleMissing, posted: hour}},
		"no article of what is missing":        {up: upload{verdict: core.CopyMissing, unlisted: true, posted: hour}},
		"the NZB lacks a volume":               {up: upload{layout: keep.NZBIncomplete, posted: hour}},
		"the NZB leaves out a part":            {up: upload{why: core.ErrCopyPartUnlisted, posted: hour}},
		"an article that nobody can read":      {up: upload{verdict: core.CopyMissing, damaged: true, posted: hour}},
		"a damaged one that may be none":       {up: upload{why: core.ErrCopyArticleUncertain, damaged: true, posted: hour}},
		"an article nobody can be asked for":   {up: upload{why: core.ErrCopyArticleUnusable, posted: hour}},
		"the NZB goes before its indexer":      {up: missing(old), dated: hour},
		"its indexer says":                     {up: missing(time.Time{}), dated: hour, held: true},
		"its indexer says it is old":           {up: missing(time.Time{}), dated: old},
		"nobody says":                          {up: missing(time.Time{})},
		"it says tomorrow":                     {up: missing(ahead), dated: ahead},
		"it says tomorrow, its indexer today":  {up: missing(ahead), dated: hour, held: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, j := execution(t)
			n := usenet(t, &s, map[string]upload{"a": tc.up})
			row := nzbRow("a", 1080)
			row.PubDate = tc.dated
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{row}, nil
			}
			j = follow(t, s, j)
			want, wait := "a articles-missing", 24*time.Hour
			if tc.held {
				want, wait = "a held", time.Hour
			}
			if got := tried(j); got != want || !j.WaitUntil.Equal(executionTime.Add(wait)) {
				t.Fatalf("tried %q, waits until %v: %+v", got, j.WaitUntil, j)
			}
			if !tc.held {
				return
			}
			n.uploads["a"] = upload{}
			at := j.WaitUntil
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return at, nil })
			if j = follow(t, s, j); bound(t, s, j) != "a" || len(n.fetched) != 1 {
				t.Errorf("once it is there: %+v, fetched %v", j, n.fetched)
			}
		})
	}
}

// Meanwhile its title goes on with the next release, also with a lesser one. If there is none it
// waits until then, and the post counts like any other.
func TestNewPostHoldsNothingUp(t *testing.T) {
	for name, tc := range map[string]struct {
		rows   []core.Release
		posted time.Duration // from now
		listed time.Duration
		whole  bool
		bound  string
		waited string
	}{
		"alone":             {rows: []core.Release{nzbRow("a", 1080)}, posted: -30 * time.Minute, waited: "[1h30m0s 24h0m0s]"},
		"alone, whole then": {rows: []core.Release{nzbRow("a", 1080)}, posted: -30 * time.Minute, whole: true, bound: "a", waited: "[1h30m0s]"},
		// Its files are of tomorrow once it was stored, and stay so when that day has come.
		"dated ahead":      {rows: []core.Release{nzbRow("a", 1080)}, posted: 30 * time.Minute, listed: -70 * time.Minute, waited: "[50m0s 24h0m0s]"},
		"one as good":      {rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, posted: -30 * time.Minute, bound: "b", waited: "[]"},
		"a lesser one":     {rows: []core.Release{nzbRow("a", 1080), nzbRow("b", 720)}, posted: -30 * time.Minute, bound: "b", waited: "[]"},
		"a lesser torrent": {rows: []core.Release{nzbRow("a", 1080), torrentRow(0, 720)}, posted: -30 * time.Minute, bound: "r000", waited: "[]"},
	} {
		t.Run(name, func(t *testing.T) {
			s, j := execution(t)
			n := usenet(t, &s, map[string]upload{"a": {verdict: core.CopyMissing, posted: executionTime.Add(tc.posted)}, "b": {}})
			if tc.bound == "r000" {
				s.Add = arrives
			}
			if tc.listed != 0 {
				tc.rows[0].PubDate = executionTime.Add(tc.listed)
			}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return tc.rows, nil }
			j, waited := rounds(t, s, j, 1)
			if n := keep.NZBsTried(j.Attempts) + j.TriesUsed(); j.Status == keep.JobParked && n != 0 {
				t.Errorf("held it counts as %d tries", n)
			}
			if tc.whole {
				n.uploads["a"] = upload{}
			}
			if len(waited) == 1 {
				var more []time.Duration
				j, more = rounds(t, s, j, 1)
				waited = append(waited, more...)
			}
			if fmt.Sprint(waited) != tc.waited || bound(t, s, j) != tc.bound || strings.Count(strings.Join(n.fetched, " "), "a") != 1 {
				t.Errorf("waited %v, bound %q, fetched %v: %s", waited, bound(t, s, j), n.fetched, tried(j))
			}
			if tc.bound == "" && !strings.HasSuffix(tried(j), "a articles-missing") {
				t.Errorf("%s", tried(j))
			}
		})
	}
}

// What is stored costs nothing: of one quality it goes before a torrent, and it is had also
// from an indexer that hands out nothing now.
func TestStoredNZBFirst(t *testing.T) {
	for _, closed := range []bool{false, true} {
		s, j := execution(t)
		n := usenet(t, &s, map[string]upload{"a": {refuse: fetchError{end: core.KeepFetchDay, until: executionTime.Add(9 * time.Hour)}}})
		n.put(nzbRow("b", 1080))
		rows := []core.Release{torrentRow(0, 1080), nzbRow("b", 1080)}
		if closed {
			rows = []core.Release{nzbRow("a", 2160), nzbRow("b", 1080)}
		}
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
		if j = follow(t, s, j); bound(t, s, j) != "b" || slices.Contains(n.fetched, "b") {
			t.Errorf("closed %t: fetched %v, %+v", closed, n.fetched, j)
		}
	}
}

// A release about which three rounds say nothing goes behind the others: it is
// still tried, once a day, and holds nothing up. Each kind of round.
func TestNZBUndecidedHasAnEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		up   upload
		slow bool
		had  bool // the NZB was handed over
	}{
		{"handed over, and then out of time", upload{why: errors.New("locked")}, false, true},
		{"a provider is locked", upload{why: errors.New("locked")}, false, true},
		{"claims could not all be read", upload{why: core.ErrCopyClaimsUnread}, false, true},
		{"always asked to wait", upload{refuse: fetchError{sent: true, end: core.KeepFetchLater}}, false, false},
		{"out of time", upload{}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.slow {
				defer func(d time.Duration) { nzbTime = d }(nzbTime)
				nzbTime = 0
			}
			run := func(rows ...core.Release) (keep.Job, []time.Duration, Sources) {
				s, j := execution(t)
				n := usenet(t, &s, map[string]upload{"a": tc.up})
				if strings.HasSuffix(tc.name, "then out of time") {
					defer func(d time.Duration) { nzbTime = d }(nzbTime)
					n.during = func(string) { nzbTime = 0 } // from the next round on
				}
				s.Add = arrives
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
				j, waited := rounds(t, s, j, 6)
				return j, waited, s
			}
			j, waited, s := run(nzbRow("a", 1080), torrentRow(0, 720))
			if j.Status != keep.JobDone || bound(t, s, j) != "r000" || fmt.Sprint(waited) != "[30m0s 1h0m0s]" {
				t.Errorf("a lesser one waits %v: %+v", waited, j)
			}
			// What was handed over is looked at again each day, and has taken a try. What was not
			// is over for the title, and has taken none.
			j, waited, _ = run(nzbRow("a", 1080))
			if fmt.Sprint(waited) != "[30m0s 1h0m0s 24h0m0s 24h0m0s 24h0m0s 24h0m0s]" {
				t.Errorf("alone it waits %v", waited)
			}
			if keep.Unproven(j.Attempts, "a") != tc.had || keep.Spent(j.Attempts, "a", "") == tc.had || (j.TriesUsed() == 1) != tc.had || j.TriesUsed() > 1 {
				t.Errorf("handed over %t: %d tries, %+v", tc.had, j.TriesUsed(), j.Attempts)
			}
		})
	}
}

// A release the indexer will not hand over now leaves once more, at the time
// it named, and then never again: not for this title and for no other.
func TestNZBLeavesOnceMore(t *testing.T) {
	s, j := execution(t)
	until := executionTime.Add(5 * time.Hour)
	n := usenet(t, &s, map[string]upload{"a": {refuse: fetchError{sent: true, end: core.KeepFetchOnceMore, until: until}}})
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{nzbRow("a", 1080)}, nil
	}
	j, waited := rounds(t, s, j, 1)
	if fmt.Sprint(waited) != "[5h0m0s]" || len(n.fetched) != 1 {
		t.Fatal(waited, n.fetched)
	}
	if j = follow(t, s, j); len(n.fetched) != 2 || tried(j) != "a held, a no-nzb" {
		t.Fatal(n.fetched, tried(j))
	}
	if k := follow(t, s, sibling(t, &s)); len(n.fetched) != 2 || tried(k) != "a no-nzb" {
		t.Fatal(n.fetched, tried(k))
	}
}

// What was downloaded is found by its content when the indexer lists the
// release under other names since.
func TestNZBUnderAnotherName(t *testing.T) {
	s, j := execution(t)
	n := usenet(t, &s, nil)
	s.Usenet.Names = func(r core.Release) (string, []string) { return "news", []string{r.ID, "guid"} }
	row := nzbRow("a", 1080)
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{row}, nil
	}
	if j = follow(t, s, j); bound(t, s, j) != "a" {
		t.Fatal(j)
	}
	row = nzbRow("renamed", 1080)
	if k := follow(t, s, sibling(t, &s)); len(n.fetched) != 1 || bound(t, s, k) != "renamed" {
		t.Fatal(n.fetched, tried(k))
	}
}

// What a person refuses is not taken under another name either: once it is known what the
// NZB holds, the job goes on with the next.
func TestRefusedNZBUnderAnotherName(t *testing.T) {
	s, j := execution(t)
	n := usenet(t, &s, nil)
	key, stored := n.put(nzbRow("a", 1080)), s.Usenet.Stored
	s.Usenet.Stored = func(ctx context.Context, r core.Release) (vault.Key, error) {
		if r.ID == "renamed" {
			return key, nil
		}
		return stored(ctx, r)
	}
	s.Store.SetRepairs(keep.RepairEnv{Refused: func(title core.RatingKey, r core.Release, chosen time.Time) bool {
		return title == j.TitleKey && r.ContentID == string(key) && chosen.IsZero()
	}})
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{nzbRow("renamed", 1080), nzbRow("b", 1080)}, nil
	}
	if j = follow(t, s, j); bound(t, s, j) != "b" || tried(j) != "renamed refused, b matched" {
		t.Fatalf("bound to %q after %s", bound(t, s, j), tried(j))
	}
}

// One that a person blocks after the search is not downloaded any more.
func TestRefusedNZBIsNotFetched(t *testing.T) {
	s, j := execution(t)
	n := usenet(t, &s, nil)
	asked := 0 // of a: with the list, and right before it is downloaded
	s.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
		if r.ID == "a" {
			asked++
		}
		return r.ID == "a" && asked > 1
	}})
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, nil
	}
	if j = follow(t, s, j); bound(t, s, j) != "b" || tried(j) != "a refused, b matched" || !slices.Equal(n.fetched, []string{"b"}) {
		t.Fatalf("bound to %q after %s, downloaded %v", bound(t, s, j), tried(j), n.fetched)
	}
}

// Nor is one that the version may not have any more, be it saved already: the next search goes by
// the new choice, and nothing is noted against the release.
func TestSourcesChangeBeforeAnNZB(t *testing.T) {
	for _, saved := range []bool{false, true} {
		s, j := execution(t)
		n := usenet(t, &s, nil)
		if saved {
			n.put(nzbRow("a", 1080))
		}
		changed := false
		s.MayCome = func(_ core.RatingKey, _ core.KeepAsker, r core.Release) bool {
			changed = changed || r.ID == "a" // since the search
			return r.ID != "a"
		}
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			if changed {
				return []core.Release{nzbRow("b", 1080)}, nil
			}
			return []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, nil
		}
		for range 5 {
			if j = follow(t, s, j); j.Status == keep.JobDone {
				break
			}
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.Add(time.Hour), nil })
		}
		if bound(t, s, j) != "b" || tried(j) != "b matched" || !slices.Equal(n.fetched, []string{"b"}) {
			t.Errorf("saved %v: bound to %q after %s, downloaded %v", saved, bound(t, s, j), tried(j), n.fetched)
		}
	}
}

// The version is asked where the request leaves: the settings can change while it waits for
// another download of the release. Nothing left then, and nothing is written of it.
func TestSourcesChangeWhileAnNZBWaits(t *testing.T) {
	s, j := execution(t)
	n := usenet(t, &s, nil)
	changed := false
	n.before = func(id string) { changed = changed || id == "a" }
	s.MayCome = func(_ core.RatingKey, _ core.KeepAsker, r core.Release) bool { return r.ID != "a" || !changed }
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		if changed {
			return []core.Release{nzbRow("b", 1080)}, nil
		}
		return []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}, nil
	}
	for range 5 {
		if j = follow(t, s, j); j.Status == keep.JobDone {
			break
		}
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.Add(time.Hour), nil })
	}
	var left int
	if err := dbOf(s.Store).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_grabs WHERE release_id='a'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d receipts, %v", left, err)
	}
	if bound(t, s, j) != "b" || tried(j) != "b matched" {
		t.Errorf("bound to %q after %s", bound(t, s, j), tried(j))
	}
}

// The content of the copy that is refused is not taken again, though the block knows only
// what that was called.
func TestRefusedNZBThatNoBlockKnows(t *testing.T) {
	s, j := execution(t)
	n := usenet(t, &s, nil)
	key, stored := n.put(nzbRow("a", 1080)), s.Usenet.Stored
	s.Usenet.Stored = func(ctx context.Context, r core.Release) (vault.Key, error) {
		if r.ID == "renamed" {
			return key, nil
		}
		return stored(ctx, r)
	}
	h := must(s.Store.PutHold(t.Context(), keep.Hold{ReleaseID: "a", Protocol: core.ProtocolUsenet, ContentKey: string(key), Name: oldName}))
	must(dbOf(s.Store).ExecContext(t.Context(), `UPDATE keep_bindings SET hold_id=?,release_id='a' WHERE keep_id=?`, h.ID, j.KeepID))
	s.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool { return r.Name == oldName }})
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{nzbRow("renamed", 1080), nzbRow("b", 1080)}, nil
	}
	if j = follow(t, s, j); bound(t, s, j) != "b" || tried(j) != "renamed refused, b matched" {
		t.Fatalf("bound to %q after %s", bound(t, s, j), tried(j))
	}
}

// One that a person picked goes by the later word: when they picked it, not when it was
// got.
func TestRefusedNZBThatWasPicked(t *testing.T) {
	for _, after := range []bool{false, true} {
		s, j := execution(t)
		n := usenet(t, &s, nil)
		n.put(nzbRow("a", 1080))
		j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(nzbRow("a", 1080)).encode()
		j = must(s.Store.UpdateJob(t.Context(), j))
		blocked := j.CreatedAt.Add(-time.Minute)
		if after {
			blocked = j.CreatedAt.Add(time.Millisecond)
		}
		s.Store.SetRepairs(keep.RepairEnv{Refused: func(_ core.RatingKey, _ core.Release, chosen time.Time) bool {
			return chosen.IsZero() || blocked.After(chosen)
		}})
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080)}, nil
		}
		want := "a"
		if after {
			want = ""
		}
		if j = follow(t, s, j); bound(t, s, j) != want {
			t.Errorf("blocked after the pick %v: bound to %q after %s", after, bound(t, s, j), tried(j))
		}
	}
}

// A job that nobody wants any more, or whose settings changed since its claim,
// sends nothing.
func TestNZBOfAnObsoleteJob(t *testing.T) {
	for name, change := range map[string]func(*testing.T, Sources, keep.Job){
		"stopped": func(t *testing.T, s Sources, j keep.Job) {
			must(s.Store.RemoveReason(t.Context(), j.KeepID, keep.Reason{Reason: "owner", Source: "1"}))
		},
		"other settings": func(t *testing.T, s Sources, j keep.Job) {
			db, _ := testDBs.Load(s.Store)
			must(db.(*sql.DB).ExecContext(t.Context(), `UPDATE keep_titles SET revision=revision+1 WHERE id=?`, j.KeepID))
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, j := execution(t)
			usenet(t, &s, nil)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				change(t, s, j) // after the claim, before the download
				return []core.Release{nzbRow("a", 1080)}, nil
			}
			r := s.NewPass().Run(t.Context(), leaseJob(t, s, j))
			if _, err := s.Store.LookupGrab(t.Context(), "news", []string{"a"}); !errors.Is(err, keep.ErrNotFound) || !errors.Is(r.Err, keep.ErrStale) {
				t.Fatalf("receipt %v, result %+v", err, r)
			}
		})
	}
}

// NZBs do not use up the torrents looked at in one step.
func TestManyNZBsBeforeATorrent(t *testing.T) {
	s, j := execution(t)
	usenet(t, &s, nil)
	a := s.Inventories(t.Context())[0]
	a.Items = map[string][]debrid.KeepItem{rankedHash(0): {{ID: "item", State: debrid.ObservedFinished}}}
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
	var rows []core.Release
	for i := range 3 * maxCandidates {
		rows = append(rows, nzbRow(fmt.Sprint("n", i), 1080))
	}
	rows = append(rows, torrentRow(0, 720))
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
	if j, r := turn(t, s, j); r.Verdict != runner.Matched || bound(t, s, j) != "r000" {
		t.Fatal(r)
	}
}

// A job whose history can take nothing more ends; it does not come back to
// the same release every day. It says so, for there are tries left.
func TestNZBHistoryFull(t *testing.T) {
	s, j := execution(t)
	n := usenet(t, &s, map[string]upload{"a": {verdict: core.CopyMissing}})
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{nzbRow("a", 1080)}, nil
	}
	for i := range 256 {
		j = keep.NoteAttempts(j, []keep.Attempt{{ReleaseID: fmt.Sprint(i), Outcome: keep.NZBRefused}}, executionTime)
	}
	j = follow(t, s, must(s.Store.UpdateJob(t.Context(), j)))
	if j.Status != keep.JobFailed || j.Outcome != keep.JobExhausted || j.Reason != keep.ReasonFull || len(n.fetched) != 1 {
		t.Fatal(j.Status, j.Outcome, j.Reason, n.fetched)
	}
}

// A crash between the request and the NZB leaves the receipt. The NZB is not
// downloaded again: it is unclear what became of it, unless it arrived.
func TestNZBCrash(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrived bool
		late    time.Duration // when the job runs again
		bound   string
		tried   string
	}{
		{"nothing arrived", false, time.Hour, "b", "a unclear, b matched"},
		{"it arrived", true, time.Hour, "a", "a matched"},
		{"it may still arrive", false, time.Second, "", "a held"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			n := usenet(t, &s, nil)
			rows := []core.Release{nzbRow("a", 1080), nzbRow("b", 1080)}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rows, nil }
			work, crash := context.WithCancel(ctx)
			n.during = func(id string) {
				if id == "a" {
					crash()
				}
			}
			j = leaseJob(t, s, j)
			if r := s.NewPass().Run(work, j); r.Err == nil || r.Publish != nil {
				t.Fatal(r)
			}
			j.Status, j.LeaseUntil = keep.JobQueued, time.Time{}
			j = must(s.Store.UpdateJob(ctx, j))
			if tc.arrived {
				n.put(rows[0])
			}
			if tc.bound == "" {
				rows = rows[:1]
			}
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.Add(tc.late), nil })
			j = follow(t, s, j)
			if got := bound(t, s, j); got != tc.bound || tried(j) != tc.tried {
				t.Fatalf("bound to %q, tried %q", got, tried(j))
			}
			if n := len(slices.DeleteFunc(n.fetched, func(id string) bool { return id != "a" })); n != 1 {
				t.Fatal("asked for it", n, "times")
			}
			if tc.arrived {
				if got := must(s.Store.LookupGrab(ctx, "news", []string{"a"})); got.Outcome != keep.GrabSaved || got.ContentKey == "" {
					t.Fatalf("%+v", got)
				}
			}
		})
	}
}

// Providers that change while a copy is checked have not been asked.
func TestNZBProvidersChange(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	n := usenet(t, &s, nil)
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{nzbRow("a", 1080)}, nil
	}
	j = leaseJob(t, s, j)
	r := s.NewPass().Run(ctx, j)
	if r.Publish == nil {
		t.Fatal(r)
	}
	defer r.Release()
	n.set = "others"
	if err := r.Publish(ctx, s.Store, j); !errors.Is(err, keep.ErrStale) {
		t.Fatal(err)
	}
}

// Two episodes of one posting are two files on one hold.
func TestNZBPack(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	n := usenet(t, &s, map[string]upload{"pack": {files: "Signal.S01E02.mkv Signal.S01E03.mkv"}})
	other := must(s.Store.Add(ctx, keep.Keep{TitleKey: core.EpisodeKey(2, 1, 3), Profile: "HD"}, keep.Reason{Reason: "owner"}))
	jobs := []keep.Job{j, must(s.Store.AddJob(ctx, keep.Job{KeepID: other.ID, Kind: keep.JobAdd}))}
	for i, job := range jobs {
		title := episode
		title.Key, title.Episode = job.TitleKey, i+2
		s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &title, nil }
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			r := nzbRow("pack", 1080)
			r.Info.FullSeason, r.Target = true, &core.ReleaseTarget{Season: 1, Episode: i + 2, PackID: "pack"}
			return []core.Release{r}, nil
		}
		if got := follow(t, s, job); got.Status != keep.JobDone {
			t.Fatal(got)
		}
	}
	page := must(s.Store.Page(ctx, 0, 2, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: "set"}}))
	if len(n.fetched) != 1 || n.learned != 1 || page.Counts[keep.State{Kind: keep.Ready}] != 2 {
		t.Fatal(n.fetched, n.learned, page.Counts)
	}
}

// Which file of a posting is the title's: the one playback would open.
func TestNZBFile(t *testing.T) {
	single, pack := nzbRow("a", 1080), nzbRow("b", 1080)
	pack.Info.FullSeason, pack.Target = true, &core.ReleaseTarget{Season: 1, Episode: 2, PackID: "b"}
	film := core.Title{Type: core.TypeMovie}
	for _, tc := range []struct {
		name  string
		title core.Title
		r     core.Release
		files string
		want  string
	}{
		{"film", film, core.Release{Name: "Film.2020"}, "Film.2020.mkv", "Film.2020.mkv"},
		{"film without a name", film, core.Release{Name: "Film.2020"}, "a8f3.mkv", "a8f3.mkv"},
		{"episode", episode, single, member, member},
		{"episode without a name", episode, single, "a8f3.mkv", "a8f3.mkv"},
		{"another episode", episode, single, "Signal.S01E03.mkv", ""},
		{"another season", episode, single, "Signal.S02E02.mkv", ""},
		{"two without names", episode, single, "a8f3.mkv b7e2.mkv", ""},
		{"the episode twice", episode, single, "a/" + member + " b/" + member, ""},
		{"an episode number in another season's folder", episode, single, "S02/E02.mkv", ""},
		{"without a name in a season's folder", episode, single, "Season.1/a8f3.mkv", ""},
		{"in a pack", episode, pack, "Signal.S01E01.mkv " + member, member},
		{"a pack without names", episode, pack, "a8f3.mkv", ""},
		{"another numbering", episode, core.Release{Name: "Signal.S02E04", Info: core.ReleaseInfo{Episodes: []int{4}}, Target: &core.ReleaseTarget{Season: 1, Episode: 2, Aliases: []core.EpisodeNumber{{Season: 2, Episode: 4}}}}, "Signal.S02E04.mkv", "Signal.S02E04.mkv"},
		{"a pack without the episode", episode, pack, "Signal.S01E01.mkv", ""},
	} {
		var l vault.Layout
		for name := range strings.FieldsSeq(tc.files) {
			l.Members = append(l.Members, vault.Member{Name: name, Size: 1 << 30})
		}
		if m, ok := chooseNZB(&tc.title, tc.r, &l, false); m.Name != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: %q", tc.name, m.Name)
		}
	}
}

// A picked NZB is that one or nothing: it waits where it can still be had and
// fails with the reason where it cannot.
func TestPickedNZB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		upload upload
		status keep.JobStatus
		pick   string // status and outcome of the summary
		season bool   // from a season's list
	}{
		{"good", upload{}, keep.JobDone, "", false},
		{"good of a season", upload{}, keep.JobDone, "", true},
		{"cannot be proven", upload{why: core.ErrCopyProviderContradicts}, keep.JobDone, "", false},
		{"day used", upload{refuse: fetchError{end: core.KeepFetchDay, until: executionTime.Add(time.Hour)}}, keep.JobParked, "waiting waiting", false},
		{"provider locked", upload{why: errors.New("locked")}, keep.JobParked, "waiting waiting", false},
		{"claims could not all be read", upload{why: core.ErrCopyClaimsUnread}, keep.JobParked, "waiting waiting", false},
		{"gone", upload{verdict: core.CopyMissing}, keep.JobFailed, "failed articles-missing", false},
		{"not there yet", upload{verdict: core.CopyMissing, posted: executionTime}, keep.JobParked, "waiting waiting", false},
		{"refused", upload{refuse: fetchError{sent: true, end: core.KeepFetchRefused}}, keep.JobFailed, "failed no-nzb", false},
		{"wrong", upload{files: "Signal.S01E09.mkv"}, keep.JobFailed, "failed wrong-file", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			usenet(t, &s, map[string]upload{"a": tc.upload})
			row := nzbRow("a", 1080)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{nzbRow("b", 1080), row, torrentRow(0, 1080)}, nil
			}
			pick := pickOf(row)
			if pick.Season = tc.season; tc.season { // found again as it was found
				s.SearchSeason = func(_ context.Context, _ *core.Title, _ core.KeepAsker, source string) ([]core.Release, error) {
					if source != row.IndexerID {
						t.Errorf("asked %q", source)
					}
					return []core.Release{nzbRow("b", 1080), row}, nil
				}
				s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					t.Error("searched for the title alone")
					return nil, nil
				}
			}
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pick.encode()
			j = follow(t, s, must(s.Store.UpdateJob(ctx, j)))
			got := ""
			if p := must(s.Store.Page(ctx, 0, 1, keep.Evidence{})).Keeps[0].Rows[0].Pick; p != nil {
				got = p.Status + " " + p.Outcome
			}
			if j.Status != tc.status || got != tc.pick || tc.status == keep.JobDone && bound(t, s, j) != "a" {
				t.Fatalf("%q %+v", got, j)
			}
		})
	}
}

// What the vault says of a stored NZB: a dead one is not kept, and one that
// cannot be read now is no verdict.
func TestStoredNZB(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail string
		want string
	}{{"good", "", "a matched"}, {"dead", "", "a articles-missing"}, {"entry", "Entry", ""}, {"record", "Get", ""}, {"name", "ByAlias", ""}} {
		s, j := execution(t)
		n := usenet(t, &s, nil)
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080)}, nil
		}
		key := n.put(nzbRow("a", 1080))
		if tc.name == "dead" {
			check(t, s.Vault.MarkHealth(t.Context(), key, vault.HealthDead))
		}
		if tc.fail != "" {
			s.Vault = flakyVault{Store: s.Vault, fail: tc.fail}
		}
		r := s.NewPass().Run(t.Context(), leaseJob(t, s, j))
		if r.Release != nil {
			r.Release()
		}
		if tc.fail != "" {
			if !errors.Is(r.Err, errBusy) || r.Verdict != runner.Retry || len(r.Attempts) != 0 {
				t.Errorf("%s: %+v", tc.name, r)
			}
			continue
		}
		if len(n.fetched) != 0 || tried(keep.Job{Attempts: r.Attempts}) != tc.want {
			t.Errorf("%s: fetched %v, %+v", tc.name, n.fetched, r)
		}
	}
}

// A pick that has to wait waits longer each time, as any other release.
func TestPickedNZBWaitsLonger(t *testing.T) {
	s, j := execution(t)
	usenet(t, &s, map[string]upload{"a": {why: errors.New("locked")}})
	row := nzbRow("a", 1080)
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{row}, nil
	}
	j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(row).encode()
	if _, waited := rounds(t, s, must(s.Store.UpdateJob(t.Context(), j)), 4); fmt.Sprint(waited) != "[30m0s 1h0m0s 2h0m0s 4h0m0s]" {
		t.Fatal(waited)
	}
}

// What a check could not tell for a reason that is the same tomorrow is settled where a
// copy is chosen, and is no answer of the providers where one is kept.
func TestNZBNeverTold(t *testing.T) {
	for why, want := range map[error]string{
		core.ErrCopyProviderContradicts: keep.NZBUnproven,
		core.ErrCopyArticleUncertain:    keep.NZBIncomplete,
		core.ErrCopyPartUnlisted:        keep.NZBIncomplete,
		core.ErrCopyArticleUnusable:     keep.NZBIncomplete,
		core.ErrCopyClaimsUnread:        "",
		core.ErrPlaybackFirst:           "",
		core.ErrSourceUnavailable:       "",
		nil:                             "",
	} {
		if why != nil {
			why = fmt.Errorf("asked: %w", why)
		}
		if got := neverTold(why); got != want {
			t.Errorf("%v: %q, want %q", why, got, want)
		}
	}
}

// A copy that could not be proven in full says so in the title's history.
func TestUnprovenIsTold(t *testing.T) {
	for want, up := range map[string]upload{"": {}, keep.NZBUnproven: {why: core.ErrCopyProviderContradicts}} {
		s, j := execution(t)
		usenet(t, &s, map[string]upload{"a": up})
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080)}, nil
		}
		j = follow(t, s, j)
		e := must(keep.Service{Store: s.Store}.TitleHistory(t.Context(), keep.Principal{Owner: true}, j.TitleKey))[0]
		if e.Event != keep.EventTied || e.Result != want || e.Service != keep.UsenetProtocol || e.Account != "" {
			t.Errorf("%q: %+v", want, e)
		}
		// So does the copy from the first moment, not only after its first check.
		page := must(s.Store.Page(t.Context(), 0, 1, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: s.Usenet.Set()}}))
		if n := page.Keeps[0].Rows[0].NZB; n == nil || n.Why != want || n.SeenAt.IsZero() != (want != "") {
			t.Errorf("%q: the copy says %+v", want, n)
		}
	}
}

// A file that was lost is not taken for another title without proof, also on providers that
// it was never asked of, and the title that lost it does not get it back by that.
func TestLostNZBIsNotTakenWithoutProof(t *testing.T) {
	for why, want := range map[error]string{core.ErrCopyProviderContradicts: "a articles-missing", nil: "a matched"} {
		ctx := t.Context()
		s, j := execution(t)
		n := usenet(t, &s, map[string]upload{})
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080)}, nil // there is no other
		}
		first := follow(t, s, j)
		state := func(at int) keep.State {
			page := must(s.Store.Page(ctx, 0, 9, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: n.set}}))
			return page.Keeps[at].Rows[0].State
		}
		if bound(t, s, first) != "a" || state(0).Kind != keep.Ready {
			t.Fatal(first, state(0))
		}
		now := must(s.Store.DatabaseTime(ctx))
		s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
		for range 2 {
			now = now.Add(40 * 24 * time.Hour)
			check(t, s.Store.WriteNZBCheck(ctx, nextCheck(t, s, "set"), "set", keep.NZBResult{Answer: keep.NZBGone, Whole: true, Article: &keep.NZBArticle{ID: "x"}}, 1))
		}
		if got := state(0); got.Kind != keep.NeedsYou {
			t.Fatal(got)
		}
		n.set, n.uploads["a"] = "new", upload{why: why}
		lost := state(0)
		second := follow(t, s, sibling(t, &s))
		if got := tried(second); got != want || (bound(t, s, second) == "a") != (why == nil) {
			t.Errorf("%v: tried %q, want %q: %+v", why, got, want, second)
		}
		if got := state(0); why != nil && got != lost || why == nil && got.Kind != keep.Ready {
			t.Errorf("%v: the first title: %s, was %s", why, got, lost)
		}
	}
}

// A file that the NZB describes otherwise than when a title got it is not taken for another
// one without proof either. With it that title has it, and the first one is looked at.
func TestNZBDescribedOtherwiseIsNotTakenWithoutProof(t *testing.T) {
	for _, tc := range []struct {
		why  error
		want string
		size int64 // that the NZB says then
	}{
		{core.ErrCopyProviderContradicts, "a articles-missing", 1 << 30}, {nil, "a matched", 1 << 30},
		{core.ErrCopyProviderContradicts, "a articles-missing", 2 << 30}, {nil, "a matched", 2 << 30},
	} {
		why, want := tc.why, tc.want
		ctx := t.Context()
		s, j := execution(t)
		n := usenet(t, &s, map[string]upload{})
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080)}, nil // there is no other
		}
		first := follow(t, s, j)
		if bound(t, s, first) != "a" {
			t.Fatal(first)
		}
		key := n.put(nzbRow("a", 1080))
		l := must(s.Vault.Get(ctx, key)).Layout
		for i := range l.Members {
			l.Members[i].Size, l.Members[i].Extents = tc.size, []vault.Extent{{Offset: 7, Size: tc.size}}
		}
		check(t, s.Vault.SetLayout(ctx, key, *l))
		n.uploads["a"] = upload{why: why}
		second := follow(t, s, sibling(t, &s))
		if got := tried(second); got != want || (bound(t, s, second) == "a") != (why == nil) {
			t.Errorf("%v: tried %q, want %q: %+v", why, got, want, second)
		}
		page := must(s.Store.Page(ctx, 0, 9, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: n.set}}))
		if got := page.Keeps[0].Rows[0].State; got.Detail != keep.Unconfirmed {
			t.Errorf("%v: the first title: %s", why, got)
		}
		if why == nil {
			c := nextCheck(t, s, n.set)
			if c.Described {
				t.Errorf("not looked at for the first title: %+v", c)
			}
			s.Usenet.Look = func(context.Context, *vault.Record, NZBAsk) (NZBAnswer, error) {
				return NZBAnswer{CopyResult: core.CopyResult{Verdict: core.CopyOK, Providers: n.set}}, nil
			}
			r, counts, err := s.CheckNZB(ctx, c, n.set)
			if err != nil || !counts || r.Answer != keep.NZBThere {
				t.Fatalf("%d bytes: %+v, %v, %v", tc.size, r, counts, err)
			}
			check(t, s.Store.WriteNZBCheck(ctx, c, n.set, r, 1))
			page := must(s.Store.Page(ctx, 0, 9, keep.Evidence{Configured: map[string]string{keep.UsenetProvider: n.set}}))
			for _, k := range page.Keeps {
				if row := k.Rows[0]; row.State.Kind != keep.Ready || row.FileSize != tc.size {
					t.Errorf("%d bytes: %s with %d", tc.size, row.State, row.FileSize)
				}
			}
		}
	}
}

// arrives is an account that takes every torrent at once.
func arrives(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
	return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, authorize(ctx, id, q)
}

// The third round itself puts a release behind for a day: it is not asked a
// fourth time before a lesser quality goes. One whose provider contradicts
// itself is behind at once.
func TestBehindBeginsWithTheThirdRound(t *testing.T) {
	for _, tc := range []struct {
		why   error
		asked int
		want  string
	}{
		{errors.New("locked"), nzbRounds, "r000"},
		{core.ErrCopyProviderContradicts, 1, "r000"},
	} {
		s, j := execution(t)
		n := usenet(t, &s, map[string]upload{"a": {why: tc.why}})
		s.Add = arrives
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080), torrentRow(0, 720)}, nil
		}
		if j, _ = rounds(t, s, j, 4); j.Status != keep.JobDone || bound(t, s, j) != tc.want || n.checked != tc.asked {
			t.Errorf("%v: asked %d times, %+v", tc.why, n.checked, j)
		}
	}
}

// A release that is behind holds nothing up while no NZB can be tried, and one
// that is not does.
func TestBehindDoesNotWaitForUsenet(t *testing.T) {
	for _, behind := range []bool{true, false} {
		for _, playing := range []bool{true, false} {
			s, j := execution(t)
			n := usenet(t, &s, nil)
			if n.playing = playing; !playing {
				s.Usenet.Check = func(context.Context, *vault.Record, vault.Member) (core.CopyResult, error) {
					return core.CopyResult{Why: errors.New("all locked"), Providers: "set"}, nil
				}
			}
			s.Add = arrives
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{nzbRow("a", 1080), torrentRow(0, 720)}, nil
			}
			if behind {
				j.Attempts = []keep.Attempt{{ReleaseID: "a", Outcome: keep.NZBUnproven}}
				j = must(s.Store.UpdateJob(t.Context(), j))
			}
			if j = follow(t, s, j); (j.Status == keep.JobDone) != behind || behind && bound(t, s, j) != "r000" {
				t.Errorf("behind %v, playing %v: %+v", behind, playing, j)
			}
		}
	}
}

// What a title waits for is the torrents' when only a release that is behind
// has a time, so that switching adds on wakes it.
func TestBehindIsNotTheReason(t *testing.T) {
	for _, tc := range []struct {
		behind, unread bool
		outcome        keep.JobOutcome
		reason         string
	}{
		{true, false, keep.JobAddsOff, ""},
		{true, true, keep.JobWaiting, keep.ReasonAccountUnreadable},
		{false, false, keep.JobWaiting, ""},
	} {
		s, j := execution(t)
		usenet(t, &s, nil)
		s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
		}
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080), torrentRow(0, 720)}, nil
		}
		if tc.behind {
			j.Attempts = []keep.Attempt{{ReleaseID: "a", Outcome: keep.NZBUnproven}}
		}
		j.Attempts = append(j.Attempts, keep.HeldNote("a", "", executionTime.Add(24*time.Hour)))
		if tc.unread {
			unreadable(&s)
			j.Reason, j.WaitingSince = keep.ReasonAccountUnreadable, executionTime.Add(-keep.UnreadHolds)
		}
		if j = follow(t, s, must(s.Store.UpdateJob(t.Context(), j))); j.Outcome != tc.outcome || j.Reason != tc.reason {
			t.Errorf("%+v: %+v", tc, j)
		}
	}
}

func unreadable(s *Sources) {
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred", Err: debrid.ErrListIncomplete}}
	}
}

// An account that cannot be read may have a finished copy, so NZBs wait for it,
// but not for more than an hour. No torrent is sent meanwhile, and a refused
// NZB does not start the hour again.
func TestUnreadAccountHoldsNZBsAnHour(t *testing.T) {
	s, j := execution(t)
	n := usenet(t, &s, map[string]upload{"a": {verdict: core.CopyMissing}})
	unreadable(&s)
	s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return []core.Release{torrentRow(0, 1080), nzbRow("a", 1080), nzbRow("b", 1080)}, nil
	}
	now := executionTime
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
	for now.Sub(executionTime) < keep.UnreadHolds {
		if j = follow(t, s, j); len(n.fetched) != 0 || j.Reason != keep.ReasonAccountUnreadable || !j.WaitUntil.After(now) {
			t.Fatal(now, n.fetched, j)
		}
		now = j.WaitUntil
	}
	if j = follow(t, s, j); bound(t, s, j) != "b" || fmt.Sprint(n.fetched) != "[a b]" {
		t.Fatal(n.fetched, j)
	}
}

// An account without room is about torrents: the NZB goes at once, also when
// the account said so to an add, and no second add is made meanwhile. Without
// an NZB the title shows which account it waits for.
func TestFullAccountHoldsNoNZB(t *testing.T) {
	for _, sent := range []bool{true, false} {
		for _, bad := range []bool{false, true} {
			s, j := execution(t)
			up := upload{}
			if bad {
				up.verdict = core.CopyMissing
			}
			usenet(t, &s, map[string]upload{"a": up})
			adds := 0
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				adds++
				if !sent {
					return debrid.KeepReceipt{}, core.ErrDownloadLimit
				}
				check(t, authorize(ctx, id, q))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepRejected}, core.ErrDownloadLimit
			}
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return []core.Release{torrentRow(0, 1080), torrentRow(1, 1080), nzbRow("a", 720)}, nil
			}
			if j = follow(t, s, j); sent && adds != 1 {
				t.Errorf("sent %v, bad %v: %d adds", sent, bad, adds)
			}
			if !bad && bound(t, s, j) != "a" || bad && (j.Status != keep.JobParked || j.WaitAccountFP != "account" || j.FlagAt.IsZero()) {
				t.Errorf("sent %v, bad %v: %+v", sent, bad, j)
			}
		}
	}
}

// A part the posting does not list, or that nobody can be asked for, is never accepted, unlike an article a
// provider will not hand over: not as the last choice and not when picked.
func TestUnlistedPartIsNeverAccepted(t *testing.T) {
	for i, why := range []error{core.ErrCopyPartUnlisted, core.ErrCopyPartUnlisted, core.ErrCopyArticleUnusable, core.ErrCopyArticleUnusable} {
		picked := i%2 == 1
		s, j := execution(t)
		usenet(t, &s, map[string]upload{"a": {why: why}})
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080)}, nil
		}
		j.Attempts = []keep.Attempt{{ReleaseID: "a", Outcome: keep.NZBUnproven}}
		if picked {
			j.Attempts, j.Reason, j.ResumeRelease = nil, keep.ReasonPicked, pickOf(nzbRow("a", 1080)).encode()
		}
		if j = follow(t, s, must(s.Store.UpdateJob(t.Context(), j))); j.Status == keep.JobDone || strings.Contains(tried(j), "matched") || !picked && !strings.Contains(tried(j), keep.NZBIncomplete) {
			t.Errorf("%v, picked %v: %+v", why, picked, j)
		}
	}
}

// An account that takes no add now lets a lesser NZB go, whether it is full or gives an
// answer that says nothing. One that refuses the login is one that cannot be read, and
// holds NZBs for an hour like the others.
func TestAddErrorAndNZB(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		long bool // the title has waited for the account for an hour
		goes bool
	}{
		{"no answer", errors.New("connection reset"), false, true},
		{"full", core.ErrDownloadLimit, false, true},
		{"the login is refused", core.ErrDebridAuth, false, false},
		{"the login is refused for long", core.ErrDebridAuth, true, true},
	} {
		s, j := execution(t)
		n := usenet(t, &s, nil)
		s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
			return debrid.KeepReceipt{}, tc.err
		}
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{torrentRow(0, 1080), nzbRow("a", 720)}, nil
		}
		if tc.long {
			j.Reason, j.WaitingSince = keep.ReasonAccountUnreadable, executionTime.Add(-keep.UnreadHolds)
			j = must(s.Store.UpdateJob(t.Context(), j))
		}
		if j = follow(t, s, j); (len(n.fetched) == 1) != tc.goes || (j.Status == keep.JobDone) != tc.goes {
			t.Errorf("%s: %v, %+v", tc.name, n.fetched, j)
		}
	}
}

// Beside an older server no job takes an NZB. A picked one waits, and is had when
// that server is gone; the others go on with torrents.
func TestNoNZBBesideAnOlderServer(t *testing.T) {
	for _, picked := range []bool{false, true} {
		s, j := execution(t)
		n := usenet(t, &s, map[string]upload{"a": {}})
		known := false
		s.Usenet.Known = func(context.Context) (bool, error) { return known, nil }
		s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
			return []core.Release{nzbRow("a", 1080)}, nil
		}
		if picked {
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(nzbRow("a", 1080)).encode()
			j = must(s.Store.UpdateJob(t.Context(), j))
		}
		j = leaseJob(t, s, j)
		r := s.NewPass().Run(t.Context(), j)
		if len(n.fetched)+n.learned != 0 || r.Publish != nil || picked != errors.Is(r.Err, core.ErrSourceUnavailable) || runner.IsPermanent(r.Err) {
			t.Fatalf("picked %v: %+v, downloaded %v", picked, r, n.fetched)
		}
		known = true
		if j = follow(t, s, j); j.Status != keep.JobDone || bound(t, s, j) != "a" {
			t.Errorf("picked %v: %+v", picked, j)
		}
	}
}
