package debrid

import (
	"sync"
	"time"
)

// KeepPast is what searches remember of an account without items (KeepInventory.Past): which
// of the torrents that are cached there a job is past, since their files gave it no copy. So a
// search that takes several steps goes on behind them. Nothing of it is written down. After a
// restart a search begins with its first release again, which costs some requests and no more.
type KeepPast struct {
	mu   sync.Mutex
	jobs map[int64]*keepPast
}

// keepPast is that of one job.
type keepPast struct {
	at time.Time       // it was last asked for or added to
	of map[string]bool // whether it is the wrong torrent, by what the look went by
}

// keepPastLife is how long a search that takes no step is remembered.
const keepPastLife = time.Hour

// keepPastMost is how many releases of one are, no fewer than a search can find.
const keepPastMost = 128

// Is reports whether the job is past the release as it was looked at, and if so whether that is
// the wrong torrent, whoever has it. look has all that the look goes by: what is corrected since
// is looked at again.
func (k *KeepPast) Is(job int64, look string, now time.Time) (past, wrong bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	p := k.jobs[job]
	if p == nil || now.Sub(p.at) >= keepPastLife {
		return false, false
	}
	p.at = now
	wrong, past = p.of[look]
	return past, wrong
}

// Add has the job past a release.
func (k *KeepPast) Add(job int64, look string, wrong bool, now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for id, p := range k.jobs {
		if now.Sub(p.at) >= keepPastLife {
			delete(k.jobs, id)
		}
	}
	if k.jobs == nil {
		k.jobs = map[int64]*keepPast{}
	}
	p := k.jobs[job]
	if p == nil || len(p.of) >= keepPastMost {
		p = &keepPast{of: map[string]bool{}}
		k.jobs[job] = p
	}
	p.at, p.of[look] = now, wrong
}

// End forgets the job: its search came to an end, and the next one begins anew.
func (k *KeepPast) End(job int64) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.jobs, job)
}
