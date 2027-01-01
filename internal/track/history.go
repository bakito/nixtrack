package track

import (
	"context"
	"log/slog"
	"time"

	"nixtrack/internal/login"
	"nixtrack/internal/parse"
	"nixtrack/internal/store"
)

// This file holds what only exists with a Redis: the queue positions of the
// packages that were opened lately, the searches of logged-in users and the
// statistics.

const histMaxShown = 600 // points returned for one package

// histDo runs one call to the history with the timeout and the pause of the
// store. It reports whether the call was made and worked.
func (a *Tracker) histDo(ctx context.Context, op string, fn func(context.Context) error) bool {
	if a.redis == nil || a.cache.Paused() {
		return false
	}
	c, cancel := context.WithTimeout(ctx, store.Timeout)
	defer cancel()
	if err := fn(c); err != nil {
		if ctx.Err() == nil {
			a.cache.Failed(op, err)
		}
		return false
	}
	return true
}

// track notes that the package of s was opened and adds its queue history to
// s. A package that is new gets its first point at once; the sampler takes
// over from there.
func (a *Tracker) track(ctx context.Context, s *Status) {
	if a.redis == nil || s.Target == "" {
		return // no history, or nothing that is known to be a package
	}
	now := time.Now()
	first := false
	ok := a.histDo(ctx, "seen", func(ctx context.Context) (err error) {
		first, err = a.redis.Seen(ctx, s.Package, now)
		return err
	})
	if ok && first && s.Queue != nil {
		if at := parse.QueueTime(s.Queue.Updated); !at.IsZero() {
			pos := 0
			for _, e := range s.Queue.Entries {
				pos = e.Position
			}
			a.histDo(ctx, "record", func(ctx context.Context) error {
				return a.redis.Record(ctx, at, s.Queue.Total, map[string]int{s.Package: pos})
			})
		}
	}
	a.histDo(ctx, "points", func(ctx context.Context) (err error) {
		s.QueueHistory, err = a.redis.Points(ctx, s.Package, now.Add(-store.HistKeep))
		return err
	})
	s.QueueHistory = thin(s.QueueHistory, histMaxShown)
}

// thin keeps about limit points, evenly spread, and always the last one.
func thin(p []store.QueuePoint, limit int) []store.QueuePoint {
	if len(p) <= limit {
		return p
	}
	step := (len(p) + limit - 1) / limit
	out := make([]store.QueuePoint, 0, limit+1)
	for i := 0; i < len(p)-1; i += step {
		out = append(out, p[i])
	}
	return append(out, p[len(p)-1])
}

// sample writes the current queue position of every tracked package. Every
// replica runs it once an hour; the claim makes one of them write.
func (a *Tracker) sample(ctx context.Context, now time.Time) {
	mine := false
	if !a.histDo(ctx, "claim", func(ctx context.Context) (err error) {
		mine, err = a.redis.Claim(ctx, now)
		return err
	}) || !mine {
		return
	}
	var pkgs []string
	if !a.histDo(ctx, "tracked", func(ctx context.Context) (err error) {
		pkgs, err = a.redis.Tracked(ctx, now)
		return err
	}) || len(pkgs) == 0 {
		return
	}
	body, err := a.get(ctx, a.logs+queuePath, "", queueTTL)
	if err != nil {
		slog.Warn("queue history: cannot read the queue", "err", err)
		return
	}
	at, total, pos := parse.QueuePositions(body)
	if at.IsZero() || total == 0 {
		slog.Warn("queue history: the queue page format was not recognized")
		return
	}
	where := make(map[string]int, len(pkgs))
	for _, p := range pkgs {
		where[p] = pos[p] // 0 when it is not in the queue
	}
	if a.histDo(ctx, "record", func(ctx context.Context) error { return a.redis.Record(ctx, at, total, where) }) {
		slog.Info("queue history: sample written", "packages", len(pkgs), "queue", at)
	}
}

// SampleLoop samples at the start and then five minutes past every hour. All
// replicas do so in the same hour, which is what the claim goes by.
func (a *Tracker) SampleLoop(ctx context.Context) {
	for {
		now := time.Now()
		a.sample(ctx, now)
		next := now.Truncate(store.HistEvery).Add(store.HistEvery + 5*time.Minute)
		select {
		case <-time.After(time.Until(next)):
		case <-ctx.Done():
			return
		}
	}
}

// NoteSearch records who asked for the package of s. Without a Redis or a
// login there is nothing to record.
func (a *Tracker) NoteSearch(ctx context.Context, s *Status) {
	if a.redis == nil || s.Target == "" {
		return // no store, or nothing that is known to be a package
	}
	now := time.Now()
	for _, who := range login.Visitors(ctx) {
		a.histDo(ctx, "searched", func(ctx context.Context) error {
			return a.redis.Searched(ctx, who, s.Package, now)
		})
	}
}

// RedisStats is the answer of the statistics view. It asks the Redis even
// while nixtrack leaves it alone after a failure: the view is there to see
// what is wrong.
func (a *Tracker) RedisStats(ctx context.Context) *store.Stats {
	if a.redis == nil {
		return &store.Stats{State: "off", Packages: []store.TrackedPackage{}, Users: []store.TrackedUser{}}
	}
	paused := a.cache.Paused()
	ctx, cancel := context.WithTimeout(ctx, 3*store.Timeout)
	defer cancel()
	st, err := a.redis.Stats(ctx)
	if err != nil {
		slog.Warn("Redis statistics failed", "err", err)
		return &store.Stats{
			State:    "down",
			Error:    err.Error(),
			Paused:   paused,
			Packages: []store.TrackedPackage{},
			Users:    []store.TrackedUser{},
		}
	}
	st.Paused = paused
	return st
}

// RedisState says whether the Redis answers: off when there is none, up or down.
func (a *Tracker) RedisState(ctx context.Context) string {
	if a.redis == nil {
		return "off"
	}
	ctx, cancel := context.WithTimeout(ctx, store.Timeout)
	defer cancel()
	if a.redis.Ping(ctx) != nil {
		return "down"
	}
	return "up"
}
