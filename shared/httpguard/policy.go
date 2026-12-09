package httpguard

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

type routeLimit struct {
	prefix string
	limit  int
	window time.Duration
}

// Policy routes requests to small bounded limiters before application work.
// The same peer bucket is shared across routes, preventing route rotation from
// multiplying the total allowance.
type Policy struct {
	mu       sync.Mutex
	limiters map[string]*Limiter
	seen     map[string]time.Time
	maxKeys  int
	routes   []routeLimit
}

func NewPolicy(maxKeys int) *Policy {
	if maxKeys < 1 {
		panic("httpguard: invalid policy configuration")
	}
	return &Policy{
		limiters: make(map[string]*Limiter), seen: make(map[string]time.Time), maxKeys: maxKeys,
		routes: []routeLimit{
			{prefix: "/internal/", limit: 5, window: time.Minute},
			{prefix: "/v1/dramas", limit: 120, window: time.Minute},
			{prefix: "/", limit: 240, window: time.Minute},
		},
	}
}

func (p *Policy) Middleware(next http.Handler) http.Handler {
	return p.MiddlewareWithKey(ClientKey, next)
}

func (p *Policy) MiddlewareWithKey(keyFunc func(*http.Request) string, next http.Handler) http.Handler {
	if keyFunc == nil {
		keyFunc = ClientKey
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := keyFunc(r)
		policy := p.route(r.URL.Path)
		if !p.allow(policy, key, time.Now()) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (p *Policy) route(path string) routeLimit {
	for _, candidate := range p.routes {
		if candidate.prefix == "/" || strings.HasPrefix(path, candidate.prefix) {
			return candidate
		}
	}
	return routeLimit{prefix: "/", limit: 240, window: time.Minute}
}

func (p *Policy) allow(policy routeLimit, key string, now time.Time) bool {
	// One counter per peer; the most restrictive limit observed for that peer
	// applies across endpoint classes, so route rotation cannot multiply quota.
	mapKey := key
	p.mu.Lock()
	limiter := p.limiters[mapKey]
	if limiter == nil {
		if len(p.limiters) >= p.maxKeys {
			for staleKey, lastSeen := range p.seen {
				if now.Sub(lastSeen) >= time.Minute {
					delete(p.limiters, staleKey)
					delete(p.seen, staleKey)
				}
			}
		}
		if len(p.limiters) >= p.maxKeys {
			p.mu.Unlock()
			return false
		}
		limiter = NewLimiter(policy.limit, policy.window, 1)
		p.limiters[mapKey] = limiter
	} else if policy.limit < limiter.limit {
		limiter.mu.Lock()
		limiter.limit = policy.limit
		limiter.window = policy.window
		limiter.mu.Unlock()
	}
	p.seen[mapKey] = now
	p.mu.Unlock()
	return limiter.Allow("single", now)
}
