package usenet

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// copyStore is one provider of a copy check test.
type copyStore struct {
	has      []string // articles with a body
	claims   []string // articles STAT answers for although the body is gone
	fail     *nntptest.Fault
	locked   bool // login refused
	backbone string
	backfill bool
	doubted  bool // playback caught it claiming missing bodies
	// failOn limits fail to one article.
	failOn string
	// raw are articles whose body is not plain yEnc.
	raw map[string]string
	// lost breaks a connection off, see lostConn.
	lost *lostConn
	// fault answers the nth request of its kind for an article, from 1.
	fault func(cmd, id string, nth int) *nntptest.Fault
	conns int // of the account, default 8
}

// lostConn is a provider that answers only so many of the article commands
// sent at once: bundle of several of them, single of one. The connection then
// reports err. It needs no clock: a silent provider is one whose reply runs
// into the deadline.
type lostConn struct {
	bundle, single int
	err            error
}

const answersAll = 1 << 20

type lossyConn struct {
	net.Conn
	loss *lostConn
	left int // replies to come, -1: no article command is open
}

func (c *lossyConn) Write(b []byte) (int, error) {
	c.left = -1
	lines := bytes.SplitAfter(b, []byte("\r\n"))
	if !bytes.HasPrefix(b, []byte("STAT ")) && !bytes.HasPrefix(b, []byte("BODY ")) {
		return c.Conn.Write(b)
	}
	lines = lines[:len(lines)-1]
	if c.left = c.loss.single; len(lines) > 1 {
		c.left = c.loss.bundle
	}
	if c.left >= len(lines) {
		c.left = -1
		return c.Conn.Write(b)
	}
	if c.left > 0 {
		if _, err := c.Conn.Write(bytes.Join(lines[:c.left], nil)); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (c *lossyConn) Read(b []byte) (int, error) {
	if c.left == 0 {
		return 0, c.loss.err
	}
	n, err := c.Conn.Read(b)
	if c.left > 0 {
		c.left -= bytes.Count(b[:n], []byte("\n"))
	}
	return n, err
}

// uuBody is an article that is not yEnc.
const uuBody = "begin 644 f.bin\nI<&%Y;&]A9\"!O9B!A;B!A<G1I8VQE('!O<W1E9\"!W:71H;W5T('E%;F,`\n`\nend"

// copyLog records what a provider was asked ("STAT id", "BODY id").
type copyLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *copyLog) asked(prefix string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, s := range l.seen {
		if strings.HasPrefix(s, prefix) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

// copyFetcher starts a server per store. hook, when set, sees each article
// command before it is answered.
func copyFetcher(t *testing.T, stores []copyStore, hook func(f *Fetcher, cmd string)) (*Fetcher, []*copyLog) {
	t.Helper()
	var f *Fetcher
	logs := make([]*copyLog, len(stores))
	providers := make([]config.UsenetProvider, len(stores))
	lossy := map[string]*lostConn{}
	for i, st := range stores {
		o := nntptest.Options{}
		if st.locked {
			o.Username, o.Password = "u", "right"
		}
		s := nntptest.Start(t, o)
		for _, id := range slices.Concat(st.has, st.claims) {
			addSeg(t, s, id, []byte("payload of "+id))
		}
		for id, body := range st.raw {
			s.AddArticle(id, []byte(body))
		}
		if st.lost != nil {
			lossy[s.Addr()] = st.lost
		}
		log := &copyLog{}
		logs[i] = log
		s.SetFault(func(cmd, arg string) nntptest.Fault {
			if cmd != "STAT" && cmd != "BODY" {
				return nntptest.Fault{}
			}
			log.mu.Lock()
			log.seen = append(log.seen, cmd+" "+arg)
			nth := 0
			for _, s := range log.seen {
				if s == cmd+" "+arg {
					nth++
				}
			}
			log.mu.Unlock()
			if hook != nil {
				hook(f, cmd)
			}
			if st.fail != nil && (st.failOn == "" || st.failOn == arg) {
				return *st.fail
			}
			if st.fault != nil {
				if f := st.fault(cmd, arg, nth); f != nil {
					return *f
				}
			}
			if cmd == "BODY" && slices.Contains(st.claims, arg) {
				return nntptest.Fault{Code: 451, Text: "taken down"}
			}
			return nntptest.Fault{}
		})
		p := s.Provider(fmt.Sprintf("p%d", i), cmp.Or(st.conns, 8))
		p.Priority, p.Backbone, p.Backfill = i, st.backbone, st.backfill
		if st.locked {
			p.Password = "wrong"
		}
		providers[i] = p
	}
	f = newFetcher(t, providers, Options{MinIdle: -1, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, network, addr)
		if loss := lossy[addr]; loss != nil && err == nil {
			conn = &lossyConn{Conn: conn, loss: loss, left: -1}
		}
		return conn, err
	}})
	f.copyWait = noCopyWait
	for i, st := range stores {
		p := poolFor(t, f, fmt.Sprintf("p%d", i))
		if st.locked {
			_, _ = p.stat(t.Context(), "<login@x>")
			if p.brk.authDisabled() == nil {
				t.Fatalf("provider %d is not locked out", i)
			}
		}
		for n := 0; st.doubted && n < statTrustMinSamples; n++ {
			id := fmt.Sprintf("<doubt%d@x>", n)
			p.statTrust.noteStatPresent(id)
			p.statTrust.noteBodyOutcome(id, false)
		}
	}
	return f, logs
}

func noCopyWait(context.Context, time.Time) error { return nil }

func copyArticles(ids ...string) []core.CopyArticle {
	out := make([]core.CopyArticle, len(ids))
	for i, id := range ids {
		out[i].IDs = strings.Split(id, "|") // reposts of one article
	}
	return out
}

func numbered(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%d@x", prefix, i)
	}
	return out
}

