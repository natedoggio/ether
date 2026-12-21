package debrid

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// heldAnswer is accountPacer.answer without the recency change. Every case
// of answer's rules (key checks, the stored row, a missing or failed read,
// the remembered answer's expiry and the reconciliation exception, with and
// without a database) gives the same answer from both, files aside.
func TestHeldAnswerMatchesAnswer(t *testing.T) {
	now := obsTime
	hash := testHash
	file := fileAnswerKey(hash, heldPath, heldSize, "1")
	type setup struct {
		db      bool           // the account has a database
		broken  bool           // its read fails (not a missing row)
		row     *learnedAnswer // stored for the key
		memory  *learnedAnswer // remembered for the key
		readKey answerKey
	}
	live := func(verdict string) *learnedAnswer {
		return &learnedAnswer{verdict: verdict, torrentID: "7", expires: now.Add(time.Hour), retryAfter: now.Add(time.Minute).Unix()}
	}
	stale := func(verdict string) *learnedAnswer {
		a := live(verdict)
		a.expires = now.Add(-time.Second)
		return a
	}
	key := answerKey{hash: hash}
	cases := map[string]setup{
		"empty hash":                            {db: true, row: live(answerBlockedHash), readKey: answerKey{}},
		"hash too long":                         {memory: live(answerCached), readKey: answerKey{hash: strings.Repeat("a", 129)}},
		"stored row":                            {db: true, row: live(answerBlockedHash), readKey: key},
		"stored row, uppercase key":             {db: true, row: live(answerTooLarge), readKey: answerKey{hash: strings.ToUpper(hash)}},
		"stored file row":                       {db: true, row: live(answerBlockedFile), readKey: file},
		"stored row over memory":                {db: true, row: live(answerCached), memory: live(answerBlockedHash), readKey: key},
		"stored row expired, memory too":        {db: true, row: stale(answerBlockedHash), memory: live(answerBlockedHash), readKey: key},
		"missing row, memory not reconcile":     {db: true, memory: live(answerCached), readKey: key},
		"missing row, memory reconcile":         {db: true, memory: live(answerReconcile), readKey: key},
		"missing row, memory reconcile wait":    {db: true, memory: live(answerReconcileWait), readKey: key},
		"missing row, memory reconcile expired": {db: true, memory: stale(answerReconcile), readKey: key},
		"read fails, memory":                    {db: true, broken: true, memory: live(answerBlockedHash), readKey: key},
		"read fails, memory expired":            {db: true, broken: true, memory: stale(answerBlockedHash), readKey: key},
		"no database, memory":                   {memory: live(answerTooLarge), readKey: key},
		"no database, memory expired":           {memory: stale(answerTooLarge), readKey: key},
		"no database, nothing":                  {readKey: key},
		"nothing at all":                        {db: true, readKey: key},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := &accountPacer{identity: "acct", now: func() time.Time { return now }}
			var db *sql.DB
			if c.db {
				db = store.OpenTest(t)
				p.answers = &answerStore{db: db}
			}
			stored := c.readKey
			stored.hash = strings.ToLower(stored.hash)
			if c.row != nil {
				if err := p.persistAnswer(context.Background(), db, stored, *c.row, ""); err != nil {
					t.Fatal(err)
				}
			}
			if c.memory != nil {
				p.mu.Lock()
				p.cacheAnswerLocked(stored, *c.memory, now)
				p.mu.Unlock()
			}
			if c.broken {
				db.Close()
			}
			got := heldAnswer(context.Background(), p, c.readKey, now)
			want := p.answer(context.Background(), c.readKey, now)
			want.files, got.files = nil, nil
			if got.verdict != want.verdict || got.torrentID != want.torrentID || !got.expires.Equal(want.expires) || got.retryAfter != want.retryAfter {
				t.Errorf("heldAnswer = %+v; answer = %+v", got, want)
			}
		})
	}
}

// At capacity, a read through heldAnswer leaves the remembered answers in
// their order: the next answer stored evicts the oldest, the one read
// included, as it would have without the read. (answer itself would have
// promoted it, so another one would go.)
func TestHeldAnswerLeavesOrder(t *testing.T) {
	p := &accountPacer{identity: "acct", now: func() time.Time { return obsTime }}
	p.mu.Lock()
	// Store answers until one no longer adds to the memory: it is full.
	for stored := 1; ; stored++ {
		p.cacheAnswerLocked(answerKey{hash: fmt.Sprintf("%040x", stored)}, learnedAnswer{verdict: answerBlockedHash, expires: obsTime.Add(time.Hour)}, obsTime)
		if p.learned.Len() < stored {
			break
		}
	}
	order := func() []answerKey {
		var out []answerKey
		for k := range p.learned.All() {
			out = append(out, k)
		}
		return out
	}
	before := order()
	p.mu.Unlock()

	oldest := before[len(before)-1]
	if a := heldAnswer(context.Background(), p, oldest, obsTime); a.verdict != answerBlockedHash {
		t.Fatalf("heldAnswer(oldest) = %+v", a)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if after := order(); len(after) != len(before) || after[0] != before[0] || after[len(after)-1] != oldest {
		t.Fatalf("order changed by the read")
	}
	p.cacheAnswerLocked(answerKey{hash: strings.Repeat("f", 40)}, learnedAnswer{verdict: answerCached, expires: obsTime.Add(time.Hour)}, obsTime)
	if p.learned.Contains(oldest) {
		t.Error("the answer read was promoted: another was evicted in its place")
	}
}

// An open at capacity leaves the account's remembered answers in their
// order, the item's own hash among them.
func TestOpenHeldLeavesAnswerOrder(t *testing.T) {
	for _, fx := range heldFixtures() {
		t.Run(fx.kind, func(t *testing.T) {
			s, e, _ := heldTestService(t, fx.kind, heldOnce(fx.allowed), fx.answers(heldScenario("ready"), "ready"), nil)
			if e.api == nil {
				t.Skip("no remembered answers on " + fx.kind)
			}
			filler := func(i int) answerKey {
				return answerKey{hash: fmt.Sprintf("%040x", i+1)}
			}
			remember := func(p *accountPacer, k answerKey) {
				p.cacheAnswerLocked(k, learnedAnswer{verdict: answerCached, torrentID: "7", expires: obsTime.Add(time.Hour)}, obsTime)
			}
			// The memory's capacity: where an answer stored no longer adds one.
			probe := &accountPacer{}
			capacity := 0
			for remember(probe, filler(capacity)); probe.learned.Len() > capacity; remember(probe, filler(capacity)) {
				capacity++
			}
			// Full, with the item's hash the oldest: promoting it would change
			// the order, and the next answer stored would evict another.
			e.api.mu.Lock()
			remember(e.api, answerKey{hash: testHash})
			for i := range capacity - 1 {
				remember(e.api, filler(i))
			}
			oldest, _, _ := e.api.learned.Oldest()
			full := e.api.learned.Len() == capacity
			e.api.mu.Unlock()
			if oldest != (answerKey{hash: testHash}) || !full {
				t.Fatalf("oldest remembered answer is %v, full %t", oldest, full)
			}
			before := heldSnapshot(s, e)
			rel, item := heldRelease()
			item.ProviderID, item.CredentialFP = e.config().ID, e.accountFP()
			if _, err := s.OpenHeld(t.Context(), rel, item); err != nil {
				t.Fatalf("OpenHeld: %v", err)
			}
			if after := heldSnapshot(s, e); after != before {
				t.Errorf("state changed:\n before %s\n after  %s", before, after)
			}
		})
	}
}
