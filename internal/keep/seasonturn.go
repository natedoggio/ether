package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

// A kept show gets the episodes it misses by itself, a season at a time. Each
// look at a season reads what there is anew (seasonFacts), one function says
// what comes next (nextStep), and that is done and written down. So a look that
// was cut off anywhere is simply made again.
//
// A season's row has what nothing else says: when it is looked at next and what
// it waits for, the leads at work, and what became of the releases before them.
// It is the show's by key, not its keep's, and stays for seasonAfter once nobody
// keeps the show, so that one that is stopped and kept again neither gets the
// same release twice nor is searched at once again.
//
// marks is the season's version. Everything that a look goes by and that somebody
// else changes raises it (askSeason, askWhere, askMissing): an edit of the show, a
// stop, a new order, a person's search, other accounts, a new source. What a look
// decided holds only while it is the same: a lead, the start of a search and what
// is written down ask for it with the row locked (writeSeason, sameSeason). If it
// is not, nothing is done, and the season is looked at again.
const seasonTurnStep = 41

func init() {
	// look_at is when to look, NULL while the season rests until something
	// changes, or is in line for a lead or a search; waits is what it waits for
	// (SeasonWaits*). leads, sends and reads are seasonLead, seasonSend and
	// seasonRead, '' for none, known the titles that a look found missing and
	// that had no copy since. misses is how many leads in a row brought no copy,
	// rests_until until when there is none because those were too many.
	// searched_at is when a search of the season that a source answered last
	// ended, seen_at when a pass last found the show kept, newest_at when the
	// newest of its missing episodes came out.
	store.Register("keep", seasonTurnStep, `
CREATE TABLE keep_seasons(
 show_key INTEGER NOT NULL,
 season INTEGER NOT NULL,
 look_at BIGINT,
 marks INTEGER NOT NULL DEFAULT 0,
 waits TEXT NOT NULL DEFAULT '',
 leads TEXT NOT NULL DEFAULT '',
 sends TEXT NOT NULL DEFAULT '',
 reads TEXT NOT NULL DEFAULT '',
 known TEXT NOT NULL DEFAULT '',
 misses INTEGER NOT NULL DEFAULT 0,
 rests_until BIGINT NOT NULL DEFAULT 0,
 searched_at BIGINT NOT NULL DEFAULT 0,
 seen_at BIGINT NOT NULL DEFAULT 0,
 newest_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(show_key,season)
);
CREATE INDEX keep_seasons_look ON keep_seasons(look_at,show_key,season) WHERE look_at IS NOT NULL;
CREATE INDEX keep_seasons_leads ON keep_seasons(show_key,season) WHERE leads<>'';
CREATE INDEX keep_seasons_lead_line ON keep_seasons(newest_at,show_key,season) WHERE waits='lead';
CREATE INDEX keep_seasons_search_line ON keep_seasons(newest_at,show_key,season) WHERE waits='search';
`)
}

// seasonCountsStep counts by version the leads that brought no copy. Its column is there
// before a server listens. version_counts are the leadCounts of further versions, empty for none.
// Those of the first are in known, misses and rests_until.
const seasonCountsStep = searchesStep

const seasonCountsColumn = `
ALTER TABLE keep_seasons ADD COLUMN version_counts TEXT NOT NULL DEFAULT '';`

// seasonAfter is how long a season's row stays once nobody keeps the show.
const seasonAfter = 30 * 24 * time.Hour

// seasonLead is a season's job at work, or one whose end no look has seen to.
type seasonLead struct {
	Job     int64   `json:"job"`
	Content string  `json:"content"`           // its key (Pick.offerKey)
	Version string  `json:"version,omitempty"` // whose list it is of (keepVersion)
	Keeps   []int64 `json:"keeps"`             // it was chosen for, its own among them
}