// An article is there when one provider really has it, and missing only when
// every enabled provider said so. Whatever keeps a provider from saying so
// leaves the miss unclear, and never turns into an answer.
func TestCopyCheckVerdict(t *testing.T) {
	all := []string{"a@x", "b@x", "c@x"}
	noB := []string{"a@x", "c@x"}
	throttled := &nntptest.Fault{Code: 502, Text: "download quota used up, retry after 600 seconds"}
	quota := core.WithBackgroundBudget(t.Context(), func(context.Context, string, string, int64) error { return core.ErrBudgetExhausted })
	for _, tc := range []struct {
		name    string
		stores  []copyStore
		check   []string // default a, b, c; "|" separates reposts
		every   bool
		body    bool // the caller wants a body read of b
		damaged bool // it is there, and nobody can read it
		ctx     context.Context
		want    core.CopyVerdict
		missing int
		why     error
		// silent lists providers that must not be asked for any article,
		// bodies those that must be asked for b's body.
		silent, bodies []int
	}{
		{name: "all there", stores: []copyStore{{has: all}, {has: all}}, want: core.CopyOK, silent: []int{1}},
		{name: "a hole in the middle", stores: []copyStore{{has: noB}, {has: noB}}, want: core.CopyMissing, missing: 1},
		{name: "a hole one provider fills", stores: []copyStore{{has: noB}, {has: all}}, want: core.CopyOK, bodies: []int{1}},
		{name: "a hole only a backup account fills", stores: []copyStore{{has: noB}, {has: all, backfill: true}}, want: core.CopyOK, bodies: []int{1}},
		{name: "a contradicted claim without a body", stores: []copyStore{{has: noB}, {has: noB, claims: []string{"b@x"}}}, want: core.CopyMissing, missing: 1, bodies: []int{1}},
		{name: "a doubted provider alone, claim without a body", stores: []copyStore{{has: noB, claims: []string{"b@x"}, doubted: true}}, want: core.CopyMissing, missing: 1, bodies: []int{0}},
		{name: "a body read finds a false claim", stores: []copyStore{{has: noB, claims: []string{"b@x"}}, {has: noB}}, body: true, want: core.CopyMissing, missing: 1, bodies: []int{0}},
		{name: "a body read finds a false claim, another has it", stores: []copyStore{{has: noB, claims: []string{"b@x"}}, {has: all}}, body: true, want: core.CopyOK, bodies: []int{0, 1}},

		{name: "a body only playback's decoder reads", stores: []copyStore{{has: noB, raw: map[string]string{"b@x": uuBody}}}, body: true, want: core.CopyOK},
		{name: "a body behind a long preamble", stores: []copyStore{{has: noB, raw: map[string]string{"b@x": strings.Repeat("comment\n", 40) + uuBody}}}, body: true, want: core.CopyOK},
		{name: "a body nobody can read", stores: []copyStore{{has: noB, raw: map[string]string{"b@x": "nothing"}}}, body: true, want: core.CopyMissing, missing: 1, damaged: true, bodies: []int{0}},
		{name: "one garbles it, and the other lacks it", stores: []copyStore{{has: noB, raw: map[string]string{"b@x": "nothing"}}, {has: noB}}, body: true, want: core.CopyMissing, missing: 1, damaged: true, bodies: []int{0}},
		{name: "a body only one of two on a backbone garbles", stores: []copyStore{{has: noB, backbone: "one", raw: map[string]string{"b@x": "nothing"}}, {has: all, backbone: "one"}}, body: true, want: core.CopyOK, bodies: []int{0, 1}},

		{name: "locked out, all there", stores: []copyStore{{has: all}, {locked: true}}, want: core.CopyOK},
		{name: "locked out", stores: []copyStore{{has: noB}, {locked: true}}, want: core.CopyUnclear, why: ErrProviderDisabled},
		{name: "locked out on the same backbone", stores: []copyStore{{has: noB, backbone: "one"}, {locked: true, backbone: "one"}}, want: core.CopyUnclear, why: ErrProviderDisabled},
		{name: "out of quota", stores: []copyStore{{has: noB}, {fail: throttled}}, want: core.CopyUnclear, why: ErrProviderBackoff},
		{name: "too slow", stores: []copyStore{{has: noB}, {lost: &lostConn{err: os.ErrDeadlineExceeded}}}, want: core.CopyUnclear, why: os.ErrDeadlineExceeded},
		{name: "says no, then is out of quota", stores: []copyStore{{has: noB, fail: throttled, failOn: "c@x"}, {has: noB}}, want: core.CopyUnclear, why: ErrProviderBackoff},
		{name: "says no, then loses the connection", stores: []copyStore{{has: noB, fail: &nntptest.Fault{Drop: true}, failOn: "c@x"}, {has: noB}}, want: core.CopyUnclear},
		{name: "says no for its backbone, then is out of quota", stores: []copyStore{{has: noB, backbone: "one", fail: throttled, failOn: "c@x"}, {has: all, backbone: "one"}, {has: noB}}, want: core.CopyOK},
		{name: "connection lost", stores: []copyStore{{has: noB}, {fail: &nntptest.Fault{Drop: true}}}, want: core.CopyUnclear},
		{name: "the first provider fails, the second lacks it", stores: []copyStore{{fail: &nntptest.Fault{Drop: true}}, {has: noB}}, want: core.CopyUnclear},
		{name: "the first provider fails, the second has all", stores: []copyStore{{fail: &nntptest.Fault{Drop: true}}, {has: all}}, want: core.CopyOK},
		{name: "own allowance used up", stores: []copyStore{{has: noB}, {has: all}}, ctx: quota, want: core.CopyUnclear, why: core.ErrBudgetExhausted},
		{name: "no provider", want: core.CopyUnclear, why: ErrNoProviders},

		{name: "two on one backbone", stores: []copyStore{{has: noB, backbone: "one"}, {has: all, backbone: "One "}}, want: core.CopyMissing, missing: 1, silent: []int{1}},
		{name: "a hole decides before the rest is asked for", check: []string{"gone@x", "a@x", "b@x", "c@x"}, stores: []copyStore{{has: all, conns: 1, backbone: "one"}, {has: all, backbone: "one"}}, want: core.CopyMissing, missing: 0, silent: []int{1}},
		{name: "two on one backbone, every provider", stores: []copyStore{{has: noB, backbone: "one"}, {has: all, backbone: "one"}}, every: true, want: core.CopyOK, bodies: []int{1}},
		{name: "two on one backbone lack it, every provider", stores: []copyStore{{has: noB, backbone: "one"}, {has: noB, backbone: "one"}}, every: true, want: core.CopyMissing, missing: 1},

		{name: "a repost fills the hole", check: []string{"a@x", "gone@x|b@x", "c@x"}, stores: []copyStore{{has: all}}, want: core.CopyOK},
		{name: "the repost is gone too", check: []string{"a@x", "gone@x|gone2@x", "c@x"}, stores: []copyStore{{has: all}, {has: all}}, want: core.CopyMissing, missing: 1},
		{name: "the repost is gone, the original unclear", check: []string{"a@x", "gone@x|gone2@x", "c@x"}, stores: []copyStore{{has: all}, {locked: true}}, want: core.CopyUnclear},
		{name: "a message-ID no provider can be asked for", check: []string{"a@x", "b x@x"}, stores: []copyStore{{has: all}}, want: core.CopyUnclear, why: core.ErrCopyArticleUnusable},
		{name: "a repost no provider can be asked for", check: []string{"a@x", "b x@x|gone@x"}, stores: []copyStore{{has: all}}, want: core.CopyUnclear, why: core.ErrCopyArticleUnusable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, logs := copyFetcher(t, tc.stores, nil)
			check := core.CopyCheck{Articles: copyArticles(cmpOr(tc.check, all)...), EveryProvider: tc.every}
			check.Articles[1].Body = tc.body
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			got := f.CheckCopy(ctx, check)
			want := -1
			if tc.want == core.CopyMissing {
				want = tc.missing
			}
			if got.Verdict != tc.want || got.Missing != want || got.Providers != f.ProviderSet() {
				t.Fatalf("got %v, article %d (%v), want %v, article %d", got.Verdict, got.Missing, got.Why, tc.want, want)
			}
			if got.Damaged != tc.damaged {
				t.Errorf("damaged: %t", got.Damaged)
			}
			if (got.Why != nil) != (tc.want == core.CopyUnclear) || tc.why != nil && !errors.Is(got.Why, tc.why) {
				t.Fatalf("why = %v, want %v", got.Why, tc.why)
			}
			for _, i := range tc.silent {
				if asked := logs[i].asked(""); len(asked) > 0 {
					t.Errorf("provider %d was asked %v", i, asked)
				}
			}
			for _, i := range tc.bodies {
				if !slices.Contains(logs[i].asked("BODY"), "BODY b@x") {
					t.Errorf("provider %d was not asked for the body", i)
				}
			}
		})
	}
}

