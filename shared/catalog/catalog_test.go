package catalog

import (
	"context"
	"path/filepath"
	"testing"
)

func openTemp(t *testing.T) (*DB, context.Context) {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "catalog.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d, context.Background()
}

func TestSeriesRoundTrip(t *testing.T) {
	d, ctx := openTemp(t)
	s := Series{
		SeriesID: "uEnKR5IcCR", Provider: "dramawave", Title: "T",
		Language: "English", EpisodeCount: 46,
	}
	if err := d.SaveSeries(ctx, s); err != nil {
		t.Fatalf("SaveSeries: %v", err)
	}
	got, err := d.GetSeries(ctx, "uEnKR5IcCR")
	if err != nil || got == nil {
		t.Fatalf("GetSeries: %v %v", got, err)
	}
	if got.Title != "T" || got.EpisodeCount != 46 || got.Provider != "dramawave" {
		t.Errorf("round trip mismatch: %+v", got)
	}
}

func TestGetSeriesMissing(t *testing.T) {
	d, ctx := openTemp(t)
	got, err := d.GetSeries(ctx, "nope")
	if err != nil || got != nil {
		t.Fatalf("expected (nil,nil), got %v %v", got, err)
	}
}

func TestEpisodesOrdered(t *testing.T) {
	d, ctx := openTemp(t)
	_ = d.SaveSeries(ctx, Series{SeriesID: "s1", Provider: "p"})
	for _, ord := range []int{3, 1, 2} {
		_ = d.SaveEpisode(ctx, Episode{
			EpisodeID: "e" + string(rune('0'+ord)), SeriesID: "s1",
			Provider: "p", Ordinal: ord, Capability: CapFull,
		})
	}
	eps, err := d.Episodes(ctx, "s1")
	if err != nil {
		t.Fatalf("Episodes: %v", err)
	}
	if len(eps) != 3 {
		t.Fatalf("len = %d, want 3", len(eps))
	}
	if eps[0].Ordinal != 1 || eps[2].Ordinal != 3 {
		t.Errorf("not ordered: %+v", eps)
	}
}

func TestCapabilityVocabulary(t *testing.T) {
	d, ctx := openTemp(t)
	_ = d.SaveSeries(ctx, Series{SeriesID: "s1", Provider: "p"})
	_ = d.SaveEpisode(ctx, Episode{EpisodeID: "e1", SeriesID: "s1", Provider: "p", Ordinal: 1})

	// Episodes default to partial until a probe says otherwise.
	got, _ := d.EpisodeByID(ctx, "e1")
	if got.Capability != CapPartial {
		t.Errorf("default capability = %q, want partial", got.Capability)
	}

	if err := d.SetCapability(ctx, "e1", CapFull, ""); err != nil {
		t.Fatalf("SetCapability: %v", err)
	}
	got, _ = d.EpisodeByID(ctx, "e1")
	if got.Capability != CapFull {
		t.Errorf("capability = %q, want full", got.Capability)
	}
}

// A paywalled episode is partial with a reason, which is what the frontend needs
// in order to explain itself instead of showing a broken player.
func TestPartialCarriesReason(t *testing.T) {
	d, ctx := openTemp(t)
	_ = d.SaveSeries(ctx, Series{SeriesID: "s1", Provider: "p"})
	_ = d.SaveEpisode(ctx, Episode{EpisodeID: "e1", SeriesID: "s1", Provider: "p", Ordinal: 1})
	_ = d.SetCapability(ctx, "e1", CapPartial, "beyond pay_index; provider withholds media")

	got, _ := d.EpisodeByID(ctx, "e1")
	if got.Capability != CapPartial {
		t.Errorf("capability = %q", got.Capability)
	}
	if got.Reason == "" {
		t.Error("partial capability must carry a reason")
	}
}

func TestMediaURLCacheOrdered(t *testing.T) {
	d, ctx := openTemp(t)
	_ = d.SaveSeries(ctx, Series{SeriesID: "s1", Provider: "p"})
	_ = d.SaveEpisode(ctx, Episode{EpisodeID: "e1", SeriesID: "s1", Provider: "p", Ordinal: 1})

	_ = d.SaveMediaURL(ctx, "e1", MediaURL{Quality: 720, URL: "https://cdn/720.m3u8", Codec: "H264"})
	_ = d.SaveMediaURL(ctx, "e1", MediaURL{Quality: 1080, URL: "https://cdn/1080.m3u8", Codec: "H264"})

	urls, err := d.MediaURLs(ctx, "e1")
	if err != nil {
		t.Fatalf("MediaURLs: %v", err)
	}
	if len(urls) != 2 || urls[0].Quality != 1080 {
		t.Errorf("expected highest first, got %+v", urls)
	}
}