// seasonSend is what the leads of a release say against another one of it. It
// says nothing of a torrent that is held.
type seasonSend struct {
	Content string `json:"content"`           // its key (Pick.offerKey)
	Refused bool   `json:"refused,omitempty"` // or dead: not again for the season
	// Until: no lead before. Account says that this is an account's answer, and
	// so over when the accounts are changed. Waits: it can be had then, so nothing else is
	// searched for meanwhile. Without either nobody can tell what became of a send. Rounds
	// is how many leads said nothing of an NZB (round).
	Until   int64 `json:"until,omitempty"`
	Account bool  `json:"account,omitempty"`
	Waits   bool  `json:"waits,omitempty"`
	Rounds  int   `json:"rounds,omitempty"`
	// Saved: the NZB was downloaded, and no indexer is needed for another episode of it.
	Saved bool `json:"saved,omitempty"`
	// Unproven are the episodes whose file in it no check can prove whole, in any version. For
	// them it comes after all that there is (seasonFacts.unproven).
	Unproven []core.RatingKey `json:"unproven,omitempty"`
	// Keeps are those whose lead found that it has no file for them, and Episodes theirs: it
	// has none for these in any version (noteAbsent). Unfit are by version (keepVersion) those that it was
	// nothing for by the rules of that. Both count until KeepsUntil. After releaseLeads of
	// them it is nothing for anybody, or for anybody in that version.
	Keeps      []int64            `json:"keeps,omitempty"`
	Episodes   []core.RatingKey   `json:"episodes,omitempty"`
	Unfit      map[string][]int64 `json:"unfit,omitempty"`
	KeepsUntil int64              `json:"keepsUntil,omitempty"`
	// No is which accounts said no to an add of it, for a week after the last no, or that
	// they have it already, for as long as that counts: a job of the season does not ask
	// them again before. Missed: all of that is counted as one of
	// the leads that brought nothing. Full: until then it waits for a full account
	// after such a no, and is one of roomWaits.
	No     []AccountNo `json:"no,omitempty"`
	Missed bool        `json:"missed,omitempty"`
	Full   int64       `json:"full,omitempty"`
}

// says reports whether t still rules something out.
func (t seasonSend) says(now time.Time) bool {
	return t.Refused || t.Until > ms(now) || t.KeepsUntil > ms(now) || len(t.noes(now)) > 0 ||
		t.Rounds > 0 && fromMS(t.Until).Add(nothingFor).After(now)
}

// tried reports whether a lead with the release ended, and not because it had to wait.
func (t seasonSend) tried() bool {
	return t.Refused || t.KeepsUntil > 0 || t.silent() || len(t.Unproven) > 0 || !t.Waits && (t.Until > 0 || len(t.No) > 0)
}

// silentRounds is after how many rounds that said nothing of an NZB a job puts it behind the
// others (match.nzbRounds), and the season no longer relies on it.
const silentRounds = 3

func (t seasonSend) silent() bool { return t.Rounds >= silentRounds }

// noes are the accounts whose answer still counts.
func (t seasonSend) noes(now time.Time) (out []AccountNo) {
	for _, n := range t.No {
		if n.Until > ms(now) {
			out = append(out, n)
		}
	}
	return out
}

// seasonRead is what the readings of a torrent that is held said.
type seasonRead struct {
	Content string `json:"content"`
	Useless bool   `json:"useless,omitempty"` // for anybody
	// It has no file for Keeps, and so none for Episodes in any version (noteAbsent).
	Keeps    []int64          `json:"keeps,omitempty"`
	Episodes []core.RatingKey `json:"episodes,omitempty"`
	Unfit    []int64          `json:"unfit,omitempty"` // these may not have it, by the rules of their version
	// Unsure are those of whom nobody could tell, the one asked for longest ago
	// first, and Unclear how many readings said so of somebody since none did.
	// They are not asked for again before Again.
	Unsure  []int64 `json:"unsure,omitempty"`
	Unclear int     `json:"unclear,omitempty"`
	Again   int64   `json:"again,omitempty"`
	// Until is how long all of that counts.
	Until int64 `json:"until"`
}

// leadCount is how the leads of one version went. Another has other rules, so they rest one
// version and not the season.
type leadCount struct {
	Version    string  `json:"version,omitempty"`    // keepVersion
	Misses     int     `json:"misses,omitempty"`     // leads in a row that brought no copy
	RestsUntil int64   `json:"restsUntil,omitempty"` // no lead before, for those were too many
	Known      []int64 `json:"known,omitempty"`      // the titles that a look found missing and that had no copy since
}

func (c leadCount) empty() bool { return c.Misses == 0 && c.RestsUntil == 0 && len(c.Known) == 0 }