func cmpOr(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

// A check that stops early has proven nothing, however much was there.
func TestCopyCheckInterrupted(t *testing.T) {
	ids := numbered("a", 3*copyCheckWindow)
	for _, tc := range []struct {
		name string
		// run changes the check before it starts or from the first command on.
		run  func(check *core.CopyCheck, cancel func()) (hook func(f *Fetcher, cmd string))
		why  error
		none bool // no article may be asked for
	}{
		{name: "cancelled before", why: context.Canceled, none: true, run: func(_ *core.CopyCheck, cancel func()) func(*Fetcher, string) {
			cancel()
			return nil
		}},
		{name: "cancelled during", why: context.Canceled, run: func(_ *core.CopyCheck, cancel func()) func(*Fetcher, string) {
			return func(*Fetcher, string) { cancel() }
		}},
		{name: "something plays already", why: core.ErrBudgetExhausted, none: true, run: func(c *core.CopyCheck, _ func()) func(*Fetcher, string) {
			c.Playing = func() bool { return true }
			return nil
		}},
		{name: "Play starts", why: core.ErrBudgetExhausted, run: func(c *core.CopyCheck, _ func()) func(*Fetcher, string) {
			batches := 0
			c.Playing = func() bool { batches++; return batches > copyCheckConns }
			return nil
		}},
		{name: "Play starts, one by one", why: core.ErrBudgetExhausted, run: func(c *core.CopyCheck, _ func()) func(*Fetcher, string) {
			requests := 0
			c.Playing = func() bool { requests++; return requests > 9 }
			return nil
		}},
		{name: "a provider is added", why: ErrPoolClosed, run: func(*core.CopyCheck, func()) func(*Fetcher, string) {
			var once sync.Once
			return func(f *Fetcher, _ string) {
				once.Do(func() {
					f.Update([]config.UsenetProvider{f.pools[0].cfg, {ID: "new", Host: "news.new.example", Enabled: true, Connections: 1, Backfill: true}})
				})
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			check := core.CopyCheck{Articles: copyArticles(ids...)}
			f, logs := copyFetcher(t, []copyStore{{has: ids}}, tc.run(&check, cancel))
			if tc.name == "Play starts, one by one" {
				f.pools[0].statLimiter.learned = 1
			}
			got := f.CheckCopy(ctx, check)
			if got.Verdict != core.CopyUnclear || got.Missing != -1 || !errors.Is(got.Why, tc.why) {
				t.Fatalf("got %+v, want unclear: %v", got, tc.why)
			}
			if tc.none && (got.Asked != 0 || len(logs[0].asked("")) != 0) {
				t.Fatalf("asked %d articles", got.Asked)
			}
			if tc.name == "Play starts" && len(logs[0].asked("STAT")) > copyCheckWindow {
				t.Fatalf("%d articles asked after Play started", len(logs[0].asked("STAT")))
			}
			if tc.name == "Play starts, one by one" && len(logs[0].asked("STAT")) != 9 {
				t.Fatalf("%d articles asked, want the 9 before Play started", len(logs[0].asked("STAT")))
			}
		})
	}
}

// The provider that says "no" soonest goes first, doubted ones after trusted
// ones, and a backup account never before a primary one.
func TestCopyCheckOrder(t *testing.T) {
	type provider struct {
		id       string
		missing  time.Duration // 0: not timed yet
		doubted  bool
		backfill bool
	}
	for _, tc := range []struct {
		name string
		in   []provider // in configured order
		want string
	}{
		{"not timed: as configured", []provider{{id: "a"}, {id: "b"}, {id: "c"}}, "a b c"},
		{"the soonest no first", []provider{{id: "a", missing: 600 * time.Millisecond}, {id: "b", missing: 5 * time.Millisecond}}, "b a"},
		{"one not timed yet goes first", []provider{{id: "a", missing: 600 * time.Millisecond}, {id: "b"}, {id: "c", missing: time.Millisecond}}, "b c a"},
		{"doubted after trusted", []provider{{id: "a", missing: time.Millisecond, doubted: true}, {id: "b", missing: time.Second}}, "b a"},
		{"a backup account after a slow primary", []provider{{id: "a", missing: time.Millisecond, backfill: true}, {id: "b", missing: time.Second}}, "b a"},
		{"a backup account after a doubted primary", []provider{{id: "a", backfill: true}, {id: "b", missing: time.Second, doubted: true}}, "b a"},
		{"doubted backup last", []provider{{id: "a", backfill: true, doubted: true}, {id: "b", backfill: true, missing: time.Second}, {id: "c"}}, "c b a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var providers []config.UsenetProvider
			for i, p := range tc.in {
				providers = append(providers, config.UsenetProvider{ID: p.id, Host: p.id + ".example", Port: 119, Connections: 4, Enabled: true, Priority: i, Backfill: p.backfill})
			}
			f := newFetcher(t, providers, Options{})
			c := newCopyCheck(core.CopyCheck{}, f.pools)
			for _, p := range tc.in {
				q := poolFor(t, f, p.id)
				c.doubt[q] = p.doubted
				if p.missing > 0 {
					q.missing.add(p.missing)
				}
			}
			var got []string
			for _, p := range c.order() {
				got = append(got, p.cfg.ID)
			}
			if strings.Join(got, " ") != tc.want {
				t.Fatalf("order %v, want %s", got, tc.want)
			}
		})
	}
}

// Claims of the only provider that carries a post are read until enough of
// them held, then one a window; the first false one brings the reading back.
func TestCopyCheckReadsClaimsWithinBounds(t *testing.T) {
	ids := numbered("a", 5*copyCheckWindow)
	for _, tc := range []struct {
		name  string
		false int // claims without a body, at the end
		third []string
		want  core.CopyVerdict
	}{
		{"every claim holds", 0, nil, core.CopyOK},
		{"the last windows are gone", 2 * copyCheckWindow, nil, core.CopyMissing},
		{"a backup account has the last windows", 2 * copyCheckWindow, ids, core.CopyOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			real := len(ids) - tc.false
			stores := []copyStore{{}, {has: ids[:real], claims: ids[real:]}}
			if tc.third != nil {
				stores = append(stores, copyStore{has: tc.third, backfill: true})
			}
			f, logs := copyFetcher(t, stores, nil)
			poolFor(t, f, "p1").missing.add(time.Hour) // known to say "no" late, so asked last
			got := f.CheckCopy(t.Context(), core.CopyCheck{Articles: copyArticles(ids...)})
			if got.Verdict != tc.want || tc.want == core.CopyMissing && got.Missing < real {
				t.Fatalf("got %+v, want %v", got, tc.want)
			}
			if tc.third != nil {
				// Each false claim was read and went on to the third provider.
				if n := len(logs[2].asked("STAT")); n != tc.false {
					t.Fatalf("the third provider was asked for %d articles, want %d", n, tc.false)
				}
				return
			}
			if n := len(logs[1].asked("BODY")); n < copyClaimsHeld || n > copyClaimsHeld+2*len(ids)/copyCheckWindow+copyCheckConns {
				t.Fatalf("%d bodies read for %d claims", n, len(ids))
			}
		})
	}
}

// The check leaves at least one connection of an account to playback, uses
// four at most, and one on an account that has no more.
func TestCopyCheckConnections(t *testing.T) {
	ids := numbered("a", 4*copyCheckWindow)
	for _, tc := range []struct{ account, most int }{{1, 1}, {2, 1}, {3, 2}, {5, 4}, {40, 4}} {
		s := nntptest.Start(t, nntptest.Options{})
		for _, id := range ids {
			addSeg(t, s, id, []byte("x"))
		}
		f := newFetcher(t, []config.UsenetProvider{s.Provider("only", tc.account)}, Options{MinIdle: -1, KeepAlive: -1})
		if got := f.CheckCopy(t.Context(), core.CopyCheck{Articles: copyArticles(ids...)}); got.Verdict != core.CopyOK {
			t.Fatalf("%d connections: %+v", tc.account, got)
		}
		if got := s.Stats().MaxActive; got > tc.most {
			t.Errorf("%d connections: the check used %d, want at most %d", tc.account, got, tc.most)
		}
	}
}

