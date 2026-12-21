package app

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeepStartup(t *testing.T) {
	ctx := t.Context()
	a, err := New(ctx, Options{DataDir: t.TempDir(), plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if !a.debrid.KeepProtectionInstalled() {
		t.Fatal("missing Keep protection")
	}
	r := a.keepRunner
	if r.Store == nil || r.Cluster != a.cluster || r.NewPass == nil || r.NewPass(r.Store) == nil || r.Reconcile == nil || r.Reconcile.Credentials == nil || r.Reconcile.Observe == nil || r.Reconcile.Evidence == nil || r.Reconcile.Removals == nil {
		t.Fatal("missing Keep sources or reconciliation")
	}
	// The Kept API writes through the runner's own store and reads current credentials.
	kept := a.keptService()
	if kept == nil || kept.Store != r.Store || kept.ProfileFor == nil || kept.Titles == nil || kept.Configured == nil || kept.Configured() == nil {
		t.Fatal("Kept API not on the runner's store")
	}
	if _, err := kept.ProfileFor(ctx, 0, core.MovieKey(424242)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("profile of an unknown title: %v", err)
	}
	// The Ready record reads the same credentials, builds in the
	// background and shows on the status page.
	if a.keepMirror == nil || a.keepMirror.Configured == nil || a.keepMirror.Configured() == nil {
		t.Fatal("Ready record not built with Keep credentials")
	}
	// Its hooks are on the store before anything runs: a write now is heard.
	before := a.keepMirror.Status().Pending
	if _, err := r.Store.Add(ctx, keep.Keep{TitleKey: core.MovieKey(424243)}, keep.Reason{Reason: "owner", Source: "test"}); err != nil {
		t.Fatal(err)
	}
	if a.keepMirror.Status().Pending <= before {
		t.Fatal("a write before the record ran was not heard")
	}
	run := a.keptRecord()
	if run == nil {
		t.Fatal("no Ready record loop")
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); run(runCtx) }()
	deadline := time.Now().Add(30 * time.Second)
	for !a.keepMirror.Status().Built {
		if time.Now().After(deadline) {
			t.Fatalf("Ready record not built: %+v", a.keepMirror.Status())
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-done
	if st, ok := a.keepStatus(ctx).(map[string]any); !ok || st["ready"] == nil {
		t.Fatalf("status %v", a.keepStatus(ctx))
	}
	// Before any leader runs, a removal can name a queue entry as its item.
	_, err = a.db.ExecContext(ctx, `INSERT INTO keep_dispatches(dispatch_id,provider_id,provider_kind,account_fp,credential_fp,content_key,purpose,job_id,keep_id,title_key,claim_id,install_id,node,state,item_id,queue_id,authorized_at,read_at,updated_at)
 VALUES ('d','p','torbox','account','fp','content','new',1,1,1,'own','install','other','pending','item','queue',1,1,1)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, claim string
		want      bool
	}{
		{"item", "other", true}, {"queue", "other", true}, {"item", "own", false}, {"unknown", "other", false},
	} {
		got, err := a.keepProtected(ctx, debrid.KeepRemoval{ProviderID: "p", ItemID: tc.id, ClaimID: tc.claim})
		if err != nil || got != tc.want {
			t.Errorf("%+v: protected=%v, err=%v", tc, got, err)
		}
	}
}

func TestKeepProtectionPendingIndex(t *testing.T) {
	for _, version := range []int{5, 8} {
		a := &App{db: store.OpenTest(t)}
		a.initKeep("")
		ctx := t.Context()
		if _, err := a.db.ExecContext(ctx, `UPDATE schema_migrations SET component='pending' WHERE component='keep' AND version=?`, version); err != nil {
			t.Fatal(err)
		}
		item := debrid.KeepRemoval{ProviderID: "p", ItemID: "item"}
		if held, err := a.keepProtected(ctx, item); !held && err == nil {
			t.Errorf("allowed before keep/%d", version)
		}
		if _, err := a.db.ExecContext(ctx, `UPDATE schema_migrations SET component='keep' WHERE component='pending' AND version=?`, version); err != nil {
			t.Fatal(err)
		}
		if held, err := a.keepProtected(ctx, item); held || err != nil {
			t.Errorf("kept after keep/%d: %v", version, err)
		}
	}
}
