package login

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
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
	"sync/atomic"
	"time"

	"github.com/google/go-github/v94/github"
	"golang.org/x/oauth2"
)

const (
	GitHubCookie   = "nixtrack_github"
	ghFlowCookie   = "nixtrack_github_login"
	ghSessionTTL   = 30 * 24 * time.Hour
	GitHubCallback = "/auth/github/callback"
)

type GitHubConfig struct {
	ClientID, ClientSecret, RedirectURL string
}

// GitHubFromEnv returns nil when GITHUB_CLIENT_ID is not set: no GitHub login.
func GitHubFromEnv() (*GitHubConfig, error) {
	c := &GitHubConfig{
		ClientID:     os.Getenv("GITHUB_CLIENT_ID"),
		ClientSecret: os.Getenv("GITHUB_CLIENT_SECRET"),
		RedirectURL:  os.Getenv("GITHUB_REDIRECT_URL"),
	}
	if c.ClientID == "" {
		if c.ClientSecret != "" || c.RedirectURL != "" {
			return nil, errors.New("GITHUB_CLIENT_ID is not set, but other GitHub login variables are")
		}
		return nil, nil //nolint:nilnil // no configuration is not an error
	}
	if c.ClientSecret == "" || c.RedirectURL == "" {
		return nil, errors.New("GITHUB_CLIENT_SECRET and GITHUB_REDIRECT_URL are required with GITHUB_CLIENT_ID")
	}
	return c, nil
}

// User is the GitHub login of one request. Bad is set when GitHub answers
// 401 to the user's token.
type User struct {
	Login  string
	Client *github.Client
	Bad    atomic.Bool
	Must   bool                      // the login is required: there is no server access to fall back to
	Drop   func(http.ResponseWriter) // ends the login in the browser
}

type ghUserKey struct{}

// UserOf returns the GitHub login of a request, or nil.
func UserOf(ctx context.Context) *User {
	if u, ok := ctx.Value(ghUserKey{}).(*User); ok {
		return u
	}
	return nil
}

// UserBad reports whether GitHub rejected the token of the login of a request.
func UserBad(ctx context.Context) bool {
	u := UserOf(ctx)
	return u != nil && u.Bad.Load()
}

type watch401 struct{ u *User }

func (t watch401) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && res.StatusCode == http.StatusUnauthorized {
		t.u.Bad.Store(true)
	}
	return res, err
}

// GitHub is the login with GitHub. It makes the GitHub API calls of a
// logged-in user with that user's own token and rate limit. The token is kept
// in an encrypted cookie only.
type GitHub struct {
	http   *http.Client               // for the token exchange
	opts   []github.ClientOptionsFunc // of the GitHub client, without a token
	admins *Admins
	oauth  oauth2.Config
	aead   cipher.AEAD
	secure bool
	// Required closes the API to everyone who is not logged in. It is off
	// when an OIDC login in front already does that.
	Required bool
}

type ghSession struct {
	Login string `json:"login"`
	Token string `json:"token"`
	Exp   int64  `json:"exp"`
}

type ghFlow struct {
	State    string `json:"state"`
	Verifier string `json:"verifier"`
	Return   string `json:"return"`
	Exp      int64  `json:"exp"`
}

// NewGitHub sets up the login with GitHub. hc makes the token exchange, opts
// are the options of the GitHub clients of the users, and admins says which
// of them the page calls an admin.
func NewGitHub(
	c *GitHubConfig, ep oauth2.Endpoint, hc *http.Client, opts []github.ClientOptionsFunc, admins *Admins,
) (*GitHub, error) {
	u, err := url.Parse(c.RedirectURL)
	if err != nil || u.Host == "" || u.Path != GitHubCallback || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("GITHUB_REDIRECT_URL must look like https://HOST%s, got %q", GitHubCallback, c.RedirectURL)
	}
	// Derived from the secret, so logins survive restarts and work across replicas.
	block, err := aes.NewCipher(sign([]byte(c.ClientSecret), "nixtrack github cookie key"))
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &GitHub{
		http: hc, opts: opts, admins: admins,
		// No scopes: the token can read public data only.
		oauth: oauth2.Config{
			ClientID: c.ClientID, ClientSecret: c.ClientSecret, RedirectURL: c.RedirectURL, Endpoint: ep,
		},
		aead:   aead,
		secure: u.Scheme == "https",
	}, nil
}

// setCookie encrypts v; the cookie name is bound in, which keeps one cookie
// from passing as the other. A nil v deletes the cookie.
func (g *GitHub) setCookie(w http.ResponseWriter, name string, v any, ttl time.Duration) {
	c := &http.Cookie{Name: name, Path: "/", HttpOnly: true, Secure: g.secure, SameSite: http.SameSiteLaxMode, MaxAge: -1}
	if v != nil {
		b, err := json.Marshal(v)
		if err != nil {
			panic(err) // only plain structs are passed in
		}
		nonce := make([]byte, g.aead.NonceSize())
		_, _ = rand.Read(nonce) // never fails
		c.Value = base64.RawURLEncoding.EncodeToString(g.aead.Seal(nonce, nonce, b, []byte(name)))
		c.MaxAge = int(ttl.Seconds())
	}
	http.SetCookie(w, c)
}

