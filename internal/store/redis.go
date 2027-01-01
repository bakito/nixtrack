// Package store is the optional Redis behind nixtrack. It holds the shared
// cache, so that fetched data survives restarts and is shared by replicas,
// and what exists nowhere else: the queue history and the searches of
// logged-in users.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	Prefix  = "nixtrack:v1:" // a change of the stored format needs a new prefix
	Timeout = time.Second    // for one read or write

	histSeenKey  = Prefix + "hist:seen"   // sorted set: package by the time it was last opened
	histQueueKey = Prefix + "hist:queue:" // + package; sorted set: queue positions by time
	histSlotKey  = Prefix + "hist:slot:"  // + hour; which replica takes the sample of that hour
	HistKeep     = 90 * 24 * time.Hour    // how long a queue position is kept
	histSeenFor  = 30 * 24 * time.Hour    // how long a package is sampled after it was last opened
	histMaxPkgs  = 500                    // packages that are sampled
	HistEvery    = time.Hour              // one sample per package in this time

	userSeenKey = Prefix + "users:seen"  // sorted set: user by the time of the last search
	userPkgsKey = Prefix + "users:pkgs:" // + user; sorted set: package by the time it was last searched
	userKeep    = 90 * 24 * time.Hour    // how long a user and a search are kept
	userMax     = 500                    // users that are kept
	userMaxPkgs = 100                    // packages kept for one user
)

// QueuePoint is where a package was in the update queue at one time.
type QueuePoint struct {
	Time     time.Time `json:"time"`     // of the queue page
	Position int       `json:"position"` // 0: not in the queue
	Total    int       `json:"total"`
}

// Redis is the Redis of nixtrack: the shared cache, the queue history and the
// searches of logged-in users.
type Redis struct{ c *redis.Client }

// quiet drops what go-redis logs on its own: the errors are returned as well,
// and logged here once per outage.
type quiet struct{}

func (quiet) Printf(context.Context, string, ...any) {}

// New takes a URL like redis://user:password@host:6379/0, or
// rediss:// for TLS.
func New(u string) (*Redis, error) {
	o, err := redis.ParseURL(u)
	if err != nil {
		// The error of ParseURL can quote the URL, which may hold a password.
		return nil, errors.New("NIXTRACK_REDIS_URL must look like redis://[USER:PASSWORD@]HOST:PORT[/DB], or rediss:// for TLS")
	}
	o.DialTimeout, o.ReadTimeout, o.WriteTimeout = Timeout, Timeout, Timeout
	redis.SetLogger(quiet{})
	o.MaxRetries = -1 // a failed call is a cache miss; the next one tries again
	return &Redis{redis.NewClient(o)}, nil
}

// FromEnv returns nil when NIXTRACK_REDIS_URL is not set: no shared cache.
func FromEnv() (*Redis, error) {
	u := os.Getenv("NIXTRACK_REDIS_URL")
	if u == "" {
		return nil, nil //nolint:nilnil // no configuration is not an error
	}
	return New(u)
}

// Close ends the connections to the Redis.
func (s *Redis) Close() error { return s.c.Close() }

func (s *Redis) Ping(ctx context.Context) error { return s.c.Ping(ctx).Err() }

// Get returns nil, nil when there is nothing under key.

func (s *Redis) Get(ctx context.Context, key string) ([]byte, error) {
	b, err := s.c.Get(ctx, Prefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return b, err
}

func (s *Redis) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return s.c.Set(ctx, Prefix+key, val, ttl).Err()
}

// Seen notes that pkg was opened; first reports that it was not tracked before.
func (s *Redis) Seen(ctx context.Context, pkg string, now time.Time) (bool, error) {
	var added *redis.IntCmd
	_, err := s.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		added = p.ZAdd(ctx, histSeenKey, redis.Z{Score: float64(now.Unix()), Member: pkg})
		p.ZRemRangeByScore(ctx, histSeenKey, "-inf", fmt.Sprintf("(%d", now.Add(-histSeenFor).Unix()))
		p.ZRemRangeByRank(ctx, histSeenKey, 0, -histMaxPkgs-1) // the ones opened longest ago
		return nil
	})
	if err != nil {
		return false, err
	}
	return added.Val() == 1, nil
}

// Tracked lists the packages to sample.
func (s *Redis) Tracked(ctx context.Context, now time.Time) ([]string, error) {
	return s.c.ZRangeArgs(ctx, redis.ZRangeArgs{
		Key: histSeenKey, ByScore: true, Start: now.Add(-histSeenFor).Unix(), Stop: "+inf",
	}).Result()
}

