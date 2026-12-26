package match

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

// several gives the household a second version.
func (w *arrWorld) several() {
	w.service.FurtherVersion = func(id string) (keep.Version, bool) { return keep.Version{ID: id, Profile: "4K"}, id == "v_1" }
	w.turn.Version = w.service.FurtherVersion
	w.service.KnownProfile = func(string) bool { return true }
}

// into has the titles of a server read for a version, and brings them in.
func (w *arrWorld) into(source, version string, c keep.ImportConfirm, items ...keep.ImportItem) (sum keep.ImportSummary) {
	w.Helper()
	check(w.T, w.service.BeginImport(w.Context(), arrOwner, source, version, items))
	w.next()
	sum = must(w.service.Import(w.Context(), arrOwner, source, keep.ImportConfirm{}))
	w.confirm(source, c)
	if n := w.left(source); n != 0 {
		w.Errorf("%d of %s are left", n, source)
	}
	return sum
}

// kept is all that is kept: each title with its versions, their profiles and what they have, a
// copy, a job or nothing. A copy with "!" is a pick: nothing replaces it by itself.
func (w *arrWorld) kept() string {
	w.Helper()
	var out []string
	title := core.RatingKey(0)
	rows := must(dbOf(w.Store).QueryContext(w.Context(), `SELECT q.title_key,q.scope,q.versions_set,k.slot,k.profile,COALESCE((SELECT h.content_key FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE b.keep_id=k.id),''),COALESCE((SELECT b.bound_by FROM keep_bindings b WHERE b.keep_id=k.id AND b.hold_id IS NOT NULL),''),
 (SELECT COUNT(*) FROM keep_jobs j WHERE j.keep_id=k.id AND j.status IN ('queued','running','waiting')) FROM keep_titles q JOIN keep_titles k ON k.id=q.id OR k.version_of=q.id
 WHERE q.version_of IS NULL AND k.has_version=1 AND EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=q.id) ORDER BY q.title_key,CASE WHEN k.slot='auto' THEN 0 ELSE 1 END,k.slot`))
	defer rows.Close()
	for rows.Next() {
		var key core.RatingKey
		var scope, slot, profile, copied, by string
		var chosen, jobs int
		check(w.T, rows.Scan(&key, &scope, &chosen, &slot, &profile, &copied, &by, &jobs))
		name := "film"
		switch key.Kind() {
		case core.KindShow:
			name = "show"
		case core.KindEpisode:
			s, e := key.Season(), key.Episode()
			name = fmt.Sprintf("%dx%d", s, e)
		}
		if key != title {
			title, out = key, append(out, name)
			if chosen != 0 {
				out[len(out)-1] += " chosen"
			}
		}
		has := " -"
		if copied != "" {
			has = " " + copied[:1]
			if by == string(keep.BoundByPick) {
				has += "!"
			}
		}
		if jobs > 0 {
			has += "?"
		}
		out[len(out)-1] += ", " + slot + " " + profile + has
	}
	check(w.T, rows.Err())
	return strings.Join(out, "\n")
}

// wanted is what a show wants, and which single episodes are off. (One that was off for the
// first server and is on for the second has a word of its own for that; it is on either way.)
func (w *arrWorld) wanted() (policy string, choices []string) {
	w.Helper()
	k := must(w.Store.Find(w.Context(), arrShow, keep.ScopeShow, keep.AutoSlot))
	rows := must(dbOf(w.Store).QueryContext(w.Context(), `SELECT episode,choice FROM keep_show_choices WHERE show_id=? AND choice='off' ORDER BY episode`, k.ID))
	defer rows.Close()
	for rows.Next() {
		var who, choice string
		check(w.T, rows.Scan(&who, &choice))
		choices = append(choices, who+" "+choice)
	}
	return string(k.Monitor), choices
}

// Two servers with a film each have it in the version that they were read for, whichever is
// first, with its own copy or a search of its own.
func TestImportFilmFromTwoServers(t *testing.T) {
	a, b := hashOf("a"), hashOf("b")
	for _, tc := range []struct {
		name       string
		one, other bool // their copies are on the account
		wants      bool // the second server wants the film
		want       string
	}{
		{"both are there", true, true, true, "film chosen, auto HD a, v_1 4K b"},
		{"both are there, one is not monitored", true, true, false, "film chosen, auto HD a, v_1 4K b!"},
		{"the second is missing", true, false, true, "film chosen, auto HD a, v_1 4K -?"},
		{"the second is missing and not monitored", true, false, false, "film chosen, auto HD a"},
		{"both are missing", false, false, true, "film chosen, auto HD -?, v_1 4K -?"},
	} {
		for _, turned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", tc.name, turned), func(t *testing.T) {
				w := newArrWorld(t)
				w.several()
				w.came[3], w.came[5] = keep.ImportCopy{Hash: a}, keep.ImportCopy{Hash: b}
				if tc.one {
					w.has(a, "x", sized("a.mkv", 9))
				}
				if tc.other {
					w.has(b, "y", sized("b.mkv", 20))
				}
				servers := []func(){
					func() {
						w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}))
					},
					func() {
						w.into("uhd", "v_1", keep.ImportConfirm{Profiles: map[int]string{4: "Theirs"}}, arrFilm(9, 70, tc.wants, keep.ImportCopy{File: 5, Size: 20}))
					},
				}
				if turned {
					slices.Reverse(servers)
				}
				for _, read := range servers {
					read()
				}
				if got := w.kept(); got != tc.want {
					t.Errorf("%s, want %s", got, tc.want)
				}
				// Again there is nothing to do.
				if sum := w.into("uhd", "v_1", keep.ImportConfirm{}, arrFilm(9, 70, false, keep.ImportCopy{File: 5, Size: 20})); tc.wants && sum.Kept != 1 {
					t.Errorf("again: %+v", sum)
				}
				if got := w.kept(); got != tc.want {
					t.Errorf("again %s, want %s", got, tc.want)
				}
			})
		}
	}
}

