package match

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// orders are the six orders of three accounts.
var orders = [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}

// kinds are the ways to stand of TestOrderOfTheAccounts.
func kinds(t *testing.T) []standing {
	has := heldError(t)
	keeps := func(h *household, id string, end time.Time) {
		must(dbOf(h.s.Store).ExecContext(h.Context(), `INSERT INTO keep_exclusions(account_fp,content_key,reason,until) VALUES(?,?,'declined',?)`, id+" user", rankedHash(0), end.UnixMilli()))
	}
	paused := func(h *household, id string, end time.Time) {
		h.answer[id] = says(false, until(end, core.ErrDownloadPaused))
	}
	// Another title's add of the torrent there is stopped at the file selection.
	stopped := func(h *household, id string, _ time.Time) {
		h.Helper()
		db := dbOf(h.s.Store)
		var other int64
		if err := db.QueryRowContext(h.Context(), `SELECT id FROM keep_jobs WHERE selection_stop='other'`).Scan(&other); err != nil {
			k := must(h.s.Store.Add(h.Context(), keep.Keep{TitleKey: core.EpisodeKey(2, 1, 3), Profile: "HD"}, keep.Reason{Reason: "owner"}))
			other = must(h.s.Store.AddJob(h.Context(), keep.Job{KeepID: k.ID, Kind: keep.JobAdd})).ID
			must(db.ExecContext(h.Context(), `UPDATE keep_jobs SET selection_stop='other',status='waiting',wait_until=? WHERE id=?`, keep.Passive.UnixMilli(), other))
		}
		must(db.ExecContext(h.Context(), `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,selection,release_id,release_name,release_size,private,target,purpose,cached_only,backup,job_id,keep_id,title_key,claim_id,install_id,node,epoch,state,charged,item_kind,item_id,queue_id,selected,select_count,authorized_at,read_at,updated_at)
SELECT ?,?,'realdebrid',?,?,?,'','r','r',0,0,'','keep-new',0,0,j.id,j.keep_id,j.title_key,'c'||?,'local','node',0,'selecting',1,'','item','','[]',0,0,0,0 FROM keep_jobs j WHERE j.id=?`,
			"stopped "+id, id, id+" user", id+" cred", rankedHash(0), id, other))
	}
	unfinished := func(h *household, id string, _ time.Time) {
		keeps(h, id, h.now.Add(-time.Hour))
		must(dbOf(h.s.Store).ExecContext(h.Context(), `UPDATE keep_exclusions SET reason='stalled' WHERE account_fp=?`, id+" user"))
		if h.items == nil {
			h.items = map[string]map[string][]debrid.KeepItem{}
		}
		h.items[id] = map[string][]debrid.KeepItem{rankedHash(0): {{ID: "still", State: debrid.ObservedTransfer}}}
	}
	return []standing{
		{name: "stopped", set: stopped},
		{name: "unfinished", set: unfinished},
		{name: "has it before a send", set: func(h *household, id string, _ time.Time) { h.answer[id] = says(false, has) }},
		{name: "free", set: func(*household, string, time.Time) {}},
		{name: "says no", set: func(h *household, id string, _ time.Time) { h.stands(id, noOne) }},
		{name: "has it", set: func(h *household, id string, _ time.Time) { h.answer[id] = says(true, has) }},
		{name: "full", until: 2 * time.Hour, set: func(h *household, id string, end time.Time) { h.known(id, end); h.answer[id] = nil }},
		{name: "room soon", until: 10 * time.Minute, set: func(h *household, id string, end time.Time) { h.known(id, end); h.answer[id] = nil }},
		{name: "kept out", until: 3 * time.Hour, set: keeps},
		{name: "kept out for days", until: 60 * time.Hour, set: keeps},
		{name: "paused", until: 4 * time.Hour, set: paused},
		{name: "paused for days", until: 60 * time.Hour, set: paused},
		{name: "lapsed", set: func(h *household, id string, _ time.Time) { h.stands(id, lapsedOne) }},
		{name: "unread", set: func(h *household, id string, _ time.Time) { h.stands(id, unreadOne) }},
		{name: "refuses before a send", set: func(h *household, id string, _ time.Time) { h.answer[id] = says(false, core.ErrNotCached) }},
	}
}

