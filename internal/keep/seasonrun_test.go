package keep

import (
	"cmp"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// household has kept shows, a leader's term that gets their episodes, and what it
// asks scripted: the sources, the accounts and the files of a torrent.
type household struct {
	t       *testing.T
	s       *Store
	db      *sql.DB
	clock   *testClock
	seasons *Seasons
	svc     Service // the seasons search with
	episode map[core.RatingKey]core.ListedEpisode

	// offers is what a search finds, "pack:2* web:1" as in TestNextStep, for an
	// episode; answer how the source takes part.
	offers func(core.ListedEpisode) string
	lists  map[string]string // the same for all episodes, by the profile
	answer core.SourceAnswer
	// answersOf are how the sources of a profile take part, where these are others (under).
	answersOf map[string]core.SourceAnswer
	without   map[string]bool // the profiles that have no source of torrents
	ranked    []string        // the profiles that each search was for, by episode
	// ends is how a send ends, "" for a finished item; files whether a torrent
	// has the episode's.
	ends  func(release string) string
	files func(release string, e core.ListedEpisode) bool
	// refuses is what the binding of a title says of a blocked torrent, nil for none.
	refuses func(key core.RatingKey, content string) bool
	adds    bool
	known   bool
	lacks   bool          // a source is missing from every search
	feeds   func() *Feeds // of every term
	world   []*testSource // the sources, instead of answer (seasonwait_test.go)

	searches []string // the seasons, as "1/2"
	at       []time.Time
	sent     []string // releases
	reads    []string // the torrents whose files were read for others
	names    map[string]string
	added    map[int64]bool // the jobs whose send is in sent

	order core.EpisodeOrder // of the shows
}

func newHousehold(t *testing.T) *household {
	t.Helper()
	s, db, clock := newTestStore(t)
	must(db.ExecContext(t.Context(), pinsTable))
	h := &household{t: t, s: s, db: db, clock: clock, episode: map[core.RatingKey]core.ListedEpisode{}, adds: true, known: true, names: map[string]string{}, added: map[int64]bool{},
		offers: func(e core.ListedEpisode) string {
			return fmt.Sprintf("p%d.%d:2* e%d:2", e.Key.Parent().Parent().TMDB(), e.Season, e.Episode)
		},
		ends: func(string) string { return "" }, files: func(string, core.ListedEpisode) bool { return true }}
	h.term()
	return h
}

// searched is what the searches of the first season so far say of an episode.
func (h *household) searched(show int64, episode int) SeasonWait {
	h.t.Helper()
	k := must(h.s.Find(h.t.Context(), core.EpisodeKey(show, 1, episode), ScopeTitle, AutoSlot))
	return must(h.s.SeasonWaits(h.t.Context(), core.ShowKey(show), 1))[k.ID]
}

// term begins a new term of the leader, which knows nothing of the one before.
func (h *household) term() {
	svc := wishes(h.s)
	svc.Season = func(t *core.Title) (int, bool) { return t.Season, true }
	svc.CatalogTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		e := h.episode[key]
		return &core.Title{Key: key, Type: core.TypeEpisode, IDs: e.IDs, ShowTitle: "Harbour", Season: e.Season, Episode: e.Episode, Released: e.AirDate, EpisodeOrder: h.order}, nil
	}
	svc.ReviewSeason = handedOn(func(ctx context.Context, of []core.KeepSeasonEpisode) (out []core.KeepSeasonReview, _ error) {
		var askers []core.KeepAsker
		for _, o := range of {
			if !slices.Contains(askers, o.KeepAsker) {
				askers = append(askers, o.KeepAsker)
			}
		}
		own, alones := map[core.KeepAsker]*core.SourceAnswers{}, []context.Context{}
		for _, as := range askers {
			alone, by := core.WithSourceAnswers(context.Background())
			own[as], alones = by, append(alones, alone)
			answer, other := ofAsker(h.answersOf, as)
			if h.ranked = append(h.ranked, as.Profile); !other {
				answer = h.answer
			}
			if without, _ := ofAsker(h.without, as); !without && h.world == nil {
				core.NoteSourceAnswer(ctx, answer, time.Time{})
				core.NoteSourceAnswer(alone, answer, time.Time{})
			}
		}
		lacks := h.lacks
		for _, s := range h.world {
			of, part := core.IndexerSource{ID: s.id}, s.ask(h.clock.db)
			lacks = lacks || !part.Answered()
			core.NoteSourcePart(ctx, of, part)
			for _, alone := range alones {
				core.NoteSourcePart(alone, of, part)
			}
		}
		first := h.episode[of[0].Title.Key]
		h.searches = append(h.searches, fmt.Sprint(first.Key.Parent().Parent().TMDB(), "/", first.Season))
		h.at = append(h.at, h.clock.db)
		for _, o := range of {
			e := h.episode[o.Title.Key]
			how, other := ofAsker(h.answersOf, o.KeepAsker)
			without, _ := ofAsker(h.without, o.KeepAsker)
			r := core.KeepReview{Ranked: true, Silent: without || other && how != core.SourceAnswered, Answers: own[o.KeepAsker]}
			found, ok := ofAsker(h.lists, o.KeepAsker)
			if !ok {
				found = h.offers(e)
			}
			if r.Silent {
				found = ""
			}
			for _, name := range strings.Fields(found) {
				name, step, _ := strings.Cut(name, ":")
				var n int
				fmt.Sscan(strings.Trim(step, "*!"), &n)
				content := fmt.Sprintf("%x", sha1.Sum([]byte(name)))
				h.names[content] = name
				rel := core.Release{ID: name, Name: "Harbour.S01E01.1080p.WEB.H264-GRP", InfoHash: content, IndexerID: "ix", Protocol: core.ProtocolTorrent, Size: 9}
				if strings.HasPrefix(name, "nzb") {
					rel.Protocol, rel.InfoHash, rel.GUID, rel.NZBURL = core.ProtocolUsenet, "", name, "https://ix.invalid/"+name
				}
				if rel.Info.Seasons = []int{e.Season}; strings.Contains(step, "*") {
					rel.Info.FullSeason, rel.Name = true, fmt.Sprintf("Harbour.S%02d.1080p.WEB.H264-GRP", e.Season)
				}
				r.Eligible, r.Steps = append(r.Eligible, rel), append(r.Steps, n)
			}
			review := core.KeepSeasonReview{KeepReview: r}
			if review.IndexerRows = len(r.Eligible); lacks {
				review.Err = core.ErrSourceUnavailable
			}
			out = append(out, review)
		}
		return out, nil
	})
	h.s.SetSeasonSources(func(as core.KeepAsker) (bool, bool) {
		without, _ := ofAsker(h.without, as)
		return !without, true
	})
	h.svc = svc
	h.seasons = &Seasons{Store: h.s, Search: svc.SearchSeasonAuto, Bind: h.bind, AddsOn: func() bool { return h.adds }, Takers: func() []string { return []string{"cred"} }, Feeds: h.feeds,
		Known:      func(context.Context) (bool, error) { return h.known, nil },
		Searchable: func(context.Context, core.RatingKey) (bool, error) { return true, nil },
		Turns: func(context.Context, core.KeepAsker, bool, bool) (turns []core.SourceTurn, known bool) {
			for _, s := range h.world {
				after := max(0, s.open.Sub(h.clock.db))
				if s.near {
					after = 30 * time.Second
				}
				turns = append(turns, core.SourceTurn{ID: s.id, After: after, Broken: s.failed, Keep: func() { s.kept++ }})
			}
			return turns, h.world != nil
		}}
}

// ofAsker is what a test says of a version, "profile@version", or else of a profile.
func ofAsker[T any](of map[string]T, as core.KeepAsker) (T, bool) {
	if own, ok := of[as.Profile+"@"+as.Version]; ok {
		return own, true
	}
	v, ok := of[as.Profile]
	return v, ok
}

// gains tells of a source that all versions of the shows can use since.
// However often the sources change before a turn takes note, a version is told of once.
func TestSourceAddedTwice(t *testing.T) {
	var s Seasons
	a, b := core.KeepAsker{Profile: "HD"}, core.KeepAsker{Version: "uhd", Profile: "HD"}
	s.SourceAdded([]core.KeepAsker{a})
	s.SourceAdded([]core.KeepAsker{b, a})
	s.SourceAdded([]core.KeepAsker{a, b})
	if !slices.Equal(s.gained, []core.KeepAsker{a, b}) {
		t.Errorf("%v", s.gained)
	}
}

func (h *household) gains() { h.seasons.SourceAdded(showAskers(h.t, h.s)) }

// showAskers are the versions of all shows.
func showAskers(t *testing.T, s *Store) (of []core.KeepAsker) {
	t.Helper()
	check(t, s.each(t.Context(), `SELECT DISTINCT slot,profile FROM keep_titles WHERE scope='show'`, func(rows *sql.Rows) error {
		var slot, profile string
		err := rows.Scan(&slot, &profile)
		of = append(of, core.KeepAskerFor(slot, profile))
		return err
	}))
	return of
}

// sources has the household have a source of torrents, for whatever profile, only while on
// says so. It holds for this term.
func (h *household) sources(on func() bool) {
	h.seasons.Sources = on
	h.s.SetSeasonSources(func(core.KeepAsker) (bool, bool) { return on(), true })
}

// keep keeps a show with seasons of so many episodes, out for long.
func (h *household) keep(show int64, seasons ...int) Keep {
	h.t.Helper()
	for i, n := range seasons {
		for e := 1; e <= n; e++ {
			h.airs(show, i+1, e, day(1).AddDate(i, 0, e))
		}
	}
	k := must(wishes(h.s).KeepShow(h.t.Context(), keeper, core.ShowKey(show), nil))
	h.pass(k)
	return k
}

// under gives a show, or the one episode n of its first season, another profile, whose
// sources take part so.
func (h *household) under(show int64, n int, profile string, answer core.SourceAnswer) {
	h.t.Helper()
	if h.answersOf == nil {
		h.answersOf = map[string]core.SourceAnswer{}
	}
	h.answersOf[profile] = answer
	h.set(show, n, profile)
}

func (h *household) set(show int64, n int, profile string) {
	h.t.Helper()
	first, last := core.EpisodeKey(show, 0, 0), core.EpisodeKey(show+1, 0, 0)-1
	if n != 0 {
		first, last = core.EpisodeKey(show, 1, n), core.EpisodeKey(show, 1, n)
	}
	must(h.db.ExecContext(h.t.Context(), `UPDATE keep_titles SET profile=? WHERE title_key BETWEEN ? AND ? OR title_key=? AND ?=0`, profile, first, last, core.ShowKey(show), n))
	if n != 0 { // else the show gives it its own again
		must(h.db.ExecContext(h.t.Context(), `INSERT INTO keep_reasons(keep_id,reason,source,created_at) VALUES(?,?,?,0)`, h.of(show, 1, n).ID, owner2.reason().Reason, owner2.reason().Source))
	}
}