// A film whose first version was switched off has its copy again, and no search.
func TestImportBringsAFormerCopyBack(t *testing.T) {
	w := newArrWorld(t)
	w.several()
	w.came[3] = keep.ImportCopy{Hash: hashOf("a")}
	w.has(hashOf("a"), "x", sized("a.mkv", 9))
	item := arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9})
	w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, item)
	check(t, w.service.SetVersions(t.Context(), arrOwner, film, []keep.Version{{ID: "v_1", Profile: "4K"}}, nil))
	if got := w.kept(); got != "film chosen, v_1 4K -?" {
		t.Fatal(got)
	}
	w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, item)
	if got := w.kept(); got != "film chosen, auto HD a, v_1 4K -?" {
		t.Error(got)
	}
}

// Not if a strict pin has the title take another release by now: an import that has nothing else
// for the version leaves it to a search.
func TestImportLeavesAFormerCopyToItsPin(t *testing.T) {
	a := hashOf("a")
	for _, barred := range []bool{false, true} {
		w := newArrWorld(t)
		w.Bars = func(_ core.RatingKey, r core.Release) bool { return w.barred[r.InfoHash] }
		w.Store.SetRepairs(keep.RepairEnv{Bars: w.Bars})
		w.term()
		w.several()
		w.came[3] = keep.ImportCopy{Hash: a}
		w.has(a, "x", sized("a.mkv", 9))
		item := arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9})
		w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, item)
		check(t, w.service.SetVersions(t.Context(), arrOwner, film, []keep.Version{{ID: "v_1", Profile: "4K"}}, nil))
		w.barred[a] = barred
		w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, item)
		want := "film chosen, auto HD a, v_1 4K -?"
		if barred {
			want = "film chosen, auto HD -?, v_1 4K -?"
		}
		if got := w.kept(); got != want {
			t.Errorf("barred %t: %s, want %s", barred, got, want)
		}
	}
}

// Without a version an import does what it did: what is kept in any stays, and nobody chose
// the versions of what comes.
func TestImportWithoutAVersion(t *testing.T) {
	w := newArrWorld(t)
	w.several()
	w.into("uhd", "v_1", keep.ImportConfirm{}, arrFilm(7, 70, true))
	if sum := w.into("hd", "", keep.ImportConfirm{}, arrFilm(7, 70, true), arrFilm(8, 71, true)); sum.Kept != 1 || sum.Films != 1 {
		t.Errorf("%+v", sum)
	}
	if got := w.kept(); got != "film chosen, v_1 4K -?\nfilm, auto HD -?" {
		t.Error(got)
	}
}

// one is season one there, its files from number file on, none with 0.
func one(wanted bool, file int) (out []keep.ImportEpisode) {
	for e := 1; e <= 3; e++ {
		n := 0
		if file > 0 {
			n = file + e
		}
		out = append(out, arrEpisode(1, e, wanted, n))
	}
	return out
}

