package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const queueHTML = `<h3>this page is updated every 15 minutes, last updated: 2026-12-31 21:05:37 UTC</h3><h3>cycle time: 12.4 days</h3><table><tbody>
<tr>
 <td>5535</td>
 <td>kubexporter</td>
 <td>0.10.8 0.11.1 https://github.com/bakito/kubexporter/releases</td>
</tr>
<tr>
 <td>5535</td>
 <td>kubexporter</td>
 <td>0 1</td>
</tr>
<tr>
 <td>28400</td>
 <td>zzz</td>
 <td>0 1</td>
</tr></tbody></table>`

const head = "Running nixpkgs-update (https://example) with UPDATE_INFO: kubexporter 0 -> 1\nattrpath: kubexporter\n"

var logs = map[string]string{
	"2026-10-27": head + "Update 0.9.1 -> 0.10.6 in package.nix\ngo: go.mod requires go >= 1.27.2 (running go 1.26.10; GOTOOLCHAIN=local)\nThe update script for kubexporter-0.9.1 failed with exit code 1\n",
	"2026-11-07": head + "-  version = \"0.9.1\";\n+  version = \"0.10.8\";\nSuccessfully finished processing\nhttps://api.github.com/repos/NixOS/nixpkgs/pulls/584505\n",
	"2026-12-21": head + "UPDATED kubexporter-0.10.8\nThe diff was empty after rewrites.\n",
}

func fake(t *testing.T, ghDown bool) *App {
	t.Helper()
	return fakeWith(t, ghDown, nil)
}

