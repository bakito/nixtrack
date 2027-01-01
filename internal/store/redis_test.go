package store

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// open returns a connection of its own to the given Redis, like one replica.
func open(t *testing.T, mr *miniredis.Miniredis) *Redis {
	t.Helper()
	rs, err := New("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	return rs
}

func TestRedisURL(t *testing.T) {
	const secret = "hunter2"
	_, err := New("http://user:" + secret + "@host:6379")
	if err == nil {
		t.Fatal("no error for a URL that is not redis://")
	}
	if got := err.Error(); got == "" || strings.Contains(got, secret) {
		t.Errorf("error: %q", got)
	}
	t.Setenv("NIXTRACK_REDIS_URL", "")
	if s, err := FromEnv(); s != nil || err != nil {
		t.Errorf("not set: %v %v", s, err)
	}
	t.Setenv("NIXTRACK_REDIS_URL", "rediss://user:"+secret+"@host:6380/2")
	s, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	defer s.c.Close()
	if o := s.c.Options(); o.TLSConfig == nil || o.DB != 2 || o.Password != secret || o.ReadTimeout != Timeout {
		t.Errorf("options: %+v", o)
	}
}

// Packages stop being sampled 30 days after they were last opened, and there
// is a most of them.
func TestHistoryBounds(t *testing.T) {
	mr := miniredis.RunT(t)
	a := open(t, mr)
	ctx := t.Context()
	t0 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := range histMaxPkgs + 5 {
		first, err := a.Seen(ctx, fmt.Sprint("p", i), t0.Add(time.Duration(i)*time.Second))
		if err != nil || !first {
			t.Fatal(i, first, err)
		}
	}
	if first, _ := a.Seen(ctx, "p100", t0.Add(time.Hour)); first {
		t.Error("a tracked package is new again")
	}
	pkgs, err := a.Tracked(ctx, t0.Add(time.Hour))
	if err != nil || len(pkgs) != histMaxPkgs || pkgs[0] != "p5" || pkgs[len(pkgs)-1] != "p100" {
		t.Fatalf("%d tracked, %v", len(pkgs), err)
	}
	// p100 was opened an hour later than the others.
	pkgs, _ = a.Tracked(ctx, t0.Add(histSeenFor+30*time.Minute))
	if len(pkgs) != 1 || pkgs[0] != "p100" {
		t.Errorf("after 30 days: %v", pkgs)
	}
	if _, err := a.Seen(ctx, "new", t0.Add(histSeenFor+30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _ := mr.ZMembers(histSeenKey); len(n) != 2 {
		t.Errorf("old packages are still stored: %d", len(n))
	}
}

func TestServer(t *testing.T) {
	for _, c := range []struct {
		info          map[string]string
		name, version string
	}{
		{map[string]string{"redis_version": "8.0.2"}, "Redis", "8.0.2"},
		{map[string]string{"redis_version": "7.2.4", "server_name": "valkey", "valkey_version": "8.1.1"}, "Valkey", "8.1.1"},
		{map[string]string{"redis_version": "7.4.0", "dragonfly_version": "df-v1.30.0"}, "Dragonfly", "df-v1.30.0"},
		{map[string]string{"redis_version": "7.2.0", "server_name": "other"}, "Other", "7.2.0"},
		{map[string]string{"redis_version": "7.2.0", "server_name": "redis"}, "Redis", "7.2.0"},
		{map[string]string{}, "", ""},
	} {
		if name, version := server(c.info); name != c.name || version != c.version {
			t.Errorf("server(%v) = %q, %q; want %q, %q", c.info, name, version, c.name, c.version)
		}
	}
}