// inUse is the one account, by its provider.
func (h *household) inUse() map[string]string { return map[string]string{"rd": "a"} }

func (h *household) airs(show int64, season, n int, at time.Time) {
	key := core.EpisodeKey(show, season, n)
	h.episode[key] = core.ListedEpisode{Key: key, Season: season, Episode: n, IDs: core.IDs{TMDB: show*10000 + int64(season*100+n)}, AirDate: at}
}

func (h *household) pass(k Keep) {
	h.t.Helper()
	check(h.t, h.tryPass(k))
}

// list is what the catalogue has of a show.
func (h *household) list(show core.RatingKey) core.EpisodeList {
	l := core.EpisodeList{Show: show, Listed: true, Order: h.order}
	for _, e := range h.episode {
		if e.Key.Parent().Parent() == show {
			l.Episodes = append(l.Episodes, e)
			if !slices.ContainsFunc(l.Seasons, func(s core.ListedSeason) bool { return s.Season == e.Season }) {
				l.Seasons = append(l.Seasons, core.ListedSeason{Season: e.Season, Whole: true})
			}
		}
	}
	slices.SortFunc(l.Episodes, func(a, b core.ListedEpisode) int { return a.Season*1000 + a.Episode - b.Season*1000 - b.Episode })
	slices.SortFunc(l.Seasons, func(a, b core.ListedSeason) int { return a.Season - b.Season })
	return l
}

func (h *household) tryPass(k Keep) error {
	l := h.list(k.TitleKey)
	for done := false; !done; {
		var err error
		if _, done, err = h.s.ReconcileShow(h.t.Context(), k.ID, func(context.Context, core.RatingKey) (core.EpisodeList, error) { return l, nil }, 50); err != nil {
			return err
		}
	}
	return nil
}

// tie binds a keep to the torrent, as its job or a page would.
func (h *household) tie(keep int64, content string) {
	h.t.Helper()
	check(h.t, h.tieIn(h.t.Context(), h.s, keep, content))
}

func (h *household) tieIn(ctx context.Context, s *Store, keep int64, content string) error {
	k := must(s.Get(ctx, keep))
	b := must(s.Bindings(ctx, keep))[0]
	name := fmt.Sprintf("Harbour.S%02d.1080p.WEB.H264-GRP", k.TitleKey.Season())
	if strings.HasPrefix(h.names[content], "e") {
		name = fmt.Sprintf("Harbour.S%02dE%02d.1080p.WEB.H264-GRP", k.TitleKey.Season(), k.TitleKey.Episode())
	}
	hold, err := s.PutHold(ctx, Hold{Protocol: core.ProtocolTorrent, ContentKey: content, VaultKey: "v" + content, Name: name})
	if err != nil {
		return err
	}
	return errors.Join(s.PutRoute(ctx, Route{HoldID: hold.ID, ProviderID: "rd", AccountFP: "a", ItemID: content, Origin: OriginAdded, Status: RoutePresent, SeenAt: h.clock.db}),
		s.Bind(ctx, Binding{KeepID: keep, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: b.Revision, HoldID: hold.ID, BoundBy: BoundByAdd, FilePath: "f", BoundAt: h.clock.db}))
}

func (h *household) bind(ctx context.Context, _ int64, _ SeasonSeen, content string, keeps []int64) (map[int64]Filled, error) {
	h.reads = append(h.reads, h.names[content])
	out := map[int64]Filled{}
	return out, h.s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		s := h.s.WithTx(tx)
		vacant := must(s.Vacancies(ctx, keeps))
		for _, id := range keeps {
			v, ok := vacant[id]
			switch {
			case !ok || h.refuses != nil && h.refuses(v.TitleKey, content):
				out[id] = FilledSkipped
			case !h.files(h.names[content], h.episode[v.TitleKey]):
				out[id] = FilledAbsent
			default:
				if err := h.tieIn(ctx, s, id, content); err != nil {
					return err
				}
				out[id] = FilledBound
			}
		}
		return nil
	})
}

// jobs has the runner work off the leads. It returns how many there were.
func (h *household) jobs() (n int) {
	h.t.Helper()
	n, err := h.tryJobs()
	check(h.t, err)
	return n
}

// tryJobs is jobs until a write fails. As with the runner a send is written down
// before it goes out, and is not made again by the same job.
func (h *household) tryJobs() (n int, err error) {
	ctx := h.t.Context()
	due, err := h.s.DueJobs(ctx, 100)
	if err != nil {
		return 0, err
	}
	for _, j := range due {
		if j.Kind != JobSeason {
			continue
		}
		n++
		p, _ := ParsePick(j.ResumeRelease)
		if p.Protocol == UsenetProtocol { // what is saved counts as a torrent that is held here
			p.Content = fmt.Sprintf("%x", sha1.Sum([]byte(p.GUID)))
		}
		name := h.names[p.Content]
		k := must(h.s.Get(ctx, j.KeepID))
		end := ""
		noRoom := func(until time.Time) error {
			j.EndSeason(EndNoRoom, until)
			_, err := h.s.UpdateJob(ctx, j)
			return err
		}
		if _, _, err := h.s.TorrentHold(ctx, p.Content); errors.Is(err, ErrNotFound) {
			if full, err := h.s.FullAccounts(ctx, []string{"cred"}, h.clock.db); err != nil {
				return n, err
			} else if len(full) > 0 {
				if err := noRoom(full["cred"]); err != nil {
					return n, err
				}
				continue
			}
			if end = h.ends(name); end != AttemptUnfit {
				if j.Adds == 0 {
					j.Adds++
					if j, err = h.s.UpdateJob(ctx, j); err != nil {
						return n, err
					}
				}
				if !h.added[j.ID] {
					h.added[j.ID], h.sent = true, append(h.sent, name)
				}
			}
		}
		if end == "" && !h.files(name, h.episode[k.TitleKey]) {
			end = AttemptNoFile
		}
		if end == "" {
			// One transaction, as a settlement; the wake after it can be lost.
			if err := h.s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
				in := h.s.WithTx(tx)
				j.Status, j.Outcome = JobDone, JobNone
				if _, err := in.UpdateJob(ctx, j); err != nil {
					return err
				}
				return h.tieIn(ctx, in, j.KeepID, p.Content)
			}); err != nil {
				return n, err
			}
			if err := h.s.AskShow(ctx, j.KeepID); err != nil {
				return n, err
			}
			continue
		}
		a := Attempt{ReleaseID: p.Release, Content: p.Content, Outcome: end}
		if end == attemptStalled {
			a.Account = "a"
		}
		j.Attempts = append(j.Attempts, a)
		if end == attemptFull {
			until := h.clock.db.Add(HeldFor)
			if err := h.s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
				return h.s.WithTx(tx).noteFull(ctx, "cred", until, h.clock.db)
			}); err != nil {
				return n, err
			}
			if err := noRoom(until); err != nil {
				return n, err
			}
			continue
		}
		j.EndSeason(EndOf(a, "", h.clock.db))
		if _, err := h.s.UpdateJob(ctx, j); err != nil {
			return n, err
		}
	}
	return n, nil
}

// work does all that can be done at this time and says how long the seasons wait.
func (h *household) work() time.Duration {
	h.t.Helper()
	for range 20000 {
		did, wait, err := h.seasons.Next(h.t.Context())
		if err != nil {
			h.t.Fatal(err)
		}
		if !did && h.jobs() == 0 {
			return wait
		}
	}
	h.t.Fatal("no end")
	return 0
}

// days goes on for a while, waking only when the seasons say so and for the
// passes of the shows, one a day.
func (h *household) days(n int, shows ...Keep) {
	h.t.Helper()
	end := h.clock.db.Add(time.Duration(n) * 24 * time.Hour)
	pass := h.clock.db.Add(24 * time.Hour)
	for {
		at := pass
		if wait := h.work(); wait > 0 && h.clock.db.Add(wait).Before(at) {
			at = h.clock.db.Add(wait)
		}
		if !at.Before(end) {
			h.clock.db, h.clock.t = end, end
			return
		}
		h.clock.db, h.clock.t = at, at
		if at.Equal(pass) {
			pass = pass.Add(24 * time.Hour)
			for _, k := range shows {
				h.pass(k)
			}
		}
	}
}

// missing are how many of a show's kept episodes have no copy.
func (h *household) missing() (n int) {
	h.t.Helper()
	check(h.t, h.db.QueryRowContext(h.t.Context(), `SELECT COUNT(*) FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id WHERE k.scope='title' AND b.hold_id IS NULL`).Scan(&n))
	return n
}

// has says how many episodes have a copy from each release, by the versions.
func (h *household) has() string {
	h.t.Helper()
	n := map[string]int{}
	check(h.t, h.s.each(h.t.Context(), `SELECT k.slot,COALESCE((SELECT content_key FROM keep_holds WHERE id=b.hold_id),'') FROM keep_bindings b JOIN keep_titles k ON k.id=b.keep_id WHERE k.scope='title'`, func(r *sql.Rows) error {
		var slot, content string
		err := r.Scan(&slot, &content)
		n[slot+" "+cmp.Or(h.names[content], "nothing")]++
		return err
	}))
	var out []string
	for _, k := range slices.Sorted(maps.Keys(n)) {
		out = append(out, fmt.Sprint(k, " ", n[k]))
	}
	return strings.Join(out, ", ")
}

func (h *household) waits(show int64, season int) string {
	h.t.Helper()
	return must(h.s.readSeason(h.t.Context(), seasonKey{core.ShowKey(show), season})).waits
}

func (h *household) want(name string, searches int, sent []string, reads int, missing int) {
	h.t.Helper()
	if len(h.searches) != searches || !slices.Equal(h.sent, sent) || len(h.reads) != reads || h.missing() != missing {
		h.t.Errorf("%s: %d searches %v, sent %v, read %v, %d missing; want %d, %v, %d, %d", name, len(h.searches), h.searches, h.sent, h.reads, h.missing(), searches, sent, reads, missing)
	}
}

// A season without a copy and a good pack: one search, one send, one reading.
func TestSeasonsWhole(t *testing.T) {
	h := newHousehold(t)
	k := h.keep(1, 24)
	if wait := h.work(); wait != 0 {
		t.Errorf("waits %s", wait)
	}
	h.want("whole", 1, []string{"p1.1"}, 1, 0)
	h.days(30, k)
	h.want("a month later", 1, []string{"p1.1"}, 1, 0)
}

