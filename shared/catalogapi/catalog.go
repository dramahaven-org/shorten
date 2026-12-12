// Package catalogapi exposes a read-only, provider-neutral catalog contract.
// It never resolves media, creates accounts, or changes episode access.
package catalogapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/stdlib"
)

type Query struct {
	Search, Language, Edition, Availability, Tag, Sort string
	Issue                                              string
	Exclude                                            []string
	Page, Limit                                        int
	// CompleteOnly withholds titles that are not fully playable. Parse turns it on
	// for the public catalogue; a query built in code (catalogue sync) keeps the
	// zero value so availability data it does not have cannot hide every row.
	CompleteOnly bool
}

func Parse(v url.Values) (Query, error) {
	q := Query{Search: strings.TrimSpace(v.Get("q")), Language: strings.TrimSpace(v.Get("language")), Edition: strings.TrimSpace(v.Get("edition")), Availability: v.Get("availability"), Tag: strings.TrimSpace(v.Get("tag")), Sort: v.Get("sort"), Page: 1, Limit: 24}
	q.Issue = v.Get("issue")
	// The public catalogue lists complete titles only. ?scope=all is the
	// diagnostic escape hatch. Parse is only reached by the public connectors,
	// so a catalogue-sync caller that builds a Query in code is unaffected.
	q.CompleteOnly = v.Get("scope") != "all"
	switch q.Issue {
	case "", "title", "description", "cover", "language":
	default:
		return q, fmt.Errorf("invalid issue")
	}
	if len(v["exclude"]) > 100 {
		return q, fmt.Errorf("too many excluded ids")
	}
	seen := map[string]bool{}
	for _, id := range v["exclude"] {
		if len(id) == 0 || len(id) > 100 {
			return q, fmt.Errorf("invalid excluded id")
		}
		for _, c := range id {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
				return q, fmt.Errorf("invalid excluded id")
			}
		}
		if !seen[id] {
			q.Exclude = append(q.Exclude, id)
			seen[id] = true
		}
	}
	if q.Availability == "" {
		q.Availability = v.Get("playback")
	}
	if utf8.RuneCountInString(q.Search) > 200 || len(q.Language) > 80 || len(q.Edition) > 80 || utf8.RuneCountInString(q.Tag) > 80 {
		return q, fmt.Errorf("query is too long")
	}
	for _, field := range []struct {
		name string
		out  *int
		max  int
	}{{"page", &q.Page, 1000000}, {"limit", &q.Limit, 500}} {
		if raw := v.Get(field.name); raw != "" {
			n, e := strconv.Atoi(raw)
			if e != nil || n < 1 || n > field.max {
				return q, fmt.Errorf("invalid %s", field.name)
			}
			*field.out = n
		}
	}
	if q.Sort == "" {
		q.Sort = "updated_desc"
	}
	switch q.Sort {
	case "updated_desc", "released_desc", "views_desc", "title_asc", "title_desc", "episodes_desc", "coverage_desc":
	default:
		return q, fmt.Errorf("invalid sort")
	}
	switch q.Availability {
	case "", "full", "partial", "locked", "unknown":
	default:
		return q, fmt.Errorf("invalid availability")
	}
	return q, nil
}

type Entry struct {
	ID                  string `json:"id"`
	Provider            string `json:"provider"`
	SeriesID            string `json:"seriesId"`
	BookID              string `json:"bookId,omitempty"` // DramaBox compatibility alias.
	Title               string `json:"title"`
	Cover               string `json:"cover"`
	Description         string `json:"description"`
	Language            string `json:"language"`
	LanguageCode        string `json:"languageCode"`
	Edition             string `json:"edition"`
	CanonicalURL        string `json:"canonicalUrl"`
	ChapterCount        int    `json:"chapterCount"`
	PlayableCount       int    `json:"playableCount"` // Legacy alias: source availability, not a decode guarantee.
	EntitlementCount    int    `json:"entitlementCount,omitempty"`
	PremiumEpisodeCount int    `json:"premiumEpisodeCount,omitempty"`
	Playback            string `json:"playback"`
	// ViewCount is the provider's display string (e.g. "6.3M"), not a number:
	// DramaBox reports a formatted count, so 0-vs-unknown cannot be inferred.
	ViewCount   string            `json:"viewCount,omitempty"`
	ReleaseDate string            `json:"releaseDate,omitempty"`
	UpdatedAt   string            `json:"updatedAt"`
	Languages   *LanguageMetadata `json:"languages,omitempty"`
	// Tags are the provider's canonical English theme tags. Localized variants
	// stay on the detail route so filtering never splits one theme in two.
	Tags []string `json:"tags,omitempty"`
	// Locales are the localized editions stored for this series, English first.
	// Empty means the provider has not been crawled for editions yet.
	Locales []string `json:"locales,omitempty"`
}

