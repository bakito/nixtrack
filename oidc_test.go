package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// idp is a minimal OIDC provider: discovery, keys and a token endpoint that
// checks PKCE. nonce overrides the nonce put into the ID token when set.
type idp struct {
	srv              *httptest.Server
	challenge, nonce string
	claims           map[string]any // added to the ID token
}

func newIDP(t *testing.T) *idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		u := p.srv.URL
		fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q,`+
			`"id_token_signing_alg_values_supported":["RS256"]}`, u, u+"/authorize", u+"/token", u+"/keys")
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: key.Public(), KeyID: "k1", Algorithm: "RS256", Use: "sig"},
		}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if r.FormValue("code") != "good" || base64.RawURLEncoding.EncodeToString(sum[:]) != p.challenge {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		all := map[string]any{
			"iss": p.srv.URL, "aud": "nixtrack", "sub": "alice", "nonce": p.nonce,
			"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		}
		maps.Copy(all, p.claims)
		claims, _ := json.Marshal(all)
		jws, err := signer.Sign(claims)
		if err != nil {
			t.Error(err)
		}
		tok, _ := jws.CompactSerialize()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token":"x","token_type":"Bearer","id_token":%q}`, tok)
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

// site serves the app behind the login and returns a browser-like client
// that keeps cookies and does not follow redirects.
func site(t *testing.T, p *idp) (*httptest.Server, *http.Client) {
	t.Helper()
	return siteOf(t, p, fake(t, false))
}

