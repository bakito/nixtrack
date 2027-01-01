// Package web serves the page of nixtrack and its API, and holds what keeps
// one visitor from using up the server: the request limit per client and the
// response headers.
package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"nixtrack/internal/login"
	"nixtrack/internal/track"
)

//go:embed index.html
var indexSrc []byte

// The page with the version of this build at its bottom.
var indexHTML = bytes.ReplaceAll(indexSrc, []byte("{{version}}"), []byte(html.EscapeString(version())))

// version is the version of this build as Go recorded it from git: the tag
// for a release, a pseudo-version for a build in between, "dev" where there
// is none, as with go run.
func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

// Icon and wordmark for the page, made from img/ for the dark header.
//
//go:embed static
var staticFS embed.FS

// Server serves the page and its API.
type Server struct {
	t      *track.Tracker
	admins *login.Admins
	limit  *limiter
}

func New(t *track.Tracker, admins *login.Admins) *Server {
	return &Server{t: t, admins: admins, limit: newLimiter(30, 2*time.Second)}
}

// Routes serves the page, its files and the API. def is the package shown
// when none is asked for; it may be empty.
func (a *Server) Routes(def string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if _, err := w.Write(indexHTML); err != nil {
			slog.Warn("writing page", "err", err)
		}
	})
	files := http.FileServerFS(staticFS)
	mux.HandleFunc("GET /static/{file}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		files.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFileFS(w, r, staticFS, "static/favicon.ico")
	})
	// Without the GitHub login, whose handler comes before this one, the page
	// only needs to know whether to link the statistics.
	mux.HandleFunc("GET /api/user", func(w http.ResponseWriter, r *http.Request) {
		if !a.admins.Enabled() {
			http.NotFound(w, r)
			return
		}
		a.admins.WriteUser(w, r, "", false, false)
	})
	// Statistics of the Redis, for the admins of either login. For everyone
	// else the path does not exist.
	mux.HandleFunc("GET /api/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !a.admins.Is(r.Context()) {
			http.NotFound(w, r)
			return
		}
		if ok, wait := a.limit.allow(clientKey(r), time.Now()); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			http.Error(w, "too many requests, try again in a moment", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(a.t.RedisStats(r.Context())); err != nil {
			slog.Warn("writing Redis statistics", "err", err)
		}
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		pkg := r.URL.Query().Get("pkg")
		if pkg == "" {
			pkg = def
		}
		if pkg == "" { // no package asked for and no default: nothing to show
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !track.ValidName(pkg) {
			http.Error(w, "invalid package name", http.StatusBadRequest)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if ok, wait := a.limit.allow(clientKey(r), time.Now()); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			http.Error(w, "too many requests, try again in a moment", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		s := a.t.Status(r.Context(), pkg)
		if u := login.UserOf(r.Context()); u != nil && u.Bad.Load() {
			// GitHub rejected the user's token: end that login. Where the login is
			// optional, answer with the server's own access.
			u.Drop(w)
			if u.Must {
				http.Error(w, "login required", http.StatusUnauthorized)
				return
			}
			s = a.t.Status(r.Context(), pkg)
		}
		a.t.NoteSearch(r.Context(), s)
		if err := json.NewEncoder(w).Encode(s); err != nil {
			slog.Warn("writing status", "pkg", pkg, "err", err)
		}
	})
	return mux
}

// Probes answers the health checks in front of the logins, as whoever asks
// them has no session.
//
//   - /healthz: the process serves requests.
//   - /readyz: the same, and in the body whether the Redis answers. A Redis
//     that is down does not make nixtrack unready: it works without it.
func (a *Server) Probes(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "redis": a.t.RedisState(r.Context())})
	})
	mux.Handle("/", next)
	return mux
}

// CheckHealth asks the nixtrack that listens on addr for /healthz.
func CheckHealth(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "localhost" // it listens on all addresses
	}
	hc := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet,
		"http://"+net.JoinHostPort(host, port)+"/healthz", http.NoBody)
	if err != nil {
		return err
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return nil
}
