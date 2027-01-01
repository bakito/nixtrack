// Package track shows where a nixpkgs package is in its update cycle:
// upstream release, r-ryantm queue, bot run, pull request, Hydra, channels.
package track

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v94/github"

	"nixtrack/internal/cache"
	"nixtrack/internal/login"
	"nixtrack/internal/parse"
	"nixtrack/internal/store"
)

// pkgRe bounds the length too: the name goes into URLs and cache keys.
var pkgRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_+-]{0,99}$`)

// ghNameRe is what a GitHub owner or repository name may look like. The values
// come from package.nix and go into an API path, so nothing else gets through.
var ghNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)

func ghName(s string) bool { return ghNameRe.MatchString(s) && s != "." && s != ".." }

// ValidName reports whether pkg can be the name of a package.
func ValidName(pkg string) bool { return pkgRe.MatchString(pkg) }

// Tracker reads where a package is in its update cycle.
type Tracker struct {
	// HTTP is the client for everything but the GitHub API. The logins use it too.
	HTTP *http.Client
	// GitHubOptions are those of the GitHub client without the token, for the
	// clients of logged-in users.
	GitHubOptions []github.ClientOptionsFunc
	HasToken      bool // the server has a GitHub token of its own

	gh          *github.Client
	logs, hydra string
	apiTTL      time.Duration
	cache       *cache.Cache
	redis       *store.Redis // queue history, searches and statistics; nil without Redis
}

// Config is what a Tracker reads from. The URLs are there for the tests:
// empty means the real site.
type Config struct {
	Token     string // of the server for the GitHub API; optional
	GitHubURL string // base URL of the GitHub API
	LogsURL   string // the logs of nixpkgs-update
	HydraURL  string
}

func New(c Config) (*Tracker, error) {
	ttl := 15 * time.Minute // about 32 calls an hour; the limit without a token is 60
	if c.Token != "" {
		ttl = 3 * time.Minute
	}
	hc := &http.Client{Timeout: 45 * time.Second}
	opts := []github.ClientOptionsFunc{github.WithTimeout(hc.Timeout), github.WithUserAgent(userAgent)}
	if c.GitHubURL != "" {
		opts = append(opts, github.WithURLs(&c.GitHubURL, nil))
	}
	all := opts
	if c.Token != "" {
		all = append(slices.Clone(opts), github.WithAuthToken(c.Token))
	}
	gh, err := github.NewClient(all...)
	if err != nil {
		return nil, err
	}
	return &Tracker{
		HTTP: hc, GitHubOptions: opts, HasToken: c.Token != "", gh: gh, apiTTL: ttl,
		logs:  cmp.Or(c.LogsURL, "https://nixpkgs-update-logs.nixos.org"),
		hydra: cmp.Or(c.HydraURL, "https://hydra.nixos.org"),
		cache: cache.New(8),
	}, nil
}

// UseRedis puts a Redis behind the cache and starts the queue history and
// the record of searches.
func (a *Tracker) UseRedis(rs *store.Redis) {
	a.redis = rs
	a.cache.UseStore(rs)
}

// Sweep drops what the cache in memory no longer needs.
func (a *Tracker) Sweep(now time.Time) { a.cache.Sweep(now) }

// hub returns the GitHub client and cache time for a request: those of the
// logged-in user when there is one, the server's own otherwise. The cache is
// shared either way, as all of the data is public.
func (a *Tracker) hub(ctx context.Context) (*github.Client, time.Duration) {
	if u := login.UserOf(ctx); u != nil && !u.Bad.Load() {
		return u.Client, userTTL
	}
	return a.gh, a.apiTTL
}

// The queue page is written every 15 minutes.
const (
	queuePath = "/~supervisor/queue.html"
	queueTTL  = 15 * time.Minute
)

// userTTL is the cache time for GitHub data asked for with a user's token.
const userTTL = 3 * time.Minute

const userAgent = "nixtrack (self-hosted nixpkgs update tracker)"

// get fetches a page of the logs site or Hydra and caches the body.
func (a *Tracker) get(ctx context.Context, u, accept string, ttl time.Duration) (string, error) {
	return cache.Memo(ctx, a.cache, u, ttl, func() (string, error) { return a.fetch(ctx, u, accept) })
}

func (a *Tracker) fetch(ctx context.Context, u, accept string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	res, err := a.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	switch {
	case err != nil:
		return "", err
	case res.StatusCode == http.StatusNotFound:
		return "", cache.ErrNotFound
	case res.StatusCode != http.StatusOK:
		return "", fmt.Errorf("HTTP %d from %s", res.StatusCode, req.URL.Host)
	}
	return string(b), nil
}

func (a *Tracker) getJSON(ctx context.Context, u string, ttl time.Duration, v any) error {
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
		return cache.ErrNotFound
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
	Package string       `json:"package"`
	Target  string       `json:"target"`
	Master  string       `json:"master"`
	Checked time.Time    `json:"checked"`
	NextRun *time.Time   `json:"nextRun,omitempty"`
	Stages  []Stage      `json:"stages"`
	Release *Release     `json:"release,omitempty"`
	Queue   *parse.Queue `json:"queue,omitempty"`
	// QueueHistory is there only with a Redis, oldest first.
	QueueHistory []store.QueuePoint `json:"queueHistory,omitempty"`
	Runs         []parse.Run        `json:"runs"`
	PRs          []PR               `json:"prs"`
	Channels     []Channel          `json:"channels"`
	Builds       []Build            `json:"builds"`
	Errors       map[string]string  `json:"errors"`
}

var stableRe = regexp.MustCompile(`^refs/heads/nixos-(\d\d\.\d\d)$`)

// branches lists what to check. Stable releases come from the API, so the
// list does not need an edit every six months.
func (a *Tracker) branches(ctx context.Context) ([]string, error) {
	out := []string{"master", "nixos-unstable-small", "nixpkgs-unstable", "nixos-unstable"}
	refs, err := cache.Memo(ctx, a.cache, "gh:refs", 24*time.Hour, func() ([]*github.Reference, error) {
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

// all-packages.nix says where the packages outside pkgs/by-name are. It is
// large and packages rarely move, so it is kept for longer than the rest.
const (
	topPath = "pkgs/top-level/all-packages.nix"
	topTTL  = 6 * time.Hour
)

// file reads a file of nixpkgs on a branch.
func (a *Tracker) file(ctx context.Context, branch, path string, ttl time.Duration) (string, error) {
	gh, _ := a.hub(ctx)
	return cache.Memo(ctx, a.cache, "gh:file:"+branch+":"+path, ttl, func() (string, error) {
		f, _, _, err := gh.Repositories.GetContents(
			ctx,
			"NixOS",
			"nixpkgs",
			path,
			&github.RepositoryContentGetOptions{Ref: branch},
		)
		if err != nil {
			return "", ghErr(err)
		}
		if f == nil {
			return "", cache.ErrNotFound
		}
		return f.GetContent()
	})
}

// source reads the file that defines pkg on a branch: the one all-packages.nix
// names, as for go, and the one under pkgs/by-name otherwise. all-packages.nix
// comes first because it is cached for all packages, so a package outside
// pkgs/by-name does not cost a failed request every time.
func (a *Tracker) source(ctx context.Context, branch, pkg string) (string, error) {
	_, ttl := a.hub(ctx)
	byName := parse.ByName(pkg)
	if top, err := a.file(ctx, branch, topPath, topTTL); err == nil {
		if path := parse.Locate(top, pkg); path != "" && path != byName {
			body, err := a.file(ctx, branch, path, ttl)
			if !errors.Is(err, cache.ErrNotFound) {
				return body, err
			}
			// The package may have moved since all-packages.nix was read.
		}
	}
	return a.file(ctx, branch, byName, ttl)
}

// Status reads everything about pkg. What could not be read is in Errors.
func (a *Tracker) Status(ctx context.Context, pkg string) *Status {
	s := &Status{
		Package: pkg,
		Checked: time.Now().UTC(),
		Errors:  map[string]string{},
		Runs:    []parse.Run{},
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
			q := parse.QueuePage(b, pkg)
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
				body, err := a.source(ctx, b, pkg)
				if errors.Is(err, cache.ErrNotFound) {
					c.Error = "not found in nixpkgs on this branch"
				} else if err != nil {
					c.Error = err.Error()
				}
				c.Version = parse.Version(body)
				if err == nil && c.Version == "" {
					c.Error = "no literal version in the file of the package"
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
		owner, repo := parse.Source(src)
		if !ghName(owner) || !ghName(repo) { // also: not there, or a Nix expression
			return
		}
		gh, ttl := a.hub(ctx)
		r, err := cache.Memo(ctx, a.cache, "gh:release:"+owner+"/"+repo, ttl, func() (*github.RepositoryRelease, error) {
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

func (a *Tracker) runs(ctx context.Context, pkg string) ([]parse.Run, error) {
	base := a.logs + "/" + pkg + "/"
	b, err := a.get(ctx, base, "", 5*time.Minute)
	if errors.Is(err, cache.ErrNotFound) {
		return []parse.Run{}, errors.New("the bot has no logs for this package")
	} else if err != nil {
		return []parse.Run{}, err
	}
	runs := parse.Index(b, base)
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
			// in the key, so a log that was written to again is read again. The
			// number in it goes up when parse.Log reads a log in another way.
			key := fmt.Sprintf("run3:%s@%d", runs[i].URL, runs[i].Time.Unix())
			r, err := cache.Memo(ctx, a.cache, key, ttl, func() (parse.Run, error) {
				body, err := a.fetch(ctx, runs[i].URL, "")
				if err != nil {
					return parse.Run{}, err
				}
				r := runs[i]
				parse.Log(&r, body)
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

func (a *Tracker) prs(ctx context.Context, pkg string) ([]PR, error) {
	out := []PR{}
	gh, ttl := a.hub(ctx)
	res, err := cache.Memo(ctx, a.cache, "gh:search:"+pkg, ttl, func() (*github.IssuesSearchResult, error) {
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
			d, err := cache.Memo(ctx, a.cache, fmt.Sprintf("gh:pr:%d", p.Number), ttl, func() (*github.PullRequest, error) {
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

func (a *Tracker) build(ctx context.Context, pkg, system string) Build {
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