// fakeWith lets a test answer a request itself: pre returns true when it did.
func fakeWith(t *testing.T, ghDown bool, pre func(http.ResponseWriter, *http.Request) bool) *App {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if pre != nil && pre(w, r) {
			return
		}
		if ghDown && (strings.HasPrefix(p, "/repos") || strings.HasPrefix(p, "/search")) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case p == "/~supervisor/queue.html":
			fmt.Fprint(w, queueHTML)
		case p == "/kubexporter/":
			fmt.Fprint(w, `<pre><a href="../">../</a>
<a href="2026-10-27.log">2026-10-27.log</a>      27-Oct-2026 01:57     3619
<a href="2026-11-07.log">2026-11-07.log</a>      07-Nov-2026 14:12     5768
<a href="2026-12-21.log">2026-12-21.log</a>      21-Dec-2026 22:18      986</pre>`)
		case strings.HasSuffix(p, ".log"):
			fmt.Fprint(w, logs[strings.TrimSuffix(strings.TrimPrefix(p, "/kubexporter/"), ".log")])
		case strings.Contains(p, "matching-refs"):
			fmt.Fprint(
				w,
				`[{"ref":"refs/heads/nixos-25.11"},{"ref":"refs/heads/nixos-26.05"},{"ref":"refs/heads/nixos-26.11"},{"ref":"refs/heads/nixos-26.11-small"},{"ref":"refs/heads/nixos-unstable"}]`,
			)
		case strings.HasSuffix(p, "/pkgs/by-name/ku/kubexporter/package.nix"):
			v := "0.10.8"
			if r.URL.Query().Get("ref") == "nixos-26.05" {
				v = "0.8.4"
			}
			nix := fmt.Sprintf("version = %q; owner = \"bakito\"; repo = \"kubexporter\";", v)
			fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(nix)))
		case strings.HasSuffix(p, "/releases/latest"):
			fmt.Fprint(
				w,
				`{"tag_name":"v0.11.1","published_at":"2026-12-24T10:00:00Z","html_url":"https://github.com/bakito/kubexporter/releases/tag/v0.11.1"}`,
			)
		case p == "/search/issues":
			fmt.Fprint(
				w,
				`{"items":[{"number":584505,"title":"kubexporter: 0.9.1 -> 0.10.8","state":"closed","html_url":"https://github.com/NixOS/nixpkgs/pull/584505","created_at":"2026-11-07T14:12:00Z","user":{"login":"r-ryantm"},"pull_request":{"merged_at":"2026-11-09T09:00:00Z"}}]}`,
			)
		case p == "/api/latestbuilds":
			fmt.Fprint(w, `[{"id":1,"nixname":"kubexporter-0.10.8","buildstatus":0,"timestamp":1798000000}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	a, err := newApp("", srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	a.logs, a.hydra = srv.URL, srv.URL
	return a
}

func states(s *Status) string {
	var o []string
	for _, x := range s.Stages {
		o = append(o, x.State)
	}
	return strings.Join(o, ",") // no spaces: dupword would flag repeated states
}

func TestQueuedUpdate(t *testing.T) {
	s := fake(t, false).status(context.Background(), "kubexporter")
	if got := states(s); got != "done,active,pending,pending,pending" {
		t.Fatalf("stages %q", got)
	}
	if s.Target != "0.11.1" || s.Master != "0.10.8" || s.Stages[1].Text != "Position 5535 of 28400" {
		t.Fatalf("%+v", s.Stages)
	}
	want := []string{"failed", "pr", "current"}
	for i, r := range s.Runs {
		if r.Outcome != want[i] {
			t.Errorf("run %s: %s, want %s", r.Date, r.Outcome, want[i])
		}
	}
	if s.Runs[1].PR != 584505 || s.Runs[0].New != "0.10.6" || !strings.Contains(s.Runs[0].Reason, "1.27.2") {
		t.Errorf("runs %+v", s.Runs)
	}
	if n := len(s.Channels); n != 6 || s.Channels[4].Name != "nixos-26.11" || s.Channels[5].Version != "0.8.4" {
		t.Errorf("channels %+v", s.Channels)
	}
	if s.NextRun.Format("2006-01-02") != "2027-01-03" {
		t.Errorf("next %v", s.NextRun)
	}
	if len(s.Errors) != 0 {
		t.Errorf("errors %v", s.Errors)
	}
}

func TestGitHubDown(t *testing.T) {
	s := fake(t, true).status(context.Background(), "kubexporter")
	if s.Target != "0.11.1" || s.Errors["prs"] == "" || s.Stages[3].State != "unknown" || s.Stages[4].State != "unknown" {
		t.Fatalf("%q %v %+v", s.Target, s.Errors, s.Stages)
	}
}

func TestLaterStages(t *testing.T) {
	m := time.Now()
	mk := func(master, unstable, state string) *Status {
		pr := PR{Number: 1, Title: "kubexporter: 0.10.8 -> 0.11.1", State: state}
		if state == "merged" {
			pr.Merged = &m
		}
		s := &Status{
			Master:  master,
			Checked: m,
			Release: &Release{Version: "0.11.1"},
			Errors:  map[string]string{},
			PRs:     []PR{pr},
			Runs:    []Run{{New: "0.11.1", Outcome: "pr", PR: 1, Time: m}},
			Channels: []Channel{
				{Name: "master", Version: master},
				{Name: "nixos-unstable", Version: unstable},
				{Name: "nixos-26.05", Version: "0.8.4"},
			},
		}
		derive(s)
		return s
	}
	for _, c := range [][4]string{
		{"0.10.8", "0.10.8", "open", "done,done,done,active,pending"},
		{"0.10.8", "0.10.8", "closed", "done,done,done,failed,pending"},
		{"0.11.1", "0.10.8", "merged", "done,done,done,done,active"},
		{"0.11.1", "0.11.1", "merged", "done,done,done,done,done"},
	} {
		if got := states(mk(c[0], c[1], c[2])); got != c[3] {
			t.Errorf("%v: got %q", c, got)
		}
	}
}

func TestCmpVer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		w    int
	}{
		{"0.10.8", "0.9.1", 1},
		{"0.11.1", "0.11.1", 0},
		{"1.0.0-rc1", "1.0.0", -1},
		{"1.0", "1.0.1", -1},
		{"0-unstable-2026-02-01", "0-unstable-2026-01-15", 1},
		{"unstable-2026-02-01", "unstable-2026-01-15", 1},
		{"unstable-2026-01-15", "1.0", -1},
	} {
		if g := cmpVer(c.a, c.b); g != c.w {
			t.Errorf("%s %s = %d", c.a, c.b, g)
		}
	}
}

func TestBadName(t *testing.T) {
	w := httptest.NewRecorder()
	fake(
		t,
		false,
	).routes("kubexporter").
		ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status?pkg=../x", nil))
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
}

func TestStatic(t *testing.T) {
	for _, f := range []string{"/static/wordmark.png", "/static/icon.png", "/favicon.ico"} {
		w := httptest.NewRecorder()
		fake(t, false).routes("").ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, f, nil))
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "image/") {
			t.Errorf("%s: %d %s", f, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

func TestNoDefault(t *testing.T) {
	w := httptest.NewRecorder()
	fake(t, false).routes("").ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status", nil))
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("got %d %q, want 204 and no body", w.Code, w.Body.String())
	}
}

// PREVIEW=1 go test -run Preview serves the page with the sample data above.
func TestPreview(t *testing.T) {
	if os.Getenv("PREVIEW") == "" {
		t.Skip()
	}
	t.Fatal(http.ListenAndServe("127.0.0.1:8099", fake(t, false).routes("kubexporter")))
}

func statusCode(t *testing.T, h http.Handler, query string) int {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status"+query, nil))
	return w.Code
}

func TestLongName(t *testing.T) {
	h := fake(t, false).routes("")
	if c := statusCode(t, h, "?pkg="+strings.Repeat("a", 101)); c != http.StatusBadRequest {
		t.Fatalf("101 characters: %d", c)
	}
	if c := statusCode(t, h, "?pkg="+strings.Repeat("a", 100)); c != http.StatusOK {
		t.Fatalf("100 characters: %d", c)
	}
}

// An owner that is not a plain name must not reach the GitHub API path.
func TestOwnerNotAName(t *testing.T) {
	var releases atomic.Int32
	a := fakeWith(t, false, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.HasSuffix(r.URL.Path, "/package.nix"):
			nix := `version = "0.10.8"; owner = "../../user"; repo = "kubexporter";`
			fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q}`, base64.StdEncoding.EncodeToString([]byte(nix)))
			return true
		case strings.Contains(r.URL.Path, "releases") || r.URL.Path == "/user":
			releases.Add(1)
		}
		return false
	})
	s := a.status(context.Background(), "kubexporter")
	if releases.Load() != 0 || s.Release != nil || s.Master != "0.10.8" {
		t.Fatalf("calls %d, release %+v, master %q", releases.Load(), s.Release, s.Master)
	}
	for _, n := range []string{"", ".", "..", "a/b", "a?b", "${owner}", "a b"} {
		if ghName(n) {
			t.Errorf("%q passed as a name", n)
		}
	}
	if !ghName("bakito") || !ghName("go-github.v2_x") {
		t.Error("a plain name did not pass")
	}
}

