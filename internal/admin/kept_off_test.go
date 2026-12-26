package admin_test

import "testing"

// Switched off, nothing can be kept, searched or changed through the API,
// whoever asks. What is kept can still be read, and be let go.
func TestKeptOff(t *testing.T) {
	f := newKeptFixture(t)
	count := func() (n int) {
		if err := f.db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM keep_titles)*100+(SELECT COUNT(*) FROM keep_jobs)`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := f.call(f.read, "GET", "", 200); got["enabled"] != true {
		t.Fatal(got["enabled"])
	}
	key := "/" + f.film.String()
	if got := f.call(f.read, "GET", key, 200); got["enabled"] != true {
		t.Fatal(got)
	}
	f.off = true
	before := count()
	for _, tc := range [][2]string{{"PUT", "/" + f.waiting.String()}, {"PUT", "/9999"}, {"DELETE", key + "/pick"}, {"POST", key + "/pick"}, {"POST", key + "/candidates"}, {"POST", key + "/season-candidates"}, {"POST", key + "/retry"}, {"POST", key + "/search"},
		{"POST", "/confirm-loss"}} {
		for _, token := range []string{"owner", f.manage} {
			if got := f.call(token, tc[0], tc[1], 409); keptCode(got) != "keep_off" {
				t.Errorf("%s %s: %v", tc[0], tc[1], got)
			}
		}
	}
	if got := f.call(f.read, "DELETE", key, 403); keptCode(got) != "admins_forbidden" {
		t.Error(got)
	}
	if after := count(); after != before {
		t.Errorf("%d, was %d", after, before)
	}
	if got := f.call(f.read, "GET", "", 200); got["enabled"] != false || len(got["keeps"].([]any)) != 3 {
		t.Fatal(got)
	}
	if got := f.call("owner", "GET", key+"?details=1", 200); got["enabled"] != false {
		t.Fatal(got)
	}
	if got := f.call("owner", "DELETE", key, 200); got["removed"] != true || got["stillKept"] != false {
		t.Fatal(got)
	}
	if got := f.call(f.read, "GET", "", 200); len(got["keeps"].([]any)) != 2 {
		t.Fatal(got)
	}
}
