// Package httpapi serves the Shorten connector to the frontend.
//
// Contract matches the other connectors so one player drives all of them:
//
//	GET /v1/dramas
//	GET /v1/dramas/{id}
//	GET /v1/dramas/{id}/episodes
//	GET /v1/dramas/{id}/episodes/{episodeId}/playback?quality=720
//
// The catalogue is cached in the shared store. Playback is not integrated.
package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"shorten/internal/shortenapi"
	"shorten/internal/shortencatalog"
	"shared/catalog"
	"shared/catalogapi"
)

// Server serves the Shorten connector.
type Server struct {
	store    *catalog.DB
	client   *shortenapi.Client
	log      *slog.Logger
	origins  []string
	language string
}

// New builds a server. The client may be nil, in which case only cached series
// are served.
func New(store *catalog.DB, client *shortenapi.Client, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{store: store, client: client, log: log, language: "English"}
}

// WithOrigins sets CORS origins ("*" for dev).
func (s *Server) WithOrigins(o []string) *Server { s.origins = o; return s }

// WithLanguage sets the language label applied to ingested series.
func (s *Server) WithLanguage(l string) *Server {
	if l != "" {
		s.language = l
	}
	return s
}

// Routes builds the mux.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /v1/dramas", s.listDramas)
	mux.HandleFunc("GET /v1/dramas/{id}", s.drama)
	mux.HandleFunc("GET /v1/dramas/{id}/episodes", s.episodes)
	mux.HandleFunc("GET /v1/dramas/{id}/episodes/{episodeId}/playback", s.playback)
	return s.withCORS(mux)
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "provider": shortencatalog.Provider})
}

// ensure caches a series, fetching it on first use.
func (s *Server) ensure(ctx context.Context, id string) error {
	eps, err := s.store.Episodes(ctx, id)
	if err == nil && len(eps) > 0 {
		return nil
	}
	if s.client == nil {
		return errNotCached
	}
	series, err := shortencatalog.Fetch(ctx, s.client, id)
	if err != nil {
		return err
	}
	if len(series.Episodes) == 0 {
		return errNotCached
	}
	return s.store.SaveDiscovery(ctx, series.ToCatalog(), series.ToCatalogEpisodes(), nil)
}

var errNotCached = httpError{"series not in the catalogue and no upstream client configured"}

type httpError struct{ msg string }

func (e httpError) Error() string { return e.msg }

// listDramas serves the cached catalogue.
func (s *Server) listDramas(w http.ResponseWriter, r *http.Request) {
	catalogapi.Serve(w, r, func(ctx context.Context, q catalogapi.Query) (catalogapi.Result, error) {
		// Keep free and paid titles visible so the public catalogue can report
		// Shorten's provider-reported entitlement availability.
		q.CompleteOnly = false
		return s.store.Browse(ctx, shortencatalog.Provider, q)
	})
}