// seasonState is a season's row.
type seasonState struct {
	seasonKey
	lookAt   time.Time // zero while it rests
	marks    int64
	waits    string
	leads    []seasonLead
	sends    []seasonSend
	reads    []seasonRead
	counts   []leadCount // by version
	searched time.Time
	newest   time.Time

	over  bool                 // a lead is over just now
	since time.Time            // seasonMeans.since
	heard map[string]time.Time // until when an indexer gives nothing to jobs that nobody waits for, as its own was told
}

const seasonColumns = `show_key,season,COALESCE(look_at,0),marks,waits,leads,sends,reads,known,misses,rests_until,version_counts,searched_at,newest_at`

func scanSeason(row interface{ Scan(...any) error }) (seasonState, error) {
	var st seasonState
	var look, searched, newest int64
	var leads, sends, reads, known, further string
	var first leadCount
	err := row.Scan(&st.show, &st.season, &look, &st.marks, &st.waits, &leads, &sends, &reads, &known, &first.Misses, &first.RestsUntil, &further, &searched, &newest)
	if errors.Is(err, sql.ErrNoRows) {
		return st, ErrNotFound
	}
	st.lookAt, st.searched, st.newest = fromMS(look), fromMS(searched), fromMS(newest)
	st.leads, st.sends, st.reads, first.Known = listOf[seasonLead](leads), listOf[seasonSend](sends), listOf[seasonRead](reads), listOf[int64](known)
	st.counts = append([]leadCount{first}, listOf[leadCount](further)...)
	return st, err
}

