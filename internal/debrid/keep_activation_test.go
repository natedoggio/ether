package debrid

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// activatedKinds is where Keep adds are on, written out apart from
// the table (keepPolicy.on): on a standalone server, Real-Debrid, TorBox,
// AllDebrid and Offcloud; on a cluster, nothing.
func activatedKinds(clustered bool) []string {
	if clustered {
		return nil
	}
	return []string{config.DebridRealDebrid, config.DebridTorBox, config.DebridAllDebrid, config.DebridOffcloud}
}

// The activation table decides, for every provider kind and both
// topologies, whether a Keep add can leave: the switch, whether an
// account of the kind counts as able to take Keep adds, whether a Keep
// add reaches the provider, and whether Real-Debrid's selection may
// resume. Nothing else switches a kind on.
func TestKeepActivation(t *testing.T) {
	for _, clustered := range []bool{false, true} {
		for _, kind := range lifecycleKinds {
			t.Run(fmt.Sprintf("clustered=%t/%s", clustered, kind), func(t *testing.T) {
				want := slices.Contains(activatedKinds(clustered), kind)
				f := newLifecycle(t, kind, "ready")
				s := f.service(nil, nil)
				s.ActivateKeep(clustered)
				if got := s.keepAdds.enabled(keepClass(kind)); got != want {
					t.Fatalf("switch on %t, want %t", got, want)
				}
				if keeps := want || !clustered && slices.Contains(keepServingKinds, kind); kind != "plugin" && s.KeepAvailable() != keeps {
					t.Fatalf("an enabled %s account keeps titles: %t, want %t", kind, !keeps, keeps)
				}
				claim := KeepClaim{InstallID: claimTestInstall, Lane: "keep-add", State: claimAcked, Origin: originCreated, Proof: proofStrong, ItemKind: itemTorrent, ItemID: "77"}
				// Selection resume is Real-Debrid's alone and follows its switch.
				if got := s.KeepResumeStop(claim, "77", testHash, KeepContent{}, true) == ""; got != slices.Contains(activatedKinds(clustered), config.DebridRealDebrid) {
					t.Fatalf("selection resume %t", got)
				}
				if want || kind == "plugin" {
					return
				}
				before := f.requests.Load()
				rcpt, err := s.AcquireForKeep(t.Context(), s.active()[0].config().ID, keepAuthorized(KeepAdd{Purpose: KeepPurposeNew, Release: keepRelease()}))
				if !errors.Is(err, ErrKeepAddsOff) || rcpt.Outcome != KeepUnsent || f.requests.Load() != before || f.adds.Load() != 0 {
					t.Fatalf("switched off: %v, receipt %+v, requests %d", err, rcpt, f.requests.Load()-before)
				}
			})
		}
	}
}

// A disabled account of an activated kind takes no Keep adds, and a
// standalone server that restarts clustered has every kind off. The table
// names only measured provider kinds.
func TestKeepActivationAccountsAndTopology(t *testing.T) {
	f := newLifecycle(t, config.DebridRealDebrid, "ready")
	s := f.serviceAs(nil, nil, "off:account")
	s.ActivateKeep(false)
	if s.KeepAvailable() {
		t.Fatal("a disabled Real-Debrid account takes Keep adds")
	}
	s = f.service(nil, nil)
	s.ActivateKeep(false)
	want := slices.Concat(activatedKinds(false), keepServingKinds)
	if got := s.KeepKinds(); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("standalone kinds %v", got)
	}
	s.ActivateKeep(true)
	if got := s.KeepKinds(); len(got) != 0 {
		t.Fatalf("clustered kinds %v", got)
	}
	for _, kind := range config.DebridKinds {
		if s.keepAdds.enabled(kind) {
			t.Fatalf("%s still on after the cluster activation", kind)
		}
	}
	if s.KeepAvailable() {
		t.Fatal("clustered: an account takes Keep adds")
	}
	for kind, policy := range keepPolicies {
		if !policy.on {
			continue
		}
		if err := keepGap(kind, policy); err != nil || !slices.Contains(config.DebridKinds, kind) {
			t.Fatalf("activated kind %s: %v", kind, err)
		}
	}
	if s := NewService(config.Debrid{}, Options{}); s.KeepAvailable() {
		t.Fatal("no account takes Keep adds")
	}
}

