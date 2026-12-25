package keep

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// What a person is told of a season that misses episodes (SeasonProgress.State),
// besides what it waits for (SeasonWaits*).
const (
	SeasonAdding    = "adding"    // a release is being got
	SeasonQueued    = "queued"    // it is about to be looked at
	SeasonElsewhere = "elsewhere" // what has no copy is not for this: a person's job or pick, a copy that was lost, another number
	SeasonOff       = "off"       // the show gets nothing by itself, or has left its lists
)

// SeasonProgress is how far a kept show has come with a season.
type SeasonProgress struct {
	Held, Wanted int // of its kept episodes, which are out, each in all its versions
	// State is why some still miss, "" when none does, and Until when that is
	// looked at again, zero if it is not known.
	State string
	Until time.Time
}

// seasonProgress is that of each season of which a kept show has an episode; none
// for a show nobody keeps, with the accounts in use by provider. It is read from what
// is there, so it is never behind.
func (s *Store) seasonProgress(ctx context.Context, show core.RatingKey, accounts map[string]string) (map[int]SeasonProgress, error) {
	if ok, err := s.applied(ctx, "keep", showPassStep, seasonTurnStep); err != nil || !ok {
		return nil, err
	}
	k, err := s.Find(ctx, show, ScopeShow, AutoSlot)
	if err != nil {
		if err == ErrNotFound {
			err = nil
		}
		return nil, err
	}
	p, err := s.showProgress(ctx, k.ID, accounts)
	if err != nil || p == nil {
		return nil, err
	}
	return p.seasons, nil
}

// showProgress is how far a kept show has come, nil for one nobody keeps.
type showProgress struct {
	show    showRow
	seasons map[int]SeasonProgress
	// warns are its episodes that warn and that nobody else keeps: any other has a
	// place of its own on the list.
	warns int
	// Of any episode: a copy is on no account in use and nothing puts it back by
	// itself (lossTurnSQL); one is on its way; a job is at work.
	lost, downloading, looking bool
	here                       bool // there is a copy of one, in any version (TitleRow.Plays)
}

