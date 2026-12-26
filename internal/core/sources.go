package core

import (
	"slices"
	"strconv"
	"strings"
)

// ReleaseSources says where releases may come from. A quality profile has it for
// everything that uses the profile, and Keep has it for the copies it takes. It
// rules what is searched for and fetched, never what is there already.
type ReleaseSources struct {
	// From is SourcesDebrid, SourcesUsenet, or empty for both.
	From string `json:"from,omitempty"`
	// Indexers are the ids of the only indexers that may serve; empty is all of
	// them. An id stays when its indexer is deleted, so that nothing serves by it
	// instead of everything.
	Indexers []string `json:"indexers,omitempty"`
}

// The values of ReleaseSources.From.
const (
	SourcesDebrid = "debrid"
	SourcesUsenet = "usenet"
)

// Limits reports whether r leaves anything out.
func (r *ReleaseSources) Limits() bool { return r != nil && (r.From != "" || len(r.Indexers) > 0) }

// Clone returns a copy that shares nothing with r.
func (r *ReleaseSources) Clone() *ReleaseSources {
	if r == nil {
		return nil
	}
	return &ReleaseSources{From: r.From, Indexers: slices.Clone(r.Indexers)}
}

// takes reports whether r takes what s lists, whichever indexer that is.
func (r ReleaseSources) takes(s IndexerSource) bool {
	switch r.From {
	case SourcesUsenet:
		return s.Protocol == ProtocolUsenet
	case SourcesDebrid:
		// Films of an IPTV provider are neither.
		return s.Protocol != ProtocolUsenet && s.ID != XtreamVODIndexerID
	}
	return true
}

// IndexerSource is an indexer and the protocol of what it lists.
type IndexerSource struct {
	ID, Name, Protocol string
	// OnlyChosen marks an indexer that serves only where it is named
	// (config.Indexer.OnlyWhereChosen).
	OnlyChosen bool
	// AddOn marks an add-on or a plugin. It can list torrents, links and NZBs
	// whatever Protocol says; NZBs marks one that declares that it lists NZBs.
	AddOn, NZBs bool
}

// SourcePolicy answers who may serve a search (MayServe). A nil policy is that of
// whoever chose nothing. A policy does not change once it is made.
type SourcePolicy struct {
	limits  []ReleaseSources
	refuses func(IndexerSource) bool
	oneOf   []*SourcePolicy
	key     string
}

// NewSourcePolicy is the policy of all these limits together. refuses says what
// release rules leave out and rules names those rules; nil for none. It returns
// nil where nothing is left out.
func NewSourcePolicy(refuses func(IndexerSource) bool, rules string, limits ...*ReleaseSources) *SourcePolicy {
	p := &SourcePolicy{refuses: refuses}
	var key []string
	for _, l := range limits {
		if !l.Limits() {
			continue
		}
		c := *l.Clone()
		slices.Sort(c.Indexers)
		c.Indexers = slices.Compact(c.Indexers)
		p.limits = append(p.limits, c)
		ids := make([]string, len(c.Indexers))
		for i, id := range c.Indexers {
			ids[i] = keyPart(id)
		}
		key = append(key, c.From+"("+strings.Join(ids, ",")+")")
	}
	if refuses != nil {
		key = append(key, rules)
	} else if len(p.limits) == 0 {
		return nil
	}
	p.key = strings.Join(key, "&")
	return p
}

// keyPart is s as a part of a key: quoted if it has a sign that parts keys, so that no name
// reads as several.
func keyPart(s string) string {
	if strings.ContainsAny(s, "\",()&|[]") {
		return strconv.Quote(s)
	}
	return s
}

// OneOfSourcePolicies is the policy of one search made for several: a source
// serves if one of them may use it. What it finds is judged for each by its own.
func OneOfSourcePolicies(policies ...*SourcePolicy) *SourcePolicy {
	var of []*SourcePolicy
	for _, p := range policies {
		if !slices.ContainsFunc(of, func(q *SourcePolicy) bool { return q.Key() == p.Key() }) {
			of = append(of, p)
		}
	}
	switch {
	case len(of) == 0:
		return nil
	case len(of) == 1:
		return of[0]
	case slices.Contains(of, nil) && !slices.ContainsFunc(of, (*SourcePolicy).names):
		return nil // whoever chose nothing may use all that the others may
	}
	slices.SortFunc(of, func(a, b *SourcePolicy) int { return strings.Compare(a.Key(), b.Key()) })
	keys := make([]string, len(of))
	for i, p := range of {
		keys[i] = p.Key()
	}
	return &SourcePolicy{oneOf: of, key: "one of [" + strings.Join(keys, "|") + "]"}
}

// Key is the same for policies that let the same sources serve, and empty for one
// that leaves nothing out.
func (p *SourcePolicy) Key() string {
	if p == nil {
		return ""
	}
	return p.key
}

// each is a policy for every indexer that p names, that is p for this one alone; none if p
// names nobody.
func (p *SourcePolicy) each() (out []*SourcePolicy) {
	i := slices.IndexFunc(p.limits, func(l ReleaseSources) bool { return len(l.Indexers) > 0 })
	if i < 0 {
		return nil
	}
	for _, id := range p.limits[i].Indexers {
		one := &SourcePolicy{refuses: p.refuses, key: p.key + "&" + keyPart(id)}
		for _, l := range p.limits {
			if len(l.Indexers) > 0 {
				l.Indexers = []string{id}
			}
			one.limits = append(one.limits, l)
		}
		out = append(out, one)
	}
	return out
}