func TestQualifyEpisodeIDsMovesLegacyRowsAndChildren(t *testing.T) {
	d, ctx := openTemp(t)
	for _, s := range []struct {
		id        string
		episodeID string
		ordinal   int
	}{{"s1", "1", 1}, {"s2", "2", 2}} {
		if err := d.SaveSeries(ctx, Series{SeriesID: s.id, Provider: "shorttv"}); err != nil {
			t.Fatal(err)
		}
		if err := d.SaveEpisode(ctx, Episode{EpisodeID: s.episodeID, SeriesID: s.id, Provider: "shorttv", Ordinal: s.ordinal, Capability: CapFull, HeroURL: "https://cdn/example.m3u8"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.SaveMediaURL(ctx, "1", MediaURL{Quality: 720, URL: "https://cdn/example.m3u8"}); err != nil {
		t.Fatal(err)
	}
	if err := d.QualifyEpisodeIDs(ctx, "shorttv"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"s1:1", "s2:2"} {
		got, err := d.EpisodeByID(ctx, id)
		if err != nil || got == nil || got.Capability != CapFull {
			t.Fatalf("EpisodeByID(%q) = %+v, %v; want preserved full episode", id, got, err)
		}
	}
	if got, err := d.EpisodeByID(ctx, "1"); err != nil || got != nil {
		t.Fatalf("legacy ID remains: %+v, %v", got, err)
	}
	urls, err := d.MediaURLs(ctx, "s1:1")
	if err != nil || len(urls) != 1 || urls[0].Quality != 720 {
		t.Fatalf("migrated media URLs = %+v, %v", urls, err)
	}
}

func TestStats(t *testing.T) {
	d, ctx := openTemp(t)
	_ = d.SaveSeries(ctx, Series{SeriesID: "s1", Provider: "p", EpisodeCount: 3})
	_ = d.SaveEpisode(ctx, Episode{EpisodeID: "e1", SeriesID: "s1", Provider: "p", Ordinal: 1, Capability: CapFull})
	_ = d.SaveEpisode(ctx, Episode{EpisodeID: "e2", SeriesID: "s1", Provider: "p", Ordinal: 2, Capability: CapFull})
	_ = d.SaveEpisode(ctx, Episode{EpisodeID: "e3", SeriesID: "s1", Provider: "p", Ordinal: 3, Capability: CapPartial})
	_ = d.SaveDownload(ctx, "e1", "/lib/S01E001.mp4", 1080, 4096)

	total, playable, downloaded, err := d.Stats(ctx, "s1")
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if total != 3 || playable != 2 || downloaded != 1 {
		t.Errorf("stats = %d/%d/%d, want 3/2/1", total, playable, downloaded)
	}
}

func TestTotals(t *testing.T) {
	d, ctx := openTemp(t)
	_ = d.SaveSeries(ctx, Series{SeriesID: "s1", Provider: "p", EpisodeCount: 2})
	_ = d.SaveSeries(ctx, Series{SeriesID: "s2", Provider: "p", EpisodeCount: 1})
	_ = d.SaveEpisode(ctx, Episode{EpisodeID: "e1", SeriesID: "s1", Provider: "p", Ordinal: 1, Capability: CapFull})
	_ = d.SaveEpisode(ctx, Episode{EpisodeID: "e2", SeriesID: "s1", Provider: "p", Ordinal: 2, Capability: CapPartial})
	_ = d.SaveEpisode(ctx, Episode{EpisodeID: "e3", SeriesID: "s2", Provider: "p", Ordinal: 1, Capability: CapFull})

	series, episodes, playable, err := d.Totals(ctx)
	if err != nil {
		t.Fatalf("Totals: %v", err)
	}
	if series != 2 || episodes != 3 || playable != 2 {
		t.Errorf("totals = %d/%d/%d, want 2/3/2", series, episodes, playable)
	}
}

func TestDiscoveryAtomicAndIdentity(t *testing.T) {
	d, ctx := openTemp(t)
	s := Series{SeriesID: "s1", Provider: "dramawave", Title: "First", EpisodeCount: 2}
	eps := []Episode{{EpisodeID: "e1", SeriesID: "s1", Provider: "dramawave", Ordinal: 1}, {EpisodeID: "e2", SeriesID: "s1", Provider: "dramawave", Ordinal: 2}}
	if _, err := d.sql.Exec(`CREATE TRIGGER reject_second BEFORE INSERT ON episode WHEN NEW.episode_id='e2' BEGIN SELECT RAISE(ABORT,'reject'); END`); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveDiscovery(ctx, s, eps, nil); err == nil {
		t.Fatal("expected transaction failure")
	}
	if row, err := d.GetSeries(ctx, "s1"); err != nil || row != nil {
		t.Fatalf("partial series persisted: %v %v", row, err)
	}
	if _, err := d.sql.Exec(`DROP TRIGGER reject_second`); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveDiscovery(ctx, s, eps, map[string]MediaURL{"e1": {Quality: 720, URL: "https://example.test/video"}}); err != nil {
		t.Fatal(err)
	}
	got, err := d.Episodes(ctx, "s1")
	if err != nil || len(got) != 2 {
		t.Fatalf("episodes=%d err=%v", len(got), err)
	}
	conflicting := Series{SeriesID: "s2", Provider: "dramawave", Title: "Other"}
	if err := d.SaveDiscovery(ctx, conflicting, []Episode{{EpisodeID: "e1", SeriesID: "s2", Provider: "dramawave"}}, nil); err == nil {
		t.Fatal("expected identity conflict")
	}
	if row, err := d.GetSeries(ctx, "s2"); err != nil || row != nil {
		t.Fatalf("conflicting series persisted: %v %v", row, err)
	}
}