func TestSweep(t *testing.T) {
	a := fake(t, false)
	now := time.Now()
	a.cache["fresh"] = &entry{at: now, ttl: time.Minute}
	a.cache["expired"] = &entry{at: now.Add(-3 * time.Hour), ttl: time.Minute}
	a.cache["never filled"] = &entry{}
	busy := &entry{}
	busy.mu.Lock()
	a.cache["busy"] = busy
	a.sweep(now)
	if len(a.cache) != 2 || a.cache["fresh"] == nil || a.cache["busy"] == nil {
		t.Fatalf("left after the sweep: %d", len(a.cache))
	}
	busy.mu.Unlock()
	delete(a.cache, "busy")

	// Filling past the limit through memo keeps the cache bounded and the newest entries.
	for i := range maxEntries + 500 {
		if _, err := memo(t.Context(), a, fmt.Sprint("k", i), time.Hour, func() (int, error) { return i, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(a.cache); n > maxEntries {
		t.Fatalf("%d entries, limit %d", n, maxEntries)
	}
	if a.cache[fmt.Sprint("k", maxEntries+499)] == nil || a.cache["k0"] != nil {
		t.Fatal("the sweep did not drop the oldest entries")
	}
}

func TestRateLimit(t *testing.T) {
	h := fake(t, false).routes("")
	for i := range 30 {
		if c := statusCode(t, h, "?pkg=kubexporter"); c != http.StatusOK {
			t.Fatalf("request %d: %d", i+1, c)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status?pkg=kubexporter", nil))
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("request 31: %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}

	l, now := newLimiter(2, time.Second), time.Now()
	for i, want := range []bool{true, true, false} {
		if ok, _ := l.allow("a", now); ok != want {
			t.Errorf("call %d: %v", i+1, ok)
		}
	}
	if ok, _ := l.allow("b", now); !ok {
		t.Error("another client was limited too")
	}
	if ok, _ := l.allow("a", now.Add(time.Second)); !ok {
		t.Error("no request after the wait")
	}
}

func TestClientKey(t *testing.T) {
	for addr, want := range map[string]string{
		"192.0.2.7:1234":            "192.0.2.7",
		"[::ffff:192.0.2.7]:1234":   "192.0.2.7",
		"[2001:db8:1:2:3:4:5:6]:80": "2001:db8:1:2::/64",
		"[2001:db8:1:2::9]:80":      "2001:db8:1:2::/64",
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.RemoteAddr = addr
		if got := clientKey(r); got != want {
			t.Errorf("%s: %q, want %q", addr, got, want)
		}
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r = r.WithContext(context.WithValue(r.Context(), ghUserKey{}, &ghUser{login: "alice"}))
	if got := clientKey(r); got != "gh:alice" {
		t.Errorf("with a login: %q", got)
	}
}

// A failure with a user's token is not cached for the others.
func TestUserErrorNotShared(t *testing.T) {
	a := fake(t, false)
	user := context.WithValue(t.Context(), ghUserKey{}, &ghUser{login: "alice"})
	calls := 0
	failing := func() (string, error) { calls++; return "", fmt.Errorf("HTTP %d", http.StatusForbidden) }
	if _, err := memo(user, a, "k", time.Hour, failing); err == nil {
		t.Fatal("no error for the user")
	}
	v, err := memo(t.Context(), a, "k", time.Hour, func() (string, error) { calls++; return "ok", nil })
	if err != nil || v != "ok" || calls != 2 {
		t.Fatalf("%q %v after %d calls", v, err, calls)
	}
	// With a good value there, the user's failure serves that and leaves it in place.
	a.cache["k"].at = time.Now().Add(-2 * time.Hour)
	if v, err := memo(user, a, "k", time.Hour, failing); err != nil || v != "ok" || a.cache["k"].err != nil {
		t.Fatalf("%q %v", v, err)
	}
}

func TestSecurityHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	secure(fake(t, false).routes("")).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
	csp := w.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'sha256-", "style-src 'sha256-", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe") {
		t.Errorf("CSP %q", csp)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("headers %v", w.Header())
	}
	// Anything inline besides the one style and the one script would be blocked.
	page := string(indexHTML)
	if strings.Count(page, "<style") != 1 || strings.Count(page, "<script") != 1 || strings.Contains(page, "style=") ||
		strings.Contains(page, " onclick=") {
		t.Error("index.html has inline code or style that the CSP does not cover")
	}
}

func TestRunningLog(t *testing.T) {
	r := Run{Time: time.Now()}
	parseLog(&r, head+"still building\n")
	if r.Outcome != "failed" {
		t.Fatalf("outcome %q", r.Outcome)
	}
}

// With -open-admin, a server without a login shows the statistics to everyone.
func TestOpenAdmin(t *testing.T) {
	a := fake(t, false)
	get := func(path string) (int, string) {
		w := httptest.NewRecorder()
		a.routes("").ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody))
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	for _, p := range []string{"/api/user", "/api/redis"} {
		if code, _ := get(p); code != http.StatusNotFound {
			t.Fatalf("%s without admins: %d", p, code)
		}
	}
	a.openAdmin = true
	if code, body := get("/api/user"); code != http.StatusOK || body != `{"login":"","admin":true}` {
		t.Fatalf("user: %d %q", code, body)
	}
	if code, body := get("/api/redis"); code != http.StatusOK || !strings.Contains(body, `"state":"off"`) {
		t.Fatalf("statistics: %d %s", code, body)
	}
}

func TestCheckAdmins(t *testing.T) {
	for _, c := range []struct{ named, open, login, ok bool }{
		{false, false, false, true},
		{false, false, true, true},
		{true, false, true, true},
		{false, true, false, true},
		{true, false, false, false}, // names need a login
		{false, true, true, false},  // open excludes a login
		{true, true, false, false},  // open excludes names
		{true, true, true, false},
	} {
		if err := checkAdmins(c.named, c.open, c.login); (err == nil) != c.ok {
			t.Errorf("named %v, open %v, login %v: %v", c.named, c.open, c.login, err)
		}
	}
}
