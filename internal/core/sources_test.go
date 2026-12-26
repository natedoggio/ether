package core

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"strings"
	"testing"
)

// A search is remembered by its encoded request, with who may serve it.
func TestSourcePolicyIsPartOfAnEncodedRequest(t *testing.T) {
	seen := map[string]string{}
	for _, p := range []*SourcePolicy{
		nil,
		NewSourcePolicy(nil, "", &ReleaseSources{From: SourcesDebrid}),
		NewSourcePolicy(nil, "", &ReleaseSources{Indexers: []string{"a"}}),
	} {
		var b bytes.Buffer
		if err := gob.NewEncoder(&b).Encode(SearchRequest{Title: "Film", Sources: p}); err != nil {
			t.Fatalf("%q: %v", p.Key(), err)
		}
		encoded := b.String()
		var read SearchRequest
		if err := gob.NewDecoder(&b).Decode(&read); err != nil || read.Sources.Key() != p.Key() || p != nil && read.Sources.MayServe(IndexerSource{ID: "a"}) {
			t.Errorf("%q is read as %+v, %v", p.Key(), read.Sources, err)
		}
		if other, ok := seen[encoded]; ok {
			t.Errorf("%q is encoded like %q", p.Key(), other)
		}
		seen[encoded] = p.Key()
	}
}

// A profile that leaves nothing out is the one it was before it could, whatever is
// written; what it leaves out makes another one of it.
func TestSelectionKeyKnowsSources(t *testing.T) {
	key := func(s *ReleaseSources) string { return QualityProfile{Name: "4K", Sources: s}.ComputeSelectionKey() }
	if none := key(nil); key(&ReleaseSources{}) != none || key(&ReleaseSources{Indexers: []string{}}) != none ||
		key(&ReleaseSources{From: SourcesUsenet}) == none || key(&ReleaseSources{Indexers: []string{"a"}}) == none {
		t.Error("the key does not go by what is left out")
	}
	if raw, err := json.Marshal(QualityProfile{Name: "4K"}); err != nil || strings.Contains(string(raw), "sources") {
		t.Errorf("a profile without sources is written as %s, %v", raw, err)
	}
}

// Whoever may ask all that another may never leaves out a source that this one asks.
func TestAsksAllOf(t *testing.T) {
	limit := func(from string, ids ...string) *SourcePolicy {
		return NewSourcePolicy(nil, "", &ReleaseSources{From: from, Indexers: ids})
	}
	rule := func(id string) *SourcePolicy {
		return NewSourcePolicy(func(s IndexerSource) bool { return s.ID == id }, "not "+id)
	}
	policies := map[string]*SourcePolicy{"all": nil, "a": limit("", "a"), "a b": limit("", "a", "b"), "b c": limit("", "b", "c"), "debrid": limit(SourcesDebrid),
		"Usenet": limit(SourcesUsenet), "debrid from a b": limit(SourcesDebrid, "a", "b"), "not a": rule("a"),
		"a or debrid": OneOfSourcePolicies(limit("", "a"), limit(SourcesDebrid)), "all or a": OneOfSourcePolicies(nil, limit("", "a")),
		"a or b": OneOfSourcePolicies(limit("", "a"), limit("", "b")), "debrid from a, or b": OneOfSourcePolicies(limit(SourcesDebrid, "a"), limit("", "b")),
		"a b, and debrid": NewSourcePolicy(nil, "", &ReleaseSources{Indexers: []string{"a", "b"}}, &ReleaseSources{From: SourcesDebrid})}
	var sources []IndexerSource
	for _, id := range []string{"a", "b", "c", "d"} {
		for _, protocol := range []string{ProtocolTorrent, ProtocolUsenet} {
			for _, only := range []bool{false, true} {
				sources = append(sources, IndexerSource{ID: id, Protocol: protocol, OnlyChosen: only}, IndexerSource{ID: id, Protocol: protocol, OnlyChosen: only, AddOn: true}, IndexerSource{ID: id, Protocol: protocol, OnlyChosen: only, AddOn: true, NZBs: true})
			}
		}
	}
	for pn, p := range policies {
		for qn, q := range policies {
			if !p.AsksAllOf(q) {
				continue
			}
			for _, s := range sources {
				if q.MayAsk(s) && !p.MayAsk(s) {
					t.Errorf("%s does not ask %+v, that %s asks", pn, s, qn)
				}
			}
		}
	}
	for _, yes := range [][2]string{{"a b", "a"}, {"a b", "debrid from a b"}, {"a or debrid", "a"}, {"all or a", "a"}, {"a b, and debrid", "debrid from a b"}, {"a b", "a b, and debrid"}, {"a or b", "a b"}, {"a or b", "debrid from a b"}, {"a or b", "a b, and debrid"}, {"debrid from a, or b", "debrid from a b"}} {
		if !policies[yes[0]].AsksAllOf(policies[yes[1]]) {
			t.Errorf("%s asks not all of %s", yes[0], yes[1])
		}
	}
}

// No name of an indexer reads as others in a key, so that a search for two asks for both.
func TestKeysOfOddNames(t *testing.T) {
	one := func(ids ...string) *SourcePolicy { return NewSourcePolicy(nil, "", &ReleaseSources{Indexers: ids}) }
	for _, odd := range []string{"a,b", "a),(b", `a","b`, "a|b", "a]", `"a"`} {
		p, q := one(odd), one("a", "b")
		both := OneOfSourcePolicies(p, q)
		if p.Key() == q.Key() || p.Key() == one("a").Key() || p.Covers(q) || q.AsksAllOf(p) {
			t.Errorf("%s reads as %s", p.Key(), q.Key())
		}
		for _, id := range []string{odd, "a", "b"} {
			if !both.MayServe(IndexerSource{ID: id, Protocol: ProtocolTorrent}) {
				t.Errorf("a search for %s and %s does not ask %s", p.Key(), q.Key(), id)
			}
		}
	}
	if key := one("a", "b").Key(); key != "(a,b)" {
		t.Errorf("plain names have the key %s", key)
	}
}
