package match

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
)

// serving is an account without items: what its service says of each torrent, by the number
// of its release (rankedHash), and which files it has.
type serving struct {
	yes, no []int // it says nothing of others
	err     error
	files   func(hash string) ([]debrid.KeepFile, error)
	asked   [][]string
	said    map[string]bool // of all that it was asked, with an answer or not
	past    *debrid.KeepPast
}

func (v *serving) account(t *testing.T, id string) debrid.KeepInventory {
	if v.past == nil {
		v.past = &debrid.KeepPast{}
	}
	a := debrid.KeepInventory{ProviderID: id, Kind: "premiumize", Fingerprint: id + " user", CredentialFP: id + " cred", Past: v.past}
	a.Cached = func(ctx context.Context, hashes []string) (map[string]bool, error) {
		out := map[string]bool{}
		for i := range 5 {
			if hash := rankedHash(i); slices.Contains(hashes, hash) && (slices.Contains(v.yes, i) || slices.Contains(v.no, i)) {
				out[hash] = slices.Contains(v.yes, i)
			}
		}
		if v.said[hashes[0]] {
			return out, v.err
		}
		if err := debrid.SpendKeepRequest(ctx); err != nil {
			return nil, err
		}
		if v.said == nil {
			v.said = map[string]bool{}
		}
		for _, hash := range hashes {
			v.said[hash] = true
		}
		v.asked = append(v.asked, hashes)
		return out, v.err
	}
	a.Files = func(_ context.Context, hash, item string) ([]debrid.KeepFile, error) {
		if item != core.ServedItem(hash) {
			t.Errorf("files of %q", item)
		}
		if v.files != nil {
			return v.files(hash)
		}
		return []debrid.KeepFile{file(member)}, nil
	}
	a.State = func(_ context.Context, hash, _ string) debrid.KeepLookup {
		t.Errorf("a second question for %s", hash) // the first was answered in this step
		return debrid.KeepLookup{}
	}
	a.Refresh = func(context.Context) debrid.KeepInventory { return a }
	return a
}

func (v *serving) only(t *testing.T, s *Sources) {
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{v.account(t, "served")}
	}
	s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
		t.Error("an add")
		return debrid.KeepReceipt{}, debrid.ErrKeepAddsOff
	}
}

// What a search finds is taken in its order as far as the service has it, with one question
// for all of it. What it does not have is not noted, and what it does not say is asked again.
func TestSearchAtAServiceWithoutItems(t *testing.T) {
	badFile := func(bad string, err error) func(string) ([]debrid.KeepFile, error) {
		return func(hash string) ([]debrid.KeepFile, error) {
			if hash != bad {
				return []debrid.KeepFile{file(member)}, nil
			}
			if err != nil {
				return nil, err
			}
			return []debrid.KeepFile{file("Signal.S01E07.mkv")}, nil
		}
	}
	for _, tc := range []struct {
		name string
		v    serving
		want string // status, outcome and the release that the title has
	}{
		{"all of it", serving{yes: []int{0, 1, 2}}, "done  r000"},
		{"not the best", serving{yes: []int{1, 2}, no: []int{0}}, "done  r001"},
		{"the best has another file", serving{yes: []int{0, 1, 2}, files: badFile(rankedHash(0), nil)}, "done  r001"},
		{"the best is gone by then", serving{yes: []int{0, 1}, no: []int{2}, files: badFile(rankedHash(0), debrid.ErrGone)}, "done  r001"},
		{"it says nothing of the best", serving{yes: []int{1}, no: []int{2}}, "done  r001"},
		{"nothing of it", serving{no: []int{0, 1, 2}}, "waiting no-release "},
		{"it says nothing", serving{}, "waiting waiting "},
		{"it fails", serving{err: debrid.ErrTransport}, "waiting waiting "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			tc.v.only(t, &s)
			j = finish(t, s, j, s.NewPass().Run(t.Context(), j))
			got := string(j.Status) + " " + string(j.Outcome) + " "
			if b := must(s.Store.Bindings(t.Context(), j.KeepID)); len(b) > 0 {
				got += b[0].ReleaseID
			}
			spent := slices.ContainsFunc(j.Attempts, func(a keep.Attempt) bool {
				return a.Outcome != "not-held" && a.Outcome != "matched"
			})
			if got != tc.want || spent {
				t.Errorf("%q, want %q; %+v", got, tc.want, j.Attempts)
			}
			if len(tc.v.asked) != 1 || len(tc.v.asked[0]) != 3 {
				t.Errorf("asked %v", tc.v.asked)
			}
			if j.Status != keep.JobDone {
				return
			}
			h := must(s.Store.Bindings(t.Context(), j.KeepID))[0].HoldID
			if r := must(s.Store.AllRoutes(t.Context(), h)); len(r) != 1 || r[0].Origin != keep.OriginServed || !core.IsServedItem(r[0].ItemID) || r[0].Status != keep.RoutePresent {
				t.Errorf("%+v", r)
			}
		})
	}
}