// listOf reads a stored list; what cannot be read says nothing.
func listOf[T any](raw string) (out []T) {
	if raw == "" || json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

// readSeason reads a season's row; ErrNotFound without one.
func (s *Store) readSeason(ctx context.Context, season seasonKey) (seasonState, error) {
	return scanSeason(s.db.QueryRowContext(ctx, `SELECT `+seasonColumns+` FROM keep_seasons WHERE show_key=? AND season=?`, season.show, season.season))
}

// writeSeason writes a season's row as a look leaves it, in a transaction of the
// leader, if it is as the look read it (marks). It reports whether it was.
func (s *Store) writeSeason(ctx context.Context, st seasonState) (same bool, err error) {
	list := func(n int, of any) string {
		if n == 0 || err != nil {
			return ""
		}
		var raw []byte
		raw, err = json.Marshal(of)
		return string(raw)
	}
	first := countOf(st.counts, "")
	further := slices.DeleteFunc(slices.Clone(st.counts), func(c leadCount) bool { return c.Version == "" || c.empty() })
	args := []any{ms(st.lookAt), list(len(st.leads), st.leads), list(len(st.sends), st.sends), list(len(st.reads), st.reads), list(len(first.Known), first.Known),
		first.Misses, first.RestsUntil, list(len(further), further), ms(st.searched), ms(st.newest), st.show, st.season, st.marks}
	if err != nil {
		return false, err
	}
	n, err := s.setSeasons(ctx, st.waits, `look_at=NULLIF(CAST(? AS BIGINT),0),leads=?,sends=?,reads=?,known=?,misses=?,rests_until=?,version_counts=?,searched_at=?,newest_at=?`, `show_key=? AND season=? AND marks=?`, args...)
	return n > 0, err
}

// setSeasons changes the rows of the seasons that where selects and returns how many
// there were. What a season waits for is written here and nowhere else (but when it
// begins, askMissing), so that the show's row on the list hears of it.
func (s *Store) setSeasons(ctx context.Context, waits, set, where string, args ...any) (n int, err error) {
	err = s.each(ctx, `UPDATE keep_seasons SET waits=?,`+set+` WHERE `+where+` RETURNING show_key`, func(rows *sql.Rows) error {
		var show core.RatingKey
		err := rows.Scan(&show)
		n++
		s.touchSeason(show)
		return err
	}, append([]any{waits}, args...)...)
	return n, err
}

// sameSeason locks a season's row and reports whether it is as a look read it.
func (s *Store) sameSeason(ctx context.Context, season seasonKey, marks int64) (bool, error) {
	var now int64
	err := s.db.QueryRowContext(ctx, `SELECT marks FROM keep_seasons WHERE show_key=? AND season=?`+store.ForUpdate(store.DialectOf(s.pool)), season.show, season.season).Scan(&now)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && now == marks, err
}

// askSeason has a season looked at now and reports whether it has a row.
func (s *Store) askSeason(ctx context.Context, season seasonKey, at time.Time) (bool, error) {
	if ok, err := s.applied(ctx, "keep", seasonTurnStep); err != nil || !ok {
		return false, err
	}
	n, err := s.setSeasons(ctx, ``, `look_at=?,marks=marks+1`, `show_key=? AND season=?`, ms(at), season.show, season.season)
	return n > 0, err
}

// AskShow has all seasons looked at of the shows that keep a title, once it was
// bound to a torrent that can have others of theirs. A lost one is made up for by
// the show's pass.
func (s *Store) AskShow(ctx context.Context, keep int64) error {
	if ok, err := s.applied(ctx, "keep", showReasonsStep, seasonTurnStep); err != nil || !ok {
		return err
	}
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT h.name FROM keep_bindings b JOIN keep_holds h ON h.id=b.hold_id WHERE b.keep_id=? AND h.protocol=?
 AND EXISTS(SELECT 1 FROM keep_reasons r WHERE r.keep_id=`+titleSQL("b.keep_id")+` AND r.reason='monitor') LIMIT 1`, keep, core.ProtocolTorrent).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !SeveralEpisodes(name) {
		return nil
	}
	if err != nil {
		return err
	}
	shows, err := s.showsOf(ctx, keep)
	if err != nil || len(shows) == 0 {
		return err
	}
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		in := s.WithTx(tx)
		at, err := in.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		_, err = in.askWhere(ctx, at, `show_key IN (SELECT title_key FROM keep_titles WHERE scope='show' AND id IN (`+marks(len(shows))+`))`, shows...)
		return err
	})
}

// showsOf are the shows, by their keeps, that keep a title.
func (s *Store) showsOf(ctx context.Context, keep int64) (shows []any, err error) {
	reasons, err := s.Reasons(ctx, keep)
	for _, r := range reasons {
		if id := ShowOf([]Reason{r}); id != 0 {
			shows = append(shows, id)
		}
	}
	return shows, err
}

// seasonTaken has the season looked at of an episode that a person has a job for
// from now on.
func (s *Store) seasonTaken(ctx context.Context, keep int64, title core.RatingKey, at time.Time) error {
	if title.Kind() != core.KindEpisode {
		return nil
	}
	if ok, err := s.applied(ctx, "keep", showReasonsStep, showPassStep, seasonStep, seasonTurnStep); err != nil || !ok {
		return err
	}
	shows, err := s.showsOf(ctx, keep)
	if err != nil || len(shows) == 0 {
		return err
	}
	// A pick goes on to revoke the episode's choices, whose row comes before the
	// season's (lockRows).
	if err := s.lockSeasonEpisodes(ctx, `keep_id=?`, keep); err != nil {
		return err
	}
	_, err = s.askWhere(ctx, at, `(show_key,season) IN (SELECT sh.title_key,m.season FROM keep_members m JOIN keep_titles sh ON sh.id=m.show_id WHERE m.title_key=? AND m.show_id IN (`+marks(len(shows))+`))`, append([]any{title}, shows...)...)
	return err
}

// sizeOfFile reports that the size of the add's release is that of the one file its
// source named in a pack, so the size of the torrent is not known.
func (d Dispatch) sizeOfFile() bool {
	var t core.ReleaseTarget
	if d.Target == "" || json.Unmarshal([]byte(d.Target), &t) != nil {
		return false
	}
	return (t.FileName != "" || t.ExactFile != "" || t.FileIndex != nil) && SeveralEpisodes(d.ReleaseName)
}

// SeveralEpisodes reports whether a torrent of this name can have more than one
// episode.
func SeveralEpisodes(name string) bool {
	i := releaseparse.Parse(name)
	return i.FullSeason || max(len(i.Episodes), len(i.AbsoluteEpisodes)) != 1
}

// askWhere has the seasons looked at that a condition selects, and reports how many.
func (s *Store) askWhere(ctx context.Context, at time.Time, where string, args ...any) (int, error) {
	if err := s.lockSeasons(ctx, where, args...); err != nil {
		return 0, err
	}
	return s.setSeasons(ctx, ``, `look_at=?,marks=marks+1`, where, append([]any{ms(at)}, args...)...)
}

// changeSeasons has the seasons looked at that a condition selects, each changed
// before.
func (s *Store) changeSeasons(ctx context.Context, at time.Time, change func(*seasonState), where string, args ...any) error {
	if err := s.lockSeasons(ctx, where, args...); err != nil {
		return err
	}
	var of []seasonState
	if err := s.each(ctx, `SELECT `+seasonColumns+` FROM keep_seasons WHERE `+where+` ORDER BY show_key,season`, func(rows *sql.Rows) error {
		st, err := scanSeason(rows)
		of = append(of, st)
		return err
	}, args...); err != nil {
		return err
	}
	for _, st := range of {
		change(&st)
		if _, err := s.writeSeason(ctx, st); err != nil {
			return err
		}
		if _, err := s.askSeason(ctx, st.seasonKey, at); err != nil {
			return err
		}
	}
	return nil
}

// What the household can get changes, and that can help a season that waits: another
// account, or room on one; another indexer, or other limits of one; that torrents or NZBs
// are on now, or off. helpedBy says for each state which of these it is for. Who waits for
// a person, a pin or a lead waits on, and who waits for the sends too.
type help uint8

const (
	anAccount help = 1 << iota
	anIndexer
	aKind
)

var helpedBy = map[string]help{
	SeasonWaitsAddsOff: anAccount | aKind, SeasonWaitsAccount: anAccount | anIndexer | aKind, SeasonWaitsIndexer: anAccount | anIndexer | aKind,
	SeasonWaitsNoSource: anIndexer | aKind, SeasonWaitsDue: anIndexer | aKind, SeasonWaitsHeld: anIndexer | aKind, SeasonWaitsRelease: aKind,
	SeasonWaitsSearch: anIndexer, SeasonWaitsLead: 0, SeasonWaitsAdd: 0, SeasonWaitsPerson: 0, SeasonWaitsSends: 0, SeasonWaitsPin: 0, SeasonWaitsNothing: 0, SeasonWaitsRetry: 0,
}

// waitsFor selects the seasons in a state that this can help.
func waitsFor(what help) string {
	var states []string
	for state, by := range helpedBy {
		if by&what != 0 {
			states = append(states, `'`+state+`'`)
		}
	}
	slices.Sort(states)
	return `waits IN (` + strings.Join(states, ",") + `)`
}

// waitsOnAccounts are the seasons that wait for an account, or that have a release
// none took, and openToAccounts opens those releases again.
var waitsOnAccounts = `(` + waitsFor(anAccount) + ` OR sends LIKE '%"account"%')`

func openToAccounts(st *seasonState) {
	for i := range st.sends {
		if t := &st.sends[i]; t.Account {
			t.Until, t.Account, t.Full = 0, false, 0
		}
	}
}

// askAccounts has every one of them looked at: the accounts are not what they
// were.
func (s *Store) askAccounts(ctx context.Context) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error { return s.WithTx(tx).askForAccounts(ctx) })
}

// askProviders has the seasons look anew at the NZBs whose articles were gone: the Usenet
// providers are others now, and may have them. The leads that failed for that count no more.
func (s *Store) askProviders(ctx context.Context, at time.Time) error {
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		return s.WithTx(tx).changeSeasons(ctx, at, func(st *seasonState) {
			for i := range st.sends {
				if t := &st.sends[i]; isNZB(t.Content) && len(t.Episodes) > 0 {
					if t.Keeps, t.Episodes = nil, nil; len(t.Unfit) == 0 {
						t.KeepsUntil = 0
					}
					for i := range st.counts {
						st.counts[i].Misses, st.counts[i].RestsUntil = 0, 0
					}
				}
			}
		}, `sends LIKE ? AND sends LIKE '%"episodes"%'`, `%"content":"`+nzbKey+`%`)
	})
}

