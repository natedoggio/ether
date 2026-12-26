package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/debrid"
)

type accountListing struct{ t *testing.T }

func (f accountListing) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet {
		f.t.Errorf("sent %s %s", r.Method, r.URL.Path)
	}
	body := `{"success":true,"data":[]}`
	switch {
	case strings.HasSuffix(r.URL.Path, "/me"):
		body = `{"success":true,"data":{"email":"me","plan":1}}`
	case strings.HasSuffix(r.URL.Path, "/mylist"):
		body = `{"success":true,"data":[{"id":7,"hash":"abcdef0123456789abcdef0123456789abcdef01","name":"pack","size":43,"created_at":"2026-01-01T00:00:00Z","download_state":"cached","download_present":true,"download_finished":true}]}`
	}
	return &http.Response{Request: r, StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// A new server with a local owner backs up an account with plain requests
// alone, which docs/admin-api.md lists.
func TestDebridAccountBackupByRequests(t *testing.T) {
	a := setupTestAppConfigured(t, false, Options{debridProviderOptions: debrid.ProviderOptions{HTTPClient: &http.Client{Transport: accountListing{t}}}}, nil)
	token := ""
	send := func(method, path, body string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, "http://localhost/ether/api"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1000"
		r.Header.Set("X-Ether-Request", "1")
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	var out struct{ Token, ID, State string }
	read := func(data []byte) {
		t.Helper()
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatalf("%s: %v", data, err)
		}
	}
	const login = `{"username":"keeper","password":"a long test password"}`
	send("POST", "/setup/local", login, http.StatusOK)
	read(send("POST", "/auth/local", login, http.StatusOK))
	token = out.Token
	send("PUT", "/config/debrid", `{"providers":[{"id":"box","name":"Box","kind":"torbox","apiKey":"test-key","enabled":true}]}`, http.StatusOK)
	if got := string(send("GET", "/debrid/accounts", "", http.StatusOK)); !strings.Contains(got, `"id":"box"`) || strings.Contains(got, "noBackup") || strings.Contains(got, "noRestore") {
		t.Fatalf("accounts %s", got)
	}
	read(send("POST", "/debrid/backups", `{"account":"box"}`, http.StatusCreated))
	if got := string(send("GET", "/debrid/backups/"+out.ID, "", http.StatusOK)); !strings.Contains(got, `"hash":"abcdef0123456789abcdef0123456789abcdef01"`) {
		t.Fatalf("backup %s", got)
	}
	if read(send("GET", "/debrid/restore", "", http.StatusOK)); out.State != "none" {
		t.Fatalf("restore %+v", out)
	}
}
