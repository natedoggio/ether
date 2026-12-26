package keep

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// marks are the ways a block can know what it is of, for the torrent content that is
// offered as the release id: by that ID, by the torrent, and by nothing but the name that
// the title's copy of it had.
var blockKinds = []struct {
	name string
	had  bool // the title had a copy of it
	of   func(id, content string, r core.Release) bool
}{
	{"by its ID", false, func(id, _ string, r core.Release) bool { return r.ID == id }},
	{"by its torrent", false, func(_, content string, r core.Release) bool { return r.TorrentInfoHash() == content }},
	{"by its torrent, as that episode", false, func(_, content string, r core.Release) bool {
		return r.TorrentInfoHash() == content && r.Target != nil && r.Target.Season == 1 && r.Target.Episode == 1
	}},
	{"by its torrent, which it had", true, func(_, content string, r core.Release) bool { return r.TorrentInfoHash() == content }},
	{"by the name that it had", true, func(_, _ string, r core.Release) bool { return r.Name == oldName }},
}

const oldName = "Old.Name"

// loses has a keep lose its copy of a torrent, called by its old name, to a block.
func (h *household) loses(id int64, content string) {
	h.t.Helper()
	ctx := h.t.Context()
	k := must(h.s.Get(ctx, id))
	hold := must(h.s.PutHold(ctx, Hold{ReleaseID: "was", Protocol: core.ProtocolTorrent, ContentKey: content, Name: oldName}))
	must(h.db.ExecContext(ctx, `UPDATE keep_bindings SET hold_id=?,release_id='was',release_name=?,named_hold=?,ever_held=1 WHERE keep_id=?`, hold.ID, oldName, hold.ID, id))
	compared(h.t, h.s, h.s.changes.repairs)
	if got := losses(h.t, h.s); !strings.Contains(got, fmt.Sprint(k.ID, " refused")) {
		h.t.Fatalf("it is not refused: %s", got)
	}
	must(h.db.ExecContext(ctx, `UPDATE keep_losses SET why='another',due=0`))
}

