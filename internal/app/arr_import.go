package app

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

// arrImporter reads a Sonarr or Radarr for the imports of one term of the leader
// (keep.Imports), on one goroutine.
type arrImporter struct {
	app   *App
	links map[string]arrLinkReader // by connection
}

type arrLinkReader struct {
	read func(path string) string
	at   time.Time
}

// arrLinksLife is how long the folders of a connection are taken as they were.
const arrLinksLife = 10 * time.Minute

func (a *App) keptImports(sources func() match.Sources) *runner.Imports {
	return &runner.Imports{Term: func(leader *keep.Store) *keep.Imports {
		with := sources()
		with.Store = leader
		if accounts := with.Inventories; accounts != nil {
			with.Inventories = func(ctx context.Context) []debrid.KeepInventory {
				return append(accounts(ctx), a.debrid.KeepNotSetUp(a.cfg.Read().Debrid)...)
			}
		}
		find := &match.Finder{Sources: with, Known: a.resolver.KnownForKeep, Names: a.debrid.KeepAccountNames}
		from := &arrImporter{app: a}
		return &keep.Imports{Store: leader, Takes: with.Takes(false), Read: from.read, Came: from.came, Find: find.Find, Prepare: find.Prepare,
			Forget: func() { find.Forget(); from.links = nil },
			Resolve: func(ctx context.Context, show bool, ids core.IDs) (core.RatingKey, error) {
				return a.collections.ResolveArrTitle(behind(ctx), show, ids)
			},
			Episodes: a.catalog.StoredEpisodeList, Load: a.loadImported, Profile: a.keepProfile, AddsOn: a.canKeep, Known: a.keptImportsKnown}
	}}
}

// keptImportsKnown reports whether every live server knows imports.
func (a *App) keptImportsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.ImportStep)
}

// loadImported has the catalogue load these seasons of a show, behind what people ask.
func (a *App) loadImported(ctx context.Context, show core.RatingKey, seasons []int) error {
	ctx = behind(ctx)
	if _, err := a.catalog.Get(ctx, show); err != nil {
		return err
	}
	if _, err := a.catalog.RefreshSchedule(ctx, show); err != nil {
		return err
	}
	_, err := a.catalog.LoadSeasons(ctx, show, seasons)
	return err
}

var errNoArr = errors.New("the connection is not there any more, or is switched off")

func (i *arrImporter) read(ctx context.Context, source string, item int, t keep.ImportTitle) (keep.ImportTitle, error) {
	row, ok := i.app.arrConnection(source)
	if !ok {
		return t, errNoArr
	}
	links, ok := i.links[source]
	if !ok || time.Since(links.at) > arrLinksLife {
		links = arrLinkReader{i.app.arrLinks(ctx, row), time.Now()}
		if i.links == nil {
			i.links = map[string]arrLinkReader{}
		}
		i.links[source] = links
	}
	if t.Show {
		episodes, err := collections.ReadArrShow(ctx, row, collections.ArrTitle{ID: item, Path: t.Folder})
		if err != nil {
			return t, err
		}
		importShow(&t, episodes)
	}
	for n, c := range t.Copies {
		if link := links.read(c.Path); link != "" {
			c.From = append(c.From, link)
		}
		c.Path = "" // it has been of use
		t.Copies[n] = c
	}
	return t, nil
}

func (i *arrImporter) came(ctx context.Context, source string, files map[int]bool) (_ map[int]keep.ImportCopy, whole bool, _ error) {
	row, ok := i.app.arrConnection(source)
	if !ok {
		return nil, false, nil // it goes on with what was read of it
	}
	from, whole, err := collections.ReadArrImports(ctx, row, files)
	out := make(map[int]keep.ImportCopy, len(from))
	for id, how := range from {
		var c collections.ArrCopy
		c.Came(how)
		out[id] = importCopy(c)
	}
	return out, whole, err
}

func importCopy(c collections.ArrCopy) keep.ImportCopy {
	out := keep.ImportCopy{File: c.FileID, Size: c.Size, Path: c.Path, Hash: c.Hash, Other: c.Other, Name: c.Name}
	if c.From != "" {
		out.From = []string{c.From}
	}
	return out
}

