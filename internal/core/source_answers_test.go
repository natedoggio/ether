package core

import (
	"context"
	"slices"
	"testing"
	"time"
)

// The first known time counts, whatever else is missing, and whether a turn is near.
func TestAgain(t *testing.T) {
	now := time.Unix(1_900_000_000, 0)
	type part struct {
		how  SourceAnswer
		in   time.Duration
		near bool
	}
	for _, tc := range []struct {
		name  string
		parts []part
		want  time.Duration
		near  bool
	}{
		{"nobody", nil, 0, false},
		{"all answered", []part{{SourceAnswered, 0, false}}, 0, false},
		{"a turn", []part{{SourceAnswered, 0, false}, {SourceHeld, 5 * time.Second, true}}, 5 * time.Second, true},
		{"the first of them", []part{{SourceHeld, time.Hour, false}, {SourceHeld, time.Minute, false}, {SourceRefused, 0, false}}, time.Minute, false},
		{"a turn, and one failed", []part{{SourceHeld, 5 * time.Second, true}, {SourceFailed, 0, false}}, 5 * time.Second, true},
		{"one is paused, nobody knows how long, and one until a time", []part{{SourceHeld, 0, false}, {SourceHeld, time.Hour, false}}, time.Hour, false},
		{"one that was asked and refused", []part{{SourceFailed, time.Hour, false}}, time.Hour, false},
		{"one failed", []part{{SourceFailed, 0, false}}, 0, false},
	} {
		ctx, whole := WithSourceAnswers(context.Background())
		sum, joined := WithSourceAnswers(context.Background())
		for _, p := range tc.parts {
			var until time.Time
			if p.in != 0 {
				until = now.Add(p.in)
			}
			one, answers := WithSourceAnswers(context.Background())
			for _, c := range []context.Context{ctx, one} {
				if NoteSourceAnswer(c, p.how, until); p.near {
					NoteSourceNear(c)
				}
			}
			NoteSourceAnswers(sum, answers)
		}
		for name, a := range map[string]*SourceAnswers{"noted": whole, "joined": joined} {
			at, near := a.Again()
			if at.IsZero() != (tc.want == 0) || tc.want != 0 && !at.Equal(now.Add(tc.want)) || near != tc.near {
				t.Errorf("%s, %s: %v %v", tc.name, name, at, near)
			}
		}
	}
}

// A search for several says for each what its own sources did.
func TestAnswersForAPolicy(t *testing.T) {
	at := time.Unix(1000, 0)
	named := func(id string) *SourcePolicy {
		return NewSourcePolicy(nil, "", &ReleaseSources{Indexers: []string{id}})
	}
	ctx, all := WithSourceAnswers(context.Background())
	for _, s := range []struct {
		id    string
		how   SourceAnswer
		until time.Time
	}{{"a", SourceAnswered, time.Time{}}, {"b", SourceHeld, at}} {
		one, part := WithSourceAnswers(context.Background())
		if NoteSourceAnswer(one, s.how, s.until); s.how != SourceAnswered {
			NoteSourceMissing(one, IndexerSource{ID: s.id, Protocol: ProtocolTorrent})
		}
		NoteSourcePart(ctx, IndexerSource{ID: s.id, Protocol: ProtocolTorrent}, part)
	}
	// It is passed on whole to a search that shares the request.
	ctx, shared := WithSourceAnswers(context.Background())
	NoteSourceAnswers(ctx, all)
	for _, tc := range []struct {
		id       string
		answered bool
		until    time.Time
	}{{"a", true, time.Time{}}, {"b", false, at}, {"c", false, time.Time{}}} {
		own := shared.For(named(tc.id))
		if until, _ := own.Again(); own.Answered() != tc.answered || !until.Equal(tc.until) {
			t.Errorf("%s: answered %v, again at %v", tc.id, own.Answered(), until)
		}
	}
	if until, _ := shared.For(nil).Again(); !shared.For(nil).Answered() || !until.Equal(at) {
		t.Error("whoever may use both has not both")
	}
}

// What a search went without only for the share that lists have is known also in the record that
// one profile has of it, whoever that is for.
func TestSparedForPeople(t *testing.T) {
	kept := WithIndexerPurpose(WithKeptBackground(t.Context()), IndexerPurposeKeep)
	a, b := IndexerSource{ID: "a", Protocol: ProtocolTorrent}, IndexerSource{ID: "b", Protocol: ProtocolTorrent}
	of := func(s IndexerSource) *SourcePolicy {
		return NewSourcePolicy(nil, "", &ReleaseSources{Indexers: []string{s.ID}})
	}
	ctx, all := WithSourceAnswers(WithSearchFor(kept, of(a)))
	for _, s := range []IndexerSource{a, b} { // a for a person, b for a list; neither has any left
		one, part := WithSourceAnswers(kept)
		NoteSourceAnswer(one, SourceHeld, time.Unix(1000, 0), KeepCoverageIndexerShare)
		NoteSourcePart(ctx, s, part)
	}
	for name, got := range map[string]*SourceAnswers{"all": all, "for both": all.For(nil), "again": all.For(nil).For(nil)} {
		if !got.SparedFor(nil) || !got.SparedFor(of(b)) || got.SparedFor(of(a)) {
			t.Errorf("%s: %t, a %t, b %t", name, got.SparedFor(nil), got.SparedFor(of(a)), got.SparedFor(of(b)))
		}
	}
	if own := all.For(of(a)); own.SparedFor(nil) {
		t.Error("whoever may not use it went without it")
	}
}

// Held back is a source that was asked nothing and says when it can be, also in the record
// that one profile has of a search for several.
func TestSourceAnswersHeldBack(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	ctx, all := WithSourceAnswers(t.Context())
	for _, s := range []struct {
		id    string
		how   SourceAnswer
		until time.Time
	}{{"answered", SourceAnswered, time.Time{}}, {"half", SourceFailed, at}, {"failed before", SourceHeld, time.Time{}}, {"later", SourceHeld, at.Add(time.Hour)}, {"paced", SourceHeld, at.Add(time.Minute)}, {"never", SourceRefused, time.Time{}}} {
		one, part := WithSourceAnswers(t.Context())
		NoteSourceAnswer(one, s.how, s.until)
		NoteSourcePart(ctx, IndexerSource{ID: s.id}, part)
	}
	for _, a := range []*SourceAnswers{all, all.For(nil)} {
		if ids, until := a.HeldBack(); !slices.Equal(ids, []string{"later", "paced"}) || !until.Equal(at.Add(time.Minute)) {
			t.Error(ids, until)
		}
	}
}
