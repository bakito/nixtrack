package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/go-github/v94/github"
)

// withRedis returns an App of its own on the given Redis, like one replica.
func withRedis(t *testing.T, mr *miniredis.Miniredis) *App {
	t.Helper()
	a := fake(t, false)
	rs, err := newRedisStore("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.c.Close() })
	a.store, a.hist, a.redis = rs, rs, rs
	return a
}

func never[T any](t *testing.T) func() (T, error) {
	t.Helper()
	return func() (T, error) {
		t.Error("fetched, but the value is in the shared cache")
		var zero T
		return zero, nil
	}
}

func roundTrip[T any](t *testing.T, mr *miniredis.Miniredis, key string, want T) {
	t.Helper()
	if _, err := memo(t.Context(), withRedis(t, mr), key, time.Hour, func() (T, error) { return want, nil }); err != nil {
		t.Fatal(key, err)
	}
	got, err := memo(t.Context(), withRedis(t, mr), key, time.Hour, never[T](t))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %+v, %v; want %+v", key, got, err, want)
	}
}

// Every type that memo is called with comes back from the store unchanged.
func TestStoreRoundTrip(t *testing.T) {
	mr := miniredis.RunT(t)
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	roundTrip(t, mr, "string", "<html>\x00 body ü</html>")
	roundTrip(t, mr, "run", Run{Date: "2026-12-24", Time: at, URL: "u", Outcome: "pr", Old: "1", New: "2", PR: 7})
	roundTrip(t, mr, "pr", &github.PullRequest{
		Number: new(7), Merged: new(true), MergedAt: &github.Timestamp{Time: at},
		Base: &github.PullRequestBranch{Ref: new("master")},
	})
	roundTrip(t, mr, "search", &github.IssuesSearchResult{
		Total: new(1), Issues: []*github.Issue{{Number: new(7), Title: new("t")}},
	})
	roundTrip(t, mr, "release", &github.RepositoryRelease{TagName: "v1", PublishedAt: &github.Timestamp{Time: at}})
	roundTrip(
		t,
		mr,
		"refs",
		[]*github.Reference{{Ref: new("refs/heads/x"), Object: &github.GitObject{SHA: new("abc")}}},
	)
}

func TestStoreExpiry(t *testing.T) {
	mr := miniredis.RunT(t)
	a := withRedis(t, mr)
	for key, ttl := range map[string]time.Duration{"short": time.Hour, "long": 365 * 24 * time.Hour} {
		if _, err := memo(t.Context(), a, key, ttl, func() (string, error) { return "v", nil }); err != nil {
			t.Fatal(err)
		}
	}
	if got := mr.TTL(storePrefix + "short"); got != time.Hour+cacheGrace {
		t.Errorf("short: expires in %v", got)
	}
	if got := mr.TTL(storePrefix + "long"); got != storeMaxTTL+cacheGrace {
		t.Errorf("long: expires in %v", got)
	}
}

// Not found is shared, but for no longer than a process caches it itself.
func TestStoreNotFound(t *testing.T) {
	mr := miniredis.RunT(t)
	missing := func() (string, error) { return "", errNotFound }
	if _, err := memo(t.Context(), withRedis(t, mr), "k", time.Hour, missing); !errors.Is(err, errNotFound) {
		t.Fatal(err)
	}
	if got := mr.TTL(storePrefix + "k"); got != errTTL {
		t.Errorf("expires in %v", got)
	}
	if _, err := memo(t.Context(), withRedis(t, mr), "k", time.Hour, never[string](t)); !errors.Is(err, errNotFound) {
		t.Errorf("second replica: %v", err)
	}
	mr.FastForward(errTTL + time.Second)
	v, err := memo(t.Context(), withRedis(t, mr), "k", time.Hour, func() (string, error) { return "now there", nil })
	if err != nil || v != "now there" {
		t.Errorf("after the error time: %q %v", v, err)
	}
}