// importShow puts the episodes and files into t. An episode of a show that is not wanted
// is not either, whatever its own flag says: Sonarr goes by both.
func importShow(t *keep.ImportTitle, episodes []collections.ArrShowEpisode) {
	t.Episodes, t.Copies = nil, nil
	files := map[int]bool{}
	for _, e := range episodes {
		to := keep.ImportEpisode{TVDB: e.TVDB, Season: e.Season, Episode: e.Number, Aired: e.AirDate, Wanted: t.Wanted && e.Monitored}
		if e.Copy != nil {
			if to.File = e.Copy.FileID; !files[to.File] {
				files[to.File] = true
				t.Copies = append(t.Copies, importCopy(*e.Copy))
			}
		}
		t.Episodes = append(t.Episodes, to)
	}
}

// importItems are the titles of a library. For one that is not wanted there and has no file
// there is nothing to do; it is among them so that the numbers are of the whole library.
func importItems(kind string, titles []collections.ArrTitle) (out []keep.ImportItem) {
	for _, t := range titles {
		i := keep.ImportItem{Item: t.ID, ArrProfile: t.QualityProfileID, ImportTitle: keep.ImportTitle{Name: t.Title, Year: t.Year,
			IDs: core.IDs{TMDB: t.TMDB, TVDB: t.TVDB, IMDB: strings.TrimSpace(t.IMDB)}, Wanted: t.Monitored}}
		has := false
		if kind == "sonarr" {
			i.Show, i.Folder, i.Shows, has = true, t.Path, importPolicy(t), t.Statistics.EpisodeFileCount > 0
		} else if c := t.Film(); c != nil {
			i.Copies, has = []keep.ImportCopy{importCopy(*c)}, true
		}
		if !t.Monitored && !has {
			i.Problem = keep.ImportIdle
		}
		out = append(out, i)
	}
	return out
}

// importPolicy is what a show wants as a whole: its seasons that are wanted, the specials
// among them, and what is new. Every season with what is new is all of it. A number that is
// no season's is left out, and so is one that comes twice.
func importPolicy(t collections.ArrTitle) keep.Policy {
	p, seen := keep.Policy{All: true, Future: !strings.EqualFold(t.MonitorNew, "none")}, map[int]bool{}
	for _, s := range t.Seasons {
		again := seen[s.Number]
		seen[s.Number] = true
		switch {
		case s.Number < 0 || again:
		case s.Number == 0:
			p.Specials = s.Monitored
		case s.Monitored:
			p.Seasons = append(p.Seasons, s.Number)
		default:
			p.All = false
		}
	}
	if p.All = p.All && p.Future; p.All {
		p.Seasons = nil
	}
	return p
}

// importErrors are the answers to what can go wrong with an import.
var importErrors = []struct {
	err    error
	status int
	code   string
	text   string
}{
	{keep.ErrForbidden, http.StatusForbidden, "forbidden", "Only the owner can do this."},
	{keep.ErrPending, http.StatusConflict, "keep_updating", "Ether is updating what it keeps, or another server is still on an older version. Try again shortly."},
	{keep.ErrImporting, http.StatusConflict, "import_running", "An import from this server is running already."},
	{keep.ErrImportUnread, http.StatusConflict, "import_unread", "Ether is still reading this server."},
	{keep.ErrImportProfile, http.StatusBadRequest, "import_profile", "One of the chosen quality profiles is not there any more."},
	{keep.ErrNotFound, http.StatusNotFound, "no_import", "There is no import from this server."},
}

func writeImportError(w http.ResponseWriter, err error) {
	for _, e := range importErrors {
		if errors.Is(err, e.err) {
			libJSON(w, e.status, map[string]string{"code": e.code, "error": e.text})
			return
		}
	}
	libError(w, http.StatusBadGateway, err.Error())
}