// siteOf is site for an app the test has set up itself.
func siteOf(t *testing.T, p *idp, a *App) (*httptest.Server, *http.Client) {
	t.Helper()
	app := httptest.NewUnstartedServer(nil)
	app.Start()
	t.Cleanup(app.Close)
	au, err := newAuth(t.Context(), &oidcConfig{
		Issuer: p.srv.URL, ClientID: "nixtrack", ClientSecret: "s3cret", RedirectURL: app.URL + callbackPath,
	}, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	app.Config.Handler = au.wrap(a.routes(""))
	jar, _ := cookiejar.New(nil)
	return app, &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func visit(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode, res.Header.Get("Location")
}

// start opens a page without a session and follows it to the provider.
func start(t *testing.T, p *idp, app *httptest.Server, c *http.Client) url.Values {
	t.Helper()
	code, loc := visit(t, c, app.URL+"/?pkg=kubexporter")
	if code != http.StatusFound || loc != "/auth/login?rd=%2F%3Fpkg%3Dkubexporter" {
		t.Fatalf("page without session: %d %q", code, loc)
	}
	_, loc = visit(t, c, app.URL+loc)
	u, err := url.Parse(loc)
	if err != nil || u.Path != "/authorize" {
		t.Fatalf("login redirect: %q %v", loc, err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || q.Get("nonce") == "" {
		t.Fatalf("authorize request: %v", q)
	}
	p.challenge, p.nonce = q.Get("code_challenge"), q.Get("nonce")
	return q
}

func TestLogin(t *testing.T) {
	p := newIDP(t)
	app, c := site(t, p)
	if code, _ := visit(t, c, app.URL+"/api/status"); code != http.StatusUnauthorized {
		t.Fatalf("API without session: %d", code)
	}
	q := start(t, p, app, c)
	code, loc := visit(t, c, app.URL+callbackPath+"?code=good&state="+q.Get("state"))
	if code != http.StatusFound || loc != "/?pkg=kubexporter" {
		t.Fatalf("callback: %d %q", code, loc)
	}
	if code, _ := visit(t, c, app.URL+"/api/status"); code != http.StatusNoContent {
		t.Fatalf("API with session: %d", code)
	}
	// The flow cookie is spent: the same callback must not work twice.
	if code, _ := visit(t, c, app.URL+callbackPath+"?code=good&state="+q.Get("state")); code != http.StatusBadRequest {
		t.Fatalf("replayed callback: %d", code)
	}
	if code, _ := visit(t, c, app.URL+"/auth/logout"); code != http.StatusOK {
		t.Fatalf("logout: %d", code)
	}
	if code, _ := visit(t, c, app.URL+"/api/status"); code != http.StatusUnauthorized {
		t.Fatalf("API after logout: %d", code)
	}
}

func TestLoginRejected(t *testing.T) {
	for name, c := range map[string]struct {
		query func(state string) string
		nonce string
		want  int
	}{
		"wrong state": {func(string) string { return "code=good&state=other" }, "", http.StatusBadRequest},
		"wrong code":  {func(s string) string { return "code=bad&state=" + s }, "", http.StatusForbidden},
		"wrong nonce": {func(s string) string { return "code=good&state=" + s }, "other", http.StatusForbidden},
		"idp error":   {func(s string) string { return "error=access_denied&state=" + s }, "", http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			p := newIDP(t)
			app, cl := site(t, p)
			q := start(t, p, app, cl)
			if c.nonce != "" {
				p.nonce = c.nonce
			}
			if code, _ := visit(t, cl, app.URL+callbackPath+"?"+c.query(q.Get("state"))); code != c.want {
				t.Fatalf("callback: got %d, want %d", code, c.want)
			}
			if code, _ := visit(t, cl, app.URL+"/api/status"); code != http.StatusUnauthorized {
				t.Fatalf("API after a rejected login: %d", code)
			}
		})
	}
}

func TestForgedCookie(t *testing.T) {
	p := newIDP(t)
	app, c := site(t, p)
	v := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"alice","exp":99999999999}`))
	u, _ := url.Parse(app.URL)
	for _, val := range []string{v, v + ".", v + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 32))} {
		c.Jar.SetCookies(u, []*http.Cookie{{Name: sessionCookie, Value: val, Path: "/"}})
		if code, _ := visit(t, c, app.URL+"/api/status"); code != http.StatusUnauthorized {
			t.Fatalf("forged cookie %q: %d", val, code)
		}
	}
}

func TestLocalPath(t *testing.T) {
	for in, want := range map[string]string{
		"/?pkg=a":           "/?pkg=a",
		"":                  "/",
		"//evil.example":    "/",
		`/\evil.example`:    "/",
		"https://evil.test": "/",
		"/auth/login":       "/",
	} {
		if got := localPath(in); got != want {
			t.Errorf("localPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// Someone named in NIXTRACK_ADMINS, by subject, user name or verified
// address, gets the Redis statistics without a GitHub login; others do not.
func TestOIDCAdmin(t *testing.T) {
	for name, c := range map[string]struct {
		admin  string
		claims map[string]any
		want   bool
	}{
		"nobody named":       {"", nil, false},
		"someone else":       {"bob", nil, false},
		"subject":            {"alice", nil, true},
		"user name":          {"al", map[string]any{"preferred_username": "Al"}, true},
		"verified address":   {"a@example.org", map[string]any{"email": "a@example.org", "email_verified": true}, true},
		"verified as string": {"a@example.org", map[string]any{"email": "a@example.org", "email_verified": "true"}, true},
		"unverified address": {"a@example.org", map[string]any{"email": "a@example.org"}, false},
		"refuted address":    {"a@example.org", map[string]any{"email": "a@example.org", "email_verified": false}, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := newIDP(t)
			p.claims = c.claims
			a := fake(t, false)
			a.admins = map[string]bool{}
			if c.admin != "" {
				a.admins[c.admin] = true
			}
			app, cl := siteOf(t, p, a)
			q := start(t, p, app, cl)
			if code, _ := visit(t, cl, app.URL+callbackPath+"?code=good&state="+q.Get("state")); code != http.StatusFound {
				t.Fatalf("callback: %d", code)
			}
			body := func(path string) (int, string) {
				req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, app.URL+path, http.NoBody)
				res, err := cl.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				b, _ := io.ReadAll(res.Body)
				return res.StatusCode, strings.TrimSpace(string(b))
			}
			wantUser, wantUserCode, wantRedis := `{"login":""}`, http.StatusOK, http.StatusNotFound
			if c.want {
				wantUser, wantRedis = `{"login":"","admin":true}`, http.StatusOK
			}
			if c.admin == "" { // the view is off: the page is not told anything
				wantUserCode = http.StatusNotFound
			}
			if code, b := body("/api/user"); code != wantUserCode || (code == http.StatusOK && b != wantUser) {
				t.Fatalf("user: %d %q", code, b)
			}
			if code, _ := body("/api/redis"); code != wantRedis {
				t.Fatalf("statistics: got %d, want %d", code, wantRedis)
			}
		})
	}
}