// A failed fetch is not written, and a stale value in the store is served
// instead, also by a process that never had the value itself.
func TestStoreStaleOnFailure(t *testing.T) {
	mr := miniredis.RunT(t)
	old := func() (string, error) { return "old", nil }
	if _, err := memo(t.Context(), withRedis(t, mr), "k", time.Minute, old); err != nil {
		t.Fatal(err)
	}
	before, _ := mr.Get(storePrefix + "k")
	// The age is judged by the time in the entry, so it is made stale with a
	// ttl that is shorter than its age.
	time.Sleep(5 * time.Millisecond)
	calls := 0
	failing := func() (string, error) { calls++; return "", errors.New("HTTP 500") }
	v, err := memo(t.Context(), withRedis(t, mr), "k", time.Millisecond, failing)
	if err != nil || v != "old" || calls != 1 {
		t.Fatalf("%q %v after %d calls", v, err, calls)
	}
	if after, _ := mr.Get(storePrefix + "k"); after != before {
		t.Errorf("the failure changed the store: %s", after)
	}
	// Without a value anywhere, the error is returned and nothing is written.
	if _, err := memo(t.Context(), withRedis(t, mr), "other", time.Hour, failing); err == nil {
		t.Error("no error")
	}
	if mr.Exists(storePrefix + "other") {
		t.Error("an error was written to the store")
	}
}

// A failure with a user's token does not reach the store.
func TestStoreUserError(t *testing.T) {
	mr := miniredis.RunT(t)
	user := context.WithValue(t.Context(), ghUserKey{}, &ghUser{login: "alice"})
	refused := func() (string, error) { return "", errors.New("HTTP 403") }
	if _, err := memo(user, withRedis(t, mr), "k", time.Hour, refused); err == nil {
		t.Fatal("no error for the user")
	}
	if len(mr.Keys()) != 0 {
		t.Errorf("written: %v", mr.Keys())
	}
}

// Without the Redis the cache in memory does the work, and the store is left
// alone for a while instead of being asked for every key.
func TestStoreDown(t *testing.T) {
	mr := miniredis.RunT(t)
	a := withRedis(t, mr)
	mr.Close()
	calls := 0
	fn := func() (string, error) { calls++; return "v", nil }
	for range 2 {
		if v, err := memo(t.Context(), a, "k", time.Hour, fn); err != nil || v != "v" {
			t.Fatalf("%q %v", v, err)
		}
	}
	if calls != 1 {
		t.Errorf("%d fetches", calls)
	}
	if a.storeUp() {
		t.Error("the store is still asked")
	}
	a.storeDown.Store(0)
	if !a.storeUp() {
		t.Error("the store is not asked again after the pause")
	}
}

// An entry that cannot be read is a miss, not an error.
func TestStoreGarbage(t *testing.T) {
	mr := miniredis.RunT(t)
	for key, val := range map[string]string{
		"junk":  "not json",
		"type":  `{"at":"2026-12-24T10:00:00Z","val":{"a":1}}`, // not a string
		"empty": `{}`,
	} {
		if err := mr.Set(storePrefix+key, val); err != nil {
			t.Fatal(err)
		}
		v, err := memo(t.Context(), withRedis(t, mr), key, 100*365*24*time.Hour, func() (string, error) { return "fresh", nil })
		if err != nil || v != "fresh" {
			t.Errorf("%s: %q %v", key, v, err)
		}
	}
}

func TestRedisURL(t *testing.T) {
	const secret = "hunter2"
	_, err := newRedisStore("http://user:" + secret + "@host:6379")
	if err == nil {
		t.Fatal("no error for a URL that is not redis://")
	}
	if got := err.Error(); got == "" || strings.Contains(got, secret) {
		t.Errorf("error: %q", got)
	}
	t.Setenv("NIXTRACK_REDIS_URL", "")
	if s, err := redisFromEnv(); s != nil || err != nil {
		t.Errorf("not set: %v %v", s, err)
	}
	t.Setenv("NIXTRACK_REDIS_URL", "rediss://user:"+secret+"@host:6380/2")
	s, err := redisFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer s.c.Close()
	if o := s.c.Options(); o.TLSConfig == nil || o.DB != 2 || o.Password != secret || o.ReadTimeout != storeTimeout {
		t.Errorf("options: %+v", o)
	}
}

var queueAt = time.Date(2026, 12, 31, 21, 5, 37, 0, time.UTC) // of queueHTML