// Whatever becomes of a send, on its own, with a new leader at each step, and
// with the show stopped and kept again after it, no release is sent twice while
// its end counts, and it goes on with the next one, a few times.
func TestSeasonsEveryEnd(t *testing.T) {
	for _, end := range []struct{ name, end string }{
		{"refused", "refused"}, {"dead", attemptFailed}, {"stalled", attemptStalled}, {"never arrived", "not-arrived"},
		{"lost", unconfirmedMiss}, {"without the lead's file", AttemptNoFile}, {"unfit", AttemptUnfit},
	} {
		for _, then := range []string{"goes on", "new leader", "stopped and kept again"} {
			t.Run(end.name+", "+then, func(t *testing.T) {
				h := newHousehold(t)
				h.offers = func(e core.ListedEpisode) string { return "a:3* b:3* c:3* good:2*" }
				h.ends = func(release string) string {
					if release == "good" {
						return ""
					}
					return end.end
				}
				k := h.keep(1, 6)
				for range 40 {
					did, _, err := h.seasons.Next(t.Context())
					check(t, err)
					if n := h.jobs(); n > 0 && then == "stopped and kept again" && len(h.sent) < 3 && !slices.Contains(h.sent, "good") {
						must(wishes(h.s).UnkeepShow(t.Context(), keeper, k.TitleKey))
						h.pass(k)
						k = h.keep(1)
					} else if !did && n == 0 {
						break
					}
					if then == "new leader" {
						h.term()
					}
				}
				h.days(6, k)
				for i, r := range h.sent {
					// Without a file for one episode it is tried for two others.
					if times := len(slices.DeleteFunc(slices.Clone(h.sent[:i]), func(s string) bool { return s != r })); times > 0 && (end.end != AttemptNoFile || times >= releaseLeads) {
						t.Errorf("%s was sent again: %v", r, h.sent)
					}
				}
				if len(h.sent) > FirstTries || h.missing() != 0 || !slices.Contains(h.sent, "good") {
					t.Errorf("sent %v, %d missing", h.sent, h.missing())
				}
			})
		}
	}
}

// Cut before or after any commit, of the turn, of a send, of a job's end, and of
// a stop that deletes the job, and gone on with by a new leader: the same releases
// are sent, once each, and the same is there in the end.
func TestSeasonsCutAnywhere(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped %t", stopped), func(t *testing.T) { cutAnywhere(t, stopped) })
	}
}

func cutAnywhere(t *testing.T, stopped bool) {
	cut := errors.New("cut")
	run := func(cutAt int, after bool) (h *household, commits int) {
		h = newHousehold(t)
		h.offers = func(e core.ListedEpisode) string {
			if e.Episode == 5 {
				return fmt.Sprintf("bad:3* p:2* e%d:2", e.Episode)
			}
			return "bad:3* p:2*"
		}
		h.ends = func(release string) string {
			if release == "bad" {
				return "refused"
			}
			return ""
		}
		h.files = func(release string, e core.ListedEpisode) bool { return release != "p" || e.Episode != 5 }
		k := h.keep(1, 5)
		h.s.commit = func(tx *sql.Tx) error {
			if commits++; commits != cutAt {
				return tx.Commit()
			}
			if after {
				check(t, tx.Commit())
			} else {
				check(t, tx.Rollback())
			}
			return cut
		}
		defer func() { h.s.commit = nil }()
		// went does it until it is through, as whoever does it would.
		went := func(do func() error) {
			for {
				err := do()
				if err == nil || errors.Is(err, ErrNotFound) {
					return
				}
				if !errors.Is(err, cut) && !strings.Contains(err.Error(), cut.Error()) {
					t.Fatalf("cut %d: %v", cutAt, err)
				}
			}
		}
		for range 300 {
			h.term()
			did, wait, n := false, time.Duration(0), 0
			var err error
			if did, wait, err = h.seasons.Next(t.Context()); err == nil && !did {
				n, err = h.tryJobs()
			}
			if err != nil && !errors.Is(err, cut) && !strings.Contains(err.Error(), cut.Error()) {
				t.Fatalf("cut %d: %v", cutAt, err)
			}
			if stopped && k.ID != 0 && slices.Equal(h.sent, []string{"bad"}) && len(must(h.s.DueJobs(t.Context(), 1))) == 0 {
				went(func() error { _, err := wishes(h.s).UnkeepShow(t.Context(), keeper, k.TitleKey); return err })
				went(func() error { return h.tryPass(k) })
				went(func() (err error) { k, err = wishes(h.s).KeepShow(t.Context(), keeper, k.TitleKey, nil); return err })
				went(func() error { return h.tryPass(k) })
				k.ID = 0
			}
			if did || err != nil || n > 0 {
				continue
			}
			if h.missing() == 0 {
				return h, commits
			}
			at := h.clock.db.Add(max(wait, time.Minute))
			h.clock.db, h.clock.t = at, at
		}
		return h, commits
	}
	want, commits := run(0, false)
	if !slices.Equal(want.sent, []string{"bad", "p", "e5"}) || want.missing() != 0 || commits < 12 {
		t.Fatalf("not cut: sent %v, %d missing, %d commits", want.sent, want.missing(), commits)
	}
	for at := 1; at <= commits; at++ {
		for _, after := range []bool{false, true} {
			h, _ := run(at, after)
			if !slices.Equal(h.sent, want.sent) || h.missing() != 0 || len(h.searches) > len(want.searches)+1 {
				t.Errorf("cut at commit %d (after it: %t): sent %v, %d searches, %d missing", at, after, h.sent, len(h.searches), h.missing())
			}
		}
	}
}

// A season stops for a day after ten leads in a row that brought nothing,
// whatever became of them, and goes on at once when an episode comes out. What
// was refused is not sent again, however much of it there is.
func TestSeasonsLeadLimit(t *testing.T) {
	for _, end := range []string{"refused", AttemptUnfit} {
		t.Run(end, func(t *testing.T) {
			h := newHousehold(t)
			h.offers = func(core.ListedEpisode) string {
				var out []string
				for i := range 40 {
					out = append(out, fmt.Sprintf("r%d:1", i))
				}
				return strings.Join(out, " ")
			}
			var tried []string
			h.ends = func(release string) string { tried = append(tried, release); return end }
			k := h.keep(1, 1)
			h.work()
			h.clock.db = h.clock.db.Add(seasonRests - time.Minute)
			h.clock.t = h.clock.db
			h.work()
			if len(tried) != FirstTries || h.waits(1, 1) != SeasonWaitsSends {
				t.Fatalf("tried %v, waits for %q", tried, h.waits(1, 1))
			}
			h.airs(1, 1, 2, h.clock.db.Add(-time.Hour))
			h.pass(k)
			h.work()
			if len(tried) != 2*FirstTries {
				t.Errorf("one more came out: tried %v", tried)
			}
			h.clock.db = h.clock.db.Add(seasonRests)
			h.clock.t = h.clock.db
			h.work()
			if len(tried) != 3*FirstTries || h.waits(1, 1) != SeasonWaitsSends {
				t.Errorf("a day later: %d tried %v, waits for %q", len(tried), tried, h.waits(1, 1))
			}
			if end == "refused" {
				h.days(30, k)
				slices.Sort(tried)
				if n := len(tried); len(slices.Compact(tried)) != n {
					t.Errorf("sent again: %v", tried)
				}
			}
		})
	}
}

// With forty refused releases remembered, a held pack that lacks an episode is
// read once.
func TestSeasonsManyRefused(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "" }
	k := h.keep(1, 2)
	var refused []seasonSend
	for i := range 40 {
		refused = append(refused, seasonSend{Content: hashOf(i), Refused: true})
	}
	must(h.db.ExecContext(t.Context(), `UPDATE keep_seasons SET sends=?`, string(must(json.Marshal(refused)))))
	h.files = func(_ string, e core.ListedEpisode) bool { return e.Episode == 1 }
	h.names[hashA] = "mine"
	h.tie(h.of(1, 1, 1).ID, hashA)
	h.days(5, k)
	if len(h.reads) != 1 || len(must(h.s.readSeason(t.Context(), seasonKey{k.TitleKey, 1})).sends) != 40 {
		t.Errorf("read %v", h.reads)
	}
}

// of is the keep of an episode.
func (h *household) of(show int64, season, n int) Keep {
	h.t.Helper()
	return must(h.s.Find(h.t.Context(), core.EpisodeKey(show, season, n), ScopeTitle, AutoSlot))
}

// A release that was refused is bound once somebody holds it all the same.
func TestSeasonsRefusedAndHeld(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "p:2*" }
	h.ends = func(string) string { return "refused" }
	k := h.keep(1, 4)
	h.days(1, k)
	h.want("refused", 1, []string{"p"}, 0, 4)
	for content, name := range h.names {
		if name == "p" {
			h.tie(h.of(1, 1, 3).ID, content)
		}
	}
	check(t, h.s.AskShow(t.Context(), h.of(1, 1, 3).ID))
	h.work()
	h.want("held", 1, []string{"p"}, 1, 0)
}

// A pack that is held is not for the one episode that a person blocks in it, whether
// anything can be added now or not. It is not noted as one that has nothing for it: once
// the block goes the episode gets it.
func TestSeasonsHeldAndRefused(t *testing.T) {
	for _, adds := range []bool{true, false} {
		h := newHousehold(t)
		h.offers = func(core.ListedEpisode) string { return "" }
		h.keep(1, 3)
		h.adds = adds
		pack, bad := hashOf(77), h.of(1, 1, 2)
		h.names[pack] = "p"
		b := blocks{blockOf(bad.TitleKey, pack): h.clock.db}
		h.s.SetRepairs(b.env())
		h.refuses = func(key core.RatingKey, content string) bool {
			_, ok := b[blockOf(key, content)]
			return ok
		}
		h.tie(h.of(1, 1, 1).ID, pack)
		h.work()
		if h.missing() != 1 || must(h.s.Bindings(t.Context(), bad.ID))[0].HoldID != 0 {
			t.Errorf("adds %v: %d missing", adds, h.missing())
		}
		if st := must(h.s.readSeason(t.Context(), seasonKey{core.ShowKey(1), 1})); slices.ContainsFunc(st.reads, func(r seasonRead) bool { return len(r.Unfit) > 0 }) {
			t.Errorf("adds %v: noted %+v", adds, st.reads)
		}
		clear(b)
		check(t, h.s.AskShow(t.Context(), h.of(1, 1, 1).ID))
		h.work()
		if h.missing() != 0 {
			t.Errorf("adds %v: the block is gone, and %d are missing", adds, h.missing())
		}
	}
}

// A season that cannot be read is put off, also with a lead that is over, and
// the others go on.
func TestSeasonsUnreadable(t *testing.T) {
	h := newHousehold(t)
	h.keep(1, 2)
	h.keep(2, 2)
	for len(must(h.s.DueJobs(t.Context(), 1))) == 0 {
		did, _, err := h.seasons.Next(t.Context())
		if check(t, err); !did {
			t.Fatal("no lead")
		}
	}
	bad := int64(core.ShowKey(1))
	if strings.HasPrefix(h.searches[0], "2/") {
		bad = int64(core.ShowKey(2))
	}
	h.ends = func(string) string { return "refused" }
	h.jobs()
	h.ends = func(string) string { return "" }
	must(h.db.ExecContext(t.Context(), `UPDATE keep_titles SET monitor='{' WHERE title_key=?`, bad))
	failed := 0
	for range 50 {
		did, wait, err := h.seasons.Next(t.Context())
		if err != nil {
			failed++
		}
		if !did && h.jobs() == 0 {
			if wait <= 0 {
				t.Fatal("nothing to wait for")
			}
			at := h.clock.db.Add(min(wait, time.Minute))
			h.clock.db, h.clock.t = at, at
		}
		if h.missing() == 2 {
			break
		}
	}
	if failed != 1 || h.missing() != 2 {
		t.Errorf("%d failures, %d missing", failed, h.missing())
	}
}

