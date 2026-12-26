package app

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// Play gets the kept copy of a Ready title while Keep is on, and none while it
// is off; the item stays protected from removal either way.
func TestKeepSwitchPlay(t *testing.T) {
	opts := Options{debridProviderOptions: debrid.ProviderOptions{BaseURL: "https://provider.invalid", HTTPClient: &http.Client{Transport: offlineTransport{}}}}
	a := setupTestAppConfigured(t, true, opts, func(c *config.Config) {
		c.Keep.Enabled = true
		c.Debrid.Providers = []config.DebridProvider{{ID: "p", Kind: config.DebridRealDebrid, APIKey: "test-key-123", Enabled: true}}
	})
	ctx, film := t.Context(), core.MovieKey(7)
	hash := strings.Repeat("a", 40)
	if err := a.keepRunner.Store.RememberAccount(ctx, "p", a.debrid.KeepCredentials()["p"], "acct", func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) VALUES(1,?,'HD',0,0)`, []any{film}},
		{`INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(1,'owner','1',0)`, nil},
		{`INSERT INTO keep_holds(id,release_id,size,selections,protocol,content_key,vault_key,name,created_at) VALUES(1,'rel',9,'[{"all":true}]','torrent',?,?,'Film.2020.1080p',0)`, []any{hash, "bt:" + hash}},
		{`INSERT INTO vault_releases(key,kind,name,title_key,tmdb,year,season,episode,size,segments,pack,off,len,crc,holders,source,added,last_used,private,profile_fp,info) VALUES(?,'torrent','n','t',0,0,0,0,0,0,'',0,0,7,'','',0,0,0,'','{}')`, []any{"bt:" + hash}},
		{`INSERT INTO keep_bindings(keep_id,title_key,hold_id,file_path,file_size,bound_by,release_id,payload_crc) VALUES(1,?,1,'film.mkv',9,'match','rel',7)`, []any{film}},
		{`INSERT INTO keep_routes(hold_id,provider_id,account_fp,selection,item_id,origin,status,updated_at) VALUES(1,'p','acct','{"all":true}','item','added','present',0)`, nil},
	} {
		if _, err := a.db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); a.keptRecord()(runCtx) }()
	defer func() { stop(); <-done }()
	kept := func() bool { return len(a.keptCopies(film, nil)) > 0 }
	for deadline := time.Now().Add(30 * time.Second); !kept(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no kept copy while on: %+v", a.keepMirror.Status())
		}
	}
	set := func(on bool) {
		t.Helper()
		if err := a.cfg.Update(func(c *config.Config) error { c.Keep.Enabled = on; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if got := a.keptContents(film); !slices.Equal(got, []string{hash}) {
		t.Errorf("the torrent of the kept copy: %q", got)
	}
	set(false)
	if kept() || a.keptContents(film) != nil {
		t.Error("Play gets the kept copy while Keep is off")
	}
	held, err := false, context.DeadlineExceeded
	for deadline := time.Now().Add(30 * time.Second); errors.Is(err, context.DeadlineExceeded) && time.Now().Before(deadline); {
		held, err = a.keepProtected(ctx, debrid.KeepRemoval{ProviderID: "p", ItemID: "item", InfoHash: hash}) // it gives a busy database half a second
	}
	if err != nil || !held {
		t.Errorf("protected while off: %t, %v", held, err)
	}
	set(true)
	for deadline := time.Now().Add(30 * time.Second); !kept(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no kept copy after switching on")
		}
	}
}

// offlineTransport answers no request.
type offlineTransport struct{}

func (offlineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline")
}
