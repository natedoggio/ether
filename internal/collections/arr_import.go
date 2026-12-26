package collections

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// The history of a server is read in pages of arrHistoryPage records, and no further
// back than arrHistoryPages of them.
const (
	arrHistoryPage  = 1000
	arrHistoryPages = 100
	arrHistoryLimit = 16 << 20 // of one page
)

// ArrTitle is a film or a show with what is wanted of it, as an import of titles
// reads it. ArrItem is what the catalogue goes by, and is stored.
type ArrTitle struct {
	ID        int    `json:"id"`
	Title     string `json:"title"`
	Year      int    `json:"year"`
	Monitored bool   `json:"monitored"`
	// MonitorNew is what a show does with a season that is new: "all" or "none".
	// Older servers do not say, and take it.
	MonitorNew       string       `json:"monitorNewItems"`
	QualityProfileID int          `json:"qualityProfileId"`
	TMDB             int64        `json:"tmdbId"`
	TVDB             int64        `json:"tvdbId"`
	IMDB             string       `json:"imdbId"`
	Seasons          []ArrSeason  `json:"seasons"`
	Path             string       `json:"path"`
	HasFile          bool         `json:"hasFile"`
	MovieFile        arrNamedFile `json:"movieFile"`
	Statistics       struct {
		EpisodeFileCount int `json:"episodeFileCount"`
	} `json:"statistics"`
}

type arrNamedFile struct {
	ID           int    `json:"id"`
	Path         string `json:"path"`
	RelativePath string `json:"relativePath"`
	Size         int64  `json:"size"`
	SceneName    string `json:"sceneName"`
}

// ArrCopy is a file of the server's, with what is known of where it came from.
type ArrCopy struct {
	FileID int
	Path   string // the server's own
	Size   int64
	Name   string // the release's
	Hash   string // of the torrent, in lower case
	Other  bool   // it came from Usenet, as far as the server says
	From   string // the file it was in the download's folder
}

// ArrShowEpisode is an episode of a show with its file, nil without one.
type ArrShowEpisode struct {
	TVDB      int64
	Season    int
	Number    int
	AirDate   string // as the server writes it, 2006-01-02
	Monitored bool
	Copy      *ArrCopy
}

// ArrImport is how a file came in, by the server's history.
type ArrImport struct {
	DownloadID  string
	SourceTitle string
	DroppedPath string
	Client      string // what kind of client downloaded it, as the server calls it
}

// ReadArrTitles reads the whole library.
func ReadArrTitles(ctx context.Context, a config.ArrIntegration) ([]ArrTitle, error) {
	return readArrLibrary[ArrTitle](ctx, a)
}

// ResolveArrTitle is the title with these ids, each asked for by itself, the surest
// first: for a show that is the one Sonarr goes by. The next is asked only if there is no
// title by one. One that nobody answers ends it with an error: it could name another title
// than the next.
func (s *Service) ResolveArrTitle(ctx context.Context, show bool, ids core.IDs) (core.RatingKey, error) {
	refs := []ExternalRef{{TMDB: ids.TMDB}, {IMDB: strings.TrimSpace(ids.IMDB)}}
	if show {
		refs = append([]ExternalRef{{TVDB: ids.TVDB}}, refs...)
	}
	for _, ref := range refs {
		if ref == (ExternalRef{}) {
			continue
		}
		if ref.Type = string(core.TypeMovie); show {
			ref.Type = string(core.TypeShow)
		}
		g := &Gather{Ctx: ctx, Svc: s, Src: core.CollectionSource{Kind: "arr"}}
		if titles, _ := g.ResolveExternal("", []ExternalRef{ref}, 0); len(titles) == 1 {
			return titles[0].Key, nil
		}
		if g.Res.matched < 3 { // see matchedSteps
			return 0, cmp.Or(ctx.Err(), core.ErrSourceUnavailable)
		}
	}
	return 0, cmp.Or(ctx.Err(), core.ErrNotFound)
}

