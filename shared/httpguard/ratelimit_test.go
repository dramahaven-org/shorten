package httpguard

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLimiterWindowAndIsolation(t *testing.T) {
	l := NewLimiter(2, time.Second, 8)
	now := time.Unix(100, 0)
	if !l.Allow("a", now) || !l.Allow("a", now) || l.Allow("a", now) {
		t.Fatal("expected two allows then a rejection")
	}
	if !l.Allow("b", now) {
		t.Fatal("client buckets should be isolated")
	}
	if !l.Allow("a", now.Add(time.Second)) {
		t.Fatal("expired window should reset")
	}
}

func TestLimiterBoundsDistinctClients(t *testing.T) {
	l := NewLimiter(5, time.Minute, 2)
	now := time.Now()
	if !l.Allow("a", now) || !l.Allow("b", now) {
		t.Fatal("first two clients should be admitted")
	}
	if l.Allow("c", now) {
		t.Fatal("new key must be rejected when table is full")
	}
	if !l.Allow("c", now.Add(time.Minute)) {
		t.Fatal("expired entries should be evicted")
	}
}

func TestClientKeyIgnoresSpoofedForwardedHeaders(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "192.0.2.3:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.8")
	if got := ClientKey(r); got != "192.0.2.3" {
		t.Fatalf("key=%q; must use direct peer, not forwarded header", got)
	}
}

func TestEdgeClientKeyUsesOnlyValidatedCloudflareAddress(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.0.0.2:443"
	r.Header.Set("X-Trusted-Client-IP", "203.0.113.8")
	if got := EdgeClientKey(r); got != "203.0.113.8" {
		t.Fatalf("edge key=%q", got)
	}
	r.Header.Set("X-Trusted-Client-IP", "spoofed invalid value")
	if got := EdgeClientKey(r); got != "10.0.0.2" {
		t.Fatalf("invalid edge key must fall back to peer; got %q", got)
	}
}

func TestMiddlewareReturns429AndRetryAfter(t *testing.T) {
	hit := 0
	limiter := NewLimiter(1, time.Second, 4)
	h := limiter.Middleware(func(*http.Request) string { return "client" }, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit++
		w.WriteHeader(http.StatusOK)
	}))
	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/", nil))
	second := httptest.NewRecorder()
	h.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/", nil))
	if first.Code != http.StatusOK || second.Code != http.StatusTooManyRequests || second.Header().Get("Retry-After") == "" || hit != 1 {
		t.Fatalf("first=%d second=%d retry=%q hit=%d", first.Code, second.Code, second.Header().Get("Retry-After"), hit)
	}
}