// A title whose best release was refused, and of which the service has no other cached, waits as
// one without a release. It is not out of tries: nothing was tried.
func TestOneRefusedAndTheOthersNotCached(t *testing.T) {
	s, j := execution(t)
	v := serving{no: []int{0, 1, 2}}
	v.only(t, &s)
	j.Attempts = []keep.Attempt{{ReleaseID: "r000", Outcome: "refused", Content: rankedHash(0)}}
	j = must(s.Store.UpdateJob(t.Context(), j))
	j = finish(t, s, j, s.NewPass().Run(t.Context(), j))
	if string(j.Status) != "waiting" || j.Outcome != "no-release" || len(v.asked) != 1 || slices.Contains(v.asked[0][:1], rankedHash(0)) {
		t.Errorf("%s %s after %v", j.Status, j.Outcome, v.asked)
	}
}

// What a look at a torrent's files went by can be corrected while the job goes on, and another
// service can name its files otherwise. Then it is looked at again, and else it is not.
func TestLookAgainAtAServiceWithoutItems(t *testing.T) {
	loose, twice, numbered := []debrid.KeepFile{file("Signal.E02.mkv")}, []debrid.KeepFile{file("A/" + member), file("B/" + member)}, []debrid.KeepFile{file("Signal - 14.mkv")}
	for _, tc := range []struct {
		name    string
		files   []debrid.KeepFile
		of      string // the release's name at first
		correct func(rel *core.Release, title *core.Title, v *serving)
		want    keep.JobStatus
	}{
		{"nothing is", loose, "Signal.S01-S02.1080p", func(*core.Release, *core.Title, *serving) {}, keep.JobParked},
		{"its name", loose, "Signal.S01-S02.1080p", func(rel *core.Release, _ *core.Title, _ *serving) { rel.Name = pack.Name }, keep.JobDone},
		{"its file", twice, pack.Name, func(rel *core.Release, _ *core.Title, _ *serving) {
			rel.Target = &core.ReleaseTarget{Season: 1, Episode: 2, PackID: "parent", ExactFile: "A/" + member}
		}, keep.JobDone},
		{"the title's number", numbered, pack.Name, func(_ *core.Release, title *core.Title, _ *serving) { title.AbsoluteEpisode = 14 }, keep.JobDone},
		{"another service", loose, "Signal.S01-S02.1080p", func(_ *core.Release, _ *core.Title, v *serving) {
			*v = serving{yes: []int{0}, files: func(string) ([]debrid.KeepFile, error) { return []debrid.KeepFile{file("S01/Signal.E02.mkv")}, nil }}
		}, keep.JobDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			// The second one keeps the search from its end: it cannot be read now.
			rows, title, read := rankedRows(2), episode, 0
			rows[0].Name, rows[0].Target = tc.of, nil
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &title, nil }
			s.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
				return slices.Clone(rows), nil
			}
			v := &serving{yes: []int{0, 1}, files: func(hash string) ([]debrid.KeepFile, error) {
				if hash == rankedHash(1) {
					return nil, debrid.ErrKeepRequestsSpent
				}
				read++
				return tc.files, nil
			}}
			v.only(t, &s)
			j = finish(t, s, j, s.NewPass().Run(t.Context(), j))
			if j.Status != keep.JobParked || read != 1 {
				t.Fatalf("read %d times: %+v", read, j)
			}
			tc.correct(&rows[0], &title, v)
			j = leaseJob(t, s, j)
			j = finish(t, s, j, s.NewPass().Run(t.Context(), j))
			if j.Status != tc.want || tc.want != keep.JobDone && read != 1 {
				t.Errorf("read %d times: %+v", read, j)
			}
			if slices.ContainsFunc(j.Attempts, func(a keep.Attempt) bool { return a.Outcome == keep.AttemptNoFile }) {
				t.Errorf("noted at the job: %+v", j.Attempts)
			}
		})
	}
}