type arrImportProfile struct {
	ID     int    `json:"id"`
	Name   string `json:"name"` // empty if the server does not say it now
	Titles int    `json:"titles"`
	// Profile is the one of the same name here (profileCalled), empty if there is none.
	Profile string `json:"profile,omitempty"`
}

type arrImportLeftOut struct {
	Name     string   `json:"name"`
	Year     int      `json:"year,omitempty"`
	Why      string   `json:"why"`
	Episodes []string `json:"episodes,omitempty"` // the first of them
	Of       int      `json:"of,omitempty"`       // how many they are
}

// profileCalled is the profile here that one of that name there stands for: that of the same
// name, but none if there is also a "name (2)" or the like. An import of profiles calls it so
// if the name is taken, and then nobody but a person knows which is meant.
func profileCalled(profiles []core.QualityProfile, name string) string {
	same := false
	for _, q := range profiles {
		number, numbered := strings.CutPrefix(q.Name, name+" (")
		if _, err := strconv.Atoi(strings.TrimSuffix(number, ")")); numbered && err == nil && strings.HasSuffix(number, ")") {
			return ""
		}
		same = same || q.Name == name
	}
	if !same {
		return ""
	}
	return name
}

// arrNamesWait is how long the summary waits for the names of the server's profiles.
const arrNamesWait = 5 * time.Second

// arrImportShown is how many titles that are left out the summary names.
const arrImportShown = 200

type arrImportDTO struct {
	State  string `json:"state"`         // none, reading, ready or running
	Off    bool   `json:"off,omitempty"` // Keep is switched off: nothing goes on
	Titles int    `json:"titles"`
	Read   int    `json:"read"`
	Waits  int    `json:"waits,omitempty"`
	// WaitsFor names the accounts that titles wait for because they cannot be read.
	WaitsFor []string `json:"waitsFor,omitempty"`
	// NoAdds says that no account takes adds and there is no Usenet: what is not on them waits.
	NoAdds bool `json:"noAdds,omitempty"`
	// Each title is in one of these six.
	Films        int `json:"films"`
	Shows        int `json:"shows"`
	Unmonitored  int `json:"unmonitored"` // with a file to look for
	Idle         int `json:"idle"`        // not monitored, and nothing to look for
	Kept         int `json:"kept"`
	Unrecognized int `json:"unrecognized"`

	Episodes   int  `json:"episodes"`
	Files      int  `json:"files"`
	Disk       int  `json:"disk"`
	Unwanted   int  `json:"unwanted"`
	HistoryCut bool `json:"historyCut,omitempty"` // it was not read to its end

	Profiles []arrImportProfile `json:"profiles,omitempty"`
	Choices  []string           `json:"choices,omitempty"` // every profile here
	Unknown  int                `json:"unknown"`           // titles that are not recognized, or not all of it
	LeftOut  []arrImportLeftOut `json:"leftOut,omitempty"`
	// Cut names the accounts whose list Ether cannot see to its end.
	Cut []string `json:"cut,omitempty"`
}

