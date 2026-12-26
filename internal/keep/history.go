package keep

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// historyVersionStep has events name the version they are about (versions.go).
const historyVersionStep = 58

// The history says what happened to a kept title and when, one row per
// event, written by record in the transaction that makes the change. It is
// for people to read: nothing Keep or Play decides comes from it, and a row
// that is missing changes nothing (TestHistoryDecidesNothing).
//
// An event is one insert and nothing else. What goes, and when, is decided by
// one daily walk alone (PruneHistory), from the keeps as they are then: a row
// has no foreign key and says nothing of its end. An event of an account
// belongs to no title (title_key 0).
func init() {
	store.Register("keep", 26, `
CREATE TABLE keep_history(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 title_key INTEGER NOT NULL,
 event TEXT NOT NULL,
 at INTEGER NOT NULL,
 first_at INTEGER NOT NULL,
 times INTEGER NOT NULL DEFAULT 1,
 result TEXT NOT NULL DEFAULT '',
 attempt TEXT NOT NULL DEFAULT '',
 name TEXT NOT NULL DEFAULT '',
 name_hidden INTEGER NOT NULL DEFAULT 0,
 size INTEGER NOT NULL DEFAULT 0,
 account TEXT NOT NULL DEFAULT '',
 service TEXT NOT NULL DEFAULT '',
 actor INTEGER NOT NULL DEFAULT 0,
 detail TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX keep_history_title ON keep_history(title_key,id);
`)
	store.Register("keep", historyVersionStep, `ALTER TABLE keep_history ADD COLUMN version TEXT NOT NULL DEFAULT '';`)
}

// historyListColumns is the history's part of keep/50 (HistoryEvent.List).
const historyListColumns = `
ALTER TABLE keep_history ADD COLUMN list_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_history ADD COLUMN asked_by INTEGER NOT NULL DEFAULT 0;
ALTER TABLE keep_history ADD COLUMN approved_by INTEGER NOT NULL DEFAULT 0;
`

const (
	// historyRows is how many events of a title are shown and kept, the
	// newest.
	historyRows = 100
	// historyAfter is how long after its newest event the history of a
	// title nobody keeps goes.
	historyAfter = 180 * 24 * time.Hour
	// HistoryPruneEvery is how often the runner walks the history, on turns
	// it runs anyway; one step of the walk looks at about historyPrune rows
	// and removes at most as many.
	HistoryPruneEvery = 24 * time.Hour
	historyPrune      = 5000
	historyChunk      = 250
)

// Event kinds. The set is open: a reader passes on a kind it does not know.
const (
	EventKept            = "kept"
	EventStopped         = "stopped"  // a person's keep ended; result still-kept while another keeps it
	EventSearched        = "searched" // a search that answered; name is the release it chose
	EventAddStarted      = "add-started"
	EventAddEnded        = "add-ended"
	EventTied            = "tied"        // bound to a copy that was already there
	EventReplaced        = "replaced"    // a better copy took the place of its own; name is the one it had, result why (core.KeepWhy)
	EventOldRemoved      = "old-removed" // that one was removed from its account
	EventOldStays        = "old-stays"   // it was not; result says why (StaysShared and those after it)
	EventPicked          = "picked"
	EventPickCleared     = "pick-cleared"
	EventPickEnded       = "pick-ended"      // nobody can tell which episode it was for (endPicks); of the show, once that lets go of the title
	EventShowChanged     = "show-changed"    // what a show keeps, or how; result narrowed if a part was taken away
	EventSeasonSearched  = "season-searched" // of a show, in the background; result as SeasonSearch.Outcome
	EventSeasonLead      = "season-add"      // a release of a season is got; name is the release
	EventSwitchedOn      = "switched-on"     // an episode by itself, in its show
	EventSwitchedOff     = "switched-off"
	EventLost            = "lost"           // no usable copy has the title's file any more; result failed when one is there and failed
	EventFoundAgain      = "found-again"    // one that was gone or had failed is there again
	EventRenumbered      = "renumbered"     // its episode has another number now
	EventRepairStarted   = "repair-started" // the torrent of a lost copy is put back
	EventRepairEnded     = "repair-ended"   // it cannot be had for now; result says why
	EventRefused         = "refused"        // a person blocked its copy, which stays where it is
	EventRefusalLifted   = "refusal-lifted" // and does not any more: it is the title's copy again
	EventRepairAnother   = "repair-another" // it is given up, and another release is looked for; result says why
	EventAccountFrozen   = "account-frozen"
	EventAccountReleased = "account-released"
	EventListLeft        = "list-left"   // the list does not have it any more; what is held stays
	EventListBack        = "list-back"   // it has it again
	EventVersionOn       = "version-on"  // it is kept in this version from now on
	EventVersionOff      = "version-off" // it is not any more; what is held stays
)

// Why a search chose its release (HistoryDetail.Why).
const (
	ChoseBest   = "best"   // the first of the ranked list
	ChoseNext   = "next"   // the ones before it were tried already
	ChosePicked = "picked" // the release a person picked
	ChoseHeld   = "held"   // a copy is already there
)