// askSources has the seasons looked at that a source can help (askUnasked). A term begins
// with those for which there was no source at all: one can have come while no server was
// there. With a new source, for the versions that gained one, it is also those whose sources
// could not be asked for a time. on is what the household gets.
func (s *Store) askSources(ctx context.Context, at time.Time, gained []core.KeepAsker, on kinds) error {
	var served []core.KeepAsker
	if err := s.each(ctx, `SELECT DISTINCT slot,profile FROM keep_titles WHERE `+showVersionsSQL, func(rows *sql.Rows) error {
		var slot, profile string
		err := rows.Scan(&slot, &profile)
		as := core.KeepAskerFor(slot, profile)
		if has, known := s.servedFor(as, on); has && known && (gained == nil || slices.Contains(gained, as)) {
			served = append(served, as)
		}
		return err
	}); err != nil || len(served) == 0 {
		return err
	}
	return s.WithLeaderTx(ctx, func(tx *sql.Tx) error {
		_, err := s.WithTx(tx).askUnasked(ctx, at, gained != nil, []seasonsOfShows{{`show_key IN (SELECT title_key FROM keep_titles WHERE ` + showVersionsSQL + ` AND ` + askerSQL + ` IN (` + marks(len(served)) + `))`, askerArgs(served)}}, served)
		return err
	})
}

