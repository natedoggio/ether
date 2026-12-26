package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/watchlist"
)

// What Keep calls the source of a list: one of these and its id.
const (
	keptCollection = "collection:"
	keptWatchlist  = "watchlist:"
)

func keptListSource(kind string, id int64) string { return kind + strconv.FormatInt(id, 10) }

// keptListID is the kind of a source and its id, by the one way each is written.
func keptListID(source string) (kind string, id int64, err error) {
	kind, number, _ := strings.Cut(source, ":")
	id, err = strconv.ParseInt(number, 10, 64)
	if kind += ":"; err != nil || id <= 0 || kind != keptCollection && kind != keptWatchlist || keptListSource(kind, id) != source {
		return "", 0, keep.ErrListSource
	}
	return kind, id, nil
}

// keptListViewer is the viewer whose watchlist a source is, 0 for none.
func keptListViewer(source string) int64 {
	if kind, id, _ := keptListID(source); kind == keptWatchlist {
		return id
	}
	return 0
}

// keptListWhy is why a source is no list that can be read, for a page.
var keptListWhy = []struct {
	err error
	why keep.ListWhy
}{
	{watchlist.ErrDisabled, keep.ListWatchlistsOff}, {collections.ErrListNotBuilt, keep.ListNotBuilt},
	{collections.ErrPrivateList, keep.ListPrivate}, {collections.ErrOtherSources, keep.ListOtherSources},
	{collections.ErrPerViewer, keep.ListPerViewer}, {collections.ErrChangingList, keep.ListChanging},
}

// readStoredList reads what the list at source has. It asks nobody.
func (a *App) readStoredList(ctx context.Context, source string) (keep.ListReading, error) {
	l, err := a.storedListAt(ctx, source)
	for _, w := range keptListWhy {
		if errors.Is(err, w.err) {
			return l, &keep.UnreadError{Why: w.why, Err: err}
		}
	}
	return l, err
}

func (a *App) storedListAt(ctx context.Context, source string) (l keep.ListReading, err error) {
	kind, id, err := keptListID(source)
	if err != nil {
		return l, err
	}
	// Whether it is gone is told by its row alone: neither ids are given again.
	if kind == keptWatchlist {
		name, there, err := a.viewerName(ctx, id)
		if err != nil {
			return l, err
		}
		if !there {
			return l, keep.ErrListGone
		}
		l, err = a.storedWatchlist(ctx, id)
		l.Name = name
		return l, err
	}
	if l, err = a.storedCollection(ctx, id); errors.Is(err, core.ErrNotFound) {
		return keep.ListReading{}, keep.ErrListGone
	}
	return l, err
}

// viewerName is what a viewer is called, and whether there is one.
func (a *App) viewerName(ctx context.Context, id int64) (name string, there bool, err error) {
	name, err = a.users.StoredName(ctx, id)
	if errors.Is(err, core.ErrNotFound) {
		return "", false, nil
	}
	return name, err == nil, err
}

func (a *App) storedCollection(ctx context.Context, id int64) (keep.ListReading, error) {
	l, err := a.collections.ReadStoredList(ctx, id)
	if err != nil {
		return keep.ListReading{}, err
	}
	if l.Franchise {
		// Without TMDB's own word a build can have two films of eight, and the others would look
		// as if they had been added when TMDB speaks. So it is no reading at all.
		if l.Said == 0 || l.Gaps {
			return keep.ListReading{}, errNoFranchise
		}
		l.Built = l.Said
	}
	mark := strconv.FormatInt(l.Built, 10)
	switch {
	case l.Partial: // what it lacks is no news
		mark = ""
	case l.ByHand && len(l.Titles) == 0: // a build that finds it empty again keeps its time
		mark = markOfNow()
	}
	return keep.ListReading{Name: l.Name, Titles: l.Titles, Stamp: keep.ListStamp{l.Origin: mark}, Settled: !l.Partial, Longer: l.Longer, InOrder: l.InOrder, Gaps: l.Gaps, Here: l.ByHand, Later: l.Later, Out: l.Out,
		Exact: l.ByHand && !l.Partial && !l.Unnamed, Hidden: l.Hidden}, nil
}

// errNoFranchise is why a TMDB collection cannot be read yet.
var errNoFranchise = fmt.Errorf("%w: TMDB has not said what is in the collection", keep.ErrListUnread)

// markOfNow is the mark of what is each time as it is now.
func markOfNow() string { return strconv.FormatInt(time.Now().UnixNano(), 10) }

func (a *App) storedWatchlist(ctx context.Context, viewer int64) (keep.ListReading, error) {
	l, err := a.watchlist.ReadStoredList(ctx, viewer)
	if err != nil {
		return keep.ListReading{}, err
	}
	out := keep.ListReading{Titles: l.Titles, Stamp: keep.ListStamp{}, Settled: true}
	if len(l.Sources) == 0 { // it is only here, and each time as it is now
		out.Stamp["ether"] = markOfNow()
		out.Here, out.Exact = true, true
	}
	for _, s := range l.Sources {
		out.Stamp[s.Name+" "+s.Account] = s.Mark
		out.Settled = out.Settled && s.Mark != "" // else what it has is still to come
		out.Gaps = out.Gaps || s.Gaps
	}
	out.Longer = out.Gaps
	return out, nil
}

// keptListNeeds is what is missing before a list can be switched on. A server that
// knows keep.ShowStep knows lists, and takes what the feeds bring for seasons and for
// films. Without feeds a list would be searched for once and then forgotten.
func (a *App) keptListNeeds(ctx context.Context) ([]keep.ListNeed, error) {
	nodes, err := a.cluster.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	feeds := 0
	if a.availability != nil {
		feeds = len(a.availability.PolledFeeds())
	}
	return listNeeds(nodes, a.keepOn(), a.cfg.Read().Availability.Monitor, feeds, a.canKeep()), nil
}