// What a look decided is not done once the season is not as it was: no job and
// no search.
func TestSeasonsChangedBetween(t *testing.T) {
	h := newHousehold(t)
	h.keep(1, 3)
	ctx, season := t.Context(), seasonKey{core.ShowKey(1), 1}
	for len(h.searches) == 0 {
		turned(h.seasons.Next(ctx))
	}
	st, f, show, err := h.s.lookAtSeason(ctx, season, seasonMeans{adds: true})
	check(t, err)
	step := nextStep(f)
	if step.do != stepLead {
		t.Fatal(step)
	}
	must(h.s.askSeason(ctx, season, h.clock.db))
	if err := h.s.startLead(ctx, show.id, st, step); !errors.Is(err, ErrStale) || len(must(h.s.DueJobs(ctx, 1))) != 0 {
		t.Errorf("a lead: %v", err)
	}
	at := h.clock.db.Add(4 * 24 * time.Hour)
	h.clock.db, h.clock.t = at, at
	var missing []MissingEpisode
	for _, e := range f.missing {
		missing = append(missing, MissingEpisode{e.KeepID, e.TitleKey, e.wait.Out, e.wait.Kept})
	}
	if _, err := h.seasons.Search(ctx, season.show, season.season, st.marks, missing); !errors.Is(err, ErrStale) || len(h.searches) != 1 {
		t.Errorf("a search: %v, %d", err, len(h.searches))
	}
}

func turned(did bool, _ time.Duration, err error) bool { return must(did, err) }

// A release that is nothing for three episodes is tried no more, and an episode
// that no pack has gets its single.
func TestSeasonsThreeLeads(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(e core.ListedEpisode) string { return fmt.Sprintf("odd:2* e%d:2", e.Episode) }
	h.ends = func(release string) string {
		if release == "odd" {
			return AttemptUnfit
		}
		return ""
	}
	h.keep(1, 6)
	h.work()
	leads := 0
	check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs WHERE status='failed'`).Scan(&leads))
	if leads != releaseLeads || len(h.sent) != 6 || h.missing() != 0 {
		t.Errorf("%d leads for it, sent %v, %d missing", leads, h.sent, h.missing())
	}
}

// A hundred shows: at most five leads that no account has taken yet, one search after the
// other without a pause, first for what came out lately, then one season of each show in
// turn, and no turn for nothing.
func TestSeasonsManyShows(t *testing.T) {
	h := newHousehold(t)
	const shows = 100
	for n := int64(1); n <= shows; n++ {
		h.keep(n, 2, 2)
	}
	h.airs(50, 1, 3, h.clock.db.Add(-48*time.Hour))
	h.pass(must(h.s.Find(t.Context(), core.ShowKey(50), ScopeShow, AutoSlot)))
	most, began := 0, h.clock.db
	for range 20000 {
		did, wait, err := h.seasons.Next(t.Context())
		check(t, err)
		active := 0
		check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_jobs WHERE status='queued'`).Scan(&active))
		most = max(most, active)
		if did {
			continue
		}
		if h.jobs() > 0 {
			continue
		}
		if h.missing() == 0 {
			break
		}
		if wait <= 0 {
			t.Fatalf("nothing to wait for with %d missing", h.missing())
		}
		at := h.clock.db.Add(wait)
		h.clock.db, h.clock.t = at, at
	}
	if h.missing() != 0 || len(h.searches) != 2*shows || len(h.sent) != 2*shows || most > seasonLeads {
		t.Fatalf("%d missing after %d searches, %d sent, at most %d at once", h.missing(), len(h.searches), len(h.sent), most)
	}
	if last := h.at[len(h.at)-1]; !last.Equal(began) {
		t.Errorf("the last search began after %s", last.Sub(began))
	}
	if h.searches[0] != "50/1" {
		t.Errorf("first %s", h.searches[0])
	}
	seen := map[string]bool{}
	for i, s := range h.searches {
		show, _, _ := strings.Cut(s, "/")
		if i < shows && seen[show] {
			t.Errorf("show %s has its second turn at %d", show, i)
		}
		seen[show] = true
	}
}

// A new source has the seasons searched again that could ask nobody. One that was
// searched often enough rests on: a library that misses much would else use up the new
// source's day, and that of the others, which are asked too. A person's search and what
// the feeds bring still end its rest.
func TestSeasonsNewSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer core.SourceAnswer
		later  core.SourceAnswer // from the fifth day on
		waits  string
		again  bool // the new source has it searched
	}{{"nothing found", core.SourceAnswered, core.SourceAnswered, SeasonWaitsRelease, false}, {"no answer any more", core.SourceAnswered, core.SourceFailed, SeasonWaitsRelease, false},
		{"nobody to ask", core.SourceUnused, core.SourceUnused, SeasonWaitsNoSource, true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			found := h.offers
			h.offers, h.answer = func(core.ListedEpisode) string { return "" }, tc.answer
			k := h.keep(1, 3)
			h.days(5, k)
			h.answer = tc.later
			h.days(55, k)
			n := len(h.searches)
			if h.waits(1, 1) != tc.waits || n == 0 || tc.waits == SeasonWaitsNoSource && n != 1 {
				t.Fatalf("waits for %q after %d searches", h.waits(1, 1), n)
			}
			h.clock.db = h.clock.db.Add(time.Minute)
			h.clock.t = h.clock.db
			h.work()
			if len(h.searches) != n {
				t.Fatalf("%d more searches without a new source", len(h.searches)-n)
			}
			h.offers, h.answer = found, core.SourceAnswered
			h.gains()
			h.work()
			if !tc.again {
				h.days(30, k)
				if len(h.searches) != n || h.waits(1, 1) != tc.waits {
					t.Errorf("%d more searches, waits for %q", len(h.searches)-n, h.waits(1, 1))
				}
				return
			}
			if len(h.searches) != n+1 || h.missing() != 0 {
				t.Errorf("%d more searches, %d missing, waits for %q", len(h.searches)-n, h.missing(), h.waits(1, 1))
			}
		})
	}
}

// A new source starts no search but the first of what never had a source to ask. That
// gets it at once, also in a season that waits for a time for another of its episodes.
func TestNewSourceStartsOnlyFirstSearches(t *testing.T) {
	for _, tc := range []struct {
		waits   string
		account bool // it is an account that does not take the release until then
	}{{SeasonWaitsDue, false}, {SeasonWaitsAccount, true}} {
		for n := range 4 {
			never, restart := n&1 == 0, n&2 != 0 // the source came while no server was there
			t.Run(fmt.Sprintf("%s, some never had a source %v, restart %v", tc.waits, never, restart), func(t *testing.T) {
				h, on := newHousehold(t), true
				h.sources(func() bool { return on })
				found := h.offers
				h.offers = func(e core.ListedEpisode) string { return "e1:1" }
				h.ends = func(string) string { return attemptStalled }
				k := h.keep(1, 1)
				h.work()
				h.want("before", 1, []string{"e1"}, 0, 1)
				sends := must(json.Marshal([]seasonSend{{Content: fmt.Sprintf("%x", sha1.Sum([]byte("e1"))), Until: ms(h.clock.db.Add(6 * 24 * time.Hour)), Account: tc.account}}))
				must(h.db.ExecContext(t.Context(), `UPDATE keep_seasons SET sends=?`, string(sends)))
				on = false
				missing := 1
				if never {
					h.airs(1, 1, 2, day(3))
					h.airs(1, 1, 3, day(4))
					missing = 3
				}
				h.pass(k)
				h.days(1, k)
				h.want("no source", 1, []string{"e1"}, 0, missing)
				if got := h.waits(1, 1); got != tc.waits {
					t.Fatalf("waits for %q", got)
				}
				h.offers, h.ends, on = found, func(string) string { return "" }, true
				if restart {
					h.term()
				} else {
					h.gains()
				}
				h.work()
				if never {
					h.want("a new one", 2, []string{"e1", "p1.1"}, 1, 0)
				} else {
					h.want("a new one", 1, []string{"e1"}, 0, 1)
				}
			})
		}
	}
}