// showVersionsSQL is the rows of keep_titles whose profiles the seasons of a show go by: one for
// each version that it is kept in.
const showVersionsSQL = `scope='show' AND has_version=1`

// askerSQL names of a row of keep_titles for whom its sources are asked, as askerArgs do. No
// slot has a space.
const askerSQL = `slot||' '||profile`

func askerArgs(of []core.KeepAsker) []any {
	args := make([]any, len(of))
	for i, as := range of {
		args[i] = cmp.Or(as.Version, AutoSlot) + " " + as.Profile
	}
	return args
}

// seasonsOfShows selects rows of keep_seasons and keep_season_candidates by their show.
type seasonsOfShows struct {
	where string
	args  []any
}

// askUnasked is the one rule for which seasons are looked at when it changes who may be
// asked for them, be it by a source or by another profile: only those that the change can
// help. The caller names the shows of which a version has a source from now on, one of
// served; of their seasons it is those that could ask nobody, for good or, with held, for a
// time. It reports how many there are, and then the leader is to be woken.
//
// One that was searched often enough stays at rest, and its count goes on: a new source
// would else be asked for all that a library misses at once. One that waits for a time does
// so for the first of its episodes: it is looked at if there was nobody to ask for another,
// which searches nothing before its time. One in line for a search can wait there for the
// turn of a source (canAsk), and the look says what it is to be searched for now. An
// episode that a person keeps under a profile of its own has a job for that, and does not
// count here.
func (s *Store) askUnasked(ctx context.Context, at time.Time, held bool, of []seasonsOfShows, versions []core.KeepAsker) (n int, err error) {
	served := askerArgs(versions)
	unasked := `unasked_until<0`
	if held {
		unasked = `unasked_until<>0`
	}
	// No other version: their sources are what they were.
	unasked += ` AND (SELECT ` + askerSQL + ` FROM keep_titles k WHERE k.id=keep_season_candidates.keep_id) IN (` + marks(len(served)) + `)`
	// One table after the other, for all shows (locks.go).
	for _, shows := range of {
		if err := s.lockSeasonEpisodes(ctx, shows.where+` AND `+unasked, slices.Concat(shows.args, served)...); err != nil {
			return 0, err
		}
	}
	for _, shows := range of {
		where := shows.where + ` AND ` + waitsFor(anIndexer) + ` AND (waits=? OR EXISTS(SELECT 1 FROM keep_season_candidates WHERE keep_season_candidates.show_key=keep_seasons.show_key AND keep_season_candidates.season=keep_seasons.season AND ` + unasked + `) OR waits<>? AND ` + neverAskedSQL + `)`
		args := slices.Concat(shows.args, []any{SeasonWaitsNoSource}, served, []any{SeasonWaitsSearch, ms(at)})
		some, err := s.askWhere(ctx, at, where, args...)
		if err != nil {
			return 0, err
		}
		n += some
	}
	for _, shows := range of {
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET unasked_until=0 WHERE `+shows.where+` AND `+unasked, slices.Concat(shows.args, served)...); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// neverAskedSQL says that an episode of a season is out and missing in some version, which
// was part of no search yet.
const neverAskedSQL = `EXISTS(SELECT 1 FROM keep_titles s CROSS JOIN keep_members m CROSS JOIN keep_titles k CROSS JOIN keep_bindings b
 WHERE s.title_key=keep_seasons.show_key AND s.scope='show' AND s.slot='` + AutoSlot + `' AND m.show_id=s.id AND m.season=keep_seasons.season AND (m.out<>0 OR m.airs_at BETWEEN 1 AND ?)
 AND k.title_key=m.title_key AND k.scope='title' AND k.has_version=1 AND b.keep_id=k.id AND b.hold_id IS NULL
 AND NOT EXISTS(SELECT 1 FROM keep_season_candidates c WHERE c.keep_id=k.id AND c.searches+c.tries>0))`

// startOver forgets what the seasons of a show went by before a person asked for
// something else, or the show got another order: what was read in its torrents,
// for whom a release was nothing, and how many leads brought no copy. A release
// that was refused stays so. With counts it also forgets what was searched for
// its episodes. of says which seasons that is about, nil for all: what is asked for in
// one is no reason to search another anew. The show is locked.
func (s *Store) startOver(ctx context.Context, show core.RatingKey, at time.Time, counts bool, of func(season int) bool) error {
	if ok, err := s.applied(ctx, "keep", seasonStep, seasonAutoStep, seasonTurnStep); err != nil || !ok {
		return err
	}
	ofShow, args := `show_key=?`, []any{show}
	if of != nil {
		var seasons []any
		if err := s.each(ctx, `SELECT season FROM keep_seasons WHERE show_key=? UNION SELECT season FROM keep_season_candidates WHERE show_key=?`, func(rows *sql.Rows) error {
			var season int
			err := rows.Scan(&season)
			if err == nil && of(season) {
				seasons = append(seasons, season)
			}
			return err
		}, show, show); err != nil || len(seasons) == 0 {
			return err
		}
		ofShow, args = ofShow+` AND season IN (`+marks(len(seasons))+`)`, append(args, seasons...)
	}
	if counts {
		if err := s.lockSearches(ctx, ofShow, args...); err != nil {
			return err
		}
		if err := s.lockSeasonEpisodes(ctx, ofShow, args...); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE keep_season_candidates SET searches=0,searched_at=0,tries=0,tried_at=0 WHERE `+ofShow, args...); err != nil {
			return err
		}
	}
	return s.changeSeasons(ctx, at, func(st *seasonState) {
		st.reads = nil
		for i := range st.counts {
			st.counts[i].Misses, st.counts[i].RestsUntil = 0, 0
		}
		for i := range st.sends {
			st.sends[i].Keeps, st.sends[i].Episodes, st.sends[i].Unfit, st.sends[i].KeepsUntil = nil, nil, nil, 0
		}
		if counts {
			st.searched = time.Time{}
		}
	}, ofShow, args...)
}