// Two servers have a show, in either order: what one of them wants is on, in both versions,
// and what one of them has unmonitored keeps its copy. A server that brings only a part of
// what the show is kept with by then leaves it alone. So there the order counts: one that has
// more comes to a show that is kept with less, and widens it.
func TestImportShowFromTwoServers(t *testing.T) {
	const alone = "show chosen, auto HD -\n1x1, auto HD a\n1x2, auto HD a\n1x3, auto HD a"
	first, both := keep.Policy{Seasons: []int{1}}, keep.Policy{Seasons: []int{1, 2}}
	two := func(wanted bool) []keep.ImportEpisode {
		return []keep.ImportEpisode{arrEpisode(2, 1, wanted, 0), arrEpisode(2, 2, false, 0), arrEpisode(2, 3, wanted, 0)}
	}
	type server struct {
		wanted   bool
		policy   keep.Policy
		episodes []keep.ImportEpisode
	}
	hd := server{true, first, one(true, 10)}
	for _, tc := range []struct {
		name          string
		hd, uhd       server
		confirm       keep.ImportConfirm // of the second
		want, reverse string             // reverse: where the order counts
		off           string             // what neither wants of a season that one of them does
	}{
		{"whole", hd, server{true, first, one(true, 20)}, keep.ImportConfirm{},
			"show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K b\n1x2, auto HD a, v_1 4K b\n1x3, auto HD a, v_1 4K b", "", ""},
		{"one episode is not monitored", hd, server{true, first, append(one(true, 20)[:2], arrEpisode(1, 3, false, 23))}, keep.ImportConfirm{},
			"show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K b\n1x2, auto HD a, v_1 4K b\n1x3, auto HD a, v_1 4K b!", "", ""},
		{"a part", server{true, both, append(one(true, 10), two(true)...)}, server{true, first, append(one(true, 20), two(false)...)}, keep.ImportConfirm{},
			alone + "\n2x1, auto HD -\n2x3, auto HD -",
			"show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K b\n1x2, auto HD a, v_1 4K b\n1x3, auto HD a, v_1 4K b\n2x1, auto HD -, v_1 4K -\n2x3, auto HD -, v_1 4K -", "2x2"},
		{"a part, kept whole", server{true, both, append(one(true, 10), two(true)...)}, server{true, first, append(one(true, 20), two(false)...)}, keep.ImportConfirm{Whole: true},
			"show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K b\n1x2, auto HD a, v_1 4K b\n1x3, auto HD a, v_1 4K b\n2x1, auto HD -, v_1 4K -\n2x3, auto HD -, v_1 4K -", "", "2x2"},
		{"not monitored, all found", hd, server{false, keep.Policy{All: true}, one(false, 20)}, keep.ImportConfirm{},
			"show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K b!\n1x2, auto HD a, v_1 4K b!\n1x3, auto HD a, v_1 4K b!", "", ""},
		{"not monitored, one found", hd, server{false, keep.Policy{All: true}, append(one(false, 20)[:1], one(false, 30)[1:]...)}, keep.ImportConfirm{},
			alone, "show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K b!\n1x2, auto HD a, v_1 4K -\n1x3, auto HD a, v_1 4K -", ""},
		{"not monitored, one found, kept whole", hd, server{false, keep.Policy{All: true}, append(one(false, 20)[:1], one(false, 30)[1:]...)}, keep.ImportConfirm{Whole: true},
			"show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K b!\n1x2, auto HD a, v_1 4K -\n1x3, auto HD a, v_1 4K -", "", ""},
		{"only on a disk", hd, server{true, first, one(true, 40)}, keep.ImportConfirm{},
			alone, "show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K -\n1x2, auto HD a, v_1 4K -\n1x3, auto HD a, v_1 4K -", ""},
		{"only on a disk, and got", hd, server{true, first, one(true, 40)}, keep.ImportConfirm{Disk: true},
			"show chosen, auto HD -, v_1 4K -\n1x1, auto HD a, v_1 4K -\n1x2, auto HD a, v_1 4K -\n1x3, auto HD a, v_1 4K -", "", ""},
	} {
		for _, turned := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", tc.name, turned), func(t *testing.T) {
				w := newArrWorld(t)
				w.several()
				w.signal(2)
				w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
				w.has(hashOf("b"), "Signal.S01.2160p-GRP", signalPack(1)...)
				for e := 1; e <= 3; e++ { // those from 30 on are on no account, and nobody knows those from 40 on
					w.came[10+e], w.came[20+e], w.came[30+e] = keep.ImportCopy{Hash: hashOf("a")}, keep.ImportCopy{Hash: hashOf("b")}, keep.ImportCopy{Hash: hashOf("d")}
				}
				servers := []func(){
					func() {
						w.shows[4] = tc.hd.episodes
						w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, signalItem(tc.hd.wanted, tc.hd.policy))
					},
					func() {
						w.shows[4] = tc.uhd.episodes
						w.into("uhd", "v_1", tc.confirm, signalItem(tc.uhd.wanted, tc.uhd.policy))
					},
				}
				want := tc.want
				if turned {
					slices.Reverse(servers)
					want = cmp.Or(tc.reverse, want)
				}
				for _, read := range servers {
					read()
					w.settle()
				}
				if got := w.kept(); got != want {
					t.Errorf("kept\n%s\nwant\n%s", got, want)
				}
				var waits int // nobody waits for what an import kept
				check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_reasons WHERE reason<>'monitor' AND imported=0`).Scan(&waits))
				if waits != 0 {
					t.Errorf("%d reasons are a person's own", waits)
				}
				_, off := w.wanted()
				var never []string
				if tc.off != "" {
					never = []string{fmt.Sprintf("#%d off", core.EpisodeKey(5, 2, 2))}
				}
				if !slices.Equal(off, never) {
					t.Errorf("off: %v, want %v", off, never)
				}
			})
		}
	}
}

// An episode that a server has unmonitored, and that the show is not kept with yet, does not come
// for its copy: it would be searched for in the other version. The other way round the show is
// kept with it by then, and a server that does not have it has only a part.
func TestImportOfAnotherEpisode(t *testing.T) {
	for _, turned := range []bool{false, true} {
		w := newArrWorld(t)
		w.several()
		w.signal(2)
		w.has(hashOf("e"), "Signal.S02E01.2160p-GRP", signalPack(2)[0])
		w.came[31] = keep.ImportCopy{Hash: hashOf("e")}
		servers := []func(){
			func() {
				w.shows[4] = one(true, 0)
				w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, signalItem(true, keep.Policy{Seasons: []int{1}}))
			},
			func() {
				w.shows[4] = append(one(true, 0), arrEpisode(2, 1, false, 31))
				w.into("uhd", "v_1", keep.ImportConfirm{}, signalItem(true, keep.Policy{Seasons: []int{1}}))
			},
		}
		want := "show chosen, auto HD -, v_1 4K -\n1x1, auto HD -, v_1 4K -\n1x2, auto HD -, v_1 4K -\n1x3, auto HD -, v_1 4K -"
		if turned {
			slices.Reverse(servers)
			want = "show chosen, v_1 4K -\n1x1, v_1 4K -\n1x2, v_1 4K -\n1x3, v_1 4K -\n2x1, v_1 4K e!"
		}
		for _, read := range servers {
			read()
			w.settle()
		}
		if got := w.kept(); got != want {
			t.Errorf("turned %t:\n%s\nwant\n%s", turned, got, want)
		}
	}
}

// The summary has the numbers of what will come, by the same rule: with what is only on a disk
// and without it, and also for the shows of which there is only a part.
func TestImportSummaryOfKeptShows(t *testing.T) {
	first, both := keep.Policy{Seasons: []int{1}}, keep.Policy{Seasons: []int{1, 2}}
	disk := []keep.ImportEpisode{arrEpisode(2, 1, true, 41), arrEpisode(2, 2, true, 42), arrEpisode(2, 3, false, 43)}
	for _, tc := range []struct {
		name                                    string
		item                                    keep.ImportItem
		episodes                                []keep.ImportEpisode
		disk                                    bool
		parts, of, added, ifFound, onDisk, for4 int
	}{
		{"more, on a disk", signalItem(true, both), append(one(true, 0), disk...), false, 0, 0, 0, 0, 2, 1},
		{"more, on a disk, and got", signalItem(true, both), append(one(true, 0), disk...), true, 0, 0, 2, 0, 2, 1},
		{"all on a disk", signalItem(true, first), one(true, 40), false, 1, 3, 0, 0, 3, 1},
		{"all on a disk, and got", signalItem(true, first), one(true, 40), true, 0, 0, 0, 0, 3, 1},
		{"not monitored, known copies", signalItem(false, both), one(false, 10), false, 0, 0, 0, 1, 0, 1},
		{"not monitored, unknown copies", signalItem(false, both), one(false, 40), false, 1, 3, 0, 0, 0, 1},
		{"it does not list one", signalItem(true, keep.Policy{All: true}), one(true, 0), false, 0, 0, 3, 0, 0, 1},
		{"nor want that", signalItem(true, keep.Policy{Seasons: []int{2}}), one(true, 0)[:2], false, 1, 4, 0, 0, 0, 1},
	} {
		w := newArrWorld(t)
		w.several()
		w.signal(2)
		w.shows[4] = one(true, 0)
		w.into("uhd", "v_1", keep.ImportConfirm{}, signalItem(true, first))
		for n := 11; n <= 13; n++ {
			w.came[n] = keep.ImportCopy{Hash: hashOf("a")}
		}
		tc.item.ArrProfile, w.shows[4] = 4, tc.episodes
		check(t, w.service.BeginImport(t.Context(), arrOwner, "hd", keep.AutoSlot, []keep.ImportItem{tc.item}))
		w.next()
		sum := must(w.service.Import(t.Context(), arrOwner, "hd", keep.ImportConfirm{Disk: tc.disk}))
		of := 0
		for _, p := range sum.Parts {
			of += p.Of
		}
		if got, want := fmt.Sprint(len(sum.Parts), of, sum.Added, len(sum.IfFound), sum.Disk, sum.Profiles[4]), fmt.Sprint(tc.parts, tc.of, tc.added, tc.ifFound, tc.onDisk, tc.for4); got != want {
			t.Errorf("%s: %s, want %s\n%+v", tc.name, got, want, sum)
		}
		// What it says is what comes.
		on := strings.Count(w.kept(), "x")
		w.confirm("hd", keep.ImportConfirm{Disk: tc.disk})
		w.settle()
		got := w.kept()
		if gets := strings.Contains(got, "show chosen, auto HD"); gets != (tc.parts+tc.ifFound == 0) || strings.Count(got, "x") != on+tc.added {
			t.Errorf("%s: %d were on, now\n%s", tc.name, on, got)
		}
	}
}

// An episode that is not out yet counts for what a show is kept with, but it is not searched
// for, so no number has it.
func TestImportOfAShowThatGoesOn(t *testing.T) {
	for _, wanted := range []bool{true, false} {
		w := newArrWorld(t)
		w.several()
		w.signal(1)
		w.episodes.Episodes[len(w.episodes.Episodes)-1].AirDate = executionTime.AddDate(0, 1, 0)
		w.shows[4] = one(true, 0)
		w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, signalItem(true, keep.Policy{Seasons: []int{1}}))
		w.settle()
		w.shows[4] = append(one(true, 0)[:2], arrEpisode(1, 3, wanted, 0))
		sum := w.into("uhd", "v_1", keep.ImportConfirm{}, signalItem(true, keep.Policy{Seasons: []int{1}}))
		if part := len(sum.Parts) == 1; part == wanted || part && sum.Parts[0].Of != 0 {
			t.Errorf("wanted %t: %+v", wanted, sum)
		}
		if got := w.kept(); strings.Contains(got, "v_1") != wanted {
			t.Errorf("wanted %t:\n%s", wanted, got)
		}
	}
}

// What a show is kept with counts at its turn, not when it was read: it was whole there then,
// and is a part now. The version has the profile that it has by then.
func TestImportGoesByWhatIsKeptNow(t *testing.T) {
	for _, when := range []string{"never", "before its turn", "while the accounts are looked at"} {
		more := when != "never"
		w := newArrWorld(t)
		w.several()
		w.signal(2)
		w.shows[4] = one(true, 10)
		for n := 11; n <= 13; n++ {
			w.came[n] = keep.ImportCopy{Hash: hashOf("d")} // on no account
		}
		k := must(w.Store.Add(t.Context(), keep.Keep{TitleKey: arrShow, Scope: keep.ScopeShow, Profile: "HD", Monitor: []byte(`{"seasons":[1],"future":false}`)}, keep.Reason{Reason: "owner", Source: "2"}))
		w.settle()
		check(t, w.service.BeginImport(t.Context(), arrOwner, "uhd", "v_1", []keep.ImportItem{signalItem(true, keep.Policy{Seasons: []int{1}}), arrFilm(7, 70, true)}))
		w.next()
		if sum := must(w.service.Import(t.Context(), arrOwner, "uhd", keep.ImportConfirm{})); len(sum.Parts) != 0 || sum.Shows != 1 {
			t.Fatalf("%+v", sum)
		}
		widen := func() {
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_titles SET monitor='{"seasons":[1,2],"future":false}' WHERE id=?`, k.ID))
		}
		find := w.turn.Find
		switch when {
		case "before its turn":
			widen()
		case "while the accounts are looked at":
			w.turn.Find = func(ctx context.Context, wants []keep.ImportWant) (keep.ImportFound, error) {
				widen()
				return find(ctx, wants)
			}
		}
		w.turn.Version = func(id string) (keep.Version, bool) { return keep.Version{ID: id, Profile: "8K"}, true }
		w.confirm("uhd", keep.ImportConfirm{})
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_imports SET after_at=0`)) // it looks again
		w.next()
		if got := w.kept(); strings.Contains(got, "show chosen, auto HD -, v_1 8K") == more || !strings.Contains(got, "film chosen, v_1 8K -?") {
			t.Errorf("%s:\n%s", when, got)
		}
	}
}

// A show that is kept and not bound yet, as its turn fails: a person stops the import, or its
// version goes. What was begun ends as it would have.
func TestImportEndsWithAShowKept(t *testing.T) {
	for _, how := range []string{"it goes on", "stop", "gone"} {
		t.Run(how, func(t *testing.T) {
			w := newArrWorld(t)
			w.several()
			w.signal(1)
			w.has(hashOf("b"), "Signal.S01.2160p-GRP", signalPack(1)...)
			w.shows[4] = one(true, 0)
			w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, signalItem(true, keep.Policy{Seasons: []int{1}}))
			for n := 21; n <= 23; n++ {
				w.came[n] = keep.ImportCopy{Hash: hashOf("b")}
			}
			w.shows[4] = one(true, 20)
			check(t, w.service.BeginImport(t.Context(), arrOwner, "uhd", "v_1", []keep.ImportItem{signalItem(true, keep.Policy{Seasons: []int{1}}), arrFilm(7, 70, true)}))
			w.next()
			check(t, w.service.ConfirmImport(t.Context(), arrOwner, "uhd", keep.ImportConfirm{}))
			step := func() (step int) {
				check(t, dbOf(w.Store).QueryRowContext(t.Context(), `SELECT COALESCE(MAX(step),-1) FROM keep_imports`).Scan(&step))
				return step
			}
			w.lists = func() error {
				if step() == keep.ImportKept {
					return errDown
				}
				return nil
			}
			if _, _, err := w.turn.Next(t.Context()); err == nil || step() != keep.ImportKept {
				t.Fatalf("step %d, %v", step(), err)
			}
			w.lists = func() error { return nil }
			switch how {
			case "stop":
				check(t, w.service.StopImport(t.Context(), arrOwner, "uhd"))
			case "gone":
				w.turn.Version = func(string) (keep.Version, bool) { return keep.Version{}, false }
			}
			w.next()                                         // the film has its turn first
			if n := w.left("uhd"); how != "stop" && n != 1 { // a stop waits for nothing
				t.Errorf("%d are left while the show waits", n)
			}
			must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_imports SET after_at=0`))
			w.next()
			w.settle()
			got := w.kept()
			if !strings.Contains(got, "1x1, auto HD -, v_1 4K b\n1x2, auto HD -, v_1 4K b\n1x3, auto HD -, v_1 4K b") || strings.Contains(got, "film") != (how == "it goes on") || w.left("uhd") != 0 {
				t.Errorf("%d are left\n%s", w.left("uhd"), got)
			}
		})
	}
}