// Where 2,000 seasons wait for their time a new term asks no source for any of them, and
// looks only at the one with an episode that had nobody to ask.
func TestTermWithManySeasonsThatWait(t *testing.T) {
	const shows, seasons = 400, 5
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "" }
	of := slices.Repeat([]int{1}, seasons)
	var last Keep
	for show := range int64(shows) {
		last = h.keep(show+1, of...)
	}
	at := ms(h.clock.db)
	must(h.db.ExecContext(t.Context(), `INSERT INTO keep_season_searches(show_key,season,search_id,started_at,state) SELECT show_key,season,'',?,? FROM keep_seasons`, at, SeasonAnswered))
	must(h.db.ExecContext(t.Context(), `INSERT INTO keep_season_candidates(keep_id,title_key,show_key,season,keep_revision,binding_revision,profile,searches,searched_at)
 SELECT k.id,k.title_key,s.title_key,m.season,1,1,'',1,? FROM keep_members m JOIN keep_titles s ON s.id=m.show_id JOIN keep_titles k ON k.title_key=m.title_key`, at))
	must(h.db.ExecContext(t.Context(), `UPDATE keep_seasons SET look_at=0`))
	term := func() (steps int, longest time.Duration) {
		h.term()
		for {
			began := time.Now()
			did, _, err := h.seasons.Next(t.Context())
			check(t, err)
			if longest = max(longest, time.Since(began)); !did {
				return steps, longest
			}
			steps++
		}
	}
	count := func() (n int) {
		check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_seasons WHERE waits=? AND look_at>?`, SeasonWaitsDue, at).Scan(&n))
		return n
	}
	term()
	if n := count(); n != shows*seasons || len(h.searches) != 0 {
		t.Fatalf("%d wait, %d searches", n, len(h.searches))
	}
	steps, longest := term()
	t.Logf("%d seasons wait: %d looked at, %v for the longest step", shows*seasons, steps, longest)
	if n := count(); n != shows*seasons || len(h.searches) != 0 || steps != 0 {
		t.Errorf("%d wait, %d searches, %d steps", n, len(h.searches), steps)
	}
	h.sources(func() bool { return false })
	h.airs(shows, seasons, 2, day(2))
	h.pass(last)
	h.work()
	if steps, _ = term(); steps == 0 || steps > 10 || len(h.searches) > 1 {
		t.Errorf("with a new episode: %d steps, %d searches", steps, len(h.searches))
	}
}

// Many seasons whose profile has no source wait beside one that has. A term, and a source
// for the other, leave them as they are: it can help none of them. When their own profile
// gets one they are all looked at.
func TestTermWithManySeasonsWithoutASource(t *testing.T) {
	const shows, seasons = 400, 5
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "" }
	of := slices.Repeat([]int{1}, seasons)
	for show := range int64(shows) {
		h.keep(show+1, of...)
	}
	must(h.db.ExecContext(t.Context(), `UPDATE keep_titles SET profile='only Usenet'`))
	h.without = map[string]bool{"only Usenet": true}
	h.keep(shows+1, 1)
	h.work()
	for _, tc := range []struct {
		name  string
		do    func()
		asked int
	}{
		{"a term", h.term, 0},
		{"a source for the other", func() { h.gains() }, 0},
		{"a source for theirs", func() { h.without = nil; h.gains() }, shows * seasons},
	} {
		tc.do()
		before, searches := h.marks(), len(h.searches)
		ctx, stats := store.WithQueryStats(t.Context())
		began := time.Now()
		turned(h.seasons.Next(ctx))
		took, asked := time.Since(began), 0
		for season, marks := range h.marks() {
			asked += store.BoolInt(marks != before[season])
		}
		t.Logf("%s: %d seasons wait, %d asked, %d statements, %v", tc.name, shows*seasons, asked, len(stats.Statements()), took)
		if asked != tc.asked || len(h.searches) != searches {
			t.Errorf("%s: %d asked, %d searches", tc.name, asked, len(h.searches)-searches)
		}
	}
}

// A source is no help to a season whose show has it only for a version that it is not kept
// in any more, nor to one whose profile is gone: neither a term nor a new source has them looked at.
func TestSourceIsForTheVersionsOfTheShow(t *testing.T) {
	h := newHousehold(t)
	h.without = map[string]bool{"tv": true}
	one := h.keep(1, 1)
	h.keep(2, 1)
	h.versions(one, Version{AutoSlot, "UHD"}, Version{"other", "tv"})
	h.versions(one, Version{"other", "tv"})
	h.work()
	h.set(2, 0, "Gone")
	h.s.SetSeasonSources(func(as core.KeepAsker) (bool, bool) { return as.Profile != "tv", as.Profile != "Gone" })
	for name, does := range map[string]func(){"a term": h.term, "a new source": func() { h.gains() }} {
		does()
		h.s.SetSeasonSources(func(as core.KeepAsker) (bool, bool) { return as.Profile != "tv", as.Profile != "Gone" })
		before := h.marks()
		turned(h.seasons.Next(t.Context()))
		if after := h.marks(); len(after) != 2 || !maps.Equal(after, before) {
			t.Errorf("%s: %v were %v", name, after, before)
		}
	}
}

// A search that found nothing for an episode while a source was missing is repeated once,
// and what the others have is taken at once.
func TestSeasonsWithASourceMissing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		back  int // the day from which the source answers, 0 for never
		found bool
	}{{"always", 0, false}, {"until the next search", 1, false}, {"the others have it", 0, true}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			found := h.offers
			if h.lacks = true; !tc.found {
				h.offers = func(core.ListedEpisode) string { return "" }
			}
			k := h.keep(1, 3)
			switch h.work(); {
			case tc.found:
				h.want("at once", 1, []string{"p1.1"}, 1, 0)
				return
			case tc.back != 0:
				h.days(tc.back, k)
				h.offers, h.lacks = found, false
				h.days(3, k)
				if h.missing() != 0 {
					t.Errorf("%d missing after the next search", h.missing())
				}
				return
			}
			h.days(90, k)
			n := len(h.searches)
			t.Logf("%d searches", n)
			if n != 2*maxSeasonSearches || h.waits(1, 1) != SeasonWaitsRelease {
				t.Errorf("%d searches, waits for %q", n, h.waits(1, 1))
			}
			if h.days(30, k); len(h.searches) != n {
				t.Errorf("%d more searches", len(h.searches)-n)
			}
		})
	}
}

// A season whose own sources cannot be asked waits by itself. One under another profile is
// searched in its turn, however many of the first kind come before it.
func TestSeasonsOfAnotherProfileGoOn(t *testing.T) {
	for _, before := range []int64{1, 6} {
		t.Run(fmt.Sprint(before, " before it"), func(t *testing.T) {
			h := newHousehold(t)
			for show := range before {
				h.airs(show+1, 1, 1, day(20)) // the newer ones first
				must(wishes(h.s).KeepShow(t.Context(), keeper, core.ShowKey(show+1), nil))
				h.pass(must(h.s.Find(t.Context(), core.ShowKey(show+1), ScopeShow, AutoSlot)))
				h.under(show+1, 0, "one source", core.SourceHeld)
			}
			h.keep(9, 1)
			began := h.clock.db
			for end := began.Add(50 * time.Minute); ; {
				wait := h.work()
				if wait == 0 || h.clock.db.Add(wait).After(end) {
					break
				}
				h.clock.db = h.clock.db.Add(wait)
				h.clock.t = h.clock.db
			}
			i := slices.Index(h.searches, "9/1")
			if i != int(before) || !h.at[i].Equal(began) {
				t.Fatalf("searched %v at %v", h.searches, h.at)
			}
			if len(h.searches) != int(before)+1 || h.missing() != int(before) {
				t.Errorf("searched %v, %d missing", h.searches, h.missing())
			}
		})
	}
}

// Where no source of the household can be asked, every season in line has one look
// at once, and waits by itself then. None of these looks counts, and once the
// sources are back each season is searched.
func TestSeasonsWhileAllSourcesAreHeld(t *testing.T) {
	const shows = 5
	h := newHousehold(t)
	h.answer = core.SourceHeld
	for show := range int64(shows) {
		h.keep(show+1, 1)
	}
	began := h.clock.db
	next := func() { h.clock.db = h.clock.db.Add(h.work()); h.clock.t = h.clock.db }
	for h.clock.db.Before(began.Add(unaskedHeld)) {
		next()
	}
	if len(h.searches) != shows || len(h.sent) != 0 {
		t.Fatalf("searched %v in the first hour, sent %v", h.searches, h.sent)
	}
	for i, at := range h.at {
		if !at.Equal(began) {
			t.Errorf("look %d after %v", i, at.Sub(began))
		}
		if show := int64(i + 1); h.waits(show, 1) != SeasonWaitsNoSource || h.searched(show, 1).Tries != 0 {
			t.Errorf("season of show %d waits for %q", show, h.waits(show, 1))
		}
	}
	h.answer = core.SourceAnswered
	for h.missing() > 0 && h.clock.db.Before(began.Add(3*unaskedHeld)) {
		next()
	}
	if len(h.searches) != 2*shows || h.missing() != 0 {
		t.Errorf("searched %v, %d missing", h.searches, h.missing())
	}
}

// A show whose profile has no source of torrents is not searched for, whatever others of the
// household have: nobody is asked and nothing counts. Its season says so, and goes on when it
// gets a source. An episode that a person keeps like that costs its season nothing either.
func TestSeasonsWithoutSourcesOfTheirOwn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		alone      bool // it is one episode of three, which a person keeps
		searches   int  // in thirty days, in which nothing is found
		waits      string
		restart    bool
		searchesTo int // with a source for it
		missing    int // then, with that of the other show, which rests
	}{
		{"a show", false, 0, SeasonWaitsNoSource, false, 1, 1},
		{"a show, restart", false, 0, SeasonWaitsNoSource, true, 1, 1},
		{"an episode", true, maxSeasonSearches, SeasonWaitsRelease, false, maxSeasonSearches, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			found := h.offers
			h.offers = func(core.ListedEpisode) string { return "" }
			h.without = map[string]bool{"only Usenet": true}
			k := h.keep(1, 3)
			if h.set(1, 0, "only Usenet"); tc.alone {
				h.set(1, 0, "tv")
				h.set(1, 1, "only Usenet")
			}
			other := h.keep(2, 1)
			h.days(30, k, other)
			mine := func() (n int) {
				for _, s := range h.searches {
					n += store.BoolInt(s == "1/1")
				}
				return n
			}
			if mine() != tc.searches || len(h.searches) != tc.searches+maxSeasonSearches || slices.Contains(h.ranked, "only Usenet") {
				t.Errorf("searched %v for %v", h.searches, h.ranked)
			}
			if w := h.searched(1, 1); w.Searches+w.Tries != 0 {
				t.Errorf("counted %+v", w)
			}
			if h.waits(1, 1) != tc.waits {
				t.Errorf("the season waits for %q", h.waits(1, 1))
			}
			if h.offers, h.without = found, nil; tc.restart {
				h.term()
			} else {
				h.gains()
			}
			h.work()
			if mine() != tc.searchesTo || h.missing() != tc.missing {
				t.Errorf("with a source: searched %v, %d missing, waits for %q", h.searches, h.missing(), h.waits(1, 1))
			}
		})
	}
}

// A show's own sources may not answer while those of an episode would that a person keeps
// under another profile. Those are not asked: that episode has a job of its own. For the
// show's it is a try and no search, so that they are asked for again soon, and found once
// their sources answer.
func TestSeasonWhoseOwnSourcesAreSilent(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(e core.ListedEpisode) string { return map[int]string{2: "e1.2:2"}[e.Episode] }
	k := h.keep(1, 2)
	h.under(1, 0, "own", core.SourceFailed)
	h.set(1, 1, "tv")
	h.days(2, k)
	if w := h.searched(1, 2); w.Searches != 0 || w.Tries < 3 || slices.Contains(h.ranked, "tv") {
		t.Errorf("counted %+v for %v", w, h.ranked)
	}
	h.answersOf["own"] = core.SourceAnswered
	if h.days(1, k); h.missing() != 1 {
		t.Errorf("searched %v, %d missing", h.at, h.missing())
	}
}

// While no source is switched on nothing is searched, and no account is read.
func TestSeasonsNoSource(t *testing.T) {
	h := newHousehold(t)
	on := false
	h.sources(func() bool { return on })
	k := h.keep(1, 3)
	h.days(3, k)
	h.want("none", 0, nil, 0, 3)
	if h.waits(1, 1) != SeasonWaitsNoSource {
		t.Errorf("waits for %q", h.waits(1, 1))
	}
	on = true
	h.gains()
	h.work()
	h.want("one", 1, []string{"p1.1"}, 1, 0)
}

// An indexer of NZBs is a source of a season as one of torrents is, for the titles whose
// profile may use it and while the household saves NZBs.
func TestSeasonsWithNZBSourcesAlone(t *testing.T) {
	h := newHousehold(t)
	noTorrents := func() { h.s.SetSeasonSources(func(core.KeepAsker) (bool, bool) { return false, true }) }
	noTorrents()
	usenet := map[string]bool{}
	h.seasons.NZBs = func() string { return "set" }
	h.s.SetUsenetSources(func(as core.KeepAsker) bool { return usenet[as.Profile] })
	h.offers = func(core.ListedEpisode) string { return "" }
	h.keep(1, 3)
	h.keep(2, 3)
	h.set(1, 0, "tv")
	h.set(2, 0, "own")
	for _, step := range []struct {
		name     string
		change   func()
		searches []string
	}{
		{"none", func() {}, nil},
		{"one profile has some", func() { usenet["tv"] = true; h.gains() }, []string{"1/1"}},
		{"a new term", func() { usenet["own"] = true; h.term(); noTorrents(); h.seasons.NZBs = func() string { return "set" } }, []string{"1/1", "2/1"}},
	} {
		step.change()
		h.work()
		if !slices.Equal(h.searches, step.searches) {
			t.Errorf("%s: searched %v, want %v; the seasons wait for %q and %q", step.name, h.searches, step.searches, h.waits(1, 1), h.waits(2, 1))
		}
	}
}

// A new term asks again whether there is a source for what had none at all.
func TestSeasonsSourceMeanwhile(t *testing.T) {
	h := newHousehold(t)
	h.answer = core.SourceUnused
	k := h.keep(1, 3)
	h.days(3, k)
	if len(h.searches) != 1 || h.waits(1, 1) != SeasonWaitsNoSource {
		t.Fatalf("%d searches, waits for %q", len(h.searches), h.waits(1, 1))
	}
	h.answer = core.SourceAnswered
	h.term()
	h.work()
	h.want("then", 2, []string{"p1.1"}, 1, 0)
}

// Nine leads brought nothing: with five places free one more is made, not five.
func TestSeasonsLastLead(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(e core.ListedEpisode) string { return fmt.Sprintf("e%d:1", e.Episode) }
	h.keep(1, 9)
	for h.waits(1, 1) != SeasonWaitsLead {
		if !turned(h.seasons.Next(t.Context())) {
			t.Fatal("no turn")
		}
	}
	must(h.db.ExecContext(t.Context(), `UPDATE keep_seasons SET misses=9`))
	for turned(h.seasons.Next(t.Context())) {
	}
	if n := len(must(h.s.DueJobs(t.Context(), 9))); n != 1 {
		t.Errorf("%d leads", n)
	}
}

// A person's press, and what follows a press, has the season of the episode
// looked at again, and no other.
func TestSeasonsPressed(t *testing.T) {
	for name, press := range map[string]func(*household, core.RatingKey){
		"keep": func(h *household, key core.RatingKey) { must(wishes(h.s).Keep(h.t.Context(), owner2, key)) },
		"search": func(h *household, key core.RatingKey) {
			must(wishes(h.s).Act(h.t.Context(), owner2, key, ActionSearch))
		},
		"a lead taken over": func(h *household, key core.RatingKey) {
			k := h.of(1, 1, 2)
			check(h.t, h.s.WithLeaderTx(h.t.Context(), func(tx *sql.Tx) error {
				_, err := h.s.WithTx(tx).startSeasonJob(h.t.Context(), tx, must(h.s.WithTx(tx).Find(h.t.Context(), core.ShowKey(1), ScopeShow, AutoSlot)).ID, must(h.s.WithTx(tx).Vacancies(h.t.Context(), []int64{k.ID}))[k.ID], offered)
				return err
			}))
			must(wishes(h.s).Keep(h.t.Context(), owner2, key))
		},
	} {
		h := newHousehold(t)
		h.keep(1, 3, 3)
		marks := func(season int) int64 {
			return must(h.s.readSeason(t.Context(), seasonKey{core.ShowKey(1), season})).marks
		}
		one, two := marks(1), marks(2)
		press(h, core.EpisodeKey(1, 1, 2))
		if marks(1) == one || marks(2) != two {
			t.Errorf("%s: %d, was %d; the other %d, was %d", name, marks(1), one, marks(2), two)
		}
	}
}

// A season is searched for the episodes for which that can be done.
func TestSeasonsSearchable(t *testing.T) {
	h := newHousehold(t)
	var asked []int
	search := h.seasons.Search
	h.seasons.Search = func(ctx context.Context, show core.RatingKey, season int, seen int64, missing []MissingEpisode) (SeasonSearch, error) {
		for _, m := range missing {
			asked = append(asked, m.Key.Episode())
		}
		return search(ctx, show, season, seen, missing)
	}
	h.seasons.Searchable = func(_ context.Context, key core.RatingKey) (bool, error) {
		if key == core.EpisodeKey(1, 1, 2) {
			return false, errors.New("not now")
		}
		return key != core.EpisodeKey(1, 1, 1), nil
	}
	h.keep(1, 4)
	h.work()
	if !slices.Equal(asked, []int{3, 4}) || h.missing() != 0 {
		t.Errorf("asked for %v, %d missing", asked, h.missing())
	}
}

// An episode whose own searches are over gets what the search for a newer one
// finds for it.
func TestSeasonsOldOneBesideNew(t *testing.T) {
	h := newHousehold(t)
	offers := false
	h.offers = func(e core.ListedEpisode) string {
		if !offers {
			return ""
		}
		return fmt.Sprintf("e%d:2", e.Episode)
	}
	h.keep(1, 2)
	h.work()
	must(h.db.ExecContext(t.Context(), `UPDATE keep_season_candidates SET searches=3 WHERE title_key=?`, core.EpisodeKey(1, 1, 1)))
	offers = true
	h.clock.db = h.clock.db.Add(4 * 24 * time.Hour)
	h.work()
	if h.missing() != 0 || len(h.searches) != 2 {
		t.Errorf("%d missing after %d searches, sent %v", h.missing(), len(h.searches), h.sent)
	}
}

// With 250 shows that want something the job of a film that is pressed comes
// before theirs.
func TestSeasonsFilmFirst(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(e core.ListedEpisode) string {
		return fmt.Sprintf("e%d.%d:1", e.Key.Parent().Parent().TMDB(), e.Episode)
	}
	for n := int64(1); n <= 250; n++ {
		h.keep(n, 6)
	}
	for did := true; did; {
		var err error
		did, _, err = h.seasons.Next(t.Context())
		check(t, err)
	}
	if n := len(must(h.s.DueJobs(t.Context(), 100))); n != seasonLeads {
		t.Fatalf("%d leads", n)
	}
	h.clock.db = h.clock.db.Add(time.Second)
	h.clock.t = h.clock.db
	must(wishes(h.s).Keep(t.Context(), owner2, core.MovieKey(7)))
	if j := must(h.s.DueJobs(t.Context(), 1)); len(j) != 1 || j[0].TitleKey != core.MovieKey(7) {
		t.Errorf("first %+v", j)
	}
}

// Singles of one season do not take every lead while others wait: as leads end,
// the places go round.
func TestSeasonsShareLeads(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(e core.ListedEpisode) string {
		return fmt.Sprintf("e%d.%d:1", e.Key.Parent().Parent().TMDB(), e.Episode)
	}
	for n := int64(1); n <= 3; n++ {
		h.keep(n, 9)
	}
	turns := func() {
		for did := true; did; {
			did = turned(h.seasons.Next(t.Context()))
		}
	}
	for range 3 { // all are searched, while the first has every lead
		turns()
		at := h.clock.db.Add(time.Minute)
		h.clock.db, h.clock.t = at, at
	}
	for h.jobs() > 0 {
		turns()
	}
	if len(h.sent) != 27 || h.missing() != 0 {
		t.Fatalf("sent %v, %d missing", h.sent, h.missing())
	}
	for from := 5; from+5 <= 15; from += 5 {
		of := map[string]int{}
		for _, r := range h.sent[from : from+5] {
			show, _, _ := strings.Cut(r, ".")
			if of[show]++; of[show] > 2 {
				t.Errorf("%s has too many of %v", show, h.sent[from:from+5])
			}
		}
	}
}

// Once every account is full the household stops sending but for one try in six
// hours, however long that lasts and whoever leads, and no season stops for good.
// It goes on when there is room again, at once if the accounts are changed.
func TestSeasonsNoAccount(t *testing.T) {
	for _, edited := range []bool{true, false} {
		t.Run(fmt.Sprintf("edited %t", edited), func(t *testing.T) {
			h := newHousehold(t)
			full := true
			h.ends = func(string) string {
				if full {
					return "account-full"
				}
				return ""
			}
			var shows []Keep
			for n := int64(1); n <= 10; n++ {
				shows = append(shows, h.keep(n, 3))
			}
			h.days(2, shows...)
			h.term()
			h.days(2, shows...)
			n := len(h.sent)
			if n < 4 || n > 1+4*4 {
				t.Errorf("sent %d in four days", n)
			}
			for n := int64(1); n <= 10; n++ {
				if w := h.waits(n, 1); w != SeasonWaitsAccount {
					t.Errorf("show %d waits for %q", n, w)
				}
			}
			if full = false; edited {
				must(h.s.AccountsEdited(t.Context()))
				h.work()
			} else {
				h.days(1, shows...)
			}
			if len(h.sent) != n+10 || h.missing() != 0 {
				t.Errorf("then %d, %d missing", len(h.sent)-n, h.missing())
			}
		})
	}
}

// An account that is not frozen any more is as one that was changed.
func TestSeasonsThaw(t *testing.T) {
	h := newHousehold(t)
	full := true
	h.ends = func(string) string {
		if full {
			return "no-account"
		}
		return ""
	}
	h.offers = func(core.ListedEpisode) string { return "p1.1:2*" }
	h.keep(1, 3)
	must(h.db.ExecContext(t.Context(), `INSERT INTO keep_account_freezes(account_fp,frozen_at) VALUES('a',1)`))
	h.work()
	full = false
	h.work()
	h.want("frozen", 1, []string{"p1.1"}, 0, 3)
	woken := 0
	defer h.s.OnChange(func(context.Context) { woken++ })()
	check(t, Service{Store: h.s}.ConfirmAccountLoss(t.Context(), Principal{ID: 1, Owner: true}, "a", setOf(t, h.s, "a")))
	if woken != 1 {
		t.Errorf("woken %d times", woken)
	}
	h.work()
	h.want("thawed", 1, []string{"p1.1", "p1.1"}, 1, 0)
}

// With adds off a season is bound to what is held, and nothing is searched or
// sent. Once they are on it goes on by itself.
func TestSeasonsAddsOff(t *testing.T) {
	h := newHousehold(t)
	h.adds = false
	h.keep(1, 4)
	h.names[hashA] = "mine"
	h.tie(must(h.s.Find(t.Context(), core.EpisodeKey(1, 1, 1), ScopeTitle, AutoSlot)).ID, hashA)
	check(t, h.s.AskShow(t.Context(), must(h.s.Find(t.Context(), core.EpisodeKey(1, 1, 1), ScopeTitle, AutoSlot)).ID))
	h.files = func(release string, e core.ListedEpisode) bool { return release != "mine" || e.Episode < 4 }
	h.work()
	h.want("off", 0, nil, 1, 1)
	if h.waits(1, 1) != SeasonWaitsAddsOff {
		t.Errorf("waits for %q", h.waits(1, 1))
	}
	h.adds = true
	h.work()
	h.want("on", 1, []string{"p1.1"}, 1, 0)
}

// While an older server is there nothing is done, and what is due stays so.
func TestSeasonsOlderServer(t *testing.T) {
	h := newHousehold(t)
	h.known = false
	h.keep(1, 4)
	if wait := h.work(); wait != knownRetry {
		t.Errorf("waits %s", wait)
	}
	h.want("beside it", 0, nil, 0, 4)
	h.known = true
	h.work()
	h.want("then", 1, []string{"p1.1"}, 1, 0)
}

// What a person starts in between is theirs: an episode with a person's job is
// left alone, one with a lead becomes the person's, and what was sent is not sent
// again.
func TestSeasonsPersonBetween(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "p:2*" }
	k := h.keep(1, 3)
	for len(must(h.s.DueJobs(t.Context(), 9))) == 0 {
		did, _, err := h.seasons.Next(t.Context())
		check(t, err)
		if !did {
			t.Fatal("no lead")
		}
	}
	must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET adds=1`)) // it has sent
	for n := 1; n <= 2; n++ {
		must(wishes(h.s).Keep(t.Context(), owner2, core.EpisodeKey(1, 1, n)))
	}
	h.work()
	if len(h.sent) != 0 || h.missing() != 3 {
		t.Errorf("sent %v, %d missing", h.sent, h.missing())
	}
	for _, n := range []int{1, 2} {
		j := must(h.s.Jobs(t.Context(), must(h.s.Find(t.Context(), core.EpisodeKey(1, 1, n), ScopeTitle, AutoSlot)).ID))
		if len(j) != 1 || j[0].Kind != JobAdd {
			t.Errorf("episode %d has %+v", n, j)
		}
	}
	// The first ends badly for the person, after a send. What the lead sent is not sent for the
	// others for a week, for nobody can tell what became of it.
	must(h.db.ExecContext(t.Context(), `UPDATE keep_jobs SET status='failed',outcome='no-release'`))
	h.days(6, k)
	if len(h.sent) != 0 {
		t.Errorf("sent again: %v", h.sent)
	}
	h.days(3, k)
	if len(h.sent) != 1 || h.missing() != 0 {
		t.Errorf("after a week: %v, %d missing", h.sent, h.missing())
	}
}

