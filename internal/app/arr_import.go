package app

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/arrdownload"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// arrImporter reads a Sonarr or Radarr for the imports of one term of the leader
// (keep.Imports), on one goroutine.
type arrImporter struct {
	app   *App
	links map[string]arrLinkReader // by connection
	whole map[int64][]int64        // collections.WholeFranchises, for the collections of an import
}

type arrLinkReader struct {
	read func(path string) (link, stream string)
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
		i := &keep.Imports{Store: leader, Takes: with.Takes(false), Read: from.read, Came: from.came, Find: find.Find, Prepare: find.Prepare,
			Forget: func() { find.Forget(); from.links, from.whole = nil, nil },
			Resolve: func(ctx context.Context, show bool, ids core.IDs) (core.RatingKey, error) {
				return a.collections.ResolveArrTitle(behind(ctx), show, ids)
			},
			Episodes: a.catalog.StoredEpisodeList, Load: a.loadImported, Profile: a.keepProfile, Version: a.furtherVersion, AddsOn: a.canKeep, Known: a.keptImportsKnown, Follow: from.follow}
		if s := a.keptService(); s != nil {
			i.InVersions = s.InVersions
		}
		return i
	}}
}

// keptImportsKnown reports whether every live server knows imports as they are now, to begin
// one, to confirm it and to bring it in.
func (a *App) keptImportsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.ImportedStep) // the newest of what an import writes
}

// keptImportVersionsKnown is that for imports into a version that a person names.
func (a *App) keptImportVersionsKnown(ctx context.Context) (bool, error) {
	return a.keepKnown(ctx, keep.ImportVersionStep)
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
		link, stream := links.read(c.Path)
		if link != "" {
			c.From = append(c.From, link)
		}
		if c.At = keep.ImportPaths(link, c.Path); c.Size == 0 {
			if c.At = nil; stream != "" {
				c.At = []string{stream}
			}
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
		n := importCopy(c)
		n.Download, n.At = how.DownloadID, keep.ImportPaths(how.DroppedPath)
		out[id] = n
	}
	if err == nil {
		err = i.grabbed(ctx, row, from, out)
	}
	return out, whole, err
}

// grabbed says of the files that name no info hash whether they are from Usenet, by what the
// server wrote down as it grabbed their release: a client's name tells it only where there is no
// such record. For those from Usenet it notes the stored NZBs that they can be from: what Ether
// itself sent the server for the download, with the file that it was, and else what it has of the
// posts that the server grabbed for it.
func (i *arrImporter) grabbed(ctx context.Context, row config.ArrIntegration, from map[int]collections.ArrImport, copies map[int]keep.ImportCopy) error {
	a, sent := i.app, &arrdownload.SentNZBs{}
	nzbs := a.keepSet() != "" && a.indexers != nil && a.arrDownloads != nil
	if nzbs {
		var err error
		if sent, err = a.arrDownloads.Sent(ctx, row.ID); err != nil {
			return err
		}
	}
	stored, protocol, others := map[string][]vault.Key{}, map[string]string{}, map[string]bool{}
	for id, how := range from {
		if how.DownloadID == "" || copies[id].Hash != "" {
			continue
		}
		if keys := sent.NZBs(how.DownloadID); keys != nil {
			stored[how.DownloadID], protocol[how.DownloadID] = keys, collections.ArrUsenet
		} else {
			others[how.DownloadID] = true
		}
	}
	if err := collections.ReadArrGrabs(ctx, row, others, func(grabs []collections.ArrGrab) error {
		var guids, of []string
		for _, g := range grabs {
			if protocol[g.DownloadID] = g.Protocol; nzbs && g.GUID != "" && g.Protocol != collections.ArrTorrent {
				guids, of = append(guids, g.GUID), append(of, g.DownloadID)
			}
		}
		if len(guids) == 0 {
			return nil
		}
		found, err := a.indexers.StoredGrabs(ctx, guids)
		for n, keys := range found {
			stored[of[n]] = keys
		}
		return err
	}); err != nil {
		return err
	}
	for id, how := range from {
		c := copies[id]
		if how.DownloadID == "" || c.Hash != "" {
			continue
		}
		switch protocol[how.DownloadID] {
		case collections.ArrUsenet:
			c.Other = true
		case collections.ArrTorrent:
			c.Other = false
		}
		if !c.Other {
			copies[id] = c
			continue
		}
		for _, key := range stored[how.DownloadID] {
			n := keep.ImportNZB{Key: string(key)}
			if rel, ok := sent.File(how.DownloadID, how.DroppedPath); ok && rel.Target != nil && rel.Target.FileIndex != nil {
				n.Post, n.Member = *rel.Target.FileIndex+1, rel.Target.Member
			}
			c.NZBs = append(c.NZBs, n)
		}
		copies[id] = c
	}
	return nil
}