// LanguageMetadata keeps content evidence separate from the catalog/UI locale.
// Unknown is not an assertion that a title has no audio or subtitle tracks.
type LanguageMetadata struct {
	OriginalLanguage  string   `json:"originalLanguage"`
	AudioLanguages    []string `json:"audioLanguages"`
	DubLanguages      []string `json:"dubLanguages"`
	SubtitleLanguages []string `json:"subtitleLanguages"`
	DubbingStatus     string   `json:"dubbingStatus"`
	AudioStatus       string   `json:"audioStatus"`
	SubtitleStatus    string   `json:"subtitleStatus"`
	EditionLanguage   string   `json:"editionLanguage"`
	HasDubbedEdition  *bool    `json:"hasDubbedEdition"`
	CheckedAt         string   `json:"checkedAt"`
	SourceURL         string   `json:"sourceUrl"`
	Source            string   `json:"source"`
	ResolvedSeriesID  string   `json:"resolvedSeriesId,omitempty"`
}
type Facets struct {
	Languages         []string     `json:"languages"`
	Editions          []string     `json:"editions"`
	LanguageCounts    []FacetCount `json:"languageCounts"`
	EditionCounts     []FacetCount `json:"editionCounts"`
	Tags              []TagFacet   `json:"tags"`
	OriginalLanguages []string     `json:"originalLanguages"`
	AudioLanguages    []string     `json:"audioLanguages"`
	DubLanguages      []string     `json:"dubLanguages"`
	SubtitleLanguages []string     `json:"subtitleLanguages"`
}

// FacetCount is one case-insensitive facet value and the number of visible titles carrying it.
type FacetCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// TagFacet is one canonical tag and how many indexed titles carry it. Counts
// rank the facet, so the UI offers the themes the library actually has.
type TagFacet struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}
type Result struct {
	Version                  int     `json:"version"`
	Provider                 string  `json:"provider"`
	Scope                    string  `json:"scope"`
	CoverageBasis            string  `json:"coverageBasis"`
	Count                    int     `json:"count"`
	Total                    int     `json:"total"`
	IndexedTotal             int     `json:"indexedTotal"`
	EntitlementPlayableTotal int     `json:"entitlementPlayableTotal,omitempty"`
	EntitlementRequiredTotal int     `json:"entitlementRequiredTotal,omitempty"`
	PremiumEpisodeTotal      int     `json:"premiumEpisodeTotal,omitempty"`
	PremiumTitleTotal        int     `json:"premiumTitleTotal,omitempty"`
	Page                     int     `json:"page"`
	Limit                    int     `json:"limit"`
	HasMore                  bool    `json:"hasMore"`
	Sort                     string  `json:"sort"`
	Facets                   Facets  `json:"facets"`
	Dramas                   []Entry `json:"dramas"`
}

// ServingCacheTTL caches identical listing queries in-process. Zero (the
// default) keeps read-after-write exact, which catalogue sync, ingest tools
// and every test rely on; the serving binaries set it so a page render
// answers from memory instead of rescanning the whole projection while
// discovery keeps writing. The window matches the frontend's own cache: a
// revalidation then finds either a warm entry or a cleanly expired one, and
// because the frontend anchors its expiry at fetch time, a shared entry can
// at most double the staleness of one response — the order of a discovery
// batch, not of a structural change.
//
// An expired entry keeps answering for one further window while a refresh
// runs in the background: a cold database must not block a page render when
// a good-enough answer already exists.
var ServingCacheTTL time.Duration

// ServingCacheCap bounds how many distinct queries stay cached. Sitemap and
// browse walkers legitimately produce hundreds of keys; expired entries are
// pruned first, and the rest evicts arbitrarily beyond the cap.
var ServingCacheCap = 512

// ServingCacheErrTTL bounds negative caching: a failing database is retried
// soon rather than being frozen for the full window.
const ServingCacheErrTTL = 30 * time.Second

type servingEntry struct {
	result     Result
	err        error
	expires    time.Time
	staleUntil time.Time
}

type servingFlight struct {
	done  chan struct{}
	entry servingEntry
}

var (
	servingMu       sync.Mutex
	servingCache    = map[string]servingEntry{}
	servingInflight = map[string]*servingFlight{}
	facetMu         sync.Mutex
	facetCache      = map[string]facetEntry{}
)

type facetEntry struct {
	facets  Facets
	expires time.Time
}

