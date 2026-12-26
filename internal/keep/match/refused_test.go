package match

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptrace"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

type answer struct {
	code int
	body string
}

// saysNo is one way in which a service does not take a torrent.
type saysNo struct {
	name, kind string
	answers    map[string]answer // by path
	why        string            // what is written down of it
	kept       time.Duration
}

var addPaths = map[string]string{config.DebridRealDebrid: "/torrents/addMagnet", config.DebridAllDebrid: "/v4/magnet/upload", config.DebridTorBox: "/torrents/createtorrent", config.DebridOffcloud: "/cloud"}

// noes are the answers of each service to an add that was sent. TorBox has no word
// of its own for a refusal.
func noes() []saysNo {
	const rdFile = `{"error":"file_not_allowed","error_code":28}`
	const rdNo = `{"error":"infringing_file","error_code":35}`
	made := answer{201, `{"id":"77"}`}
	hash := rankedHash(0)
	return []saysNo{
		{"Real-Debrid refuses it", config.DebridRealDebrid, map[string]answer{"/torrents/addMagnet": {451, rdNo}}, keep.NoDeclined, keep.HeldFor},
		{"Real-Debrid does not allow it", config.DebridRealDebrid, map[string]answer{"/torrents/addMagnet": {403, rdFile}}, keep.NoBlocked, keep.ExcludedFor},
		{"Real-Debrid refuses the link", config.DebridRealDebrid, map[string]answer{"/torrents/addMagnet": made, "/unrestrict/link": {451, rdNo},
			"/torrents/info/77": {200, fmt.Sprintf(`{"id":"77","hash":%q,"status":"downloaded","files":[{"id":1,"path":"/Signal.S01E02.mkv","bytes":1000000000,"selected":1}],"links":["https://rd.example/file"]}`, hash)}}, keep.NoBlocked, keep.ExcludedFor},
		{"Real-Debrid has it not cached", config.DebridRealDebrid, map[string]answer{"/torrents/addMagnet": made, "/torrents/delete/77": {204, ""},
			"/torrents/info/77": {200, fmt.Sprintf(`{"id":"77","hash":%q,"status":"downloading","files":[],"links":[]}`, hash)}}, keep.NoUncached, keep.HeldFor},
		{"AllDebrid refuses it", config.DebridAllDebrid, map[string]answer{"/v4/magnet/upload": {200, `{"status":"error","error":{"code":"MAGNET_INFRINGING_FILE","message":"blocked"}}`}}, keep.NoBlocked, keep.ExcludedFor},
		{"AllDebrid has it not cached", config.DebridAllDebrid, map[string]answer{"/v4/magnet/upload": {200, fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":77,"hash":%q,"ready":false}]}}`, hash)},
			"/v4.1/magnet/status?id=77": {200, fmt.Sprintf(`{"status":"success","data":{"magnets":[{"id":77,"hash":%q,"statusCode":1,"uploadDate":1700000000}]}}`, hash)},
			"/v4/magnet/delete":         {200, `{"status":"success","data":{"message":"Magnet was successfully deleted"}}`}}, keep.NoUncached, keep.HeldFor},
		{"TorBox refuses it by the status alone", config.DebridTorBox, map[string]answer{"/torrents/createtorrent": {451, `{"success":false,"detail":"no"}`}}, keep.NoBlocked, keep.ExcludedFor},
		{"TorBox has it not cached", config.DebridTorBox, map[string]answer{"/torrents/createtorrent": {400, `{"success":false,"error":"DOWNLOAD_NOT_CACHED","detail":"not cached"}`}}, keep.NoUncached, keep.HeldFor},
		{"Offcloud blocks it", config.DebridOffcloud, map[string]answer{"/cloud": {200, `{"error":"blocked (dmca)"}`}}, keep.NoBlocked, keep.ExcludedFor},
		{"Offcloud refuses the link", config.DebridOffcloud, map[string]answer{"/cloud": {200, `{"error":"Invalid magnet link"}`}}, keep.NoDeclined, keep.HeldFor},
	}
}

// That a service does not take a torrent is about that account. The next one that
// takes adds has its turn at once, for a pick too, and the first is not asked for it
// again for a while. Each of them is one of the title's tries. Once nobody is left
// the release is spent, as with the only account, and a pick has failed.
//
// Every fifth row is enough for fewer: each answer comes up, and each of the six ways
// that one is followed.
func TestANoIsOneAccounts(t *testing.T) {
	all, row := noes(), -1
	base, job := execution(t)
	for _, no := range all {
		for _, others := range []string{"another takes it", "another says no too", "no other"} {
			for _, picked := range []bool{false, true} {
				if row++; row%5 != 0 && fewer(base.Store) {
					continue
				}
				t.Run(fmt.Sprintf("%s, %s, picked %t", no.name, others, picked), func(t *testing.T) {
					ctx := t.Context()
					s, j := base, job
					if others == "another takes it" {
						s, j = execution(t) // its title has a copy then
					}
					s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
					s.Download = func() bool { return false }
					if picked {
						j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(1)[0]).encode()
					}
					j = leaseJob(t, s, anew(t, s.Store, j))
					second := all[4] // AllDebrid's
					if no.kind == second.kind {
						second = all[0]
					}
					kinds := []string{no.kind}
					if others != "no other" {
						kinds = append(kinds, second.kind)
					}
					says := maps.Clone(no.answers)
					if others == "another says no too" {
						maps.Copy(says, second.answers)
					}
					now, adds := executionTime, map[string]int{}
					svc := accounts(t, s, &now, scriptedProvider(t, s, j, second.kind, "ready", new(int)), func(r *http.Request) (int, string, bool) {
						for kind, path := range addPaths {
							if r.URL.Path == path {
								adds[kind]++
							}
						}
						path := r.URL.Path
						if id := r.URL.Query().Get("id"); id != "" {
							path += "?id=" + id
						}
						a, ok := says[path]
						if trace := httptrace.ContextClientTrace(r.Context()); ok && trace != nil && trace.WroteRequest != nil {
							trace.WroteRequest(httptrace.WroteRequestInfo{}) // as the real transport says
						}
						return a.code, a.body, ok
					}, kinds...)
					s.Inventories, s.Add, s.Claim = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim
					step := func() { // as leading
						j = leaseJob(t, s, j)
						r := s.NewPass().Run(leading(t, s), j)
						if r.Settle != nil {
							j = settle(t, s, j, r)
							return
						}
						j = must(s.Store.Advance(ctx, j, j.OwnerNode, 0, func(_ *keep.Store, j keep.Job, now time.Time, _ bool) (keep.Job, error) {
							return runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, now)
						}))
					}
					want := func(first, other int, spent bool, status keep.JobStatus) {
						t.Helper()
						if adds[no.kind] != first || adds[second.kind] != other || j.Adds != first+other || keep.Spent(j.Attempts, "r000", rankedHash(0)) != spent || j.Status != status {
							t.Fatalf("%v adds, want %d and %d; spent %t: %+v", adds, first, other, !spent, j)
						}
						if status == keep.JobParked && (j.WaitUntil.After(now) || j.RetryAt.After(now)) {
							t.Errorf("it waits: %+v", j)
						}
					}
					ended := keep.JobParked
					if picked {
						ended = keep.JobFailed
					}
					step()
					fp := must(s.Store.AccountIdentity(ctx, "account-0", svc.KeepCredentials()["account-0"]))
					out := must(s.Store.Exclusions(ctx, keep.Job{}, []string{fp}, []string{rankedHash(0)}, now))
					if others == "no other" {
						if want(1, 0, true, ended); len(out) != 0 {
							t.Errorf("left out: %+v", out)
						}
						return
					}
					want(1, 0, false, keep.JobParked)
					if x := out[keep.OpenContent{ContentKey: rankedHash(0), AccountFP: fp}]; x.Reason != no.why || !x.Until.Equal(now.Add(no.kept)) {
						t.Errorf("left out: %+v", out)
					}
					if step(); others == "another takes it" {
						want(1, 1, false, keep.JobDone)
						return
					}
					if want(1, 1, false, keep.JobParked); others == "another says no too" { // the next step sees that nobody is left
						step()
					}
					if adds[no.kind] != 1 || adds[second.kind] != 1 || j.Adds != 2 || picked != (j.Status == keep.JobFailed) || !picked && j.Outcome != keep.JobExhausted {
						t.Errorf("%v adds: %+v", adds, j)
					}
				})
			}
		}
	}
}

