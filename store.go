package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// This file holds the optional second cache tier: a Redis behind the cache in
// memory, so that fetched data survives restarts and is shared by replicas.

const (
	storePrefix  = "nixtrack:v1:"      // a change of the stored format needs a new prefix
	storeTimeout = time.Second         // for one read or write
	storeMaxTTL  = 30 * 24 * time.Hour // longest time a value stays in the store
	storePause   = 30 * time.Second    // how long the store is left alone after it failed

	histSeenKey  = storePrefix + "hist:seen"   // sorted set: package by the time it was last opened
	histQueueKey = storePrefix + "hist:queue:" // + package; sorted set: queue positions by time
	histSlotKey  = storePrefix + "hist:slot:"  // + hour; which replica takes the sample of that hour
	histKeep     = 90 * 24 * time.Hour         // how long a queue position is kept
	histSeenFor  = 30 * 24 * time.Hour         // how long a package is sampled after it was last opened
	histMaxPkgs  = 500                         // packages that are sampled
	histEvery    = time.Hour                   // one sample per package in this time
	histMaxShown = 600                         // points returned for one package

	userSeenKey = storePrefix + "users:seen"  // sorted set: user by the time of the last search
	userPkgsKey = storePrefix + "users:pkgs:" // + user; sorted set: package by the time it was last searched
	userKeep    = 90 * 24 * time.Hour         // how long a user and a search are kept
	userMax     = 500                         // users that are kept
	userMaxPkgs = 100                         // packages kept for one user
	userMaxName = 200                         // bytes of a user name
)

// store is a cache shared by all replicas.
type store interface {
	get(ctx context.Context, key string) ([]byte, error) // nil, nil when absent
	set(ctx context.Context, key string, val []byte, ttl time.Duration) error
	ping(ctx context.Context) error
}

// stored is what the store holds under a key: a value, or that there is none.
// Other errors are never stored, so a failure cannot replace a good value.
type stored struct {
	At       time.Time       `json:"at"`
	NotFound bool            `json:"notFound,omitempty"`
	Val      json.RawMessage `json:"val,omitempty"`
}

// QueuePoint is where a package was in the update queue at one time.
type QueuePoint struct {
	Time     time.Time `json:"time"`     // of the queue page
	Position int       `json:"position"` // 0: not in the queue
	Total    int       `json:"total"`
}

// history keeps the queue positions of the packages that were opened lately.
// Unlike the cache it is data: it exists only in the store.
type history interface {
	// seen notes that pkg was opened; first reports that it was not tracked before.
	seen(ctx context.Context, pkg string, now time.Time) (first bool, err error)
	// tracked lists the packages to sample.
	tracked(ctx context.Context, now time.Time) ([]string, error)
	// claim reports whether this process is the one to write the sample of
	// the hour of now: one of all replicas gets true.
	claim(ctx context.Context, now time.Time) (bool, error)
	// record writes the positions of the queue page of at. Writing the same
	// page again changes nothing.
	record(ctx context.Context, at time.Time, total int, pos map[string]int) error
	points(ctx context.Context, pkg string, since time.Time) ([]QueuePoint, error)
	// searched notes that the logged-in user opened pkg.
	searched(ctx context.Context, user, pkg string, now time.Time) error
}

type redisStore struct{ c *redis.Client }

// quiet drops what go-redis logs on its own: the errors are returned as well,
// and logged here once per outage.
type quiet struct{}

func (quiet) Printf(context.Context, string, ...any) {}

// newRedisStore takes a URL like redis://user:password@host:6379/0, or
// rediss:// for TLS.
func newRedisStore(u string) (*redisStore, error) {
	o, err := redis.ParseURL(u)
	if err != nil {
		// The error of ParseURL can quote the URL, which may hold a password.
		return nil, errors.New("NIXTRACK_REDIS_URL must look like redis://[USER:PASSWORD@]HOST:PORT[/DB], or rediss:// for TLS")
	}
	o.DialTimeout, o.ReadTimeout, o.WriteTimeout = storeTimeout, storeTimeout, storeTimeout
	redis.SetLogger(quiet{})
	o.MaxRetries = -1 // a failed call is a cache miss; the next one tries again
	return &redisStore{redis.NewClient(o)}, nil
}

