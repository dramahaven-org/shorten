package catalogapi

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	"shared/pgstore"
)

// dramaboxSource mirrors the projection declared in dramabox/internal/db/browse.go.
const dramaboxSource = `SELECT book_id AS series_id,title,cover,introduction AS description,
 language,language_code,edition,canonical_url,chapter_count AS declared_count,episode_count AS indexed_count,
	 playable_count AS available_count,0 AS entitlement_count,
	 (SELECT COUNT(*) FROM episode ep WHERE ep.book_id=drama.book_id AND ep.charged=1) AS premium_episode_count,
 COALESCE(play_count,'') AS view_count,
 CASE WHEN shelf_time IN ('','<nil>') THEN '' ELSE shelf_time END AS release_date,
 updated_at,tags,tags_en FROM drama`

// TestPostgresList exercises the PostgreSQL projection through the same code
// path production uses: pgstore's placeholder rebinding plus the dialect
// expressions. It is skipped unless TEST_DATABASE_URL points at a populated
// catalogue, so `go test ./...` still runs offline.
func TestPostgresList(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := pgstore.Open(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer db.Close()
	ctx := context.Background()

	base := Query{Page: 1, Limit: 5, Sort: "updated_desc"}
	page, err := List(ctx, db, "dramabox", dramaboxSource, base)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if page.Total == 0 || len(page.Dramas) == 0 {
		t.Fatalf("expected a populated catalogue, got total=%d rows=%d", page.Total, len(page.Dramas))
	}
	if page.IndexedTotal < page.Total {
		t.Errorf("indexed total %d below filtered total %d", page.IndexedTotal, page.Total)
	}
	for _, e := range page.Dramas {
		if e.SeriesID == "" || e.Title == "" {
			t.Errorf("empty identity in %+v", e)
		}
		if e.Provider != "dramabox" {
			t.Errorf("provider = %q", e.Provider)
		}
	}
	if len(page.Facets.Languages) == 0 {
		t.Error("language facet is empty")
	}

	excluded := page.Dramas[0].SeriesID
	filtered, err := List(ctx, db, "dramabox", dramaboxSource, Query{Page: 1, Limit: 5, Sort: "updated_desc", Exclude: []string{excluded}})
	if err != nil {
		t.Fatalf("exclude filter: %v", err)
	}
	if filtered.Total != page.Total-1 {
		t.Fatalf("exclude total: got %d want %d", filtered.Total, page.Total-1)
	}
	for _, row := range filtered.Dramas {
		if row.SeriesID == excluded {
			t.Fatal("excluded series returned")
		}
	}
	missing, err := List(ctx, db, "dramabox", dramaboxSource, Query{Page: 1, Limit: 5, Sort: "updated_desc", Issue: "cover"})
	if err != nil {
		t.Fatalf("missing cover filter: %v", err)
	}
	for _, row := range missing.Dramas {
		if strings.TrimSpace(row.Cover) != "" && !strings.EqualFold(strings.TrimSpace(row.Cover), "unknown") {
			t.Fatal("nonmissing cover returned")
		}
	}

	// Search must stay case-insensitive on PostgreSQL (ILIKE, not LIKE).
	first := page.Dramas[0].Title
	probe := strings.ToUpper(first[:min(len(first), 6)])
	found, err := List(ctx, db, "dramabox", dramaboxSource, Query{Page: 1, Limit: 5, Sort: "updated_desc", Search: probe})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if found.Total == 0 {
		t.Errorf("case-insensitive search for %q returned nothing", probe)
	}

	// Whole-tag matching uses strpos on PostgreSQL, INSTR on SQLite.
	if len(page.Dramas[0].Tags) > 0 {
		tag := page.Dramas[0].Tags[0]
		tagged, err := List(ctx, db, "dramabox", dramaboxSource, Query{Page: 1, Limit: 5, Sort: "updated_desc", Tag: tag})
		if err != nil {
			t.Fatalf("tag filter %q: %v", tag, err)
		}
		if tagged.Total == 0 {
			t.Errorf("tag filter %q returned nothing", tag)
		}
	}

	// The display-string cast must not raise on odd view counts.
	if _, err := List(ctx, db, "dramabox", dramaboxSource, Query{Page: 1, Limit: 5, Sort: "views_desc"}); err != nil {
		t.Fatalf("views sort: %v", err)
	}

	full, err := List(ctx, db, "dramabox", dramaboxSource, Query{Page: 1, Limit: 5, Sort: "updated_desc", Availability: "full"})
	if err != nil {
		t.Fatalf("availability filter: %v", err)
	}
	for _, e := range full.Dramas {
		if e.Playback != "full" {
			t.Errorf("availability=full returned playback=%q", e.Playback)
		}
	}

	deep := Query{Page: 3, Limit: 2, Sort: "title_asc"}
	p3, err := List(ctx, db, "dramabox", dramaboxSource, deep)
	if err != nil {
		t.Fatalf("deep page: %v", err)
	}
	if len(p3.Dramas) > 2 {
		t.Errorf("limit ignored: %d rows", len(p3.Dramas))
	}
	if !p3.HasMore && p3.Total > 6 {
		t.Errorf("hasMore false with total=%d page=%d", p3.Total, p3.Page)
	}
	_ = sql.ErrNoRows
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