// Offcloud says before an add that it has the torrent not cached, Real-Debrid needs one
// to say so. In either order it is one add there, none at Offcloud, and the release is
// spent.
func TestNotCachedOnOffcloudToo(t *testing.T) {
	rd := noes()[3]
	for _, kinds := range [][]string{{config.DebridRealDebrid, config.DebridOffcloud}, {config.DebridOffcloud, config.DebridRealDebrid}} {
		t.Run(kinds[0]+" first", func(t *testing.T) {
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
			s.Download = func() bool { return false }
			now, adds := executionTime, map[string]int{}
			svc := accounts(t, s, &now, scriptedProvider(t, s, j, config.DebridRealDebrid, "", new(int)), func(r *http.Request) (int, string, bool) {
				adds[r.URL.Path]++
				if r.URL.Path == "/cache/info" {
					return 200, `[{"cached":false}]`, true
				}
				a, ok := rd.answers[r.URL.Path]
				return a.code, a.body, ok
			}, kinds...)
			s.Inventories, s.Add, s.Claim = svc.KeepInventories, svc.AcquireForKeep, svc.ReadKeepClaim
			for range 2 {
				if j, _ = turn(t, s, j); keep.Spent(j.Attempts, "r000", rankedHash(0)) {
					break
				}
			}
			if adds["/torrents/addMagnet"] != 1 || adds["/cloud"] != 0 || adds["/cache/info"] == 0 || !keep.Spent(j.Attempts, "r000", rankedHash(0)) || j.Adds != 1 {
				t.Errorf("%v: %+v", adds, j)
			}
		})
	}
}

