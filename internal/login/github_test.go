package login_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/oauth2"

	"nixtrack/internal/login"
	"nixtrack/internal/testsite"
	"nixtrack/internal/track"
	"nixtrack/internal/web"
)

// fakeApp is nixtrack on the sample data of testsite, without a login yet.
type fakeApp struct {
	up     *httptest.Server // stands in for the sites nixtrack reads
	t      *track.Tracker
	admins *login.Admins
	web    *web.Server
}

// newFake lets a test answer a request to the sites itself: pre returns true
// when it did.
func newFake(t *testing.T, pre func(http.ResponseWriter, *http.Request) bool) *fakeApp {
	t.Helper()
	up := testsite.New(t, false, pre)
	tr, err := track.New(track.Config{GitHubURL: up.URL + "/", LogsURL: up.URL, HydraURL: up.URL})
	if err != nil {
		t.Fatal(err)
	}
	admins := &login.Admins{}
	return &fakeApp{up: up, t: tr, admins: admins, web: web.New(tr, admins)}
}

// hubSite serves the app with GitHub login against a fake GitHub. auths
// collects the Authorization headers of the API calls; revoked makes the
// fake answer 401 to the user's token.
type hubSite struct {
	app     *httptest.Server
	nix     *fakeApp
	c       *http.Client
	revoked atomic.Bool
	mu      sync.Mutex
	auths   map[string]int
}