// An episode that a person keeps by itself, in the first version alone, before its show comes
// in another: it has its copy there still. That copy is none of the version of the import.
func TestImportBesideAnEpisode(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wanted, bars bool
		want         string
	}{
		{"monitored", true, false, "show chosen, v_1 4K -\n1x1, auto HD a, v_1 4K b\n1x2, v_1 4K b\n1x3, v_1 4K b"},
		{"not monitored", false, false, "show chosen, v_1 4K -\n1x1, auto HD a, v_1 4K b!\n1x2, v_1 4K b!\n1x3, v_1 4K b!"},
		{"not monitored, nothing can be bound", false, true, "1x1, auto HD a"},
	} {
		w := newArrWorld(t)
		w.several()
		w.signal(1)
		w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
		w.has(hashOf("b"), "Signal.S01.2160p-GRP", signalPack(1)...)
		for n := 1; n <= 3; n++ {
			w.came[10+n], w.came[20+n] = keep.ImportCopy{Hash: hashOf("a")}, keep.ImportCopy{Hash: hashOf("b")}
		}
		k := must(w.Store.Add(t.Context(), keep.Keep{TitleKey: core.EpisodeKey(5, 1, 1), Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"}))
		h := must(w.Store.PutHold(t.Context(), keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf("a"), Name: "Signal.S01-GRP"}))
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_bindings SET hold_id=?,named_hold=?,bound_by='match' WHERE keep_id=?`, h.ID, h.ID, k.ID))
		if tc.bars {
			w.Bars = func(core.RatingKey, core.Release) bool { return true }
			w.term()
			w.several()
		}
		w.shows[4] = one(tc.wanted, 20)
		w.into("uhd", "v_1", keep.ImportConfirm{}, signalItem(tc.wanted, keep.Policy{Seasons: []int{1}}))
		w.settle()
		if got := w.kept(); got != tc.want {
			t.Errorf("%s:\n%s\nwant\n%s", tc.name, got, tc.want)
		}
	}
}

// An unmonitored show comes for its copies into the first version, and none can be bound. An
// episode that a person keeps in another version has a copy there: that is none of these.
func TestImportBesideAnotherVersion(t *testing.T) {
	w := newArrWorld(t)
	w.several()
	w.signal(1)
	for n := 1; n <= 3; n++ {
		w.came[10+n] = keep.ImportCopy{Hash: hashOf("a")}
	}
	w.has(hashOf("a"), "Signal.S01-GRP", signalPack(1)...)
	episode := core.EpisodeKey(5, 1, 1)
	must(w.Store.Add(t.Context(), keep.Keep{TitleKey: episode, Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"}))
	check(t, w.service.SetVersions(t.Context(), arrOwner, episode, []keep.Version{{ID: "v_1", Profile: "4K"}}, nil))
	h := must(w.Store.PutHold(t.Context(), keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf("b"), Name: "Signal.S01.2160p-GRP"}))
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_bindings SET hold_id=?,named_hold=?,bound_by='match' WHERE keep_id=(SELECT id FROM keep_titles WHERE slot='v_1')`, h.ID, h.ID))
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_jobs SET status='done',due_at=NULL`))
	before := w.kept()
	w.Bars = func(core.RatingKey, core.Release) bool { return true }
	w.term()
	w.shows[4] = one(false, 10)
	w.begin("hd", signalItem(false, keep.Policy{All: true}))
	w.confirm("hd", keep.ImportConfirm{})
	w.settle()
	if got := w.kept(); got != before || before != "1x1 chosen, v_1 4K b" {
		t.Errorf("it became\n%s\nfrom\n%s", got, before)
	}
}

// Into no version titles come as any new one does: in all versions that the household keeps
// such titles in, each with a search or its copy, and nobody chose that. What is kept stays.
func TestImportAsNewTitles(t *testing.T) {
	w := newArrWorld(t)
	w.several()
	w.signal(1)
	older := true
	w.service.Further = func(core.RatingKey) []keep.Version { return []keep.Version{{ID: "v_1", Profile: "4K"}} }
	w.service.VersionsKnown = func(context.Context) (bool, error) { return !older, nil }
	w.turn.InVersions = w.service.InVersions
	w.has(hashOf("a"), "x", sized("a.mkv", 9))
	w.has(hashOf("b"), "Signal.S01-GRP", signalPack(1)...)
	w.came = map[int]keep.ImportCopy{3: {Hash: hashOf("a")}, 21: {Hash: hashOf("b")}, 22: {Hash: hashOf("b")}, 23: {Hash: hashOf("b")}}
	w.shows[4] = append(one(true, 20)[:2], arrEpisode(1, 3, false, 23))
	w.into("uhd", "v_1", keep.ImportConfirm{}, arrFilm(6, 69, true))
	sum := w.begin("hd", arrFilm(6, 69, true), arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}), arrFilm(8, 71, true), arrFilm(9, 72, false, keep.ImportCopy{File: 3, Size: 9}), signalItem(true, keep.Policy{Seasons: []int{1}}))
	if sum.Kept != 1 || sum.Films != 2 || sum.Loose != 1 || sum.Shows != 1 || sum.Unwanted != 1 {
		t.Errorf("%+v", sum)
	}
	check(t, w.service.ConfirmImport(t.Context(), arrOwner, "hd", keep.ImportConfirm{}))
	for range 9 { // beside an older server they wait, however long
		must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_imports SET after_at=0`))
		w.failing(9)
	}
	if n, got := w.left("hd"), w.kept(); n != 3 || got != "film chosen, v_1 4K -?\nfilm, auto HD a!" {
		t.Errorf("beside an older server %d are left\n%s", n, got)
	}
	older = false
	must(dbOf(w.Store).ExecContext(t.Context(), `UPDATE keep_imports SET after_at=0`))
	w.next()
	w.settle()
	want := `film chosen, v_1 4K -?
film, auto HD a, v_1 4K -?
film, auto HD -?, v_1 4K -?
film, auto HD a!
show, auto HD -, v_1 4K -
1x1, auto HD b, v_1 4K -
1x2, auto HD b, v_1 4K -`
	if got := w.kept(); got != want || w.left("hd") != 0 {
		t.Errorf("%d are left, kept\n%s\nwant\n%s", w.left("hd"), got, want)
	}
}