// A post that is gone everywhere costs one "no" of the slow provider, not one
// for each article the fast one lacks.
func TestCopyCheckAsksTheNextProviderThinly(t *testing.T) {
	ids := numbered("a", 2*copyCheckWindow)
	f, logs := copyFetcher(t, []copyStore{{}, {}}, nil)
	got := f.CheckCopy(t.Context(), core.CopyCheck{Articles: copyArticles(ids...)})
	if got.Verdict != core.CopyMissing {
		t.Fatalf("got %+v", got)
	}
	if n := len(logs[1].asked("STAT")); n > copyCheckConns {
		t.Fatalf("the second provider was asked for %d articles", n)
	}
}

// Playback asks the same providers for the same articles, and gets the same
// answers, whether or not a copy check ran just before. The expected requests
// are those of the unchanged playback path without any copy check.
func TestCopyCheckLeavesPlaybackAlone(t *testing.T) {
	stores := []copyStore{
		{has: []string{"a@x", "c@x"}, backbone: "one"},
		{has: []string{"a@x", "b@x", "c@x"}, claims: []string{"d@x"}},
		{has: []string{"a@x", "b@x", "c@x", "d@x"}, backbone: "one"},
		{has: []string{"e@x"}, backfill: true},
	}
	ids := []string{"a@x", "b@x", "c@x", "d@x", "e@x", "gone@x"}
	present := map[string]bool{"a@x": true, "b@x": true, "c@x": true, "d@x": true, "e@x": true, "gone@x": false}
	wantStat := []string{
		"STAT a@x STAT b@x STAT c@x STAT d@x STAT e@x STAT gone@x",
		"STAT b@x STAT d@x STAT e@x STAT gone@x",
		"",
		"STAT e@x STAT gone@x",
	}
	wantBody := []string{
		"BODY a@x BODY c@x",
		"BODY b@x BODY d@x",
		"",
		"BODY d@x BODY e@x",
	}
	for _, tc := range []struct {
		name  string
		check *core.CopyCheck
	}{
		{"no check", nil},
		{"after a check", &core.CopyCheck{Articles: copyArticles(ids[:5]...)}},
		{"after a check of every provider", &core.CopyCheck{Articles: copyArticles(ids[:5]...), EveryProvider: true}},
		{"after a check that found a miss", &core.CopyCheck{Articles: copyArticles(ids...), EveryProvider: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, logs := copyFetcher(t, stores, nil)
			rotation := f.rr.Load()
			if tc.check != nil {
				if got := f.CheckCopy(t.Context(), *tc.check); got.Verdict == core.CopyUnclear {
					t.Fatalf("the check itself: %+v", got)
				}
			}
			if f.rr.Load() != rotation {
				t.Error("the check moved the tier rotation")
			}
			for _, p := range f.pools {
				untouched(t, p)
				if len(p.statTrust.items) != 0 || p.fetching != (ewma{}) {
					t.Errorf("%s: the check left a body time or a STAT claim", p.cfg.ID)
				}
			}
			for _, l := range logs {
				l.seen = nil
			}
			if got := statVerdicts(t, t.Context(), f, ids); !maps.Equal(got, present) {
				t.Errorf("STAT answers %v, want %v", got, present)
			}
			for i, l := range logs {
				if got := strings.Join(l.asked("STAT"), " "); got != wantStat[i] {
					t.Errorf("provider %d was asked %q, want %q", i, got, wantStat[i])
				}
				l.seen = nil
			}
			for _, id := range ids {
				_, err := f.Body(t.Context(), id, nil, core.PriorityLive)
				if gone := id == "gone@x" || id == "d@x"; errors.Is(err, core.ErrArticleMissing) != gone {
					t.Errorf("Body(%s) = %v", id, err)
				}
			}
			for i, l := range logs {
				if got := strings.Join(l.asked("BODY"), " "); got != wantBody[i] {
					t.Errorf("provider %d was asked %q, want %q", i, got, wantBody[i])
				}
			}
		})
	}
}

// The set names each account's store, so losing one of two on a backbone
// changes it; how an account is reached does not.
func TestProviderSetNamesEveryProvider(t *testing.T) {
	a := config.UsenetProvider{ID: "a", Host: "news.a.example", Port: 563, Username: "u", Password: "p", Backbone: "one", Enabled: true}
	b := config.UsenetProvider{ID: "b", Host: "news.b.example", Port: 563, Backbone: "one", Enabled: true}
	base := ProviderSet([]config.UsenetProvider{a, b})
	with := func(f func(*config.UsenetProvider)) []config.UsenetProvider {
		c := b
		f(&c)
		return []config.UsenetProvider{a, c}
	}
	for _, tc := range []struct {
		name      string
		providers []config.UsenetProvider
		same      bool
	}{
		{"reordered", []config.UsenetProvider{b, a}, true},
		{"port, credentials, connections", with(func(p *config.UsenetProvider) { p.Port, p.Username, p.Password, p.Connections = 1, "x", "y", 9 }), true},
		{"name, id, priority", with(func(p *config.UsenetProvider) { p.ID, p.Name, p.Priority = "z", "Z", 7 }), true},
		{"case and spaces", with(func(p *config.UsenetProvider) { p.Host, p.Backbone = " NEWS.b.example", " One" }), true},
		{"a disabled third", append(with(func(*config.UsenetProvider) {}), config.UsenetProvider{Host: "news.c.example"}), true},
		{"one of two on a backbone disabled", with(func(p *config.UsenetProvider) { p.Enabled = false }), false},
		{"one of two on a backbone removed", []config.UsenetProvider{a}, false},
		{"another host on the same backbone", with(func(p *config.UsenetProvider) { p.Host = "news.c.example" }), false},
		{"another backbone", with(func(p *config.UsenetProvider) { p.Backbone = "two" }), false},
		{"a second account on one host", append(with(func(*config.UsenetProvider) {}), b), false},
	} {
		got := ProviderSet(tc.providers)
		if (got == base) != tc.same || got == "" {
			t.Errorf("%s: %q, base %q, want same=%v", tc.name, got, base, tc.same)
		}
		if live := newFetcher(t, tc.providers, Options{KeepAlive: -1}).ProviderSet(); live != got {
			t.Errorf("%s: the fetcher says %q, want %q", tc.name, live, got)
		}
	}
	if got := ProviderSet(nil); got != "" {
		t.Errorf("no provider: %q", got)
	}
}

// A provider that stalls or drops a bundle of STATs is asked one by one, for
// the rest of the check, and answers all the same. One that does not answer a
// single one either is out after one try on each connection.
func TestCopyCheckAsksOneByOne(t *testing.T) {
	ids := numbered("a", 3*copyCheckWindow)
	for _, tc := range []struct {
		name string
		lost lostConn
		want core.CopyVerdict
	}{
		{"no reply to a bundle", lostConn{0, answersAll, os.ErrDeadlineExceeded}, core.CopyOK},
		{"some replies, then silence", lostConn{5, answersAll, os.ErrDeadlineExceeded}, core.CopyOK},
		{"a bundle drops the connection", lostConn{0, answersAll, io.EOF}, core.CopyOK},
		{"some replies, then a drop", lostConn{5, answersAll, io.EOF}, core.CopyOK},
		{"no reply at all", lostConn{0, 0, os.ErrDeadlineExceeded}, core.CopyUnclear},
		{"every connection drops", lostConn{0, 0, io.EOF}, core.CopyUnclear},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, logs := copyFetcher(t, []copyStore{{has: ids, lost: &tc.lost}}, nil)
			p := f.pools[0]
			// Every connection is one failure more; the last failures of
			// playback's own were just below the limit.
			for range minCommandSocketFailures - 1 {
				p.brk.commandSocketFailure(io.EOF, 1)
			}
			failures := p.brk.socketFailures
			got := f.CheckCopy(t.Context(), core.CopyCheck{Articles: copyArticles(ids...)})
			if got.Verdict != tc.want {
				t.Fatalf("got %+v, want %v", got, tc.want)
			}
			// Only the bundles under way at the first failure are lost.
			if n := len(logs[0].asked("STAT")); tc.want == core.CopyOK && (n < len(ids) || n > len(ids)+2*copyCheckConns*tc.lost.bundle) {
				t.Errorf("%d STATs answered for %d articles", n, len(ids))
			}
			most := int64(newCopyCheck(core.CopyCheck{}, f.pools).conns(p))
			if tc.want == core.CopyOK {
				most *= 3 // the first one, a fresh one for the bundle, one for the rest
			}
			if n := p.dials.Load(); n > most {
				t.Errorf("%d connections used up, want at most %d", n, most)
			}
			if p.brk.socketFailures > failures || p.brk.allow() != nil {
				t.Errorf("the check counts against the account: %d failures, %v", p.brk.socketFailures, p.brk.allow())
			}
			if p.statLimiter.generation != 0 || p.statLimiter.limit() != defaultStatPipelineLimit {
				t.Error("the check changed the STAT depth")
			}
		})
	}
}