func newHubSite(t *testing.T, required ...bool) *hubSite {
	t.Helper()
	h := &hubSite{auths: map[string]int{}}
	a := newFake(t, func(w http.ResponseWriter, r *http.Request) bool {
		p, auth := r.URL.Path, r.Header.Get("Authorization")
		switch {
		case p == "/login/oauth/access_token":
			if r.FormValue("code") != "good" || r.FormValue("code_verifier") == "" {
				http.Error(w, `{"error":"bad_verification_code"}`, http.StatusBadRequest)
				return true
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"access_token":"usertok","token_type":"bearer"}`)
		case auth == "Bearer usertok" && h.revoked.Load():
			w.WriteHeader(http.StatusUnauthorized)
		case p == "/user":
			fmt.Fprint(w, `{"login":"alice"}`)
		default:
			if strings.HasPrefix(p, "/repos") || strings.HasPrefix(p, "/search") {
				h.mu.Lock()
				h.auths[auth]++
				h.mu.Unlock()
			}
			return false
		}
		return true
	})
	h.nix = a
	h.app = httptest.NewUnstartedServer(nil)
	h.app.Start()
	t.Cleanup(h.app.Close)
	gl, err := login.NewGitHub(
		&login.GitHubConfig{ClientID: "id", ClientSecret: "s3cret", RedirectURL: h.app.URL + login.GitHubCallback},
		oauth2.Endpoint{AuthURL: a.up.URL + "/login/oauth/authorize", TokenURL: a.up.URL + "/login/oauth/access_token"},
		a.t.HTTP, a.t.GitHubOptions, a.admins)
	if err != nil {
		t.Fatal(err)
	}
	gl.Required = len(required) > 0 && required[0]
	h.app.Config.Handler = gl.Wrap(a.web.Routes(""))
	jar, _ := cookiejar.New(nil)
	h.c = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return h
}

func (h *hubSite) get(t *testing.T, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.app.URL+path, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode == http.StatusFound {
		return res.StatusCode, res.Header.Get("Location")
	}
	return res.StatusCode, strings.TrimSpace(string(b))
}

// login runs the flow and returns the callback path, for a replay.
func (h *hubSite) login(t *testing.T) string {
	t.Helper()
	code, loc := h.get(t, "/auth/github/login?rd="+url.QueryEscape("/?pkg=kubexporter"))
	u, err := url.Parse(loc)
	if code != http.StatusFound || err != nil || u.Path != "/login/oauth/authorize" {
		t.Fatalf("login redirect: %d %q %v", code, loc, err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || q.Get("scope") != "" {
		t.Fatalf("authorize request: %v", q)
	}
	cb := login.GitHubCallback + "?code=good&state=" + q.Get("state")
	if code, loc := h.get(t, cb); code != http.StatusFound || loc != "/?pkg=kubexporter" {
		t.Fatalf("callback: %d %q", code, loc)
	}
	return cb
}

func TestGitHubLogin(t *testing.T) {
	h := newHubSite(t)
	if code, body := h.get(t, "/api/user"); code != http.StatusOK || body != `{"login":"","github":true}` {
		t.Fatalf("user before login: %d %q", code, body)
	}
	cb := h.login(t)
	if _, body := h.get(t, "/api/user"); body != `{"login":"alice","github":true}` {
		t.Fatalf("user after login: %q", body)
	}
	if code, body := h.get(t, "/api/status?pkg=kubexporter"); code != http.StatusOK || !strings.Contains(body, `"errors":{}`) {
		t.Fatalf("status: %d %s", code, body)
	}
	if n := h.auths["Bearer usertok"]; n == 0 || len(h.auths) != 1 {
		t.Fatalf("API calls were not all made with the user's token: %v", h.auths)
	}
	// The flow cookie is spent: the same callback must not work twice.
	if code, _ := h.get(t, cb); code != http.StatusBadRequest {
		t.Fatalf("replayed callback: %d", code)
	}
	if code, loc := h.get(t, "/auth/github/logout?rd=//evil.example"); code != http.StatusFound || loc != "/" {
		t.Fatalf("logout: %d %q", code, loc)
	}
	if _, body := h.get(t, "/api/user"); body != `{"login":"","github":true}` {
		t.Fatalf("user after logout: %q", body)
	}
}

func TestGitHubLoginRejected(t *testing.T) {
	h := newHubSite(t)
	_, loc := h.get(t, "/auth/github/login")
	u, _ := url.Parse(loc)
	state := u.Query().Get("state")
	for name, c := range map[string]struct {
		query string
		want  int
	}{
		"wrong state": {"code=good&state=other", http.StatusBadRequest},
		"wrong code":  {"code=bad&state=" + state, http.StatusForbidden},
	} {
		if code, _ := h.get(t, login.GitHubCallback+"?"+c.query); code != c.want {
			t.Errorf("%s: got %d, want %d", name, code, c.want)
		}
		if _, body := h.get(t, "/api/user"); body != `{"login":"","github":true}` {
			t.Errorf("%s: logged in: %q", name, body)
		}
	}
}

// A token GitHub no longer accepts ends the login, and the request is
// answered with the server's own access.
func TestGitHubTokenRevoked(t *testing.T) {
	h := newHubSite(t)
	h.login(t)
	h.revoked.Store(true)
	if code, body := h.get(t, "/api/status?pkg=kubexporter"); code != http.StatusOK || !strings.Contains(body, `"errors":{}`) {
		t.Fatalf("status: %d %s", code, body)
	}
	if h.auths[""] == 0 || h.auths["Bearer usertok"] != 0 {
		t.Fatalf("API calls: %v", h.auths)
	}
	if _, body := h.get(t, "/api/user"); body != `{"login":"","github":true}` {
		t.Fatalf("still logged in: %q", body)
	}
}

// With the login required, the API is closed until someone logs in, and a
// rejected token does not fall back to the server's own access.
func TestGitHubLoginRequired(t *testing.T) {
	h := newHubSite(t, true)
	if code, body := h.get(t, "/api/user"); code != http.StatusOK || body != `{"login":"","github":true,"required":true}` {
		t.Fatalf("user before login: %d %q", code, body)
	}
	if code, _ := h.get(t, "/"); code != http.StatusOK {
		t.Fatalf("page before login: %d", code)
	}
	if code, _ := h.get(t, "/api/status?pkg=kubexporter"); code != http.StatusUnauthorized {
		t.Fatalf("status before login: %d", code)
	}
	if len(h.auths) != 0 {
		t.Fatalf("API calls before login: %v", h.auths)
	}
	h.login(t)
	if code, body := h.get(t, "/api/status?pkg=kubexporter"); code != http.StatusOK || !strings.Contains(body, `"errors":{}`) {
		t.Fatalf("status after login: %d %s", code, body)
	}
	h.revoked.Store(true)
	if code, _ := h.get(t, "/api/status?pkg=hello"); code != http.StatusUnauthorized {
		t.Fatalf("status with a revoked token: %d", code)
	}
	if _, body := h.get(t, "/api/user"); body != `{"login":"","github":true,"required":true}` {
		t.Fatalf("still logged in: %q", body)
	}
	if code, _ := h.get(t, "/auth/github/logout"); code != http.StatusFound {
		t.Fatalf("logout: %d", code)
	}
}

func TestGitHubCookieForged(t *testing.T) {
	h := newHubSite(t)
	u, _ := url.Parse(h.app.URL)
	for _, v := range []string{"", "AAAA", strings.Repeat("A", 80)} {
		h.c.Jar.SetCookies(u, []*http.Cookie{{Name: login.GitHubCookie, Value: v, Path: "/"}})
		if _, body := h.get(t, "/api/user"); body != `{"login":"","github":true}` {
			t.Fatalf("forged cookie %q: %q", v, body)
		}
	}
}

// Someone whose GitHub login is named as an admin is told so, and gets the
// Redis statistics; someone else gets neither.
func TestGitHubAdmin(t *testing.T) {
	h := newHubSite(t)
	h.login(t)
	if _, body := h.get(t, "/api/user"); body != `{"login":"alice","github":true}` {
		t.Fatalf("not an admin: %q", body)
	}
	if code, _ := h.get(t, "/api/redis"); code != http.StatusNotFound {
		t.Fatalf("statistics for someone who is not an admin: %d", code)
	}
	h.nix.admins.Names = map[string]bool{"alice": true}
	if _, body := h.get(t, "/api/user"); body != `{"login":"alice","github":true,"admin":true}` {
		t.Fatalf("admin: %q", body)
	}
	if code, body := h.get(t, "/api/redis"); code != http.StatusOK || !strings.Contains(body, `"state":"off"`) {
		t.Fatalf("statistics for an admin: %d %s", code, body)
	}
	h.get(t, "/auth/github/logout")
	if code, _ := h.get(t, "/api/redis"); code != http.StatusNotFound {
		t.Fatalf("statistics after logout: %d", code)
	}
}

// With both logins, an admin of the OIDC login is one without a GitHub login.
func TestGitHubWithOIDCAdmin(t *testing.T) {
	h := newHubSite(t)
	h.nix.admins.Names = map[string]bool{"alice@example.org": true}
	inner := h.app.Config.Handler
	h.app.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := &login.Session{Sub: "1", Email: "Alice@example.org"}
		inner.ServeHTTP(w, r.WithContext(login.WithSession(r.Context(), s)))
	})
	if _, body := h.get(t, "/api/user"); body != `{"login":"","github":true,"admin":true}` {
		t.Fatalf("user: %q", body)
	}
	if code, _ := h.get(t, "/api/redis"); code != http.StatusOK {
		t.Fatalf("statistics: %d", code)
	}
}
