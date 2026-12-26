package match

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// Every title of the household that no account takes now would search again in each look, and
// use up the indexers' day. So one question goes before each search: who takes what it could
// find. If nobody does, the title stands in line (keep.Job.Stand), and rests until an account
// takes what it needs and it is the first that this one may serve (Line). Both go by the same
// rule (whoseTurn). One that nobody waits for is searched for once a day besides, if it may be
// had without the download that it waits for (withoutADownload). All that is known of a wait is
// in the job's row, and all that is known of an account in memory and in Keep's own counts, so a
// restart or another leader costs nothing.

// ready are the accounts that take adds, each with whether it takes such an add now and else
// from when, in the owner's order. It goes by the accounts alone, and by nothing of a job.
func (p *pass) ready(ctx context.Context, need debrid.KeepNeed, now time.Time) (of []accountStand, err error) {
	var takers []string
	for _, a := range p.accounts {
		if takes(a) {
			takers = append(takers, a.CredentialFP)
		}
	}
	full, err := p.Store.FullAccounts(ctx, takers, now)
	if err != nil {
		return nil, err
	}
	for _, a := range p.accounts {
		if !takes(a) {
			continue
		}
		s := accountStand{a: a, is: isPaused, until: full[a.CredentialFP], why: core.ErrDownloadLimit}
		if p.AddIn != nil {
			if d := p.AddIn(ctx, a.ProviderID, need); d > 0 && now.Add(d).After(s.until) {
				s.until, s.why = now.Add(d), core.ErrWaitingForSlot
			}
		}
		if !s.until.After(now) {
			s.is = isFree
		}
		of = append(of, s)
	}
	return of, nil
}

// besides are those of the accounts that skip does not name.
func besides(of []accountStand, skip string) []accountStand {
	return slices.DeleteFunc(slices.Clone(of), func(s accountStand) bool { return keep.Skips(skip, s.a.Fingerprint) })
}

// serves reports whether one of the accounts takes an add now for a title that waits since then,
// and asks past those of skip.
func serves(of []accountStand, skip string, since time.Time) bool {
	i := whoseTurn(besides(of, skip), keep.Answered(skip), since)
	return i >= 0 && besides(of, skip)[i].is == isFree
}

// whoTakes is the account that takes such an add now, or that a title waits for which waits
// since then. ok is false if there is no account to ask.
func (p *pass) whoTakes(ctx context.Context, need debrid.KeepNeed, skip string, since time.Time) (at accountStand, ok bool, err error) {
	of, err := p.ready(ctx, need, p.now)
	if of = besides(of, skip); err != nil || len(of) == 0 {
		return at, false, err
	}
	i := whoseTurn(of, keep.Answered(skip) || p.job.WaitsForOthers() != (time.Time{}), since)
	if i < 0 { // once an account has answered it is the first that takes one
		first := slices.MinFunc(of, func(a, b accountStand) int { return a.until.Compare(b.until) }).until
		i = slices.IndexFunc(of, func(s accountStand) bool { return s.until.Equal(first) })
	}
	return of[i], true, nil
}

// needOfRank is what an account has to take for a title in line. A job of rank 1 is one that
// nobody waits for (keep.Job.Unattended), and it may download.
func (p *pass) needOfRank(rank int, need string) debrid.KeepNeed {
	return debrid.KeepNeed{Download: need == keep.NeedDownload, MayDownload: rank > 0 && p.downloads(), Unattended: rank > 0}
}

// lineLook is how often the leader asks who takes something while anybody is in line. An account
// that can be read again, or a play that ended, names no time.
const lineLook = 10 * time.Minute

