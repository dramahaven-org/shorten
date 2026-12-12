package catalogapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

const fixtureSource = `SELECT id AS series_id,title,'' AS cover,description,language,language_code,edition,'' AS canonical_url,declared_count,indexed_count,available_count,entitlement_count,premium_episode_count,'' AS view_count,'' AS release_date,updated_at,'' AS tags,'' AS tags_en FROM fixture`

func fixture(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	_, err = db.Exec(`CREATE TABLE fixture (id TEXT,title TEXT,description TEXT,language TEXT,language_code TEXT,edition TEXT,declared_count INT,indexed_count INT,available_count INT,entitlement_count INT DEFAULT 0,premium_episode_count INT DEFAULT 0,updated_at TEXT,tags TEXT,tags_en TEXT);
 INSERT INTO fixture (id,title,description,language,language_code,edition,declared_count,indexed_count,available_count,updated_at) VALUES
 ('001','Same title','100% real','English','en','Dubbed',30,8,8,'2026-01-03'),
 ('002','Same title','Other','English','en-US','Original',2,2,8,'2026-01-02'),
 ('003','Under_score','Other','Spanish','es','Original',10,2,0,'2026-01-01'),
 ('004','No episodes','Other','Spanish','es','Original',40,0,0,'2026-01-01');`)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestQueries(t *testing.T) {
	db := fixture(t)
	cases := []struct {
		raw   string
		total int
		ids   string
	}{
		{"sort=title_asc&limit=1&page=2", 4, "001"},
		{"q=001", 1, "001"}, {"q=%25", 1, "001"}, {"q=_", 1, "003"},
		{"q=%27+OR+1%3D1+--", 0, ""},
		{"language=EN&edition=dubbed", 1, "001"},
		{"language=en", 2, "001,002"},
		{"availability=full", 1, "002"}, {"availability=partial", 1, "001"},
		{"availability=locked", 1, "003"}, {"availability=unknown", 1, "004"},
		{"sort=episodes_desc&limit=2", 4, "004,001"},
		{"sort=coverage_desc&limit=2", 4, "001,002"},
		{"issue=cover&exclude=001&exclude=002", 2, "003,004"},
		{"issue=description", 0, ""},
		{"exclude=001&exclude=001&limit=1", 3, "002"},
		{"page=9&limit=1", 4, ""},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			v, _ := url.ParseQuery(tc.raw)
			// These cases exercise filter mechanics across every stored row, so
			// they opt into the diagnostic scope. The public default is covered
			// separately by TestPublicScopeListsOnlyCompleteTitles.
			v.Set("scope", "all")
			q, e := Parse(v)
			if e != nil {
				t.Fatal(e)
			}
			r, e := List(context.Background(), db, "dramabox", fixtureSource, q)
			if e != nil {
				t.Fatal(e)
			}
			ids := []string{}
			for _, row := range r.Dramas {
				ids = append(ids, row.SeriesID)
				if row.ID != "dramabox:"+row.SeriesID || row.BookID != row.SeriesID {
					t.Fatal(row)
				}
			}
			if r.Total != tc.total || strings.Join(ids, ",") != tc.ids || r.IndexedTotal != 4 || len(r.Facets.Languages) != 2 {
				t.Fatalf("unexpected result %+v", r)
			}
			if r.Count != len(r.Dramas) || r.HasMore != ((q.Page-1)*q.Limit+r.Count < r.Total) {
				t.Fatal("pagination contract")
			}
		})
	}
	q, _ := Parse(url.Values{"q": {"002"}})
	r, e := List(context.Background(), db, "reelshort", fixtureSource, q)
	if e != nil || r.Dramas[0].PlayableCount != 2 || r.Dramas[0].BookID != "" {
		t.Fatalf("clamp/alias: %+v %v", r, e)
	}
}

