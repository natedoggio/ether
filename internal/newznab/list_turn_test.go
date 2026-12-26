package newznab

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// Searches for the films of a long list take every turn of an indexer that states how much
// it answers in a day. A season has its two turns there within some minutes all the same,
// and the films go on.
func TestSeasonHasItsTurnBesideAList(t *testing.T) {
	for _, limit := range []int{1000, 2000, 5000, 10000, 20000} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := testConfig("https://site.invalid")
				cfg.Protocol = "torrent"
				m := NewManager(nil, []config.Indexer{cfg}, Options{})
				c := m.Clients()[0]
				p := c.hosts.pacer(c.fewPace())
				p.noteDailyLimit(limit)
				films := 0
				film := func() {
					ctx, release, err := c.keepAdmission(core.WithListSearch(keepCtx(t.Context())), cfg.URL, "hit")
					if err == nil {
						_ = ctx
						p.depart(time.Now())
						films++
						release()
					}
				}
				for range 600 { // the list has been at it for a while
					film()
					time.Sleep(time.Second)
				}
				began, waited := time.Now(), time.Duration(0)
				for seasons := 0; seasons < 5; {
					if turn := m.SeasonTurns(t.Context(), nil, true, false)[0]; turn.After > 0 {
						turn.Keep()
					} else {
						waited = max(waited, time.Since(began))
						p.depart(time.Now())
						p.depart(time.Now())
						p.noteFew()
						seasons, began = seasons+1, time.Now()
						time.Sleep(fewSpacing)
					}
					film()
					time.Sleep(time.Second)
					if time.Since(began) > time.Hour {
						t.Fatal("no season has its turn")
					}
				}
				if t.Logf("a season waited %s at most", waited); waited > 5*time.Minute {
					t.Errorf("a season waited %s", waited)
				}
				before := films
				for range 1200 {
					film()
					time.Sleep(time.Second)
				}
				if films == before {
					t.Error("the films do not go on")
				}
			})
		})
	}
}

// The searches for titles of lists go apart at one indexer, also when several begin at once.
func TestListSearchesGoApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &pacer{}
		var at []time.Duration
		start, done := time.Now(), make(chan time.Duration)
		p.noteList()
		for range 3 {
			go func() {
				if p.waitList(t.Context()) == nil {
					done <- time.Since(start)
				}
			}()
		}
		for range 3 {
			at = append(at, <-done)
		}
		if fmt.Sprint(at) != "[2s 4s 6s]" {
			t.Errorf("they begin after %v", at)
		}
	})
}
