package catalog

import (
	"context"
	"fmt"
	"shared/catalogapi"
)

// Browse queries metadata only. Counts use the declared episode total too, so
// an incomplete ingestion cannot appear to cover an entire series.
func (d *DB) Browse(ctx context.Context, provider string, q catalogapi.Query) (catalogapi.Result, error) {
	// provider comes from connector code, not a request parameter.
	switch provider {
	case "dramabox", "dramawave", "blinkdrama", "netshort", "flickreels", "shorttv", "moboreels", "dramanova", "vigloo", "vibeshort", "joyreels", "wetv", "shorten":
	default:
		return catalogapi.Result{}, fmt.Errorf("invalid catalog provider")
	}
	source := `SELECT s.series_id,s.title,s.cover,s.description,s.language,s.language_code,s.edition,s.canonical_url,
	 s.episode_count AS declared_count,
	 (SELECT COUNT(*) FROM episode e WHERE e.series_id=s.series_id) AS indexed_count,
	 (SELECT COUNT(*) FROM episode e WHERE e.series_id=s.series_id AND e.capability='full') AS available_count,
	 (SELECT COUNT(*) FROM episode e WHERE e.series_id=s.series_id AND e.entitlement_required=1 AND e.capability<>'full') AS entitlement_count,
	 (SELECT COUNT(*) FROM episode e WHERE e.series_id=s.series_id AND e.entitlement_required=1) AS premium_episode_count,
	 s.view_count,'' AS release_date,
	 s.updated_at,s.tags,s.tags_en FROM series s WHERE s.provider='` + provider + `'`
	return catalogapi.List(ctx, d.sql, provider, source, q)
}
