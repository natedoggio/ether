package keep

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// An answer goes from step to step beside whatever else the record has, and one that was lent
// goes without a trace.
func TestLentAnswer(t *testing.T) {
	found := []Pick{{Version: 1, Release: "x", Content: fedHash("x")}}
	offer := must(fedOffer{Picks: found}.encode())
	for _, record := range []string{"", offer, `{"again":5}`, `{"by":"add","v":1,"waits":"a b"}`} {
		for _, lent := range []bool{false, true} {
			j := Job{ResumeRelease: WithAnswer(record, found, lent)}
			if got, ok := j.Answer(); !ok || !reflect.DeepEqual(got, found) || j.Lent() != lent || AgainAt(j.ResumeRelease) != AgainAt(record) {
				t.Errorf("%s: %s", record, j.ResumeRelease)
			}
			if next := (Job{ResumeRelease: KeepAnswer(j.ResumeRelease, `{"v":1}`)}); next.Lent() != lent {
				t.Errorf("the next step has %s", next.ResumeRelease)
			}
			_, left := Job{ResumeRelease: DropLent(j.ResumeRelease)}.Answer()
			if left == lent || lent && DropLent(j.ResumeRelease) != record && record != offer {
				t.Errorf("%s, lent %t: then %s", record, lent, DropLent(j.ResumeRelease))
			}
		}
		if DropLent(record) != record {
			t.Errorf("%s: written anew", record)
		}
	}
}

// waitsForVersion is a job that waits for the add of another version of its title.
const waitsForVersion = `status='waiting',outcome='downloading',others_until=9000000000000,resume_release='{"answer":[{"v":1,"release":"y"}],"answer_lent":true}'`

// A profile that is removed is another one for its titles, as after an edit of each: no job goes
// on by the old one, whatever it does, and what waits for an add that is not its own is looked at
// at once. A renamed profile is the same one, and nothing changes.
func TestMovedProfileAndWhatWaits(t *testing.T) {
	for _, renamed := range []bool{true, false} {
		for _, tc := range []struct {
			name, set string
			due       bool // looked at now
		}{
			{"it misses its copy", waitsForVersion, true},
			{"it waits for its next search", `status='waiting',outcome='no-release'`, false},
			{"its job runs", strings.Replace(waitsForVersion, `'waiting'`, `'running'`, 1) + `,owner_node='a',lease_until=9000000000000,due_at=NULL`, false},
			{"its job was put back", strings.Replace(waitsForVersion, `'waiting'`, `'queued'`, 1) + `,due_at=0,wait_until=0`, true},
		} {
			t.Run(fmt.Sprintf("%s/renamed %t", tc.name, renamed), func(t *testing.T) {
				w, _ := newListWorld(t)
				film := must(w.s.add(t.Context(), Keep{TitleKey: core.MovieKey(1), Profile: "HD", Versions: twoOf}, owner, "press")).TitleKey
				row := versionRow(t, w.s, film, "uhd")
				id, at := activeJobs(t, w.s, row)[0].ID, ms(w.clock.db.Add(time.Hour))
				w.exec(`UPDATE keep_jobs SET wait_until=?,due_at=? WHERE id=?`, at, at, id)
				w.exec(`UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, id)
				before, changes := must(w.s.Job(t.Context(), id)), 0
				defer w.s.OnChange(func(context.Context) { changes++ })()
				check(t, w.s.MoveProfiles(t.Context(), []ProfileMove{{From: "4K", To: "8K", Renamed: renamed}}))
				got, now := must(w.s.Job(t.Context(), id)), must(w.s.Get(t.Context(), row.ID))
				if goesOn := got.KeepRevision == now.Revision; now.Profile != "8K" || goesOn != renamed {
					t.Errorf("it goes on: %t, %+v", goesOn, got)
				}
				if renamed && !reflect.DeepEqual(got, before) {
					t.Errorf("it is %+v", got)
				}
				if !renamed && got.Status != JobRunning && got.Due(w.clock.db) != tc.due {
					t.Errorf("it is looked at %v", got.WaitUntil)
				}
				if woken := !renamed && tc.due && before.Status == JobParked; (changes != 0) != woken {
					t.Errorf("%d changes", changes)
				}
			})
		}
	}
}

// An upgrade is at work while it runs or is about to, or has an add of its own open, and never
// for what it waits for.
func TestWhichUpgradesAreAtWork(t *testing.T) {
	w, _ := newListWorld(t)
	film := must(w.s.add(t.Context(), Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, owner, "press"))
	id := activeJobs(t, w.s, film)[0].ID
	for _, tc := range []struct {
		set    string
		add    bool // it has one open
		atWork bool
	}{
		{`status='queued'`, false, true},
		{`status='running'`, false, true},
		{`status='waiting',outcome='waiting'`, false, false},
		{`status='waiting',outcome='waiting',reason='account-unreadable'`, false, false},
		{`status='waiting',outcome='waiting',wait_account_fp='a'`, false, false},
		{waitsForVersion, false, false},
		{`status='waiting',outcome='waiting'`, true, true},
		{`status='waiting',outcome='downloading'`, true, false},
		{`status='failed',outcome='no-release'`, false, false},
	} {
		w.exec(`UPDATE keep_jobs SET kind='upgrade',batch='',outcome='',reason='',wait_account_fp='',resume_release='',others_until=0 WHERE id=?`, id)
		w.exec(`DELETE FROM keep_dispatches`)
		if tc.add {
			w.exec(`INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,authorized_at,read_at,updated_at)
 VALUES('d','p','k','a','c','h','keep',?,?,?,'','','','sent',0,0,0)`, id, film.ID, int64(film.TitleKey))
		}
		w.exec(`UPDATE keep_jobs SET `+tc.set+` WHERE id=?`, id)
		if ids := must(w.s.readIDs(t.Context(), atWorkSQL)); len(ids) == 1 != tc.atWork {
			t.Errorf("%s, add %t: %v", strings.SplitN(tc.set, ",resume", 2)[0], tc.add, ids)
		}
	}
}
