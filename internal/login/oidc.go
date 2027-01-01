// Package login holds the two logins of nixtrack, the OIDC login that guards
// the whole site and the login with GitHub, and what they say about a
// request: who is logged in and who is an admin.
package login

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	SessionCookie = "nixtrack_session"
	flowCookie    = "nixtrack_login"
	sessionTTL    = 12 * time.Hour
	flowTTL       = 10 * time.Minute
	OIDCCallback  = "/auth/callback"
)

// OIDCConfig is the login configuration; see OIDCFromEnv for the variables.
type OIDCConfig struct {
	Issuer, ClientID, ClientSecret, RedirectURL string
	Scopes                                      []string
}

// OIDCFromEnv returns nil when OIDC_ISSUER is not set: login stays off.
func OIDCFromEnv() (*OIDCConfig, error) {
	c := &OIDCConfig{
		Issuer:       os.Getenv("OIDC_ISSUER"),
		ClientID:     os.Getenv("OIDC_CLIENT_ID"),
		ClientSecret: os.Getenv("OIDC_CLIENT_SECRET"),
		RedirectURL:  os.Getenv("OIDC_REDIRECT_URL"),
		Scopes:       strings.Fields(os.Getenv("OIDC_SCOPES")),
	}
	if c.Issuer == "" {
		if c.ClientID != "" || c.ClientSecret != "" || c.RedirectURL != "" {
			return nil, errors.New("OIDC_ISSUER is not set, but other OIDC_ variables are")
		}
		return nil, nil //nolint:nilnil // no configuration is not an error
	}
	if c.ClientID == "" || c.RedirectURL == "" {
		return nil, errors.New("OIDC_CLIENT_ID and OIDC_REDIRECT_URL are required with OIDC_ISSUER")
	}
	return c, nil
}

// OIDC guards a handler with an OIDC login (authorization code flow with
// PKCE). Sessions live in a signed cookie, so there is no server-side state.
type OIDC struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	http     *http.Client
	key      []byte
	secure   bool
}

// Session is what the cookie keeps of a login. Name and Email are there for
// NIXTRACK_ADMINS, and only when the provider sent them.
type Session struct {
	Sub   string `json:"sub"`
	Name  string `json:"name,omitempty"`  // preferred_username
	Email string `json:"email,omitempty"` // only a verified one
	Exp   int64  `json:"exp"`
}

// oidcKey is the context key of the Session of a request.
type oidcKey struct{}

type flow struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Return   string `json:"return"`
	Exp      int64  `json:"exp"`
}

func NewOIDC(ctx context.Context, c *OIDCConfig, hc *http.Client) (*OIDC, error) {
	u, err := url.Parse(c.RedirectURL)
	if err != nil || u.Host == "" || u.Path != OIDCCallback || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("OIDC_REDIRECT_URL must look like https://HOST%s, got %q", OIDCCallback, c.RedirectURL)
	}
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, hc), c.Issuer)
	if err != nil {
		return nil, fmt.Errorf("OIDC discovery: %w", err)
	}
	scopes := []string{oidc.ScopeOpenID}
	for _, s := range c.Scopes {
		if s != oidc.ScopeOpenID {
			scopes = append(scopes, s)
		}
	}
	a := &OIDC{
		oauth: oauth2.Config{
			ClientID: c.ClientID, ClientSecret: c.ClientSecret, RedirectURL: c.RedirectURL,
			Endpoint: p.Endpoint(), Scopes: scopes,
		},
		verifier: p.Verifier(&oidc.Config{ClientID: c.ClientID}),
		http:     hc,
		secure:   u.Scheme == "https",
	}
	if c.ClientSecret == "" {
		// Public client: nothing stable to derive from, so sessions end on restart.
		a.key = make([]byte, 32)
		if _, err := rand.Read(a.key); err != nil {
			return nil, err
		}
	} else {
		// Derived from the secret, so sessions survive restarts and work across replicas.
		a.key = sign([]byte(c.ClientSecret), "nixtrack cookie key")
	}
	return a, nil
}

func sign(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(msg)) // a hash never fails to write
	return m.Sum(nil)
}

// mac includes the cookie name, which keeps one cookie from passing as the other.
func (a *OIDC) mac(name, payload string) []byte {
	return sign(a.key, name+"|"+payload)
}

func (a *OIDC) setCookie(w http.ResponseWriter, name string, v any, ttl time.Duration) {
	c := &http.Cookie{Name: name, Path: "/", HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteLaxMode, MaxAge: -1}
	if v != nil {
		b, err := json.Marshal(v)
		if err != nil {
			panic(err) // only plain structs are passed in
		}
		p := base64.RawURLEncoding.EncodeToString(b)
		c.Value = p + "." + base64.RawURLEncoding.EncodeToString(a.mac(name, p))
		c.MaxAge = int(ttl.Seconds())
	}
	http.SetCookie(w, c)
}