// sentAdd is an add that left.
type sentAdd struct {
	account, release string
	at               time.Time
}

// goesOut has the household write down what is sent.
func (h *household) goesOut() *[]sentAdd {
	out, add := &[]sentAdd{}, h.s.Add
	h.s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		r, err := add(ctx, id, q)
		if r.Sent {
			*out = append(*out, sentAdd{id, q.Release.ID, h.now})
		}
		return r, err
	}
	return out
}

// followFor follows j for that long, by its own times.
func (h *household) followFor(j keep.Job, long time.Duration) keep.Job {
	h.Helper()
	last := h.now.Add(long)
	for j, _ = turn(h.T, *h.s, j); j.Status == keep.JobParked; j, _ = turn(h.T, *h.s, j) {
		next := goesAt(h.T, *h.s, j)
		if next.After(last) {
			break
		}
		if next.After(h.now) {
			h.now = next.Add(time.Second)
		}
	}
	return j
}

// Whether the others are asked before a send or need an add to find out, whether
// they come first or last: each is asked once in a job, however long that goes on. The same
// with an account that cannot be asked.
func TestAllSaidNo(t *testing.T) {
	sent, unsent := says(true, core.ErrNotCached), says(false, core.ErrNotCached)
	base, job := execution(t)
	for _, no := range []error{core.ErrNotCached, debrid.ErrAddRefused, debrid.ErrBlockedHash} {
		for _, tc := range []struct {
			name  string
			other func(h *household, id string)
		}{
			{"says no to an add", func(h *household, id string) { h.answer[id] = sent }},
			{"says no before one", func(h *household, id string) { h.answer[id] = unsent }},
			{"takes none any more", func(h *household, id string) { h.answer[id] = says(false, debrid.ErrKeepAddsOff) }},
			{"cannot be read", func(h *household, id string) { h.left = map[string]bool{id: true} }},
			{"finds it too large", func(h *household, id string) { h.answer[id] = says(true, debrid.ErrTooLarge) }},
		} {
			for _, first := range []bool{true, false} {
				t.Run(fmt.Sprintf("%v, the other %s, asked first %t", debrid.KeepNoOf(no), tc.name, !first), func(t *testing.T) {
					s := base
					s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(2), nil }
					names := []string{"one", "two"}
					if !first {
						slices.Reverse(names)
					}
					h := newHousehold(t, &s, names...)
					j := h.anew(job)
					out := h.goesOut()
					h.answer["one"] = says(true, no)
					tc.other(h, "two")
					j = h.followFor(j, 28*24*time.Hour)
					times := map[string][]time.Time{}
					for _, a := range *out {
						if a.account == "one" {
							times[a.release] = append(times[a.release], a.at)
						}
					}
					for _, id := range []string{"r000", "r001"} {
						if at := times[id]; len(at) != 1 {
							t.Errorf("%s sent at %v", id, at)
						}
					}
					if j.Adds != len(*out) || j.Status != keep.JobParked {
						t.Errorf("%+v", j)
					}
				})
			}
		}
	}
}

// After a "not cached" the owner allows downloads: the job goes on to the account that
// it has not asked, and does not ask the first again.
func TestNotCachedAndThenDownloads(t *testing.T) {
	for _, no := range []error{core.ErrNotCached, debrid.ErrAddRefused} {
		t.Run(fmt.Sprint(debrid.KeepNoOf(no)), func(t *testing.T) {
			s, j := execution(t)
			downloads := false
			s.Download = func() bool { return downloads }
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(1), nil }
			h := newHousehold(t, &s, "one", "two")
			h.answer["one"] = says(true, no)
			j, _ = turn(t, s, j)
			downloads, h.answer["one"] = true, nil
			j, _ = turn(t, s, j)
			h.took(j, "two")
			if j.Adds != 2 {
				t.Errorf("%+v", j)
			}
		})
	}
}