// The household can have a version for movies or for shows alone, and what is not monitored
// comes for its copy alone, into the first version.
func TestImportAsNewTitlesByKind(t *testing.T) {
	for _, tc := range []struct {
		kind      core.KeyKind
		monitored bool
		want      string
	}{
		{core.KindMovie, true, "film, auto HD -?, v_1 4K -?\nshow, auto HD -\n1x1, auto HD b\n1x2, auto HD b\n1x3, auto HD b"},
		{core.KindShow, true, "film, auto HD -?\nshow, auto HD -, v_1 4K -\n1x1, auto HD b, v_1 4K -\n1x2, auto HD b, v_1 4K -\n1x3, auto HD b, v_1 4K -"},
		{core.KindShow, false, "film, auto HD -?\nshow, auto HD -\n1x1, auto HD b!\n1x2, auto HD b!\n1x3, auto HD b!"},
	} {
		w := newArrWorld(t)
		w.several()
		w.signal(1)
		w.service.Further = func(key core.RatingKey) []keep.Version {
			if key.Kind() != tc.kind {
				return nil
			}
			return []keep.Version{{ID: "v_1", Profile: "4K"}}
		}
		w.turn.InVersions = w.service.InVersions
		w.has(hashOf("b"), "Signal.S01-GRP", signalPack(1)...)
		for n := 21; n <= 23; n++ {
			w.came[n] = keep.ImportCopy{Hash: hashOf("b")}
		}
		w.shows[4] = one(tc.monitored, 20)
		w.into("hd", "", keep.ImportConfirm{}, arrFilm(7, 70, true), signalItem(tc.monitored, keep.Policy{Seasons: []int{1}}))
		w.settle()
		if got := w.kept(); got != tc.want {
			t.Errorf("%v, monitored %t:\n%s\nwant\n%s", tc.kind, tc.monitored, got, tc.want)
		}
	}
}