var owner2 = Principal{ID: 2, Owner: true}

// A server that leads no more writes nothing.
func TestSeasonsFormerLeader(t *testing.T) {
	h := newHousehold(t)
	h.keep(1, 3)
	must(h.db.ExecContext(t.Context(), `INSERT INTO cluster_leader(id,epoch,node_id,acquired_at) VALUES(1,2,'b',0)`))
	h.seasons.Store = h.s.AsLeader("a", 1)
	before := must(h.s.readSeason(t.Context(), seasonKey{core.ShowKey(1), 1}))
	if _, _, err := h.seasons.Next(t.Context()); !errors.Is(err, ErrNotLeader) {
		t.Errorf("%v", err)
	}
	if after := must(h.s.readSeason(t.Context(), seasonKey{core.ShowKey(1), 1})); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("%+v, was %+v", after, before)
	}
}

// The two lines are read from their indexes, however many seasons rest.
func TestSeasonLinePlans(t *testing.T) {
	h := newHousehold(t)
	tx := must(h.db.BeginTx(t.Context(), nil))
	for n := range 5000 {
		must(tx.ExecContext(t.Context(), `INSERT INTO keep_seasons(show_key,season,waits) VALUES(?,1,?)`, n+1, map[bool]string{true: SeasonWaitsLead, false: SeasonWaitsRelease}[n%1000 == 0]))
	}
	check(t, tx.Commit())
	must(h.db.ExecContext(t.Context(), `ANALYZE keep_seasons`))
	for query, index := range map[string]string{leadLineSQL: "keep_seasons_lead_line", searchLineSQL: "keep_seasons_search_line"} {
		if plan := explain(t, h.db, query, nil); !strings.Contains(plan, index) {
			t.Errorf("plan without %s:\n%s", index, plan)
		}
	}
}