func importCopy(c collections.ArrCopy) keep.ImportCopy {
	out := keep.ImportCopy{File: c.FileID, Size: c.Size, Path: c.Path, Hash: c.Hash, Other: c.Other, Name: c.Name}
	if c.From != "" {
		out.From = []string{c.From}
	}
	if strings.EqualFold(path.Ext(c.Path), ".strm") {
		out.Size = 0 // it is that of an address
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
	for n, t := range titles {
		if !arrNumber(t.ID) || t.TMDB != 0 && !arrNumber(t.TMDB) || t.TVDB != 0 && !arrNumber(t.TVDB) {
			out = append(out, notRead(n, keep.ImportTitle{Name: t.Title, Year: t.Year, Show: kind == "sonarr"}))
			continue
		}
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
	{keep.ErrImportChanged, http.StatusConflict, "import_changed", "The server was read again in the meantime. Look at the new numbers and confirm them."},
	{keep.ErrImportUnread, http.StatusConflict, "import_unread", "Ether is still reading this server."},
	{keep.ErrImportProfile, http.StatusBadRequest, "import_profile", "One of the chosen quality profiles is not there any more."},
	{keep.ErrImportVersion, http.StatusConflict, "import_version", "The household does not have this version any more."},
	{keep.ErrOlderServer, http.StatusConflict, "older_server", "Update all Ether servers first."},
	{keep.ErrNotFound, http.StatusNotFound, "no_import", "There is no import from this server."},
	{keep.ErrImportMoved, http.StatusConflict, "import_moved", "This import has gone on, or its server was read again."},
	{errAltMountAddress, http.StatusBadRequest, "altmount_address", "That is not an address of an AltMount."},
	{errAltMountLogin, http.StatusConflict, "altmount_login", "AltMount asks for a user and a password."},
	{errAltMountOther, http.StatusBadGateway, "altmount_other", "There is no AltMount at that address."},
	{errAltMountBroken, http.StatusBadGateway, "altmount_broken", "AltMount answers with errors."},
	{errAltMountAway, http.StatusBadGateway, "altmount_away", "AltMount doesn't answer."},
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

// arrImportVersion is a version of the household that titles can be kept in.
type arrImportVersion struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"` // empty for the first one if nobody named it
	Profile string `json:"profile,omitempty"`
}

// arrImportVersions are those, the first one first; none if there is only that.
func arrImportVersions(k config.Keep) (out []arrImportVersion) {
	further := k.Further()
	if len(further) == 0 {
		return nil
	}
	first := arrImportVersion{ID: config.KeepVersionHousehold}
	for _, v := range k.Versions {
		if v.ID == first.ID {
			first.Name = v.Name
		}
	}
	out = append(out, first)
	for _, v := range further {
		out = append(out, arrImportVersion{v.ID, v.Name, v.Profile})
	}
	return out
}

type arrMissingFilm struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	Year int    `json:"year,omitempty"`
}

type arrImportLeftOut struct {
	Name     string   `json:"name"`
	Year     int      `json:"year,omitempty"`
	Why      string   `json:"why"`
	Episodes []string `json:"episodes,omitempty"` // the first of them
	Of       int      `json:"of,omitempty"`       // how many they are
	// Usenet is, for a part, how many episodes that the show is kept with have a copy from
	// Usenet there and so do not come: episodes are the first of these.
	Usenet int `json:"usenet,omitempty"`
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
	State string `json:"state"` // none, reading, ready or running
	// Import is which one it is, for its confirmation: another reading has another one.
	Import int64 `json:"import,omitempty"`
	Off    bool  `json:"off,omitempty"` // Keep is switched off: nothing goes on
	// Older says that a server of an older version is there: nothing goes on until it is not.
	Older  bool `json:"olderServer,omitempty"`
	Titles int  `json:"titles"`
	Read   int  `json:"read"`
	Waits  int  `json:"waits,omitempty"`
	// WaitsFor names the accounts that titles wait for because they cannot be read.
	WaitsFor []string `json:"waitsFor,omitempty"`
	// NoAdds says that no account takes adds and there is no Usenet: what is not on them waits.
	NoAdds bool `json:"noAdds,omitempty"`
	// Version is the one that was named for it. Versions are those there are, if several.
	Version  string             `json:"version,omitempty"`
	Versions []arrImportVersion `json:"versions,omitempty"`
	// Parts are shows that are kept already, in other versions, and of which the server has
	// only a part, with the episodes that would be searched for if they came in; PartsOf names
	// the first of them. IfFound are kept shows that are such a part too if not all copies of
	// what the server does not monitor are found.
	Parts        int                `json:"parts,omitempty"`
	PartEpisodes int                `json:"partEpisodes,omitempty"`
	PartAdded    int                `json:"partAdded,omitempty"` // of these, that count for Added too
	PartsOf      []arrImportLeftOut `json:"partsOf,omitempty"`
	IfFound      int                `json:"ifFound,omitempty"`
	// Added are episodes that kept shows get by it, in the versions that they have.
	Added int `json:"added,omitempty"`
	// SwitchedOff are episodes that somebody has off in kept shows and that the server has
	// monitored. They stay off.
	SwitchedOff int `json:"switchedOff,omitempty"`
	// Unstored are files from Usenet that Ether has no NZB of, and AltMount says how far their
	// reading from an AltMount is, on the server that reads it.
	Unstored int            `json:"unstored,omitempty"`
	AltMount *altMountState `json:"altMount,omitempty"`
	// Each title that is no such show is in one of these six.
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
	Untold     int  `json:"untold,omitempty"`     // of Files, of which the server names no download
	HistoryCut bool `json:"historyCut,omitempty"` // it was not read to its end
	// Usenet are films that are wanted there with a copy from Usenet. They are left out, and in
	// no other number, unless usenet has them searched for. UsenetShows come without the
	// UsenetEpisodes of the kind, unless these are searched for by that. UsenetOf names the
	// first of both, shows with their number, and those of parts, which are in neither number.
	Usenet         int                `json:"usenet,omitempty"`
	UsenetShows    int                `json:"usenetShows,omitempty"`
	UsenetEpisodes int                `json:"usenetEpisodes,omitempty"`
	UsenetParts    int                `json:"usenetParts,omitempty"`
	UsenetOf       []arrImportLeftOut `json:"usenetOf,omitempty"`
	// Stopped are titles that a person stopped here. They do not come, and are in no
	// other number.
	Stopped int `json:"stopped,omitempty"`

	// Collections are how many collections of films the server follows that no list here is of
	// yet, or once the import runs how many are still to be switched on. CollectionsOf names
	// them, and Missing films of them that are out and that the server does not
	// have. CollectionNeeds is what lists lack here, by the names that a list's page has.
	Collections       int      `json:"collections,omitempty"`
	CollectionsOf     []string `json:"collectionsOf,omitempty"`
	CollectionsUnread bool     `json:"collectionsUnread,omitempty"`
	// ServerTooOld is, with that, the version of a server that has no such thing yet.
	ServerTooOld    string          `json:"serverTooOld,omitempty"`
	CollectionNeeds []keep.ListNeed `json:"collectionNeeds,omitempty"`
	// CollectionsGivenUp could not be switched on: a POST to /retry has them tried again.
	CollectionsGivenUp []string         `json:"collectionsGivenUp,omitempty"`
	Missing            []arrMissingFilm `json:"missing,omitempty"`
	MissingFilms       int              `json:"missingFilms,omitempty"`

	Profiles []arrImportProfile `json:"profiles,omitempty"`
	Choices  []string           `json:"choices,omitempty"` // every profile here
	Unknown  int                `json:"unknown"`           // titles that are not recognized, or not all of it
	LeftOut  []arrImportLeftOut `json:"leftOut,omitempty"`
	// Cut names the accounts whose list Ether cannot see to its end.
	Cut []string `json:"cut,omitempty"`
}

// arrImport serves /api/arr-integrations/{connection}/keep: what a Sonarr or Radarr has
// comes into Keep. A GET says how far that is, and with disk=true or usenet=true what it comes to
// with that, a POST has the server read, one to /confirm brings in what was read, one to /altmount
// has the NZBs of files read there before, one to /retry tries again what it could not do, and a
// DELETE ends it, or one of /given-up forgets what it could not do. Only the reading needs the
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
	case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/given-up"):
		err = s.DismissImport(ctx, p, id)
	case r.Method == http.MethodDelete:
		if err = s.StopImport(ctx, p, id); err == nil {
			a.altMounts.forget(id)
		}
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/retry"):
		err = s.RetryImport(ctx, p, id)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/altmount"):
		var body struct {
			Address  string `json:"address"`
			User     string `json:"user"`
			Password string `json:"password"`
		}
		if !decodeLibBody(w, r, &body) {
			return
		}
		if a.vault == nil {
			gone()
			return
		}
		err = a.readAltMount(ctx, s, p, id, body.Address, body.User, body.Password)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/confirm"):
		var body struct {
			Profiles map[int]string `json:"profiles"`
			Disk     bool           `json:"disk"`
			Usenet   bool           `json:"usenet"`
			Whole    bool           `json:"whole"`
			// Collections has the collections kept that the server follows.
			Collections bool `json:"collections"`
			// Import is the one that the person saw (arrImportDTO.Import).
			Import int64 `json:"import"`
		}
		if !decodeLibBody(w, r, &body) {
			return
		}
		if err = s.ConfirmImport(ctx, p, id, keep.ImportConfirm{Profiles: body.Profiles, Disk: body.Disk, Usenet: body.Usenet, Whole: body.Whole, Collections: body.Collections, Which: body.Import}); err == nil {
			a.altMounts.forget(id)
		}
	case r.Method == http.MethodPost && !on:
		gone()
		return
	case r.Method == http.MethodPost:
		var body struct {
			Version string `json:"version"`
		}
		if !admin.EmptyRequestBody(r) && !decodeLibBody(w, r, &body) {
			return
		}
		switch {
		case body.Version == config.KeepVersionHousehold:
			body.Version = keep.AutoSlot
		case body.Version != "" && !config.ValidKeepVersionID(body.Version):
			writeImportError(w, keep.ErrImportVersion)
			return
		}
		var titles []collections.ArrTitle
		if titles, err = collections.ReadArrTitles(ctx, row); err == nil {
			if err = s.BeginImport(ctx, p, row.ID, body.Version, append(importItems(row.Kind, titles), a.importBeside(ctx, row, titles)...)); err == nil {
				a.altMounts.forget(id)
			}
		}
	}
	if err != nil {
		writeImportError(w, err)
		return
	}
	with := func(name string) bool { return r.URL.Query().Get(name) == "true" }
	out, err := a.arrImportNow(ctx, s, p, id, keep.ImportConfirm{Disk: with("disk"), Usenet: with("usenet")})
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