// What a provider does not say itself never pauses the account, whatever the
// check runs into; what it says does.
func TestCopyCheckFailuresAndTheAccount(t *testing.T) {
	ids := numbered("a", copyCheckWindow)
	for _, tc := range []struct {
		name   string
		store  copyStore
		dial   error
		body   bool
		probe  bool // the connection is the first after a pause
		paused bool
	}{
		{name: "a timeout on the first connection after a pause", store: copyStore{lost: &lostConn{err: os.ErrDeadlineExceeded}}, probe: true},
		{name: "timeouts", store: copyStore{lost: &lostConn{err: os.ErrDeadlineExceeded}}},
		{name: "lost connections", store: copyStore{fail: &nntptest.Fault{Drop: true}}},
		{name: "lost while reading a body", store: copyStore{has: ids, fail: &nntptest.Fault{Truncate: true}}, body: true},
		{name: "no connection", dial: os.ErrDeadlineExceeded},
		{name: "out of quota", store: copyStore{fail: &nntptest.Fault{Code: 502, Text: "download quota exceeded"}}, paused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := copyFetcher(t, []copyStore{tc.store}, nil)
			p := f.pools[0]
			p.brk.failThreshold = 1
			if tc.probe {
				p.brk.connectFailures = 1
			}
			if tc.dial != nil {
				p.o.DialContext = func(context.Context, string, string) (net.Conn, error) { return nil, tc.dial }
			}
			check := core.CopyCheck{Articles: copyArticles(ids...)}
			for i := range check.Articles {
				check.Articles[i].Body = tc.body
			}
			for range 3 {
				if got := f.CheckCopy(t.Context(), check); got.Verdict != core.CopyUnclear || got.Why == nil {
					t.Fatalf("got %+v", got)
				}
			}
			if tc.probe && (p.brk.connectFailures != 1 || p.brk.networkProbe != 0) {
				t.Errorf("%d failures, probe %d held", p.brk.connectFailures, p.brk.networkProbe)
			}
			if !p.limit.dialAfter.IsZero() {
				t.Error("playback's next connection has to wait")
			}
			if err := p.brk.allow(); (err != nil) != tc.paused {
				t.Fatalf("account paused: %v, want %v", err, tc.paused)
			}
		})
	}
}

// A provider caught claiming a body it does not have loses what was taken on
// its word before: those articles are asked again, once, and like every claim
// of a doubted provider enough of them are read to come upon a gone stretch.
func TestCopyCheckTakesUnreadClaimsBack(t *testing.T) {
	const windows = 4
	ids := numbered("a", windows*copyCheckWindow)
	early, late := ids[16:48], ids[len(ids)-1]
	real := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == late || slices.Contains(early, id) })
	liar := copyStore{has: real, claims: append(slices.Clone(early), late)}
	for _, tc := range []struct {
		name   string
		stores []copyStore
		want   core.CopyVerdict
	}{
		{"a backup account lacks the early ones", []copyStore{liar, {has: []string{late}, backfill: true}}, core.CopyMissing},
		{"a backup account has them all", []copyStore{liar, {has: append(slices.Clone(early), late), backfill: true}}, core.CopyOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, logs := copyFetcher(t, tc.stores, nil)
			check := core.CopyCheck{Articles: copyArticles(ids...)}
			check.Articles[len(ids)-1].Body = true // where it is caught
			got := f.CheckCopy(t.Context(), check)
			if got.Verdict != tc.want || tc.want == core.CopyMissing && (got.Missing < 16 || got.Missing >= 48) {
				t.Fatalf("got %+v, want %v", got, tc.want)
			}
			if n := len(logs[0].asked("STAT")); n > 2*len(ids) {
				t.Errorf("%d STATs for %d articles", n, len(ids))
			}
		})
	}
}

// Two articles that a provider claims and does not have, one of them taken on its word
// twice. A provider that was not asked for them yet is, before the check ends, and one that
// cannot be asked now is why it stays unclear.
func TestCopyCheckClaimsThatFailTwice(t *testing.T) {
	ids := numbered("a", 4*copyCheckWindow)
	late, mid := ids[len(ids)-1], ids[copyCheckWindow+copyCheckWindow/2]
	real := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == late || id == mid })
	liar, onlyLate := copyStore{has: real, claims: []string{mid, late}}, copyStore{has: []string{late}}
	// Taken twice on the liar's word before mid gives it away.
	hidden := ids[40]
	worse := copyStore{has: slices.DeleteFunc(slices.Clone(real), func(id string) bool { return id == hidden }), claims: []string{hidden, mid, late}}
	denies := func(cmd, id string, nth int) *nntptest.Fault {
		if cmd != "STAT" || id != hidden {
			return nil
		}
		return &nntptest.Fault{Code: 430, Text: "no such article"}
	}
	var spent atomic.Bool
	later := func(cmd, id string, nth int) *nntptest.Fault { // its quota is used up with late
		if spent.Load() {
			return &nntptest.Fault{Code: 502, Text: "download quota used up, retry after 600 seconds"}
		}
		spent.Store(cmd == "BODY")
		return nil
	}
	quota := func(cmd, id string, nth int) *nntptest.Fault {
		if id == late {
			return nil
		}
		return &nntptest.Fault{Code: 502, Text: "download quota used up, retry after 600 seconds"}
	}
	for _, tc := range []struct {
		name   string
		stores []copyStore
		want   core.CopyVerdict
	}{
		{"alone, each tried by its body", []copyStore{liar}, core.CopyMissing},
		{"a backup that has everything", []copyStore{liar, {has: ids, backfill: true}}, core.CopyOK},
		{"a backup that lacks it too", []copyStore{liar, {has: onlyLate.has, backfill: true}}, core.CopyMissing}, // each of them by its body
		{"another that has everything", []copyStore{liar, {has: ids}}, core.CopyOK},
		{"a third that has everything", []copyStore{liar, onlyLate, {has: ids}}, core.CopyOK},
		{"a third that is locked", []copyStore{liar, onlyLate, {locked: true}}, core.CopyUnclear},
		{"a backup denies one and serves it", []copyStore{worse, {has: ids, backfill: true, fault: denies}}, core.CopyOK},
		{"a backup lacks one", []copyStore{worse, {has: slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == hidden }), backfill: true}}, core.CopyMissing},
		{"another over its quota later", []copyStore{worse, {has: ids, fault: later}}, core.CopyUnclear},
		{"another over its quota", []copyStore{liar, {has: ids, fault: quota}}, core.CopyUnclear},
	} {
		f, _ := copyFetcher(t, tc.stores, nil)
		check := core.CopyCheck{Articles: copyArticles(ids...)}
		check.Articles[len(ids)-1].Body = true
		got := f.CheckCopy(t.Context(), check)
		if got.Verdict != tc.want || errors.Is(got.Why, core.ErrCopyClaimsUnread) || (got.Why == nil) != (tc.want != core.CopyUnclear) {
			t.Errorf("%s: %v, why %v", tc.name, got.Verdict, got.Why)
		}
	}
}

