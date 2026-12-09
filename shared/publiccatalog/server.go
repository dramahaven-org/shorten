package publiccatalog

import (
	"context"
	"encoding/json"
	"net/http"
	"shared/catalogapi"
	"shared/httpguard"
	"strconv"
	"time"
)

func Handler(store *Store) http.Handler {
	return HandlerWithLimiter(store, httpguard.NewLimiter(60, 10*time.Second, 10000))
}

// HandlerWithLimiter wraps the public browse API with a bounded per-peer
// limiter. It runs before query parsing and database reads.
func HandlerWithLimiter(store *Store, limiter *httpguard.Limiter) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok", "service": "public-catalog"})
	})
	browse := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "private, no-store")
		fail := func(status int, message string) {
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(map[string]any{"status": status, "error": message})
		}
		provider := r.PathValue("provider")
		if provider != "reelshort" && provider != "dramabox" {
			fail(404, "unknown provider")
			return
		}
		q, err := catalogapi.Parse(r.URL.Query())
		if err != nil {
			fail(400, err.Error())
			return
		}
		revision := int64(0)
		media, err := ParseMediaQuery(r.URL.Query())
		if err != nil {
			fail(400, err.Error())
			return
		}
		if raw := r.URL.Query().Get("revision"); raw != "" {
			revision, err = strconv.ParseInt(raw, 10, 64)
			if err != nil || revision < 1 {
				fail(400, "invalid revision")
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		result, err := store.Browse(ctx, provider, q, revision, media)
		if err != nil {
			fail(503, "catalog unavailable")
			return
		}
		json.NewEncoder(w).Encode(result)
	})
	mux.Handle("GET /{provider}/v1/dramas", limiter.Middleware(nil, browse))
	return mux
}