// ReadArrProfileNames are the connection's quality profiles by their ids.
func ReadArrProfileNames(ctx context.Context, a config.ArrIntegration) ([]ArrOption, error) {
	return readArrList[ArrOption](ctx, a, "qualityprofile", arrDetailLimit)
}

// Film is the file of a film, nil without one.
func (t ArrTitle) Film() *ArrCopy {
	if !t.HasFile || t.MovieFile.ID <= 0 {
		return nil
	}
	return t.copyOf(t.MovieFile)
}

func (t ArrTitle) copyOf(f arrNamedFile) *ArrCopy {
	return &ArrCopy{FileID: f.ID, Size: f.Size, Name: strings.TrimSpace(f.SceneName),
		Path: ArrFilePath(t.Path, ArrFile{Path: f.Path, RelativePath: f.RelativePath})}
}

// ReadArrShow reads the episodes of a show with their files. Episodes in one file
// share their copy.
func ReadArrShow(ctx context.Context, a config.ArrIntegration, t ArrTitle) ([]ArrShowEpisode, error) {
	// A file can be replaced between the two answers.
	for range 2 {
		if out, err := readArrShow(ctx, a, t); err != nil || out != nil {
			return out, err
		}
	}
	return nil, fmt.Errorf("%s could not confirm the episode files", a.Brand())
}

// readArrShow answers nil if an episode has a file that is not listed.
func readArrShow(ctx context.Context, a config.ArrIntegration, t ArrTitle) ([]ArrShowEpisode, error) {
	id := strconv.Itoa(t.ID)
	episodes, err := readArrList[struct {
		ArrEpisode
		AirDate string `json:"airDate"`
	}](ctx, a, "episode?seriesId="+id, arrDetailLimit)
	if err != nil {
		return nil, err
	}
	var copies map[int]*ArrCopy
	out := make([]ArrShowEpisode, 0, len(episodes))
	for _, e := range episodes {
		to := ArrShowEpisode{TVDB: e.TVDB, Season: e.Season, Number: e.Number, AirDate: e.AirDate, Monitored: e.Monitored}
		if e.FileID > 0 {
			if copies == nil {
				files, err := readArrList[arrNamedFile](ctx, a, "episodefile?seriesId="+id, arrDetailLimit)
				if err != nil {
					return nil, err
				}
				copies = make(map[int]*ArrCopy, len(files))
				for _, f := range files {
					copies[f.ID] = t.copyOf(f)
				}
			}
			if to.Copy = copies[e.FileID]; to.Copy == nil {
				return nil, nil
			}
		}
		out = append(out, to)
	}
	return out, nil
}

// Came notes how the file came in.
func (c *ArrCopy) Came(from ArrImport) {
	if c.Name == "" {
		c.Name = strings.TrimSpace(from.SourceTitle)
	}
	c.From = strings.TrimSpace(from.DroppedPath)
	// A torrent client names a download by its info hash, any other by an id of its own. The
	// few torrent clients that do that too have it in their name, but for one that is called
	// the same for both.
	id := strings.TrimSpace(from.DownloadID)
	if _, err := hex.DecodeString(id); err == nil && len(id) == 40 {
		c.Hash = strings.ToLower(id)
	} else {
		client := strings.ToLower(from.Client)
		c.Other = id != "" && !strings.Contains(client, "torrent") && !strings.Contains(client, "freebox")
	}
}

// arrHistoryPause is how long after a first failure a page is asked for again, and twice
// that after a second.
var arrHistoryPause = 2 * time.Second

