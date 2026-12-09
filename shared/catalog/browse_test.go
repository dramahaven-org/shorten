package catalog

import (
	"net/url"
	"shared/catalogapi"
	"testing"
)

func TestBrowseUsesDeclaredTotalAndProviderScope(t *testing.T) {
	d, ctx := openTemp(t)
	for _, s := range []Series{{SeriesID: "s1", Provider: "dramawave", Title: "Wave", EpisodeCount: 30}, {SeriesID: "s2", Provider: "dramabox", Title: "Box", EpisodeCount: 10}} {
		if e := d.SaveSeries(ctx, s); e != nil {
			t.Fatal(e)
		}
	}
	for i, id := range []string{"e1", "e2"} {
		if e := d.SaveEpisode(ctx, Episode{EpisodeID: id, SeriesID: "s1", Provider: "dramawave", Ordinal: i + 1, Capability: CapFull, EntitlementRequired: i == 0}); e != nil {
			t.Fatal(e)
		}
	}
	// This case is about declared totals, so it reads the full stored set.
	q, _ := catalogapi.Parse(url.Values{"scope": []string{"all"}})
	r, e := d.Browse(ctx, "dramawave", q)
	if e != nil || r.Total != 1 || r.Dramas[0].ChapterCount != 30 || r.Dramas[0].PlayableCount != 2 || r.Dramas[0].Playback != "partial" || r.Dramas[0].PremiumEpisodeCount != 1 || r.PremiumEpisodeTotal != 1 || r.PremiumTitleTotal != 1 {
		t.Fatalf("%+v %v", r, e)
	}
	// The public default withholds that same title: only 2 of 30 episodes play.
	pub, _ := catalogapi.Parse(url.Values{})
	if pr, e := d.Browse(ctx, "dramawave", pub); e != nil || pr.Total != 0 || len(pr.Dramas) != 0 {
		t.Fatalf("public scope listed an incomplete title: %+v %v", pr, e)
	}
	if _, e = d.Browse(ctx, "bad'provider", q); e == nil {
		t.Fatal("invalid provider accepted")
	}
}

func TestBrowseAcceptsOptInProviderCatalogues(t *testing.T) {
	d, ctx := openTemp(t)
	q, err := catalogapi.Parse(url.Values{"scope": []string{"all"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{"dramawave", "netshort", "flickreels", "shorttv", "moboreels", "dramanova", "vigloo", "wetv", "shorten"} {
		t.Run(provider, func(t *testing.T) {
			if _, err := d.Browse(ctx, provider, q); err != nil {
				t.Fatalf("Browse(%q): %v", provider, err)
			}
		})
	}
}
