package keep

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// ShowPolicy is what is stored of a kept show (keep_titles.monitor): what of
// it is kept, and how its episodes may be got. The second part does not decide
// which episodes are kept.
type ShowPolicy struct {
	Policy
	Feeds bool // releases the feeds bring are taken
	Auto  bool // something starts without a press at all
}

// DefaultShowPolicy is what a plain Keep press asks for: every season and what
// is still to come, no specials.
func DefaultShowPolicy(now time.Time) ShowPolicy {
	return ShowPolicy{Policy: Policy{All: true, Future: true, Since: now}, Feeds: true, Auto: true}
}

type storedPolicy struct {
	Seasons  json.RawMessage `json:"seasons"` // "all", or season numbers
	Future   bool            `json:"future"`
	Since    int64           `json:"since,omitempty"` // unix milliseconds
	Specials bool            `json:"specials,omitempty"`
	Feeds    *bool           `json:"feeds,omitempty"` // absent: yes
	Auto     *bool           `json:"auto,omitempty"`  // absent: yes
}

// clean is p in the one form it is stored and compared in.
func (p Policy) clean() Policy {
	if p.All {
		p.Seasons = nil
	} else {
		p.Seasons = slices.Clone(p.Seasons)
		slices.Sort(p.Seasons)
		p.Seasons = slices.DeleteFunc(slices.Compact(p.Seasons), func(n int) bool { return n <= 0 })
	}
	if !p.Future {
		p.Since = time.Time{}
	}
	return p
}

func (p ShowPolicy) MarshalJSON() ([]byte, error) {
	out, err := p.stored()
	if err != nil {
		return nil, err
	}
	out.Feeds, out.Auto = &p.Feeds, &p.Auto
	return json.Marshal(out)
}

func (p Policy) stored() (storedPolicy, error) {
	c := p.clean()
	out := storedPolicy{Seasons: json.RawMessage(`"all"`), Future: c.Future, Since: ms(c.Since), Specials: c.Specials}
	if c.All {
		return out, nil
	}
	seasons, err := json.Marshal(append([]int{}, c.Seasons...))
	out.Seasons = seasons
	return out, err
}

func (p *ShowPolicy) UnmarshalJSON(data []byte) error {
	var in storedPolicy
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	out := ShowPolicy{Policy: Policy{Future: in.Future, Since: fromMS(in.Since), Specials: in.Specials}, Feeds: in.Feeds == nil || *in.Feeds, Auto: in.Auto == nil || *in.Auto}
	if string(in.Seasons) == `"all"` {
		out.All = true
	} else if err := json.Unmarshal(in.Seasons, &out.Seasons); err != nil {
		return fmt.Errorf("keep: a show's seasons: %w", err)
	}
	out.Policy = out.clean()
	*p = out
	return nil
}

// widened is p with what q keeps as well: a press adds and never takes away.
func (p Policy) widened(q Policy) Policy {
	since := q.Since
	if p.Future && (!q.Future || p.Since.Before(q.Since)) {
		since = p.Since
	}
	return Policy{All: p.All || q.All, Seasons: append(slices.Clone(p.Seasons), q.Seasons...), Future: p.Future || q.Future, Since: since, Specials: p.Specials || q.Specials}.clean()
}

// narrows reports whether q takes away something p kept: a season, all of
// them, what is to come, the specials, or a part of what is new. Whoever keeps
// every season keeps what is to come, whatever else is said.
func (p Policy) narrows(q Policy) bool {
	p, q = p.clean(), q.clean()
	return p.All && !q.All || slices.ContainsFunc(p.Seasons, func(n int) bool { return !q.chooses(n) }) ||
		p.Specials && !q.Specials || p.Future && !q.All && (!q.Future || q.Since.After(p.Since))
}

// adds reports whether p keeps something of a season that q did not: the whole of it,
// or more of what is new. A season that q kept as a whole gets nothing by p.
func (p Policy) adds(q Policy, season int) bool {
	return !q.chooses(season) && (p.chooses(season) || season > 0 && p.Future && (!q.Future || p.Since.Before(q.Since)))
}