func TestFacetCountsUsePublicScopeAndFoldCase(t *testing.T) {
	db := fixture(t)
	if _, err := db.Exec(`UPDATE fixture SET edition='DUBBED',available_count=30 WHERE id='001';
		INSERT INTO fixture (id,title,description,language,language_code,edition,declared_count,indexed_count,available_count,updated_at) VALUES ('005','Duplicate facet','Other','English','en','dubbed',1,1,1,'2026-01-04')`); err != nil {
		t.Fatal(err)
	}
	q, err := Parse(url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := List(context.Background(), db, "dramabox", fixtureSource, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Facets.Languages) != 1 || r.Facets.Languages[0] != "en" || len(r.Facets.LanguageCounts) != 1 || r.Facets.LanguageCounts[0] != (FacetCount{Name: "en", Count: 3}) {
		t.Fatalf("language facets should count only complete public titles: %+v", r.Facets)
	}
	if len(r.Facets.EditionCounts) != 2 {
		t.Fatalf("edition counts should fold case and omit incomplete titles: %+v", r.Facets.EditionCounts)
	}
	got := map[string]int{}
	for _, item := range r.Facets.EditionCounts {
		got[strings.ToLower(item.Name)] = item.Count
	}
	if got["dubbed"] != 2 || got["original"] != 1 {
		t.Fatalf("edition counts: %+v", r.Facets.EditionCounts)
	}
	all, _ := Parse(url.Values{"scope": {"all"}})
	allResult, err := List(context.Background(), db, "dramabox", fixtureSource, all)
	if err != nil {
		t.Fatal(err)
	}
	allCounts := map[string]int{}
	for _, item := range allResult.Facets.EditionCounts {
		allCounts[strings.ToLower(item.Name)] = item.Count
	}
	if allCounts["original"] != 3 || allCounts["dubbed"] != 2 {
		t.Fatalf("diagnostic scope counts: %+v", allResult.Facets.EditionCounts)
	}
}

func TestEmptyFacetCountsAreEmitted(t *testing.T) {
	db := fixture(t)
	if _, err := db.Exec(`DELETE FROM fixture`); err != nil {
		t.Fatal(err)
	}
	q, err := Parse(url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := List(context.Background(), db, "dramabox", fixtureSource, q)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(r.Facets)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err = json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"languageCounts", "editionCounts"} {
		if string(got[key]) != "[]" {
			t.Fatalf("%s should be an explicit empty array, got %s", key, got[key])
		}
	}
}

func TestEntitlementPlayableTotalRequiresEveryDeclaredEpisode(t *testing.T) {
	db := fixture(t)
	if _, err := db.Exec(`UPDATE fixture SET entitlement_count=22,premium_episode_count=26 WHERE id='001'`); err != nil {
		t.Fatal(err)
	}
	r, err := List(context.Background(), db, "dramabox", fixtureSource, Query{Page: 1, Limit: 10, Sort: "updated_desc"})
	if err != nil {
		t.Fatal(err)
	}
	if r.EntitlementPlayableTotal != 2 {
		t.Fatalf("entitlementPlayableTotal=%d, want 2 (one already-full title and one entitled title)", r.EntitlementPlayableTotal)
	}
	if r.EntitlementRequiredTotal != 1 {
		t.Fatalf("entitlementRequiredTotal=%d, want 1 title that needs provider entitlement", r.EntitlementRequiredTotal)
	}
	if r.PremiumEpisodeTotal != 26 || r.PremiumTitleTotal != 1 {
		t.Fatalf("premium totals episodes=%d titles=%d, want 26 and 1", r.PremiumEpisodeTotal, r.PremiumTitleTotal)
	}
	var entitled Entry
	for _, entry := range r.Dramas {
		if entry.SeriesID == "001" {
			entitled = entry
		}
	}
	if entitled.SeriesID != "001" || entitled.EntitlementCount != 22 || entitled.PremiumEpisodeCount != 26 {
		t.Fatalf("entry entitlement count missing: %+v", r.Dramas)
	}
	if _, err := db.Exec(`UPDATE fixture SET entitlement_count=21 WHERE id='001'`); err != nil {
		t.Fatal(err)
	}
	r, err = List(context.Background(), db, "dramabox", fixtureSource, Query{Page: 1, Limit: 10, Sort: "updated_desc"})
	if err != nil {
		t.Fatal(err)
	}
	if r.EntitlementPlayableTotal != 1 {
		t.Fatalf("incomplete entitlement coverage counted as playable: %d", r.EntitlementPlayableTotal)
	}
	if r.EntitlementRequiredTotal != 0 {
		t.Fatalf("incomplete entitlement coverage counted as premium-complete: %d", r.EntitlementRequiredTotal)
	}
}

// The serving cache must be invisible to semantics: a repeated query answers
// from memory, callers cannot poison the cached copy by mutating their result,
// and the zero default keeps reads live for sync and ingest paths.
func TestServingCacheServesRepeatsWithoutRescanning(t *testing.T) {
	db := fixture(t)
	ctx := context.Background()
	v, _ := url.ParseQuery("scope=all&sort=title_asc&limit=2")
	q, err := Parse(v)
	if err != nil {
		t.Fatal(err)
	}
	ServingCacheTTL = time.Minute
	t.Cleanup(func() {
		ServingCacheTTL = 0
		servingMu.Lock()
		servingCache = map[string]servingEntry{}
		servingInflight = map[string]*servingFlight{}
		servingMu.Unlock()
	})
	first, err := List(ctx, db, "dramabox", fixtureSource, q)
	if err != nil {
		t.Fatal(err)
	}
	if first.Total != 4 || len(first.Dramas) != 2 || len(first.Facets.Languages) != 2 {
		t.Fatalf("uncached query: %+v", first)
	}
	// Remove every row: a live query would answer with an empty catalogue.
	if _, err := db.Exec(`DELETE FROM fixture`); err != nil {
		t.Fatal(err)
	}
	cached, err := List(ctx, db, "dramabox", fixtureSource, q)
	if err != nil {
		t.Fatal(err)
	}
	if cached.Total != 4 || len(cached.Dramas) != 2 || len(cached.Facets.Languages) != 2 {
		t.Fatalf("cached query changed shape: %+v", cached)
	}
	if cached.Dramas[0].Title != first.Dramas[0].Title {
		t.Fatalf("cached page order changed: %q vs %q", cached.Dramas[0].Title, first.Dramas[0].Title)
	}
	// A caller mutating its own copy must not leak into the next hit.
	cached.Dramas[0].Title = "mutated"
	cached.Facets.Languages[0] = "mutated"
	again, err := List(ctx, db, "dramabox", fixtureSource, q)
	if err != nil {
		t.Fatal(err)
	}
	if again.Dramas[0].Title == "mutated" || again.Facets.Languages[0] == "mutated" {
		t.Fatal("caller mutation poisoned the cached result")
	}
	// Distinct queries keep their own entries: a different page must not be
	// answered from the first page's cache entry.
	other, _ := url.ParseQuery("scope=all&sort=title_asc&limit=2&page=2")
	otherQuery, err := Parse(other)
	if err != nil {
		t.Fatal(err)
	}
	page2, err := List(ctx, db, "dramabox", fixtureSource, otherQuery)
	if err != nil {
		t.Fatal(err)
	}
	// The table is empty now, so a wrong key reuse would have served page 1.
	if len(page2.Dramas) != 0 {
		t.Fatalf("distinct query served from the wrong cache entry: %+v", page2)
	}
	// Disabling the cache restores live reads.
	ServingCacheTTL = 0
	live, err := List(ctx, db, "dramabox", fixtureSource, q)
	if err != nil {
		t.Fatal(err)
	}
	if live.Total != 0 || len(live.Dramas) != 0 {
		t.Fatalf("cache off did not restore live reads: %+v", live)
	}
}

func TestServingFacetCacheIsSharedAcrossSearchesAndCopied(t *testing.T) {
	db := fixture(t)
	ServingCacheTTL = time.Minute
	facetMu.Lock()
	facetCache = map[string]facetEntry{}
	facetMu.Unlock()
	servingMu.Lock()
	servingCache = map[string]servingEntry{}
	servingInflight = map[string]*servingFlight{}
	servingMu.Unlock()
	t.Cleanup(func() {
		ServingCacheTTL = 0
		facetMu.Lock()
		facetCache = map[string]facetEntry{}
		facetMu.Unlock()
		servingMu.Lock()
		servingCache = map[string]servingEntry{}
		servingInflight = map[string]*servingFlight{}
		servingMu.Unlock()
	})
	base, _ := url.ParseQuery("scope=all&sort=title_asc&limit=2")
	firstQuery, err := Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	first, err := List(context.Background(), db, "dramabox", fixtureSource, firstQuery)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Facets.Languages) != 2 {
		t.Fatalf("initial facets: %+v", first.Facets)
	}
	first.Facets.Languages[0] = "caller mutation"
	filtered, _ := url.ParseQuery("scope=all&q=not-a-title&sort=title_asc&limit=2")
	filteredQuery, err := Parse(filtered)
	if err != nil {
		t.Fatal(err)
	}
	second, err := List(context.Background(), db, "dramabox", fixtureSource, filteredQuery)
	if err != nil {
		t.Fatal(err)
	}
	if second.Total != 0 || len(second.Facets.Languages) != 2 || second.Facets.Languages[0] == "caller mutation" {
		t.Fatalf("search did not reuse a safe copy of global facets: %+v", second)
	}
}