// readCookie fills v from a cookie with a valid signature. Callers check Exp.
func (a *OIDC) readCookie(r *http.Request, name string, v any) bool {
	c, err := r.Cookie(name)
	if err != nil {
		return false
	}
	p, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return false
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, a.mac(name, p)) {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(p)
	return err == nil && json.Unmarshal(b, v) == nil
}

// localPath keeps the post-login redirect on this site.
func localPath(p string) string {
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || !strings.HasPrefix(p, "/") ||
		strings.HasPrefix(p, "//") || strings.Contains(p, `\`) || strings.HasPrefix(u.Path, "/auth/") {
		return "/"
	}
	return p
}

func (a *OIDC) Wrap(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/login", a.login)
	mux.HandleFunc("GET "+OIDCCallback, a.callback)
	mux.HandleFunc("GET /auth/logout", func(w http.ResponseWriter, _ *http.Request) {
		a.setCookie(w, SessionCookie, nil, 0)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<!doctype html><meta name="viewport" content="width=device-width">`+
			`<title>Logged out</title><p>Logged out of nixtrack. <a href="/">Log in again</a>`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		var s Session
		if a.readCookie(r, SessionCookie, &s) && time.Now().Unix() < s.Exp {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), oidcKey{}, &s)))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet || strings.HasPrefix(r.URL.Path, "/api/") {
			http.Error(w, "login required", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/auth/login?rd="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
	})
	return mux
}

func (a *OIDC) login(w http.ResponseWriter, r *http.Request) {
	f := flow{
		State:    oauth2.GenerateVerifier(), // 32 random bytes, base64url
		Nonce:    oauth2.GenerateVerifier(),
		Verifier: oauth2.GenerateVerifier(),
		Return:   localPath(r.URL.Query().Get("rd")),
		Exp:      time.Now().Add(flowTTL).Unix(),
	}
	a.setCookie(w, flowCookie, f, flowTTL)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, a.oauth.AuthCodeURL(f.State, oidc.Nonce(f.Nonce), oauth2.S256ChallengeOption(f.Verifier)),
		http.StatusFound)
}

func (a *OIDC) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	var f flow
	if !a.readCookie(r, flowCookie, &f) || time.Now().Unix() >= f.Exp ||
		subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.State)) != 1 {
		http.Error(w, "The login expired or was started in another tab. Open / to try again.", http.StatusBadRequest)
		return
	}
	a.setCookie(w, flowCookie, nil, 0) // one use
	if e := q.Get("error"); e != "" {
		slog.Warn("login refused by the identity provider", "error", e, "description", q.Get("error_description"))
		http.Error(w, "The identity provider refused the login: "+e, http.StatusForbidden)
		return
	}
	s, err := a.exchange(r.Context(), q.Get("code"), &f)
	if err != nil {
		slog.Warn("login failed", "err", err)
		http.Error(w, "Login failed. Open / to try again.", http.StatusForbidden)
		return
	}
	slog.Info("login", "sub", s.Sub)
	s.Exp = time.Now().Add(sessionTTL).Unix()
	a.setCookie(w, SessionCookie, s, sessionTTL)
	http.Redirect(w, r, localPath(f.Return), http.StatusFound)
}

// exchange trades the code for an ID token, verifies it and returns who it
// names, without an expiry.
func (a *OIDC) exchange(ctx context.Context, code string, f *flow) (*Session, error) {
	tok, err := a.oauth.Exchange(oidc.ClientContext(ctx, a.http), code, oauth2.VerifierOption(f.Verifier))
	if err != nil {
		return nil, err
	}
	raw, ok := tok.Extra("id_token").(string)
	if !ok || raw == "" {
		return nil, errors.New("the token response has no id_token")
	}
	id, err := a.verifier.Verify(oidc.ClientContext(ctx, a.http), raw)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(f.Nonce)) != 1 {
		return nil, errors.New("the id_token nonce does not match")
	}
	var c struct {
		Name     string `json:"preferred_username"`
		Email    string `json:"email"`
		Verified any    `json:"email_verified"` // some providers send it as a string
	}
	if err := id.Claims(&c); err != nil {
		return nil, err
	}
	s := &Session{Sub: id.Subject, Name: c.Name}
	// An address nobody checked could be anyone's: it must not make an admin.
	if v, ok := c.Verified.(bool); (ok && v) || c.Verified == "true" {
		s.Email = c.Email
	}
	return s, nil
}