// ReadArrImports reads how each of files, by the server's ids of them, came in. It
// reads the history of the whole server from its newest record on, and stops with the
// last of files. One that is missing in the answer has no record, or is in a part that was
// not read: whole says that there is no such part. The only error is ctx's.
func ReadArrImports(ctx context.Context, a config.ArrIntegration, files map[int]bool) (_ map[int]ArrImport, whole bool, _ error) {
	out := map[int]ArrImport{}
	for page, read := 1, 0; len(out) < len(files); page++ {
		if page > arrHistoryPages {
			return out, false, nil
		}
		total, records, err := readArrHistory(ctx, a, arrImported, page)
		if err != nil {
			return out, false, ctx.Err()
		}
		for _, raw := range records {
			var r struct {
				EventType   string `json:"eventType"`
				SourceTitle string `json:"sourceTitle"`
				DownloadID  string `json:"downloadId"`
				Data        struct {
					FileID      json.RawMessage `json:"fileId"` // a string, or a number
					DroppedPath string          `json:"droppedPath"`
					Client      string          `json:"downloadClient"`
				} `json:"data"`
			}
			if json.Unmarshal(raw, &r) != nil {
				continue // one that cannot be read says nothing of the others
			}
			id, err := strconv.Atoi(strings.Trim(string(r.Data.FileID), `"`))
			if err != nil || !files[id] || !strings.EqualFold(r.EventType, "downloadFolderImported") {
				continue
			}
			if _, known := out[id]; !known {
				out[id] = ArrImport{DownloadID: r.DownloadID, SourceTitle: r.SourceTitle, DroppedPath: r.Data.DroppedPath, Client: r.Data.Client}
			}
		}
		if read += len(records); len(records) == 0 || read >= total {
			break
		}
	}
	return out, true, nil
}

// ArrGrab is what the server wrote down when it sent a release out: how its indexer calls
// that, and the address of its page there. Both can hold a key of the indexer.
type ArrGrab struct {
	DownloadID, GUID, Page string
	Protocol               string // ArrUsenet or ArrTorrent, else the server does not say it
}

// How the servers write down what a release was grabbed from.
const (
	ArrUsenet  = "1"
	ArrTorrent = "2"
)

// ReadArrGrabs reads what the server sent out for these downloads and gives it to read, a page
// of its history at a time and each download once, by its newest record. It stops with the last
// of them. A download that read does not hear of has no record, or it could not be read. The
// only errors are those of ctx and read.
func ReadArrGrabs(ctx context.Context, a config.ArrIntegration, downloads map[string]bool, read func([]ArrGrab) error) error {
	seen := map[string]bool{}
	for page, n := 1, 0; len(seen) < len(downloads) && page <= arrHistoryPages; page++ {
		total, records, err := readArrHistory(ctx, a, arrGrabbed, page)
		if err != nil {
			return ctx.Err()
		}
		var grabs []ArrGrab
		for _, raw := range records {
			var r struct {
				EventType  string `json:"eventType"`
				DownloadID string `json:"downloadId"`
				Data       struct {
					GUID string `json:"guid"`
					Page string `json:"nzbInfoUrl"`
					// Protocol is 1 for Usenet and 2 for a torrent, as text.
					Protocol json.RawMessage `json:"protocol"`
				} `json:"data"`
			}
			bad := json.Unmarshal(raw, &r) != nil
			protocol := strings.Trim(string(r.Data.Protocol), `"`)
			if bad || r.Data.GUID == "" && protocol != ArrUsenet && protocol != ArrTorrent || !downloads[r.DownloadID] || seen[r.DownloadID] || !strings.EqualFold(r.EventType, "grabbed") {
				continue // each episode of a pack has one
			}
			seen[r.DownloadID] = true
			grabs = append(grabs, ArrGrab{r.DownloadID, r.Data.GUID, r.Data.Page, protocol})
		}
		if len(grabs) > 0 {
			if err := read(grabs); err != nil {
				return err
			}
		}
		if n += len(records); len(records) == 0 || n >= total {
			break
		}
	}
	return nil
}

// The events of a history that are read, as both servers number them.
const (
	arrGrabbed  = 1
	arrImported = 3
)

