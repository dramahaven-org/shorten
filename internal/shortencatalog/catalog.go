// Package shortencatalog maps Shorten's public title and chapter metadata into
// the shared catalogue contract. Playback is not integrated.
package shortencatalog

import (
	"context"
	"fmt"

	"shared/catalog"
	"shorten/internal/shortenapi"
)

const Provider = "shorten"

type Drama struct {
	Detail   shortenapi.VideoDetail
	Episodes []shortenapi.Chapter
	URL      string
}

// Fetch reads public metadata and the provider's complete episode/entitlement
// listing. It never requests a playback URL.
func Fetch(ctx context.Context, c *shortenapi.Client, id string) (*Drama, error) {
	detail, episodes, err := c.Series(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail.ID == "" {
		return nil, fmt.Errorf("shorten: empty content id")
	}
	d := &Drama{Detail: detail, Episodes: episodes, URL: c.CanonicalURL(id)}
	if detail.EpisodeCount > 0 && len(d.Episodes) != detail.EpisodeCount {
		return nil, fmt.Errorf("shorten: incomplete episode metadata for %s: have %d, expected %d", id, len(d.Episodes), detail.EpisodeCount)
	}
	if len(d.Episodes) == 0 && detail.EpisodeCount != 0 {
		return nil, fmt.Errorf("shorten: no episode metadata for %s", id)
	}
	return d, nil
}

func (d *Drama) ToCatalog() catalog.Series {
	tags := append([]string(nil), d.Detail.Categories...)
	genres := append([]string(nil), d.Detail.Categories...)
	return catalog.Series{SeriesID: d.Detail.ID, Provider: Provider, Title: d.Detail.Title, Cover: d.Detail.Cover,
		Description: d.Detail.Description, Language: "English", LanguageCode: "en", CanonicalURL: d.URL, EpisodeCount: len(d.Episodes), Tags: tags, Genres: genres, ViewCount: d.Detail.ViewCount}
}

func episodeID(seriesID, id string) string { return seriesID + ":" + id }

func Media(_ context.Context, _ *shortenapi.Client, _ *Drama, _ int) (string, error) {
	return "", fmt.Errorf("shorten: playback connector is not integrated; catalogue metadata only")
}

func (d *Drama) ToCatalogEpisodes() []catalog.Episode {
	out := make([]catalog.Episode, 0, len(d.Episodes))
	for i, e := range d.Episodes {
		ordinal := e.Number
		if ordinal <= 0 {
			ordinal = i + 1
		}
		paid := e.Premium || e.Locked
		reason := "Shorten reports this episode as free; playback is not integrated"
		if paid {
			reason = "Shorten reports a paid/locked episode; playback is not integrated"
		}
		out = append(out, catalog.Episode{EpisodeID: episodeID(d.Detail.ID, e.ID), SeriesID: d.Detail.ID, Provider: Provider,
			Ordinal: ordinal, Name: e.Title, Duration: e.Duration, Capability: catalog.CapPartial,
			EntitlementRequired: paid, Reason: reason})
	}
	return out
}
