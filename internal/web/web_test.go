package web

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/go-github/v94/github"

	"nixtrack/internal/login"
	"nixtrack/internal/store"
	"nixtrack/internal/testsite"
	"nixtrack/internal/track"
)

// fake serves the sample data of testsite, with nobody named as an admin.
func fake(t *testing.T) *Server {
	t.Helper()
	srv := testsite.New(t, false, nil)
	tr, err := track.New(track.Config{GitHubURL: srv.URL + "/", LogsURL: srv.URL, HydraURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return New(tr, &login.Admins{})
}

// withRedis returns a Server of its own on the given Redis, like one replica.
func withRedis(t *testing.T, mr *miniredis.Miniredis) *Server {
	t.Helper()
	a := fake(t)
	rs, err := store.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	a.t.UseRedis(rs)
	return a
}

func TestBadName(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status?pkg=../x", nil)
	fake(t).Routes("kubexporter").ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
}

func TestStatic(t *testing.T) {
	for _, f := range []string{"/static/wordmark.png", "/static/icon.png", "/favicon.ico"} {
		w := httptest.NewRecorder()
		fake(t).Routes("").ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, f, nil))
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "image/") {
			t.Errorf("%s: %d %s", f, w.Code, w.Header().Get("Content-Type"))
		}
	}
}

func TestNoDefault(t *testing.T) {
	w := httptest.NewRecorder()
	fake(t).Routes("").ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status", nil))
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
		t.Fatalf("got %d %q, want 204 and no body", w.Code, w.Body.String())
	}
}

// PREVIEW=1 go test -run Preview ./internal/web serves the page with the sample data of testsite.
func TestPreview(t *testing.T) {
	if os.Getenv("PREVIEW") == "" {
		t.Skip()
	}
	t.Fatal(http.ListenAndServe("127.0.0.1:8099", fake(t).Routes("kubexporter")))
}

func statusCode(t *testing.T, h http.Handler, query string) int {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/status"+query, nil))
	return w.Code
}

func TestLongName(t *testing.T) {
	h := fake(t).Routes("")
	if c := statusCode(t, h, "?pkg="+strings.Repeat("a", 101)); c != http.StatusBadRequest {
		t.Fatalf("101 characters: %d", c)
	}
	if c := statusCode(t, h, "?pkg="+strings.Repeat("a", 100)); c != http.StatusOK {
		t.Fatalf("100 characters: %d", c)
	}
}

func TestRateLimit(t *testing.T) {
	h := fake(t).Routes("")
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
	r = r.WithContext(login.WithUser(r.Context(), &login.User{Login: "alice"}))
	if got := clientKey(r); got != "gh:alice" {
		t.Errorf("with a login: %q", got)
	}
}

func TestSecurityHeaders(t *testing.T) {
	w := httptest.NewRecorder()
	Secure(fake(t).Routes("")).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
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

// With -open-admin, a server without a login shows the statistics to everyone.
func TestOpenAdmin(t *testing.T) {
	a := fake(t)
	get := func(path string) (int, string) {
		w := httptest.NewRecorder()
		a.Routes("").ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody))
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	for _, p := range []string{"/api/user", "/api/stats"} {
		if code, _ := get(p); code != http.StatusNotFound {
			t.Fatalf("%s without admins: %d", p, code)
		}
	}
	a.admins.Open = true
	if code, body := get("/api/user"); code != http.StatusOK || body != `{"login":"","admin":true}` {
		t.Fatalf("user: %d %q", code, body)
	}
	if code, body := get("/api/stats"); code != http.StatusOK || !strings.Contains(body, `"state":"off"`) {
		t.Fatalf("statistics: %d %s", code, body)
	}
}

// The probes are answered without a login, and a Redis that is down does not
// make nixtrack unready.
func TestProbes(t *testing.T) {
	get := func(h http.Handler, path string) (int, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody))
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	locked := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "login required", http.StatusUnauthorized)
	})
	a := fake(t)
	h := Secure(a.Probes(locked))
	if code, body := get(h, "/healthz"); code != http.StatusOK || body != "ok" {
		t.Errorf("healthz: %d %q", code, body)
	}
	if code, body := get(h, "/readyz"); code != http.StatusOK || body != `{"redis":"off","status":"ok"}` {
		t.Errorf("readyz without Redis: %d %q", code, body)
	}
	if code, _ := get(h, "/api/status"); code != http.StatusUnauthorized {
		t.Errorf("the rest is not behind the login: %d", code)
	}
	if code, _ := get(h, "/healthz/x"); code != http.StatusUnauthorized {
		t.Errorf("a path under a probe: %d", code)
	}

	mr := miniredis.RunT(t)
	a = withRedis(t, mr)
	h = a.Probes(locked)
	if code, body := get(h, "/readyz"); code != http.StatusOK || body != `{"redis":"up","status":"ok"}` {
		t.Errorf("readyz with Redis: %d %q", code, body)
	}
	mr.Close()
	if code, body := get(h, "/readyz"); code != http.StatusOK || body != `{"redis":"down","status":"ok"}` {
		t.Errorf("readyz with Redis down: %d %q", code, body)
	}
}