// readArrHistory reads a page of one kind of event, and asks again if it fails.
func readArrHistory(ctx context.Context, a config.ArrIntegration, event, page int) (total int, records []json.RawMessage, err error) {
	total, records, err = askArrHistory(ctx, a, event, page)
	for try := 1; err != nil && try < 3; try++ {
		select {
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		case <-time.After(arrHistoryPause * time.Duration(try)):
		}
		total, records, err = askArrHistory(ctx, a, event, page)
	}
	return total, records, err
}

func askArrHistory(ctx context.Context, a config.ArrIntegration, event, page int) (total int, records []json.RawMessage, _ error) {
	data, err := arrRequest(ctx, a, http.MethodGet, fmt.Sprintf("%s/api/v3/history?page=%d&pageSize=%d&sortKey=date&sortDirection=descending&eventType=%d", a.URL, page, arrHistoryPage, event), nil, arrHistoryLimit)
	if err != nil {
		return 0, nil, err
	}
	var answer struct {
		Total   int               `json:"totalRecords"`
		Records []json.RawMessage `json:"records"`
	}
	if json.Unmarshal(data, &answer) != nil || answer.Records == nil {
		return 0, nil, fmt.Errorf("%s returned an invalid history", a.Brand())
	}
	return answer.Total, answer.Records, nil
}

// readArrLibrary reads all films or shows of the connection.
func readArrLibrary[T any](ctx context.Context, a config.ArrIntegration) ([]T, error) {
	data, err := arrRequest(ctx, a, http.MethodGet, a.ListURL(), nil, maxArrBodyBytes)
	if err != nil {
		var status ArrHTTPError
		if errors.As(err, &status) {
			if status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden {
				return nil, fmt.Errorf("%s didn't accept that API key", a.Brand())
			}
			return nil, fmt.Errorf("%s didn't return its library. Check the server address", a.Brand())
		}
		return nil, err
	}
	// Reject malformed, truncated or null responses before changing membership.
	return decodeArrList[T](data, fmt.Errorf("%s didn't return a valid library", a.Brand()))
}

// ArrCollection is a collection of films as Radarr has it.
type ArrCollection struct {
	TMDB      int64  `json:"tmdbId"`
	Title     string `json:"title"`
	Monitored bool   `json:"monitored"` // its new films are taken in
	Movies    []struct {
		TMDB       int64  `json:"tmdbId"`
		Title      string `json:"title"`
		Year       int    `json:"year"`
		Status     string `json:"status"`
		IsExisting bool   `json:"isExisting"`
		IsExcluded bool   `json:"isExcluded"` // it is never taken in
	} `json:"movies"`
}

// ArrVersion is the version that a server says it has.
func ArrVersion(ctx context.Context, a config.ArrIntegration) (string, error) {
	data, err := arrRequest(ctx, a, http.MethodGet, a.URL+"/api/v3/system/status", nil, arrDetailLimit)
	if err != nil {
		return "", err
	}
	var is struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(data, &is) != nil || !arrVersion.MatchString(is.Version) {
		return "", fmt.Errorf("%s returned an invalid response", a.Brand())
	}
	return is.Version, nil
}

// ArrWithoutCollections is the version of a Radarr that is too old to have collections, "" if it is
// not, or if nobody can tell: it had them first in 4.2.
func ArrWithoutCollections(ctx context.Context, a config.ArrIntegration) string {
	version, err := ArrVersion(ctx, a)
	var major, minor int
	if err != nil {
		return ""
	}
	if n, _ := fmt.Sscanf(version, "%d.%d", &major, &minor); n != 2 || major > 4 || major == 4 && minor >= 2 {
		return ""
	}
	return version
}

var arrVersion = regexp.MustCompile(`^[0-9]{1,6}(\.[0-9]{1,8}){1,3}$`)

// ReadArrCollections reads the collections of a Radarr.
func ReadArrCollections(ctx context.Context, a config.ArrIntegration) ([]ArrCollection, error) {
	return readArrList[ArrCollection](ctx, a, "collection", maxArrBodyBytes)
}