// A refused release is offered on no way in, whatever its block knows of it: what else
// there is is taken.
func TestRefusedOnEveryWayIn(t *testing.T) {
	ways := []struct {
		name string
		does func(t *testing.T, refuse func(id, content string) RepairEnv, had bool) (got []string)
	}{
		{"a feed, for a title", func(t *testing.T, refuse func(id, content string) RepairEnv, had bool) []string {
			w := newFedHousehold(t)
			w.s.SetRepairs(refuse("bad@one", fedHash("bad")))
			j := w.waiting(core.MovieKey(1), nil)
			if had {
				w.loses(j.KeepID, fedHash("bad"))
				must(w.db.ExecContext(t.Context(), `UPDATE keep_jobs SET binding_revision=(SELECT revision FROM keep_bindings WHERE keep_id=keep_jobs.keep_id)`))
			}
			w.work()
			w.brings("bad", "one", filmName(1), 3)
			w.brings("good", "one", filmName(1), 2)
			w.told()
			return w.offered(j)
		}},
		{"a feed, for a season", func(t *testing.T, refuse func(id, content string) RepairEnv, had bool) []string {
			w := newFedHousehold(t)
			w.s.SetRepairs(refuse("bad@one", fedHash("bad")))
			w.keep(1, 1)
			if had {
				w.loses(must(w.s.Find(t.Context(), core.EpisodeKey(1, 1, 1), ScopeTitle, AutoSlot)).ID, fedHash("bad"))
			}
			w.brings("bad", "one", "Series.Number1.S01E01.1080p.WEB.H264-GRP", 3)
			w.brings("good", "one", "Series.Number1.S01E01.1080p.WEB.H264-NEW", 2)
			w.told()
			return w.sent
		}},
		{"a feed, for a better copy", func(t *testing.T, refuse func(id, content string) RepairEnv, had bool) []string {
			w := newCopyHousehold(t)
			w.s.SetRepairs(refuse("bad@one", fedHash("bad")))
			w.has(core.MovieKey(1), filmIn(1080))
			w.work()
			w.brings("bad", "one", filmIn(2160), 3)
			w.brings("good", "one", "Film.Number1.2020.2160p.WEB.H264-TWO", 2)
			w.told()
			_, offers := w.upgrades()
			return strings.Fields(strings.Join(offers, " "))
		}},
		{"the list of a season's search", func(t *testing.T, refuse func(id, content string) RepairEnv, had bool) []string {
			w := newHousehold(t)
			w.offers, w.answer = func(core.ListedEpisode) string { return "bad:3 good:2" }, core.SourceAnswered
			w.s.SetRepairs(refuse("bad", fedHash("bad")))
			w.keep(1, 1)
			if had {
				w.loses(must(w.s.Find(t.Context(), core.EpisodeKey(1, 1, 1), ScopeTitle, AutoSlot)).ID, fedHash("bad"))
			}
			w.work()
			return w.sent
		}},
	}
	for _, way := range ways {
		for _, m := range blockKinds {
			film := strings.HasSuffix(way.name, "title") || strings.HasSuffix(way.name, "copy")
			if film && strings.HasSuffix(m.name, "episode") || m.had && strings.HasSuffix(way.name, "better copy") {
				continue // it is none, or it has nothing to better
			}
			if strings.HasSuffix(way.name, "search") && strings.HasSuffix(m.name, "episode") {
				continue // TestNextStepOfABlockedEpisode
			}
			t.Run(way.name+", "+m.name, func(t *testing.T) {
				on := true
				refuse := func(id, content string) RepairEnv {
					return RepairEnv{Refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool { return on && m.of(id, content, r) }}
				}
				if got := way.does(t, refuse, m.had); !slices.Equal(got, []string{"good"}) {
					t.Errorf("took %v", got)
				}
				if m.had {
					return // it is taken as nothing else is: that is what it has
				}
				on = false
				if got := way.does(t, refuse, m.had); len(got) == 0 || got[0] != "bad" {
					t.Errorf("without a block it took %v", got)
				}
			})
		}
	}
}

// A pack of a season's list is refused an episode by the number of its story, which no key
// says of one with a key of its own.
func TestNextStepOfABlockedEpisode(t *testing.T) {
	for _, blocked := range []int{0, 1, 2} {
		c := newSeasonCase().missing(1, 1, "p:1*").each(func(e *missingEpisode) { e.About = Story{By: core.MetadataTVDB, ID: 5, Season: 3, Episode: 1} })
		c.facts.refusals = Refusals{refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
			return r.Target != nil && r.Target.Season == 3 && r.Target.Episode == blocked
		}}
		if got := nextStep(c.facts).String(); (got == "search") != (blocked == 1) {
			t.Errorf("episode %d is blocked: %s", blocked, got)
		}
	}
}

// What another version of an episode holds is taken when all that is better is blocked.
func TestNextStepBesideABlockedOffer(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		c := newSeasonCase().version(2, 1, 3, "p:2* h:1*").also(func(f *seasonFacts) {
			f.held, f.holders = []string{"h"}, map[string][]string{"h": {""}}
			f.refusals = Refusals{refused: func(_ core.RatingKey, r core.Release, _ time.Time) bool {
				return blocked && strings.HasPrefix(r.ID, "p/")
			}}
		})
		want := "get p by 101 for 101-103"
		if blocked {
			want = "bind 101-103 to h"
		}
		if got := nextStep(c.facts).String(); got != want {
			t.Errorf("blocked %v: %s, want %s", blocked, got, want)
		}
	}
}