func listNeeds(nodes []cluster.Node, keepOn, monitor bool, feeds int, canKeep bool) (missing []keep.ListNeed) {
	if !keepOn {
		missing = append(missing, keep.ListNeedKeep)
	}
	if !slices.ContainsFunc(nodes, func(n cluster.Node) bool { return n.Live }) ||
		!nodesKnow(nodes, keep.ShowStep) {
		missing = append(missing, keep.ListNeedServers)
	}
	if !monitor {
		missing = append(missing, keep.ListNeedMonitor)
	}
	if feeds == 0 {
		missing = append(missing, keep.ListNeedFeed)
	}
	if !canKeep {
		missing = append(missing, keep.ListNeedAccount)
	}
	return missing
}

// errKeptList answers whoever changes a collection that Keep reads without the
// right to say what is kept.
type errKeptList struct{}

func (errKeptList) Error() string {
	return "Ether keeps what is in this collection. Changing it needs the Sources permission."
}
func (errKeptList) Conflict() bool { return true }

// keptListText is what is said of a change that failed, else as it says itself if it
// was refused for a list that is kept.
func keptListText(err error, otherwise string) string {
	if errors.Is(err, errKeptList{}) {
		return errKeptList{}.Error()
	}
	return otherwise
}

// keptListMayChange lets a collection be changed that no list keeps, or by whoever
// may switch lists on. A change that comes from no administrator is Ether's own, a
// plugin's, or one of an app that has asked who it is.
func (a *App) keptListMayChange(ctx context.Context, id int64) error {
	access, asked := admin.RequestAccess(ctx)
	if !asked {
		return nil
	}
	return a.keptListAllows(ctx, id, access)
}

func (a *App) keptListAllows(ctx context.Context, id int64, access admin.Access) error {
	if access.Owner || access.Admins && access.AdminsRole.Has("sources.manage") {
		return nil
	}
	l, err := a.keptListOf(ctx, id)
	if err == nil && l.On {
		err = errKeptList{}
	}
	return err
}

// keptListName is what the owner is told a list is called, or keep.ErrListGone if its
// source is not there any more: then the list goes off soon, and nobody has to answer.
func (a *App) keptListName(ctx context.Context, source string) (string, error) {
	kind, id, err := keptListID(source)
	if err != nil {
		return "", err
	}
	var name string
	if kind == keptCollection {
		var sp *core.CollectionSpec
		if sp, err = a.collections.GetSpec(ctx, strconv.FormatInt(id, 10)); err == nil {
			name = sp.Name
		}
	} else {
		var u *core.User
		if u, err = a.users.User(ctx, id); err == nil {
			name = keptWatchlistName(u)
		}
	}
	if errors.Is(err, core.ErrNotFound) {
		err = keep.ErrListGone
	}
	return name, err
}

// keptWatchlistName names a viewer's watchlist for a message, which leaves the house.
// Whoever has no name can have their email address for one.
func keptWatchlistName(u *core.User) string {
	name := cmp.Or(u.Title, u.Username)
	if name == "" || strings.Contains(name, "@") {
		return "A viewer's watchlist"
	}
	return "The watchlist of " + name
}

// keptListOf is the list of a collection, empty if there is none.
func (a *App) keptListOf(ctx context.Context, id int64) (keep.List, error) {
	if a.keepRunner.Store == nil {
		return keep.List{}, nil
	}
	l, err := a.keepRunner.Store.ListAt(ctx, keptListSource(keptCollection, id))
	if errors.Is(err, keep.ErrNotFound) || errors.Is(err, keep.ErrPending) {
		return keep.List{}, nil
	}
	return l, err
}

// keptLooks are the sources of lists that changed and are still to be told to Keep.
type keptLooks struct {
	mu      sync.Mutex
	sources map[string]bool // not nil while somebody tells of them
}

// lookAtKeptList has Keep read a list soon, because something changed there. It
// waits for nothing: without it the list is read by the hour. However much happens,
// one goroutine tells of it, and once of a source that changes again meanwhile.
func (a *App) lookAtKeptList(source string) {
	if a.keepRunner.Store == nil {
		return
	}
	looks := &a.keepLooks
	looks.mu.Lock()
	defer looks.mu.Unlock()
	if looks.sources != nil {
		looks.sources[source] = true
		return
	}
	looks.sources = map[string]bool{source: true}
	if !a.background.Start(a.tellKeptLooks) {
		looks.sources = nil // the server stops
	}
}

func (a *App) tellKeptLooks(ctx context.Context) {
	for {
		source, ok := a.keepLooks.next(ctx.Err() != nil)
		if !ok {
			return
		}
		look, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := a.keepRunner.Store.LookAtList(look, source)
		cancel()
		if err != nil && ctx.Err() == nil {
			a.log.Warn("keep: could not have a list read", "source", source, "err", err)
		}
	}
}

// next takes a source, or ends the telling when there is none or it is to stop.
func (l *keptLooks) next(stop bool) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !stop {
		for source := range l.sources {
			delete(l.sources, source)
			return source, true
		}
	}
	l.sources = nil
	return "", false
}

// keptCollectionBuilt is told of every build. Those that come with Ether have
// names for ids, and are no lists.
func (a *App) keptCollectionBuilt(ev collections.RebuildEvent) {
	if id, err := strconv.ParseInt(ev.CollectionID, 10, 64); err == nil {
		a.lookAtKeptList(keptListSource(keptCollection, id))
	}
}