// showProgress reads it. A copy counts that is on one of the accounts, which are the
// ones in use by provider.
func (s *Store) showProgress(ctx context.Context, id int64, accounts map[string]string) (*showProgress, error) {
	sh, err := s.readShow(ctx, id)
	if err != nil || !sh.kept {
		return nil, err
	}
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	all, out := &showProgress{show: sh}, map[int]SeasonProgress{}
	all.seasons = out
	there, args := copySQL(accounts)
	loss, another := `0`, `1=0`
	if known, err := s.lossesKnown(ctx); err != nil {
		return nil, err
	} else if known {
		loss, another = lossTurnSQL, anotherSQL
	}
	// What nothing wants is simply not there once its copy went.
	loss = fmt.Sprintf(`CASE WHEN %s THEN %d ELSE %s END`, titleRestsSQL("k.id"), lossRests, loss)
	// The episode of each keep that has no copy, also for one that is lost for good:
	// its season gets it another release.
	without := map[int64]int64{}
	by := showReason(sh.id)
	type episode struct {
		id, title, airs, hold                    int64
		season, held, copied, aired, loss, warns int
		other                                    bool
		protocol, file                           string
		at                                       JobOutcome
	}
	var episodes []episode
	var nzbs []int64
	if err := s.each(ctx, `SELECT m.season,vu.id,k.id,CASE WHEN b.hold_id IS NULL OR `+another+` THEN 0 ELSE 1 END,CASE WHEN b.hold_id IS NULL THEN 0 ELSE `+there+` END,m.airs_at,m.out,
 `+loss+`,CASE WHEN b.job_need<>'' AND NOT `+titleListedSQL("k.id")+` THEN 1 ELSE 0 END,COALESCE(j.kind,''),COALESCE(j.outcome,''),CASE WHEN j.id IS NULL THEN 0 ELSE 1 END,
 COALESCE(b.hold_id,0),b.file_path,COALESCE((SELECT h.protocol FROM keep_holds h WHERE h.id=b.hold_id),''),`+otherCopySQL+ofRowsSQL+`
 LEFT JOIN keep_jobs j ON j.keep_id=b.keep_id AND j.title_key=b.title_key AND j.status IN ('queued','running','waiting') AND j.binding_revision=b.revision`+inRowsWhere, func(rows *sql.Rows) error {
		var e episode
		var active int
		var j Job
		err := rows.Scan(&e.season, &e.id, &e.title, &e.held, &e.copied, &e.airs, &e.aired, &e.loss, &e.warns, &j.Kind, &j.Outcome, &active, &e.hold, &e.file, &e.protocol, &e.other)
		if e.other {
			e.held, e.copied, e.protocol = 0, 0, ""
		}
		e.at = JobNone
		if j.Status = JobQueued; active != 0 {
			_, e.at = jobOutcome(&j, 0)
		}
		if e.protocol == UsenetProtocol {
			nzbs = append(nzbs, e.hold)
		}
		episodes = append(episodes, e)
		return err
	}, append(args, sh.slot, by.Reason, by.Source, sh.id)...); err != nil {
		return nil, err
	}
	copies, err := s.nzbCopies(ctx, nzbs, accounts[UsenetProvider])
	if err != nil {
		return nil, err
	}
	// An episode counts once, in however many versions it is kept, and is held when all of
	// them have a copy.
	type title struct{ season, warns, out, lacks int }
	titles := map[int64]title{}
	for _, e := range episodes {
		of := titles[e.title]
		of.season, of.warns = e.season, max(of.warns, e.warns)
		unsure := false
		if e.protocol == UsenetProtocol { // each of its files is there or not
			e.copied = 0
			if c, ok := copies[e.hold][NZBItem(e.file)]; ok && c.unconfirmed {
				unsure = true // it is looked at again, and waits for that
				all.here = all.here || c.Moved
			} else if ok && !c.gone {
				e.copied = 2
			}
		}
		all.here = all.here || e.copied == 2
		all.downloading = all.downloading || e.at == JobDownloading || e.copied == 1
		gone := e.held != 0 && e.copied == 0 && e.at == JobNone && !unsure
		all.looking = all.looking || e.at == JobLooking || e.at == JobLookingAnother || gone && e.loss == lossTurn
		all.lost = all.lost || gone && e.loss < lossTurn
		if e.held != 0 || (Member{AirsAt: fromMS(e.airs), Out: e.aired != 0}).Aired(now) {
			of.out = 1
		}
		if e.copied != 2 {
			of.lacks = 1
		}
		if e.held == 0 {
			without[e.id] = e.title
		}
		titles[e.title] = of
	}
	for _, of := range titles {
		if all.warns += of.warns; of.out == 0 {
			continue
		}
		p := out[of.season]
		p.Wanted, p.Held = p.Wanted+1, p.Held+1-of.lacks
		out[of.season] = p
	}
	maps.DeleteFunc(without, func(_, title int64) bool { return titles[title].out == 0 })
	mine, err := s.Vacancies(ctx, slices.Collect(maps.Keys(without)))
	if err != nil {
		return nil, err
	}
	turn := map[int]bool{}
	for id := range mine {
		turn[titles[without[id]].season] = true
	}
	for n, p := range out {
		switch {
		case p.Held == p.Wanted:
		case sh.left || !sh.policy.Auto:
			p.State = SeasonOff
		case !turn[n]:
			p.State = SeasonElsewhere
		case n == 0:
			p.State = SeasonWaitsNothing
		default:
			p.State = SeasonQueued
		}
		out[n] = p
	}
	var rows []seasonState
	if err := s.each(ctx, `SELECT `+seasonColumns+` FROM keep_seasons WHERE show_key=?`, func(r *sql.Rows) error {
		st, err := scanSeason(r)
		rows = append(rows, st)
		return err
	}, sh.key); err != nil {
		return nil, err
	}
	for _, st := range rows {
		p := out[st.season]
		if p.State != SeasonQueued && p.State != SeasonElsewhere {
			continue
		}
		adding := false
		for _, l := range st.leads {
			on, err := s.leadAtWork(ctx, l)
			if err != nil {
				return nil, err
			}
			adding = adding || on
		}
		switch {
		case adding:
			p.State = SeasonAdding
		case p.State == SeasonQueued && st.waits != "" && st.waits != SeasonWaitsAdd && st.waits != SeasonWaitsLead && st.waits != SeasonWaitsSearch:
			p.State, p.Until = st.waits, st.lookAt
		}
		out[st.season] = p
	}
	return all, nil
}