// An episode waits for nothing that is refused it: not for the torrent that a job for others
// gets, and not for one that is held and cannot be read now.
func TestNextStepWaitsForNothingBlocked(t *testing.T) {
	refused := func(blocked bool) Refusals {
		return Refusals{refused: func(title core.RatingKey, r core.Release, _ time.Time) bool {
			return blocked && title == 2 && r.InfoHash == "p"
		}}
	}
	for _, tc := range []struct {
		name string
		of   *seasonCase
		want [2]string // not blocked, and blocked
	}{
		{"on its way", newSeasonCase().missing(2, 2, "p:2* e#:1").also(func(f *seasonFacts) { f.leads = []seasonLead{{Job: 1, Content: "p", Keeps: []int64{1, 2}}} }), [2]string{"rest", "get e2 by 2 for 2"}},
		{"held, and unclear", newSeasonCase().missing(2, 2, "e#:1").also(func(f *seasonFacts) {
			f.held, f.reads = []string{"p"}, []seasonRead{{Content: "p", Unsure: []int64{2}, Until: ms(f.now.Add(time.Hour)), Again: ms(f.now.Add(time.Minute)), Unclear: 1}}
		}), [2]string{"wait", "get e2 by 2 for 2"}},
	} {
		for i, blocked := range []bool{false, true} {
			tc.of.facts.refusals = refused(blocked)
			if got := nextStep(tc.of.facts).String(); !strings.HasPrefix(got, tc.want[i]) {
				t.Errorf("%s, blocked %v: %s, want %s", tc.name, blocked, got, tc.want[i])
			}
		}
	}
}

// Episodes that are bound to one torrent together go each by its own block: one that is
// refused holds up none of the others.
func TestOneRefusedEpisodeOfAPage(t *testing.T) {
	two := sxe(1, 2)
	w, fills := heldShow(t, 4)
	w.s.SetRepairs(RepairEnv{Refused: func(key core.RatingKey, r core.Release, _ time.Time) bool {
		return key == two && r.TorrentInfoHash() == hashOf(1)
	}})
	bound, err := w.s.BindHeld(t.Context(), w.show.ID, SeasonSeen{}, hashOf(1), fills, fine)
	if err != nil || len(bound) != 2 || slices.Contains(bound, w.find(two).ID) {
		t.Errorf("bound %v, %v", bound, err)
	}
}

// Nothing is said to be bound that is not: the add of a release that was blocked meanwhile
// is followed, and its title has none.
func TestPublishOfARefusedAdd(t *testing.T) {
	w, _ := newListWorld(t)
	ctx := t.Context()
	k := must(w.s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Profile: "4K"}, owner))
	j := must(w.s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	w.s.SetRepairs(RepairEnv{Refused: func(core.RatingKey, core.Release, time.Time) bool { return true }})
	h := Hold{ReleaseID: "r", Protocol: core.ProtocolTorrent, ContentKey: hashOf(1), Name: "Film"}
	err := w.s.Publish(ctx, j, h, Route{ProviderID: "p", AccountFP: "a", ItemID: "i", Origin: OriginAdded, Status: RoutePresent, Selection: Selection{All: true}, SeenAt: w.clock.db}, Binding{FilePath: "f", BoundBy: BoundByAdd})
	if err != ErrStale {
		t.Errorf("published: %v", err)
	}
	wantSaid(t, w.s, core.MovieKey(1), "kept owner")
	if b := must(w.s.Bindings(ctx, k.ID))[0]; b.HoldID != 0 || len(must(w.s.AllRoutes(ctx, 1))) != 1 {
		t.Errorf("bound %+v", b)
	}
}