// arrImport serves /api/arr-integrations/{connection}/keep: what a Sonarr or Radarr has
// comes into Keep. A GET says how far that is, a POST has the server read, one to
// /confirm brings in what was read, and a DELETE ends it. Only the reading needs the
// connection: what was read goes on, and can be ended, while that is switched off.
func (c *librariesConsole) arrImport(w http.ResponseWriter, r *http.Request) {
	a, ctx := c.app, r.Context()
	s := a.keptService()
	id := strings.TrimPrefix(r.PathValue("connection"), core.ArrCatalogueSourcePrefix)
	row, on := a.arrConnection(id)
	gone := func() { libError(w, http.StatusNotFound, "This connection is not there, or is switched off") }
	if s == nil || a.debrid == nil {
		gone()
		return
	}
	access, _ := admin.RequestAccess(ctx)
	p := admin.KeptPrincipal(access)
	if !p.Owner {
		writeImportError(w, keep.ErrForbidden)
		return
	}
	if r.Method == http.MethodPost && !a.keepOn() {
		libJSON(w, http.StatusConflict, map[string]string{"code": "keep_off", "error": "Keep is switched off."})
		return
	}
	var err error
	switch {
	case r.Method == http.MethodDelete:
		err = s.StopImport(ctx, p, id)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/confirm"):
		var body struct {
			Profiles map[int]string `json:"profiles"`
			Disk     bool           `json:"disk"`
		}
		if !decodeLibBody(w, r, &body) {
			return
		}
		err = s.ConfirmImport(ctx, p, id, keep.ImportConfirm{Profiles: body.Profiles, Disk: body.Disk})
	case r.Method == http.MethodPost && !on:
		gone()
		return
	case r.Method == http.MethodPost:
		var titles []collections.ArrTitle
		if titles, err = collections.ReadArrTitles(ctx, row); err == nil {
			err = s.BeginImport(ctx, p, row.ID, importItems(row.Kind, titles))
		}
	}
	if err != nil {
		writeImportError(w, err)
		return
	}
	out, err := a.arrImportNow(ctx, s, p, id)
	if err != nil {
		writeImportError(w, err)
		return
	}
	if r.Method == http.MethodGet && out.State == "none" && !slices.ContainsFunc(a.cfg.Read().ArrIntegrations, func(row config.ArrIntegration) bool { return row.ID == id }) {
		gone()
		return
	}
	libJSON(w, http.StatusOK, out)
}

func (a *App) arrImportNow(ctx context.Context, s *keep.Service, p keep.Principal, id string) (arrImportDTO, error) {
	sum, err := s.Import(ctx, p, id)
	if errors.Is(err, keep.ErrNotFound) {
		return arrImportDTO{State: "none", Off: !a.keepOn()}, nil
	}
	if err != nil {
		return arrImportDTO{}, err
	}
	out := arrImportDTO{State: "reading", Off: !a.keepOn(), Titles: sum.Titles, Read: sum.Read, Waits: sum.Waits, Films: sum.Films, Shows: sum.Shows, Unmonitored: sum.Loose, Idle: sum.Idle, Kept: sum.Kept,
		Unrecognized: sum.LeftOut, Episodes: sum.Episodes, Files: sum.Files, Disk: sum.Disk, Unwanted: sum.Unwanted, HistoryCut: sum.Unsaid, Unknown: len(sum.Unknown)}
	labels := func(providers []string) (out []string) {
		for _, of := range a.keptAccounts().Services {
			if slices.Contains(providers, of.ProviderID) && !slices.Contains(out, of.Label) {
				out = append(out, of.Label)
			}
		}
		return out
	}
	if sum.Running {
		out.State, out.WaitsFor = "running", labels(sum.WaitsFor)
	}
	out.NoAdds = (sum.Running || sum.Ready) && !a.canKeep()
	if !sum.Ready {
		return out, nil
	}
	out.State = "ready"
	names := map[int]string{}
	if row, on := a.arrConnection(id); on {
		ask, stop := context.WithTimeout(ctx, arrNamesWait)
		profiles, err := collections.ReadArrProfileNames(ask, row)
		stop()
		if err != nil { // the summary does without
			a.log.Warn("could not read the quality profiles of a connection", "connection", id, "err", err)
		}
		for _, o := range profiles {
			names[o.ID] = o.Name
		}
	}
	for _, id := range slices.Sorted(maps.Keys(sum.Profiles)) {
		to := arrImportProfile{ID: id, Name: names[id], Titles: sum.Profiles[id]}
		to.Profile = profileCalled(a.cfg.Read().Quality.Profiles, to.Name)
		out.Profiles = append(out.Profiles, to)
	}
	for _, q := range a.cfg.Read().Quality.Profiles {
		out.Choices = append(out.Choices, q.Name)
	}
	for _, t := range sum.Unknown[:min(len(sum.Unknown), arrImportShown)] {
		out.LeftOut = append(out.LeftOut, arrImportLeftOut{t.Name, t.Year, string(t.Why), t.Episodes, t.Of})
	}
	out.Cut = labels(a.debrid.KeepCutLists())
	return out, nil
}