// Without a kept show the turn is one short question.
func TestSeasonsNothingKept(t *testing.T) {
	h := newHousehold(t)
	must(h.s.Add(t.Context(), Keep{TitleKey: core.MovieKey(1), Profile: "HD"}, owner))
	h.seasons.Known = func(context.Context) (bool, error) { t.Error("asked for the servers"); return true, nil }
	if did, wait, err := h.seasons.Next(t.Context()); did || wait != 0 || err != nil {
		t.Errorf("%t, %s, %v", did, wait, err)
	}
}

// versions has a show be kept in these, as a person says, and its next pass follow.
func (h *household) versions(k Keep, of ...Version) {
	h.t.Helper()
	check(h.t, wishes(h.s).SetVersions(h.t.Context(), keeper, k.TitleKey, of, nil))
	h.pass(k)
}

// A season of a show in several versions is searched for once, and one torrent fills each
// version that takes it as its best: no version costs a search or an add of its own.
func TestSeasonsOfVersions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lists   map[string]string // by profile
		refused string
		sent    []string
		has     string
	}{
		{"one pack for all", map[string]string{"HD": "w:1*", "4K": "w:1*", "SD": "w:2*"}, "", []string{"w"}, "auto w 24, small w 24, uhd w 24"},
		{"the pack that serves most", map[string]string{"HD": "x:1* w:1*", "4K": "w:1*", "SD": "y:2* w:2*"}, "", []string{"w"}, "auto w 24, small w 24, uhd w 24"},
		{"one version has a better one", map[string]string{"HD": "w:1*", "4K": "r:2* w:1*", "SD": "w:2*"}, "", []string{"r", "w"}, "auto w 24, small w 24, uhd r 24"},
		{"which is refused", map[string]string{"HD": "w:1*", "4K": "r:2* w:1*", "SD": "w:2*"}, "r", []string{"r", "w"}, "auto w 24, small w 24, uhd w 24"},
		{"nothing listed for one", map[string]string{"HD": "w:1*", "4K": "", "SD": "w:2*"}, "", []string{"w"}, "auto w 24, small w 24, uhd w 24"},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restarts %v", tc.name, restart), func(t *testing.T) {
				h := newHousehold(t)
				h.lists = tc.lists
				h.ends = func(release string) string {
					if release == tc.refused {
						return "refused"
					}
					return ""
				}
				k := h.keep(1, 24)
				h.versions(k, threeOf...)
				for did := true; did; {
					var err error
					did, _, err = h.seasons.Next(t.Context())
					check(t, err)
					did = h.jobs() > 0 || did
					if restart {
						h.term()
					}
				}
				slices.Sort(h.sent)
				if got := h.has(); got != tc.has || !slices.Equal(h.sent, tc.sent) || len(h.searches) != 1 {
					t.Errorf("%s after %d searches, sent %v; want %s, sent %v", got, len(h.searches), h.sent, tc.has, tc.sent)
				}
			})
		}
	}
}

// A version that comes later is searched for once by itself, what the others hold is an
// offer for it, and from then on each search is for all of them.
func TestSeasonVersionThatComesLater(t *testing.T) {
	h := newHousehold(t)
	h.lists = map[string]string{"tv": "w:1*", "4K": "w:1* r:1*"}
	k := h.keep(1, 6)
	h.work()
	h.versions(k, Version{AutoSlot, "tv"}, Version{"uhd", "4K"})
	h.clock.db = h.clock.db.Add(time.Hour)
	h.work()
	if got := h.has(); got != "auto w 6, uhd w 6" || !slices.Equal(h.sent, []string{"w"}) || len(h.searches) != 2 {
		t.Errorf("%s after %d searches, sent %v", got, len(h.searches), h.sent)
	}
	h.lists = map[string]string{"tv": "", "4K": ""}
	h.files = func(_ string, e core.ListedEpisode) bool { return e.Episode <= 6 }
	for n := 7; n <= 8; n++ {
		h.airs(1, 1, n, h.clock.db.AddDate(0, 0, -30))
	}
	h.days(60, k)
	if n, got := len(h.searches)-2, h.has(); n != 3 || got != "auto nothing 2, auto w 6, uhd nothing 2, uhd w 6" {
		t.Errorf("%d searches for two that nobody has, %s", n, got)
	}
}

// A version that an episode kept by itself gets from its show is looked for as the show's other
// episodes are: by itself, unless the show gets nothing by itself.
func TestSeasonOfAnEpisodeThatGetsAVersion(t *testing.T) {
	for _, auto := range []bool{true, false} {
		h := newHousehold(t)
		h.lists = map[string]string{"tv": "w:1*", "4K": "w:1*"}
		k, ctx := h.keep(1, 6), t.Context()
		own := core.EpisodeKey(1, 1, 1)
		must(h.s.Add(ctx, Keep{TitleKey: own, Profile: k.Profile}, keeper.reason()))
		keptIn(t, h.s, own, []Version{{ID: AutoSlot}})
		h.versions(k, Version{AutoSlot, k.Profile}, Version{"uhd", "4K"})
		h.work()
		if got := h.has(); got != "auto w 6, uhd w 5" {
			t.Fatalf("before: %s", got)
		}
		if !auto {
			must(h.db.ExecContext(ctx, `UPDATE keep_titles SET monitor=REPLACE(monitor,'"auto":true','"auto":false') WHERE id=?`, k.ID))
		}
		check(t, Service{Store: h.s}.AsHousehold(ctx, keeper, own, func(func(string) bool) []Version { return nil }, nil))
		h.pass(k)
		h.clock.db = h.clock.db.Add(time.Hour)
		h.work()
		if got, want := h.has(), map[bool]string{true: "auto w 6, uhd w 6", false: "auto w 6, uhd nothing 1, uhd w 5"}[auto]; got != want || !slices.Equal(h.sent, []string{"w"}) {
			t.Errorf("by itself %t: %s, want %s, sent %v", auto, got, want, h.sent)
		}
	}
}

// Ten leads that brought nothing rest the version that they were for. The other gets what
// is found for it meanwhile.
func TestSeasonsRestByVersion(t *testing.T) {
	h := newHousehold(t)
	h.lists = map[string]string{"HD": "a:1* b:1* c:1* d:1* e:1* f:1* g:1* h:1* i:1* j:1* k:1* l:1*", "4K": ""}
	h.ends = func(release string) string {
		if release == "good" {
			return ""
		}
		return "refused"
	}
	k := h.keep(1, 6)
	h.versions(k, Version{AutoSlot, "HD"}, Version{"uhd", "4K"})
	h.work()
	if len(h.sent) != FirstTries || h.waits(1, 1) != SeasonWaitsSends {
		t.Fatalf("sent %v, waits for %q", h.sent, h.waits(1, 1))
	}
	counts := must(h.s.readSeason(t.Context(), seasonKey{core.ShowKey(1), 1})).counts
	if first, uhd := countOf(counts, ""), countOf(counts, "uhd"); first.RestsUntil != ms(h.clock.db.Add(seasonRests)) || uhd.RestsUntil != 0 || uhd.Misses != 0 {
		t.Errorf("they rest until %+v, %+v", first, uhd)
	}
	h.lists["4K"] = "good:1*"
	h.days(4, k)
	if got := h.has(); got != "auto good 6, uhd good 6" || len(h.sent) != FirstTries+3 { // after its rest the first took the last two, and what the other holds
		t.Errorf("%s, sent %v", got, h.sent)
	}
}

