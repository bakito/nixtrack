package cache

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/go-github/v94/github"

	"nixtrack/internal/login"
	"nixtrack/internal/parse"
	"nixtrack/internal/store"
)

// withRedis returns a cache of its own on the given Redis, like one replica.
func withRedis(t *testing.T, mr *miniredis.Miniredis) *Cache {
	t.Helper()
	rs, err := store.New("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	c := New(8)
	c.UseStore(rs)
	return c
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
	if _, err := Memo(t.Context(), withRedis(t, mr), key, time.Hour, func() (T, error) { return want, nil }); err != nil {
		t.Fatal(key, err)
	}
	got, err := Memo(t.Context(), withRedis(t, mr), key, time.Hour, never[T](t))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %+v, %v; want %+v", key, got, err, want)
	}
}

// Every type that memo is called with comes back from the store unchanged.
func TestStoreRoundTrip(t *testing.T) {
	mr := miniredis.RunT(t)
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	roundTrip(t, mr, "string", "<html>\x00 body ü</html>")
	roundTrip(t, mr, "run", parse.Run{Date: "2026-12-24", Time: at, URL: "u", Outcome: "pr", Old: "1", New: "2", PR: 7})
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
		if _, err := Memo(t.Context(), a, key, ttl, func() (string, error) { return "v", nil }); err != nil {
			t.Fatal(err)
		}
	}
	if got := mr.TTL(store.Prefix + "short"); got != time.Hour+cacheGrace {
		t.Errorf("short: expires in %v", got)
	}
	if got := mr.TTL(store.Prefix + "long"); got != storeMaxTTL+cacheGrace {
		t.Errorf("long: expires in %v", got)
	}
}

// Not found is shared, but for no longer than a process caches it itself.
func TestStoreNotFound(t *testing.T) {
	mr := miniredis.RunT(t)
	missing := func() (string, error) { return "", ErrNotFound }
	if _, err := Memo(t.Context(), withRedis(t, mr), "k", time.Hour, missing); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if got := mr.TTL(store.Prefix + "k"); got != errTTL {
		t.Errorf("expires in %v", got)
	}
	if _, err := Memo(t.Context(), withRedis(t, mr), "k", time.Hour, never[string](t)); !errors.Is(err, ErrNotFound) {
		t.Errorf("second replica: %v", err)
	}
	mr.FastForward(errTTL + time.Second)
	v, err := Memo(t.Context(), withRedis(t, mr), "k", time.Hour, func() (string, error) { return "now there", nil })
	if err != nil || v != "now there" {
		t.Errorf("after the error time: %q %v", v, err)
	}
}

// A failed fetch is not written, and a stale value in the store is served
// instead, also by a process that never had the value itself.
func TestStoreStaleOnFailure(t *testing.T) {
	mr := miniredis.RunT(t)
	old := func() (string, error) { return "old", nil }
	if _, err := Memo(t.Context(), withRedis(t, mr), "k", time.Minute, old); err != nil {
		t.Fatal(err)
	}
	before, _ := mr.Get(store.Prefix + "k")
	// The age is judged by the time in the entry, so it is made stale with a
	// ttl that is shorter than its age.
	time.Sleep(5 * time.Millisecond)
	calls := 0
	failing := func() (string, error) { calls++; return "", errors.New("HTTP 500") }
	v, err := Memo(t.Context(), withRedis(t, mr), "k", time.Millisecond, failing)
	if err != nil || v != "old" || calls != 1 {
		t.Fatalf("%q %v after %d calls", v, err, calls)
	}
	if after, _ := mr.Get(store.Prefix + "k"); after != before {
		t.Errorf("the failure changed the store: %s", after)
	}
	// Without a value anywhere, the error is returned and nothing is written.
	if _, err := Memo(t.Context(), withRedis(t, mr), "other", time.Hour, failing); err == nil {
		t.Error("no error")
	}
	if mr.Exists(store.Prefix + "other") {
		t.Error("an error was written to the store")
	}
}

// A failure with a user's token does not reach the store.
func TestStoreUserError(t *testing.T) {
	mr := miniredis.RunT(t)
	user := login.WithUser(t.Context(), &login.User{Login: "alice"})
	refused := func() (string, error) { return "", errors.New("HTTP 403") }
	if _, err := Memo(user, withRedis(t, mr), "k", time.Hour, refused); err == nil {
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
		if v, err := Memo(t.Context(), a, "k", time.Hour, fn); err != nil || v != "v" {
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
		if err := mr.Set(store.Prefix+key, val); err != nil {
			t.Fatal(err)
		}
		v, err := Memo(t.Context(), withRedis(t, mr), key, 100*365*24*time.Hour, func() (string, error) { return "fresh", nil })
		if err != nil || v != "fresh" {
			t.Errorf("%s: %q %v", key, v, err)
		}
	}
}

func TestSweep(t *testing.T) {
	a := New(8)
	now := time.Now()
	a.m["fresh"] = &entry{at: now, ttl: time.Minute}
	a.m["expired"] = &entry{at: now.Add(-3 * time.Hour), ttl: time.Minute}
	a.m["never filled"] = &entry{}
	busy := &entry{}
	busy.mu.Lock()
	a.m["busy"] = busy
	a.Sweep(now)
	if len(a.m) != 2 || a.m["fresh"] == nil || a.m["busy"] == nil {
		t.Fatalf("left after the sweep: %d", len(a.m))
	}
	busy.mu.Unlock()
	delete(a.m, "busy")

	// Filling past the limit through memo keeps the cache bounded and the newest entries.
	for i := range maxEntries + 500 {
		if _, err := Memo(t.Context(), a, fmt.Sprint("k", i), time.Hour, func() (int, error) { return i, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(a.m); n > maxEntries {
		t.Fatalf("%d entries, limit %d", n, maxEntries)
	}
	if a.m[fmt.Sprint("k", maxEntries+499)] == nil || a.m["k0"] != nil {
		t.Fatal("the sweep did not drop the oldest entries")
	}
}

// A failure with a user's token is not cached for the others.
func TestUserErrorNotShared(t *testing.T) {
	a := New(8)
	user := login.WithUser(t.Context(), &login.User{Login: "alice"})
	calls := 0
	failing := func() (string, error) { calls++; return "", fmt.Errorf("HTTP %d", http.StatusForbidden) }
	if _, err := Memo(user, a, "k", time.Hour, failing); err == nil {
		t.Fatal("no error for the user")
	}
	v, err := Memo(t.Context(), a, "k", time.Hour, func() (string, error) { calls++; return "ok", nil })
	if err != nil || v != "ok" || calls != 2 {
		t.Fatalf("%q %v after %d calls", v, err, calls)
	}
	// With a good value there, the user's failure serves that and leaves it in place.
	a.m["k"].at = time.Now().Add(-2 * time.Hour)
	if v, err := Memo(user, a, "k", time.Hour, failing); err != nil || v != "ok" || a.m["k"].err != nil {
		t.Fatalf("%q %v", v, err)
	}
}