func TestCheckHealth(t *testing.T) {
	srv := httptest.NewServer(fake(t).Probes(http.NotFoundHandler()))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	for _, addr := range []string{"127.0.0.1:" + port, ":" + port} {
		if err := CheckHealth(addr); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	srv.Close()
	if CheckHealth("127.0.0.1:"+port) == nil || CheckHealth("nonsense") == nil {
		t.Error("healthy with nothing listening")
	}
}

// The statistics are for the GitHub logins named as admins; for everyone else
// the path does not exist.
func TestRedisStatsAccess(t *testing.T) {
	t.Setenv("NIXTRACK_ADMINS", "Alice, bob carol")
	mr := miniredis.RunT(t)
	a := withRedis(t, mr)
	a.admins.Names = login.AdminsFromEnv()
	if n := a.admins.Names; len(n) != 3 || !n["alice"] || !n["carol"] {
		t.Fatalf("admins: %v", n)
	}
	h := a.Routes("")
	get := func(name string) (int, string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/stats", http.NoBody)
		if name != "" {
			r = r.WithContext(login.WithUser(r.Context(), &login.User{Login: name}))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	for _, name := range []string{"", "mallory", "alic", "alice2"} {
		if code, body := get(name); code != http.StatusNotFound || strings.Contains(body, "state") {
			t.Errorf("%q: %d %s", name, code, body)
		}
	}
	for _, name := range []string{"alice", "ALICE", "bob"} {
		if code, body := get(name); code != http.StatusOK || !strings.Contains(body, `"state":"up"`) {
			t.Errorf("%q: %d %s", name, code, body)
		}
	}
	// Without the variable nobody is an admin, whatever the login.
	a.admins.Names = nil
	if code, _ := get("alice"); code != http.StatusNotFound {
		t.Errorf("no admins configured: %d", code)
	}
}

// A search is recorded for the GitHub login and for the OIDC user of the
// request, and for nobody without a login.
func TestSearches(t *testing.T) {
	mr := miniredis.RunT(t)
	a := withRedis(t, mr)
	h := a.Routes("")
	get := func(ctx context.Context, pkg string) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/status?pkg="+pkg, http.NoBody))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", pkg, w.Code, w.Body)
		}
	}
	client, err := github.NewClient(a.t.GitHubOptions...)
	if err != nil {
		t.Fatal(err)
	}
	gh := login.WithUser(t.Context(), &login.User{Login: "alice", Client: client})
	oidc := func(s login.Session) context.Context { return login.WithSession(t.Context(), &s) }
	get(t.Context(), "kubexporter")
	get(gh, "nosuchpackage")
	if mr.Exists(store.Prefix + "users:seen") {
		t.Fatal("recorded without a login, or a name without a package")
	}
	get(gh, "kubexporter")
	get(oidc(login.Session{Sub: "1", Name: "bob", Email: "bob@example.org"}), "kubexporter")
	get(oidc(login.Session{Sub: "2", Email: "carol@example.org"}), "kubexporter")
	get(oidc(login.Session{Sub: "3"}), "kubexporter")
	get(login.WithSession(gh, &login.Session{Sub: "4", Name: "dave"}), "kubexporter")
	got := map[string]int{}
	for _, u := range a.t.RedisStats(t.Context()).Users {
		got[u.Login+":"+u.Name] = len(u.Packages)
	}
	want := map[string]int{"github:alice": 1, "oidc:bob": 1, "oidc:carol@example.org": 1, "oidc:3": 1, "oidc:dave": 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("users: %v", got)
	}
	// Without a Redis nothing happens.
	fake(t).t.NoteSearch(gh, &track.Status{Package: "kubexporter", Target: "1"})
}