// A cancelled context is the caller's choice, not the database's health: the
// next caller must re-run the query instead of inheriting a 503 window.
func TestServingCacheSkipsCancelledQueries(t *testing.T) {
	db := fixture(t)
	v, _ := url.ParseQuery("scope=all&sort=title_asc&limit=2")
	q, err := Parse(v)
	if err != nil {
		t.Fatal(err)
	}
	ServingCacheTTL = time.Minute
	t.Cleanup(func() {
		ServingCacheTTL = 0
		servingMu.Lock()
		servingCache = map[string]servingEntry{}
		servingInflight = map[string]*servingFlight{}
		servingMu.Unlock()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := List(ctx, db, "dramabox", fixtureSource, q); err == nil {
		t.Fatal("pre-cancelled context unexpectedly succeeded")
	}
	// The aborted query must not leave a negative entry behind.
	fresh, err := List(context.Background(), db, "dramabox", fixtureSource, q)
	if err != nil {
		t.Fatalf("next caller inherited the abort: %v", err)
	}
	if fresh.Total != 4 || len(fresh.Dramas) != 2 {
		t.Fatalf("next caller got a wrong result: %+v", fresh)
	}
}

// An expired entry keeps answering while a detached refresh runs: the caller
// gets the previous answer immediately, and the next caller sees the
// refreshed one.
func TestServingCacheServesStaleWhileRevalidating(t *testing.T) {
	db := fixture(t)
	v, _ := url.ParseQuery("scope=all&sort=title_asc&limit=2")
	q, err := Parse(v)
	if err != nil {
		t.Fatal(err)
	}
	// The stale window is [ttl, 2*ttl). A 250 ms ttl left ~250 ms of slack for
	// the second call, which the deploy runner lost under load (it answered the
	// refreshed 5 titles instead of the stale 4). A one-second ttl keeps the
	// boundary but gives the same assertion a second of margin.
	ServingCacheTTL = time.Second
	t.Cleanup(func() {
		ServingCacheTTL = 0
		servingMu.Lock()
		servingCache = map[string]servingEntry{}
		servingInflight = map[string]*servingFlight{}
		servingMu.Unlock()
	})
	if _, err := List(context.Background(), db, "dramabox", fixtureSource, q); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture (id,title,description,language,language_code,edition,declared_count,indexed_count,available_count,updated_at) VALUES ('005','Newest row','Other','English','en','Original',2,2,2,'2026-01-05')`); err != nil {
		t.Fatal(err)
	}
	// Past the fresh window, still inside the stale bound.
	time.Sleep(1100 * time.Millisecond)
	stale, err := List(context.Background(), db, "dramabox", fixtureSource, q)
	if err != nil {
		t.Fatal(err)
	}
	if stale.Total != 4 {
		t.Fatalf("expected the stale copy to answer (4 titles), got %d", stale.Total)
	}
	// The detached refresh eventually lands the new row.
	deadline := time.Now().Add(3 * time.Second)
	for {
		fresh, err := List(context.Background(), db, "dramabox", fixtureSource, q)
		if err != nil {
			t.Fatal(err)
		}
		if fresh.Total == 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background refresh never landed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHTTPValidationAndErrors(t *testing.T) {
	for _, raw := range []string{"page=0", "page=1000001", "limit=501", "limit=no", "sort=DROP", "availability=anything", "issue=title%20OR%201%3D1", "exclude=x%27", "q=" + strings.Repeat("a", 201)} {
		w := httptest.NewRecorder()
		Serve(w, httptest.NewRequest("GET", "/v1/dramas?"+raw, nil), func(context.Context, Query) (Result, error) {
			t.Fatal("invalid query reached DB")
			return Result{}, nil
		})
		if w.Code != 400 {
			t.Fatalf("%s: %d", raw, w.Code)
		}
	}
	w := httptest.NewRecorder()
	Serve(w, httptest.NewRequest("GET", "/v1/dramas", nil), func(context.Context, Query) (Result, error) {
		return Result{}, errors.New("secret internal database path")
	})
	if w.Code != 503 || strings.Contains(w.Body.String(), "secret") || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal(w)
	}
}

func TestExcludedIDLimit(t *testing.T) {
	values := url.Values{}
	for i := 0; i < 101; i++ {
		values.Add("exclude", "item")
	}
	if _, err := Parse(values); err == nil {
		t.Fatal("unbounded exclusions accepted")
	}
}

func TestParseDefaultsToCompleteTitlesOnly(t *testing.T) {
	q, err := Parse(url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	if !q.CompleteOnly {
		t.Fatal("public catalogue must default to complete titles only")
	}
	// The old clients send scope=ingested; that must not widen the result set.
	if q, _ = Parse(url.Values{"scope": []string{"ingested"}}); !q.CompleteOnly {
		t.Fatal("scope=ingested must still mean complete only")
	}
	if q, _ = Parse(url.Values{"scope": []string{"all"}}); q.CompleteOnly {
		t.Fatal("scope=all must allow the diagnostic full set")
	}
}

func TestCompleteRequiresEveryEpisodePlayable(t *testing.T) {
	for _, tc := range []struct {
		declared, playable int
		playback           string
		want               bool
	}{
		{64, 64, "full", true},
		{64, 63, "partial", false},
		{1, 0, "unknown", false},
		{0, 0, "full", false},
		{9, 9, "locked", false},
	} {
		if got := Complete(tc.declared, tc.playable, tc.playback); got != tc.want {
			t.Errorf("Complete(%d,%d,%q)=%t want %t", tc.declared, tc.playable, tc.playback, got, tc.want)
		}
	}
}

func TestPublicScopeListsSourceOrEntitlementCompleteTitles(t *testing.T) {
	db := fixture(t)
	// Title 001 has all remaining episodes covered by provider entitlement.
	if _, err := db.Exec(`UPDATE fixture SET entitlement_count=22 WHERE id='001'`); err != nil {
		t.Fatal(err)
	}
	// Default (public) scope includes source-full 002 and entitlement-full 001.
	q, err := Parse(url.Values{"limit": []string{"50"}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := List(context.Background(), db, "dramabox", fixtureSource, q)
	if err != nil {
		t.Fatal(err)
	}
	if r.Total != 2 || len(r.Dramas) != 2 || r.Dramas[0].SeriesID != "001" || r.Dramas[0].EntitlementCount != 22 || r.Dramas[1].SeriesID != "002" {
		t.Fatalf("public scope exposed %d titles: %+v", r.Total, r.Dramas)
	}
	// Paging must not leak a hidden title onto a later page either.
	for page := 1; page <= 4; page++ {
		pq, _ := Parse(url.Values{"page": []string{strconv.Itoa(page)}, "limit": []string{"1"}})
		pr, err := List(context.Background(), db, "dramabox", fixtureSource, pq)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range pr.Dramas {
			if d.SeriesID != "001" && d.SeriesID != "002" {
				t.Fatalf("page %d exposed %s", page, d.SeriesID)
			}
		}
	}
	// IndexedTotal intentionally still counts the whole stored library: it is the
	// "titles indexed" figure, not the number the public grid shows. The public
	// total must be the complete subset.
	all, _ := Parse(url.Values{"limit": []string{"50"}})
	if allR, err := List(context.Background(), db, "dramabox", fixtureSource, all); err != nil {
		t.Fatal(err)
	} else if allR.Total != 2 || allR.IndexedTotal != 4 {
		t.Fatalf("public total=%d indexed=%d", allR.Total, allR.IndexedTotal)
	}
}
