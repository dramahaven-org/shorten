// Package httpguard provides a bounded per-client rate limiter for public HTTP
// handlers. Deployments should also enforce limits at their edge.
package httpguard

import (
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

type entry struct {
	start time.Time
	count int
	seen  time.Time
}

// Limiter is a fixed-window limiter. Its map is bounded and stale entries are
// periodically evicted; unknown or malformed peer addresses share one bucket.
type Limiter struct {
	mu         sync.Mutex
	entries    map[string]entry
	limit      int
	window     time.Duration
	maxEntries int
	lastSweep  time.Time
}

func NewLimiter(limit int, window time.Duration, maxEntries int) *Limiter {
	if limit < 1 || window <= 0 || maxEntries < 1 {
		panic("httpguard: invalid limiter configuration")
	}
	return &Limiter{entries: make(map[string]entry), limit: limit, window: window, maxEntries: maxEntries}
}

// ClientKey trusts only the socket peer address, not X-Forwarded-For or other
// caller-controlled headers. Set a trusted-proxy-aware peer adapter explicitly
// if deployment topology requires forwarded client addresses.
func ClientKey(r *http.Request) string {
	return parsePeer(r.RemoteAddr)
}

// EdgeClientKey uses the custom peer header supplied by the authenticated
// frontend and falls back to the TCP peer. Call only after the connector token
// gate; only the secret-bearing frontend should set this header from the
// Cloudflare-generated client address.
func EdgeClientKey(r *http.Request) string {
	if key := parsePeer(r.Header.Get("X-Trusted-Client-IP")); key != "unknown" {
		return key
	}
	return ClientKey(r)
}

func parsePeer(peer string) string {
	host, _, err := net.SplitHostPort(peer)
	if err != nil {
		host = peer
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return "unknown"
	}
	return addr.Unmap().String()
}

func (l *Limiter) Allow(key string, now time.Time) bool {
	if key == "" {
		key = "unknown"
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.entries) >= l.maxEntries || now.Sub(l.lastSweep) >= l.window {
		for k, v := range l.entries {
			if now.Sub(v.seen) >= l.window {
				delete(l.entries, k)
			}
		}
		l.lastSweep = now
	}
	current, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= l.maxEntries {
			return false
		}
		current = entry{start: now}
	}
	current.seen = now
	if now.Sub(current.start) >= l.window || now.Before(current.start) {
		current.start = now
		current.count = 0
	}
	if current.count >= l.limit {
		l.entries[key] = current
		return false
	}
	current.count++
	l.entries[key] = current
	return true
}

func (l *Limiter) Middleware(key func(*http.Request) string, next http.Handler) http.Handler {
	if key == nil {
		key = ClientKey
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !l.Allow(key(r), time.Now()) {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(l.window.Seconds()))))
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}