// askMissing has every season looked at of which the show keeps an episode that
// misses its copy (missesSQL), at the end of its pass with the show locked. Specials have
// no season's job, and a show that has left its lists misses nothing.
func (s *Store) askMissing(ctx context.Context, sh showRow, at time.Time) error {
	if ok, err := s.applied(ctx, "keep", seasonTurnStep, lossStep); err != nil || !ok {
		return err
	}
	// All of them, for the last statement here has the others too.
	if err := s.lockSeasons(ctx, `show_key=?`, sh.key); err != nil {
		return err
	}
	s.touchSeason(sh.key)
	if !sh.left {
		by := showReason(sh.id)
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_seasons(show_key,season,look_at,marks)
SELECT CAST(? AS BIGINT),m.season,CAST(? AS BIGINT),1`+ofRowsSQL+inRowsWhere+` AND m.season>0 AND `+missesSQL+` GROUP BY m.season ORDER BY m.season
 ON CONFLICT(show_key,season) DO UPDATE SET look_at=excluded.look_at,marks=keep_seasons.marks+1,waits=''`, sh.key, ms(at), sh.slot, by.Reason, by.Source, sh.id); err != nil {
			return err
		}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE keep_seasons SET seen_at=? WHERE show_key=?`, ms(at), sh.key)
	return err
}

// pruneSeasonTurns deletes the rows of shows that nobody has kept for
// seasonAfter.
func (s *Store) pruneSeasonTurns(ctx context.Context, now time.Time) error {
	if ok, err := s.applied(ctx, "keep", seasonTurnStep); err != nil || !ok {
		return err
	}
	const unused = `seen_at<? AND NOT EXISTS(SELECT 1 FROM keep_titles k WHERE k.scope='show' AND k.title_key=keep_seasons.show_key)`
	before := ms(now.Add(-seasonAfter))
	if err := s.lockSeasons(ctx, unused, before); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM keep_seasons WHERE `+unused, before)
	return err
}