// failing does up to n pieces, and does not mind what fails.
func (w *arrWorld) failing(n int) {
	for range n {
		w.turn.Next(w.Context())
	}
}

// Two imports that run at once: what both bring is in both versions.
func TestImportFromTwoServersAtOnce(t *testing.T) {
	w := newArrWorld(t)
	w.several()
	w.signal(1)
	w.has(hashOf("a"), "x", sized("a.mkv", 9))
	w.has(hashOf("b"), "Signal.S01.2160p-GRP", signalPack(1)...)
	w.came = map[int]keep.ImportCopy{3: {Hash: hashOf("a")}, 11: {Hash: hashOf("b")}, 12: {Hash: hashOf("b")}, 13: {Hash: hashOf("b")}}
	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, true, 13)}
	servers := map[string]string{"hd": keep.AutoSlot, "uhd": "v_1"}
	for source, version := range servers {
		check(t, w.service.BeginImport(t.Context(), arrOwner, source, version, []keep.ImportItem{arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}), signalItem(true, keep.Policy{Seasons: []int{1}})}))
	}
	w.next()
	for source := range servers {
		check(t, w.service.ConfirmImport(t.Context(), arrOwner, source, keep.ImportConfirm{}))
	}
	w.next()
	w.settle()
	want := `film chosen, auto HD a, v_1 4K a
show chosen, auto HD -, v_1 4K -
1x1, auto HD b, v_1 4K b
1x2, auto HD b, v_1 4K b
1x3, auto HD b, v_1 4K b`
	if got := w.kept(); got != want || w.left("hd")+w.left("uhd") != 0 {
		t.Errorf("%d and %d are left, kept\n%s\nwant\n%s", w.left("hd"), w.left("uhd"), got, want)
	}
}

// settle makes the passes of the show that are due.
func (w *arrWorld) settle() {
	w.Helper()
	k, err := w.Store.Find(w.Context(), arrShow, keep.ScopeShow, keep.AutoSlot)
	if errors.Is(err, keep.ErrNotFound) {
		return
	}
	check(w.T, err)
	for range 9 {
		if _, done, err := w.Store.ReconcileShow(w.Context(), k.ID, w.turn.Episodes, 100); done {
			check(w.T, err)
			return
		} else if err != nil && !errors.Is(err, keep.ErrStale) {
			w.Fatal(err)
		}
	}
}

// A server that has only a part of a show that is kept leaves it as it is, unless a person
// says otherwise, and says before how much would be searched for. One that has more of it
// widens it.
func TestImportPartOfAShow(t *testing.T) {
	part := []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, true, 13), arrEpisode(2, 1, false, 0), arrEpisode(2, 2, false, 0), arrEpisode(2, 3, false, 0)}
	var whole []keep.ImportEpisode
	for _, e := range part {
		e.Wanted, e.File = true, 0
		whole = append(whole, e)
	}
	first, both := keep.Policy{Seasons: []int{1}}, keep.Policy{Seasons: []int{1, 2}}
	world := func(t *testing.T) *arrWorld {
		w := newArrWorld(t)
		w.several()
		w.signal(2)
		w.has(hashOf("b"), "Signal.S01.2160p-GRP", signalPack(1)...)
		for n := 11; n <= 13; n++ {
			w.came[n] = keep.ImportCopy{Hash: hashOf("b")}
		}
		return w
	}
	for _, yes := range []bool{false, true} {
		w := world(t)
		w.shows[4] = whole
		w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, signalItem(true, both))
		w.settle()
		before := w.kept() + fmt.Sprint(w.wanted())
		w.shows[4] = part
		sum := w.into("uhd", "v_1", keep.ImportConfirm{Whole: yes}, signalItem(true, first), arrFilm(7, 70, false))
		if len(sum.Parts) != 1 || sum.Parts[0].Name != "Signal" || sum.Parts[0].Of != 3 || sum.Shows != 0 {
			t.Errorf("%+v", sum)
		}
		w.settle()
		after := w.kept() + fmt.Sprint(w.wanted())
		if !yes && after != before {
			t.Errorf("it became\n%s\nfrom\n%s", after, before)
		}
		if yes && (!strings.Contains(after, "1x1, auto HD -, v_1 4K b") || !strings.Contains(after, "2x3, auto HD -, v_1 4K -")) {
			t.Errorf("whole:\n%s", after)
		}
	}
	w := world(t)
	w.shows[4] = part
	w.into("uhd", "v_1", keep.ImportConfirm{}, signalItem(true, first))
	w.shows[4] = whole
	if sum := w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, signalItem(true, both)); sum.Added != 3 || len(sum.Parts) != 0 || sum.Shows != 1 {
		t.Errorf("the other way round: %+v", sum)
	}
	w.settle()
	if got := w.kept(); !strings.Contains(got, "1x1, auto HD -, v_1 4K b") || !strings.Contains(got, "2x3, auto HD -, v_1 4K -") {
		t.Errorf("widened:\n%s", got)
	}
}

