// Package httpauth gates a connector behind a shared request token.
//
// Connector hosts remain network-reachable, so this gate is enforced at the
// service itself and remains independent of edge configuration. The frontend
// holds the token server-side and never exposes it to a browser.
package httpauth

import (
	"crypto/subtle"
	"net/http"
	"shared/httpguard"
	"strings"
	"time"
)

// Header carries the shared token.
const Header = "X-Connector-Token"

const realm = `Bearer realm="dramahaven-connector"`

// Require wraps next and rejects requests without the token.
//
// An empty token disables the public API check for local development. The
// internal catalog discovery endpoint always requires a configured token.
// /healthz stays open: it reports liveness only, and an
// external monitor should not have to hold a credential to read it.
func Require(token string, next http.Handler) http.Handler {
	token = strings.TrimSpace(token)
	if token == "" {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !methodAllowed(r) {
				http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Path == "/healthz" && r.Method != http.MethodGet {
				http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
				return
			}
			if isProtectedPath(r.URL.Path) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	want := []byte(token)
	failedAttempts := httpguard.NewLimiter(30, time.Minute, 10000)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !methodAllowed(r) {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/healthz" {
			if r.Method == http.MethodGet {
				next.ServeHTTP(w, r)
			} else {
				http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			}
			return
		}
		got := strings.TrimSpace(r.Header.Get(Header))
		if got == "" {
			if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
				got = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
			}
		}
		// Constant-time comparison so a wrong token cannot be probed byte by byte.
		if subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			if !failedAttempts.Allow(httpguard.ClientKey(r), time.Now()) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("WWW-Authenticate", realm)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireConfigured fails closed when a production service starts without a
// token. Use this for deployments; Require remains available for local tests.
func RequireConfigured(token string, next http.Handler) http.Handler {
	if strings.TrimSpace(token) == "" {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "connector authentication is not configured", http.StatusServiceUnavailable)
		})
	}
	return Require(token, next)
}

// WritePath is an administrative route that accepts a body. It is still
// authenticated by the shared token, but it cannot ride the GET/HEAD-only rule:
// media writes are explicit, opt-in operations and their handler rejects other
// methods itself.
//
// The default posture stays read-only. A write route is allowed only when the
// path is one of these exact shapes, so a typo or a future GET route can never
// become writable by accident.
type writeRule struct {
	method string
	path   string
}

var writePaths = []writeRule{
	{http.MethodPost, "/v1/dramas/#/download"},
	{http.MethodPost, "/internal/catalog-discovery"},
}

// matchesWritePath reports whether method+path is an allowed administrative
// write. "#" matches one non-empty path segment.
func matchesWritePath(method, path string) bool {
	for _, rule := range writePaths {
		if method != rule.method {
			continue
		}
		want := strings.Split(strings.Trim(rule.path, "/"), "/")
		got := strings.Split(strings.Trim(path, "/"), "/")
		if len(want) != len(got) {
			continue
		}
		ok := true
		for i := range want {
			if want[i] == "#" {
				if got[i] == "" {
					ok = false
					break
				}
				continue
			}
			if want[i] != got[i] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func isProtectedPath(path string) bool {
	return path == "/internal/catalog-discovery" || strings.HasPrefix(path, "/internal/catalog-discovery/")
}

// methodAllowed reports whether the gate may pass this request through at all.
// Reads (GET/HEAD) are always considered; writes only on an exact rule.
func methodAllowed(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return true
	case http.MethodPost:
		return matchesWritePath(r.Method, r.URL.Path)
	}
	return false
}