func TestParseQueuePositions(t *testing.T) {
	at, total, pos := parseQueuePositions(queueHTML)
	if !at.Equal(queueAt) || total != 28400 || len(pos) != 2 {
		t.Fatalf("%v %d %v", at, total, pos)
	}
	for _, pkg := range []string{"kubexporter", "zzz", "absent"} {
		q, want := parseQueue(queueHTML, pkg), 0
		for _, e := range q.Entries {
			want = e.Position
		}
		if pos[pkg] != want || q.Total != total || !queueTime(q.Updated).Equal(at) {
			t.Errorf("%s: %d, want %d", pkg, pos[pkg], want)
		}
	}
	if !queueTime("yesterday").IsZero() {
		t.Error("a time from nonsense")
	}
}

// Opening a package starts its history; the sampler adds to it once an hour,
// whichever replica runs it.
func TestQueueHistory(t *testing.T) {
	mr := miniredis.RunT(t)
	a, b := withRedis(t, mr), withRedis(t, mr)
	ctx := t.Context()

	if s := a.status(ctx, "nosuchpackage"); s.Target != "" || len(s.QueueHistory) != 0 {
		t.Fatalf("unknown package: %+v", s)
	}
	if mr.Exists(histSeenKey) {
		t.Error("a name without a package is tracked")
	}

	s := a.status(ctx, "kubexporter")
	want := []QueuePoint{{queueAt, 5535, 28400}}
	if !reflect.DeepEqual(s.QueueHistory, want) {
		t.Fatalf("first view: %+v", s.QueueHistory)
	}
	now := time.Now()
	if _, err := a.hist.seen(ctx, "absent", now); err != nil { // tracked, but not in the queue
		t.Fatal(err)
	}

	// The same queue page again, from both replicas: one writes, nothing changes.
	a.sample(ctx, now)
	b.sample(ctx, now)
	if got := b.status(ctx, "kubexporter").QueueHistory; !reflect.DeepEqual(got, want) {
		t.Errorf("after sampling the same page: %+v", got)
	}
	gone, err := a.hist.points(ctx, "absent", time.Time{})
	if err != nil || !reflect.DeepEqual(gone, []QueuePoint{{queueAt, 0, 28400}}) {
		t.Errorf("not in the queue: %+v %v", gone, err)
	}
	if n := len(mr.Keys()); n == 0 || mr.TTL(histQueueKey+"kubexporter") != histKeep {
		t.Errorf("%d keys, expiry %v", n, mr.TTL(histQueueKey+"kubexporter"))
	}

	// In one hour only one replica gets the claim.
	later := now.Add(histEvery)
	x, err1 := a.hist.claim(ctx, later)
	y, err2 := b.hist.claim(ctx, later)
	if err1 != nil || err2 != nil || !x || y {
		t.Errorf("claims: %v %v %v %v", x, y, err1, err2)
	}

	// Points come back oldest first, and old ones go with the next write.
	for _, d := range []time.Duration{-histKeep - time.Hour, -2 * time.Hour, -time.Hour} {
		if err := a.hist.record(ctx, queueAt.Add(d), 100, map[string]int{"kubexporter": int(-d / time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	pts, err := a.hist.points(ctx, "kubexporter", time.Time{})
	if err != nil || len(pts) != 4 || pts[0].Position != int(histKeep/time.Hour)+1 || pts[3] != want[0] {
		t.Fatalf("%+v %v", pts, err)
	}
	if err := a.hist.record(ctx, queueAt.Add(time.Hour), 100, map[string]int{"kubexporter": 7}); err != nil {
		t.Fatal(err)
	}
	pts, _ = a.hist.points(ctx, "kubexporter", time.Time{})
	if len(pts) != 4 || pts[0].Position != 2 || pts[3].Position != 7 {
		t.Errorf("after the old point went: %+v", pts)
	}
}

// Packages stop being sampled 30 days after they were last opened, and there
// is a most of them.
func TestHistoryBounds(t *testing.T) {
	mr := miniredis.RunT(t)
	a := withRedis(t, mr)
	ctx := t.Context()
	t0 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := range histMaxPkgs + 5 {
		first, err := a.hist.seen(ctx, fmt.Sprint("p", i), t0.Add(time.Duration(i)*time.Second))
		if err != nil || !first {
			t.Fatal(i, first, err)
		}
	}
	if first, _ := a.hist.seen(ctx, "p100", t0.Add(time.Hour)); first {
		t.Error("a tracked package is new again")
	}
	pkgs, err := a.hist.tracked(ctx, t0.Add(time.Hour))
	if err != nil || len(pkgs) != histMaxPkgs || pkgs[0] != "p5" || pkgs[len(pkgs)-1] != "p100" {
		t.Fatalf("%d tracked, %v", len(pkgs), err)
	}
	// p100 was opened an hour later than the others.
	pkgs, _ = a.hist.tracked(ctx, t0.Add(histSeenFor+30*time.Minute))
	if len(pkgs) != 1 || pkgs[0] != "p100" {
		t.Errorf("after 30 days: %v", pkgs)
	}
	if _, err := a.hist.seen(ctx, "new", t0.Add(histSeenFor+30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _ := mr.ZMembers(histSeenKey); len(n) != 2 {
		t.Errorf("old packages are still stored: %d", len(n))
	}
}

func TestThin(t *testing.T) {
	p := make([]QueuePoint, 2161)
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
	if s := a.status(t.Context(), "kubexporter"); s.QueueHistory != nil || s.Target == "" {
		t.Errorf("without Redis: %+v", s.QueueHistory)
	}
	mr := miniredis.RunT(t)
	a = withRedis(t, mr)
	mr.Close()
	a.sample(t.Context(), time.Now())
	if s := a.status(t.Context(), "kubexporter"); s.QueueHistory != nil || s.Target == "" || len(s.Errors) != 0 {
		t.Errorf("Redis down: %+v %v", s.QueueHistory, s.Errors)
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
	a := fake(t, false)
	h := secure(a.probes(locked))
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
	h = a.probes(locked)
	if code, body := get(h, "/readyz"); code != http.StatusOK || body != `{"redis":"up","status":"ok"}` {
		t.Errorf("readyz with Redis: %d %q", code, body)
	}
	mr.Close()
	if code, body := get(h, "/readyz"); code != http.StatusOK || body != `{"redis":"down","status":"ok"}` {
		t.Errorf("readyz with Redis down: %d %q", code, body)
	}
}

func TestCheckHealth(t *testing.T) {
	srv := httptest.NewServer(fake(t, false).probes(http.NotFoundHandler()))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	for _, addr := range []string{"127.0.0.1:" + port, ":" + port} {
		if err := checkHealth(addr); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	srv.Close()
	if checkHealth("127.0.0.1:"+port) == nil || checkHealth("nonsense") == nil {
		t.Error("healthy with nothing listening")
	}
}

// The statistics are for the GitHub logins named as admins; for everyone else
// the path does not exist.
func TestRedisStatsAccess(t *testing.T) {
	t.Setenv("NIXTRACK_ADMINS", "Alice, bob carol")
	mr := miniredis.RunT(t)
	a := withRedis(t, mr)
	a.admins = adminsFromEnv()
	if len(a.admins) != 3 || !a.admins["alice"] || !a.admins["carol"] {
		t.Fatalf("admins: %v", a.admins)
	}
	h := a.routes("")
	get := func(login string) (int, string) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/redis", http.NoBody)
		if login != "" {
			r = r.WithContext(context.WithValue(r.Context(), ghUserKey{}, &ghUser{login: login}))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	for _, login := range []string{"", "mallory", "alic", "alice2"} {
		if code, body := get(login); code != http.StatusNotFound || strings.Contains(body, "state") {
			t.Errorf("%q: %d %s", login, code, body)
		}
	}
	for _, login := range []string{"alice", "ALICE", "bob"} {
		if code, body := get(login); code != http.StatusOK || !strings.Contains(body, `"state":"up"`) {
			t.Errorf("%q: %d %s", login, code, body)
		}
	}
	// Without the variable nobody is an admin, whatever the login.
	a.admins = nil
	if code, _ := get("alice"); code != http.StatusNotFound {
		t.Errorf("no admins configured: %d", code)
	}
}

func TestRedisStats(t *testing.T) {
	if st := fake(t, false).redisStats(t.Context()); st.State != "off" || st.Packages == nil {
		t.Errorf("without Redis: %+v", st)
	}
	mr := miniredis.RunT(t)
	a := withRedis(t, mr)
	ctx := t.Context()
	for i := range 3 {
		if _, err := memo(ctx, a, fmt.Sprint("k", i), time.Hour, func() (string, error) { return "v", nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := mr.Set("other", "not ours"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, pkg := range []string{"old", "new"} {
		if _, err := a.hist.seen(ctx, pkg, t0.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 {
		if err := a.hist.record(ctx, t0.Add(time.Duration(i)*time.Hour), 10, map[string]int{"new": i + 1}); err != nil {
			t.Fatal(err)
		}
	}
	st := a.redisStats(ctx)
	want := []TrackedPackage{{"new", t0.Add(time.Hour), 2}, {"old", t0, 0}}
	if st.State != "up" || st.CacheKeys != 3 || st.Keys != 6 || !reflect.DeepEqual(st.Packages, want) ||
		st.Users == nil || len(st.Users) != 0 {
		t.Errorf("%+v", st)
	}
	now := time.Now().UTC().Truncate(time.Second)
	at := func(i int) time.Time { return now.Add(time.Duration(i) * time.Second) }
	for i, u := range []struct{ user, pkg string }{
		{"github:alice", "old"}, {"oidc:bob@example.org", "new"}, {"github:alice", "new"}, {"github:alice", "old"},
	} {
		if err := a.hist.searched(ctx, u.user, u.pkg, at(i)); err != nil {
			t.Fatal(err)
		}
	}
	users := []TrackedUser{
		{"alice", "github", at(3), []SearchedPackage{{"old", at(3)}, {"new", at(2)}}},
		{"bob@example.org", "oidc", at(1), []SearchedPackage{{"new", at(1)}}},
	}
	// The keys of the users are not cache entries.
	if st := a.redisStats(ctx); st.CacheKeys != 3 || st.Keys != 9 || !reflect.DeepEqual(st.Users, users) {
		t.Errorf("users: %+v", st)
	}
	a.storeFailed("test", errors.New("boom"))
	if st := a.redisStats(ctx); st.State != "up" || !st.Paused {
		t.Errorf("paused: %+v", st)
	}
	mr.Close()
	if st := a.redisStats(ctx); st.State != "down" || st.Error == "" || st.Packages == nil {
		t.Errorf("Redis down: %+v", st)
	}
}

// A search is recorded for the GitHub login and for the OIDC user of the
// request, and for nobody without a login.
func TestSearches(t *testing.T) {
	mr := miniredis.RunT(t)
	a := withRedis(t, mr)
	h := a.routes("")
	get := func(ctx context.Context, pkg string) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/status?pkg="+pkg, http.NoBody))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", pkg, w.Code, w.Body)
		}
	}
	gh := context.WithValue(t.Context(), ghUserKey{}, &ghUser{login: "alice", gh: a.gh})
	oidc := func(s session) context.Context { return context.WithValue(t.Context(), oidcKey{}, &s) }
	get(t.Context(), "kubexporter")
	get(gh, "nosuchpackage")
	if mr.Exists(userSeenKey) {
		t.Fatal("recorded without a login, or a name without a package")
	}
	get(gh, "kubexporter")
	get(oidc(session{Sub: "1", Name: "bob", Email: "bob@example.org"}), "kubexporter")
	get(oidc(session{Sub: "2", Email: "carol@example.org"}), "kubexporter")
	get(oidc(session{Sub: "3"}), "kubexporter")
	get(context.WithValue(gh, oidcKey{}, &session{Sub: "4", Name: "dave"}), "kubexporter")
	got := map[string]int{}
	for _, u := range a.redisStats(t.Context()).Users {
		got[u.Login+":"+u.Name] = len(u.Packages)
	}
	want := map[string]int{"github:alice": 1, "oidc:bob": 1, "oidc:carol@example.org": 1, "oidc:3": 1, "oidc:dave": 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("users: %v", got)
	}
	// Without a Redis nothing happens.
	fake(t, false).noteSearch(gh, &Status{Package: "kubexporter", Target: "1"})
}