// A kind is on only with everything an add needs behind it: whichever of it is
// taken away, its row alone switches nothing on.
func TestKeepActivationRefusesAGap(t *testing.T) {
	const kind = config.DebridTorBox
	whole, torrin := keepPolicies[kind], keepPolicies[config.DebridTorrin]
	t.Cleanup(func() { keepPolicies[kind], keepPolicies[config.DebridTorrin] = whole, torrin })
	on := func() []string {
		s := newLifecycle(t, kind, "ready").service(nil, nil)
		s.ActivateKeep(false)
		return s.KeepKinds()
	}
	for name, take := range map[string]func(*keepPolicy){
		"nothing":                        func(*keepPolicy) {},
		"a rule for adds":                func(p *keepPolicy) { p.adds = false },
		"its word on a gone item":        func(p *keepPolicy) { p.gone = false },
		"a Play that opens what is kept": func(p *keepPolicy) { p.opens = false },
	} {
		policy := whole
		take(&policy)
		keepPolicies[kind] = policy
		if got := slices.Contains(on(), kind); got != (name == "nothing") {
			t.Errorf("without %s: on %t", name, got)
		}
	}
	torrinOn := torrin
	torrinOn.on, torrinOn.adds = true, true
	keepPolicies[config.DebridTorrin] = torrinOn // it has no pace
	if slices.Contains(on(), config.DebridTorrin) {
		t.Error("on without a pace")
	}
}

// An account takes Keep adds only when the service uses it for anything:
// one operator policy forbids, or one whose provider failed to build, does
// not count, as a send to it finds no provider.
func TestKeepAvailableUsesActiveAccounts(t *testing.T) {
	for _, kind := range []string{config.DebridRealDebrid, config.DebridTorBox, config.DebridAllDebrid} {
		cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "a", Kind: kind, Enabled: true, APIKey: testKey}}}
		cases := []struct {
			name   string
			broken bool
			policy func(string) bool
			want   bool
		}{
			{"usable", false, nil, true},
			{"policy forbids the kind", false, func(k string) bool { return k != kind }, false},
			{"provider failed to build", true, nil, false},
		}
		for _, c := range cases {
			t.Run(kind+"/"+c.name, func(t *testing.T) {
				config.SetDebridKindAllowedFunc(c.policy)
				t.Cleanup(func() { config.SetDebridKindAllowedFunc(nil) })
				opts := Options{}
				if c.broken {
					opts.NewProvider = func(config.DebridProvider, ProviderOptions) (Provider, error) {
						return nil, errors.New("no provider")
					}
				}
				s := NewService(cfg, opts)
				s.ActivateKeep(false)
				if got := s.KeepAvailable(); got != c.want {
					t.Fatalf("available %t, want %t", got, c.want)
				}
				if got := s.entryByID("a") != nil; got != c.want {
					t.Fatalf("a send finds the account: %t, available says %t", got, c.want)
				}
			})
		}
	}
}

// Ordinary Play acquisition is the same whether Keep adds are on or not:
// the same requests, adds, removals, claims and result for every provider
// kind, a cached add, a refused one, an uncached trial Play removes and an
// uncached add left downloading.
func TestKeepActivationLeavesPlayUnchanged(t *testing.T) {
	for _, kind := range lifecycleKinds {
		if kind == "plugin" {
			continue
		}
		for _, state := range []string{"ready", "refuse", "cleanup", "pending"} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				type outcome struct {
					err            string
					adds, requests int32
					removes        int
					payload        bool // the payload names the test server, which differs per run
					claims         string
				}
				run := func(activate bool) outcome {
					f := newLifecycle(t, kind, state)
					db := store.OpenTest(t)
					s := f.service(db, nil)
					if activate {
						s.ActivateKeep(false)
					}
					p, err := s.Acquire(core.WithExplicitPlay(t.Context()), keepRelease())
					o := outcome{adds: f.adds.Load(), requests: f.requests.Load(), removes: int(f.removes.Load()), payload: len(p) > 0}
					if err != nil {
						o.err = err.Error()
					}
					cleanup := state == "cleanup"
					if cleanup {
						// Play removes its trial on its own goroutine; how far
						// that has got (armed, sent, confirmed) varies from run
						// to run with Keep adds off as well. That Play decided
						// to remove it is compared.
						o.requests, o.removes = 0, 0
					}
					s.Close()
					rows, qerr := db.QueryContext(t.Context(), `SELECT lane, state, item_kind, COALESCE(remove_state,'') FROM debrid_claims ORDER BY claim_id`)
					if qerr != nil {
						t.Fatal(qerr)
					}
					defer rows.Close()
					for rows.Next() {
						var lane, st, item, removal string
						if err := rows.Scan(&lane, &st, &item, &removal); err != nil {
							t.Fatal(err)
						}
						if cleanup && (removal == removeDue || removal == removeStarting || removal == "removed") {
							removal = "remove"
						}
						o.claims += lane + "/" + st + "/" + item + "/" + removal + ";"
					}
					return o
				}
				if off, on := run(false), run(true); off != on {
					t.Fatalf("Keep adds off %+v, on %+v", off, on)
				}
			})
		}
	}
}
