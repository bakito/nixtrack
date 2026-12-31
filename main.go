// nixtrack shows where a nixpkgs package is in its update cycle:
// upstream release, r-ryantm queue, bot run, pull request, Hydra, channels.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var indexHTML []byte

var pkgRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_+-]*$`)

type entry struct {
	mu   sync.Mutex
	body string
	at   time.Time
	err  error
}

type App struct {
	http            *http.Client
	token           string
	logs, gh, hydra string
	apiTTL          time.Duration
	mu              sync.Mutex
	cache           map[string]*entry
	sem             chan struct{}
}

var errNotFound = errors.New("not found")

// get fetches u and caches the result for ttl. When a refresh fails, the last
// good body is served; its age is not hidden, as callers show fetch errors only
// when there is nothing to show.
func (a *App) get(ctx context.Context, u, accept string, ttl time.Duration) (string, error) {
	a.mu.Lock()
	e := a.cache[u]
	if e == nil {
		e = &entry{}
		a.cache[u] = e
	}
	a.mu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.at.IsZero() {
		if e.err != nil {
			ttl = min(ttl, time.Minute)
		}
		if time.Since(e.at) < ttl {
			if e.body != "" {
				return e.body, nil
			}
			return "", e.err
		}
	}
	a.sem <- struct{}{}
	body, err := a.fetch(ctx, u, accept)
	<-a.sem
	if ctx.Err() != nil && err != nil {
		return "", err // do not cache a cancelled request
	}
	e.at, e.err = time.Now(), err
	if err == nil {
		e.body = body
	} else if errors.Is(err, errNotFound) {
		e.body = ""
	} else if e.body != "" {
		slog.Warn("serving stale response", "url", u, "err", err)
		return e.body, nil
	}
	return e.body, err
}

func (a *App) fetch(ctx context.Context, u, accept string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "nixtrack (self-hosted nixpkgs update tracker)")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if strings.HasPrefix(u, a.gh+"/") {
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if a.token != "" {
			req.Header.Set("Authorization", "Bearer "+a.token)
		}
	}
	res, err := a.http.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	switch {
	case err != nil:
		return "", err
	case res.StatusCode == 404:
		return "", errNotFound
	case (res.StatusCode == 403 || res.StatusCode == 429) && strings.HasPrefix(u, a.gh+"/"):
		return "", fmt.Errorf("GitHub API refused the request (HTTP %d), usually the rate limit or a bad GITHUB_TOKEN", res.StatusCode)
	case res.StatusCode != 200:
		return "", fmt.Errorf("HTTP %d from %s", res.StatusCode, req.URL.Host)
	}
	return string(b), nil
}

func (a *App) getJSON(ctx context.Context, u string, ttl time.Duration, v any) error {
	accept := "application/json"
	if strings.HasPrefix(u, a.gh+"/") {
		accept = "application/vnd.github+json"
	}
	s, err := a.get(ctx, u, accept, ttl)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(s), v)
}

type Release struct {
	Version   string    `json:"version"`
	Published time.Time `json:"published"`
	URL       string    `json:"url"`
}
type PR struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	State     string     `json:"state"` // open, merged, closed
	Author    string     `json:"author"`
	Created   time.Time  `json:"created"`
	Merged    *time.Time `json:"merged,omitempty"`
	URL       string     `json:"url"`
	Base      string     `json:"base,omitempty"`
	Mergeable string     `json:"mergeable,omitempty"`
}
type Channel struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
	Reached bool   `json:"reached"`
}
type Build struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	System  string `json:"system"`
	OK      bool   `json:"ok"`
	Status  int    `json:"status"`
	Time    int64  `json:"time"`
	URL     string `json:"url"`
	Error   string `json:"error,omitempty"`
	Missing bool   `json:"missing,omitempty"`
}
type Stage struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	State  string `json:"state"` // done, active, failed, pending, unknown
	Text   string `json:"text"`
	Detail string `json:"detail,omitempty"`
	URL    string `json:"url,omitempty"`
}
type Status struct {
	Package  string            `json:"package"`
	Target   string            `json:"target"`
	Master   string            `json:"master"`
	Checked  time.Time         `json:"checked"`
	NextRun  *time.Time        `json:"nextRun,omitempty"`
	Stages   []Stage           `json:"stages"`
	Release  *Release          `json:"release,omitempty"`
	Queue    *Queue            `json:"queue,omitempty"`
	Runs     []Run             `json:"runs"`
	PRs      []PR              `json:"prs"`
	Channels []Channel         `json:"channels"`
	Builds   []Build           `json:"builds"`
	Errors   map[string]string `json:"errors"`
}

var stableRe = regexp.MustCompile(`^refs/heads/nixos-(\d\d\.\d\d)$`)

// branches lists what to check. Stable releases come from the API, so the
// list does not need an edit every six months.
func (a *App) branches(ctx context.Context) ([]string, error) {
	out := []string{"master", "nixos-unstable-small", "nixpkgs-unstable", "nixos-unstable"}
	var refs []struct{ Ref string }
	err := a.getJSON(ctx, a.gh+"/repos/NixOS/nixpkgs/git/matching-refs/heads/nixos-", 24*time.Hour, &refs)
	var st []string
	for _, r := range refs {
		if m := stableRe.FindStringSubmatch(r.Ref); m != nil {
			st = append(st, m[1])
		}
	}
	slices.Sort(st)
	slices.Reverse(st)
	for _, v := range st[:min(2, len(st))] {
		out = append(out, "nixos-"+v)
	}
	return out, err
}

func (a *App) status(ctx context.Context, pkg string) *Status {
	s := &Status{Package: pkg, Checked: time.Now().UTC(), Errors: map[string]string{}, Runs: []Run{}, PRs: []PR{}, Builds: []Build{}}
	var mu sync.Mutex
	fail := func(k string, err error) {
		if err != nil {
			mu.Lock()
			s.Errors[k] = err.Error()
			mu.Unlock()
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		b, err := a.get(ctx, a.logs+"/~supervisor/queue.html", "", 15*time.Minute)
		if err == nil {
			q := parseQueue(b, pkg)
			if q.Total == 0 {
				err = errors.New("the queue page format was not recognised")
			} else {
				s.Queue = &q
			}
		}
		fail("queue", err)
	})
	wg.Go(func() {
		runs, err := a.runs(ctx, pkg)
		s.Runs = runs
		fail("logs", err)
	})
	wg.Go(func() {
		prs, err := a.prs(ctx, pkg)
		s.PRs = prs
		fail("prs", err)
	})
	systems := []string{"x86_64-linux", "aarch64-linux", "aarch64-darwin"}
	s.Builds = make([]Build, len(systems))
	for i, sys := range systems {
		wg.Go(func() { s.Builds[i] = a.build(ctx, pkg, sys) })
	}
	wg.Go(func() {
		br, err := a.branches(ctx)
		fail("stable channels", err)
		s.Channels = make([]Channel, len(br))
		var cw sync.WaitGroup
		var src string
		for i, b := range br {
			cw.Go(func() {
				c := Channel{Name: b}
				u := fmt.Sprintf("%s/repos/NixOS/nixpkgs/contents/pkgs/by-name/%s/%s/package.nix?ref=%s", a.gh, strings.ToLower(pkg[:min(2, len(pkg))]), pkg, b)
				body, err := a.get(ctx, u, "application/vnd.github.raw+json", a.apiTTL)
				if errors.Is(err, errNotFound) {
					c.Error = "not in pkgs/by-name on this branch"
				} else if err != nil {
					c.Error = err.Error()
				}
				c.Version = first(pkgVerRe, body)
				if err == nil && c.Version == "" {
					c.Error = "no literal version in package.nix"
				}
				if i == 0 {
					src = body
				}
				s.Channels[i] = c
			})
		}
		cw.Wait()
		s.Master = s.Channels[0].Version
		if s.Master == "" {
			fail("master", errors.New(s.Channels[0].Error))
		}
		owner, repo := first(ownerRe, src), first(repoRe, src)
		if owner == "" || repo == "" {
			return
		}
		var r struct {
			Tag       string    `json:"tag_name"`
			Published time.Time `json:"published_at"`
			URL       string    `json:"html_url"`
		}
		err = a.getJSON(ctx, fmt.Sprintf("%s/repos/%s/%s/releases/latest", a.gh, url.PathEscape(owner), url.PathEscape(repo)), a.apiTTL, &r)
		if err == nil {
			s.Release = &Release{strings.TrimPrefix(r.Tag, "v"), r.Published, r.URL}
		}
		fail("release", err)
	})
	wg.Wait()
	derive(s)
	return s
}

const maxRuns = 30

func (a *App) runs(ctx context.Context, pkg string) ([]Run, error) {
	base := a.logs + "/" + pkg + "/"
	b, err := a.get(ctx, base, "", 5*time.Minute)
	if errors.Is(err, errNotFound) {
		return []Run{}, errors.New("the bot has no logs for this package")
	} else if err != nil {
		return []Run{}, err
	}
	runs := parseIndex(b, base)
	if len(runs) > maxRuns {
		runs = runs[len(runs)-maxRuns:]
	}
	var wg sync.WaitGroup
	for i := range runs {
		ttl := 365 * 24 * time.Hour // finished logs never change
		if i == len(runs)-1 {
			ttl = 5 * time.Minute
		}
		wg.Go(func() {
			body, err := a.get(ctx, runs[i].URL, "", ttl)
			if err != nil {
				runs[i].Reason = err.Error()
				return
			}
			parseLog(&runs[i], body, time.Now())
		})
	}
	wg.Wait()
	return runs, nil
}

func (a *App) prs(ctx context.Context, pkg string) ([]PR, error) {
	out := []PR{}
	var r struct {
		Items []struct {
			Number  int
			Title   string
			State   string
			URL     string    `json:"html_url"`
			Created time.Time `json:"created_at"`
			User    struct{ Login string }
			PR      struct {
				Merged *time.Time `json:"merged_at"`
			} `json:"pull_request"`
		}
	}
	q := url.Values{"q": {"repo:NixOS/nixpkgs is:pr in:title " + pkg}, "sort": {"created"}, "order": {"desc"}, "per_page": {"30"}}
	if err := a.getJSON(ctx, a.gh+"/search/issues?"+q.Encode(), a.apiTTL, &r); err != nil {
		return out, err
	}
	title := regexp.MustCompile(`(^|[\s,])` + regexp.QuoteMeta(pkg) + `:`)
	for _, i := range r.Items {
		if !title.MatchString(i.Title) {
			continue
		}
		p := PR{Number: i.Number, Title: i.Title, State: i.State, Author: i.User.Login, Created: i.Created, Merged: i.PR.Merged, URL: i.URL}
		if p.Merged != nil {
			p.State = "merged"
		}
		if p.State == "open" { // details only matter while it is open
			var d struct {
				Base  struct{ Ref string }
				State string `json:"mergeable_state"`
			}
			if a.getJSON(ctx, fmt.Sprintf("%s/repos/NixOS/nixpkgs/pulls/%d", a.gh, p.Number), a.apiTTL, &d) == nil {
				p.Base, p.Mergeable = d.Base.Ref, d.State
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func (a *App) build(ctx context.Context, pkg, system string) Build {
	b := Build{System: system, URL: a.hydra + "/job/nixpkgs/unstable/" + pkg + "." + system}
	var r []struct {
		ID        int
		NixName   string `json:"nixname"`
		Status    int    `json:"buildstatus"`
		Timestamp int64
	}
	q := url.Values{"nr": {"1"}, "project": {"nixpkgs"}, "jobset": {"unstable"}, "job": {pkg + "." + system}}
	if err := a.getJSON(ctx, a.hydra+"/api/latestbuilds?"+q.Encode(), 15*time.Minute, &r); err != nil {
		b.Error = err.Error()
		return b
	}
	if len(r) == 0 {
		b.Missing = true
		return b
	}
	b.ID, b.Name, b.Status, b.OK, b.Time = r[0].ID, r[0].NixName, r[0].Status, r[0].Status == 0, r[0].Timestamp
	b.URL = fmt.Sprintf("%s/build/%d", a.hydra, b.ID)
	return b
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	pkg := flag.String("pkg", "", "default package (optional)")
	flag.Parse()
	if *pkg != "" && !pkgRe.MatchString(*pkg) {
		slog.Error("invalid package name", "pkg", *pkg)
		os.Exit(1)
	}
	a := newApp(os.Getenv("GITHUB_TOKEN"))
	slog.Info("nixtrack listening", "url", "http://"+*addr, "defaultPackage", *pkg, "githubToken", a.token != "")
	srv := &http.Server{Addr: *addr, Handler: a.routes(*pkg), ReadHeaderTimeout: 10 * time.Second}
	slog.Error("server stopped", "err", srv.ListenAndServe())
	os.Exit(1)
}

func newApp(token string) *App {
	ttl := 15 * time.Minute // about 32 calls an hour; the limit without a token is 60
	if token != "" {
		ttl = 3 * time.Minute
	}
	return &App{
		http: &http.Client{Timeout: 45 * time.Second}, token: token, apiTTL: ttl,
		logs: "https://nixpkgs-update-logs.nixos.org", gh: "https://api.github.com", hydra: "https://hydra.nixos.org",
		cache: map[string]*entry{}, sem: make(chan struct{}, 8),
	}
}

func (a *App) routes(def string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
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
		if !pkgRe.MatchString(pkg) {
			http.Error(w, "invalid package name", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(a.status(r.Context(), pkg))
	})
	return mux
}