// redisFromEnv returns nil when NIXTRACK_REDIS_URL is not set: no shared cache.
func redisFromEnv() (*redisStore, error) {
	u := os.Getenv("NIXTRACK_REDIS_URL")
	if u == "" {
		return nil, nil //nolint:nilnil // no configuration is not an error
	}
	return newRedisStore(u)
}

func (s *redisStore) ping(ctx context.Context) error { return s.c.Ping(ctx).Err() }

func (s *redisStore) get(ctx context.Context, key string) ([]byte, error) {
	b, err := s.c.Get(ctx, storePrefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return b, err
}

func (s *redisStore) set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return s.c.Set(ctx, storePrefix+key, val, ttl).Err()
}

// storeUp reports whether the store is configured and did not fail just now.
func (a *App) storeUp() bool {
	return a.store != nil && time.Now().UnixNano() >= a.storeDown.Load()
}

// storeFailed leaves the store alone for a while, so that an outage costs one
// timeout and one log line per pause, not one per key.
func (a *App) storeFailed(op string, err error) {
	now := time.Now()
	was := a.storeDown.Load()
	// Calls that were under way together fail together: only the first is logged.
	if now.UnixNano() >= was && a.storeDown.CompareAndSwap(was, now.Add(storePause).UnixNano()) {
		slog.Warn("shared cache failed, continuing without it for a while", "op", op, "pause", storePause, "err", err)
	}
}

// load reads key from the store. It returns nil when there is nothing usable.
func (a *App) load(ctx context.Context, key string) *stored {
	if !a.storeUp() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	b, err := a.store.get(ctx, key)
	if err != nil {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			a.storeFailed("get", err) // not when the request itself was canceled
		}
		return nil
	}
	if b == nil {
		return nil
	}
	var s stored
	if err := json.Unmarshal(b, &s); err != nil || s.At.IsZero() {
		slog.Warn("unreadable entry in the shared cache", "key", key, "err", err)
		return nil
	}
	return &s
}