// Line is the first title of the rank in line that an account takes now what it needs for
// (keep.LineFunc), but for those of had. While no account takes adds at all it is nobody. What the pass knows of the job
// before is not asked for.
func (p *pass) Line(ctx context.Context, rank int, had map[int64]bool) (first keep.Job, ok bool, in time.Duration, err error) {
	if p.invalid {
		return first, false, 0, nil
	}
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return first, false, 0, err
	}
	if p.load(ctx, now) != nil {
		return first, false, time.Minute, ctx.Err() // the accounts are not known now
	}
	for _, need := range []string{keep.NeedAdd, keep.NeedDownload} {
		// Only for a title that is in line: the question can cost an account a count.
		stand := sync.OnceValues(func() ([]accountStand, error) { return p.ready(ctx, p.needOfRank(rank, need), now) })
		var failed error
		j, found, passed, err := p.Store.FirstInLine(ctx, rank, need, had, func(skip string, since time.Time) bool {
			of, err := stand()
			if err != nil {
				failed = err
				return false
			}
			in = min(cmp.Or(in, lineLook), lineLook)
			for _, s := range besides(of, skip) {
				if d := s.until.Sub(now); s.is != isFree && (in == 0 || d < in) {
					in = d
				}
			}
			return serves(of, skip, since)
		})
		if err = cmp.Or(failed, err); err != nil {
			return first, false, 0, err
		}
		if passed { // that one waits as before, though it could be served
			in = min(cmp.Or(in, time.Minute), time.Minute)
		}
		if found && (!ok || j.Before(first)) {
			first, ok = j, true
		}
	}
	p.handed[rank] = first.ID // zero if there is none
	return first, ok, in, nil
}

// takeNow is which accounts take an add for j now, by what it may need.
func (p *pass) takeNow(ctx context.Context, j keep.Job) map[string][]accountStand {
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return nil
	}
	rank := 0
	if p.nobody {
		rank = 1
	}
	out := map[string][]accountStand{}
	for _, need := range []string{keep.NeedAdd, keep.NeedDownload} {
		if out[need], err = p.ready(ctx, p.needOfRank(rank, need), now); err != nil {
			return nil
		}
	}
	return out
}

// handsOut reports that the line would hand j out again at once, with the row that r writes
// after a search that sent nothing, for an account that took adds before the walk already. One
// that takes them only since then, or whose pause of this walk (said) is over, is worth a turn.
func (p *pass) handsOut(ctx context.Context, j keep.Job, r runner.Result, said map[string]time.Time) bool {
	now, err := p.Store.DatabaseTime(ctx)
	if err != nil {
		return false
	}
	of := p.takeNow(ctx, j)[r.WaitNeed]
	for _, s := range besides(of, r.WaitSkip) {
		at, paused := said[s.a.Fingerprint]
		if s.is == isFree && (paused && !at.After(now) || !slices.ContainsFunc(p.stood[r.WaitNeed], func(b accountStand) bool {
			return b.is == isFree && b.a.Fingerprint == s.a.Fingerprint
		})) {
			return false
		}
	}
	return serves(of, r.WaitSkip, p.waitsSince())
}