// readCookie fills v from a cookie this server encrypted. Callers check Exp.
func (g *GitHub) readCookie(r *http.Request, name string, v any) bool {
	c, err := r.Cookie(name)
	if err != nil {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	n := g.aead.NonceSize()
	if err != nil || len(b) < n {
		return false
	}
	b, err = g.aead.Open(nil, b[:n], b[n:], []byte(name))
	return err == nil && json.Unmarshal(b, v) == nil
}

func (g *GitHub) newUser(login, token string) (*User, error) {
	u := &User{Login: login, Must: g.Required, Drop: func(w http.ResponseWriter) { g.setCookie(w, GitHubCookie, nil, 0) }}
	var err error
	u.Client, err = github.NewClient(append(append([]github.ClientOptionsFunc{}, g.opts...),
		github.WithAuthToken(token), github.WithTransport(watch401{u}))...)
	return u, err
}

// user returns the login of a request, or nil.
func (g *GitHub) user(r *http.Request) *User {
	var s ghSession
	if !g.readCookie(r, GitHubCookie, &s) || time.Now().Unix() >= s.Exp || s.Token == "" {
		return nil
	}
	u, err := g.newUser(s.Login, s.Token)
	if err != nil {
		slog.Warn("cannot create the GitHub client of a user", "err", err)
		return nil
	}
	return u
}

func (g *GitHub) Wrap(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/github/login", g.login)
	mux.HandleFunc("GET "+GitHubCallback, g.callback)
	mux.HandleFunc("GET /auth/github/logout", func(w http.ResponseWriter, r *http.Request) {
		g.setCookie(w, GitHubCookie, nil, 0)
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, localPath(r.URL.Query().Get("rd")), http.StatusFound)
	})
	// The page asks this to show who is logged in.
	mux.HandleFunc("GET /api/user", func(w http.ResponseWriter, r *http.Request) {
		login := ""
		if u := g.user(r); u != nil {
			login = u.Login
		}
		g.admins.WriteUser(w, r, login, true, g.Required)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		u := g.user(r)
		if u != nil {
			r = r.WithContext(context.WithValue(r.Context(), ghUserKey{}, u))
		} else if g.Required && strings.HasPrefix(r.URL.Path, "/api/") {
			// The page itself stays open: it is where the login link is.
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "login required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
	return mux
}

func (g *GitHub) login(w http.ResponseWriter, r *http.Request) {
	f := ghFlow{
		State:    oauth2.GenerateVerifier(), // 32 random bytes, base64url
		Verifier: oauth2.GenerateVerifier(),
		Return:   localPath(r.URL.Query().Get("rd")),
		Exp:      time.Now().Add(flowTTL).Unix(),
	}
	g.setCookie(w, ghFlowCookie, f, flowTTL)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, g.oauth.AuthCodeURL(f.State, oauth2.S256ChallengeOption(f.Verifier)), http.StatusFound)
}

func (g *GitHub) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	var f ghFlow
	if !g.readCookie(r, ghFlowCookie, &f) || time.Now().Unix() >= f.Exp ||
		subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.State)) != 1 {
		http.Error(w, "The GitHub login expired or was started in another tab. Open / to try again.",
			http.StatusBadRequest)
		return
	}
	g.setCookie(w, ghFlowCookie, nil, 0) // one use
	if e := q.Get("error"); e != "" {
		slog.Warn("login refused by GitHub", "error", e, "description", q.Get("error_description"))
		http.Error(w, "GitHub refused the login: "+e, http.StatusForbidden)
		return
	}
	ctx := context.WithValue(r.Context(), oauth2.HTTPClient, g.http)
	tok, err := g.oauth.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(f.Verifier))
	var me *github.User
	if err == nil {
		var u *User
		if u, err = g.newUser("", tok.AccessToken); err == nil {
			me, _, err = u.Client.Users.Get(r.Context(), "")
		}
	}
	if err != nil {
		slog.Warn("GitHub login failed", "err", err)
		http.Error(w, "GitHub login failed. Open / to try again.", http.StatusForbidden)
		return
	}
	exp := time.Now().Add(ghSessionTTL)
	if !tok.Expiry.IsZero() && tok.Expiry.Before(exp) { // GitHub Apps can issue tokens that expire
		exp = tok.Expiry
	}
	slog.Info("GitHub login", "login", me.GetLogin())
	g.setCookie(w, GitHubCookie, ghSession{Login: me.GetLogin(), Token: tok.AccessToken, Exp: exp.Unix()}, time.Until(exp))
	http.Redirect(w, r, localPath(f.Return), http.StatusFound)
}