func copyFacets(f Facets) Facets {
	return Facets{
		Languages: append([]string{}, f.Languages...), Editions: append([]string{}, f.Editions...),
		LanguageCounts: append([]FacetCount{}, f.LanguageCounts...), EditionCounts: append([]FacetCount{}, f.EditionCounts...),
		Tags: append([]TagFacet{}, f.Tags...), OriginalLanguages: append([]string{}, f.OriginalLanguages...),
		AudioLanguages: append([]string{}, f.AudioLanguages...), DubLanguages: append([]string{}, f.DubLanguages...),
		SubtitleLanguages: append([]string{}, f.SubtitleLanguages...),
	}
}

// Facets depend on the catalogue scope, provider source and capability
// bindings, but not on the current search or sort. Cache them separately so
// every new search term does not repeat the same full-catalogue scans.
func cachedFacets(key string) (Facets, bool) {
	if ServingCacheTTL <= 0 {
		return Facets{}, false
	}
	facetMu.Lock()
	defer facetMu.Unlock()
	entry, ok := facetCache[key]
	if !ok || !time.Now().Before(entry.expires) {
		delete(facetCache, key)
		return Facets{}, false
	}
	return copyFacets(entry.facets), true
}

func storeFacets(key string, facets Facets) {
	if ServingCacheTTL <= 0 {
		return
	}
	facetMu.Lock()
	defer facetMu.Unlock()
	if len(facetCache) >= ServingCacheCap {
		now := time.Now()
		for oldKey, entry := range facetCache {
			if !now.Before(entry.expires) {
				delete(facetCache, oldKey)
			}
		}
		if len(facetCache) >= ServingCacheCap {
			for oldKey := range facetCache {
				delete(facetCache, oldKey)
				break
			}
		}
	}
	facetCache[key] = facetEntry{facets: copyFacets(facets), expires: time.Now().Add(ServingCacheTTL)}
}

func newServingEntry(result Result, err error) servingEntry {
	entry := servingEntry{result: result, err: err}
	ttl := ServingCacheTTL
	if err != nil {
		// A failure has no "good enough" copy: negative entries answer only
		// inside their short window and are never served stale.
		ttl = ServingCacheErrTTL
		if ttl > ServingCacheTTL {
			ttl = ServingCacheTTL
		}
		entry.expires = time.Now().Add(ttl)
		entry.staleUntil = entry.expires
		return entry
	}
	entry.expires = time.Now().Add(ttl)
	entry.staleUntil = entry.expires.Add(ttl)
	return entry
}

func bindingsKey(bindings []any) string {
	var b strings.Builder
	for _, v := range bindings {
		fmt.Fprintf(&b, "%v\x1f", v)
	}
	return b.String()
}

func queryKey(q Query) string {
	var b strings.Builder
	fmt.Fprintf(&b, "q=%s\x1ftag=%s\x1flang=%s\x1fed=%s\x1fav=%s\x1fissue=%s\x1fsort=%s\x1fpage=%d\x1flimit=%d\x1fcomplete=%t\x1fexclude=", q.Search, q.Tag, q.Language, q.Edition, q.Availability, q.Issue, q.Sort, q.Page, q.Limit, q.CompleteOnly)
	for _, id := range q.Exclude {
		b.WriteString(id)
		b.WriteByte(',')
	}
	return b.String()
}

// servingLookup reports the entry's state: "fresh" answers directly,
// "stale" may be served while a refresh runs, and anything past its stale
// bound is a miss.
func servingLookup(key string) (servingEntry, string) {
	servingMu.Lock()
	defer servingMu.Unlock()
	e, ok := servingCache[key]
	if !ok {
		return servingEntry{}, "miss"
	}
	now := time.Now()
	if e.err != nil {
		if now.After(e.expires) {
			return servingEntry{}, "miss"
		}
		return e, "fresh"
	}
	if now.After(e.staleUntil) {
		return servingEntry{}, "miss"
	}
	if now.After(e.expires) {
		return e, "stale"
	}
	return e, "fresh"
}

func servingStore(key string, entry servingEntry) {
	servingMu.Lock()
	defer servingMu.Unlock()
	if len(servingCache) >= ServingCacheCap {
		for k, v := range servingCache {
			if time.Now().After(v.expires) {
				delete(servingCache, k)
			}
		}
		for k := range servingCache {
			if len(servingCache) < ServingCacheCap {
				break
			}
			delete(servingCache, k)
		}
	}
	servingCache[key] = entry
}

