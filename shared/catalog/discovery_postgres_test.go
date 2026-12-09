package catalog

import (
	"context"
	"os"
	"testing"
)

// Run only against a disposable PostgreSQL test database; this writes synthetic rows.
func TestDiscoveryPostgresBranch(t *testing.T) {
	dsn := os.Getenv("TEST_DRAMAWAVE_BRANCH_URL")
	if dsn == "" {
		t.Skip("disposable branch not configured")
	}
	d, err := Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()
	s := Series{SeriesID: "codex_atomic_test_series", Provider: "dramawave", Title: "test", EpisodeCount: 1}
	e := Episode{EpisodeID: "codex_atomic_test_episode", SeriesID: s.SeriesID, Provider: s.Provider, Ordinal: 1}
	if err := d.SaveDiscovery(ctx, s, []Episode{e}, map[string]MediaURL{e.EpisodeID: {Quality: 720, URL: "https://example.test/video"}}); err != nil {
		t.Fatal(err)
	}
	eps, err := d.Episodes(ctx, s.SeriesID)
	if err != nil || len(eps) != 1 {
		t.Fatalf("episodes=%d err=%v", len(eps), err)
	}
	bad := Series{SeriesID: "codex_atomic_test_conflict", Provider: "dramawave"}
	e.SeriesID = bad.SeriesID
	if err := d.SaveDiscovery(ctx, bad, []Episode{e}, nil); err == nil {
		t.Fatal("expected identity conflict")
	}
	row, err := d.GetSeries(ctx, bad.SeriesID)
	if err != nil || row != nil {
		t.Fatalf("conflict persisted: %v %v", row, err)
	}
}
