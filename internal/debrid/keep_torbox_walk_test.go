package debrid

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// tbWalkCase is one shape of a TorBox account listing as Keep's walk meets
// it: n torrents with ids n..1 (newest first, as TorBox orders them, unless
// ascending), changed before a given list request, or a list request
// answered differently.
type tbWalkCase struct {
	name      string
	n         int
	ascending bool
	// change runs before list request number list (from 1) is answered.
	change func(list int, ids []int) []int
	// answer replaces list request number list's answer when ok.
	answer func(list int) (status int, body string, ok bool)
	// Expected: list requests, coverage, rows, the error's kind, and ids
	// that must or must not be read.
	lists           int
	cover           Coverage
	rows            int
	incomplete      bool // Err is ErrListIncomplete
	failed          bool // Err is another error
	inPart          bool // an answer was a partial one
	present, absent []int
}

func tbWalkRow(id int) string {
	return fmt.Sprintf(`{"id":%d,"hash":"%040x","download_state":"cached","download_present":true,"download_finished":true}`, id, id)
}

// tbWalkCases is the table of listing shapes the walk is held to.
func tbWalkCases() []tbWalkCase {
	added := func(at int) func(int, []int) []int {
		return func(list int, ids []int) []int {
			if list == at {
				return append([]int{ids[0] + 1}, ids...) // newest first
			}
			return ids
		}
	}
	deleted := func(at, index int) func(int, []int) []int {
		return func(list int, ids []int) []int {
			if list == at {
				return slices.Delete(slices.Clone(ids), index, index+1)
			}
			return ids
		}
	}
	return []tbWalkCase{
		{name: "empty account", n: 0, lists: 1, cover: CoverageComplete},
		{name: "fewer than one page", n: 500, lists: 1, cover: CoverageComplete, rows: 500, present: []int{1, 500}},
		// The second request holds only the 50 overlap rows: nothing new
		// and short, so the walk ends there.
		{name: "exactly one full page, then the overlap only", n: 1000, lists: 2, cover: CoverageComplete, rows: 1000, present: []int{1, 1000}},
		// A later page with no rows cannot confirm the overlap: each of
		// the three passes stops there.
		{name: "a later page with no rows", n: 1500, answer: func(list int) (int, string, bool) {
			if list%2 == 0 {
				return 200, tbList(), true
			}
			return 0, "", false
		}, lists: 6, cover: CoveragePartial, rows: 1000, incomplete: true},
		// 1,237 torrents: the item at position 1,100 (id 138) is past the
		// first page of 1,000 and is read on the second.
		{name: "item at position 1,100 is present", n: 1237, lists: 2, cover: CoverageComplete, rows: 1237, present: []int{1237, 138, 1}},
		{name: "several pages", n: 5000, lists: 6, cover: CoverageComplete, rows: 5000, present: []int{5000, 2501, 1}},
		// Rows shift up under the second request: its overlap does not
		// confirm, the walk starts again and reads every other item.
		{name: "item deleted mid-walk", n: 2500, change: deleted(2, 10), lists: 2 + 3, cover: CoverageComplete, rows: 2499,
			present: []int{2500, 2489, 1}, absent: []int{2490}},
		// Rows shift down: the walk starts again; the new item is read
		// once and every earlier item is still there.
		{name: "item added mid-walk", n: 2500, change: added(2), lists: 2 + 3, cover: CoverageComplete, rows: 2501,
			present: []int{2501, 2500, 1}},
		// A 206 page keeps its rows; the walk goes on, and the reading as a
		// whole, its queue too, is incomplete.
		{name: "206 page in the middle", n: 2500, answer: func(list int) (int, string, bool) {
			if list == 2 {
				var rows []string
				for id := 2500 - 950; id > 2500-1950; id-- {
					rows = append(rows, tbWalkRow(id))
				}
				return http.StatusPartialContent, tbList(rows...), true
			}
			return 0, "", false
		}, lists: 3, cover: CoveragePartial, rows: 2500, incomplete: true, inPart: true, present: []int{2500, 1}},
		// A real error on page 3 ends the walk with it; the first two
		// pages are kept.
		{name: "error on page 3", n: 3000, answer: func(list int) (int, string, bool) {
			if list == 3 {
				return 503, `{"success":false,"error":"failure"}`, true
			}
			return 0, "", false
		}, lists: 3, cover: CoveragePartial, rows: 1950, failed: true, present: []int{3000, 1051}, absent: []int{1050}},
		{name: "page cap", n: keepListMaxRows + 4000, lists: keepListMaxRows/950 + 1, cover: CoveragePartial, rows: keepListMaxRows, incomplete: true},
		// The walk does not check the order of ids: an ascending list that
		// holds still reads as complete, as today.
		{name: "ids not strictly descending", n: 2500, ascending: true, lists: 3, cover: CoverageComplete, rows: 2500, present: []int{1, 2500}},
	}
}

