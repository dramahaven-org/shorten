package httpauth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func okHandler(hit *bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hit = true
		w.WriteHeader(http.StatusOK)
	})
}

func TestRequireDisabledWithoutToken(t *testing.T) {
	hit := false
	h := Require("", okHandler(&hit))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/dramas", nil))
	if rec.Code != http.StatusOK || !hit {
		t.Fatalf("empty token should pass through, got %d hit=%v", rec.Code, hit)
	}
}

func TestRequireConfiguredFailsClosedWithoutToken(t *testing.T) {
	hit := false
	h := RequireConfigured(" \t", okHandler(&hit))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/dramas", nil))
	if rec.Code != http.StatusServiceUnavailable || hit {
		t.Fatalf("missing production token: status=%d hit=%v, want 503", rec.Code, hit)
	}
}

func TestRequireConfiguredAcceptsTokenAndGatesRequests(t *testing.T) {
	hit := false
	h := RequireConfigured("secret", okHandler(&hit))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/dramas", nil))
	if rec.Code != http.StatusUnauthorized || hit {
		t.Fatalf("missing token: status=%d hit=%v, want 401", rec.Code, hit)
	}
}

func TestRequireDisabledStillRejectsNonReadMethods(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		hit := false
		h := Require("", okHandler(&hit))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/v1/dramas", nil))
		if rec.Code != http.StatusMethodNotAllowed || hit {
			t.Errorf("%s: status=%d hit=%v, want 405 and no handler", method, rec.Code, hit)
		}
	}
}

func TestInternalDiscoveryAlwaysRequiresConfiguredToken(t *testing.T) {
	for _, token := range []string{"", "secret"} {
		for _, path := range []string{"/internal/catalog-discovery", "/internal/catalog-discovery/refresh"} {
			hit := false
			h := Require(token, okHandler(&hit))
			r := httptest.NewRecorder()
			h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
			if r.Code != http.StatusUnauthorized || hit {
				t.Fatalf("token=%q path=%s status=%d hit=%v", token, path, r.Code, hit)
			}
		}
	}
}

func TestInternalDiscoveryPostRequiresTokenAndExactPath(t *testing.T) {
	for _, token := range []string{"", "secret"} {
		hit := false
		h := Require(token, okHandler(&hit))
		req := httptest.NewRequest(http.MethodPost, "/internal/catalog-discovery", nil)
		if token != "" {
			req.Header.Set(Header, token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if token == "" {
			if rec.Code != http.StatusUnauthorized || hit {
				t.Fatalf("discovery POST without configured token: status=%d hit=%v, want 401", rec.Code, hit)
			}
		} else if rec.Code != http.StatusOK || !hit {
			t.Fatalf("authenticated discovery POST: status=%d hit=%v, want handler", rec.Code, hit)
		}
	}

	for _, path := range []string{"/internal/catalog-discovery/refresh", "/internal/other"} {
		hit := false
		h := Require("secret", okHandler(&hit))
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set(Header, "secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed || hit {
			t.Errorf("POST %s: status=%d hit=%v, want 405", path, rec.Code, hit)
		}
	}
}

func TestRequireRejectsMethodsBeforeAuthentication(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		hit := false
		h := Require("secret", okHandler(&hit))
		req := httptest.NewRequest(method, "/v1/dramas", nil)
		req.Header.Set(Header, "secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed || hit {
			t.Errorf("%s: status=%d hit=%v, want 405 and no handler", method, rec.Code, hit)
		}
	}
}

func TestHealthOnlyAllowsGet(t *testing.T) {
	hit := false
	h := Require("secret", okHandler(&hit))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/healthz", nil))
	if rec.Code != http.StatusMethodNotAllowed || hit {
		t.Fatalf("HEAD /healthz: status=%d hit=%v, want 405", rec.Code, hit)
	}
}

func TestRequireRejectsMissingAndWrong(t *testing.T) {
	for name, header := range map[string]string{
		"missing": "",
		"wrong":   "nope",
		"prefix":  "secret-extra",
	} {
		hit := false
		h := Require("secret", okHandler(&hit))
		req := httptest.NewRequest(http.MethodGet, "/v1/dramas", nil)
		if header != "" {
			req.Header.Set(Header, header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || hit {
			t.Errorf("%s: got %d hit=%v, want 401", name, rec.Code, hit)
		}
	}
}

func TestRequireThrottlesRepeatedInvalidTokensWithoutCountingValidAuth(t *testing.T) {
	hit := false
	h := Require("secret", okHandler(&hit))
	for i := 0; i < 30; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/dramas", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("invalid attempt %d returned %d", i+1, rec.Code)
		}
	}
	blocked := httptest.NewRecorder()
	h.ServeHTTP(blocked, httptest.NewRequest(http.MethodGet, "/v1/dramas", nil))
	if blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("excessive invalid auth: status=%d, want 429", blocked.Code)
	}
	valid := httptest.NewRequest(http.MethodGet, "/v1/dramas", nil)
	valid.Header.Set(Header, "secret")
	ok := httptest.NewRecorder()
	h.ServeHTTP(ok, valid)
	if ok.Code != http.StatusOK || !hit {
		t.Fatalf("valid auth must not be throttled by prior failures: status=%d hit=%v", ok.Code, hit)
	}
}

func TestRequireAcceptsHeaderAndBearer(t *testing.T) {
	cases := []func(*http.Request){
		func(r *http.Request) { r.Header.Set(Header, "secret") },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer secret") },
	}
	for i, decorate := range cases {
		hit := false
		h := Require("secret", okHandler(&hit))
		req := httptest.NewRequest(http.MethodGet, "/v1/dramas", nil)
		decorate(req)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !hit {
			t.Errorf("case %d: got %d hit=%v, want 200", i, rec.Code, hit)
		}
	}
}

func TestHealthStaysOpen(t *testing.T) {
	hit := false
	h := Require("secret", okHandler(&hit))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !hit {
		t.Fatalf("healthz should bypass the gate, got %d", rec.Code)
	}
}

// A download is an explicit, opt-in write. It must reach the handler, but only
// on the exact administrative route and only with the token: everything else
// stays read-only.
func TestDownloadWriteRouteRequiresTokenAndExactPath(t *testing.T) {
	hit := false
	h := Require("secret", okHandler(&hit))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/dramas/42000021382/download", nil))
	if rec.Code != http.StatusUnauthorized || hit {
		t.Fatalf("download without token: status=%d hit=%v, want 401", rec.Code, hit)
	}

	hit = false
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/dramas/42000021382/download", nil)
	req.Header.Set(Header, "secret")
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusMethodNotAllowed || !hit {
		t.Fatalf("download with token: status=%d hit=%v, want it to reach the handler", rec.Code, hit)
	}

	// Writes must not leak onto other paths or other methods.
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v1/dramas/42000021382/playback"},
		{http.MethodPost, "/v1/dramas/download"},
		{http.MethodPost, "/v1/dramas/42000021382/download/extra"},
		{http.MethodPut, "/v1/dramas/42000021382/download"},
	} {
		hit = false
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Header.Set(Header, "secret")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed || hit {
			t.Errorf("%s %s: status=%d hit=%v, want 405 and no handler", c.method, c.path, rec.Code, hit)
		}
	}
}
