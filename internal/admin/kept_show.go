package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/keep"
)

// keptShowKey is the route's key if it is a show's.
func keptShowKey(r *http.Request) (core.RatingKey, bool) {
	k, err := core.ParseRatingKey(r.PathValue("key"))
	return k, err == nil && k > 0 && k.Kind() == core.KindShow
}

// keptShowWrite keeps a show for the caller (PUT) or ends their part in it.
func (h *Handler) keptShowWrite(r *http.Request, p keep.Principal, show core.RatingKey) (any, error) {
	if len(r.URL.Query()) != 0 {
		return nil, errKeptInput
	}
	s, ctx := h.deps.Kept, r.Context()
	if r.Method == http.MethodDelete {
		if !EmptyRequestBody(r) {
			return nil, errKeptInput
		}
		still, err := s.UnkeepShow(ctx, p, show)
		return map[string]any{"removed": true, "stillKept": still}, err
	}
	press, err := keptPress(r)
	if err != nil {
		return nil, err
	}
	k, err := s.PressShow(ctx, p, show, press)
	if errors.Is(err, keep.ErrStale) {
		err = errKeptEdited
	}
	if err != nil {
		return nil, err
	}
	out := map[string]any{"keepId": k.ID, "key": show.String(), "profile": k.Profile, "revision": k.Revision, "policy": keptPolicy(k.Policy)}
	if k.Wish != nil {
		out["wish"] = keptPolicy(*k.Wish)
	}
	return out, nil
}

// keptPress reads what is asked of a show; nil without a body. A wish is the whole
// of it: what it leaves out is as in a preview.
func keptPress(r *http.Request) (*keep.ShowPress, error) {
	if EmptyRequestBody(r) {
		return nil, nil
	}
	var body struct {
		Seasons  json.RawMessage `json:"seasons"`
		Future   *bool           `json:"future"`
		Since    *string         `json:"since"`
		Specials *bool           `json:"specials"`
		Profile  *string         `json:"profile"`
		KeepID   *int64          `json:"keepId"`
		Revision *int64          `json:"revision"`
		Set      string          `json:"set"`
	}
	if decodeJSON(r, &body) != nil || len(body.Set) > 64 || (body.KeepID == nil) != (body.Revision == nil) ||
		body.KeepID != nil && (*body.KeepID < 1 || *body.Revision < 1) {
		return nil, errKeptInput
	}
	press := &keep.ShowPress{Profile: body.Profile, Set: body.Set}
	if body.KeepID != nil {
		press.KeepID, press.Revision = *body.KeepID, *body.Revision
	}
	if body.Seasons == nil && body.Future == nil && body.Since == nil && body.Specials == nil {
		return press, nil
	}
	wish, ok := keptWish(body.Seasons, body.Future, body.Specials)
	if !ok || body.Since != nil && !keptSince(&wish, *body.Since) {
		return nil, errKeptInput
	}
	press.Wish = &wish
	return press, nil
}

// keptWish is how much of a show a body asks for, with what it leaves out as in a preview.
// None of it is no wish.
func keptWish(seasons json.RawMessage, future, specials *bool) (wish keep.Policy, ok bool) {
	wish = keep.Policy{Future: future == nil || *future, Specials: specials != nil && *specials}
	switch string(bytes.TrimSpace(seasons)) {
	case "", `"all"`:
		wish.All = true
	case `"none"`:
		return wish, wish.Future || wish.Specials
	default:
		var chosen []int
		return wish, json.Unmarshal(seasons, &chosen) == nil && keptChosen(&wish, chosen)
	}
	return wish, true
}

// keptSwitch says of one episode of a kept show that it is kept or not, whatever
// the show's policy says (PUT {"kept": false, "id": "tvdb:22"}).
func (h *Handler) keptSwitch(r *http.Request, p keep.Principal) (any, error) {
	show, err := core.ParseRatingKey(r.PathValue("key"))
	if err != nil || show <= 0 {
		return nil, errKeptInput
	}
	if show.Kind() != core.KindShow {
		return nil, errKeptShow
	}
	episode, err := core.ParseRatingKey(r.PathValue("episode"))
	var body struct {
		Kept *bool  `json:"kept"`
		ID   string `json:"id"`
	}
	if err != nil || episode <= 0 || episode.Kind() != core.KindEpisode || len(r.URL.Query()) != 0 || decodeJSON(r, &body) != nil || body.Kept == nil || len(body.ID) > 64 {
		return nil, errKeptInput
	}
	byItself, err := h.deps.Kept.ChooseEpisode(r.Context(), p, show, episode, body.ID, *body.Kept)
	return map[string]any{"kept": *body.Kept, "stillKept": byItself || *body.Kept}, err
}

// keptShow reads one kept show in the form of a title's own read: its one keep has
// what is wanted of it and how far each season has come.
func (h *Handler) keptShow(r *http.Request, p keep.Principal, show core.RatingKey, details bool, e keep.Evidence) (any, error) {
	k, err := h.deps.Kept.Show(r.Context(), p, show, e)
	if err != nil {
		return nil, err
	}
	out := h.keptPage(r, p, keep.Page{Keeps: []keep.Entry{k.Entry}}, details, true)
	if err := h.keptIn(r, p, []keep.Entry{k.Entry}, out); err != nil {
		return nil, err
	}
	entry := out["keeps"].([]any)[0].(map[string]any)
	entry["revision"] = k.Revision
	of := entry["show"].(map[string]any)
	of["policy"], of["complete"], of["counts"], of["seasons"] = keptPolicy(k.Policy), k.Preview.Complete, keptCounts(k.Preview.PreviewCounts), keptSeasons(k.Preview.Seasons)
	if k.Wish != nil {
		of["wish"] = keptPolicy(*k.Wish)
	}
	if !details {
		return out, nil
	}
	by := []any{}
	for _, w := range k.By {
		by = append(by, map[string]any{"userId": w.Person, "wish": keptPolicy(w.Wish)})
	}
	of["by"] = by
	return out, h.keptHistory(r.Context(), p, show, out)
}