// Before the check gives up on an article, each provider is tried by body for it: the one
// whose claims failed twice, and one that only denied it to a STAT. What the limits of the
// check leave open is not known now, which is no word about the copy.
func TestCopyCheckTriesFailedClaimsByBody(t *testing.T) {
	ids := numbered("a", 4*copyCheckWindow)
	without := func(ids []string, out ...string) []string {
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(out, id) })
	}
	// The primary denies the first ones, so the second provider is read for them until it
	// is believed, before it comes to hidden. It is caught with late, where a body is always
	// read, and borne out by as many more. So hidden is taken on its word twice, the second
	// time with one read of the three left, until other gives it away.
	hidden, other, late := ids[copyClaimsHeld+2], ids[2*copyCheckWindow+copyCheckWindow/2], ids[len(ids)-1]
	denied := append(slices.Clone(ids[:copyClaimsHeld+3]), other)
	spent := ids[3*copyCheckWindow:][:copyDenialsServed] // denied by both, served by the second
	primary := copyStore{has: ids, fault: refuses("STAT", 0, denied...)}
	second := copyStore{has: without(ids, hidden, other, late), claims: []string{hidden, other, late}}
	lacks := func(st copyStore, ids ...string) copyStore {
		st.has, st.claims = without(st.has, ids...), without(st.claims, ids...)
		return st
	}
	var caught atomic.Bool
	tells := second
	tells.fault = func(cmd, id string, _ int) *nntptest.Fault {
		if cmd == "BODY" && id == other {
			caught.Store(true)
		}
		return nil
	}
	serves := copyStore{has: without(ids, other, late), claims: []string{other, late}}
	full := second
	full.fault = refuses("STAT", 0, spent...)
	for _, tc := range []struct {
		name   string
		stores []copyStore
		play   bool // somebody plays once the word failed twice
		want   core.CopyVerdict
		why    error
		bodies []int // read of hidden at each provider
	}{
		{"the one that denied it has it", []copyStore{primary, second}, false, core.CopyOK, nil, []int{1, 0}},
		{"the one that claimed it has it", []copyStore{lacks(primary, hidden), serves}, false, core.CopyOK, nil, []int{1, 1}},
		{"nobody has it", []copyStore{lacks(primary, hidden), second}, false, core.CopyMissing, nil, []int{1, 1}},
		{"no more bodies may be read", []copyStore{lacks(primary, append(slices.Clone(spent), hidden)...), full}, false, core.CopyUnclear, core.ErrCopyClaimsUnread, []int{1, 0}},
		{"somebody plays", []copyStore{primary, tells}, true, core.CopyUnclear, core.ErrPlaybackFirst, []int{0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, logs := copyFetcher(t, tc.stores, nil)
			check := core.CopyCheck{Articles: copyArticles(ids...), Playing: func() bool { return tc.play && caught.Load() }}
			check.Articles[len(ids)-1].Body = true
			// A repost nobody can be asked for says nothing where the article itself is there.
			check.Articles[0].IDs = append(check.Articles[0].IDs, "")
			got := f.CheckCopy(t.Context(), check)
			if got.Verdict != tc.want || !errors.Is(got.Why, tc.why) || tc.want == core.CopyMissing && got.Missing != slices.Index(ids, hidden) {
				t.Errorf("got %+v, want %v (%v)", got, tc.want, tc.why)
			}
			for i, want := range tc.bodies {
				if n := len(logs[i].asked("BODY " + hidden)); n != want {
					t.Errorf("%d bodies of it read from provider %d, want %d", n, i, want)
				}
			}
		})
	}
}

// The same with one provider alone: what gives it away may belong to something else, so
// that the article it claimed twice is what the check comes down to.
func TestCopyCheckTriesFailedClaimsOfOneProvider(t *testing.T) {
	ids := numbered("a", 4*copyCheckWindow)
	other, late := copyCheckWindow+copyCheckWindow/2, len(ids)-1
	// The first article changes places with one in the middle that is read, so the others
	// are tried from the second one on.
	for _, tc := range []struct {
		name   string
		hidden int // is claimed and not there
		want   core.CopyVerdict
		why    error
		bodies int // read of it
	}{
		{"among the first that are read", copyDenialsServed, core.CopyMissing, nil, 1},
		{"after as many as may be read", copyDenialsServed + 1, core.CopyUnclear, core.ErrCopyArticleUncertain, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := []string{ids[tc.hidden], ids[other], ids[late]}
			has := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(claims, id) })
			f, logs := copyFetcher(t, []copyStore{{has: has, claims: claims}}, nil)
			check := core.CopyCheck{Articles: copyArticles(ids...)}
			check.Articles[other].Doubtful, check.Articles[late].Doubtful, check.Articles[late].Body = true, true, true
			got := f.CheckCopy(t.Context(), check)
			if got.Verdict != tc.want || !errors.Is(got.Why, tc.why) || tc.want == core.CopyMissing && got.Missing != tc.hidden {
				t.Errorf("got %+v, want %v (%v)", got, tc.want, tc.why)
			}
			if n := len(logs[0].asked("BODY " + ids[tc.hidden])); n != tc.bodies {
				t.Errorf("%d bodies of it read, want %d", n, tc.bodies)
			}
		})
	}
}

// An article that may belong to something else decides nothing: with it gone
// the check goes on, and stays unclear unless a sure one is gone.
func TestCopyCheckDoubtfulArticle(t *testing.T) {
	ids := numbered("a", 2*copyCheckWindow)
	at := 2
	for _, tc := range []struct {
		name    string
		gone    []int
		want    core.CopyVerdict
		missing int
		why     error
	}{
		{"there", nil, core.CopyOK, -1, nil},
		{"gone", []int{at}, core.CopyUnclear, at, core.ErrCopyArticleUncertain},
		{"gone, the rest only at the second provider", []int{at}, core.CopyUnclear, at, core.ErrCopyArticleUncertain},
		{"gone, and a sure one later", []int{at, at + 20}, core.CopyMissing, at + 20, nil},
		{"gone, and a sure one before", []int{0, at}, core.CopyMissing, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			has := slices.Clone(ids)
			for _, i := range tc.gone {
				has = slices.DeleteFunc(has, func(id string) bool { return id == ids[i] })
			}
			first := has
			if strings.Contains(tc.name, "only at the second") {
				first = nil
			}
			f, _ := copyFetcher(t, []copyStore{{has: first}, {has: has}}, nil)
			check := core.CopyCheck{Articles: copyArticles(ids...)}
			check.Articles[at].Doubtful = true
			got := f.CheckCopy(t.Context(), check)
			if got.Verdict != tc.want || got.Missing != tc.missing || !errors.Is(got.Why, tc.why) || tc.want == core.CopyUnclear && got.Asked != len(ids) {
				t.Fatalf("got %+v, want %v, article %d", got, tc.want, tc.missing)
			}
		})
	}
}

