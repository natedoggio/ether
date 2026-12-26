package app

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/notify"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestKeptEvent(t *testing.T) {
	film := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Film", Year: 2020}
	episode := core.Title{Key: core.EpisodeKey(3, 1, 4), Type: core.TypeEpisode, Title: "Pilot", ShowTitle: "Show", Season: 1, Episode: 4}
	nameless := core.Title{Key: core.EpisodeKey(5, 1, 2), Type: core.TypeEpisode, Season: 1, Episode: 2}
	bare := core.Title{Key: core.EpisodeKey(6, 1, 2), Type: core.TypeEpisode, Season: 1, Episode: 2}
	other := core.Title{Key: core.ShowKey(5), Type: core.TypeShow, Title: "Other"}
	names := map[core.RatingKey]core.Title{}
	for _, t := range []core.Title{film, episode, nameless, bare, other} {
		names[t.Key] = t
	}
	titles := func(n int, first ...keep.AlertTitle) keep.Alert {
		return keep.Alert{Kind: keep.AlertTitles, Count: n, First: first}
	}
	exhausted := keep.AlertTitle{Key: film.Key, Need: "exhausted"}
	for _, tc := range []struct {
		name           string
		alert          keep.Alert
		service        string
		title, message string
	}{
		{"one", titles(1, exhausted), "", "1 kept title needs you", "Film (2020): no release could be added. Pick one."},
		{"one that can be tried again", titles(1, keep.AlertTitle{Key: film.Key, Need: "exhausted", Retry: true}), "", "1 kept title needs you", "Film (2020): no release could be added. Try again or pick one."},
		{"a blocked file", titles(1, keep.AlertTitle{Key: film.Key, Need: "selection-stopped", Blocked: true}), "", "1 kept title needs you", "Film (2020): the provider blocks its file for now. Ether tries again by itself."},
		{"a selection to make", titles(1, keep.AlertTitle{Key: film.Key, Need: "selection-stopped"}), "", "1 kept title needs you", "Film (2020): its files are still to be chosen on the debrid account. Choose them there or delete the item."},
		{"several", titles(12, exhausted, keep.AlertTitle{Key: episode.Key, Show: core.ShowKey(3), Need: "open-failed", More: 2}, keep.AlertTitle{Key: nameless.Key, Show: other.Key, Need: "renumbered"}), "", "12 kept titles need you",
			"Film (2020): no release could be added. Pick one.\nShow S01E04 and 2 more episodes: the release you picked did not open. Pick another one.\nOther S01E02: its episode has another number now, and the copy does not fit it. Pick a release for it.\nAnd 9 more."},
		{"a further version", titles(1, keep.AlertTitle{Key: film.Key, Need: "new", Version: "uhd"}), "", "1 kept title needs you", "Film (2020), version uhd: it needs you."},
		{"without a name", titles(1, keep.AlertTitle{Key: bare.Key, Need: "exhausted"}), "", "1 kept title needs you", "The kept titles in Ether show what each one needs."},
		{"a need without a text", titles(1, keep.AlertTitle{Key: film.Key, Need: "new"}), "", "1 kept title needs you", "Film (2020): it needs you."},
		{"full account", keep.Alert{Kind: keep.AlertAccount, Count: 1}, "Real-Debrid", "Your Real-Debrid account holds up kept titles",
			"The account has been full or paused for too long. 1 kept title waits for it. Make room there or resume it."},
		{"refusing account", keep.Alert{Kind: keep.AlertAccount, Count: 5, Refused: 3}, "", "Your debrid account holds up kept titles",
			"The account has been full or paused for too long. 2 kept titles wait for it. Make room there or resume it.\nThe account does not let Ether choose the files of 3 kept titles. Check what its API key is allowed to do."},
		{"a list", keep.Alert{Kind: keep.AlertList, Count: 30, List: "The watchlist of Somebody"}, "", "A kept list asks about 30 new titles",
			"The watchlist of Somebody grew suddenly. Ether keeps none of the new titles until you say yes or no in Ether."},
		{"a list without a name", keep.Alert{Kind: keep.AlertList, Count: 21}, "", "A kept list asks about 21 new titles",
			"One of your kept lists grew suddenly. Ether keeps none of the new titles until you say yes or no in Ether."},
		{"what people ask for", keep.Alert{Kind: keep.AlertRequests, Count: 4, First: []keep.AlertTitle{{Key: film.Key}, {Key: bare.Key}, {Key: core.ShowKey(3)}}}, "", "People ask for 4 titles",
			"Film (2020)\nAnd 3 more.\nEther gets nothing until you say yes."},
		{"one without a name", keep.Alert{Kind: keep.AlertRequests, Count: 1, First: []keep.AlertTitle{{Key: bare.Key}}}, "", "People ask for 1 title",
			"Ether gets nothing until you say yes."},
		{"a profile that is gone", keep.Alert{Kind: keep.AlertProfile, Count: 12, Profile: "HD"}, "", "A quality profile of kept titles is not there any more",
			"12 kept titles and shows have the profile HD. Ether keeps the copies and looks for nothing until you choose another profile for them in Ether, under Releases, Profiles."},
		{"frozen account", keep.Alert{Kind: keep.AlertFrozen}, "", "Your debrid account needs you",
			"The account does not list what Ether keeps there, or lists it as failed, in a way that looks like a problem of the account. So Ether replaces nothing yet. Check the account. Ether goes on by itself once the titles are back, or when you confirm in Ether that they are lost."},
	} {
		if e := keptEvent(tc.alert, tc.service, names); e.Kind != "kept.attention" || e.Title != tc.title || e.Message != tc.message {
			t.Errorf("%s: %q\n%s", tc.name, e.Title, e.Message)
		}
	}
	for id, want := range map[string]string{"v_1": "Film (2020), version Phones: it needs you.", "v_2": "Film (2020), version SD: it needs you.", "": "Film (2020): it needs you."} {
		of := nameVersions([]keep.AlertTitle{{Key: film.Key, Need: "new", Version: id}}, map[string]string{"v_1": "Phones"}, func(keep.AlertTitle) string { return "SD" })
		if e := keptEvent(titles(1, of...), "", names); e.Message != want {
			t.Errorf("version %q: %s", id, e.Message)
		}
	}
	long := core.Title{Key: film.Key, Title: strings.Repeat("\u4e16", 9000)}
	if e := keptEvent(titles(1, exhausted), "", map[core.RatingKey]core.Title{film.Key: long}); len(e.Message) > 1000 {
		t.Errorf("a message of %d bytes", len(e.Message))
	}
}