// Each version goes by the answers of its own sources, whichever of them came first, while
// both are searched for at once and when only one is due: what came of the one's is nothing
// to the other.
func TestVersionsWaitForTheirOwnSources(t *testing.T) {
	for _, tc := range []struct {
		name  string
		how   core.SourceAnswer
		want  string // of the version with these sources
		again string // and an hour later
	}{
		{"answered", core.SourceAnswered, "searched 1, tried 0", "searched 1, tried 0"},
		{"failed", core.SourceFailed, "searched 0, tried 1", "searched 0, tried 2"},
		{"held", core.SourceHeld, "searched 0, tried 0, waits 1h0m0s", "searched 0, tried 0, waits 1h0m0s"},
		{"absent", core.SourceUnused, "searched 0, tried 0, no source", "searched 0, tried 0, no source"},
	} {
		for _, of := range []struct{ slot, profile string }{{AutoSlot, "4K"}, {"uhd", "4K"}, {AutoSlot, "HD"}, {"uhd", "HD"}} {
			slot := of.slot
			t.Run(tc.name+", "+slot+" "+of.profile, func(t *testing.T) {
				h := newHousehold(t)
				h.offers = func(core.ListedEpisode) string { return "" }
				h.answersOf = map[string]core.SourceAnswer{"HD": core.SourceAnswered, of.profile + "@" + keepVersion(slot): tc.how}
				healthy, versions := "uhd", []Version{{AutoSlot, of.profile}, {"uhd", "HD"}}
				if slot == "uhd" {
					healthy, versions = AutoSlot, []Version{{AutoSlot, "HD"}, {"uhd", of.profile}}
				}
				wait := func(slot string) SeasonWait {
					return must(h.s.SeasonWaits(t.Context(), core.ShowKey(1), 1))[versionRow(t, h.s, core.EpisodeKey(1, 1, 1), slot).ID]
				}
				says := func() string {
					w := wait(slot)
					out := fmt.Sprintf("searched %d, tried %d", w.Searches, w.Tries)
					if w.NoSource {
						out += ", no source"
					} else if !w.Unasked.IsZero() {
						out += fmt.Sprint(", waits ", w.Unasked.Sub(h.clock.db))
					}
					return out
				}
				h.versions(h.keep(1, 2), versions...)
				h.work()
				before, first := wait(healthy), says()
				h.clock.db = h.clock.db.Add(time.Hour)
				h.clock.t = h.clock.db
				h.work()
				if first != tc.want || says() != tc.again {
					t.Errorf("%s, then %s; want %s, then %s", first, says(), tc.want, tc.again)
				}
				if want := (SeasonWait{Searches: 1, Searched: before.Searched}); before != want || wait(healthy) != before || before.Searched.IsZero() {
					t.Errorf("the healthy one %+v, then %+v", before, wait(healthy))
				}
			})
		}
	}
}

// A source that is new has only the seasons looked at that miss something in a version that
// can use it: with one version those of the shows with such a profile, and with two of one
// profile those that are kept in the version.
func TestNewSourceWakesWhoCanUseIt(t *testing.T) {
	uhd := core.KeepAsker{Version: "uhd", Profile: "tv"}
	for _, tc := range []struct {
		name    string
		without map[string]bool
		gained  []core.KeepAsker
		want    []string // searched again
	}{
		{"the first version of one profile", map[string]bool{"tv": true, "own": true}, []core.KeepAsker{{Profile: "own"}}, []string{"2/1"}},
		{"the further version", map[string]bool{"tv@uhd": true}, []core.KeepAsker{uhd}, []string{"3/1"}},
		{"nobody here", map[string]bool{"tv": true, "own": true}, []core.KeepAsker{{Profile: "HD"}}, nil},
		{"all", map[string]bool{"tv": true, "own": true}, []core.KeepAsker{{Profile: "tv"}, {Profile: "own"}, uhd}, []string{"1/1", "2/1", "3/1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHousehold(t)
			h.offers = func(core.ListedEpisode) string { return "" }
			h.without = tc.without
			h.keep(1, 2)
			h.keep(2, 2)
			h.set(2, 0, "own")
			h.versions(h.keep(3, 2), Version{AutoSlot, "tv"}, Version{"uhd", "tv"})
			h.work()
			h.clock.db = h.clock.db.Add(time.Minute)
			h.clock.t = h.clock.db
			h.searches, h.without = nil, nil
			h.seasons.SourceAdded(tc.gained)
			h.work()
			if slices.Sort(h.searches); !slices.Equal(h.searches, tc.want) {
				t.Errorf("searched %v, want %v", h.searches, tc.want)
			}
		})
	}
}

// Another choice of a version's sources starts no search for what was searched for: neither for
// thousands of films that wait for a release in two versions, nor for the seasons of shows.
func TestAnotherChoiceStartsNoSearch(t *testing.T) {
	const films, shows = 3000, 20
	h, ctx := newHousehold(t), t.Context()
	h.offers = func(core.ListedEpisode) string { return "" }
	for show := range int64(shows) {
		h.versions(h.keep(show+1, 2), Version{AutoSlot, "tv"}, Version{"uhd", "tv"})
	}
	h.work()
	const each = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) `
	first, step := int64(core.MovieKey(1)), int64(core.MovieKey(2)-core.MovieKey(1))
	must(h.db.ExecContext(ctx, each+`INSERT INTO keep_titles(id,title_key,profile,created_at,updated_at) SELECT 100000+i,CAST(? AS BIGINT)+i*CAST(? AS BIGINT),'tv',1,1 FROM n`, films, first, step))
	must(h.db.ExecContext(ctx, each+`INSERT INTO keep_titles(id,title_key,slot,version_of,profile,created_at,updated_at) SELECT 200000+i,CAST(? AS BIGINT)+i*CAST(? AS BIGINT),'uhd',100000+i,'tv',1,1 FROM n`, films, first, step))
	must(h.db.ExecContext(ctx, `INSERT INTO keep_bindings(keep_id,title_key) SELECT id,title_key FROM keep_titles WHERE id>100000`))
	later := ms(h.clock.db.Add(6 * time.Hour))
	must(h.db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,keep_revision,binding_revision,title_key,kind,status,outcome,wait_until,due_at,created_at,updated_at) SELECT id,revision,1,title_key,'add','waiting','no-release',?,?,1,1 FROM keep_titles WHERE id>100000`, later, later))
	due := func() (n int) {
		t.Helper()
		check(t, h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM keep_jobs WHERE keep_id>100000 AND status='waiting' AND due_at<>?`, later).Scan(&n))
		return n
	}
	uhd := core.KeepAsker{Version: "uhd", Profile: "tv"}
	for name, choice := range map[string]struct {
		gained  []core.KeepAsker
		without map[string]bool // afterwards
	}{"more": {[]core.KeepAsker{uhd}, nil}, "others": {[]core.KeepAsker{uhd}, nil}, "less": {nil, nil}, "nobody": {nil, map[string]bool{"tv@uhd": true}}} {
		searches, marks := len(h.searches), h.marks()
		h.without = choice.without
		if len(choice.gained) > 0 {
			h.seasons.SourceAdded(choice.gained)
		}
		h.seasons.SearchesEdited()
		check(t, h.s.SourcesEdited(ctx))
		must(h.s.SearchesEdited(ctx))
		h.work()
		if n := due(); n != 0 || len(h.searches) != searches || !maps.Equal(h.marks(), marks) {
			t.Errorf("%s: %d films are due, %d more searches", name, n, len(h.searches)-searches)
		}
	}
}

// A source that is new has a season looked at for a version that no search was for yet.
func TestNewSourceForAFurtherVersion(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "" }
	k := h.keep(1, 2)
	h.work()
	asks := func() (n int) {
		t.Helper()
		must(h.db.ExecContext(t.Context(), `UPDATE keep_seasons SET waits=?,look_at=NULL`, SeasonWaitsDue))
		check(t, h.s.askSources(t.Context(), h.clock.db, nil, kinds{torrents: true}))
		check(t, h.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM keep_seasons WHERE look_at IS NOT NULL`).Scan(&n))
		return n
	}
	if n := asks(); n != 0 {
		t.Error("looked at, though each was searched for")
	}
	h.versions(k, Version{AutoSlot, "tv"}, Version{"uhd", "4K"})
	if n := asks(); n != 1 {
		t.Error("not looked at for the second version")
	}
	h.s.SetSeasonSources(func(as core.KeepAsker) (bool, bool) { return as.Profile == "4K", true })
	if n := asks(); n != 1 {
		t.Error("not looked at if only the second has a source")
	}
}

// A long season is searched once, in however many versions its episodes are missing.
func TestLongSeasonInSeveralVersions(t *testing.T) {
	h := newHousehold(t)
	h.offers = func(core.ListedEpisode) string { return "" }
	h.versions(h.keep(1, seasonPart+20), threeOf...)
	h.work()
	var least int
	check(t, h.db.QueryRowContext(t.Context(), `SELECT MIN(searches) FROM keep_season_candidates`).Scan(&least))
	if len(h.searches) != 1 || least != 1 {
		t.Errorf("%d searches, the least for %d", len(h.searches), least)
	}
}

// A long season takes the better release of each episode, as a short one does, and not a
// pack of a lower quality that has them all.
func TestLongSeasonTakesTheBetterReleases(t *testing.T) {
	for _, last := range []int{20, 10 * seasonPart} {
		h := newHousehold(t)
		h.offers = func(e core.ListedEpisode) string { return fmt.Sprintf("e%d:2 pack:1*", e.Episode) }
		h.keep(1, last)
		for range 12 {
			if _, _, err := h.seasons.Next(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		var raw string
		check(t, h.db.QueryRowContext(t.Context(), `SELECT leads FROM keep_seasons`).Scan(&raw))
		leads := listOf[seasonLead](raw)
		for _, l := range leads {
			if h.names[l.Content] == "pack" {
				t.Errorf("season of %d: the pack for %d", last, len(l.Keeps))
			}
		}
		if len(leads) == 0 {
			t.Errorf("season of %d: nothing is got", last)
		}
	}
}

// A copy that a further version lost is looked for by that version, and by the season of
// its episode as that of the first.
func TestSeasonsOfFurtherVersions(t *testing.T) {
	w := newShowWorld(t, Policy{All: true}, 3)
	w.pass(20)
	keptIn(t, w.s, w.show.TitleKey, threeOf)
	w.pass(20)
	var ids []int64
	for _, version := range []string{AutoSlot, "small", "uhd"} {
		ids = append(ids, versionRow(t, w.s, sxe(1, 1), version).ID)
	}
	of := must(w.s.seasonsOf(t.Context(), ids))
	want := seasonKey{w.show.TitleKey, 1}
	if len(of) != 3 || slices.ContainsFunc(ids, func(id int64) bool { return of[id] != want }) {
		t.Errorf("seasons %+v", of)
	}
}