// resultCopy shields the cached value from caller mutation: publiccatalog
// rewrites scope fields and some servers re-encode facets, so a cache hit
// must hand out its own slice headers. The fresh slices start non-nil so a
// cached hit keeps the exact "[]" JSON shape a live query produces.
func resultCopy(r Result) Result {
	out := r
	out.Facets.Languages = append([]string{}, r.Facets.Languages...)
	out.Facets.Editions = append([]string{}, r.Facets.Editions...)
	out.Facets.LanguageCounts = append([]FacetCount{}, r.Facets.LanguageCounts...)
	out.Facets.EditionCounts = append([]FacetCount{}, r.Facets.EditionCounts...)
	out.Facets.Tags = append([]TagFacet{}, r.Facets.Tags...)
	out.Facets.OriginalLanguages = append([]string{}, r.Facets.OriginalLanguages...)
	out.Facets.AudioLanguages = append([]string{}, r.Facets.AudioLanguages...)
	out.Facets.DubLanguages = append([]string{}, r.Facets.DubLanguages...)
	out.Facets.SubtitleLanguages = append([]string{}, r.Facets.SubtitleLanguages...)
	out.Dramas = append([]Entry{}, r.Dramas...)
	return out
}

// Source SQL is a connector-owned constant, never an HTTP parameter. It projects:
// series_id,title,cover,description,language,language_code,edition,canonical_url,
// declared_count,indexed_count,available_count,entitlement_count,updated_at. No private/media fields.
func List(ctx context.Context, db *sql.DB, provider, source string, q Query) (Result, error) {
	return ListSource(ctx, db, provider, source, q)
}

// ListWithLocales is List plus the localized-edition index for the page.
// bindings are positional parameters owned by the connector's source SQL, such
// as the member-session capability flag. They bind before the query filters,
// matching their position inside the source string.
func ListWithLocales(ctx context.Context, db *sql.DB, provider, source string, q Query, locales LocaleIndex, bindings ...any) (Result, error) {
	return listSource(ctx, db, provider, source, q, locales, bindings...)
}

// LocaleIndex maps series ids to the locales they have a stored edition for.
type LocaleIndex func(context.Context, []string) (map[string][]string, error)

// ListSource additionally binds parameters used by the connector-owned source.
func ListSource(ctx context.Context, db *sql.DB, provider, source string, q Query, bindings ...any) (Result, error) {
	return listSource(ctx, db, provider, source, q, nil, bindings...)
}

func listSource(ctx context.Context, db *sql.DB, provider, source string, q Query, locales LocaleIndex, bindings ...any) (Result, error) {
	if ServingCacheTTL <= 0 {
		return listSourceDB(ctx, db, provider, source, q, locales, bindings...)
	}
	// One key per distinct query: provider identity, the connector-owned
	// source and its bindings, and every field that can change the answer.
	key := provider + "\x1f" + source + "\x1f" + bindingsKey(bindings) + "\x1f" + queryKey(q)
	if entry, state := servingLookup(key); state == "fresh" {
		if entry.err != nil {
			return entry.result, entry.err
		}
		return resultCopy(entry.result), nil
	} else if state == "stale" {
		// Serve the expired copy immediately and refresh in the background:
		// a cold database must not block a page render when a good-enough
		// answer already exists.
		refreshServing(key, db, provider, source, q, locales, bindings)
		return resultCopy(entry.result), nil
	}
	// A single-flight group collapses a stampede on one cold key: crawlers and
	// the frontend's failure window tend to rediscover the same URL together.
	servingMu.Lock()
	if flight, ok := servingInflight[key]; ok {
		servingMu.Unlock()
		<-flight.done
		if flight.entry.err != nil {
			return flight.entry.result, flight.entry.err
		}
		return resultCopy(flight.entry.result), nil
	}
	flight := &servingFlight{done: make(chan struct{})}
	servingInflight[key] = flight
	servingMu.Unlock()
	result, err := listSourceDB(ctx, db, provider, source, q, locales, bindings...)
	flight.entry = newServingEntry(result, err)
	close(flight.done)
	servingMu.Lock()
	delete(servingInflight, key)
	servingMu.Unlock()
	// A cancelled context is the caller's choice, not the database's health:
	// a story page aborting its 300ms "related titles" probe mid-query must
	// not freeze the same query for every other visitor. Deadline expiry (the
	// server's own bound) stays cacheable as a genuine slow-database signal.
	cancelled := errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled
	if err == nil || !cancelled {
		servingStore(key, flight.entry)
	}
	if err != nil {
		// A failed query's partial result only feeds the request log; it is
		// never served.
		return result, err
	}
	return resultCopy(result), nil
}

