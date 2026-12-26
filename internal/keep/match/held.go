package match

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// lookContext and lookRequests bound the requests of fromHeld. The search after
// it has its own time and requests.
var lookContext = func(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 10*time.Second)
}

const lookRequests = 4

// fromHeld matches an episode without a copy, or that has lost it, to a torrent that another kept
// episode of its show holds, before anything is searched for it: the best of
// them by its own profile, pin and blocks. A better release may exist
// elsewhere; nothing looks for it here. No account is listed. Whatever is not
// sure, or takes too long, is left to the search: false says nothing about the
// title, and nothing of it is remembered.
//
// That is what episodes in the version of the job hold. With others it is what other
// versions alone have (keep.OthersHave), which is no more than an offer.
func (p *pass) fromHeld(ctx context.Context, j keep.Job, t *core.Title, as core.KeepAsker, others bool, now time.Time) (decision, bool) {
	show := t.EpisodeShowKey()
	if p.RankHeld == nil || p.Episodes == nil || show == 0 {
		return decision{}, false
	}
	if open, err := p.Store.HasNoCopy(ctx, j.KeepID, j.TitleKey); err != nil || !open {
		return decision{}, false
	}
	held, err := p.heldBy(ctx, show)
	if err != nil || len(held) == 0 {
		return decision{}, false
	}
	if p.several {
		of, err := p.Store.OthersHave(ctx, p.slot, hashes(held))
		if held = slices.DeleteFunc(held, func(r core.Release) bool { return of[r.TorrentInfoHash()] != others }); err != nil || len(held) == 0 {
			return decision{}, false
		}
	}
	// The first load reads no account, and the whole pass goes on with it. One
	// that is to be read again is left to the search.
	if !p.loaded && p.load(ctx, now) != nil {
		return decision{}, false
	}
	return p.bestHeld(ctx, t, as, held, nil, now)
}

// bestHeld is the best of these torrents that has a copy of t, for that version: by its profile, pin and
// blocks. its are the files that other versions of t are bound to.
func (p *pass) bestHeld(ctx context.Context, t *core.Title, as core.KeepAsker, held []core.Release, its []keep.HeldFile, now time.Time) (decision, bool) {
	if len(held) == 0 {
		return decision{}, false
	}
	ctx, stop := lookContext(debrid.WithKeepRequests(ctx, lookRequests))
	defer stop()
	rows, err := p.RankHeld(ctx, t, as, held)
	if err != nil {
		return decision{}, false
	}
	for _, r := range rows {
		if p.refuses(t, r) || p.mayHave(t.Key, as, r) != "" {
			continue
		}
		if d, ok, err := p.heldCopy(ctx, t, r, its, now); ok || err != nil {
			return d, ok
		}
	}
	return decision{}, false
}