// NoneBetter is the result of a search for something better than the title's copy that
// found nothing to add.
const NoneBetter = "none-better"

// HistoryDetail is the detail column.
type HistoryDetail struct {
	Found    int    `json:"found,omitempty"`         // releases the search returned
	Why      string `json:"why,omitempty"`           // why this release
	Coverage string `json:"coverage,omitempty"`      // core.KeepCoverage kinds, as a job records them
	Reason   string `json:"reason,omitempty"`        // why it is kept (Reason.Reason), or was tied (BoundBy)
	Was      string `json:"was,omitempty"`           // the episode a renumbered title was kept for (Story.id), when
	Now      string `json:"now,omitempty"`           // a person has this one looked for in its place
	Season   int    `json:"season,omitempty"`        // of a show's event that is about one
	Missing  bool   `json:"sourceMissing,omitempty"` // the search went without a source that did not answer
	// Replacement is the same in a replaced and in what became of the old copy, and nowhere else.
	Replacement string `json:"replacement,omitempty"`
}

// HistoryEvent is one event. A writer sets what it knows; record cleans
// every text, so Name may be the release name as it came.
type HistoryEvent struct {
	Title core.RatingKey
	// Keep is the row it is about, zero for the title as a whole. By it record finds
	// Version, the further version by the household's name for it, empty for the first.
	Keep        int64
	Version     string
	Event       string
	At, FirstAt time.Time // of the latest and the first of Times equal searches
	Times       int
	Result      string
	Attempt     string // one add's events share it, with the search that chose it
	Name        string
	NameHidden  bool
	Size        int64
	Account     string // the configured provider ID
	Service     string // the provider kind
	Actor       int64  // the person, if one acted
	// List is the list that keeps the title or did (keep_lists), AskedBy who asked
	// for it, ApprovedBy who approved that or switched the list on.
	List, AskedBy, ApprovedBy int64
	Detail                    HistoryDetail

	// Only read: when an add ended (HistoryAttempts), and what a later
	// version says in the detail, as far as it is codes.
	EndAt time.Time
	Later map[string]string

	open bool // read: the attempt's add is still open
}

// HistorySearch is what a step says of a search that answered.
type HistorySearch struct {
	Found int
	Name  string // the chosen release; empty for none
	Size  int64
	Why   string
	// Coverage is what the search could not ask, as a job records it. Missing: a source
	// did not answer.
	Coverage string
	Missing  bool
	// Ended is why an upgrade got none of those it found; its job does not say it
	// (Job.EndUpgrade).
	Ended string
}

var (
	historyWord    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	historyAttempt = regexp.MustCompile(`^[0-9a-f]{32}$`)
	historyField   = regexp.MustCompile(`^[a-z][A-Za-z0-9]{0,30}$`)
	historyEpisode = regexp.MustCompile(`^[a-z]{1,16}:[0-9]{1,19}$`)
	historyAccount = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)
)

// word is s if it is one of our own codes, else "other": free text never
// reaches a column.
func word(s string) string {
	if s == "" || historyWord.MatchString(s) {
		return s
	}
	return "other"
}

// clean leaves in e only what may be stored and shown: codes, the name as
// people see it, an account's configured ID. It is applied when an event is
// written and again when it is read: a row can come from another version or
// a backup.
func (e HistoryEvent) clean() HistoryEvent {
	e.Event, e.Result, e.Service = word(e.Event), word(e.Result), word(e.Service)
	e.Detail.Why, e.Detail.Reason = word(e.Detail.Why), word(e.Detail.Reason)
	for _, id := range []*string{&e.Detail.Was, &e.Detail.Now} {
		if !historyEpisode.MatchString(*id) {
			*id = ""
		}
	}
	if hidden := false; e.Name != "" {
		e.Name, hidden = ShownName(e.Name)
		e.NameHidden = e.NameHidden || hidden
	}
	if e.NameHidden {
		e.Name = ""
	}
	if !historyAttempt.MatchString(e.Attempt) {
		e.Attempt = ""
	}
	if !historyAccount.MatchString(e.Account) || SafeName(e.Account) != e.Account {
		e.Account = ""
	}
	if !VersionID(e.Version) {
		e.Version = ""
	}
	if e.Detail.Coverage != "" {
		kinds := strings.Split(e.Detail.Coverage, ",")
		for i, k := range kinds {
			kinds[i] = word(k)
		}
		slices.Sort(kinds)
		e.Detail.Coverage = strings.Join(slices.Compact(kinds), ",")
	}
	return e
}