// Every function that sends an add, downloads an NZB, has files selected, begins a job for one release or
// binds a title asks whether a person blocks it, or is here with the one that does.
func TestWhoAsksForBlocks(t *testing.T) {
	const asks = "asks"
	known := map[string]string{
		"setChoice":           asks,
		"mayBind":             asks,
		"bindPage":            "mayBind",
		"replaceChoice":       "setChoice",
		"bindLocked":          "setChoice",
		"Bind":                "setChoice",
		"Unbind":              "takes a copy away",
		"Publish":             "setChoice",
		"SettleDispatch":      "setChoice",
		"BindHeld":            "bindAll",
		"BindVersions":        "bindAll",
		"bindAll":             "bindPage",
		"bindFound":           "bindPage",
		"bring":               "bindPage",
		"bringShow":           "bindPage",
		"standUp":             "formerAllowed",
		"formerAllowed":       asks,
		"changeVersions":      "formerCopies",
		"upgradeTo":           "offerCopies",
		"offerCopies":         asks,
		"onTheWay":            "offerCopies",
		"upgradeEach":         "betterThan",
		"betterThan":          asks,
		"act":                 "a person presses, and the job searches",
		"offerFed":            "offerTitle",
		"offerTitle":          asks,
		"offer":               "the job that tries it: match.match",
		"startSeasonJob":      "nextStep",
		"startLead":           "nextStep",
		"nextStep":            asks,
		"repairTorrent":       "lostTitles",
		"lostTitles":          asks,
		"BindSelection":       "bindSelection",
		"match.send":          asks,
		"match.bindSelection": asks,
		"match.getNZB":        asks,
		"match.fetchNZB":      "getNZB",
		"match.resume":        asks,
		"match.ownAdd":        asks,
		"match.match":         asks,
		"match.bindEpisodes":  "bindPage",
		"match.publish":       "setChoice",
		"match.Finder.known":  asks,
		// These have a title wait for a release.
		"waits":             asks,
		"match.waitsOrAnew": "match",
		"match.addsClosed":  "match", // which goes by what it was lent
		"match.execute":     "match",
	}
	does := map[string]bool{"setChoice": true, "bindPage": true, "bindLocked": true, "replaceChoice": true, "bindFound": true, "BindHeld": true, "BindVersions": true, "bindAll": true, "startSeasonJob": true, "upgradeTo": true,
		"startUpgrade": true, "offerFed": true, "BeginDispatch": true, "BindSelection": true, "BindJobSelection": true, "ResumeSelection": true, "standUp": true, "Fetch": true, "isFor": true, "OpenAdds": true}
	question := map[string]bool{"refuses": true, "refusesRelease": true, "Covers": true, "refusesChoice": true, "formerAllowed": true}
	found := map[string]bool{}
	for dir, of := range map[string]string{".": "", "match": "match."} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatal(dir, err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			tree := must(parser.ParseFile(token.NewFileSet(), file, nil, 0))
			for _, d := range tree.Decls {
				f, ok := d.(*ast.FuncDecl)
				if !ok || f.Body == nil {
					continue
				}
				acts, asked := false, false
				ast.Inspect(f.Body, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.CallExpr:
						name := ""
						switch fun := n.Fun.(type) {
						case *ast.SelectorExpr:
							name = fun.Sel.Name
							if x, ok := fun.X.(*ast.Ident); ok && (name == "Add" && x.Name == "p" || name == "Publish" && x.Name == "tx") {
								acts = true
							}
						case *ast.Ident:
							name = fun.Name
						}
						acts, asked = acts || does[name], asked || question[name]
					case *ast.BasicLit:
						acts = acts || strings.Contains(n.Value, "UPDATE keep_bindings SET hold_id=")
					}
					return true
				})
				name := of + f.Name.Name
				if f.Recv != nil && f.Name.Name == "known" {
					if to, ok := f.Recv.List[0].Type.(*ast.StarExpr); ok {
						name = of + to.X.(*ast.Ident).Name + ".known"
					}
				}
				who, listed := known[name]
				if listed {
					found[name] = true
				}
				if acts && !listed {
					t.Errorf("%s: %s sends, selects, binds or waits for a release, and nobody says who asks for blocks", file, name)
				} else if who == asks && !asked {
					t.Errorf("%s: %s does not ask", file, name)
				}
			}
		}
	}
	for name := range known {
		if !found[name] {
			t.Errorf("%s is no more", name)
		}
	}
}