// drama returns metadata plus per-episode capability.
func (s *Server) drama(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	if err := s.ensure(ctx, id); err != nil {
		writeErr(w, statusFor(err), err.Error())
		return
	}
	series, err := s.store.GetSeries(ctx, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if series == nil {
		writeErr(w, http.StatusNotFound, "unknown series")
		return
	}
	eps, err := s.store.Episodes(ctx, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	total, playable, _, _ := s.store.Stats(ctx, id)
	entitlement := 0

	out := make([]map[string]any, 0, len(eps))
	for _, e := range eps {
		if e.EntitlementRequired {
			entitlement++
		}
		out = append(out, map[string]any{
			"chapterId": e.EpisodeID,
			"number":    e.Ordinal,
			"name":      e.Name,
			"duration":  e.Duration,
			"playable":  e.Capability == catalog.CapFull,
			"charged":   e.EntitlementRequired,
			"locked":    e.Capability != catalog.CapFull,
			"reason":    e.Reason,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"provider":         shortencatalog.Provider,
		"seriesId":         series.SeriesID,
		"title":            series.Title,
		"cover":            series.Cover,
		"description":      series.Description,
		"language":         series.Language,
		"languageCode":     series.LanguageCode,
		"tags":             series.Tags,
		"tagsEnglish":      series.Tags,
		"genres":           series.Genres,
		"canonicalUrl":     series.CanonicalURL,
		"total":            total,
		"playable":         playable,
		"episodeCount":     series.EpisodeCount,
		"playableCount":    playable,
		"entitlementCount": entitlement,
		"episodes":         out,
	})
}

// episodes is the cheap poll target.
func (s *Server) episodes(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	if err := s.ensure(ctx, id); err != nil {
		writeErr(w, statusFor(err), err.Error())
		return
	}
	eps, err := s.store.Episodes(ctx, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if len(eps) == 0 {
		writeErr(w, http.StatusNotFound, "series not in the catalogue")
		return
	}
	out := make([]map[string]any, 0, len(eps))
	entitlement := 0
	for _, e := range eps {
		if e.EntitlementRequired {
			entitlement++
		}
		item := map[string]any{
			"chapterId": e.EpisodeID,
			"number":    e.Ordinal,
			"name":      e.Name,
			"playable":  e.Capability == catalog.CapFull,
			"charged":   e.EntitlementRequired,
			"locked":    e.Capability != catalog.CapFull,
		}
		if e.Reason != "" {
			item["reason"] = e.Reason
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": shortencatalog.Provider, "seriesId": id, "entitlementCount": entitlement, "episodes": out})
}

// playback resolves one episode's media.
func (s *Server) playback(w http.ResponseWriter, r *http.Request) {
	seriesID := r.PathValue("id")
	episodeID := r.PathValue("episodeId")
	quality := 720
	if q := r.URL.Query().Get("quality"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 && n <= 2160 {
			quality = n
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	if err := s.ensure(ctx, seriesID); err != nil {
		writeErr(w, statusFor(err), err.Error())
		return
	}
	ep, err := s.store.EpisodeByID(ctx, episodeID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ep == nil {
		writeErr(w, http.StatusNotFound, "unknown episode")
		return
	}
	if ep.Capability != catalog.CapFull {
		httpErr(w, ep.Reason, "provider withholds media for this episode (paywall)")
		return
	}

	url := ep.HeroURL
	// Playlists carry an expiring auth_key, so resolve one per request.
	if s.client != nil {
		if drama, err := shortencatalog.Fetch(ctx, s.client, seriesID); err == nil {
			if fresh, err := shortencatalog.Media(ctx, s.client, drama, ep.Ordinal); err == nil {
				url = fresh
			} else {
				s.log.Warn("resolve media", "episode", episodeID, "err", err)
			}
		}
	}
	if url == "" {
		writeErr(w, http.StatusConflict, "no media URL recorded for this episode")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"provider":  shortencatalog.Provider,
		"chapterId": episodeID,
		"renditions": []map[string]any{{
			"url": url, "quality": quality, "codec": "H264", "kind": kindOf(url),
		}},
		"maxQuality": quality,
	})
}

// kindOf reports whether the URL is a playlist or a progressive file.
func kindOf(url string) string {
	if strings.Contains(url, ".m3u8") {
		return "hls"
	}
	return "mp4"
}

func httpErr(w http.ResponseWriter, reason, fallback string) {
	writeErr(w, http.StatusConflict, firstNonEmpty(reason, fallback))
}

func statusFor(err error) int {
	if he, ok := err.(httpError); ok {
		if he == errNotCached {
			return http.StatusNotFound
		}
	}
	return http.StatusBadGateway
}

func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allow := ""
		for _, o := range s.origins {
			if o == "*" || o == origin {
				allow = o
				break
			}
		}
		if allow != "" {
			if allow == "*" {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", origin)
			}
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