// How an open loss goes on (lossTurnSQL).
const (
	lossTurn  = 2 // it has its turn, or is at work
	lossRests = 3 // it goes on by itself, later
)

// lossTurnSQL is that of the title of a binding b: 0 for none, and 1 for one that
// waits for a person. One that has waited long for an account goes on by itself.
var lossTurnSQL = `CASE WHEN ` + lossNeedSQL + ` NOT IN ('','` + string(JobWaitedTooLong) + `') THEN 1 ELSE COALESCE((SELECT CASE WHEN l.why='` + lossPick + `' THEN 1 WHEN COALESCE(l.due,0)=0 THEN 2 ELSE 3 END
 FROM keep_losses l WHERE l.keep_id=b.keep_id AND l.ended IS NULL AND l.why<>'` + lossBack + `'),0) END`

// otherCopySQL is whether the copy of a binding b is one of another episode than the one
// that the show's list, m, has at its key (Story.Other), and of none that the list has
// elsewhere, to whose place it is on its way. The title misses its own then, and nobody
// but a person gets it one. An id that is only missing in the list is that of its own
// provider.
const otherCopySQL = `CASE WHEN b.hold_id IS NOT NULL AND b.story<>'' AND b.story<>m.external_id
 AND (m.external_id<>'' OR b.story NOT LIKE ((SELECT sh.order_by FROM keep_titles sh WHERE sh.id=m.show_id)||':%'))
 AND NOT EXISTS(SELECT 1 FROM keep_members at WHERE at.show_id=m.show_id AND at.external_id=b.story) THEN 1 ELSE 0 END`

// copySQL is what there is of the hold of a binding b on the accounts in use: 2 for
// a copy, 1 for one on its way, else 0.
func copySQL(accounts map[string]string) (query string, args []any) {
	on := []string{`1=0`}
	for _, provider := range slices.Sorted(maps.Keys(accounts)) {
		on, args = append(on, `t.provider_id=? AND t.account_fp=?`), append(args, provider, accounts[provider])
	}
	return `COALESCE((SELECT MAX(CASE WHEN t.status IN ('` + string(RoutePresent) + `','` + string(RouteCached) + `') THEN 2 WHEN t.status='` + string(RoutePending) + `' THEN 1 ELSE 0 END)
 FROM keep_routes t WHERE t.hold_id=b.hold_id AND t.account_fp<>'' AND (` + strings.Join(on, " OR ") + `)),0)`, args
}

// ShowSum is what a kept show comes to on the list.
type ShowSum struct {
	Held, Wanted int // of its kept episodes, which are out
	Status       ListStatus
}

// sum is the one rule for it. An episode that misses a copy without a job is no
// problem: its season has its turn. One that warns is, or whose copy went and does
// not come back by itself.
func (p *showProgress) sum() ShowSum {
	var out ShowSum
	looking := p.looking
	for _, season := range p.seasons {
		out.Held, out.Wanted = out.Held+season.Held, out.Wanted+season.Wanted
		looking = looking || season.State == SeasonAdding || season.State == SeasonQueued
	}
	switch {
	case p.warns > 0 || p.lost:
		out.Status = StatusProblem
	case p.downloading:
		out.Status = StatusDownloading
	case looking:
		out.Status = StatusLooking
	case out.Held < out.Wanted || out.Wanted == 0:
		out.Status = StatusWaiting
	default:
		out.Status = StatusReady
	}
	return out
}