// service answers a TorBox account of c's shape (clean empty queue) and
// counts its list requests.
func (c tbWalkCase) service(t *testing.T) (*Service, *int) {
	ids := make([]int, c.n)
	for i := range ids {
		ids[i] = c.n - i
		if c.ascending {
			ids[i] = i + 1
		}
	}
	lists := new(int)
	s, _ := obsService(t, []string{config.DebridTorBox}, func(_ string, r *http.Request) (int, string) {
		if r.URL.Path != tbListPath {
			return 200, ""
		}
		*lists++
		if c.change != nil {
			ids = c.change(*lists, ids)
		}
		if c.answer != nil {
			if status, body, ok := c.answer(*lists); ok {
				return status, body
			}
		}
		var off, limit int
		fmt.Sscan(r.URL.Query().Get("offset"), &off)
		fmt.Sscan(r.URL.Query().Get("limit"), &limit)
		off = min(off, len(ids))
		var rows []string
		for _, id := range ids[off:min(off+limit, len(ids))] {
			rows = append(rows, tbWalkRow(id))
		}
		return 200, tbList(rows...)
	})
	return s, lists
}

func (c tbWalkCase) check(t *testing.T, o Observation, lists int) {
	t.Helper()
	ids := map[string]bool{}
	for _, r := range o.Rows {
		if r.Kind != ObservedTorrent || ids[r.ID] {
			t.Errorf("row %+v: another kind or a repeated id", r)
		}
		ids[r.ID] = true
	}
	switch {
	case lists != c.lists:
		t.Errorf("%d list requests, want %d", lists, c.lists)
	case o.Coverage != c.cover || len(o.Rows) != c.rows:
		t.Errorf("coverage %d with %d rows, want %d with %d (err %v)", o.Coverage, len(o.Rows), c.cover, c.rows, o.Err)
	case errors.Is(o.Err, ErrListIncomplete) != c.incomplete || (o.Err != nil && !c.incomplete) != c.failed:
		t.Errorf("err %v, want incomplete %t, other %t", o.Err, c.incomplete, c.failed)
	case o.QueueRead == c.inPart:
		t.Errorf("queue read %t", o.QueueRead)
	}
	for _, id := range c.present {
		if !ids[fmt.Sprint(id)] {
			t.Errorf("id %d not read", id)
		}
	}
	for _, id := range c.absent {
		if ids[fmt.Sprint(id)] {
			t.Errorf("id %d read", id)
		}
	}
}

// One rule for every shape: a TorBox reading is Complete only when the walk
// ended on a short page whose overlap confirmed, every request answered
// cleanly and the queue was read cleanly; otherwise it is Partial, with
// the error that stopped it, if any. The scheduled reading and the candidate review's
// reading grade every shape alike. Only a Complete scheduled reading offers
// the exact lookup, and with TorBox presence only, none proves absence.
func TestKeepTorBoxWalkShapes(t *testing.T) {
	for _, c := range tbWalkCases() {
		t.Run(c.name, func(t *testing.T) {
			s, lists := c.service(t)
			o := s.ObserveKeepAccount(t.Context(), "id-torbox", obsClock)
			c.check(t, o, *lists)
			if (o.MissingLookup() != nil) != (c.cover == CoverageComplete) || o.CanProveAbsence() || !o.CanShowPresence() {
				t.Errorf("lookup %t, absence %t, presence %t", o.MissingLookup() != nil, o.CanProveAbsence(), o.CanShowPresence())
			}
			s, lists = c.service(t)
			c.check(t, s.ObserveKeepAccounts(t.Context(), obsClock)[0], *lists)
		})
	}
}

// What would change with TorBox's absence flag on (it stays off): a
// Complete walk, the empty account included, would prove absence for the
// scheduled reading, for reconciliation (match TestReduceProvenByFlag shows
// a complete reading with the flag closing as a proven miss) and for the
// candidate review's held check; the exact lookup is still offered. No
// other shape changes. With the flag off nothing proves absence.
func TestKeepTorBoxAbsenceFlag(t *testing.T) {
	notListed := fmt.Sprintf("%040x", 999999)
	for _, on := range []bool{false, true} {
		if on {
			was := keepPolicies[config.DebridTorBox]
			proves := was
			proves.absence = true
			keepPolicies[config.DebridTorBox] = proves
			t.Cleanup(func() { keepPolicies[config.DebridTorBox] = was })
		}
		for _, c := range tbWalkCases() {
			t.Run(fmt.Sprintf("%s/on=%t", c.name, on), func(t *testing.T) {
				whole := c.cover == CoverageComplete
				s, _ := c.service(t)
				o := s.ObserveKeepAccount(t.Context(), "id-torbox", obsClock)
				if o.CanProveAbsence() != (on && whole) || (o.MissingLookup() != nil) != whole {
					t.Errorf("absence %t, lookup %t", o.CanProveAbsence(), o.MissingLookup() != nil)
				}
				s, _ = c.service(t)
				held, proven := finishedOn(s, t.Context(), obsClock)
				if proven != (on && whole) || held[notListed] {
					t.Errorf("held check proven %t", proven)
				}
				if len(c.present) > 0 && !held[fmt.Sprintf("%040x", c.present[0])] {
					t.Error("a listed item not held")
				}
			})
		}
	}
}