// refreshServing starts one background refresh for a stale entry, joining the
// same single-flight map a cold miss uses, so concurrent stale hits pay for
// exactly one query. The refresh is detached from the caller's request: it
// outlives the response that triggered it.
func refreshServing(key string, db *sql.DB, provider, source string, q Query, locales LocaleIndex, bindings []any) {
	servingMu.Lock()
	if _, ok := servingInflight[key]; ok {
		// A refresh is already running; this caller just takes the stale copy.
		servingMu.Unlock()
		return
	}
	flight := &servingFlight{done: make(chan struct{})}
	servingInflight[key] = flight
	servingMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		result, err := listSourceDB(ctx, db, provider, source, q, locales, bindings...)
		flight.entry = newServingEntry(result, err)
		close(flight.done)
		servingMu.Lock()
		delete(servingInflight, key)
		old, hadOld := servingCache[key]
		servingMu.Unlock()
		if err == nil {
			servingStore(key, flight.entry)
			return
		}
		// A failed refresh must not evict a copy that is still stale-servable:
		// during an outage the previous answer keeps rendering pages until its
		// stale bound passes, and the next request retries the refresh.
		servingMu.Lock()
		if !hadOld || old.err != nil || time.Now().After(old.staleUntil) {
			servingCache[key] = flight.entry
		}
		servingMu.Unlock()
	}()
}