// On an account with one connection the check gives it up while a command is
// still unanswered, as soon as playback wants it, and leaves nothing behind
// that playback reads.
func TestCopyCheckGivesUpItsOnlyConnection(t *testing.T) {
	for _, cmd := range []string{"STAT", "BODY"} {
		t.Run(cmd, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			ids := numbered("a", 40)
			for _, id := range append(ids, "play@x") {
				addSeg(t, s, id, []byte("payload of "+id))
			}
			hung, played := make(chan struct{}, len(ids)), make(chan struct{})
			release := sync.OnceFunc(func() { close(played) })
			defer release()
			seen := 0
			s.SetFault(func(verb, arg string) nntptest.Fault {
				if verb != cmd || arg == "play@x" {
					return nntptest.Fault{}
				}
				// The first STAT goes alone; hang inside the bundle after it.
				if seen++; cmd == "BODY" || seen > 4 {
					hung <- struct{}{}
					<-played
				}
				return nntptest.Fault{}
			})
			f := newFetcher(t, []config.UsenetProvider{s.Provider("only", 1)}, Options{MinIdle: -1, KeepAlive: -1})
			check := core.CopyCheck{Articles: copyArticles(ids...)}
			check.Articles[0].Body = cmd == "BODY"
			done := make(chan core.CopyResult, 1)
			go func() { done <- f.CheckCopy(t.Context(), check) }()
			<-hung
			// The server holds the check's command until playback has its slot.
			p := f.pools[0]
			if err := p.sem.Acquire(t.Context(), core.PriorityLive); err != nil {
				t.Fatal(err)
			}
			release()
			p.sem.Release(core.PriorityLive)
			if got := <-done; got.Verdict != core.CopyUnclear || !errors.Is(got.Why, core.ErrBudgetExhausted) {
				t.Fatalf("got %+v", got)
			}
			untouched(t, p)
			if _, err := f.Body(t.Context(), "play@x", nil, core.PriorityLive); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// untouched checks that a check left nothing on p that playback goes by.
func untouched(t *testing.T, p *pool) {
	t.Helper()
	if verified, _, untrusted, _ := p.statTrust.snapshot(); verified != 0 || untrusted {
		t.Errorf("%s: the check changed STAT trust", p.cfg.ID)
	}
	if p.statPipe.next != 0 || p.statLimiter.generation != 0 || p.statLimiter.clean != 0 {
		t.Errorf("%s: the check changed the STAT depth", p.cfg.ID)
	}
	if p.latency != (ewma{}) {
		t.Errorf("%s: the check changed the round trip playback goes by", p.cfg.ID)
	}
	if err := p.brk.allow(); err != nil || p.brk.socketFailures != 0 || p.brk.commandFailures != 0 || p.brk.connectFailures != 0 {
		t.Errorf("%s: the check counts against the provider: %v", p.cfg.ID, err)
	}
}

// Once an article decides the check nothing more is read, and a provider that
// wants a newsgroup selected gets one before the read.
func TestCopyCheckReadsOnlyWhatItNeeds(t *testing.T) {
	ids := numbered("a", 20)
	s := nntptest.Start(t, nntptest.Options{})
	for _, id := range ids {
		addSeg(t, s, id, []byte("payload of "+id))
	}
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "BODY" && arg == ids[3] {
			return nntptest.Fault{Code: 430, Text: "no such article"}
		}
		return nntptest.Fault{}
	})
	f := newFetcher(t, []config.UsenetProvider{s.Provider("only", 8)}, Options{UseGroup: true})
	for n := range statTrustMinSamples { // so every claim would be read
		id := fmt.Sprintf("<doubt%d@x>", n)
		f.pools[0].statTrust.noteStatPresent(id)
		f.pools[0].statTrust.noteBodyOutcome(id, false)
	}
	check := core.CopyCheck{Articles: copyArticles(ids...)}
	check.Articles[3].Body, check.Articles[3].Groups = true, []string{"alt.binaries.test"}
	if got := f.CheckCopy(t.Context(), check); got.Verdict != core.CopyMissing || got.Missing != 3 {
		t.Fatalf("got %+v", got)
	}
	if c := s.Stats().Commands; c["BODY"] != 1 || c["GROUP"] != 1 {
		t.Fatalf("commands %v, want one GROUP and one BODY", c)
	}

	var none *Fetcher
	if got := none.CheckCopy(t.Context(), check); got.Verdict != core.CopyUnclear || !errors.Is(got.Why, ErrNoProviders) || none.ProviderSet() != "" {
		t.Fatalf("without a fetcher: %+v", got)
	}
}

// refuses is a provider that says "no" to the nth request of the given kind
// for each of ids, 0 for every one.
func refuses(cmd string, nth int, ids ...string) func(string, string, int) *nntptest.Fault {
	return func(c, id string, n int) *nntptest.Fault {
		if c == cmd && (nth == 0 || nth == n) && slices.Contains(ids, id) {
			return &nntptest.Fault{Code: 430, Text: "no such article"}
		}
		return nil
	}
}

// An article is gone at a provider only when that refused its body too: some
// deny to STAT what they serve. Only a few such bodies are read; after that
// the provider's "no" proves nothing.
func TestCopyCheckTriesDeniedArticlesByBody(t *testing.T) {
	ids := numbered("a", copyDenialsServed+1)
	most, last := ids[:copyDenialsServed], ids[copyDenialsServed:]
	drops := func(cmd, id string, nth int) *nntptest.Fault {
		if cmd == "BODY" {
			return &nntptest.Fault{Drop: true}
		}
		return refuses("STAT", 0, ids...)(cmd, id, nth)
	}
	for _, tc := range []struct {
		name   string
		stores []copyStore
		want   core.CopyVerdict
		why    error
		bodies []int // read of each provider
	}{
		{"denied and served", []copyStore{{has: ids, fault: refuses("STAT", 0, last...)}}, core.CopyOK, nil, []int{1}},
		{"as many as are read", []copyStore{{has: ids, fault: refuses("STAT", 0, most...)}}, core.CopyOK, nil, []int{len(most)}},
		{"one more", []copyStore{{has: ids, fault: refuses("STAT", 0, ids...)}}, core.CopyUnclear, core.ErrCopyProviderContradicts, []int{len(most)}},
		{"one more, the next provider denies it too", []copyStore{{has: ids, fault: refuses("STAT", 0, ids...)}, {has: last, fault: refuses("STAT", 0, last...)}}, core.CopyOK, nil, nil},
		{"busy at first", []copyStore{{has: ids, fault: refuses("STAT", 1, last...)}}, core.CopyOK, nil, []int{1}},
		{"gone", []copyStore{{has: most}}, core.CopyMissing, nil, []int{1}},
		{"gone at both", []copyStore{{has: most}, {has: most}}, core.CopyMissing, nil, []int{1, 1}},
		{"gone at two on one backbone", []copyStore{{has: most, backbone: "one"}, {has: most, backbone: "one"}}, core.CopyMissing, nil, []int{1, 0}},
		{"another has it", []copyStore{{has: most}, {has: ids}}, core.CopyOK, nil, []int{0, 1}},
		{"no answer", []copyStore{{has: ids, fault: drops}}, core.CopyUnclear, nil, []int{2}}, // again, as the connection was a used one
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, logs := copyFetcher(t, tc.stores, nil)
			got := f.CheckCopy(t.Context(), core.CopyCheck{Articles: copyArticles(ids...)})
			if got.Verdict != tc.want || (got.Why != nil) != (tc.want == core.CopyUnclear) || tc.why != nil && !errors.Is(got.Why, tc.why) {
				t.Fatalf("got %+v, want %v (%v)", got, tc.want, tc.why)
			}
			for i, want := range tc.bodies {
				if n := len(logs[i].asked("BODY")); n != want {
					t.Errorf("%d bodies read from provider %d, want %d", n, i, want)
				}
			}
			for _, p := range f.pools {
				untouched(t, p)
			}
		})
	}
}