// A show that the server does not monitor gets the version if all copies can be bound. If one
// cannot, by the rules or as a person refuses it, the show stays as it is, also who keeps it.
func TestImportOfAnUnmonitoredShow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		by    keep.Reason
		fails string
	}{
		{"bound", keep.Reason{Reason: "owner", Source: "1"}, ""},
		{"barred", keep.Reason{Reason: "owner", Source: "1"}, "barred"},
		{"barred, another's", keep.Reason{Reason: "owner", Source: "2"}, "barred"},
		{"refused by the name that Ether has it by", keep.Reason{Reason: "owner", Source: "1"}, "refused"},
		{"one of them is refused", keep.Reason{Reason: "owner", Source: "1"}, "one refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			w.several()
			w.signal(1)
			w.has(hashOf("b"), "Signal.S01.2160p-GRP", signalPack(1)...)
			k := must(w.Store.Add(t.Context(), keep.Keep{TitleKey: arrShow, Scope: keep.ScopeShow, Profile: "HD", Monitor: []byte(`{"seasons":[1],"future":false}`)}, tc.by))
			w.settle()
			before := w.kept()
			w.shows[4] = nil
			for e := 1; e <= 3; e++ {
				w.came[10+e] = keep.ImportCopy{Hash: hashOf("b")}
				w.shows[4] = append(w.shows[4], arrEpisode(1, e, false, 10+e))
			}
			if strings.Contains(tc.fails, "refused") {
				must(w.Store.PutHold(t.Context(), keep.Hold{Protocol: core.ProtocolTorrent, ContentKey: hashOf("b"), Name: "An.Old.Name"}))
				w.Store.SetRepairs(keep.RepairEnv{Refused: func(key core.RatingKey, r core.Release, _ time.Time) bool {
					return r.Name == "An.Old.Name" && (tc.fails == "refused" || key == core.EpisodeKey(5, 1, 2))
				}})
			}
			if tc.fails == "barred" {
				w.Bars = func(core.RatingKey, core.Release) bool { return true }
				w.term()
				w.several()
			}
			w.into("uhd", "v_1", keep.ImportConfirm{}, signalItem(false, keep.Policy{All: true}))
			w.settle()
			after, reasons := w.kept(), must(w.Store.Reasons(t.Context(), k.ID))
			if tc.fails == "" && after != "show chosen, auto HD -, v_1 4K -\n1x1, auto HD -, v_1 4K b!\n1x2, auto HD -, v_1 4K b!\n1x3, auto HD -, v_1 4K b!" {
				t.Errorf("bound:\n%s", after)
			}
			if tc.fails != "" && after != before {
				t.Errorf("it became\n%s\nfrom\n%s", after, before)
			}
			if len(reasons) != 1 || reasons[0].Source != tc.by.Source {
				t.Errorf("kept by %+v", reasons)
			}
		})
	}
}

// A version that is taken out of the settings: nothing begins with it, a confirmation is
// refused, and an import under way ends with a word on it, but for a show it has kept.
func TestImportIntoAVersionThatIsGone(t *testing.T) {
	w := newArrWorld(t)
	w.several()
	ctx, there := t.Context(), true
	w.service.FurtherVersion = func(id string) (keep.Version, bool) { return keep.Version{ID: id, Profile: "4K"}, there && id == "v_1" }
	w.turn.Version = w.service.FurtherVersion
	items := []keep.ImportItem{arrFilm(7, 70, true), arrFilm(8, 71, true)}
	check(t, w.service.BeginImport(ctx, arrOwner, "uhd", "v_1", items))
	w.next()
	there = false
	if err := w.service.BeginImport(ctx, arrOwner, "other", "v_1", items); !errors.Is(err, keep.ErrImportVersion) {
		t.Errorf("a new one: %v", err)
	}
	if err := w.service.ConfirmImport(ctx, arrOwner, "uhd", keep.ImportConfirm{}); !errors.Is(err, keep.ErrImportVersion) {
		t.Errorf("the confirmation: %v", err)
	}
	there = true
	check(t, w.service.ConfirmImport(ctx, arrOwner, "uhd", keep.ImportConfirm{}))
	there = false
	if _, _, err := w.turn.Next(ctx); err == nil || !strings.Contains(err.Error(), `"uhd"`) {
		t.Errorf("under way: %v", err)
	}
	if n, got := w.left("uhd"), w.kept(); n != 0 || got != "" {
		t.Errorf("%d are left, and kept is %s", n, got)
	}
	// A server that does not know the version of an import would leave it out.
	there = true
	older := false
	w.service.ImportVersionsKnown = func(context.Context) (bool, error) { return !older, nil }
	for _, version := range []string{"v_1", keep.AutoSlot} {
		older = true
		if err := w.service.BeginImport(ctx, arrOwner, "uhd", version, items); !errors.Is(err, keep.ErrOlderServer) {
			t.Errorf("%s, beside an older server: %v", version, err)
		}
		older = false
		check(t, w.service.BeginImport(ctx, arrOwner, "uhd", version, items))
		w.next()
		older = true
		if err := w.service.ConfirmImport(ctx, arrOwner, "uhd", keep.ImportConfirm{}); !errors.Is(err, keep.ErrOlderServer) {
			t.Errorf("%s, confirmed beside an older server: %v", version, err)
		}
	}
	check(t, w.service.BeginImport(ctx, arrOwner, "uhd", "", items))
	w.next()
	check(t, w.service.ConfirmImport(ctx, arrOwner, "uhd", keep.ImportConfirm{}))
}

