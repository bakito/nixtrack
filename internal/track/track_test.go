package track

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"nixtrack/internal/cache"
	"nixtrack/internal/parse"
	"nixtrack/internal/store"
	"nixtrack/internal/testsite"
)

func fake(t *testing.T, ghDown bool) *Tracker {
	t.Helper()
	return fakeWith(t, ghDown, nil)
}

// fakeWith lets a test answer a request itself: pre returns true when it did.
func fakeWith(t *testing.T, ghDown bool, pre func(http.ResponseWriter, *http.Request) bool) *Tracker {
	t.Helper()
	srv := testsite.New(t, ghDown, pre)
	a, err := New(Config{GitHubURL: srv.URL + "/", LogsURL: srv.URL, HydraURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// withRedis returns a Tracker of its own on the given Redis, like one replica.
func withRedis(t *testing.T, mr *miniredis.Miniredis) *Tracker {
	t.Helper()
	a := fake(t, false)
	rs, err := store.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	a.UseRedis(rs)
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
	s := fake(t, false).Status(context.Background(), "kubexporter")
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
	s := fake(t, true).Status(context.Background(), "kubexporter")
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
			Runs:    []parse.Run{{New: "0.11.1", Outcome: "pr", PR: 1, Time: m}},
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
	s := a.Status(context.Background(), "kubexporter")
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

// Opening a package starts its history; the sampler adds to it once an hour,
// whichever replica runs it.
func TestQueueHistory(t *testing.T) {
	mr := miniredis.RunT(t)
	a, b := withRedis(t, mr), withRedis(t, mr)
	ctx := t.Context()

	if s := a.Status(ctx, "nosuchpackage"); s.Target != "" || len(s.QueueHistory) != 0 {
		t.Fatalf("unknown package: %+v", s)
	}
	if mr.Exists(store.Prefix + "hist:seen") {
		t.Error("a name without a package is tracked")
	}

	s := a.Status(ctx, "kubexporter")
	want := []store.QueuePoint{{Time: testsite.QueueAt, Position: 5535, Total: 28400}}
	if !reflect.DeepEqual(s.QueueHistory, want) {
		t.Fatalf("first view: %+v", s.QueueHistory)
	}
	now := time.Now()
	if _, err := a.redis.Seen(ctx, "absent", now); err != nil { // tracked, but not in the queue
		t.Fatal(err)
	}

	// The same queue page again, from both replicas: one writes, nothing changes.
	a.sample(ctx, now)
	b.sample(ctx, now)
	if got := b.Status(ctx, "kubexporter").QueueHistory; !reflect.DeepEqual(got, want) {
		t.Errorf("after sampling the same page: %+v", got)
	}
	gone, err := a.redis.Points(ctx, "absent", time.Time{})
	if err != nil || !reflect.DeepEqual(gone, []store.QueuePoint{{Time: testsite.QueueAt, Total: 28400}}) {
		t.Errorf("not in the queue: %+v %v", gone, err)
	}
	if n := len(mr.Keys()); n == 0 || mr.TTL(store.Prefix+"hist:queue:kubexporter") != store.HistKeep {
		t.Errorf("%d keys, expiry %v", n, mr.TTL(store.Prefix+"hist:queue:kubexporter"))
	}

	// In one hour only one replica gets the claim.
	later := now.Add(store.HistEvery)
	x, err1 := a.redis.Claim(ctx, later)
	y, err2 := b.redis.Claim(ctx, later)
	if err1 != nil || err2 != nil || !x || y {
		t.Errorf("claims: %v %v %v %v", x, y, err1, err2)
	}

	// Points come back oldest first, and old ones go with the next write.
	for _, d := range []time.Duration{-store.HistKeep - time.Hour, -2 * time.Hour, -time.Hour} {
		pos := map[string]int{"kubexporter": int(-d / time.Hour)}
		if err := a.redis.Record(ctx, testsite.QueueAt.Add(d), 100, pos); err != nil {
			t.Fatal(err)
		}
	}
	pts, err := a.redis.Points(ctx, "kubexporter", time.Time{})
	if err != nil || len(pts) != 4 || pts[0].Position != int(store.HistKeep/time.Hour)+1 || pts[3] != want[0] {
		t.Fatalf("%+v %v", pts, err)
	}
	if err := a.redis.Record(ctx, testsite.QueueAt.Add(time.Hour), 100, map[string]int{"kubexporter": 7}); err != nil {
		t.Fatal(err)
	}
	pts, _ = a.redis.Points(ctx, "kubexporter", time.Time{})
	if len(pts) != 4 || pts[0].Position != 2 || pts[3].Position != 7 {
		t.Errorf("after the old point went: %+v", pts)
	}
}

func TestThin(t *testing.T) {
	p := make([]store.QueuePoint, 2161)
	for i := range p {
		p[i].Position = i
	}
	got := thin(p, histMaxShown)
	if len(got) > histMaxShown+1 || len(got) < histMaxShown/2 || got[0].Position != 0 || got[len(got)-1].Position != 2160 {
		t.Errorf("%d points, %d to %d", len(got), got[0].Position, got[len(got)-1].Position)
	}
	if len(thin(p[:10], histMaxShown)) != 10 {
		t.Error("a short history was thinned")
	}
}

// Without a Redis, and with one that is down, the status has no history.
func TestNoHistory(t *testing.T) {
	a := fake(t, false)
	a.sample(t.Context(), time.Now())
	if s := a.Status(t.Context(), "kubexporter"); s.QueueHistory != nil || s.Target == "" {
		t.Errorf("without Redis: %+v", s.QueueHistory)
	}
	mr := miniredis.RunT(t)
	a = withRedis(t, mr)
	mr.Close()
	a.sample(t.Context(), time.Now())
	if s := a.Status(t.Context(), "kubexporter"); s.QueueHistory != nil || s.Target == "" || len(s.Errors) != 0 {
		t.Errorf("Redis down: %+v %v", s.QueueHistory, s.Errors)
	}
}

func TestRedisStats(t *testing.T) {
	if st := fake(t, false).RedisStats(t.Context()); st.State != "off" || st.Packages == nil {
		t.Errorf("without Redis: %+v", st)
	}
	mr := miniredis.RunT(t)
	a := withRedis(t, mr)
	ctx := t.Context()
	for i := range 3 {
		fn := func() (string, error) { return "v", nil }
		if _, err := cache.Memo(ctx, a.cache, fmt.Sprint("k", i), time.Hour, fn); err != nil {
			t.Fatal(err)
		}
	}
	if err := mr.Set("other", "not ours"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, pkg := range []string{"old", "new"} {
		if _, err := a.redis.Seen(ctx, pkg, t0.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 {
		if err := a.redis.Record(ctx, t0.Add(time.Duration(i)*time.Hour), 10, map[string]int{"new": i + 1}); err != nil {
			t.Fatal(err)
		}
	}
	st := a.RedisStats(ctx)
	want := []store.TrackedPackage{{Name: "new", Opened: t0.Add(time.Hour), Points: 2}, {Name: "old", Opened: t0}}
	if st.State != "up" || st.CacheKeys != 3 || st.Keys != 6 || !reflect.DeepEqual(st.Packages, want) ||
		st.Users == nil || len(st.Users) != 0 {
		t.Errorf("%+v", st)
	}
	now := time.Now().UTC().Truncate(time.Second)
	at := func(i int) time.Time { return now.Add(time.Duration(i) * time.Second) }
	for i, u := range []struct{ user, pkg string }{
		{"github:alice", "old"}, {"oidc:bob@example.org", "new"}, {"github:alice", "new"}, {"github:alice", "old"},
	} {
		if err := a.redis.Searched(ctx, u.user, u.pkg, at(i)); err != nil {
			t.Fatal(err)
		}
	}
	users := []store.TrackedUser{
		{Name: "alice", Login: "github", Seen: at(3), Packages: []store.SearchedPackage{
			{Name: "old", At: at(3)}, {Name: "new", At: at(2)},
		}},
		{Name: "bob@example.org", Login: "oidc", Seen: at(1), Packages: []store.SearchedPackage{{Name: "new", At: at(1)}}},
	}
	// The keys of the users are not cache entries.
	if st := a.RedisStats(ctx); st.CacheKeys != 3 || st.Keys != 9 || !reflect.DeepEqual(st.Users, users) {
		t.Errorf("users: %+v", st)
	}
	a.cache.Failed("test", errors.New("boom"))
	if st := a.RedisStats(ctx); st.State != "up" || !st.Paused {
		t.Errorf("paused: %+v", st)
	}
	mr.Close()
	if st := a.RedisStats(ctx); st.State != "down" || st.Error == "" || st.Packages == nil {
		t.Errorf("Redis down: %+v", st)
	}
}

// go is not under pkgs/by-name: all-packages.nix says where it is, and is
// read once for each branch, not for each package.
func TestOutsideByName(t *testing.T) {
	var tops atomic.Int32
	a := fakeWith(t, false, func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/all-packages.nix") {
			tops.Add(1)
		}
		return false
	})
	for _, pkg := range []string{"go", "go_latest"} {
		s := a.Status(context.Background(), pkg)
		if s.Master != "1.27.5" || s.Errors["master"] != "" {
			t.Fatalf("%s: master %q, errors %v", pkg, s.Master, s.Errors)
		}
	}
	if n := tops.Load(); n != 6 {
		t.Errorf("all-packages.nix read %d times, want 6", n)
	}
	s := a.Status(context.Background(), "python3")
	if s.Master != "" || s.Channels[0].Error != "not found in nixpkgs on this branch" {
		t.Errorf("python3: master %q, channel %+v", s.Master, s.Channels[0])
	}
}
