package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/textclip"
)

const keptAttention = "kept.attention"

// announceKept makes the notification of what Keep has to tell the owner. It
// names titles, lists and the debrid service, never a release or an account.
func (a *App) announceKept(ctx context.Context, alert keep.Alert) (func(context.Context, *sql.Tx) error, func(), error) {
	if a.notifications == nil {
		return nil, nil, errors.New("notification service unavailable")
	}
	service := ""
	for _, s := range a.keptAccounts().Services {
		if s.ProviderID == alert.Provider {
			service = s.Label
		}
	}
	names := map[core.RatingKey]core.Title{}
	if len(alert.First) > 0 {
		var keys []core.RatingKey
		for _, t := range alert.First {
			keys = append(keys, t.Key)
			if t.Show != 0 {
				keys = append(keys, t.Show)
			}
		}
		titles, err := a.catalog.TitleNames(ctx, keys)
		if err != nil {
			return nil, nil, err
		}
		for _, t := range titles {
			names[t.Key] = t
		}
	}
	if alert.Kind == keep.AlertList {
		var err error
		if alert.List, err = a.keptListName(ctx, alert.List); err != nil {
			return nil, nil, err
		}
	}
	if slices.ContainsFunc(alert.First, func(t keep.AlertTitle) bool { return t.Version != "" }) {
		alert.First = nameVersions(alert.First, a.cfg.Read().Keep.VersionNames(), func(t keep.AlertTitle) string {
			k, err := a.keepRunner.Store.Find(ctx, t.Key, keep.ScopeTitle, t.Version)
			if err != nil {
				return "" // the title says enough without it
			}
			return k.Profile
		})
	}
	e := keptEvent(alert, service, names)
	queue, sent, err := a.notifications.EmitTx(ctx, e)
	if err != nil {
		return nil, nil, err
	}
	return queue, func() {
		sent()
		a.publishEvent(events.EventSystemKeptAttention, events.SystemKeptAttentionPayload{
			Title: e.Title, Message: e.Message, Count: alert.Count, Service: service,
		}, events.WithSource("keep"))
	}, nil
}

// nameVersions has the titles with the names of their versions in place of the ids. One that
// the settings do not have any more is called by its profile, as in the API.
func nameVersions(titles []keep.AlertTitle, names map[string]string, profile func(keep.AlertTitle) string) []keep.AlertTitle {
	titles = slices.Clone(titles)
	for i, t := range titles {
		name, known := names[t.Version]
		if !known && t.Version != "" {
			name = profile(t)
		}
		titles[i].Version = name
	}
	return titles
}

// keptEvent is the notification of alert, with the names the catalogue has and the
// list by its name.
func keptEvent(alert keep.Alert, service string, names map[core.RatingKey]core.Title) notify.Event {
	e := notify.Event{Kind: keptAttention}
	if service == "" {
		service = "debrid"
	}
	var lines []string
	switch alert.Kind {
	case keep.AlertFrozen:
		e.Title = "Your " + service + " account needs you"
		lines = append(lines, "The account does not list what Ether keeps there, or lists it as failed, in a way that looks like a problem of the account. So Ether replaces nothing yet. Check the account. Ether goes on by itself once the titles are back, or when you confirm in Ether that they are lost.")
	case keep.AlertAccount:
		e.Title = "Your " + service + " account holds up kept titles"
		if waiting := alert.Count - alert.Refused; waiting > 0 {
			lines = append(lines, "The account has been full or paused for too long. "+keptCount(waiting, "kept title waits", "kept titles wait")+" for it. Make room there or resume it.")
		}
		if alert.Refused > 0 {
			lines = append(lines, "The account does not let Ether choose the files of "+keptCount(alert.Refused, "kept title", "kept titles")+". Check what its API key is allowed to do.")
		}
	case keep.AlertList:
		e.Title = "A kept list asks about " + keptCount(alert.Count, "new title", "new titles")
		name := textclip.Runes(alert.List, 120)
		if name == "" {
			name = "One of your kept lists"
		}
		lines = append(lines, name+" grew suddenly. Ether keeps none of the new titles until you say yes or no in Ether.")
	case keep.AlertRequests:
		e.Title = "People ask for " + keptCount(alert.Count, "title", "titles")
		for _, t := range alert.First {
			if name := keptName(t, names); name != "" {
				lines = append(lines, name)
			}
		}
		if more := alert.Count - len(lines); len(lines) > 0 && more > 0 {
			lines = append(lines, fmt.Sprintf("And %d more.", more))
		}
		lines = append(lines, "Ether gets nothing until you say yes.")
	case keep.AlertProfile:
		e.Title = "A quality profile of kept titles is not there any more"
		lines = append(lines, keptCount(alert.Count, "kept title or show has", "kept titles and shows have")+" the profile "+textclip.Runes(alert.Profile, 120)+". Ether keeps the copies and looks for nothing until you choose another profile for them in Ether, under Releases, Profiles.")
	default:
		e.Title = keptCount(alert.Count, "kept title needs you", "kept titles need you")
		for _, t := range alert.First {
			if name := keptName(t, names); name != "" {
				lines = append(lines, name+": "+keptNeed(t))
			}
		}
		if more := alert.Count - len(lines); len(lines) == 0 {
			lines = append(lines, "The kept titles in Ether show what each one needs.")
		} else if more > 0 {
			lines = append(lines, fmt.Sprintf("And %d more.", more))
		}
	}
	e.Message = strings.Join(lines, "\n")
	return e
}

// keptNeed says what a title warns of (its job_need) and what helps now.
func keptNeed(t keep.AlertTitle) string {
	switch t.Need {
	case "exhausted":
		if t.Retry {
			return "no release could be added. Try again or pick one."
		}
		return "no release could be added. Pick one."
	case "waited-too-long":
		return "its debrid account has been full or paused for too long. Make room there or resume it."
	case "selection-stopped":
		switch {
		case t.Blocked:
			return "the provider blocks its file for now. Ether tries again by itself."
		case t.Retry:
			return "its files could not be chosen on the debrid account. Try again."
		}
		return "its files are still to be chosen on the debrid account. Choose them there or delete the item."
	case "renumbered":
		return "its episode has another number now, and the copy does not fit it. Pick a release for it."
	case "removed-repeatedly":
		return "its copy was gone several times this month, from a debrid account or from Usenet. Ether gets it a copy again once a day at most. Find out why, or stop keeping it."
	case "gone-from-account":
		return "its copy is gone and cannot be put back. Search for another release or pick one."
	case "open-failed":
		return "the release you picked did not open. Pick another one."
	}
	return "it needs you."
}

func keptCount(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// keptName is a title, or a show with its episode, as a person reads it; empty
// without a name.
func keptName(t keep.AlertTitle, names map[core.RatingKey]core.Title) string {
	title := names[t.Key]
	name := textclip.Runes(title.Title, 120)
	if title.Type == core.TypeEpisode || t.Show != 0 {
		show := textclip.Runes(title.ShowTitle, 120)
		if show == "" {
			show = textclip.Runes(names[t.Show].Title, 120)
		}
		if show != "" {
			name = show
			if title.Episode > 0 {
				name = fmt.Sprintf("%s S%02dE%02d", show, title.Season, title.Episode)
			}
		}
	} else if name != "" && title.Year > 0 {
		name = fmt.Sprintf("%s (%d)", name, title.Year)
	}
	if name != "" && t.Version != "" && t.More == 0 {
		name += ", version " + t.Version
	}
	if name != "" && t.More > 0 {
		name += " and " + keptCount(t.More, "more episode", "more episodes")
	}
	return name
}