// An import into no version costs a household with one version what it cost before there
// could be others.
func TestStatementsOfImports(t *testing.T) {
	w := newArrWorld(t)
	w.signal(2)
	w.has(hashOf("a"), "x", sized("a.mkv", 9))
	w.has(hashOf("b"), "Signal.S01-GRP", signalPack(1)...)
	w.came = map[int]keep.ImportCopy{3: {Hash: hashOf("a")}, 11: {Hash: hashOf("b")}, 12: {Hash: hashOf("b")}, 13: {Hash: hashOf("b")}}
	w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, false, 13), arrEpisode(2, 1, true, 0), arrEpisode(2, 2, false, 0)}
	of := 0
	if store.DialectOf(dbOf(w.Store)) == store.Postgres {
		of = 1
	}
	costs := func(name string, most [2]int, do func(context.Context) error) {
		t.Helper()
		ctx, stats := store.WithQueryStats(t.Context())
		check(t, do(ctx))
		got := int(stats.Queries())
		if t.Logf("%s: %d", name, got); got > most[of] {
			t.Errorf("%s: %d statements, at most %d", name, got, most[of])
		}
	}
	turns := func(ctx context.Context) error {
		for did := true; did; {
			var err error
			if did, _, err = w.turn.Next(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	w.has(hashOf("d"), "y", sized("d.mkv", 9))
	w.came[5] = keep.ImportCopy{Hash: hashOf("d")}
	w.into("before", "", keep.ImportConfirm{}, arrFilm(6, 69, true), arrFilm(5, 68, true, keep.ImportCopy{File: 5, Size: 9})) // asks which steps there are
	if got := w.of(core.MovieKey(68)); got != hashOf("d") {
		t.Fatalf("the first film has %s", got)
	}
	for _, tc := range []struct {
		name string
		item keep.ImportItem
		most [4][2]int // to begin, to read, to confirm and to bring it in
	}{
		{"a film that is there", arrFilm(7, 70, true, keep.ImportCopy{File: 3, Size: 9}), [4][2]int{{3, 4}, {40, 42}, {3, 4}, {69, 80}}},
		{"a film that is not", arrFilm(8, 71, true), [4][2]int{{3, 4}, {28, 29}, {3, 4}, {33, 34}}},
		{"a show", signalItem(true, keep.Policy{Seasons: []int{1, 2}}), [4][2]int{{3, 4}, {40, 42}, {3, 4}, {139, 153}}},
	} {
		costs(tc.name+", to begin", tc.most[0], func(ctx context.Context) error {
			return w.service.BeginImport(ctx, arrOwner, "one", "", []keep.ImportItem{tc.item})
		})
		costs(tc.name+", to read", tc.most[1], turns)
		costs(tc.name+", to look at", [2]int{2, 3}, func(ctx context.Context) error {
			_, err := w.service.Import(ctx, arrOwner, "one", keep.ImportConfirm{})
			return err
		})
		costs(tc.name+", to confirm", tc.most[2], func(ctx context.Context) error {
			return w.service.ConfirmImport(ctx, arrOwner, "one", keep.ImportConfirm{})
		})
		costs(tc.name+", to bring in", tc.most[3], turns)
	}
}

// A show that is kept, and that the server has with one episode from Usenet, does not get the
// version, and the summary says so with that episode. If it is to be kept whole, or what is from
// Usenet to be searched for, it does.
func TestImportNamesUsenetOfAKeptShow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		as    keep.ImportConfirm
		part  bool // before the confirmation
		comes bool
	}{
		{"unasked", keep.ImportConfirm{}, true, false},
		{"kept whole", keep.ImportConfirm{Whole: true}, true, true},
		{"searched for", keep.ImportConfirm{Usenet: true}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newArrWorld(t)
			w.several()
			w.signal(1)
			w.has(hashOf("b"), "Signal.S01.2160p-GRP", signalPack(1)...)
			policy := keep.Policy{All: true, Future: true}
			w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 0), arrEpisode(1, 2, true, 0), arrEpisode(1, 3, true, 0)}
			w.into("hd", keep.AutoSlot, keep.ImportConfirm{}, signalItem(true, policy))
			w.settle()
			before := w.kept() + fmt.Sprint(w.wanted())
			w.came = map[int]keep.ImportCopy{11: {Hash: hashOf("b")}, 12: {Other: true}, 13: {Hash: hashOf("b")}}
			w.shows[4] = []keep.ImportEpisode{arrEpisode(1, 1, true, 11), arrEpisode(1, 2, true, 12), arrEpisode(1, 3, true, 13)}
			check(t, w.service.BeginImport(t.Context(), arrOwner, "uhd", "v_1", []keep.ImportItem{signalItem(true, policy)}))
			w.next()
			sum := must(w.service.Import(t.Context(), arrOwner, "uhd", tc.as))
			if len(sum.Usenet) != 1 || sum.Usenet[0].Of != 1 || sum.Usenet[0].Part != tc.part || (len(sum.Parts) == 1) != tc.part || (sum.Shows == 0) != tc.part {
				t.Fatalf("%+v", sum)
			}
			if tc.part && (sum.Parts[0].Usenet != 1 || !slices.Equal(sum.Parts[0].Episodes, []string{"S01E02"}) || sum.Parts[0].Of != 1) {
				t.Errorf("%+v", sum.Parts[0])
			}
			w.confirm("uhd", tc.as)
			w.settle()
			after := w.kept() + fmt.Sprint(w.wanted())
			if !tc.comes && after != before {
				t.Errorf("it became\n%s\nfrom\n%s", after, before)
			}
			if tc.comes && (!strings.Contains(after, "1x1, auto HD -, v_1 4K b") || !strings.Contains(after, "1x2, auto HD -, v_1 4K -")) {
				t.Errorf("it is\n%s", after)
			}
		})
	}
}