// A copy that is there ends the search, whatever was said before it: a better release that the
// service has for one version is not given up for the lesser one that another version has.
func TestBetterVersionAtAServiceWithoutItems(t *testing.T) {
	w := newVersions(t, keep.AutoSlot, "b")
	w.lists = map[string][]ranked{profileOf(keep.AutoSlot): {{2, 1}}, profileOf("b"): {{1, 2}, {2, 1}}}
	inv, v := w.Inventories, &serving{yes: []int{1}, no: []int{2}}
	w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		return append([]debrid.KeepInventory{v.account(t, "cached")}, inv(ctx)...)
	}
	w.work()
	w.is("2, 1", 1, 1)
}

// What a service without items has for one version is had by the others too: in the same round,
// and also by one that waits for days or is out of tries. The service is asked once whether it has
// the release cached, nobody searches again, and it costs nobody a try.
func TestVersionsAtAServiceWithoutItems(t *testing.T) {
	first, uhd := profileOf(keep.AutoSlot), profileOf("uhd")
	for _, tc := range []struct{ name, set string }{
		{"in one round", ""},
		{"it waits for its next search", `status='waiting',outcome='no-release'`},
		{"it has no tries left", `status='failed',outcome='exhausted',adds=10,due_at=NULL`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, v, on := newVersions(t, keep.AutoSlot, "uhd"), &serving{yes: []int{1}, no: []int{0, 2}}, []debrid.KeepInventory{}
			w.Inventories = func(context.Context) []debrid.KeepInventory { return on }
			on = append(on, v.account(t, "served"))
			both := []ranked{{2, 2}, {1, 1}}
			w.lists = map[string][]ranked{first: both, uhd: both}
			j := w.job("uhd")
			if tc.set == "" {
				w.work()
			} else {
				w.lists[uhd] = nil
				w.runs(w.job(keep.AutoSlot))
				w.lists[uhd] = both
				at := w.now.Add(5 * day).UnixMilli()
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET wait_until=?,due_at=? WHERE id=?`, at, at, j.ID))
				must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, j.ID))
				j = w.job("uhd")
				w.looks()
			}
			items := 0 // of an account
			check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_routes WHERE origin<>'served'`).Scan(&items))
			if items != 0 || w.has() != "1, 1" || w.searches != 1 || len(w.added) != 0 || len(v.asked) != 1 || w.job("uhd").Adds != j.Adds {
				t.Errorf("they have %s after %d searches, %d questions and the adds %v: %+v", w.has(), w.searches, len(v.asked), w.added, w.job("uhd"))
			}
		})
	}
}

// Whether the version may have the torrent is asked where it is bound, by the settings of that
// moment, as of any copy that is there.
func TestMayTakeAtAServiceWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name string
		no   func(s *Sources)
	}{
		{"Keep is off by then", func(s *Sources) { s.On = func() bool { return false } }},
		{"the version takes no torrents by then", func(s *Sources) {
			s.MayCome = func(core.RatingKey, core.KeepAsker, core.Release) bool { return false }
		}},
		{"it was blocked since", func(s *Sources) { s.Bars = func(core.RatingKey, core.Release) bool { return true } }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			v := serving{yes: []int{0, 1, 2}}
			v.only(t, &s)
			v.files = func(string) ([]debrid.KeepFile, error) { return []debrid.KeepFile{file(member)}, nil }
			tc.no(&s)
			r := s.NewPass().Run(t.Context(), j)
			if r.Publish == nil {
				return // it was not even offered
			}
			if err := r.Publish(t.Context(), s.Store, j); err == nil {
				t.Error("it is bound")
			}
			r.Release()
		})
	}
}