// Flows hear what the owner is told, once it is committed, in the same words.
func TestKeptAttentionForFlows(t *testing.T) {
	bus := events.NewBus(events.BusOptions{Registry: events.NewBuiltinRegistry()})
	defer bus.Close()
	db := store.OpenTest(t)
	a := &App{eventBus: bus, notifications: notify.New(db, notify.Options{Logger: quietLog()})}
	sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventSystemKeptAttention}})
	alert := keep.Alert{Kind: keep.AlertAccount, Count: 2}
	_, sent, err := a.announceKept(t.Context(), alert)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub.C():
		t.Fatal("published before the commit")
	default:
	}
	sent()
	select {
	case env := <-sub.C():
		got, ok := notify.MapEnvelopeToLegacyEvent(env)
		if want := keptEvent(alert, "", nil); !ok || got.Kind != want.Kind || got.Title != want.Title || got.Message != want.Message {
			t.Fatalf("%+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not published")
	}
}

// txBus is a cluster whose bus carries a wake inside a transaction.
type txBus struct {
	cluster.Cluster
	topics []string
}

func (b *txBus) PublishTx(_ context.Context, _ *sql.Tx, topic string, _ []byte) error {
	b.topics = append(b.topics, topic)
	return nil
}

// A server that serves Play and never leads wakes the leader with the warning
// its note makes, in the note's transaction.
func TestSpecialistWakesLeader(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	bus := &txBus{}
	s := keep.NewStore(store.OpenTest(t), nil)
	a := &App{keepRunner: runner.Runner{Store: s, Cluster: bus}}
	a.wakeKeepLeader(ctx)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	k, err := s.Add(ctx, keep.Keep{TitleKey: core.MovieKey(1)}, keep.Reason{Reason: "owner"})
	must(err)
	h, err := s.PutHold(ctx, keep.Hold{Protocol: "usenet", ContentKey: "pre:film"})
	must(err)
	must(s.Bind(ctx, keep.Binding{KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, Revision: 1, HoldID: h.ID, BoundBy: keep.BoundByPick, FilePath: "f"}))
	b, err := s.Bindings(ctx, k.ID)
	must(err)
	note := func(started int64, reason string) int {
		t.Helper()
		bus.topics = nil
		_, err := s.RecordOpen(t.Context(), k.ID, k.TitleKey, b[0].Revision, started, reason)
		must(err)
		return len(bus.topics)
	}
	if n := note(1, "gone"); n != 1 || bus.topics[0] != runner.Topic {
		t.Fatalf("published %q", bus.topics)
	}
	if n := note(2, "refused"); n != 0 {
		t.Fatal("another reason for the same warning woke the leader")
	}
	if n := note(3, ""); n != 1 {
		t.Fatal("the end of the warning did not wake the leader")
	}
	cancel()
}
