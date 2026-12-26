package keep

import (
	"time"
)

// A job whose best release is on its way for another version of the title waits for that as
// for any download: it has the outcome of one, is not at work and has the looks of one. Each
// look is an ordinary step, which finds the copy, or that the add is still open, or neither,
// and then the release is a candidate like the others.
//
// OthersUntil is when all of that ends for the job. It is set at the first such wait and never
// moved. From then on what another version adds, and what an account goes on loading without
// an add of the job's own, is no reason to wait and nothing to choose. It has a column and no
// place in the resume record, for that is written anew in many places. A server from before it
// leaves the column alone.

const othersUntilStep = searchesStep

const othersUntilColumn = `
ALTER TABLE keep_jobs ADD COLUMN others_until BIGINT NOT NULL DEFAULT 0;`

// OthersWait is how long a job waits for the adds of other versions, all in all.
const OthersWait = 3 * 24 * time.Hour

// OthersOver reports whether the job waits for other versions no more.
func (j Job) OthersOver(now time.Time) bool {
	return !j.OthersUntil.IsZero() && !now.Before(j.OthersUntil)
}

// WaitsForVersion reports whether it does so now, if it has no add open itself. A Search takes
// its place.
func (j Job) WaitsForVersion(now time.Time) bool {
	return j.active() && j.Outcome == JobDownloading && j.OthersUntil.After(now)
}

// UpgradeHolds is for how long an upgrade holds out for the best that its search found,
// whatever keeps that from the title now. After it the best that can be had is taken.
const UpgradeHolds = 20 * time.Hour

// HoldsUntil is until when the upgrade j does that.
func (j Job) HoldsUntil() time.Time { return j.CreatedAt.Add(UpgradeHolds) }

// UpgradeUntil is when it is over without an add of its own: after a day, or once it waits for
// no other version.
func (j Job) UpgradeUntil() time.Time {
	if day := j.CreatedAt.Add(SeasonJobWait); day.After(j.OthersUntil) {
		return day
	}
	return j.OthersUntil
}

// UpgradeLook is when it is looked at again at the latest, whatever it waits for: when it holds
// out no more, and at its end.
func (j Job) UpgradeLook(now time.Time) time.Time {
	if until := j.HoldsUntil(); now.Before(until) {
		return until
	}
	return j.UpgradeUntil()
}
