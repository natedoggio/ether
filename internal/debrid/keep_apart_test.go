package debrid

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/store"
)

// What a start removes for Keep is Keep's work: a limit pauses no Play, and where Keep
// has to wait the item is not left there for good.
func TestKeepTrialAtAStartIsKeeps(t *testing.T) {
	const removed, due, kept = "not-cached removed due false", "not-cached due due true", "not-cached kept due false"
	type start struct {
		s *Service
		e *entry
		f *lifecycleAccount
	}
	for _, tc := range []struct {
		name     string
		lane     lane.Lane
		limits   string      // the class of the request that is told to slow down
		busy     int         // a Play reads until this wait
		first    func(start) // what happens at the first wait
		row      string
		playFree bool
	}{
		{"nothing in the way", lane.KeepAdd, "", 0, nil, removed, true},
		{"a Play reads meanwhile", lane.KeepAdd, "", 2, nil, removed, true},
		{"a Play that does not end", lane.KeptPutBack, "", 9, nil, due, true},
		{"its time is over meanwhile", lane.KeepAdd, "", 9, func(x start) { x.f.clock.add(claimCleanupWindow + time.Second) }, kept, true},
		{"a Play takes it up meanwhile", lane.KeepAdd, "", 9, func(x start) { x.s.takeUp(x.e.accountFP(), "77") }, kept, true},
		{"the read is told to slow down", lane.KeepAdd, "info", 0, nil, due, true},
		{"the delete is told to slow down", lane.KeepAdd, "delete", 0, nil, due, true},
		{"a Play's own trial", lane.Play, "delete", 0, nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keepWaitForClaims(t)
			f := newLifecycle(t, config.DebridTorBox, "cleanup")
			intercept(t, f, func(w http.ResponseWriter, r *http.Request) bool {
				if endpointClass(apiRequest{method: r.Method, path: r.URL.Path, query: r.URL.Query()}) != tc.limits {
					return false
				}
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			})
			db := store.OpenTest(t)
			s := f.service(db, nil)
			s.SetKeepProtected(unprotected)
			s.cleanups.Wait()
			e, now := s.active()[0], f.clock.now()
			insertClaim(t, db, removingClaim{id: "claim", provider: "account", kind: config.DebridTorBox, account: e.accountFP(), hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "77", state: removeDue})
			if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET lane=?,cached_only=1,sent_at=?,acked_at=?,cleanup_due=?`, tc.lane.String(), now.UnixMilli()-1, now.UnixMilli()-1, now.Add(time.Minute).UnixMilli()); err != nil {
				t.Fatal(err)
			}
			playing := func(n int) { e.api.mu.Lock(); e.api.reads.ordinary += n; e.api.mu.Unlock() }
			if tc.busy > 0 {
				playing(1)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			waits := map[int]func(){tc.busy: func() { playing(-1) }, 3: cancel} // what it has is over at the third
			if tc.first != nil {
				waits[1] = func() { tc.first(start{s, e, f}) }
			}
			trialWaits(t, waits)
			c, _ := s.claimCleanup("")
			s.finishClaimCleanup(ctx, c)
			flushClaims(t, s.claims)
			if row := trialRow(t, db); tc.row != "" && row != tc.row || (f.removes.Load() == 1) != (tc.row == removed) {
				t.Errorf("row %q, want %q, %d removed", row, tc.row, f.removes.Load())
			}
			if tc.row == kept && ctx.Err() != nil {
				t.Error("it waits on for an item that it does not remove")
			}
			if free := !e.api.retryAt().After(now); free != tc.playFree {
				t.Errorf("a Play may ask: %v, want %v", free, tc.playFree)
			}
		})
	}
}

// Offcloud deletes by a GET for Keep, which the transport would send again by itself when
// the connection that it used once more turns out to be closed.
func TestADeleteByGetLeavesOnce(t *testing.T) {
	for range 100 {
		var deletes atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/cloud/remove/") {
				_, _ = io.WriteString(w, `{"status":"downloaded","requestId":"7"}`)
				return
			}
			deletes.Add(1)
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_ = conn.Close()
			}
		}))
		p := newOffcloud(testKey, fastOpts(srv.URL))
		ctx := keepReadContext(t.Context())
		if _, err := p.keepStatus(ctx, "7", nil); err != nil { // the connection is open from here on
			t.Fatal(err)
		}
		err := p.Remove(ctx, "7")
		srv.Close()
		if n := deletes.Load(); n != 1 || err == nil {
			t.Fatalf("%d deletes left: %v", n, err)
		}
	}
}

// The connection that the transport would send it on again is closed if it is this
// delete's alone. One of HTTP/2 is others' too, also where something is wrapped around it.
func TestADeleteByGetClosesItsOwnConnection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		conn   func(*closedConn) net.Conn
		closed bool
	}{
		{"HTTP/1", func(c *closedConn) net.Conn { return c }, true},
		{"HTTP/1 over TLS", func(c *closedConn) net.Conn { return tlsConn{c, "http/1.1"} }, true},
		{"HTTP/2, wrapped", func(c *closedConn) net.Conn { return tlsConn{c, "h2"} }, false},
		{"a transport that names none", func(*closedConn) net.Conn { return nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, left := &closedConn{}, 0
			opts := fastOpts("https://offcloud.invalid")
			opts.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				trace := httptrace.ContextClientTrace(r.Context())
				for range 2 {
					trace.GotConn(httptrace.GotConnInfo{Conn: tc.conn(conn)})
					if r.Context().Err() == nil {
						left++
					}
				}
				return nil, r.Context().Err()
			})}
			p := newOffcloud(testKey, opts)
			_, err := p.do(keepReadContext(t.Context()), apiRequest{method: http.MethodGet, path: "/cloud/remove/7"}, nil)
			if conn.closed != tc.closed || left != 1 || err == nil {
				t.Errorf("closed %t, want %t; %d left: %v", conn.closed, tc.closed, left, err)
			}
		})
	}
}

type closedConn struct {
	net.Conn
	closed bool
}

func (c *closedConn) Close() error { c.closed = true; return nil }

// tlsConn is a connection of TLS with something around it.
type tlsConn struct {
	*closedConn
	protocol string
}

func (c tlsConn) ConnectionState() tls.ConnectionState {
	return tls.ConnectionState{NegotiatedProtocol: c.protocol}
}

// The requests of a selection that goes on are those of the add that it belongs to.
func TestResumedSelectionHasThePurposeOfItsAdd(t *testing.T) {
	for _, tc := range []struct {
		lane    string
		restore bool
		run     *AccountRestore
		want    string
	}{
		{"keep-add", false, nil, KeepPurposeNew}, {"kept-put-back", true, nil, KeepPurposeRestore}, {"kept-put-back", false, &AccountRestore{}, purposeAccountRestore},
	} {
		t.Run(tc.want, func(t *testing.T) {
			db := store.OpenTest(t)
			a := newRDSelect(t, true, false, "/Show.S01E01.mkv", "/Show.S01E02.mkv")
			s := keepAll(a.f.service(db, nil))
			e := s.active()[0]
			fp := e.accountFP()
			insertClaim(t, db, removingClaim{id: "claim", provider: "account", kind: "realdebrid", account: fp, hash: testHash, install: claimTestInstall, itemKind: itemTorrent, item: "77"})
			if _, err := db.ExecContext(t.Context(), `UPDATE debrid_claims SET lane=?`, tc.lane); err != nil {
				t.Fatal(err)
			}
			var purposes []string
			p := e.p.(*realDebrid)
			hc := *p.opts.HTTPClient
			under := hc.Transport
			if under == nil {
				under = http.DefaultTransport
			}
			hc.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				purposes = append(purposes, keepTicketOf(r.Context()).purpose)
				return under.RoundTrip(r)
			})
			p.opts.HTTPClient = &hc
			err := s.ResumeKeepSelection(t.Context(), "account", KeepResume{ClaimID: "claim", CredentialFP: fp, ItemID: "77", Release: keepEpisode(), Restore: tc.restore, run: tc.run,
				AllowDownload: func() bool { return true }, AuthorizeSelect: func(context.Context, KeepSelection) error { return nil }})
			if purposes = slices.Compact(purposes); err != nil || !slices.Equal(purposes, []string{tc.want}) {
				t.Errorf("asked as %q, want %q: %v", purposes, tc.want, err)
			}
		})
	}
}

// A trial of Keep's that the next start is to remove names its item to nobody who would
// take it up: a removal of it that the owner asked for meanwhile goes on.
func TestKeepTrialThatStaysDueTakesNothingUp(t *testing.T) {
	keepWaitForClaims(t)
	f := newLifecycle(t, config.DebridAllDebrid, "cleanup")
	reads := 0
	intercept(t, f, func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("id") == "77" {
			if reads++; reads == 2 {
				f.magnets.Store("item", lookupAnswer{502, `down`})
			}
		}
		return false
	})
	db := store.OpenTest(t)
	s := keepAll(f.service(db, nil))
	s.SetKeepProtected(unprotected)
	e := s.active()[0]
	other := &claimAttempt{scope: &claimScope{svc: s, providerID: "account", kind: config.DebridAllDebrid, accountFP: e.accountFP(), hash: testHash}, itemID: "77"}
	var done func()
	trialWaits(t, map[int]func(){3: func() { done = other.pend("77") }})
	_, err := s.AcquireForKeep(t.Context(), "account", keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepFilm()}))
	flushClaims(t, s.claims)
	if row := trialRow(t, db); row != "not-cached due due true" || done == nil {
		t.Fatalf("row %q: %v", row, err)
	}
	defer done()
	if other.isTaken() {
		t.Errorf("the other removal stops: %v", err)
	}
}