// heldBy reads the torrents that the show's kept episodes hold and that can
// hold more than one.
func (p *pass) heldBy(ctx context.Context, show core.RatingKey) ([]core.Release, error) {
	episodes, err := p.Episodes(ctx, show)
	if err != nil {
		return nil, err
	}
	holds, err := p.Store.HeldTorrents(ctx, episodes)
	if err != nil {
		return nil, err
	}
	if len(holds) == 0 {
		return nil, nil
	}
	otherwise, err := p.numberedOtherwise(ctx, episodes)
	if err != nil {
		return nil, err
	}
	var out []core.Release
	for _, h := range holds {
		if !keep.SeveralEpisodes(h.Name) || otherwise[h.VaultKey] {
			continue
		}
		r, err := p.recorded(ctx, h)
		if errors.Is(err, vault.ErrNotFound) || errors.Is(err, vault.ErrDead) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// recorded is the release that the record of the held torrent h describes.
func (p *pass) recorded(ctx context.Context, h keep.Hold) (core.Release, error) {
	e, err := p.Vault.Entry(ctx, vault.Key(h.VaultKey))
	if err == nil && e.Health == vault.HealthDead {
		err = vault.ErrDead
	}
	if err != nil {
		return core.Release{}, err
	}
	r := vault.ReleaseFor(e)
	r.Private = e.Private
	return r, nil
}

// numberedOtherwise are the records of which a kept episode has a file under
// another number than it has now: the show was renumbered since, so the name of
// no other file in them says which episode that is.
func (p *pass) numberedOtherwise(ctx context.Context, episodes []core.RatingKey) (map[string]bool, error) {
	out := map[string]bool{}
	if p.Stories == nil {
		return out, nil
	}
	chosen, err := p.Store.ChosenFor(ctx, episodes)
	if err != nil {
		return nil, err
	}
	var kept []core.RatingKey
	for _, titles := range chosen {
		kept = slices.AppendSeq(kept, maps.Keys(titles))
	}
	if len(kept) == 0 {
		return out, nil
	}
	now, err := p.Stories(ctx, kept)
	if err != nil {
		return nil, err
	}
	for record, titles := range chosen {
		for title, story := range titles {
			if at := now[title].Story; story.Other(at) || !story.SameNumber(at) {
				out[record] = true
			}
		}
	}
	return out, nil
}

// heldCopy is t's copy in the torrent r: the very file that another version of t is bound to,
// whose it is was judged then, and any other by its name and folder. The error says that an
// item could not be read and no other one serves, so nobody can tell whether r does.
func (p *pass) heldCopy(ctx context.Context, t *core.Title, r core.Release, its []keep.HeldFile, now time.Time) (decision, bool, error) {
	var d decision
	var files []debrid.KeepFile
	_, unread := p.heldItems(ctx, r, func(it heldItem) func() bool {
		var found decision
		if !found.addHeld(t, r, it, its, now, p.marked) {
			return nil
		}
		return func() bool {
			d, files = found, it.files
			return true
		}
	})
	if len(d.routes) == 0 {
		return decision{}, false, unread
	}
	err := p.describe(ctx, &d, r, files, now)
	if errors.Is(err, vault.ErrDead) || errors.Is(err, vault.ErrPayloadMissing) {
		return decision{}, false, nil
	}
	if err != nil {
		return decision{}, false, err
	}
	d.uncached = true
	d.result = runner.Result{Verdict: runner.Matched, Attempts: []keep.Attempt{{ReleaseID: r.ID, Outcome: "matched", Content: r.TorrentInfoHash()}}}
	return d, true, nil
}

// vouched is, alone, the very file of the item's that another version of t is bound to (its, from
// keep.Store.HeldBeside), nil if there is none that t can take. Whose it is was decided when that
// version got it, so nothing is read from its folder or its name. All that is asked of any other
// file for the version, its profile, its blocks and its pin, is asked of this one too.
func vouched(t *core.Title, r core.Release, files []debrid.KeepFile, its []keep.HeldFile) []debrid.KeepFile {
	hash := r.TorrentInfoHash()
	for _, f := range files {
		one := []debrid.KeepFile{f}
		if !slices.ContainsFunc(its, func(b keep.HeldFile) bool {
			return b.ContentKey == hash && b.File != "" && b.File == f.Path && b.FileSize == f.Size
		}) {
			continue
		}
		if _, _, ok := choose(t, r, one, true); ok {
			return one
		}
	}
	return nil
}

// addHeld is addItem for a torrent that nobody searched for: with the file that another version is
// bound to, or else with one whose own name proves the episode.
func (d *decision) addHeld(t *core.Title, r core.Release, it heldItem, its []keep.HeldFile, now time.Time, marked keep.Marked) bool {
	if one := vouched(t, r, it.files, its); one != nil && d.addItem(t, r, it.on, it.id, one, now, marked, true) {
		return true
	}
	return d.addItem(t, r, it.on, it.id, it.files, now, marked, false) && namesEpisode(d.binding.FilePath, r.Name, t.Season, t.Episode)
}

// takeItem adds the item for t to d as addItem does, by the rules that p's job has for a file, or
// says why it may not have the one that it would get (unfit). A pick, a copy that is put back and an
// import have a file of their own to look for.
func (p *pass) takeItem(ctx context.Context, d *decision, t *core.Title, r core.Release, a debrid.KeepInventory, id string, files []debrid.KeepFile, now time.Time) (why string, took bool, err error) {
	judged := false
	if p.several && !p.picked && !p.repairs && !p.imports {
		if p.beside == nil {
			its, err := p.Store.HeldBeside(ctx, t.Key, keep.StoryOf(t), p.slot)
			if err != nil {
				return "", false, err
			}
			p.beside = append([]keep.HeldFile{}, its...)
		}
		if one := vouched(t, r, files, p.beside); one != nil {
			files, judged = one, true
		}
	}
	if why, err = p.unfit(t, r, files, judged); err != nil || why != "" {
		return why, false, err
	}
	return "", d.addItem(t, r, a, id, files, now, p.marked, p.picked || judged || p.sized(files) > 0), nil
}

// heldItem is an item of a torrent Keep holds, with its files as its account
// lists them now.
type heldItem struct {
	on    debrid.KeepInventory
	id    string
	files []debrid.KeepFile
}

// heldItems reads the items of the torrent r that Keep's records name, by their
// ids, one after the other and each once, until enough is taken. try says what it
// would take from an item, nil for nothing. That is taken if no removal of the
// item has begun, and says whether it is enough. partly: an item is there whose
// files nobody can tell yet. The error says that an item could not be read.
func (p *pass) heldItems(ctx context.Context, r core.Release, try func(heldItem) (take func() (enough bool))) (partly bool, _ error) {
	hash := r.TorrentInfoHash()
	ids, err := p.Store.HeldItems(ctx, []string{hash})
	if err != nil {
		return false, err
	}
	var unread error
	look := probes{prefix: sha256.New()}
	look.candidate(r, nil)
	// An item on an account that no provider is known for: it can be the one
	// whose user is not known now.
	unknown := slices.ContainsFunc(p.accounts, func(a debrid.KeepInventory) bool { return a.Fingerprint == "" })
	for fp, held := range ids {
		on := func(a debrid.KeepInventory) bool { return a.Fingerprint == fp }
		partly = partly || unknown && len(held[hash]) > 0 && !slices.ContainsFunc(p.accounts, on)
	}
	for _, a := range p.accounts {
		for _, id := range ids[a.Fingerprint][hash] {
			files, err := p.files(ctx, a, hash, id, &look)
			if look.exhausted {
				return partly, debrid.ErrKeepRequestsSpent
			}
			if errors.Is(err, debrid.ErrGone) || errors.Is(err, debrid.ErrFilesIncomplete) {
				partly = partly || !errors.Is(err, debrid.ErrGone)
				continue
			}
			if err != nil {
				unread = errors.Join(unread, err)
				continue
			}
			take := try(heldItem{a, id, files})
			if take == nil {
				continue
			}
			started, err := p.RemovalStarted(ctx, a.CredentialFP, id, hash)
			if err != nil {
				unread = errors.Join(unread, err)
			} else if !started && take() {
				return partly, unread
			}
		}
	}
	return partly, unread
}

var (
	// S01E03, S01E03-E05 or S01E03E04.
	reEpisodeName = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(S(\d{1,4})E(\d{1,4})(?:-?E(\d{1,4}))?)(?:$|[^\pL\pN])`)
	reSeasonName  = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:S|Seasons?[ ._-]*)\d`)
	reYear        = regexp.MustCompile(`^(?:19|20)\d{2}$`)
	// 12.5 is not episode 12.
	reFraction = regexp.MustCompile(`^[^\pL\pN]+\d(?:$|\D)`)
	// Any other word of a season or an episode.
	reOtherMarker = regexp.MustCompile(`(?i)S\d+E\d|(?:^|[^\pL\pN])(?:(?:S|E|EP|Season|Episode)[ ._-]*\d|\d{1,2}x\d{1,3}(?:$|[^\pL\pN]))`)
	// A full date: 2020.01.07, 07.01.2020, 20200107, 200107, 7 Jan 2020 or
	// Jan 7 2020.
	reFullDate = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:` +
		`(?:19|20)\d{2}[^\pL\pN]+\d{1,2}[^\pL\pN]+\d{1,2}|` +
		`\d{1,2}[^\pL\pN]+\d{1,2}[^\pL\pN]+(?:19|20)\d{2}|` +
		`(?:19|20)?\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])|` +
		`\d{1,2}[^\pL\pN]*` + monthName + `[^\pL\pN]*(?:19|20)\d{2}|` +
		monthName + `[^\pL\pN]*\d{1,2}[^\pL\pN]+(?:19|20)\d{2}` +
		`)(?:$|[^\pL\pN])`)
)

const monthName = `(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)[a-z]*`

// namesEpisode reports whether a file's own name proves the episode, which a
// copy nobody searched for has to do. Only one form does: a single marker with
// the season and the episode, which stands alone, first or last in it. A pack
// can hold another show's files, so the words before the marker, if any, are
// those before the season in the release's name. A count from the start of the
// show, a number without its season and what the folder says prove nothing
// here, nor does a name with a full date, which could be another episode's.
func namesEpisode(file, release string, season, episode int) bool {
	name := path.Base(file)
	m := reEpisodeName.FindStringSubmatchIndex(name)
	if m == nil {
		return false
	}
	number := func(i int) int {
		n, _ := strconv.Atoi(name[m[i]:m[i+1]])
		return n
	}
	first := number(6)
	last := first
	if m[8] >= 0 {
		last = number(8)
	}
	before, after := name[:m[2]], name[m[3]:]
	if reFraction.MatchString(after) || number(4) != season || episode != first && episode != last {
		return false
	}
	if show := showWords(before); show != "" {
		if s := reSeasonName.FindStringIndex(release); s == nil || show != showWords(release[:s[0]]) {
			return false
		}
	}
	return !slices.ContainsFunc([]string{before, after}, func(s string) bool {
		return reOtherMarker.MatchString(s) || reFullDate.MatchString(s)
	})
}

// showWords are the letters and digits of a show's name, without a year that
// ends it.
func showWords(name string) string {
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
	if last := len(words) - 1; last > 0 && reYear.MatchString(words[last]) {
		words = words[:last]
	}
	return strings.Join(words, "")
}
