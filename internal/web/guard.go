package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"nixtrack/internal/login"
)

const maxClients = 4096 // clients the request limit keeps track of

type bucket struct {
	tokens float64
	at     time.Time
}

// limiter is a token bucket per client: burst requests at once, then one
// every interval.
type limiter struct {
	mu    sync.Mutex
	burst float64
	every time.Duration
	m     map[string]*bucket
}

func newLimiter(burst int, every time.Duration) *limiter {
	return &limiter{burst: float64(burst), every: every, m: map[string]*bucket{}}
}

// allow reports whether the client may make a request now and, when not, how
// long to wait.
func (l *limiter) allow(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.m[key]
	if b == nil {
		if len(l.m) >= maxClients {
			full := time.Duration(l.burst) * l.every // idle this long, a bucket is full again
			for k, o := range l.m {
				if now.Sub(o.at) >= full {
					delete(l.m, k)
				}
			}
			if len(l.m) >= maxClients {
				return false, l.every
			}
		}
		b = &bucket{tokens: l.burst, at: now}
		l.m[key] = b
	}
	b.tokens = min(l.burst, b.tokens+float64(now.Sub(b.at))/float64(l.every))
	b.at = now
	if b.tokens < 1 {
		return false, time.Duration((1 - b.tokens) * float64(l.every))
	}
	b.tokens--
	return true, 0
}

// clientKey names who a request counts against: the GitHub login when there
// is one, the remote address otherwise (a /64 for IPv6). Behind a reverse
// proxy all visitors without a GitHub login share the proxy's address.
func clientKey(r *http.Request) string {
	if u := login.UserOf(r.Context()); u != nil && u.Login != "" {
		return "gh:" + u.Login
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.String()
		}
	}
	return ip.String()
}

// inlineHash is the CSP source for the one inline <style> or <script> of the
// page. It is computed from the embedded page, so it cannot go stale.
func inlineHash(tag string) string {
	open, end := []byte("<"+tag+">"), []byte("</"+tag+">")
	i, j := bytes.Index(indexHTML, open), bytes.Index(indexHTML, end)
	if i < 0 || j < i {
		panic("index.html has no plain <" + tag + "> element")
	}
	sum := sha256.Sum256(indexHTML[i+len(open) : j])
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// Secure adds the security headers to every response.
func Secure(next http.Handler) http.Handler {
	csp := "default-src 'none'; img-src 'self'; connect-src 'self'; style-src " + inlineHash("style") +
		"; script-src " + inlineHash("script") + "; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}