// Of two services without items the second one gives what the first says it has and then gives
// no files of.
func TestTwoServicesWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first error
		no    []int
	}{
		{"the first has only a lesser one", nil, []int{0}},
		{"the first has no files of it", debrid.ErrFilesIncomplete, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			first := &serving{yes: []int{1}, no: tc.no}
			if tc.first != nil {
				first.yes = []int{0, 1}
				read := 0
				first.files = func(string) ([]debrid.KeepFile, error) {
					if read++; read > 1 {
						t.Error("the first is asked in place of the second")
					}
					return nil, tc.first
				}
			}
			second := &serving{yes: []int{0, 1}}
			first.only(t, &s)
			s.Inventories = func(context.Context) []debrid.KeepInventory {
				return []debrid.KeepInventory{first.account(t, "first"), second.account(t, "second")}
			}
			j = finish(t, s, j, s.NewPass().Run(t.Context(), j))
			b := must(s.Store.Bindings(t.Context(), j.KeepID))
			if len(b) != 1 || b[0].ReleaseID != "r000" {
				t.Fatalf("%+v, %+v", b, j)
			}
			if r := must(s.Store.AllRoutes(t.Context(), b[0].HoldID)); len(r) != 1 || r[0].ProviderID != "second" {
				t.Errorf("%+v", r)
			}
		})
	}
}

// A person's choice stays one. If the service does not have it, it ends, and nothing else is
// taken in its place.
func TestPickAtAServiceWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    serving
		want string
	}{
		{"it has it", serving{yes: []int{0, 1, 2}}, "done r001 pick"},
		{"it has another", serving{yes: []int{0, 2}, no: []int{1}}, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := execution(t)
			tc.v.only(t, &s)
			j.Reason, j.ResumeRelease = keep.ReasonPicked, pickOf(rankedRows(3)[1]).encode()
			j = must(s.Store.UpdateJob(t.Context(), j))
			j = finish(t, s, j, s.NewPass().Run(t.Context(), j))
			got := string(j.Status)
			if b := must(s.Store.Bindings(t.Context(), j.KeepID)); len(b) > 0 && b[0].HoldID != 0 {
				got += " " + b[0].ReleaseID + " " + string(b[0].BoundBy)
			}
			if got != tc.want {
				t.Errorf("%q, want %q: %+v", got, tc.want, j)
			}
		})
	}
}

// The job that a season gives its episode takes the season's torrent if the service has it, and
// ends if not, so that the season goes on.
func TestSeasonAtAServiceWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    serving
		want keep.JobStatus
	}{
		{"it has it", serving{yes: []int{3}}, keep.JobDone},
		{"it does not", serving{no: []int{3}}, keep.JobFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newSeasonShow(t, 3, 3)
			v := &tc.v
			v.files = func(string) ([]debrid.KeepFile, error) { return []debrid.KeepFile{file(member)}, nil }
			v.only(t, &w.Sources)
			j := leaseJob(t, w.Sources, w.give(2, rankedHash(3)))
			j = finish(t, w.Sources, j, w.NewPass().Run(t.Context(), j))
			end, until := j.SeasonEnd()
			if j.Status != tc.want {
				t.Errorf("%+v", j)
			}
			t.Log(end, until)
		})
	}
}

// A better copy that the service has takes the place of the one on the account before it, with
// no add. What it does not have goes to the account, or changes nothing.
func TestUpgradeAtAServiceWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fed    bool // a feed brought it, and nobody pressed for a better copy
		cached bool
		adds   int
		want   string
	}{
		{"it has it", false, true, 0, "better served"},
		{"it does not", false, false, 1, "better added"},
		{"it has what a feed brought", true, true, 0, "better served"},
		{"it does not have that", true, false, 1, "better added"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			better := upTorrent(1, 1080)
			better.ID = "better"
			w := newUpWorld(t, better)
			v := &serving{no: []int{0, 1, 2, 3, 4}, files: func(string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{{Path: member, Size: w.size, Selected: true}}, nil
			}}
			a := v.account(t, "served")
			a.Cached = func(_ context.Context, hashes []string) (map[string]bool, error) {
				out := map[string]bool{}
				for _, hash := range hashes {
					out[hash] = tc.cached && hash == better.InfoHash
				}
				return out, nil
			}
			w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a, w.account} }
			var j keep.Job
			if tc.fed {
				j = w.offer(better)
			} else {
				j = w.press()
			}
			j = w.run(j)
			b := w.binding()
			if b.HoldID == 0 {
				t.Fatalf("no copy: %+v", j)
			}
			if got := b.ReleaseID + " " + string(must(w.Store.AllRoutes(t.Context(), b.HoldID))[0].Origin); j.Status != keep.JobDone || got != tc.want || len(w.adds) != tc.adds || j.Adds != tc.adds {
				t.Errorf("%q after %d adds, want %q after %d: %+v", got, len(w.adds), tc.want, tc.adds, j)
			}
		})
	}
}