// followed is what became of a job: when it was looked at, what was sent then, and how
// it ended. Which account it was is left out: that is what the order decides.
type followed struct {
	times []string
	sent  map[string]int // the releases, and how often each went out
	job   keep.Job
	taker string
}

// The order of the accounts says who is asked first, and nothing else. Once one of them
// has said no, every set of three gives the same in all six orders, however the others
// stand after that: the same times, the same number of adds, the same end. The two
// others change after the first no, as they do between two looks at a title.
//
// While nobody has said no there is one exception (whoseTurn): the first account that is
// free or has room soon has its turn, and if it is not free the whole job waits for it. One
// that is paused for hours has it only if there is none, and of it, others and full ones the one
// that takes an add first. Those rows say what each order gives, so that a change of it is seen.
//
// Every seventh set is enough for fewer, counted over those that are run: there are far
// more than that of each way to stand.
func TestOrderOfTheAccounts(t *testing.T) {
	ids := []string{"one", "two", "three"}
	base, first := execution(t)
	base.Usenet = nil
	releases := 0
	base.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
		return rankedRows(releases), nil
	}
	run := func(t *testing.T, as []standing, order []int, pick, no bool, long time.Duration) followed {
		s, j := base, first
		if j.Reason, j.ResumeRelease = "", ""; pick {
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
		}
		h := newHousehold(t, &s, "one", "two", "three")
		h.order = []string{ids[order[0]], ids[order[1]], ids[order[2]]}
		j = h.anew(j)
		out := followed{sent: map[string]int{}}
		add := s.Add
		s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
			r, err := add(ctx, id, q)
			if r.Sent && !errors.Is(err, core.ErrDownloadLimit) {
				if out.sent[q.Release.ID]++; err == nil {
					out.taker = id
				}
			}
			return r, err
		}
		if no {
			h.stands("two", lapsedOne)
			h.stands("three", lapsedOne)
			as[0].set(h, "one", h.now)
			j, _ = turn(t, s, j)
			h.left = nil
			if j.Adds != 1 {
				t.Fatalf("nobody said no: %+v", j)
			}
		}
		start := h.now
		for i, a := range as {
			if i > 0 || !no {
				a.set(h, ids[i], start.Add(a.until))
			}
		}
		// When it may look again: at the end of what an account is, six hours after a
		// step, or a day after one that found nobody left. Only an account that cannot be
		// read is looked at as time allows.
		marks, polls, over := []time.Time{}, false, false
		for _, a := range as {
			marks, polls = append(marks, start.Add(a.until)), polls || a.name == "lapsed" || a.name == "unread"
		}
		for range 300 {
			marks = append(marks, h.now.Add(keep.HeldFor))
			for i, a := range as {
				if strings.HasPrefix(a.name, "paused") && !h.now.Before(start.Add(a.until)) {
					h.answer[ids[i]] = nil
				}
			}
			if j, _ = turn(t, s, j); j.Status != keep.JobParked || j.Outcome == keep.JobDownloading {
				over = true
				break
			}
			if j.InLine() {
				marks = append(marks, j.WaitUntil) // its own look, once a day
			}
			next := goesAt(t, s, j)
			if next.After(h.now) {
				if j.Outcome == keep.JobExhausted {
					marks = append(marks, h.now.Add(24*time.Hour))
				}
				if next.Sub(h.now) > keep.ExcludedFor || !polls && !slices.ContainsFunc(marks, func(m time.Time) bool { return next.Sub(m).Abs() <= 5*time.Minute }) {
					t.Errorf("%v: at %s it waits for %s, and nothing ends then: %+v", order, h.now.Sub(start), next.Sub(start), j)
				}
				at := fmt.Sprintf("%s %s", next.Sub(start).Truncate(10*time.Minute), j.Outcome)
				if len(out.times) == 0 || out.times[len(out.times)-1] != at {
					out.times = append(out.times, at)
				}
				if over = next.Sub(start) > long; over {
					break
				}
				h.now = next.Add(time.Second)
			}
		}
		if out.job = j; !over && h.now.Sub(start) < long/2 {
			t.Errorf("%v: no end: %+v", order, j)
		}
		return out
	}
	all := kinds(t)
	of := func(a, b, c int) string { return all[a].name + ", " + all[b].name + ", " + all[c].name }
	n := 0
	for a := range all {
		for b := range all {
			for c := b; c < len(all); c++ {
				as := []standing{all[a], all[b], all[c]}
				no := as[0].name == "says no" || as[0].name == "has it"
				answers := slices.ContainsFunc(as, func(s standing) bool { return s.name == "says no" || s.name == "has it" })
				if !no && (answers || a > b) {
					continue
				}
				if n++; n%7 != 0 && fewer(base.Store) {
					continue
				}
				for _, pick := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, pick %t", of(a, b, c), pick), func(t *testing.T) {
						if !no {
							releases = 1
							for _, order := range orders {
								got := run(t, as, order, pick, false, 0)
								said := fmt.Sprintf("%v, sent %v, %s", got.times, got.sent, got.job.Status)
								turn := slices.IndexFunc(order, func(i int) bool {
									// A pick passes what other jobs were told.
									return as[i].name == "free" || as[i].name == "room soon" || pick && strings.HasPrefix(as[i].name, "kept out")
								})
								if turn < 0 && slices.ContainsFunc(as, func(s standing) bool { return strings.HasPrefix(s.name, "paused") }) {
									for at, i := range order {
										if (strings.HasPrefix(as[i].name, "paused") || as[i].name == "full") && (turn < 0 || as[i].until < as[order[turn]].until) {
											turn = at
										}
									}
								}
								if turn < 0 { // nobody has a turn: the same in every order
									if want := run(t, as, orders[0], pick, false, 0); fmt.Sprintf("%v, sent %v, %s", want.times, want.sent, want.job.Status) != said && !(slices.ContainsFunc(as, func(a standing) bool { return a.name == "unread" }) && strings.HasPrefix(said, "[0s waiting], sent map[]")) { // that one is asked again in a minute, before the others
										t.Errorf("%v: %s, else %v", order, said, want.times)
									}
									continue
								}
								x := as[order[turn]]
								wait := min(x.until, 24*time.Hour)
								for at, i := range order { // one that could not be read is asked again in a minute
									if as[i].name == "unread" && (at < turn || strings.HasPrefix(x.name, "paused") || x.name == "full") {
										wait = 0 // in tens of minutes
									}
									switch end := as[i].until; { // and what another one said may end before
									case as[i].name == "has it before a send":
										wait = min(wait, keep.HeldFor)
									case strings.HasPrefix(as[i].name, "kept out") && end > 0:
										wait = min(wait, end)
									}
								}
								want := fmt.Sprintf("[%s waiting], sent map[], waiting", wait)
								if x.name == "free" || strings.HasPrefix(x.name, "kept out") {
									want = "[], sent map[r000:1], waiting"
								}
								if said != want {
									t.Errorf("%v: %s, want %s", order, said, want)
								}
							}
							return
						}
						releases = 3
						var want string
						for _, order := range orders {
							got := run(t, as, order, pick, true, 5*24*time.Hour)
							said := fmt.Sprintf("%v, taken %t, %s %s", got.times, got.taker != "", got.job.Status, got.job.Outcome)
							if got.taker == "" { // else a free one that comes before spares the others the question
								said += fmt.Sprintf(", %d adds, sent %v", got.job.Adds, got.sent)
							}
							if want == "" {
								want = said
							}
							if said != want {
								t.Errorf("%v:\n %s, in the first order\n %s", order, said, want)
							}
						}
					})
				}
			}
		}
	}
}