// Claim reports whether this process is the one to write the sample of the
// hour of at: one of all replicas gets true.
func (s *Redis) Claim(ctx context.Context, at time.Time) (bool, error) {
	slot := histSlotKey + strconv.FormatInt(at.Truncate(HistEvery).Unix(), 10)
	err := s.c.SetArgs(ctx, slot, 1, redis.SetArgs{Mode: "NX", TTL: 2 * HistEvery}).Err()
	if errors.Is(err, redis.Nil) {
		return false, nil // another replica has it
	}
	return err == nil, err
}

// histPoint is a QueuePoint as a sorted set member. The same queue page gives
// the same bytes in every replica.
type histPoint struct {
	T     int64 `json:"t"`
	Pos   int   `json:"pos"`
	Total int   `json:"total"`
}

// Record writes the positions of the queue page of at. Writing the same page
// again changes nothing.
func (s *Redis) Record(ctx context.Context, at time.Time, total int, pos map[string]int) error {
	old := fmt.Sprintf("(%d", at.Add(-HistKeep).Unix())
	_, err := s.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for pkg, n := range pos {
			b, err := json.Marshal(histPoint{at.Unix(), n, total})
			if err != nil {
				return err
			}
			key := histQueueKey + pkg
			p.ZAdd(ctx, key, redis.Z{Score: float64(at.Unix()), Member: b})
			p.ZRemRangeByScore(ctx, key, "-inf", old)
			p.Expire(ctx, key, HistKeep)
		}
		return nil
	})
	return err
}

// Points returns the queue positions of pkg since a time, oldest first.
func (s *Redis) Points(ctx context.Context, pkg string, since time.Time) ([]QueuePoint, error) {
	raw, err := s.c.ZRangeArgs(ctx, redis.ZRangeArgs{
		Key: histQueueKey + pkg, ByScore: true, Start: since.Unix(), Stop: "+inf",
	}).Result()
	if err != nil {
		return nil, err
	}
	out := make([]QueuePoint, 0, len(raw))
	for _, r := range raw {
		var p histPoint
		if json.Unmarshal([]byte(r), &p) == nil && p.T > 0 {
			out = append(out, QueuePoint{time.Unix(p.T, 0).UTC(), p.Pos, p.Total})
		}
	}
	return out, nil
}

// Searched notes that the logged-in user opened pkg.
func (s *Redis) Searched(ctx context.Context, user, pkg string, now time.Time) error {
	old := fmt.Sprintf("(%d", now.Add(-userKeep).Unix())
	key := userPkgsKey + user
	at := float64(now.Unix())
	_, err := s.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		p.ZAdd(ctx, userSeenKey, redis.Z{Score: at, Member: user})
		p.ZRemRangeByScore(ctx, userSeenKey, "-inf", old)
		p.ZRemRangeByRank(ctx, userSeenKey, 0, -userMax-1) // the ones that searched longest ago
		p.ZAdd(ctx, key, redis.Z{Score: at, Member: pkg})
		p.ZRemRangeByScore(ctx, key, "-inf", old)
		p.ZRemRangeByRank(ctx, key, 0, -userMaxPkgs-1)
		p.Expire(ctx, key, userKeep)
		return nil
	})
	return err
}

// Stats is what the statistics view shows.
type Stats struct {
	State  string `json:"state"` // off: not configured, up, down
	Error  string `json:"error,omitempty"`
	Paused bool   `json:"paused,omitempty"` // nixtrack leaves the Redis alone after a failure

	Server        string `json:"server,omitempty"` // Redis, Valkey or another server that speaks the protocol
	Version       string `json:"version,omitempty"`
	UptimeSeconds int64  `json:"uptimeSeconds,omitempty"`
	Clients       int64  `json:"clients,omitempty"`
	UsedMemory    int64  `json:"usedMemory,omitempty"`
	MaxMemory     int64  `json:"maxMemory,omitempty"` // 0: no limit
	Policy        string `json:"policy,omitempty"`
	Hits          int64  `json:"hits"`
	Misses        int64  `json:"misses"`
	Evicted       int64  `json:"evicted"`
	Expired       int64  `json:"expired"`
	LastSave      int64  `json:"lastSave,omitempty"` // Unix time
	LastSaveOK    bool   `json:"lastSaveOk"`

	Keys      int64 `json:"keys"`      // all keys of the database
	CacheKeys int64 `json:"cacheKeys"` // cache entries of nixtrack
	// Packages are the ones of the queue history, last opened first.
	Packages []TrackedPackage `json:"packages"`
	// Users are the logged-in users that searched, the last one first.
	Users []TrackedUser `json:"users"`
}

// TrackedUser is a logged-in user and the packages they searched, the last
// one first.
type TrackedUser struct {
	Name     string            `json:"name"`
	Login    string            `json:"login"` // github or oidc
	Seen     time.Time         `json:"seen"`  // the last search
	Packages []SearchedPackage `json:"packages"`
}

type SearchedPackage struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