// An upgrade that holds out no more goes on past a release that it could not ask for. Then its
// next step goes on where the requests of this one ended all the same, and comes to the last.
func TestUpgradeComesToTheLastRelease(t *testing.T) {
	const most = 9 // file lists in a step
	var rows []core.Release
	for i := range maxBetter {
		rows = append(rows, upTorrent(i+1, 1080))
	}
	last := rows[len(rows)-1]
	w, read := newUpWorld(t, rows...), 0
	v := &serving{files: func(hash string) ([]debrid.KeepFile, error) {
		if read++; read > most {
			return nil, debrid.ErrKeepRequestsSpent
		}
		if hash != last.InfoHash {
			return []debrid.KeepFile{{Path: "readme.txt", Size: 100}}, nil
		}
		return []debrid.KeepFile{{Path: member, Size: w.size, Selected: true}}, nil
	}}
	a := v.account(t, "served")
	a.Cached = func(_ context.Context, hashes []string) (map[string]bool, error) {
		out := map[string]bool{}
		for _, hash := range hashes {
			out[hash] = true
		}
		return out, nil
	}
	w.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a, w.account} }
	w.account.NoAdds = true
	w.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepAddsOff
	}
	j := w.press()
	w.clock = j.HoldsUntil().Add(time.Minute)
	for range 6 {
		if read, j = 0, w.run(j); j.Status == keep.JobDone {
			break
		}
		w.clock = w.clock.Add(10 * time.Minute)
	}
	if b := w.binding(); j.Status != keep.JobDone || b.ReleaseID != last.ID {
		t.Errorf("%s after the adds %v: %+v", b.ReleaseID, w.adds, j)
	}
}

// Beside an account that is full or paused, a lesser release that the service has goes the way
// that it goes to a second account which takes adds and says no to the best one.
func TestServiceWithoutItemsIsAsAnyOther(t *testing.T) {
	rows := []core.Release{}
	for i := range 2 {
		rows = append(rows, core.Release{ID: fmt.Sprint("film", i), IndexerID: "idx", Name: "Film.1999.1080p", Size: 2_000_000_000, Protocol: core.ProtocolTorrent, InfoHash: rankedHash(i)})
	}
	for _, tc := range []struct {
		name string
		one  func(w *waiters)
		want string
	}{
		{"it takes the best", func(*waiters) {}, "film0 at one"},
		{"it is full", func(w *waiters) { w.known("one", w.now.Add(fullFor)) }, "film1 at two"},
		{"it is paused for long", func(w *waiters) {
			w.answer["one"] = says(false, until(w.now.Add(5*time.Hour), core.ErrDownloadPaused))
		}, ""}, // before an add was sent the title waits for the best one
		{"it cannot be read", func(w *waiters) { w.left = map[string]bool{"one": true} }, "film1 at two"},
		{"it refuses the best", func(w *waiters) { w.answer["one"] = says(false, core.ErrReleaseRejected) }, "film1 at two"},
	} {
		for _, way := range []string{"added", "served"} {
			t.Run(tc.name+", "+way, func(t *testing.T) {
				w := newWaiters(t, 1, "one", "two")
				w.Search = func(context.Context, *core.Title, core.KeepAsker) ([]core.Release, error) {
					return slices.Clone(rows), nil
				}
				tc.one(w)
				got := ""
				add := w.Add
				w.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					if id == "two" && q.Release.InfoHash == rankedHash(0) {
						return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, core.ErrNotCached
					}
					r, err := add(ctx, id, q)
					if r.Sent && err == nil {
						got = q.Release.ID + " at " + id
					}
					return r, err
				}
				if way == "served" {
					v := serving{no: []int{0}, yes: []int{1}, files: func(string) ([]debrid.KeepFile, error) {
						return []debrid.KeepFile{{Path: "Film.1999.1080p.mkv", Size: 2_000_000_000, Selected: true}}, nil
					}}
					all := w.Inventories
					w.Inventories = func(ctx context.Context) []debrid.KeepInventory {
						return []debrid.KeepInventory{all(ctx)[0], v.account(t, "two")}
					}
				}
				w.turns()
				j := must(w.Store.Job(t.Context(), w.jobs[0]))
				if j.Status == keep.JobDone { // these turns do not bind
					got = j.Attempts[len(j.Attempts)-1].ReleaseID + " at two"
				}
				if got != tc.want {
					t.Errorf("%q, want %q: %+v", got, tc.want, j)
				}
			})
		}
	}
}