// GobEncode writes Key: what is remembered of a search by its encoded request (a
// version menu, a ranking) differs with who may serve it.
func (p *SourcePolicy) GobEncode() ([]byte, error) { return []byte(p.Key()), nil }

// GobDecode reads what GobEncode wrote. The rules are not in it, so that nobody may
// serve by what it makes.
func (p *SourcePolicy) GobDecode(key []byte) error {
	*p = SourcePolicy{key: string(key), refuses: func(IndexerSource) bool { return true }}
	return nil
}

// names reports whether p names indexers.
func (p *SourcePolicy) names() bool {
	return p != nil && (slices.ContainsFunc(p.oneOf, (*SourcePolicy).names) ||
		slices.ContainsFunc(p.limits, func(l ReleaseSources) bool { return len(l.Indexers) > 0 }))
}

// MayServe is the one rule for who may serve: a source that every limit takes and
// no release rule leaves out; and one that serves only where it is named, if it is.
func (p *SourcePolicy) MayServe(s IndexerSource) bool {
	if p == nil {
		return !s.OnlyChosen
	}
	if len(p.oneOf) > 0 {
		return slices.ContainsFunc(p.oneOf, func(q *SourcePolicy) bool { return q.MayServe(s) })
	}
	named := false
	for _, l := range p.limits {
		if !l.takes(s) || len(l.Indexers) > 0 && !slices.Contains(l.Indexers, s.ID) {
			return false
		}
		named = named || len(l.Indexers) > 0
	}
	return (named || !s.OnlyChosen) && (p.refuses == nil || !p.refuses(s))
}

// MayAsk reports whether to ask s at all: whether anything it can list may serve.
// Nobody knows of an add-on whether it lists NZBs unless it says so. Where only
// Usenet may serve it is asked if it does, or if it is named.
func (p *SourcePolicy) MayAsk(s IndexerSource) bool {
	if !s.AddOn {
		return p.MayServe(s)
	}
	if p != nil && len(p.oneOf) > 0 {
		return slices.ContainsFunc(p.oneOf, func(q *SourcePolicy) bool { return q.MayAsk(s) })
	}
	for _, protocol := range []string{ProtocolTorrent, ProtocolHTTP, ProtocolUsenet} {
		s.Protocol = protocol
		guess := protocol == ProtocolUsenet && !s.NZBs && !p.names() && !p.Takes(ProtocolTorrent)
		if !guess && p.MayServe(s) {
			return true
		}
	}
	return false
}

// Takes reports whether p takes a copy that is there already, wherever it came
// from: one from debrid or one from Usenet.
func (p *SourcePolicy) Takes(protocol string) bool {
	if p == nil {
		return true
	}
	if len(p.oneOf) > 0 {
		return slices.ContainsFunc(p.oneOf, func(q *SourcePolicy) bool { return q.Takes(protocol) })
	}
	return !slices.ContainsFunc(p.limits, func(l ReleaseSources) bool { return !l.takes(IndexerSource{Protocol: protocol}) })
}

// Take returns the rows of source s that p lets serve.
func (p *SourcePolicy) Take(s IndexerSource, rows []Release) []Release {
	out := func(r Release) bool {
		s.Protocol = r.Protocol
		return !r.GrantedLocalFile() && !p.MayServe(s)
	}
	if !slices.ContainsFunc(rows, out) {
		return rows
	}
	return slices.DeleteFunc(slices.Clone(rows), out)
}

// Covers reports whether a search under p asked all that one under q asks, so that
// its answer serves q once q has judged the rows. It does not find every such pair:
// where it says no, q asks for itself.
func (p *SourcePolicy) Covers(q *SourcePolicy) bool {
	switch {
	case p.Key() == q.Key():
		return true
	case q != nil && len(q.oneOf) > 0:
		return !slices.ContainsFunc(q.oneOf, func(o *SourcePolicy) bool { return !p.Covers(o) })
	case p == nil:
		return !q.names() // an indexer that is named may serve nobody else
	}
	return slices.ContainsFunc(p.oneOf, func(o *SourcePolicy) bool { return o.Covers(q) })
}

// AsksAllOf is Covers that also compares what the two name: one that may use two
// indexers asks all that one asks which may use the first.
func (p *SourcePolicy) AsksAllOf(q *SourcePolicy) bool {
	switch {
	case p.Covers(q):
		return true
	case p == nil || q == nil:
		return false
	case len(q.oneOf) > 0:
		return !slices.ContainsFunc(q.oneOf, func(o *SourcePolicy) bool { return !p.AsksAllOf(o) })
	case len(p.oneOf) > 0:
		if slices.ContainsFunc(p.oneOf, func(o *SourcePolicy) bool { return o.AsksAllOf(q) }) {
			return true
		}
		// Or each indexer that q names is asked by one of them.
		of := q.each()
		return len(of) > 0 && !slices.ContainsFunc(of, func(one *SourcePolicy) bool {
			return !slices.ContainsFunc(p.oneOf, func(o *SourcePolicy) bool { return o.AsksAllOf(one) })
		})
	case p.refuses != nil || q.names() && !p.names():
		return false
	}
	// Each limit of p has one of q that is as narrow.
	return !slices.ContainsFunc(p.limits, func(wide ReleaseSources) bool {
		return !slices.ContainsFunc(q.limits, func(l ReleaseSources) bool {
			return (wide.From == "" || wide.From == l.From) && (len(wide.Indexers) == 0 || len(l.Indexers) > 0 &&
				!slices.ContainsFunc(l.Indexers, func(id string) bool { return !slices.Contains(wide.Indexers, id) }))
		})
	})
}