// The first account is paused only after the second one has said no, and the third one is
// full until then. In every order of the three the third gets the release as soon as it
// has room: for a search with one try left, and for a season.
func TestPausedAfterANo(t *testing.T) {
	ids := []string{"one", "two", "three"}
	for _, order := range orders {
		for _, season := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v, season %t", order, season), func(t *testing.T) {
				var s *Sources
				var w *turning
				var j keep.Job
				if season {
					w = newTurning(t, 2, 2)
					s = &w.Sources
				} else {
					base, first := execution(t)
					base.Usenet, s, j = nil, &base, first
					base.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
						return rankedRows(keep.FirstTries - 1), nil
					}
				}
				h := newHousehold(t, s, "one", "two", "three")
				h.order = []string{ids[order[0]], ids[order[1]], ids[order[2]]}
				start := h.now
				h.known("one", start.Add(time.Hour))
				h.answer["two"] = says(true, core.ErrNotCached)
				h.known("three", start.Add(2*time.Hour))
				out := h.goesOut()
				for range 60 {
					if h.now.Sub(start) >= time.Hour {
						h.answer["one"] = says(false, until(start.Add(100*time.Hour), core.ErrDownloadPaused))
					}
					var wait time.Duration
					if season {
						wait = w.turns()
					} else {
						if j, _ = turn(t, *s, j); j.Outcome == keep.JobDownloading || j.Status != keep.JobParked {
							break
						}
						wait = goesAt(t, *s, j).Sub(h.now)
					}
					if n := len(*out); n > 0 && (*out)[n-1].account == "three" || h.now.Sub(start) > 5*time.Hour {
						break
					}
					h.now = h.now.Add(max(0, wait) + time.Second)
				}
				last := (*out)[len(*out)-1]
				if last.account != "three" || last.at.Sub(start).Truncate(time.Minute) != 2*time.Hour {
					t.Errorf("the last went to %s after %s: %+v", last.account, last.at.Sub(start), j)
				}
			})
		}
	}
}