// record is the one way an event is written: in the transaction of the
// change it tells of, at that change's time, after its other writes. It
// inserts, or counts on the newest search row of a title its caller has
// locked, so it waits for no other writer. Until the table exists it records
// nothing.
func (s *Store) record(ctx context.Context, at time.Time, events ...HistoryEvent) error {
	if len(events) == 0 {
		return nil
	}
	if _, ok := s.db.(*sql.Tx); !ok {
		return errors.New("keep: an event is recorded with its change")
	}
	if ok, err := s.applied(ctx, "keep", 26); err != nil || !ok {
		return err
	}
	why, err := s.applied(ctx, "keep", listStep)
	if err != nil {
		return err
	}
	columns := `title_key,event,at,first_at,result,attempt,name,name_hidden,size,account,service,actor,detail,version`
	if why {
		columns += `,list_id,asked_by,approved_by`
	}
	var kinds map[string]string
	if m := s.listMarks(); m != nil {
		kinds = m.accounts.Kinds // read before the transaction
		for _, e := range events {
			if e.Event == EventTied || e.Event == EventAddEnded {
				m.tied[e.Keep] = true
			}
		}
	}
	for part := range slices.Chunk(events, historyChunk) {
		var rows []string
		var args []any
		for _, e := range part {
			e.Service = cmp.Or(e.Service, kinds[e.Account])
			e = e.clean()
			if e.Event == EventSearched {
				if done, err := s.repeatSearch(ctx, at, e); err != nil {
					return err
				} else if done {
					continue
				}
			}
			detail, err := json.Marshal(e.Detail)
			if err != nil {
				return err
			}
			version, of := e.versionSQL()
			args = append(append(args, int64(e.Title), e.Event, ms(at), ms(at), e.Result, e.Attempt, e.Name, store.BoolInt(e.NameHidden),
				e.Size, e.Account, e.Service, e.Actor, string(detail)), of...)
			row := marks(13) + `,` + version
			if why {
				args, row = append(args, e.List, e.AskedBy, e.ApprovedBy), row+`,?,?,?`
			}
			rows = append(rows, `(`+row+`)`)
		}
		if len(args) == 0 {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO keep_history(`+columns+`) VALUES `+strings.Join(rows, `,`), args...); err != nil {
			return err
		}
	}
	return nil
}

// versionSQL is the version e is of (HistoryEvent.Version), as the row says that it is
// about; once that is gone, as the first event of the same attempt does.
func (e HistoryEvent) versionSQL() (string, []any) {
	if e.Keep == 0 {
		return `?`, []any{e.Version}
	}
	const row = `(SELECT CASE WHEN version_of IS NULL THEN '' ELSE slot END FROM keep_titles WHERE id=?)`
	if e.Attempt == "" {
		return `COALESCE(` + row + `,'')`, []any{e.Keep}
	}
	return `COALESCE(` + row + `,(SELECT version FROM keep_history WHERE title_key=? AND attempt=? ORDER BY id LIMIT 1),'')`, []any{e.Keep, int64(e.Title), e.Attempt}
}

// repeatSearch counts e on the newest event of the title's version when that is the same
// search: the same end and the same choice, for the same reason and with the
// same coverage. So a title that waits for weeks has one row, not one a day.
// Two hidden names can be two releases. The caller holds the title's lock.
func (s *Store) repeatSearch(ctx context.Context, at time.Time, e HistoryEvent) (bool, error) {
	if e.NameHidden || e.Attempt != "" {
		return false, nil
	}
	var id, size int64
	var kind, result, name, detail string
	var hidden int
	version, of := e.versionSQL()
	err := s.db.QueryRowContext(ctx, `SELECT id,event,result,name,name_hidden,size,detail FROM keep_history WHERE title_key=? AND version=`+version+` ORDER BY id DESC LIMIT 1`, append([]any{int64(e.Title)}, of...)...).
		Scan(&id, &kind, &result, &name, &hidden, &size, &detail)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var d HistoryDetail
	if kind != e.Event || result != e.Result || name != e.Name || hidden != 0 || size != e.Size ||
		json.Unmarshal([]byte(detail), &d) != nil || d.Why != e.Detail.Why || d.Coverage != e.Detail.Coverage || d.Missing != e.Detail.Missing {
		return false, nil
	}
	now, err := json.Marshal(e.Detail)
	if err != nil {
		return false, err
	}
	n, err := changedRows(s.db.ExecContext(ctx, `UPDATE keep_history SET at=?,times=times+1,detail=? WHERE id=?`, ms(at), string(now), id))
	return n > 0, err
}

// unsent forgets an add that never left this server: its search, if this
// pass ran one, chose a release that was not sent.
func (s *Store) unsent(ctx context.Context, d Dispatch) error {
	if ok, err := s.applied(ctx, "keep", 26); err != nil || !ok {
		return err
	}
	e := HistoryEvent{Title: d.TitleKey, Keep: d.KeepID, Event: EventSearched, Result: "not-sent"}
	var at int64
	var hidden int
	var detail string
	err := s.db.QueryRowContext(ctx, `SELECT at,name,name_hidden,size,detail FROM keep_history WHERE title_key=? AND attempt=? AND event=?`, int64(d.TitleKey), d.ID, EventSearched).
		Scan(&at, &e.Name, &hidden, &e.Size, &detail)
	searched := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM keep_history WHERE title_key=? AND attempt=?`, int64(d.TitleKey), d.ID); err != nil || !searched {
		return err
	}
	if err := json.Unmarshal([]byte(detail), &e.Detail); err != nil {
		return err
	}
	e.NameHidden = hidden != 0
	return s.record(ctx, fromMS(at), e)
}

// actor is the person behind a reason, 0 for none.
func (r Reason) actor() int64 {
	if r.Reason != ReasonOwner {
		return 0
	}
	return r.id()
}

// id is the source as a number, 0 if it is none.
func (r Reason) id() int64 {
	id, err := strconv.ParseInt(r.Source, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// tellReason adds to an event who or what reason r is.
func (s *Store) tellReason(ctx context.Context, e *HistoryEvent, r Reason) error {
	e.Actor = cmp.Or(r.actor(), s.by)
	switch r.Reason {
	case ReasonRequest:
		e.AskedBy, e.ApprovedBy = r.id(), s.approves
	case ReasonList, ReasonLeft:
		e.List = r.id()
		if ok, err := s.applied(ctx, "keep", listStep); err != nil || !ok {
			return err
		}
		err := s.db.QueryRowContext(ctx, `SELECT by_id FROM keep_lists WHERE id=?`, e.List).Scan(&e.ApprovedBy)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

// moveHistory gives the events of titles that move their new keys. It sets all
// of them aside first, as apply does the titles.
func (s *Store) moveHistory(ctx context.Context, moved []step) error {
	if ok, err := s.applied(ctx, "keep", 26); err != nil || !ok {
		return err
	}
	left := make([]core.RatingKey, len(moved))
	for i, m := range moved {
		left[i] = m.key
	}
	if err := inChunks(left, func(in string, args []any) error {
		_, err := s.db.ExecContext(ctx, asideHistorySQL+in, args...)
		return err
	}); err != nil {
		return err
	}
	for part := range slices.Chunk(moved, moveChunk) {
		query, args := historySQL(part)
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			return err
		}
	}
	return nil
}

const asideHistorySQL = `UPDATE keep_history SET title_key=-title_key WHERE title_key`

func historySQL(steps []step) (string, []any) {
	list, args := valuesOf(steps, `BIGINT BIGINT`, func(m step) []any { return []any{-int64(m.key), int64(m.to)} })
	return `UPDATE keep_history SET title_key=v.column2 FROM ` + list + ` WHERE keep_history.title_key=v.column1`, args
}

// recordKept tells of reason r keeping k.
func (s *Store) recordKept(ctx context.Context, k Keep, r Reason) error {
	e := HistoryEvent{Title: k.TitleKey, Event: EventKept, Detail: HistoryDetail{Reason: r.Reason}}
	if err := s.tellReason(ctx, &e, r); err != nil {
		return err
	}
	return s.recordNow(ctx, e)
}

// recordStopped tells of reason r leaving keeps, before their rows go; last
// says that it was the last of each. Another keep can still have a title, which its
// further versions are not. Two
// keeps of one title among these would each count as the other's: a page is
// of one show in one slot, which has no title twice.
func (s *Store) recordStopped(ctx context.Context, ids []int64, r Reason, last bool) error {
	if ok, err := s.applied(ctx, "keep", 26); err != nil || !ok {
		return err
	}
	stopped := HistoryEvent{Event: EventStopped}
	if err := s.tellReason(ctx, &stopped, r); err != nil {
		return err
	}
	var events []HistoryEvent
	if err := s.each(ctx, `SELECT title_key,EXISTS(SELECT 1 FROM keep_titles o WHERE o.title_key=k.title_key AND COALESCE(o.version_of,o.id)<>k.id)
 OR EXISTS(SELECT 1 FROM keep_bindings b WHERE b.title_key=k.title_key AND b.keep_id<>k.id AND `+titleSQL("b.keep_id")+`<>k.id) FROM keep_titles k WHERE k.id IN (`+marks(len(ids))+`) ORDER BY k.id`, func(rows *sql.Rows) error {
		e := stopped
		var others bool
		err := rows.Scan(&e.Title, &others)
		if !last || others {
			e.Result = "still-kept"
		}
		events = append(events, e)
		return err
	}, anys(ids)...); err != nil {
		return err
	}
	return s.recordNow(ctx, events...)
}

// recordNow is record at the database's time, for a change that read none.
func (s *Store) recordNow(ctx context.Context, events ...HistoryEvent) error {
	if ok, err := s.applied(ctx, "keep", 26); err != nil || !ok {
		return err
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	return s.record(ctx, at, events...)
}

// recordStarted writes the search that chose dispatch d, if this pass ran one,
// and its start.
func (s *Store) recordStarted(ctx context.Context, d Dispatch, at time.Time) error {
	var events []HistoryEvent
	if d.Search != nil {
		e := d.Search.event(d.TitleKey, d.KeepID, "adding")
		e.Attempt = d.ID
		events = append(events, e)
	}
	e := d.event(EventAddStarted)
	if d.Search != nil {
		e.Detail.Why = d.Search.Why
	}
	return s.record(ctx, at, append(events, e)...)
}

func (d Dispatch) event(kind string) HistoryEvent {
	return HistoryEvent{Title: d.TitleKey, Keep: d.KeepID, Event: kind, Attempt: d.ID, Name: d.ReleaseName, Size: d.ReleaseSize, Account: d.ProviderID, Service: d.ProviderKind}
}

func (h HistorySearch) event(title core.RatingKey, keep int64, result string) HistoryEvent {
	return HistoryEvent{Title: title, Keep: keep, Event: EventSearched, Result: result, Name: h.Name, Size: h.Size,
		Detail: HistoryDetail{Found: h.Found, Why: h.Why, Coverage: h.Coverage, Missing: h.Missing}}
}

// recordEnded tells how dispatch d ended: outcome is what the job's attempt
// list says of the send (attemptOutcome), bound whether the title has the
// item. An add nobody waited for any more leaves its item on the account.
func (s *Store) recordEnded(ctx context.Context, d Dispatch, outcome string, bound bool, at time.Time) error {
	e := d.event(EventAddEnded)
	e.Result = outcome
	switch {
	case outcome == unconfirmedMiss:
		e.Result = "not-arrived"
	case outcome == "sent" || outcome == AttemptNoFile || outcome == "arrived" && !bound:
		e.Result = "left-on-account"
	}
	return s.record(ctx, at, e)
}

// RecordStep writes, in the transaction that stores a step's result, the
// search the step ran and a release it ruled out without an add: refused
// before, or a pick that is gone or whose file is the wrong one (a search goes
// on from such a file, and names the release it chose). j is the job as claimed,
// next as it will be stored.
func (s *Store) RecordStep(ctx context.Context, j, next Job, search *HistorySearch, at time.Time) error {
	var events []HistoryEvent
	pick, picked := ParsePick(j.ResumeRelease)
	_, repairs := j.Repairs()
	named := picked && (j.Reason == ReasonPicked || j.Kind == JobSeason && len(j.NZBs()) == 0 || repairs) // the job has one release
	picked = picked && j.Reason == ReasonPicked
	if search != nil {
		result := string(next.Outcome)
		switch {
		case next.Status == JobDone:
			result = "matched"
		case next.Outcome == JobWaiting && historyWord.MatchString(next.Reason) && next.Reason != ReasonPicked:
			result = next.Reason
		case j.Kind == JobUpgrade && search.Found == 0:
			result = NoneBetter
		case j.Kind == JobUpgrade && search.Ended != "":
			result = search.Ended
		}
		events = append(events, search.event(j.TitleKey, j.KeepID, result))
	}
	added, _ := attemptsAfter(j.Attempts, next.Attempts, at)
	for _, a := range added {
		if a.Outcome != "refused" && a.Outcome != attemptGone && !a.nzb() && (a.Outcome != WrongFile || !picked) {
			continue
		}
		e := HistoryEvent{Title: j.TitleKey, Keep: j.KeepID, Event: EventAddEnded, Result: a.Outcome}
		if a.nzb() {
			e.Service = UsenetProtocol
		}
		switch {
		case named:
			e.Name, e.Size = pick.Name, pick.Size
		case search != nil:
			e.Name, e.Size = search.Name, search.Size
		default:
			from, _ := j.Tries()
			if len(from) == 0 {
				from, _ = j.Answer()
			}
			for _, p := range from {
				if a.about(p.Release, p.Content) {
					e.Name, e.Size = p.Name, p.Size
					break
				}
			}
		}
		events = append(events, e)
	}
	return s.record(ctx, at, events...)
}

// titleVersion is a title in one of its versions (HistoryEvent.Version): each has its own
// copy, and is told of by itself.
type titleVersion struct {
	title   core.RatingKey
	version string
}

func (a titleVersion) compare(b titleVersion) int {
	return cmp.Or(cmp.Compare(a.title, b.title), cmp.Compare(a.version, b.version))
}

// titleCopy is whether a title has a copy, by the list's rule (routesHeld):
// a route that is present or cached, on an account in use now, with the
// title's file. failed is whether one is marked failed there, lost whether
// one is or was ever gone, and tied whether this transaction tells how one came.
type titleCopy struct{ has, failed, lost, tied bool }

// counts is whether a copy at r counts for a title: on an account in use now. A kept NZB
// is not lost because the Usenet providers are others now.
func (r Route) counts(now map[string]string) bool {
	if r.ProviderID == UsenetProvider {
		return now[UsenetProvider] != ""
	}
	return r.onAccount(now)
}

// copyNote is a title before a write to its routes, and the event to tell of
// it: the hold's name and size, and the account written.
type copyNote struct {
	titleCopy
	event HistoryEvent
}

// noteCopies notes, before a write to routes of holds (each with the
// provider written), whether the titles bound to them have a copy;
// tellCopies compares at the end of the transaction. PutRoute, a reading and
// the confirmation of a loss call it, and nothing else that changes a copy:
// a changed account or binding is not a loss.
//
// The rows are read under these locks:
//   - the hold, taken here in ID order, by any two of the three on one hold;
//   - keep_account_reads (lockReadings), by a confirmation and a scheduled
//     reading or another confirmation, whatever their holds.
//
// PutRoute beside either of them on another hold of the title is not
// serialized: a change between can go untold.
func (s *Store) noteCopies(ctx context.Context, holds map[int64]string) error {
	m := s.listMarks()
	if m == nil || !m.on || len(holds) == 0 {
		return nil // which accounts count is not known
	}
	if ok, err := s.applied(ctx, "keep", 26); err != nil || !ok {
		return err
	}
	if m.current == nil {
		var err error
		if m.current, err = s.accountsNow(ctx, Evidence{Configured: m.accounts.Configured}, ""); err != nil {
			return err
		}
		m.copies = map[titleVersion]copyNote{}
	}
	lock := store.ForUpdate(store.DialectOf(s.pool))
	for part := range slices.Chunk(slices.Sorted(maps.Keys(holds)), historyChunk) {
		in, args := ` IN (`+marks(len(part))+`)`, anys(part)
		events := map[int64]HistoryEvent{}
		err := s.each(ctx, `SELECT id,name,size FROM keep_holds WHERE id`+in+` ORDER BY id`+lock, func(rows *sql.Rows) error {
			var id int64
			var e HistoryEvent
			err := rows.Scan(&id, &e.Name, &e.Size)
			e.Account = holds[id]
			events[id] = e
			return err
		}, args...)
		if err != nil {
			return err
		}
		noted := map[titleVersion]HistoryEvent{}
		err = s.each(ctx, `SELECT b.title_key,`+versionOfSQL+`,b.hold_id FROM keep_bindings b WHERE b.hold_id`+in, func(rows *sql.Rows) error {
			var t titleVersion
			var id int64
			err := rows.Scan(&t.title, &t.version, &id)
			if _, done := m.copies[t]; !done {
				e := events[id]
				e.Title, e.Version = t.title, t.version
				noted[t] = e
			}
			return err
		}, args...)
		if err != nil {
			return err
		}
		before, err := s.titleCopies(ctx, slices.Collect(maps.Keys(noted)), m)
		if err != nil {
			return err
		}
		for title, e := range noted {
			m.copies[title] = copyNote{before[title], e}
		}
	}
	return nil
}

// versionOfSQL is the version of a binding b (HistoryEvent.Version).
const versionOfSQL = `(SELECT CASE WHEN k.version_of IS NULL THEN '' ELSE k.slot END FROM keep_titles k WHERE k.id=b.keep_id)`

// titleCopies reads the copies of titles, with those of all their versions, on the
// accounts in use now.
func (s *Store) titleCopies(ctx context.Context, of []titleVersion, m *listMarks) (map[titleVersion]titleCopy, error) {
	type bound struct {
		titleVersion
		path string
		tied bool
	}
	keys := make([]core.RatingKey, len(of))
	for i, t := range of {
		keys[i] = t.title
	}
	slices.Sort(keys)
	out := map[titleVersion]titleCopy{}
	for part := range slices.Chunk(slices.Compact(keys), historyChunk) {
		args := make([]any, len(part))
		for i, title := range part {
			args[i] = int64(title)
		}
		of := ` FROM keep_bindings b WHERE b.title_key IN (` + marks(len(part)) + `)`
		files := map[int64][]bound{}
		err := s.each(ctx, `SELECT b.keep_id,b.title_key,`+versionOfSQL+`,b.hold_id,b.file_path`+of+` AND b.hold_id IS NOT NULL`, func(rows *sql.Rows) error {
			var b bound
			var keep, id int64
			err := rows.Scan(&keep, &b.title, &b.version, &id, &b.path)
			b.tied = m.tied[keep]
			files[id] = append(files[id], b)
			return err
		}, args...)
		if err != nil {
			return nil, err
		}
		err = s.each(ctx, `SELECT hold_id,provider_id,account_fp,selection,status,gone_at FROM keep_routes WHERE hold_id IN (SELECT b.hold_id`+of+`)`, func(rows *sql.Rows) error {
			var r Route
			var selection string
			var gone sql.NullInt64
			if err := rows.Scan(&r.HoldID, &r.ProviderID, &r.AccountFP, &selection, &r.Status, &gone); err != nil {
				return err
			}
			if !r.counts(m.current) {
				return nil
			}
			if err := json.Unmarshal([]byte(selection), &r.Selection); err != nil {
				return err
			}
			for _, b := range files[r.HoldID] {
				covers, c := r.Selection.Covers(b.path), out[b.titleVersion]
				c.has = c.has || routesHeld([]FileRoute{{Status: r.Status, Covers: covers}}) == heldPresent
				c.failed = c.failed || covers && r.Status == RouteFailed
				c.lost = c.lost || c.failed || covers && (gone.Valid || r.Status == RouteGone)
				c.tied = c.tied || b.tied
				out[b.titleVersion] = c
			}
			return nil
		}, args...)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// tellCopies writes lost for the noted titles that had a copy and have none,
// and found-again for those that had lost theirs and have one, unless an add
// or a tie of this transaction says how it came.
func (s *Store) tellCopies(ctx context.Context, m *listMarks) error {
	if len(m.copies) == 0 {
		return nil
	}
	titles := slices.SortedFunc(maps.Keys(m.copies), titleVersion.compare)
	now, err := s.titleCopies(ctx, titles, m)
	if err != nil {
		return err
	}
	var events []HistoryEvent
	for _, title := range titles {
		n := m.copies[title]
		switch has := now[title].has; {
		case n.has && !has:
			n.event.Event = EventLost
			if now[title].failed {
				n.event.Result = "failed"
			}
		case !n.has && n.lost && has && !now[title].tied:
			n.event.Event = EventFoundAgain
		default:
			continue
		}
		events = append(events, n.event)
	}
	if len(events) == 0 {
		return nil
	}
	at, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	return s.record(ctx, at, events...)
}

// lockReading makes sure of a scheduled reading's own row and locks all rows of
// its account, before the reading looks at anything the owner's confirmation
// writes. A provider entry can be new, and its row with it: a confirmation
// under way has the others.
func (s *Store) lockReading(ctx context.Context, a ReadStart) error {
	now, err := s.DatabaseTime(ctx)
	if err != nil {
		return err
	}
	if _, err = s.db.ExecContext(ctx, `INSERT INTO keep_account_reads(provider_id,account_fp,updated_at) VALUES(?,?,?) ON CONFLICT DO NOTHING`, a.provider, a.fp, ms(now)); err != nil || store.DialectOf(s.pool) != store.Postgres {
		return err
	}
	_, err = s.db.ExecContext(ctx, `SELECT 1 FROM keep_account_reads WHERE account_fp=? ORDER BY provider_id FOR UPDATE`, a.fp)
	return err
}

// pruneSQL removes, among the titles in a range, the history of a title that
// nothing keeps now and that had no event since a time, and what a title has
// beyond its newest events. Both rules are asked here, of the keeps and the
// events as they are when it runs: nothing else stores or prepares an end.
// The range is not repeated outside: PostgreSQL would then, where it expects
// one row, run the inner query for each row of the range.
const pruneSQL = `DELETE FROM keep_history WHERE id IN (SELECT h.id FROM (
 SELECT id,title_key,ROW_NUMBER() OVER (PARTITION BY title_key ORDER BY id DESC) AS n,MAX(at) OVER (PARTITION BY title_key) AS newest
 FROM keep_history WHERE title_key>? AND title_key<=?) AS h
 WHERE h.n>? OR h.newest<=? AND NOT EXISTS(SELECT 1 FROM keep_titles t WHERE t.title_key=h.title_key)
 AND NOT EXISTS(SELECT 1 FROM keep_bindings b WHERE b.title_key=h.title_key) LIMIT ?)`

// pruneEndSQL is the title a step of the walk ends with.
const pruneEndSQL = `SELECT title_key FROM keep_history WHERE title_key>? ORDER BY title_key LIMIT 1 OFFSET ?`

// A candidate review can take maxCandidateBytes and nobody reads it again
// once its releases are out of date. The walk removes the old ones too, among
// the titles of a step and at most reviewPrune of them; the title is then one
// that was never reviewed.
const (
	reviewAfter = 14 * 24 * time.Hour
	reviewPrune = 100

	pruneReviewsSQL = `DELETE FROM keep_candidates WHERE (keep_id,title_key) IN (SELECT keep_id,title_key FROM keep_candidates
 WHERE title_key>? AND title_key<=? AND checked_at<=? LIMIT ?)`
)

// PruneHistory is one step of the walk over the history, in title order, for
// titles after a key; -1 starts it. It returns the key to go on after, and
// more false at the end, where the losses that count no more, the seasons nobody keeps
// and the records of repairs go as well (pruneLosses, pruneSeasons, pruneSeasonTurns,
// pruneRepairs), and the old answers to requests (pruneRequests). A step commits only under the leader's epoch.
func (s *Store) PruneHistory(ctx context.Context, after core.RatingKey) (next core.RatingKey, more bool, err error) {
	if ok, err := s.applied(ctx, "keep", 22, 26); err != nil || !ok {
		return after, false, err
	}
	end := int64(math.MaxInt64)
	switch err := s.db.QueryRowContext(ctx, pruneEndSQL, int64(after), historyPrune-1).Scan(&end); {
	case err == nil:
		more = true
	case !errors.Is(err, sql.ErrNoRows):
		return after, false, err
	}
	var reviews, losses int64
	n, err := s.fenced(ctx, func(st *Store) (int64, error) {
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return 0, err
		}
		if !more { // before anything a title has (locks.go)
			if err := st.pruneRequests(ctx, now); err != nil {
				return 0, err
			}
		}
		if reviews, err = changedRows(st.db.ExecContext(ctx, pruneReviewsSQL, int64(after), end, ms(now.Add(-reviewAfter)), reviewPrune)); err != nil {
			return 0, err
		}
		if !more { // the walk's end
			if losses, err = st.pruneLosses(ctx, now); err != nil {
				return 0, err
			}
			if err := errors.Join(st.pruneSeasons(ctx, now), st.pruneSeasonTurns(ctx, now)); err != nil {
				return 0, err
			}
		}
		n, err := changedRows(st.db.ExecContext(ctx, pruneSQL, int64(after), end, historyRows, ms(now.Add(-historyAfter)), historyPrune))
		if err != nil || more {
			return n, err
		}
		return n, st.pruneRepairs(ctx, now)
	})
	if err != nil {
		return after, false, err
	}
	if n == historyPrune || reviews == reviewPrune || losses == historyPrune { // there can be more
		return after, true, nil
	}
	return core.RatingKey(end), more, nil
}

// TitleHistory is a title's events, newest first, for those who manage
// sources. Who acted is for the owner alone, and the list that kept it for whoever may
// see that.
func (s Service) TitleHistory(ctx context.Context, p Principal, key core.RatingKey) ([]HistoryEvent, error) {
	if !p.allows("sources.manage") {
		return nil, ErrForbidden
	}
	if key == 0 {
		return nil, nil // the accounts' events belong to no title
	}
	events, err := s.Store.readTitleEvents(ctx, key, p.Owner)
	hidden := map[int64]bool{0: false}
	for i := range events {
		id := events[i].List
		if _, asked := hidden[id]; !asked {
			_, err := s.seen(ctx, p, id)
			hidden[id] = err != nil
		}
		if hidden[id] {
			events[i].List = 0
		}
	}
	return events, err
}

func (s *Store) readTitleEvents(ctx context.Context, key core.RatingKey, owner bool) ([]HistoryEvent, error) {
	if ok, err := s.applied(ctx, "keep", 26); err != nil || !ok {
		return nil, err
	}
	why := `0,0,0`
	if ok, err := s.applied(ctx, "keep", listStep); err != nil {
		return nil, err
	} else if ok {
		why = `list_id,asked_by,approved_by`
	}
	var out []HistoryEvent
	err := s.each(ctx, `SELECT title_key,event,at,first_at,times,result,attempt,name,name_hidden,size,account,service,actor,detail,version,`+why+`,
 EXISTS(SELECT 1 FROM keep_dispatches d WHERE d.dispatch_id=keep_history.attempt)
 FROM keep_history WHERE title_key=? ORDER BY id DESC`+limit(historyRows), func(rows *sql.Rows) error {
		var e HistoryEvent
		var title, at, first int64
		var hidden int
		var detail string
		if err := rows.Scan(&title, &e.Event, &at, &first, &e.Times, &e.Result, &e.Attempt, &e.Name, &hidden, &e.Size, &e.Account, &e.Service, &e.Actor, &detail, &e.Version, &e.List, &e.AskedBy, &e.ApprovedBy, &e.open); err != nil {
			return err
		}
		// A detail this version cannot read leaves the event without one.
		if json.Unmarshal([]byte(detail), &e.Detail) != nil {
			e.Detail = HistoryDetail{}
		}
		e.Later = laterDetail(detail)
		e.Title, e.At, e.FirstAt = core.RatingKey(title), fromMS(at), fromMS(first)
		e.NameHidden = hidden != 0
		if e = e.clean(); e.NameHidden {
			e.Name = HiddenName
		}
		if !owner {
			e.Actor, e.AskedBy, e.ApprovedBy = 0, 0, 0
		}
		out = append(out, e)
		return nil
	}, int64(key))
	if err != nil {
		return nil, fmt.Errorf("keep: read history: %w", err)
	}
	return out, nil
}

// laterDetail are the fields of a detail this version does not know, where
// both name and value look like codes.
func laterDetail(detail string) map[string]string {
	var all map[string]any
	if json.Unmarshal([]byte(detail), &all) != nil {
		return nil
	}
	out := map[string]string{}
	for name, v := range all {
		code, ok := v.(string)
		if ok && code != "" && word(code) == code && historyField.MatchString(name) && !slices.Contains([]string{"found", "why", "coverage", "reason"}, name) {
			out[name] = code
		}
	}
	return out
}

// HistoryAttempts are the adds in a title's events, newest first: one for
// each attempt, at its start, with how it ended, and each release ruled out
// without an add. An add without an end is "pending" while it is open, else
// "unknown": a server of an older version settled it.
func HistoryAttempts(events []HistoryEvent) []HistoryEvent {
	var out []HistoryEvent
	at := map[string]int{}
	for _, e := range events {
		if e.Event != EventAddStarted && e.Event != EventAddEnded {
			continue
		}
		if i, ok := at[e.Attempt]; ok && e.Attempt != "" {
			if e.Event == EventAddStarted {
				out[i].At = e.At
			}
			continue
		}
		if e.Event == EventAddStarted {
			e.Result = "unknown"
			if e.open {
				e.Result = "pending"
			}
		}
		if e.Event == EventAddEnded && e.Attempt != "" {
			e.EndAt = e.At
		}
		at[e.Attempt] = len(out)
		out = append(out, e)
	}
	return out
}