// save writes the result of a fetch to the store: v, or that there is nothing
// under key. The write is not tied to the request, which may end first.
func (a *App) save(ctx context.Context, key string, ttl time.Duration, v any, notFound bool) {
	if !a.storeUp() {
		return
	}
	s := stored{At: time.Now(), NotFound: notFound}
	keep := min(ttl, storeMaxTTL) + cacheGrace
	if notFound {
		keep = min(ttl, errTTL) // never served once it is stale
	} else {
		b, err := json.Marshal(v)
		if err != nil {
			slog.Warn("cannot encode for the shared cache", "key", key, "err", err)
			return
		}
		s.Val = b
	}
	b, err := json.Marshal(s)
	if err != nil {
		panic(fmt.Sprint("encoding a cache entry: ", err)) // a plain struct
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	if err := a.store.set(ctx, key, b, keep); err != nil {
		a.storeFailed("set", err)
	}
}

func (s *redisStore) seen(ctx context.Context, pkg string, now time.Time) (bool, error) {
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

func (s *redisStore) tracked(ctx context.Context, now time.Time) ([]string, error) {
	return s.c.ZRangeArgs(ctx, redis.ZRangeArgs{
		Key: histSeenKey, ByScore: true, Start: now.Add(-histSeenFor).Unix(), Stop: "+inf",
	}).Result()
}

func (s *redisStore) claim(ctx context.Context, at time.Time) (bool, error) {
	slot := histSlotKey + strconv.FormatInt(at.Truncate(histEvery).Unix(), 10)
	err := s.c.SetArgs(ctx, slot, 1, redis.SetArgs{Mode: "NX", TTL: 2 * histEvery}).Err()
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

func (s *redisStore) record(ctx context.Context, at time.Time, total int, pos map[string]int) error {
	old := fmt.Sprintf("(%d", at.Add(-histKeep).Unix())
	_, err := s.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for pkg, n := range pos {
			b, err := json.Marshal(histPoint{at.Unix(), n, total})
			if err != nil {
				return err
			}
			key := histQueueKey + pkg
			p.ZAdd(ctx, key, redis.Z{Score: float64(at.Unix()), Member: b})
			p.ZRemRangeByScore(ctx, key, "-inf", old)
			p.Expire(ctx, key, histKeep)
		}
		return nil
	})
	return err
}

func (s *redisStore) points(ctx context.Context, pkg string, since time.Time) ([]QueuePoint, error) {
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

func (s *redisStore) searched(ctx context.Context, user, pkg string, now time.Time) error {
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

// visitors names the logins of a request, as they are kept in the store:
// "github:" and the GitHub login, "oidc:" and the user name, the verified
// address or the subject of the OIDC login. A request can have both.
func visitors(ctx context.Context) []string {
	var out []string
	if u := userOf(ctx); u != nil && u.login != "" && !u.bad.Load() {
		out = append(out, "github:"+u.login)
	}
	if s, ok := ctx.Value(oidcKey{}).(*session); ok {
		for _, n := range []string{s.Name, s.Email, s.Sub} {
			if n != "" {
				out = append(out, "oidc:"+n[:min(len(n), userMaxName)])
				break
			}
		}
	}
	return out
}

// noteSearch records who asked for the package of s. Without a Redis or a
// login there is nothing to record.
func (a *App) noteSearch(ctx context.Context, s *Status) {
	if a.hist == nil || s.Target == "" {
		return // no store, or nothing that is known to be a package
	}
	now := time.Now()
	for _, who := range visitors(ctx) {
		a.histDo(ctx, "searched", func(ctx context.Context) error {
			return a.hist.searched(ctx, who, s.Package, now)
		})
	}
}

// histDo runs one call to the history with the timeout and the pause of the
// store. It reports whether the call was made and worked.
func (a *App) histDo(ctx context.Context, op string, fn func(context.Context) error) bool {
	if a.hist == nil || time.Now().UnixNano() < a.storeDown.Load() {
		return false
	}
	c, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	if err := fn(c); err != nil {
		if ctx.Err() == nil {
			a.storeFailed(op, err)
		}
		return false
	}
	return true
}

// track notes that the package of s was opened and adds its queue history to
// s. A package that is new gets its first point at once; the sampler takes
// over from there.
func (a *App) track(ctx context.Context, s *Status) {
	if a.hist == nil || s.Target == "" {
		return // no history, or nothing that is known to be a package
	}
	now := time.Now()
	first := false
	ok := a.histDo(ctx, "seen", func(ctx context.Context) (err error) {
		first, err = a.hist.seen(ctx, s.Package, now)
		return err
	})
	if ok && first && s.Queue != nil {
		if at := queueTime(s.Queue.Updated); !at.IsZero() {
			pos := 0
			for _, e := range s.Queue.Entries {
				pos = e.Position
			}
			a.histDo(ctx, "record", func(ctx context.Context) error {
				return a.hist.record(ctx, at, s.Queue.Total, map[string]int{s.Package: pos})
			})
		}
	}
	a.histDo(ctx, "points", func(ctx context.Context) (err error) {
		s.QueueHistory, err = a.hist.points(ctx, s.Package, now.Add(-histKeep))
		return err
	})
	s.QueueHistory = thin(s.QueueHistory, histMaxShown)
}

// thin keeps about limit points, evenly spread, and always the last one.
func thin(p []QueuePoint, limit int) []QueuePoint {
	if len(p) <= limit {
		return p
	}
	step := (len(p) + limit - 1) / limit
	out := make([]QueuePoint, 0, limit+1)
	for i := 0; i < len(p)-1; i += step {
		out = append(out, p[i])
	}
	return append(out, p[len(p)-1])
}

// sample writes the current queue position of every tracked package. Every
// replica runs it once an hour; the claim makes one of them write.
func (a *App) sample(ctx context.Context, now time.Time) {
	mine := false
	if !a.histDo(ctx, "claim", func(ctx context.Context) (err error) {
		mine, err = a.hist.claim(ctx, now)
		return err
	}) || !mine {
		return
	}
	var pkgs []string
	if !a.histDo(ctx, "tracked", func(ctx context.Context) (err error) {
		pkgs, err = a.hist.tracked(ctx, now)
		return err
	}) || len(pkgs) == 0 {
		return
	}
	body, err := a.get(ctx, a.logs+queuePath, "", queueTTL)
	if err != nil {
		slog.Warn("queue history: cannot read the queue", "err", err)
		return
	}
	at, total, pos := parseQueuePositions(body)
	if at.IsZero() || total == 0 {
		slog.Warn("queue history: the queue page format was not recognized")
		return
	}
	where := make(map[string]int, len(pkgs))
	for _, p := range pkgs {
		where[p] = pos[p] // 0 when it is not in the queue
	}
	if a.histDo(ctx, "record", func(ctx context.Context) error { return a.hist.record(ctx, at, total, where) }) {
		slog.Info("queue history: sample written", "packages", len(pkgs), "queue", at)
	}
}

// sampleLoop samples at the start and then five minutes past every hour. All
// replicas do so in the same hour, which is what the claim goes by.
func (a *App) sampleLoop(ctx context.Context) {
	for {
		now := time.Now()
		a.sample(ctx, now)
		next := now.Truncate(histEvery).Add(histEvery + 5*time.Minute)
		select {
		case <-time.After(time.Until(next)):
		case <-ctx.Done():
			return
		}
	}
}

// RedisStats is what the statistics view shows.
type RedisStats struct {
	State  string `json:"state"` // off: not configured, up, down
	Error  string `json:"error,omitempty"`
	Paused bool   `json:"paused,omitempty"` // nixtrack leaves the Redis alone after a failure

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

// stats reads the figures of the Redis and of what nixtrack keeps in it.
func (s *redisStore) stats(ctx context.Context) (*RedisStats, error) {
	st := &RedisStats{State: "up", Packages: []TrackedPackage{}, Users: []TrackedUser{}}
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
	st.Version, st.Policy = f["redis_version"], f["maxmemory_policy"]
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
		keys, next, err := s.c.Scan(ctx, cur, storePrefix+"*", 1000).Result()
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			if !strings.HasPrefix(k, storePrefix+"hist:") && !strings.HasPrefix(k, storePrefix+"users:") {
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

// userStats adds the users and their searches to st.
func (s *redisStore) userStats(ctx context.Context, st *RedisStats, now time.Time) error {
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

// redisStats is the answer of the statistics view. It asks the Redis even
// while nixtrack leaves it alone after a failure: the view is there to see
// what is wrong.
func (a *App) redisStats(ctx context.Context) *RedisStats {
	if a.redis == nil {
		return &RedisStats{State: "off", Packages: []TrackedPackage{}, Users: []TrackedUser{}}
	}
	paused := time.Now().UnixNano() < a.storeDown.Load()
	ctx, cancel := context.WithTimeout(ctx, 3*storeTimeout)
	defer cancel()
	st, err := a.redis.stats(ctx)
	if err != nil {
		slog.Warn("Redis statistics failed", "err", err)
		return &RedisStats{
			State:    "down",
			Error:    err.Error(),
			Paused:   paused,
			Packages: []TrackedPackage{},
			Users:    []TrackedUser{},
		}
	}
	st.Paused = paused
	return st
}
