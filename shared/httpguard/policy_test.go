package httpguard

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPolicyLimitsPeerAcrossRouteClasses(t *testing.T) {
	p := NewPolicy(8)
	peer := "198.51.100.44:5000"
	for i := 0; i < 6; i++ {
		r := httptest.NewRequest(http.MethodGet, "/internal/catalog-discovery", nil)
		r.RemoteAddr = peer
		allowed := p.allow(p.route(r.URL.Path), ClientKey(r), fixedNow())
		if allowed != (i < 5) {
			t.Fatalf("internal request %d allowed=%v", i+1, allowed)
		}
	}
	metadata := httptest.NewRequest(http.MethodGet, "/dramabox/v1/dramas", nil)
	metadata.RemoteAddr = peer
	if p.allow(p.route(metadata.URL.Path), ClientKey(metadata), fixedNow()) {
		t.Fatal("peer should remain over its restrictive cap across routes")
	}
}

func fixedNow() time.Time { return time.Unix(100, 0) }
