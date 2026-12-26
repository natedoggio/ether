package debrid

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"time"
)

// keepSaid is what the service of an account without items said last of one torrent, whoever
// asked: a reading, a search or Play. It is a hint, as all of the account's memory is
// (keepKnown), and gone with a restart: only a reading decides about a copy. A search goes by
// it for a while instead of asking again, and a reading takes from here that somebody else got
// a yes since its last no.
type keepSaid struct {
	at        time.Time // of the last question
	is, known bool      // its answer, and whether there was one
	yes       time.Time // of the last yes
}

// keepSaidLife is how long a search goes by what was said.
const keepSaidLife = 10 * time.Minute

// keepSaidMax bounds what is remembered of one account.
const keepSaidMax = 4 * keepChangesMax

// hear takes the answers to a question for torrents. One of them that said does not have got
// none.
func (k *keepKnown) hear(hashes []string, said map[string]bool, now time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.said == nil {
		k.said = map[string]keepSaid{}
	}
	for _, hash := range hashes {
		s := k.said[hash]
		s.at = now
		if s.is, s.known = said[hash]; s.is {
			s.yes = now
		}
		k.said[hash] = s
	}
	if len(k.said) > keepSaidMax {
		// More than there is to spare, or each question would sort them. What never had a yes
		// is no copy, and goes first.
		oldest := slices.SortedFunc(maps.Keys(k.said), func(a, b string) int {
			x, y := k.said[a], k.said[b]
			return cmp.Or(x.yes.Compare(y.yes), x.at.Compare(y.at))
		})
		for _, hash := range oldest[:len(oldest)-keepSaidMax*3/4] {
			delete(k.said, hash)
		}
	}
}

// hearFiles takes what came of a read of the files of a torrent, which only a cached one has.
func (k *keepKnown) hearFiles(hash string, err error, now time.Time) {
	if err == nil || errors.Is(err, errKeepItemGone) {
		k.hear([]string{hash}, map[string]bool{hash: err == nil}, now)
	}
}

// saidLately is what was said lately of torrents (keepSaidLife), and which of them nobody
// asked for in that time.
func (k *keepKnown) saidLately(hashes []string, now time.Time) (said map[string]bool, left []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	said = map[string]bool{}
	for _, hash := range hashes {
		switch s := k.said[hash]; {
		case now.Sub(s.at) >= keepSaidLife:
			left = append(left, hash)
		case s.known:
			said[hash] = s.is
		}
	}
	return said, left
}

// saidYes is when the service last said yes of a torrent, as far as is known.
func (k *keepKnown) saidYes(hash string) time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.said[hash].yes
}