type TrackedPackage struct {
	Name   string    `json:"name"`
	Opened time.Time `json:"opened"`
	Points int64     `json:"points"`
}

// Stats reads the figures of the Redis and of what nixtrack keeps in it.
func (s *Redis) Stats(ctx context.Context) (*Stats, error) {
	st := &Stats{State: "up", Packages: []TrackedPackage{}, Users: []TrackedUser{}}
	info, err := s.c.Info(ctx).Result()
	if err != nil {
		return nil, err
	}
	f := map[string]string{}
	for line := range strings.SplitSeq(info, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			f[k] = v
		}
	}
	num := func(k string) int64 { n, _ := strconv.ParseInt(f[k], 10, 64); return n }
	st.Server, st.Version = server(f)
	st.Policy = f["maxmemory_policy"]
	st.UptimeSeconds, st.Clients = num("uptime_in_seconds"), num("connected_clients")
	st.UsedMemory, st.MaxMemory = num("used_memory"), num("maxmemory")
	st.Hits, st.Misses = num("keyspace_hits"), num("keyspace_misses")
	st.Evicted, st.Expired = num("evicted_keys"), num("expired_keys")
	st.LastSave, st.LastSaveOK = num("rdb_last_save_time"), f["rdb_last_bgsave_status"] == "ok"

	if st.Keys, err = s.c.DBSize(ctx).Result(); err != nil {
		return nil, err
	}
	// Counted with SCAN, which does not block the Redis as KEYS would.
	var cur uint64
	for {
		keys, next, err := s.c.Scan(ctx, cur, Prefix+"*", 1000).Result()
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			if !strings.HasPrefix(k, Prefix+"hist:") && !strings.HasPrefix(k, Prefix+"users:") {
				st.CacheKeys++
			}
		}
		if cur = next; cur == 0 {
			break
		}
	}
	seen, err := s.c.ZRevRangeWithScores(ctx, histSeenKey, 0, -1).Result()
	if err != nil {
		return nil, err
	}
	names := make([]string, len(seen))
	counts := make([]*redis.IntCmd, len(seen))
	for i, z := range seen {
		names[i] = fmt.Sprint(z.Member)
	}
	if len(names) > 0 {
		_, err = s.c.Pipelined(ctx, func(p redis.Pipeliner) error {
			for i, n := range names {
				counts[i] = p.ZCard(ctx, histQueueKey+n)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for i, z := range seen {
		st.Packages = append(st.Packages, TrackedPackage{names[i], time.Unix(int64(z.Score), 0).UTC(), counts[i].Val()})
	}
	return st, s.userStats(ctx, st, time.Now())
}

// forks are the servers that speak the Redis protocol and name themselves in
// INFO with a version field of their own, next to the redis_version they
// report for compatibility.
var forks = []struct{ field, name string }{
	{"valkey_version", "Valkey"},
	{"dragonfly_version", "Dragonfly"},
	{"garnet_version", "Garnet"},
	{"redict_version", "Redict"},
	{"memurai_version", "Memurai"},
	{"keydb_version", "KeyDB"},
}

// server tells from the fields of INFO which server answers, and its version.
// Without a sign of anything else it is a Redis; without a version at all it
// is unknown.
func server(f map[string]string) (name, version string) {
	for _, k := range forks {
		if v := f[k.field]; v != "" {
			return k.name, v
		}
	}
	version = f["redis_version"]
	switch n := f["server_name"]; {
	case n != "" && !strings.EqualFold(n, "redis"):
		// A server this list does not know: shown under the name it gives itself.
		return strings.ToUpper(n[:1]) + n[1:], version
	case version != "":
		return "Redis", version
	}
	return "", ""
}

// userStats adds the users and their searches to st.
func (s *Redis) userStats(ctx context.Context, st *Stats, now time.Time) error {
	users, err := s.c.ZRevRangeByScoreWithScores(ctx, userSeenKey, &redis.ZRangeBy{
		Min: strconv.FormatInt(now.Add(-userKeep).Unix(), 10), Max: "+inf",
	}).Result()
	if err != nil || len(users) == 0 {
		return err
	}
	pkgs := make([]*redis.ZSliceCmd, len(users))
	_, err = s.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, z := range users {
			pkgs[i] = p.ZRevRangeWithScores(ctx, userPkgsKey+fmt.Sprint(z.Member), 0, -1)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i, z := range users {
		login, name, _ := strings.Cut(fmt.Sprint(z.Member), ":")
		u := TrackedUser{Name: name, Login: login, Seen: time.Unix(int64(z.Score), 0).UTC(), Packages: []SearchedPackage{}}
		for _, p := range pkgs[i].Val() {
			u.Packages = append(u.Packages, SearchedPackage{fmt.Sprint(p.Member), time.Unix(int64(p.Score), 0).UTC()})
		}
		st.Users = append(st.Users, u)
	}
	return nil
}