func listSourceDB(ctx context.Context, db *sql.DB, provider, source string, q Query, locales LocaleIndex, bindings ...any) (Result, error) {
	r := Result{Version: 1, Provider: provider, Scope: "ingested", CoverageBasis: "stored-source-availability", Page: q.Page, Limit: q.Limit, Sort: q.Sort, Dramas: []Entry{}, Facets: Facets{Languages: []string{}, Editions: []string{}, LanguageCounts: []FacetCount{}, EditionCounts: []FacetCount{}, Tags: []TagFacet{}, OriginalLanguages: []string{}, AudioLanguages: []string{}, DubLanguages: []string{}, SubtitleLanguages: []string{}}}
	if q.Page < 1 || q.Limit < 1 {
		return r, fmt.Errorf("invalid pagination")
	}
	dial := dialectOf(db)
	cte := `WITH source AS (` + source + `), counts AS (
		SELECT *, ` + dial.greatest("0", "declared_count", "indexed_count") + ` AS chapter_count,
		 ` + dial.least(dial.greatest("0", "available_count"), dial.greatest("0", "declared_count", "indexed_count")) + ` AS available,
		 ` + dial.least(dial.greatest("0", "entitlement_count"), dial.greatest("0", "declared_count", "indexed_count")) + ` AS entitlement,
		 ` + dial.least(dial.greatest("0", "premium_episode_count"), dial.greatest("0", "declared_count", "indexed_count")) + ` AS premium_episodes FROM source
	), catalog AS (SELECT *, CASE WHEN indexed_count=0 THEN 'unknown' WHEN available=0 THEN 'locked'
	 WHEN chapter_count>0 AND available>=chapter_count THEN 'full' ELSE 'partial' END AS playback FROM counts) `
	where := " WHERE 1=1"
	args := append([]any{}, bindings...)
	if q.Search != "" {
		escape := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
		term := "%" + escape.Replace(q.Search) + "%"
		// SQLite's LIKE is ASCII case-insensitive; PostgreSQL's is not, so the
		// Postgres form uses ILIKE to keep search results identical.
		where += ` AND (title ` + dial.ilike + ` ? ESCAPE '\' OR series_id ` + dial.ilike + ` ? ESCAPE '\' OR description ` + dial.ilike + ` ? ESCAPE '\' OR tags_en ` + dial.ilike + ` ? ESCAPE '\' OR tags ` + dial.ilike + ` ? ESCAPE '\')`
		args = append(args, term, term, term, term, term)
	}
	if q.Tag != "" {
		// tags_en is a comma-separated list; match a whole element, never a
		// substring ("Drama" must not match "Melodrama").
		where += ` AND ` + dial.instr(`','||tags_en||','`, `','||?||','`) + ` > 0`
		args = append(args, q.Tag)
	}
	if q.Language != "" {
		where += ` AND (LOWER(language)=LOWER(?) OR LOWER(language_code)=LOWER(?) OR LOWER(SUBSTR(language_code,1,` + dial.instr(`language_code||'-'`, `'-'`) + `-1))=LOWER(?))`
		args = append(args, q.Language, q.Language, q.Language)
	}
	if q.Edition != "" {
		where += ` AND LOWER(edition)=LOWER(?)`
		args = append(args, q.Edition)
	}
	if q.Availability != "" {
		where += ` AND playback=?`
		args = append(args, q.Availability)
	}
	if q.Issue != "" {
		column := map[string]string{"title": "title", "description": "description", "cover": "cover", "language": "language"}[q.Issue]
		if column == "" {
			return r, fmt.Errorf("invalid issue")
		}
		where += ` AND (TRIM(COALESCE(` + column + `,''))='' OR LOWER(TRIM(COALESCE(` + column + `,'')))='unknown')`
	}
	// The public site lists titles whose every declared episode has either a
	// playable source or provider-reported entitlement coverage. Anything else
	// is withheld from the list, search, facets and totals. Connectors running the "ingested" scope opt in; the
	// metadata-only "provider-catalog" scope used by catalogue sync has no
	// availability data at all, so the rule cannot apply to it.
	if q.CompleteOnly {
		where += ` AND chapter_count>0 AND available+entitlement>=chapter_count`
	}
	if len(q.Exclude) > 100 {
		return r, fmt.Errorf("too many excluded ids")
	}
	if len(q.Exclude) > 0 {
		where += ` AND series_id NOT IN (` + strings.TrimRight(strings.Repeat("?,", len(q.Exclude)), ",") + `)`
		for _, id := range q.Exclude {
			args = append(args, id)
		}
	}
	// viewRank turns the provider's display string ("6.3M", "220.2K", "88817094")
	// into a number so "Most viewed" sorts across providers and suffixes.
	viewRank := `(CASE
		WHEN UPPER(COALESCE(view_count,'')) LIKE '%B' THEN ` + dial.real(`REPLACE(UPPER(view_count),'B','')`) + `*1000000000
		WHEN UPPER(COALESCE(view_count,'')) LIKE '%M' THEN ` + dial.real(`REPLACE(UPPER(view_count),'M','')`) + `*1000000
		WHEN UPPER(COALESCE(view_count,'')) LIKE '%K' THEN ` + dial.real(`REPLACE(UPPER(view_count),'K','')`) + `*1000
		ELSE ` + dial.real(`COALESCE(view_count,'')`) + `
	END)`
	order := map[string]string{"updated_desc": "updated_at DESC", "released_desc": "release_date DESC, updated_at DESC", "views_desc": viewRank + " DESC NULLS LAST, updated_at DESC", "title_asc": "LOWER(title) ASC", "title_desc": "LOWER(title) DESC", "episodes_desc": "chapter_count DESC", "coverage_desc": "available DESC"}[q.Sort]
	if order == "" {
		return r, fmt.Errorf("invalid sort")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	if dial.postgres {
		// These transactions return one bounded page plus small catalogue
		// aggregates. On production ReelShort searches, LLVM compilation took
		// longer than executing the query, so keep JIT off for this transaction
		// only instead of changing the server-wide PostgreSQL setting.
		if _, err = tx.ExecContext(ctx, `SET LOCAL jit = off`); err != nil {
			return r, err
		}
	}
	if err = tx.QueryRowContext(ctx, cte+`SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN chapter_count>0 AND available+entitlement>=chapter_count THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN chapter_count>0 AND available<chapter_count AND available+entitlement>=chapter_count THEN 1 ELSE 0 END),0),
		COALESCE(SUM(premium_episodes),0),
		COALESCE(SUM(CASE WHEN premium_episodes>0 THEN 1 ELSE 0 END),0)
		FROM catalog`, bindings...).Scan(&r.IndexedTotal, &r.EntitlementPlayableTotal, &r.EntitlementRequiredTotal, &r.PremiumEpisodeTotal, &r.PremiumTitleTotal); err != nil {
		return r, err
	}
	if err = tx.QueryRowContext(ctx, cte+`SELECT COUNT(*) FROM catalog`+where, args...).Scan(&r.Total); err != nil {
		return r, err
	}
	facetKey := provider + "\x1f" + source + "\x1f" + bindingsKey(bindings) + fmt.Sprint(q.CompleteOnly)
	if facets, ok := cachedFacets(facetKey); ok {
		r.Facets = facets
	} else {
		// Facets follow the same visibility scope as the list: public clients
		// should not be offered filters whose only matching titles are incomplete.
		for _, f := range []struct {
			expr   string
			values *[]string
			counts *[]FacetCount
		}{{"COALESCE(NULLIF(LOWER(SUBSTR(language_code,1," + dial.instr(`language_code||'-'`, `'-'`) + "-1)),''),language)", &r.Facets.Languages, &r.Facets.LanguageCounts}, {"edition", &r.Facets.Editions, &r.Facets.EditionCounts}} {
			filter := ` WHERE ` + f.expr + `<>''`
			if q.CompleteOnly {
				filter = ` WHERE chapter_count>0 AND available+entitlement>=chapter_count AND ` + f.expr + `<>''`
			}
			rows, e := tx.QueryContext(ctx, cte+`SELECT DISTINCT `+f.expr+` AS value FROM catalog`+filter+` ORDER BY value`, bindings...)
			if e != nil {
				return r, e
			}
			for rows.Next() {
				var v string
				if e = rows.Scan(&v); e != nil {
					rows.Close()
					return r, e
				}
				*f.values = append(*f.values, v)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return r, e
			}
			countQuery := cte + `SELECT MIN(` + f.expr + `),COUNT(*) FROM catalog` + filter + ` GROUP BY LOWER(` + f.expr + `) ORDER BY 1`
			countRows, e := tx.QueryContext(ctx, countQuery, bindings...)
			if e != nil {
				return r, e
			}
			for countRows.Next() {
				var item FacetCount
				if e = countRows.Scan(&item.Name, &item.Count); e != nil {
					countRows.Close()
					return r, e
				}
				if item.Count > 0 {
					*f.counts = append(*f.counts, item)
				}
			}
			e = countRows.Err()
			countRows.Close()
			if e != nil {
				return r, e
			}
		}
		// Tag facets come from the canonical English list, ranked by how many
		// indexed titles carry them. Only DramaBox reports tags today.
		tagFilter := ` WHERE tags_en<>''`
		if q.CompleteOnly {
			tagFilter = ` WHERE chapter_count>0 AND available+entitlement>=chapter_count AND tags_en<>''`
		}
		tagRows, e := tx.QueryContext(ctx, cte+`SELECT tags_en FROM catalog`+tagFilter, bindings...)
		if e != nil {
			return r, e
		}
		counts := map[string]int{}
		for tagRows.Next() {
			var raw string
			if e = tagRows.Scan(&raw); e != nil {
				tagRows.Close()
				return r, e
			}
			for _, tag := range splitTags(raw) {
				counts[tag]++
			}
		}
		e = tagRows.Err()
		tagRows.Close()
		if e != nil {
			return r, e
		}
		for name, n := range counts {
			r.Facets.Tags = append(r.Facets.Tags, TagFacet{Name: name, Count: n})
		}
		sort.Slice(r.Facets.Tags, func(i, j int) bool {
			if r.Facets.Tags[i].Count != r.Facets.Tags[j].Count {
				return r.Facets.Tags[i].Count > r.Facets.Tags[j].Count
			}
			return r.Facets.Tags[i].Name < r.Facets.Tags[j].Name
		})
		if len(r.Facets.Tags) > 60 {
			r.Facets.Tags = r.Facets.Tags[:60]
		}
		storeFacets(facetKey, r.Facets)
	}
	pageArgs := append(append([]any{}, args...), q.Limit, (q.Page-1)*q.Limit)
	rows, err := tx.QueryContext(ctx, cte+`SELECT series_id,title,cover,description,language,language_code,edition,canonical_url,chapter_count,available,entitlement,premium_episodes,playback,COALESCE(view_count,''),COALESCE(release_date,''),updated_at,COALESCE(tags_en,'') FROM catalog`+where+` ORDER BY `+order+`,series_id `+dial.collate+` ASC LIMIT ? OFFSET ?`, pageArgs...)
	if err != nil {
		return r, err
	}
	for rows.Next() {
		var e Entry
		var tags string
		if err = rows.Scan(&e.SeriesID, &e.Title, &e.Cover, &e.Description, &e.Language, &e.LanguageCode, &e.Edition, &e.CanonicalURL, &e.ChapterCount, &e.PlayableCount, &e.EntitlementCount, &e.PremiumEpisodeCount, &e.Playback, &e.ViewCount, &e.ReleaseDate, &e.UpdatedAt, &tags); err != nil {
			rows.Close()
			return r, err
		}
		e.Provider = provider
		e.ID = provider + ":" + e.SeriesID
		if provider == "dramabox" {
			e.BookID = e.SeriesID
		}
		e.Tags = splitTags(tags)
		r.Dramas = append(r.Dramas, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return r, err
	}
	if err = tx.Commit(); err != nil {
		return r, err
	}
	if locales != nil && len(r.Dramas) > 0 {
		// Run this after the transaction commits. The SQLite catalogue has a
		// single connection, so querying from inside the open transaction would
		// wait for the connection it is already holding.
		//
		// A locale index failure must not take the catalogue down: the pages
		// still render, they just omit the language links for that request.
		ids := make([]string, 0, len(r.Dramas))
		for _, e := range r.Dramas {
			ids = append(ids, e.SeriesID)
		}
		if index, ierr := locales(ctx, ids); ierr == nil {
			for i := range r.Dramas {
				r.Dramas[i].Locales = index[r.Dramas[i].SeriesID]
			}
		}
	}
	r.Count = len(r.Dramas)
	r.HasMore = (q.Page-1)*q.Limit+r.Count < r.Total
	return r, nil
}

// Complete reports whether a resolved entry may be listed publicly: the
// provider declared at least one episode and every one of them has a source.
//
// The list query enforces this in SQL (playback='full'); the detail routes call
// this helper so a hidden title's page is not a second, softer answer.
func Complete(chapterCount, playableCount int, playback string) bool {
	return playback == "full" && chapterCount > 0 && playableCount >= chapterCount
}

// ErrNotComplete means the title exists upstream but is withheld from the
// public catalogue because not every episode is playable.
var ErrNotComplete = fmt.Errorf("series is not complete")

// splitTags unpacks the catalogue's comma-separated tag column into distinct
// non-empty labels, preserving provider order.
func splitTags(raw string) []string {
	if raw == "" {
		return nil
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, 8)
	for _, part := range strings.Split(raw, ",") {
		tag := strings.TrimSpace(part)
		if tag == "" {
			continue
		}
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out
}

type Lister func(context.Context, Query) (Result, error)

func Serve(w http.ResponseWriter, r *http.Request, list Lister) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	q, err := Parse(r.URL.Query())
	if err != nil {
		w.WriteHeader(400)
		json.NewEncoder(w).Encode(map[string]any{"error": err.Error(), "status": 400})
		return
	}
	// Metadata counts scan the whole projection and run alongside discovery
	// writes. Five seconds was enough when the catalogue was small, but a
	// hosted admin that fans out nine counts per provider intermittently lost
	// the race and reported the database as unavailable. Keep a bound, just a
	// realistic one.
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	result, err := list(ctx, q)
	if err != nil {
		// A bare 503 with no diagnostic made a pool-exhaustion race look like a
		// broken database. Keep the client response generic, but record why.
		slog.Warn("catalog list failed", "err", err, "provider", result.Provider)
		w.WriteHeader(503)
		json.NewEncoder(w).Encode(map[string]any{"error": "catalog unavailable", "status": 503})
		return
	}
	json.NewEncoder(w).Encode(result)
}

// dialect captures the few expression differences between the SQLite
// catalogues kept on the owner's machine and the PostgreSQL production
// projection.
type dialect struct {
	postgres bool
	ilike    string
	collate  string
}

// dialectOf inspects the driver behind the handle. pgstore's wrapper reports
// the underlying pgx driver, so this stays a plain type assertion.
func dialectOf(db *sql.DB) dialect {
	if _, ok := db.Driver().(*stdlib.Driver); ok {
		return dialect{postgres: true, ilike: "ILIKE", collate: `COLLATE "C"`}
	}
	return dialect{ilike: "LIKE", collate: "COLLATE BINARY"}
}

// greatest renders a scalar maximum. SQLite spells it MAX with several
// arguments; PostgreSQL reserves MAX for the aggregate.
func (d dialect) greatest(expr ...string) string {
	if d.postgres {
		return "GREATEST(" + strings.Join(expr, ",") + ")"
	}
	return "MAX(" + strings.Join(expr, ",") + ")"
}

func (d dialect) least(expr ...string) string {
	if d.postgres {
		return "LEAST(" + strings.Join(expr, ",") + ")"
	}
	return "MIN(" + strings.Join(expr, ",") + ")"
}

// instr returns the 1-based position of needle in haystack, 0 when absent.
func (d dialect) instr(haystack, needle string) string {
	if d.postgres {
		return "strpos(" + haystack + "," + needle + ")"
	}
	return "INSTR(" + haystack + "," + needle + ")"
}

// real casts a provider display string to a number.
//
// PostgreSQL aborts the whole statement on malformed input (including the
// empty string), where SQLite quietly yields 0.0. The Postgres form therefore
// guards the cast with a decimal check so one odd view count cannot break a
// catalogue page.
func (d dialect) real(expr string) string {
	cleaned := `NULLIF(TRIM(REPLACE(` + expr + `,',','')),'')`
	if !d.postgres {
		return `CAST(` + cleaned + ` AS REAL)`
	}
	return `CASE WHEN ` + cleaned + ` ~ '^[0-9]+(\.[0-9]+)?$' THEN CAST(` + cleaned + ` AS REAL) ELSE 0 END`
}