func (a *App) arrImportNow(ctx context.Context, s *keep.Service, p keep.Principal, id string, as keep.ImportConfirm) (arrImportDTO, error) {
	sum, err := s.Import(ctx, p, id, as)
	if errors.Is(err, keep.ErrNotFound) {
		return arrImportDTO{State: "none", Off: !a.keepOn(), Versions: arrImportVersions(a.cfg.Read().Keep)}, nil
	}
	if err != nil {
		return arrImportDTO{}, err
	}
	out := arrImportDTO{State: "reading", Import: sum.Which, Off: !a.keepOn(), Titles: sum.Titles, Read: sum.Read, Waits: sum.Waits, Films: sum.Films, Shows: sum.Shows, Unmonitored: sum.Loose, Idle: sum.Idle, Kept: sum.Kept,
		Unrecognized: sum.LeftOut, Episodes: sum.Episodes, Files: sum.Files, Disk: sum.Disk, Unwanted: sum.Unwanted, Untold: sum.Untold, Stopped: sum.Stopped, CollectionsGivenUp: sum.GivenUp, HistoryCut: sum.Unsaid, Unknown: len(sum.Unknown),
		Version: sum.Version, Versions: arrImportVersions(a.cfg.Read().Keep), Collections: sum.Collecting, CollectionsUnread: sum.Unread, ServerTooOld: sum.Server, Parts: len(sum.Parts), IfFound: len(sum.IfFound), Added: sum.Added, SwitchedOff: sum.Off, Unstored: sum.Unstored}
	if sum.Ready {
		out.AltMount = a.altMounts.of(id, sum.Which)
	}
	if out.Version == keep.AutoSlot {
		out.Version = config.KeepVersionHousehold
	}
	labels := func(providers []string) (out []string) {
		if slices.Contains(providers, keep.UsenetProvider) {
			out = append(out, "Usenet")
		}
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
	known, err := a.keptImportsKnown(ctx)
	if err != nil {
		return arrImportDTO{}, err
	}
	out.Older = !known
	out.NoAdds = (sum.Running || sum.Ready) && !a.canKeep()
	if sum.Titles == 0 && !sum.Running && !sum.Ready {
		out.State = "none" // it is over, but for what it could not do
	}
	if !sum.Ready {
		return out, nil
	}
	out.State = "ready"
	if err := a.importCollections(ctx, sum, &out); err != nil {
		return arrImportDTO{}, err
	}
	for i, t := range sum.Usenet {
		if t.Part {
			out.UsenetParts++
		} else if t.Of > 0 {
			out.UsenetShows, out.UsenetEpisodes = out.UsenetShows+1, out.UsenetEpisodes+t.Of
		} else {
			out.Usenet++
		}
		if i < arrImportShown {
			out.UsenetOf = append(out.UsenetOf, arrImportLeftOut{Name: t.Name, Year: t.Year, Why: "usenet", Of: t.Of})
		}
	}
	for i, t := range append(sum.Parts, sum.IfFound...) {
		why := "part"
		if i >= len(sum.Parts) {
			why = "if-missing"
		}
		out.PartAdded += t.Added
		if out.PartEpisodes += t.Of; i < arrImportShown {
			out.PartsOf = append(out.PartsOf, arrImportLeftOut{Name: t.Name, Year: t.Year, Why: why, Of: t.Of, Episodes: t.Episodes, Usenet: t.Usenet})
		}
	}
	further := out.Version != "" && out.Version != config.KeepVersionHousehold // it has a profile
	names := map[int]string{}
	if row, on := a.arrConnection(id); on && !further {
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
	if further {
		sum.Profiles = nil
	}
	for _, id := range slices.Sorted(maps.Keys(sum.Profiles)) {
		to := arrImportProfile{ID: id, Name: names[id], Titles: sum.Profiles[id]}
		to.Profile = profileCalled(a.cfg.Read().Quality.Profiles, to.Name)
		out.Profiles = append(out.Profiles, to)
	}
	for _, q := range a.cfg.Read().Quality.Profiles {
		if further {
			break
		}
		out.Choices = append(out.Choices, q.Name)
	}
	for _, t := range sum.Unknown[:min(len(sum.Unknown), arrImportShown)] {
		out.LeftOut = append(out.LeftOut, arrImportLeftOut{Name: t.Name, Year: t.Year, Why: string(t.Why), Episodes: t.Episodes, Of: t.Of})
	}
	out.Cut = labels(a.debrid.KeepCutLists())
	return out, nil
}
