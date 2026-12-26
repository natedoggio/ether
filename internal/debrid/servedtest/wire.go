package servedtest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// Wire are o with the real client of the kind, whose requests get what the script says in the
// words of the service, as the client has them. Every request that Keep has no business with
// fails the test.
func (f *Service) Wire(o debrid.Options) debrid.Options {
	o.ProviderOptions.HTTPClient = &http.Client{Transport: wire{f}}
	return o
}

type wire struct{ *Service }

var infoHash = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (w wire) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	what, answer := "", any(nil)
	switch w.kind {
	case config.DebridPremiumize:
		what, answer = w.premiumize(r, body)
	case config.DebridDebridge:
		what, answer = w.debridge(r, body)
	case config.DebridEasyDebrid:
		what, answer = w.easydebrid(r, body)
	}
	if what == "" {
		w.t.Errorf("%s was sent %s %s", w.kind, r.Method, r.URL.Path)
		return nil, context.Canceled
	}
	w.Reads[what]++
	status := http.StatusOK
	switch raw, ok := answer.(string); {
	case w.Down != nil:
		status, answer = http.StatusBadGateway, map[string]any{}
	case ok: // as it is
		return reply(r, status, raw), nil
	}
	data, _ := json.Marshal(answer)
	return reply(r, status, string(data)), nil
}

func reply(r *http.Request, status int, body string) *http.Response {
	return &http.Response{Request: r, StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}
}

// hash is the hash of a magnet, "" of one that names more than that.
func (w wire) hash(magnet string) string {
	hash, ok := strings.CutPrefix(magnet, "magnet:?xt=urn:btih:")
	if !ok || !infoHash.MatchString(hash) {
		w.t.Errorf("it was sent %q", magnet)
		return ""
	}
	return hash
}

func (w wire) says(hash string) *bool {
	if is, known := w.Says(hash); known {
		return &is
	}
	return nil
}

func (w wire) link(hash string, f debrid.File) string {
	if w.NoLink != nil {
		return ""
	}
	return "https://media.example/" + hash + "/" + f.Path
}

func (w wire) premiumize(r *http.Request, body []byte) (string, any) {
	form, _ := url.ParseQuery(string(body))
	switch r.Method + " " + r.URL.Path {
	case "GET /account/info":
		until := int64(0)
		if !w.Lapsed {
			until = w.NowForLinks().Unix() + 86400
		}
		return "account", map[string]any{"status": "success", "customer_id": w.User, "premium_until": until}
	case "GET /cache/check":
		hashes := r.URL.Query()["items[]"]
		w.Questions = append(w.Questions, hashes)
		out := make([]*bool, len(hashes))
		for i, hash := range hashes {
			out[i] = w.says(hash)
		}
		return "cached", map[string]any{"status": "success", "response": out}
	case "POST /transfer/directdl":
		hash := w.hash(form.Get("src"))
		if is := w.says(hash); is != nil && !*is {
			return "files", map[string]any{"status": "error", "message": "content not in cache"}
		}
		content := []map[string]any{}
		for _, f := range w.Files[hash] {
			content = append(content, map[string]any{"path": f.Path, "size": f.Size, "link": w.link(hash, f)})
		}
		return "files", map[string]any{"status": "success", "content": content}
	}
	return "", nil
}

func (w wire) easydebrid(r *http.Request, body []byte) (string, any) {
	var ask struct {
		URLs []string `json:"urls"`
		URL  string   `json:"url"`
	}
	_ = json.Unmarshal(body, &ask)
	var hashes []string
	for _, magnet := range ask.URLs {
		hashes = append(hashes, w.hash(magnet))
	}
	path := func(f debrid.File) (folder []string, name string) {
		parts := strings.Split(f.Path, "/")
		return parts[:len(parts)-1], parts[len(parts)-1]
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /user/details":
		until := w.NowForLinks().AddDate(0, 1, 0)
		if w.Lapsed {
			until = w.NowForLinks().AddDate(0, -1, 0)
		}
		return "account", map[string]any{"id": w.User, "paid_until": until.UTC().Format(time.DateOnly)}
	case "POST /link/lookup":
		w.Questions = append(w.Questions, hashes)
		out := make([]*bool, len(hashes))
		for i, hash := range hashes {
			out[i] = w.says(hash)
		}
		return "cached", map[string]any{"cached": out}
	case "POST /link/lookupdetails":
		out := make([]map[string]any, len(hashes))
		for i, hash := range hashes {
			files := []map[string]any{}
			for _, f := range w.Files[hash] {
				folder, name := path(f)
				files = append(files, map[string]any{"name": name, "folder": strings.Join(folder, "/"), "size": f.Size})
			}
			out[i] = map[string]any{"cached": w.says(hash), "files": files}
		}
		return "files", map[string]any{"result": out}
	case "POST /link/generate":
		hash, files := w.hash(ask.URL), []map[string]any{}
		for _, f := range w.Files[hash] {
			if link := w.link(hash, f); link != "" {
				folder, name := path(f)
				files = append(files, map[string]any{"filename": name, "directory": folder, "size": f.Size, "url": link})
			}
		}
		return "link", map[string]any{"files": files}
	}
	return "", nil
}

// debridge asks one endpoint for both what is cached and its files.
func (w wire) debridge(r *http.Request, body []byte) (string, any) {
	var ask struct {
		Items []string `json:"items"`
		Src   string   `json:"src"`
	}
	_ = json.Unmarshal(body, &ask)
	files := func(hash string, links bool) []map[string]any {
		out := []map[string]any{}
		for _, f := range w.Files[hash] {
			row := map[string]any{"path": f.Path, "size": f.Size}
			if links {
				row["link"] = w.link(hash, f)
			}
			out = append(out, row)
		}
		return out
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/account":
		used := 0.5
		if w.Lapsed {
			used = 1 // all of the month's bytes
		}
		return "account", map[string]any{"username": w.User, "byte_cap_per_month": 1000, "limit_used": used, "byo_upstreams": []map[string]any{{"label": "one", "enabled": true}}}
	case "POST /v1/cache/check":
		w.Questions = append(w.Questions, ask.Items)
		out := make([]map[string]any, len(ask.Items))
		for i, hash := range ask.Items {
			out[i] = map[string]any{"item": hash, "cached": w.says(hash)}
			if is := w.says(hash); is != nil && *is {
				out[i]["files"] = files(hash, false)
			} else if is == nil {
				out[i]["cached"], out[i]["degraded"] = false, true // an account behind it did not say
			}
		}
		return "cached", map[string]any{"results": out}
	case "POST /v1/streams":
		if w.NoLink != nil {
			return "stream", map[string]any{"transient": true, "transient_reason": "not_cached_slate"}
		}
		return "stream", map[string]any{"files": files(w.hash(ask.Src), true), "ttl_seconds": 14400}
	}
	return "", nil
}