// Whose add leaves the free download place of an account to others: what a person asked for
// takes it, and what the server does by itself does not.
func TestUnattended(t *testing.T) {
	s, _ := execution(t)
	ctx := t.Context()
	kept := func(id int64) keep.Keep {
		return must(s.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(id)}, keep.Reason{Reason: keep.ReasonOwner, Source: "1"}))
	}
	person, list, both, two := kept(501), kept(502), kept(503), kept(504)
	must(s.Store.Add(ctx, keep.Keep{TitleKey: two.TitleKey}, keep.Reason{Reason: keep.ReasonOwner, Source: "2"}))
	for _, k := range []keep.Keep{list, both} { // only a list's own turn writes this reason
		must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_reasons SET reason=? WHERE keep_id=?`, keep.ReasonList, k.ID))
	}
	must(s.Store.Add(ctx, keep.Keep{TitleKey: both.TitleKey}, keep.Reason{Reason: keep.ReasonRequest, Source: "2"}))
	p := s.NewPass().(*pass)
	for _, tc := range []struct {
		name string
		keep int64
		job  keep.Job
		want bool
	}{
		{"kept by a person", person.ID, keep.Job{Kind: keep.JobAdd, Batch: "b"}, false},
		{"searched by a person", person.ID, keep.Job{Kind: keep.JobRetry, Batch: "b"}, false},
		{"kept by a list", list.ID, keep.Job{Kind: keep.JobAdd, Batch: "b"}, true},
		{"kept by a list, and searched by a person", list.ID, keep.Job{Kind: keep.JobRetry, Batch: "b"}, false},
		{"kept by a list and asked for", both.ID, keep.Job{Kind: keep.JobAdd, Batch: "b"}, false},
		{"picked", list.ID, keep.Job{Kind: keep.JobRetry, Batch: "b", Reason: keep.ReasonPicked}, false},
		{"put back", person.ID, keep.Job{Kind: keep.JobPutBack}, true},
		{"came with an import", person.ID, keep.Job{Kind: keep.JobAdd, Batch: "import-b"}, true},
		{"came with an import, and a list wants it too", both.ID, keep.Job{Kind: keep.JobAdd, Batch: "import-b"}, true},
		{"came with an import, and another person keeps it", two.ID, keep.Job{Kind: keep.JobAdd, Batch: "import-b"}, false},
		{"came with an import, and searched by a person", person.ID, keep.Job{Kind: keep.JobRetry, Batch: "b"}, false},
		{"the season loop", person.ID, keep.Job{Kind: keep.JobSeason}, true},
		{"an upgrade", person.ID, keep.Job{Kind: keep.JobUpgrade}, true},
		{"an upgrade that a person pressed for", list.ID, keep.Job{Kind: keep.JobUpgrade, Batch: "b"}, false},
		{"searched for with many others", person.ID, keep.Job{Kind: keep.JobRetry, Batch: "list-b"}, true},
		{"a better copy searched for with many others", person.ID, keep.Job{Kind: keep.JobUpgrade, Batch: "list-b"}, true},
	} {
		tc.job.KeepID = tc.keep
		if got := must(p.Store.Unattended(ctx, tc.job)); got != tc.want {
			t.Errorf("%s: %t", tc.name, got)
		}
		if tc.job.Kind != keep.JobAdd && tc.job.Kind != keep.JobRetry {
			continue // they need a copy, or a release that is found
		}
		// The job that is written has the same rank, by the one rule.
		must(dbOf(s.Store).ExecContext(ctx, `UPDATE keep_jobs SET status='done',due_at=NULL WHERE keep_id=?`, tc.keep))
		tc.job.TitleKey = 0
		j, err := s.Store.AddJob(ctx, tc.job)
		check(t, err)
		var rank int
		check(t, dbOf(s.Store).QueryRowContext(ctx, `SELECT rank FROM keep_jobs WHERE id=?`, j.ID).Scan(&rank))
		if (rank == 1) != tc.want {
			t.Errorf("%s: rank %d", tc.name, rank)
		}
	}
}

// Many titles that are searched for together leave the last download place of an account free,
// however long the list is and whoever began it. One title that somebody presses for takes it,
// also one of these, and before all that wait.
func TestSearchedListLeavesTheLastPlace(t *testing.T) {
	const places = 3
	w := newWaiters(t, 0, "one")
	ctx := t.Context()
	keeps := []keep.Keep{}
	add := func(batch string) {
		k := must(w.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(int64(100 + len(keeps))), Profile: "HD"}, keep.Reason{Reason: keep.ReasonOwner, Source: "1"}))
		keeps = append(keeps, k)
		w.jobs = append(w.jobs, must(w.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobRetry, Batch: batch})).ID)
	}
	w.AddIn = func(_ context.Context, _ string, need debrid.KeepNeed) time.Duration {
		free := places - len(w.sent)
		if need.Unattended {
			free--
		}
		if free > 0 {
			return 0
		}
		return time.Hour
	}
	var got []int64
	send := w.Add
	w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		got = append(got, q.Title.Key.TMDB())
		return send(ctx, id, q)
	}
	want := func(what string, titles ...int64) {
		t.Helper()
		w.turns()
		if !slices.Equal(got, titles) {
			t.Errorf("%s: added %v, want %v", what, got, titles)
		}
		// What is on its way holds its place, and nothing here looks at it again.
		must(dbOf(w.Store).ExecContext(ctx, `UPDATE keep_jobs SET status='done',outcome='',due_at=NULL WHERE outcome='downloading'`))
	}
	for range 6 {
		add("list-many")
	}
	want("the list alone", 100, 101)
	w.now = w.now.Add(time.Minute)
	w.jobs = append(w.jobs, must(w.Store.SupersedeJob(ctx, must(w.Store.Jobs(ctx, keeps[4].ID))[0], keep.JobRetry)).ID)
	want("a press on one of its titles", 100, 101, 104)
	add("b")
	want("a press while nothing is free", 100, 101, 104)
	w.sent = w.sent[1:] // one is there
	want("one place again", 100, 101, 104, 106)
	w.sent = w.sent[2:]
	want("two places", 100, 101, 104, 106, 102)
}