// The most that one title sends in a day: ten adds in all, with ten releases and more and
// four accounts, none of which has any of them cached. The next release has its turn after
// each account said no to the one before.
func TestAddsOfOneTitleInADay(t *testing.T) {
	names := []string{"one", "two", "three", "four"}
	for _, tc := range []struct {
		name  string
		setup func(*household)
		want  map[string]int
	}{
		{"all need an add to find out", func(*household) {}, map[string]int{"one": 3, "two": 3, "three": 2, "four": 2}},
		{"the last is asked before", func(h *household) { h.answer["four"] = says(false, core.ErrNotCached) }, map[string]int{"one": 4, "two": 3, "three": 3}},
		{"the first is asked before", func(h *household) { h.answer["one"] = says(false, core.ErrNotCached) }, map[string]int{"two": 4, "three": 3, "four": 3}},
		{"the last cannot be read", func(h *household) { h.left = map[string]bool{"four": true} }, map[string]int{"one": 4, "two": 3, "three": 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) { return rankedRows(14), nil }
			h := newHousehold(t, &s, names...)
			out := h.goesOut()
			for _, id := range names {
				h.answer[id] = says(true, core.ErrNotCached)
			}
			tc.setup(h)
			s.Usenet = nil
			j = h.followFor(j, 24*time.Hour)
			got, last := map[string]int{}, map[string]time.Time{}
			for _, a := range *out {
				got[a.account]++
				if at, ok := last[a.account+a.release]; ok && a.at.Sub(at) < keep.HeldFor {
					t.Errorf("%s twice within %s", a.release, a.at.Sub(at))
				}
				last[a.account+a.release] = a.at
			}
			if !maps.Equal(got, tc.want) || j.Adds != keep.FirstTries || j.Status != keep.JobFailed {
				t.Errorf("%v: %+v", got, j)
			}
		})
	}
}

// A season's torrent that one account does not take goes to the next with the next
// job. If none takes it, the season rests with it until one may be asked again.
func TestSeasonGoesOnAfterANo(t *testing.T) {
	for _, no := range []error{core.ErrNotCached, debrid.ErrAddRefused, debrid.ErrBlockedHash} {
		for name, other := range map[string]func() (bool, error){"takes it": nil, "says no to an add": says(true, no), "says no before one": says(false, core.ErrNotCached)} {
			t.Run(fmt.Sprintf("%v, the other %s", debrid.KeepNoOf(no), name), func(t *testing.T) {
				w := newSeasonShow(t, 6, 6)
				w.Download = func() bool { return false }
				h := newHousehold(t, &w.Sources, "one", "two")
				h.answer["one"], h.answer["two"] = says(true, no), other
				j := follow(t, w.Sources, w.give(4, rankedHash(3)))
				if end, until := j.SeasonEnd(); end != keep.EndAccount || !until.Equal(h.now) || !slices.Equal(h.sent, []string{"one"}) {
					t.Fatalf("about %q until %s, sent %v, %+v", end, until, h.sent, j)
				}
				j = follow(t, w.Sources, w.give(5, rankedHash(3)))
				if !slices.Equal(h.asked, []string{"one", "two"}) {
					t.Fatalf("asked %v, %+v", h.asked, j)
				}
				if name == "says no to an add" { // the job after it sees that nobody is left
					if end, until := j.SeasonEnd(); end != keep.EndAccount || !until.Equal(h.now) {
						t.Errorf("about %q until %s", end, until)
					}
					j = follow(t, w.Sources, w.give(6, rankedHash(3)))
				}
				end, until := j.SeasonEnd()
				switch {
				case other == nil:
					h.took(j, "two")
				case end != keep.EndAccount || !until.After(h.now):
					t.Errorf("about %q until %s, %+v", end, until, j)
				}
			})
		}
	}
}

// After the first account's no the second has the torrent on its way, and finds it too
// large in a later reading. That add was counted when it was sent, and is once.
func TestTooLargeAfterANo(t *testing.T) {
	for _, no := range []bool{true, false} {
		s, j := execution(t)
		h := newHousehold(t, &s, "one", "two")
		if h.answer["one"] = says(true, debrid.ErrAddRefused); !no {
			h.answer["one"] = says(false, core.ErrNotCached)
		}
		j = follow(t, s, j)
		tries := 1
		if no {
			tries = 2 // the first was sent it as well
		}
		if h.took(j, "two"); j.Adds != tries {
			t.Fatalf("%+v", j)
		}
		d := must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))[0]
		h.now = h.now.Add(keep.DispatchReadAfter + time.Hour)
		in := keep.Settlement{DispatchID: d.ID, No: keep.NoTooLarge, Reading: keep.Reading{State: keep.ReadLookup, At: h.now, Item: keep.ItemFailed, ItemID: d.ItemID}}
		must(s.Store.SettleDispatch(t.Context(), keep.Settler{Node: "leader"}, in, runner.Continuation(runner.Result{})))
		if j = must(s.Store.Job(t.Context(), j.ID)); j.Adds != tries || len(must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))) != 0 {
			t.Errorf("a no before %t: %+v", no, j)
		}
	}
}
