// Package cache keeps what nixtrack fetched: in memory, and behind that in
// the Redis when there is one.
package cache

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"nixtrack/internal/login"
	"nixtrack/internal/store"
)

const (
	maxEntries  = 5000                // cache entries; a package takes about 45
	cacheGrace  = time.Hour           // how long an expired entry stays, to be served when a refresh fails
	storeMaxTTL = 30 * 24 * time.Hour // longest time a value stays in the store
	storePause  = 30 * time.Second    // how long the store is left alone after it failed
)

// errTTL is the longest a failed fetch is cached, whatever the ttl asked for.
const errTTL = time.Minute

// ErrNotFound is the error of a fetch for something that does not exist. It
// is cached like a value, but for a short time only.
var ErrNotFound = errors.New("not found")

type entry struct {
	mu  sync.Mutex
	val any
	at  time.Time
	ttl time.Duration // of the last call, for the sweep
	err error
}

// Cache is the cache in memory, with the Redis behind it when there is one.
type Cache struct {
	mu        sync.Mutex
	m         map[string]*entry
	store     *store.Redis  // shared cache behind the one in memory; nil without Redis
	storeDown atomic.Int64  // UnixNano until which the store is left alone after a failure
	sem       chan struct{} // bounds the fetches that run at a time
}

// New returns an empty cache that runs at most that many fetches at a time.
func New(fetches int) *Cache {
	return &Cache{m: map[string]*entry{}, sem: make(chan struct{}, fetches)}
}

// UseStore puts a Redis behind the cache in memory.
func (c *Cache) UseStore(s *store.Redis) { c.store = s }

// Paused reports whether the store is left alone just now, after a failure.
func (c *Cache) Paused() bool { return time.Now().UnixNano() < c.storeDown.Load() }

// Memo runs fn and caches its result under key for ttl. When a refresh fails,
// the last good value is served; its age is not hidden, as callers show fetch
// errors only when there is nothing to show. fn must not call Memo itself.
//
// With a shared store, a value another replica fetched is used as long as it
// is fresh, and results are written there for the others.
func Memo[T any](ctx context.Context, c *Cache, key string, ttl time.Duration, fn func() (T, error)) (T, error) {
	var zero T
	c.mu.Lock()
	e := c.m[key]
	if e == nil {
		if len(c.m) >= maxEntries {
			c.sweepLocked(time.Now())
		}
		e = &entry{}
		c.m[key] = e
	}
	c.mu.Unlock()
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
	if s := c.load(ctx, key); s != nil {
		age := time.Since(s.At)
		var v T
		switch {
		case s.NotFound:
			if age < min(full, errTTL) {
				e.at, e.ttl, e.err, e.val = s.At, full, ErrNotFound, nil
				return zero, ErrNotFound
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
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	v, err := fn()
	<-c.sem
	if err != nil && (ctx.Err() != nil || login.UserBad(ctx)) {
		return zero, err // do not cache a canceled request or one made with a rejected user token
	}
	if err != nil && login.UserOf(ctx) != nil && !errors.Is(err, ErrNotFound) {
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
		c.save(ctx, key, full, v, false)
		return v, nil
	}
	if errors.Is(err, ErrNotFound) {
		e.val = nil
		c.save(ctx, key, full, nil, true)
	} else if old, ok := e.val.(T); ok {
		slog.Warn("serving stale response", "key", key, "err", err)
		return old, nil
	}
	return zero, err
}

// Sweep drops cache entries that are past their time, and the oldest ones
// when there are too many.
func (c *Cache) Sweep(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked(now)
}

func (c *Cache) sweepLocked(now time.Time) {
	type aged struct {
		key string
		at  time.Time
	}
	var live []aged
	for k, e := range c.m {
		if !e.mu.TryLock() {
			continue // being fetched right now
		}
		at, ttl := e.at, e.ttl
		e.mu.Unlock()
		if at.IsZero() || now.Sub(at) > ttl+cacheGrace {
			delete(c.m, k)
			continue
		}
		live = append(live, aged{k, at})
	}
	// Down to nine tenths, so a full cache is not sorted again for every new entry.
	over := len(c.m) - maxEntries*9/10
	if len(c.m) < maxEntries || over <= 0 {
		return
	}
	slices.SortFunc(live, func(x, y aged) int { return cmp.Compare(x.at.UnixNano(), y.at.UnixNano()) })
	for _, l := range live[:min(over, len(live))] {
		delete(c.m, l.key)
	}
}

// stored is what the store holds under a key: a value, or that there is none.
// Other errors are never stored, so a failure cannot replace a good value.
type stored struct {
	At       time.Time       `json:"at"`
	NotFound bool            `json:"notFound,omitempty"`
	Val      json.RawMessage `json:"val,omitempty"`
}

// storeUp reports whether the store is configured and did not fail just now.
func (c *Cache) storeUp() bool {
	return c.store != nil && time.Now().UnixNano() >= c.storeDown.Load()
}

// Failed notes that a call to the store failed. It leaves the store alone
// for a while, so that an outage costs one timeout and one log line per
// pause, not one per key.
func (c *Cache) Failed(op string, err error) {
	now := time.Now()
	was := c.storeDown.Load()
	// Calls that were under way together fail together: only the first is logged.
	if now.UnixNano() >= was && c.storeDown.CompareAndSwap(was, now.Add(storePause).UnixNano()) {
		slog.Warn("shared cache failed, continuing without it for a while", "op", op, "pause", storePause, "err", err)
	}
}

// load reads key from the store. It returns nil when there is nothing usable.
func (c *Cache) load(ctx context.Context, key string) *stored {
	if !c.storeUp() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, store.Timeout)
	defer cancel()
	b, err := c.store.Get(ctx, key)
	if err != nil {
		if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			c.Failed("get", err) // not when the request itself was canceled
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
func (c *Cache) save(ctx context.Context, key string, ttl time.Duration, v any, notFound bool) {
	if !c.storeUp() {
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
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), store.Timeout)
	defer cancel()
	if err := c.store.Set(ctx, key, b, keep); err != nil {
		c.Failed("set", err)
	}
}
