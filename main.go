// nixtrack shows where a nixpkgs package is in its update cycle:
// upstream release, r-ryantm queue, bot run, pull request, Hydra, channels.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/go-github/v94/github"
	"golang.org/x/oauth2/endpoints"
)

//go:embed index.html
var indexHTML []byte

// Icon and wordmark for the page, made from img/ for the dark header.
//
//go:embed static
var staticFS embed.FS

// pkgRe bounds the length too: the name goes into URLs and cache keys.
var pkgRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_+-]{0,99}$`)

// ghNameRe is what a GitHub owner or repository name may look like. The values
// come from package.nix and go into an API path, so nothing else gets through.
var ghNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)

func ghName(s string) bool { return ghNameRe.MatchString(s) && s != "." && s != ".." }

type entry struct {
	mu  sync.Mutex
	val any
	at  time.Time
	ttl time.Duration // of the last call, for the sweep
	err error
}

type App struct {
	http        *http.Client
	gh          *github.Client
	ghOpts      []github.ClientOptionsFunc // everything but the token, for per-user clients
	hasToken    bool
	logs, hydra string
	apiTTL      time.Duration
	mu          sync.Mutex
	cache       map[string]*entry
	store       store           // shared cache behind the one in memory; nil without Redis
	storeDown   atomic.Int64    // UnixNano until which the store is left alone after a failure
	hist        history         // queue positions over time; nil without Redis
	redis       *redisStore     // for the statistics view; nil without Redis
	admins      map[string]bool // names of either login, in lower case, that may see the statistics
	openAdmin   bool            // without a login: everyone may see the statistics
	sem         chan struct{}
	limit       *limiter
}

var errNotFound = errors.New("not found")

// The queue page is written every 15 minutes.
const (
	queuePath = "/~supervisor/queue.html"
	queueTTL  = 15 * time.Minute
)

// errTTL is the longest a failed fetch is cached, whatever the ttl asked for.
const errTTL = time.Minute

// memo runs fn and caches its result under key for ttl. When a refresh fails,
// the last good value is served; its age is not hidden, as callers show fetch
// errors only when there is nothing to show. fn must not call memo itself.
//
// With a shared store, a value another replica fetched is used as long as it
// is fresh, and results are written there for the others.
func memo[T any](ctx context.Context, a *App, key string, ttl time.Duration, fn func() (T, error)) (T, error) {
	var zero T
	a.mu.Lock()
	e := a.cache[key]
	if e == nil {
		if len(a.cache) >= maxEntries {
			a.sweepLocked(time.Now())
		}
		e = &entry{}
		a.cache[key] = e
	}
	a.mu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	full := ttl
	if !e.at.IsZero() {
		if e.err != nil {
			ttl = min(ttl, errTTL)
		}
		if time.Since(e.at) < ttl {
			if v, ok := e.val.(T); ok {
				return v, nil
			}
			return zero, e.err
		}
	}
	if s := a.load(ctx, key); s != nil {
		age := time.Since(s.At)
		var v T
		switch {
		case s.NotFound:
			if age < min(full, errTTL) {
				e.at, e.ttl, e.err, e.val = s.At, full, errNotFound, nil
				return zero, errNotFound
			}
		case json.Unmarshal(s.Val, &v) != nil:
			slog.Warn("unreadable value in the shared cache", "key", key)
		case age < full:
			e.at, e.ttl, e.err, e.val = s.At, full, nil, v
			return v, nil
		default:
			// Stale: kept to be served if the fetch below fails, unless this
			// process has a newer value of its own.
			if _, ok := e.val.(T); !ok || s.At.After(e.at) {
				e.val = v
			}
		}
	}
	select {
	case a.sem <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	v, err := fn()
	<-a.sem
	if err != nil && (ctx.Err() != nil || userBad(ctx)) {
		return zero, err // do not cache a canceled request or one made with a rejected user token
	}
	if err != nil && userOf(ctx) != nil && !errors.Is(err, errNotFound) {
		// A failure with a user's token may be that user's alone (their rate
		// limit): it must not reach the others through the shared cache.
		if old, ok := e.val.(T); ok {
			return old, nil
		}
		return zero, err
	}
	e.at, e.ttl, e.err = time.Now(), ttl, err
	if err == nil {
		e.val = v
		a.save(ctx, key, full, v, false)
		return v, nil
	}
	if errors.Is(err, errNotFound) {
		e.val = nil
		a.save(ctx, key, full, nil, true)
	} else if old, ok := e.val.(T); ok {
		slog.Warn("serving stale response", "key", key, "err", err)
		return old, nil
	}
	return zero, err
}

// get fetches a page of the logs site or Hydra and caches the body.
func (a *App) get(ctx context.Context, u, accept string, ttl time.Duration) (string, error) {
	return memo(ctx, a, u, ttl, func() (string, error) { return a.fetch(ctx, u, accept) })
}

func (a *App) fetch(ctx context.Context, u, accept string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	if accept != "" {
		req.Header.Set("Accept", accept)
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
	case res.StatusCode == http.StatusNotFound:
		return "", errNotFound
	case res.StatusCode != http.StatusOK:
		return "", fmt.Errorf("HTTP %d from %s", res.StatusCode, req.URL.Host)
	}
	return string(b), nil
}

func (a *App) getJSON(ctx context.Context, u string, ttl time.Duration, v any) error {
	s, err := a.get(ctx, u, "application/json", ttl)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(s), v)
}

// ghErr turns go-github errors into the messages shown on the page.
func ghErr(err error) error {
	var rl *github.RateLimitError
	var ab *github.AbuseRateLimitError
	var er *github.ErrorResponse
	code := 0
	switch {
	case err == nil:
		return nil
	case errors.As(err, &rl), errors.As(err, &ab):
		code = http.StatusForbidden
	case errors.As(err, &er) && er.Response != nil:
		code = er.Response.StatusCode
	}
	switch code {
	case http.StatusNotFound:
		return errNotFound
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return fmt.Errorf("GitHub API refused the request (HTTP %d), usually the rate limit or a bad token", code)
	}
	return err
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
	Package string     `json:"package"`
	Target  string     `json:"target"`
	Master  string     `json:"master"`
	Checked time.Time  `json:"checked"`
	NextRun *time.Time `json:"nextRun,omitempty"`
	Stages  []Stage    `json:"stages"`
	Release *Release   `json:"release,omitempty"`
	Queue   *Queue     `json:"queue,omitempty"`
	// QueueHistory is there only with a Redis, oldest first.
	QueueHistory []QueuePoint      `json:"queueHistory,omitempty"`
	Runs         []Run             `json:"runs"`
	PRs          []PR              `json:"prs"`
	Channels     []Channel         `json:"channels"`
	Builds       []Build           `json:"builds"`
	Errors       map[string]string `json:"errors"`
}

var stableRe = regexp.MustCompile(`^refs/heads/nixos-(\d\d\.\d\d)$`)

// branches lists what to check. Stable releases come from the API, so the
// list does not need an edit every six months.
func (a *App) branches(ctx context.Context) ([]string, error) {
	out := []string{"master", "nixos-unstable-small", "nixpkgs-unstable", "nixos-unstable"}
	refs, err := memo(ctx, a, "gh:refs", 24*time.Hour, func() ([]*github.Reference, error) {
		gh, _ := a.hub(ctx)
		r, _, err := gh.Git.ListMatchingRefs(ctx, "NixOS", "nixpkgs", "heads/nixos-")
		return r, ghErr(err)
	})
	var st []string
	for _, r := range refs {
		if m := stableRe.FindStringSubmatch(r.GetRef()); m != nil {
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
	s := &Status{
		Package: pkg,
		Checked: time.Now().UTC(),
		Errors:  map[string]string{},
		Runs:    []Run{},
		PRs:     []PR{},
		Builds:  []Build{},
	}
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
		b, err := a.get(ctx, a.logs+queuePath, "", queueTTL)
		if err == nil {
			q := parseQueue(b, pkg)
			if q.Total == 0 {
				err = errors.New("the queue page format was not recognized")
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
				path := fmt.Sprintf("pkgs/by-name/%s/%s/package.nix", strings.ToLower(pkg[:min(2, len(pkg))]), pkg)
				gh, ttl := a.hub(ctx)
				body, err := memo(ctx, a, "gh:file:"+b+":"+path, ttl, func() (string, error) {
					f, _, _, err := gh.Repositories.GetContents(
						ctx,
						"NixOS",
						"nixpkgs",
						path,
						&github.RepositoryContentGetOptions{Ref: b},
					)
					if err != nil {
						return "", ghErr(err)
					}
					if f == nil {
						return "", errNotFound
					}
					return f.GetContent()
				})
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
		if !ghName(owner) || !ghName(repo) { // also: not there, or a Nix expression
			return
		}
		gh, ttl := a.hub(ctx)
		r, err := memo(ctx, a, "gh:release:"+owner+"/"+repo, ttl, func() (*github.RepositoryRelease, error) {
			r, _, err := gh.Repositories.GetLatestRelease(ctx, owner, repo)
			return r, ghErr(err)
		})
		if err == nil {
			s.Release = &Release{strings.TrimPrefix(r.GetTagName(), "v"), r.GetPublishedAt().Time, r.GetHTMLURL()}
		}
		fail("release", err)
	})
	wg.Wait()
	derive(s)
	a.track(ctx, s)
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
			// Only the parsed run is kept, not the log. The modification time is
			// in the key, so a log that was written to again is read again.
			key := fmt.Sprintf("run:%s@%d", runs[i].URL, runs[i].Time.Unix())
			r, err := memo(ctx, a, key, ttl, func() (Run, error) {
				body, err := a.fetch(ctx, runs[i].URL, "")
				if err != nil {
					return Run{}, err
				}
				r := runs[i]
				parseLog(&r, body)
				return r, nil
			})
			if err != nil {
				runs[i].Reason = err.Error()
				return
			}
			if r.Outcome == "failed" && time.Since(r.Time) < 30*time.Minute {
				r.Outcome, r.Reason = "running", "Log is still being written"
			}
			runs[i] = r
		})
	}
	wg.Wait()
	return runs, nil
}

func (a *App) prs(ctx context.Context, pkg string) ([]PR, error) {
	out := []PR{}
	gh, ttl := a.hub(ctx)
	res, err := memo(ctx, a, "gh:search:"+pkg, ttl, func() (*github.IssuesSearchResult, error) {
		r, _, err := gh.Search.Issues(ctx, "repo:NixOS/nixpkgs is:pr in:title "+pkg,
			&github.SearchOptions{Sort: "created", Order: "desc", PerPage: 30})
		return r, ghErr(err)
	})
	if err != nil {
		return out, err
	}
	title := regexp.MustCompile(`(^|[\s,])` + regexp.QuoteMeta(pkg) + `:`)
	for _, i := range res.Issues {
		if !title.MatchString(i.GetTitle()) {
			continue
		}
		p := PR{
			Number:  i.GetNumber(),
			Title:   i.GetTitle(),
			State:   i.GetState(),
			Author:  i.GetUser().GetLogin(),
			Created: i.GetCreatedAt().Time,
			URL:     i.GetHTMLURL(),
		}
		if l := i.GetPullRequestLinks(); l != nil && l.MergedAt != nil {
			p.Merged, p.State = &l.MergedAt.Time, "merged"
		}
		if p.State == "open" { // details only matter while it is open
			d, err := memo(ctx, a, fmt.Sprintf("gh:pr:%d", p.Number), ttl, func() (*github.PullRequest, error) {
				d, _, err := gh.PullRequests.Get(ctx, "NixOS", "nixpkgs", p.Number)
				return d, ghErr(err)
			})
			if err == nil {
				p.Base, p.Mergeable = d.GetBase().GetRef(), d.GetMergeableState()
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
	defAddr := "127.0.0.1:8080"
	if v := os.Getenv("NIXTRACK_ADDR"); v != "" {
		defAddr = v
	}
	addr := flag.String("addr", defAddr, "listen address; the default can be set with NIXTRACK_ADDR")
	pkg := flag.String("pkg", "", "default package (optional)")
	health := flag.Bool("health", false, "ask the nixtrack listening on -addr whether it is healthy, and exit with 0 or 1")
	openAdmin := flag.Bool("open-admin", os.Getenv("NIXTRACK_OPEN_ADMIN") == "true",
		"without a login: show the Redis statistics to everyone; the default can be set with NIXTRACK_OPEN_ADMIN=true")
	flag.Parse()
	if *health {
		// For a container healthcheck: the image has no shell and no curl.
		if err := checkHealth(*addr); err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			os.Exit(1)
		}
		return
	}
	if *pkg != "" && !pkgRe.MatchString(*pkg) {
		slog.Error("invalid package name", "pkg", *pkg)
		os.Exit(1)
	}
	a, err := newApp(os.Getenv("GITHUB_TOKEN"), "")
	if err != nil {
		slog.Error("cannot create GitHub client", "err", err)
		os.Exit(1)
	}
	rs, err := redisFromEnv()
	if err != nil {
		slog.Error("invalid Redis configuration", "err", err)
		os.Exit(1)
	}
	if rs != nil {
		a.store, a.hist, a.redis = rs, rs, rs
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := rs.ping(ctx); err != nil {
			// Not fatal: an outage later is tolerated too.
			slog.Warn("Redis is not reachable, starting without the shared cache for now", "err", err)
		}
		cancel()
	}
	a.admins, a.openAdmin = adminsFromEnv(), *openAdmin
	hasLogin := os.Getenv("GITHUB_CLIENT_ID") != "" || os.Getenv("OIDC_ISSUER") != ""
	if err := checkAdmins(len(a.admins) > 0, a.openAdmin, hasLogin); err != nil {
		slog.Error("invalid admin configuration", "err", err)
		os.Exit(1)
	}
	h := a.routes(*pkg)
	gc, err := githubFromEnv()
	if err != nil {
		slog.Error("invalid GitHub login configuration", "err", err)
		os.Exit(1)
	}
	oc, err := oidcFromEnv()
	if err != nil {
		slog.Error("invalid OIDC configuration", "err", err)
		os.Exit(1)
	}
	if gc != nil {
		gl, err := newGHLogin(a, gc, endpoints.GitHub)
		if err != nil {
			slog.Error("cannot set up GitHub login", "err", err)
			os.Exit(1)
		}
		gl.required = oc == nil // with OIDC, that login is the gate
		h = gl.wrap(h)
	}
	if oc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		au, err := newAuth(ctx, oc, a.http)
		cancel()
		if err != nil {
			slog.Error("cannot set up OIDC login", "err", err)
			os.Exit(1)
		}
		h = au.wrap(h)
	}
	go func() {
		for range time.Tick(10 * time.Minute) {
			a.sweep(time.Now())
		}
	}()
	if rs != nil {
		go a.sampleLoop(context.Background())
	}
	slog.Info("nixtrack listening", "url", "http://"+*addr, "defaultPackage", *pkg, "githubToken", a.hasToken,
		"oidc", oc != nil, "githubLogin", gc != nil, "redis", rs != nil, "admins", len(a.admins), "openAdmin", a.openAdmin)
	srv := &http.Server{
		Addr: *addr, Handler: secure(a.probes(h)), MaxHeaderBytes: 64 << 10,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 2 * time.Minute, // a first load waits for many upstream calls
		IdleTimeout:  2 * time.Minute,
	}
	slog.Error("server stopped", "err", srv.ListenAndServe())
	os.Exit(1)
}

const userAgent = "nixtrack (self-hosted nixpkgs update tracker)"

// probes answers the health checks in front of the logins, as whoever asks
// them has no session.
//
//   - /healthz: the process serves requests.
//   - /readyz: the same, and in the body whether the Redis answers. A Redis
//     that is down does not make nixtrack unready: it works without it.
func (a *App) probes(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		redis := "off"
		if a.store != nil {
			ctx, cancel := context.WithTimeout(r.Context(), storeTimeout)
			redis = "up"
			if a.store.ping(ctx) != nil {
				redis = "down"
			}
			cancel()
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok", "redis": redis})
	})
	mux.Handle("/", next)
	return mux
}

// adminsFromEnv reads NIXTRACK_ADMINS: names separated by commas or spaces,
// kept in lower case. A name counts for both logins: as a GitHub login, and
// as a subject, user name or verified address of the OIDC login.
func adminsFromEnv() map[string]bool {
	m := map[string]bool{}
	for _, n := range strings.FieldsFunc(os.Getenv("NIXTRACK_ADMINS"), func(r rune) bool { return r == ',' || r == ' ' }) {
		m[strings.ToLower(n)] = true
	}
	return m
}

// checkAdmins keeps the two ways to the statistics apart: named admins need
// a login, and the statistics for everyone are only for a server without one.
func checkAdmins(named, open, login bool) error {
	switch {
	case open && named:
		return errors.New("-open-admin and NIXTRACK_ADMINS exclude each other")
	case open && login:
		return errors.New(
			"-open-admin is for a server without a login; with OIDC_ISSUER or GITHUB_CLIENT_ID, use NIXTRACK_ADMINS",
		)
	case named && !login:
		return errors.New("NIXTRACK_ADMINS names users of a login, so it needs one: OIDC_ISSUER or GITHUB_CLIENT_ID")
	}
	return nil
}

// ghAdmin reports whether a GitHub login is named in NIXTRACK_ADMINS.
func (a *App) ghAdmin(login string) bool {
	return login != "" && a.admins[strings.ToLower(login)]
}

// oidcAdmin reports whether the OIDC session of the request belongs to
// someone named in NIXTRACK_ADMINS.
func (a *App) oidcAdmin(ctx context.Context) bool {
	s, ok := ctx.Value(oidcKey{}).(*session)
	if !ok {
		return false
	}
	for _, n := range []string{s.Sub, s.Name, s.Email} {
		if n != "" && a.admins[strings.ToLower(n)] {
			return true
		}
	}
	return false
}

// isAdmin reports whether the request comes from an admin of either login.
// The names are the ones the login gave; they are read from its cookie.
// With -open-admin, which excludes a login, everyone is one.
func (a *App) isAdmin(ctx context.Context) bool {
	if a.openAdmin {
		return true
	}
	if u := userOf(ctx); u != nil && a.ghAdmin(u.login) {
		return true
	}
	return a.oidcAdmin(ctx)
}

// writeUser answers /api/user: what the page shows about the visitor. login
// is the GitHub login, empty when there is none.
func (a *App) writeUser(w http.ResponseWriter, r *http.Request, login string, hasGH, required bool) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(struct {
		Login    string `json:"login"`
		GitHub   bool   `json:"github,omitempty"` // the GitHub login is configured
		Required bool   `json:"required,omitempty"`
		Admin    bool   `json:"admin,omitempty"` // may see the Redis statistics
	}{login, hasGH, required, a.openAdmin || a.ghAdmin(login) || a.oidcAdmin(r.Context())})
}

// checkHealth asks the nixtrack that listens on addr for /healthz.
func checkHealth(addr string) error {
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

// newApp takes the GitHub API base URL; empty means api.github.com.
func newApp(token, ghBase string) (*App, error) {
	ttl := 15 * time.Minute // about 32 calls an hour; the limit without a token is 60
	if token != "" {
		ttl = 3 * time.Minute
	}
	hc := &http.Client{Timeout: 45 * time.Second}
	opts := []github.ClientOptionsFunc{github.WithTimeout(hc.Timeout), github.WithUserAgent(userAgent)}
	if ghBase != "" {
		opts = append(opts, github.WithURLs(&ghBase, nil))
	}
	all := opts
	if token != "" {
		all = append(slices.Clone(opts), github.WithAuthToken(token))
	}
	gh, err := github.NewClient(all...)
	if err != nil {
		return nil, err
	}
	return &App{
		http: hc, gh: gh, ghOpts: opts, hasToken: token != "", apiTTL: ttl,
		logs: "https://nixpkgs-update-logs.nixos.org", hydra: "https://hydra.nixos.org",
		cache: map[string]*entry{}, sem: make(chan struct{}, 8),
		limit: newLimiter(30, 2*time.Second),
	}, nil
}

func (a *App) routes(def string) http.Handler {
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
		if len(a.admins) == 0 && !a.openAdmin {
			http.NotFound(w, r)
			return
		}
		a.writeUser(w, r, "", false, false)
	})
	// Statistics of the Redis, for the admins of either login. For everyone
	// else the path does not exist.
	mux.HandleFunc("GET /api/redis", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !a.isAdmin(r.Context()) {
			http.NotFound(w, r)
			return
		}
		if ok, wait := a.limit.allow(clientKey(r), time.Now()); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			http.Error(w, "too many requests, try again in a moment", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(a.redisStats(r.Context())); err != nil {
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
		if !pkgRe.MatchString(pkg) {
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
		s := a.status(r.Context(), pkg)
		if u := userOf(r.Context()); u != nil && u.bad.Load() {
			// GitHub rejected the user's token: end that login. Where the login is
			// optional, answer with the server's own access.
			u.drop(w)
			if u.must {
				http.Error(w, "login required", http.StatusUnauthorized)
				return
			}
			s = a.status(r.Context(), pkg)
		}
		a.noteSearch(r.Context(), s)
		if err := json.NewEncoder(w).Encode(s); err != nil {
			slog.Warn("writing status", "pkg", pkg, "err", err)
		}
	})
	return mux
}