// A provider that denies what it serves does not end the check: every other
// article is asked for. Only when all of them are there is the copy one that
// merely cannot be proven.
func TestCopyCheckGoesOnPastDenials(t *testing.T) {
	ids := numbered("a", 3*copyCheckWindow)
	denied, late := ids[:copyDenialsServed+3], ids[len(ids)-1]
	for _, tc := range []struct {
		name  string
		fault func(string, string, int) *nntptest.Fault
		only  bool // nothing but the denials is left open
	}{
		{"all others are there", refuses("STAT", 0, denied...), true},
		{"another one is denied at the end", refuses("STAT", 0, append(slices.Clone(denied), late)...), true},
		{"another one gets no answer", func(cmd, id string, n int) *nntptest.Fault {
			if id == late {
				return &nntptest.Fault{Drop: true}
			}
			return refuses("STAT", 0, denied...)(cmd, id, n)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := copyFetcher(t, []copyStore{{has: ids, fault: tc.fault}}, nil)
			got := f.CheckCopy(t.Context(), core.CopyCheck{Articles: copyArticles(ids...)})
			if got.Verdict != core.CopyUnclear || errors.Is(got.Why, core.ErrCopyProviderContradicts) != tc.only || got.Asked < len(ids)-copyCheckWindow || tc.only && got.Asked != len(ids) {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

// Only the answer to BODY counts as a refused body, not one to the GROUP
// before it.
func TestCopyCheckGroupRefusalIsNoAnswer(t *testing.T) {
	for _, code := range []int{411, 430, 451} {
		for _, body := range []int{222, 451} {
			t.Run(fmt.Sprint(code, " then ", body), func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{})
				addSeg(t, s, "a@x", []byte("payload"))
				s.SetFault(func(cmd, _ string) nntptest.Fault {
					switch {
					case cmd == "STAT":
						return nntptest.Fault{Code: 430, Text: "no such article"}
					case cmd == "GROUP":
						return nntptest.Fault{Code: code, Text: "not here"}
					case cmd == "BODY" && body != 222:
						return nntptest.Fault{Code: body, Text: "taken down"}
					}
					return nntptest.Fault{}
				})
				f := newFetcher(t, []config.UsenetProvider{s.Provider("only", 4)}, Options{UseGroup: true, MinIdle: -1, KeepAlive: -1})
				f.copyWait = noCopyWait
				got := f.CheckCopy(t.Context(), core.CopyCheck{Articles: []core.CopyArticle{{IDs: []string{"a@x"}, Groups: []string{"alt.binaries.test"}}}})
				want := core.CopyOK
				if body != 222 {
					want = core.CopyMissing
				}
				if c := s.Stats().Commands; got.Verdict != want || c["GROUP"] != 1 || c["BODY"] != 1 {
					t.Fatalf("got %+v after %v, want %v", got, c, want)
				}
			})
		}
	}
}

// The body is tried a while after the "no", on another connection if there
// is one.
func TestCopyCheckSecondLook(t *testing.T) {
	f, logs := copyFetcher(t, []copyStore{{}}, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start, waits := time.Now(), 0
	f.copyWait = func(ctx context.Context, until time.Time) error {
		waits++
		if until.Before(start.Add(copySecondLook)) {
			t.Errorf("the second look is due %v after the start", until.Sub(start))
		}
		cancel()
		return waitUntil(ctx, until)
	}
	got := f.CheckCopy(ctx, core.CopyCheck{Articles: copyArticles("a@x")})
	if n := len(logs[0].asked("BODY")); got.Verdict != core.CopyUnclear || !errors.Is(got.Why, context.Canceled) || n != 0 || waits != 1 {
		t.Fatalf("got %+v after %d waits and %d bodies", got, waits, n)
	}

	p := f.pools[0]
	take := func(avoid *Conn) *Conn {
		c, err := p.getFor(context.WithValue(t.Context(), copyAvoidKey{}, avoid), core.PriorityPrefetch, nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a, b := take(nil), take(nil)
	p.put(a, core.PriorityPrefetch)
	p.put(b, core.PriorityPrefetch) // the one handed out next
	if c := take(b); c != a {
		t.Fatal("the same connection although another one was idle")
	}
	if c := take(b); c != b {
		t.Fatal("no use of the only idle connection")
	}
	p.put(a, core.PriorityPrefetch)
	p.put(b, core.PriorityPrefetch)
}

// What was found out before still counts at the end, and only as long as it
// holds.
func TestCopyCheckKeepsNoStaleAnswer(t *testing.T) {
	ids := numbered("a", 3*copyCheckWindow)
	without := func(gone ...string) []string {
		return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(gone, id) })
	}
	last := len(ids) - 1
	x, y, late := ids[40], ids[copyCheckWindow+copyCheckWindow/2], ids[last]
	flips := func(cmd, id string, nth int) *nntptest.Fault {
		if id != ids[2] || cmd == "STAT" && nth > 1 {
			return nil
		}
		return &nntptest.Fault{Code: 430, Text: "no such article"}
	}
	for _, tc := range []struct {
		name     string
		stores   []copyStore
		doubtful int // article, 0: none
		body     int
		want     core.CopyVerdict
	}{
		{"a doubtful hole, then the provider that proved it fails", []copyStore{
			{has: without(ids[2]), fail: &nntptest.Fault{Drop: true}, failOn: ids[copyCheckWindow+3]}, {has: without(ids[2]), backfill: true}}, 2, 0, core.CopyUnclear},
		// x is gone everywhere. It is taken on the word of the provider, that
		// is caught at late, and once more at y.
		{"taken back twice", []copyStore{
			{has: without(x, y, late), claims: []string{x, y, late}}, {has: []string{y, late}, backfill: true}}, 0, last, core.CopyUnclear},
		{"a claim against a body nobody can read", []copyStore{
			{has: without(ids[1], ids[2]), raw: map[string]string{ids[1]: "nothing"}, claims: ids[2:3]}, {has: ids[2:3], claims: ids[1:2]}}, 0, 2, core.CopyMissing},
		{"a no before the connection drops, then a yes", []copyStore{
			{has: ids, conns: 1, fault: flips, lost: &lostConn{5, answersAll, io.EOF}}}, 0, 0, core.CopyMissing},
		{"a no before the connection stalls, then a yes", []copyStore{
			{has: ids, conns: 1, fault: flips, lost: &lostConn{5, answersAll, os.ErrDeadlineExceeded}}}, 0, 0, core.CopyMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := copyFetcher(t, tc.stores, nil)
			check := core.CopyCheck{Articles: copyArticles(ids...)}
			check.Articles[tc.doubtful].Doubtful = tc.doubtful > 0
			check.Articles[tc.body].Body = tc.body > 0
			if got := f.CheckCopy(t.Context(), check); got.Verdict != tc.want {
				t.Fatalf("got %+v, want %v", got, tc.want)
			}
		})
	}
}

// Play is asked for before the newsgroup is selected, and before an article
// is read a second time.
func TestCopyCheckAsksBeforeEveryRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		groups []string
		want   map[string]int
	}{
		{"newsgroup", []string{"alt.binaries.test"}, map[string]int{"STAT": 1}},
		{"second read", nil, map[string]int{"STAT": 1, "BODY": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			s.AddArticle("a@x", []byte("nothing"))
			f := newFetcher(t, []config.UsenetProvider{s.Provider("only", 1)}, Options{UseGroup: true, MinIdle: -1, KeepAlive: -1})
			asked := 0
			got := f.CheckCopy(t.Context(), core.CopyCheck{
				Articles: []core.CopyArticle{{IDs: []string{"a@x"}, Groups: tc.groups, Body: true}},
				Playing:  func() bool { asked++; return asked > 2 }, // the STAT and the read
			})
			if got.Verdict != core.CopyUnclear || !errors.Is(got.Why, core.ErrBudgetExhausted) {
				t.Fatalf("got %+v", got)
			}
			for _, cmd := range []string{"STAT", "GROUP", "BODY"} {
				if n := s.Stats().Commands[cmd]; n != tc.want[cmd] {
					t.Errorf("%d %s, want %d", n, cmd, tc.want[cmd])
				}
			}
		})
	}
}
