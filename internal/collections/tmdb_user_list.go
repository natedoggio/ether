package collections

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

var tmdbUserListPath = regexp.MustCompile(`^/list/([0-9]+)(?:-[^/]+)?(?:/[^/]+)?/?$`)

func parseTMDBUserList(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err == nil && id > 0 {
		return id, nil
	}
	u, err := url.Parse(raw)
	if err == nil && u.Scheme == "https" && (strings.EqualFold(u.Host, "www.themoviedb.org") || strings.EqualFold(u.Host, "themoviedb.org")) && u.User == nil {
		if m := tmdbUserListPath.FindStringSubmatch(u.Path); m != nil {
			id, err = strconv.ParseInt(m[1], 10, 64)
			if err == nil && id > 0 {
				return id, nil
			}
		}
	}
	return 0, fmt.Errorf("enter a TMDB list ID or a link like https://www.themoviedb.org/list/123")
}

type tmdbUserListKind struct{}

func (tmdbUserListKind) ID() string { return "tmdbUserList" }
func (tmdbUserListKind) Describe() KindDescribe {
	return KindDescribe{Label: extend.T("TMDB user list"), Hint: extend.T("A public TMDB list URL or ID"), Icon: "list-video", Order: 135, Editor: "urlList", Defaults: `{"url":""}`, Params: []extend.ParamField{{Name: "url", Kind: "url", Label: extend.T("List URL"), Required: true, Placeholder: "https://www.themoviedb.org/list/123"}}}
}
func (tmdbUserListKind) Validate(ve *ValidationError, path string, src core.CollectionSource) {
	if _, err := parseTMDBUserList(src.URL); err != nil {
		ve.add(path+".url", err.Error())
	}
}
func (tmdbUserListKind) Gather(g *Gather) {
	if !g.NeedTMDB() {
		return
	}
	id, err := parseTMDBUserList(g.Src.URL)
	if err != nil {
		g.Warn("%v", err)
		return
	}
	g.external(g.readTMDBList(id))
}

// readTMDBList reads the list as those of other services are read.
func (g *Gather) readTMDBList(id int64) ([]extRef, error) {
	list := g.Svc.newListReader("TMDB", listWant{})
	if list.limit = maxMembers; g.Strict && g.Want > 0 {
		list.limit = g.Want
	}
	list.tooLong = fmt.Sprintf("TMDB list is longer than Ether reads, so only its first %d titles are used", list.limit)
	for page := 1; page <= maxMembers; page++ {
		p, err := tmdb.GetUserListPage(g.Ctx, g.Svc.api.c, id, page)
		if err != nil {
			if page > 1 {
				return list.brokeOff(fmt.Sprintf("page %d failed: %v", page, err))
			}
			var he *tmdb.HTTPError
			if errors.Is(err, core.ErrNotFound) || (errors.As(err, &he) && (he.StatusCode == http.StatusForbidden || he.StatusCode == http.StatusUnauthorized)) {
				return nil, errors.New("TMDB list not found or private; check the link and make the list public")
			}
			return nil, fmt.Errorf("TMDB list page %d could not be loaded: %w", page, err)
		}
		items := p.Results
		if items == nil {
			items = p.Items
		}
		if p.TotalResults != nil {
			list.count.Total = p.TotalResults
		}
		list.count.Pages = max(list.count.Pages, p.TotalPages)
		blank := 0
		for i, it := range items {
			if it.ID <= 0 {
				blank++
				continue
			}
			// The ids of films and of shows are not the same ones.
			if !list.add(extRef{TMDB: it.ID, Type: firstNonEmpty(listedType(it.MediaType), untold)}) {
				return list.longer()
			}
			if len(list.refs) == list.limit && (i+1 < len(items) || page < list.count.Pages) {
				return list.longer()
			}
		}
		if list.count.Page(len(items), blank, false); len(items) == 0 || list.count.Pages <= page {
			break
		}
	}
	return list.end()
}