// rests reports that this step does not search, with what becomes of it then. What a season's
// job and one that puts a copy back search for is one release, and they end where others wait.
// An upgrade does so if every account is full. A title that there was nothing for waits for its
// next search, not for an account. And what may be had without an add is searched for: from
// Usenet, unless the last search left nothing to wait for but an account; and the torrent of a
// pick that an account has already. What goes by the answer of a round costs nobody anything.
func (p *pass) rests(ctx context.Context, t *core.Title) (r runner.Result, rests bool) {
	j := p.job
	need := j.Needs()
	if p.hunts(j, p.now) == takesAny {
		return r, false // whatever it waited for, another release may go now
	}
	if p.joins || j.Kind == keep.JobSeason || p.repairs || p.own != nil || j.Outcome == keep.JobNoRelease || need == "" && p.nzbs() || p.load(ctx, p.now) != nil {
		return r, false
	}
	if of, ok := keep.ParsePick(j.ResumeRelease); ok && j.Reason == keep.ReasonPicked && slices.ContainsFunc(p.accounts, func(a debrid.KeepInventory) bool { return len(a.Items[of.Content]) > 0 }) {
		return r, false
	}
	rank := 0
	if p.nobody {
		rank = 1
	}
	skip := j.WaitSkip
	if !j.WaitUntil.After(p.now) {
		skip = "" // its own time: the accounts that said no may take something that has come since
	}
	at, ok, err := p.whoTakes(ctx, p.needOfRank(rank, need), skip, p.waitsSince())
	if err != nil {
		return r, false
	}
	if !ok { // no account takes adds: it stands on, unless Usenet may have something by now
		if need == "" || p.nzbs() {
			return r, false
		}
		of := debrid.KeepInventory{ProviderID: j.WaitProviderID, Fingerprint: j.WaitAccountFP}
		r = runner.Result{Verdict: runner.Retry, Err: &core.SourceCooldownError{Until: p.now.Add(lineLook), Cause: core.ErrWaitingForSlot}, Rests: true}
		p.nameWait(&r, of, need, t.Released)
		return r, true
	}
	if at.is == isFree {
		if p.up != nil {
			return r, false
		}
		if p.handed[rank] == j.ID {
			return r, false // the line has just said so
		}
		// Nobody overtakes: not one that an account could serve as well.
		first, ok, _, err := p.Line(ctx, rank, nil)
		if err != nil || !ok {
			return r, false
		}
		if own := (keep.Job{ID: j.ID, WaitingSince: p.waitsSince()}); !first.Before(own) {
			return r, false
		}
	}
	if p.up != nil && errors.Is(at.why, core.ErrDownloadLimit) {
		return r, false
	}
	if at.is != isFree && p.nobody && j.OnItsDay(p.now) {
		if may, err := p.withoutADownload(ctx, skip); err != nil || may {
			return r, false
		}
	}
	if need == "" {
		need = keep.NeedAdd
	}
	r = runner.Result{Verdict: runner.Retry, Err: &core.SourceCooldownError{Until: at.until, Cause: at.why}, Rests: true, WaitSkip: skip, WaitEnds: j.WaitUntil}
	p.nameWait(&r, at.a, need, t.Released)
	return r, true
}

// withoutADownload reports whether a title that nobody waits for, and that no account takes now,
// waits for a download alone and may be had without one: an account takes an add that needs none
// and says itself what it holds cached, or there is Usenet. Then it is searched for on its day
// all the same. Not while an account cannot be read that may take it, or have it already.
func (p *pass) withoutADownload(ctx context.Context, skip string) (bool, error) {
	if slices.ContainsFunc(p.accounts, func(a debrid.KeepInventory) bool { return !a.NoAdds && (a.Left || a.Err != nil) }) {
		return false, nil
	}
	of, err := p.ready(ctx, debrid.KeepNeed{Unattended: true}, p.now)
	return slices.ContainsFunc(besides(of, skip), func(s accountStand) bool {
		return s.is == isFree && (p.nzbs() || debrid.KeepAnswersCached(s.a.Kind))
	}), err
}

// Takes is whoTakes for a title that nobody searched for yet, one that a list has begun or that a person
// wants.
func (s Sources) Takes(lists bool) keep.WhoTakes {
	return func(ctx context.Context, now time.Time) (until time.Time, usenet bool, err error) {
		p := s.newPass()
		if p.invalid {
			return until, false, nil
		}
		p.now = now
		if err = p.load(ctx, now); err != nil {
			return until, false, err
		}
		rank := 0
		if lists {
			rank = 1
		}
		at, ok, err := p.whoTakes(ctx, p.needOfRank(rank, keep.NeedAdd), "", now)
		if err != nil || ok && at.is == isFree {
			return time.Time{}, false, err
		}
		if !ok { // no account takes adds
			return now.Add(time.Minute), p.nzbs(), nil
		}
		return at.until, p.nzbs(), nil
	}
}
