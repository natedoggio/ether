package app

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// importBeside is what a Radarr has beside its titles, for its import: the collections whose new
// films it takes in by itself, and what these go by. If it does not say them there is the word of
// that. One whose number cannot be is among the titles that were not read.
func (a *App) importBeside(ctx context.Context, row config.ArrIntegration, titles []collections.ArrTitle) (out []keep.ImportItem) {
	if row.Kind != "radarr" {
		return nil
	}
	follows, err := collections.ReadArrCollections(ctx, row)
	if err != nil {
		a.log.Warn("could not read the collections of a connection", "connection", row.ID, "err", err)
		word := keep.ImportTitle{Unread: true}
		var status collections.ArrHTTPError
		if errors.As(err, &status) && status.Status == http.StatusNotFound {
			word.Server = collections.ArrWithoutCollections(ctx, row)
		}
		return []keep.ImportItem{{Item: keep.ImportUnreadItem, ImportTitle: word}}
	}
	has := map[int64]bool{}
	for _, t := range titles {
		if arrNumber(t.TMDB) {
			has[t.TMDB] = true
		}
	}
	followed := map[int64]bool{}
	for n, c := range follows {
		if !c.Monitored || followed[c.TMDB] {
			continue
		}
		name := outsideName(c.Title, fmt.Sprintf("Collection %d", c.TMDB))
		if !arrNumber(c.TMDB) {
			out = append(out, notRead(len(titles)+n, keep.ImportTitle{Name: name}))
			continue
		}
		to := &keep.ImportCollection{TMDB: c.TMDB}
		for _, m := range c.Movies {
			switch key := core.MovieKey(m.TMDB); {
			case !arrNumber(m.TMDB):
			case m.IsExcluded:
				to.Excluded = append(to.Excluded, key)
			case has[m.TMDB]:
			case m.IsExisting:
				has[m.TMDB] = true
			case arrOut(m.Status):
				to.Lacks = append(to.Lacks, keep.ImportFilm{Key: key, Name: outsideName(m.Title, ""), Year: m.Year})
			}
		}
		followed[c.TMDB] = true
		out = append(out, keep.ImportItem{Item: keep.CollectionItem(c.TMDB), ImportTitle: keep.ImportTitle{Name: name, Collection: to}})
	}
	if len(followed) > 0 {
		out = append(out, keep.ImportItem{Item: keep.ImportLibraryItem, ImportTitle: keep.ImportTitle{Library: slices.Sorted(maps.Keys(has))}})
	}
	return out
}

// arrNumber reports whether a server can call something so: its own ids, and those of TMDB and
// TheTVDB, are positive and not larger than this.
func arrNumber[T int | int64](id T) bool { return id > 0 && int64(id) < math.MaxInt32 }

// notRead is the nth of what a server has under a number that cannot be. It is only counted,
// under one that no title has.
func notRead(n int, t keep.ImportTitle) keep.ImportItem {
	t.Problem = keep.ImportUnread
	return keep.ImportItem{Item: math.MaxInt32 - n, ImportTitle: t}
}

func arrOut(status string) bool {
	return strings.EqualFold(status, "released") || strings.EqualFold(status, "inCinemas")
}

// outsideName is a name that another server gave, without what can be an address or a key, and
// no longer than that of a collection may be; or else, if nothing is left.
func outsideName(name, or string) string {
	if strings.Contains(name, "://") {
		name = ""
	}
	name = strings.TrimSpace(collections.CutName(logredact.String(name)))
	return cmp.Or(name, or)
}

// listOfFranchise reports whether one of these collections is a list, on or off.
func (a *App) listOfFranchise(ctx context.Context, ids []int64) (bool, error) {
	for _, id := range ids {
		if l, err := a.keptListOf(ctx, id); err != nil || l.ID != 0 {
			return err == nil, err
		}
	}
	return false, nil
}

// importCollections says of a read import what comes of the server's collections.
func (a *App) importCollections(ctx context.Context, sum keep.ImportSummary, out *arrImportDTO) error {
	if len(sum.Collections) == 0 {
		return nil
	}
	there, err := a.collections.WholeFranchises(ctx)
	if err != nil {
		return err
	}
	for _, c := range sum.Collections {
		if listed, err := a.listOfFranchise(ctx, there[c.TMDB]); err != nil {
			return err
		} else if !listed {
			if out.Collections++; len(out.CollectionsOf) < arrImportShown {
				out.CollectionsOf = append(out.CollectionsOf, c.Name)
			}
		}
		for _, f := range c.Lacks {
			if out.MissingFilms++; len(out.Missing) < arrImportShown {
				out.Missing = append(out.Missing, arrMissingFilm{f.Key.String(), f.Name, f.Year})
			}
		}
	}
	if out.Collections > 0 {
		out.CollectionNeeds, err = a.keptListNeeds(ctx)
	}
	return err
}

// follow makes the collection here of which a list is to be (keep.Imports.Follow), one that is all
// of that of TMDB, whoever made it, and reads it. While TMDB has not said what is in it there is
// no reading.
func (i *arrImporter) follow(ctx context.Context, name string, c keep.ImportCollection) (out keep.ImportList, err error) {
	a := i.app
	if needs, err := a.keptListNeeds(ctx); err != nil || len(needs) > 0 {
		return out, cmp.Or(err, keep.ErrListsNotReady)
	}
	if i.whole == nil { // once for all collections of an import, not for each
		if i.whole, err = a.collections.WholeFranchises(ctx); err != nil {
			return out, err
		}
	}
	for _, id := range i.whole[c.TMDB] {
		if l, err := a.keptListOf(ctx, id); err != nil {
			return out, err
		} else if l.ID != 0 {
			return keep.ImportList{Source: l.Source, There: true}, nil
		}
	}
	id := int64(0)
	if there := i.whole[c.TMDB]; len(there) > 0 {
		id = there[0]
	} else {
		if id, err = a.collections.MakeFranchise(ctx, c.TMDB, name); err != nil {
			return out, err
		}
		i.whole[c.TMDB] = []int64{id}
		// It can be one that a person made since, and a list.
		if l, err := a.keptListOf(ctx, id); err != nil || l.ID != 0 {
			return keep.ImportList{Source: l.Source, There: true}, err
		}
	}
	out.Source = keptListSource(keptCollection, id)
	out.Still = func(ctx context.Context, tx *sql.Tx) (bool, error) {
		still, err := a.collections.StillFranchise(ctx, tx, id, c.TMDB)
		if !still {
			i.whole = nil // somebody changed one since these were read
		}
		return still, err
	}
	if out.Reading, err = a.readStoredList(ctx, out.Source); errors.Is(err, keep.ErrListUnread) {
		if err = a.collections.BuildStored(behind(ctx), id); err == nil {
			out.Reading, err = a.readStoredList(ctx, out.Source)
		}
	}
	if err != nil {
		i.whole = nil
	}
	return out, err
}
