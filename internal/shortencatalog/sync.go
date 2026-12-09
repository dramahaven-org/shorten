package shortencatalog

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"shared/catalog"
	"shorten/internal/shortenapi"
)

const requestPace = 350 * time.Millisecond

// Sync discovers titles from Shorten's first-party public SSR lists, then reads
// each title's public episode entitlement metadata. It never requests media.
func Sync(ctx context.Context, db *catalog.DB, client *shortenapi.Client, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	sections, err := client.CatalogSections(ctx)
	if err != nil {
		return fmt.Errorf("shorten discovery sections: %w", err)
	}
	seen := make(map[string]bool)
	indexed, failed := 0, 0
	for _, section := range sections {
		pageNo := 1
		for pages := 0; pages < 1000; pages++ {
			page, err := client.CatalogPage(ctx, section, pageNo)
			if err != nil {
				return fmt.Errorf("shorten discovery %s page %d: %w", section, pageNo, err)
			}
			for _, item := range page.Items {
				if seen[item.ID] {
					continue
				}
				seen[item.ID] = true
				d, err := Fetch(ctx, client, item.ID)
				if err == nil {
					if item.CanonicalURL != "" {
						d.URL = item.CanonicalURL
					}
					if item.Cover != "" {
						d.Detail.Cover = item.Cover
					}
					if item.Description != "" {
						d.Detail.Description = item.Description
					}
					if len(item.Tags) > 0 {
						d.Detail.Categories = item.Tags
					}
					d.Detail.ViewCount = item.ViewCount
					err = db.SaveDiscovery(ctx, d.ToCatalog(), d.ToCatalogEpisodes(), nil)
				}
				if err != nil {
					failed++
					log.Warn("shorten discovery title failed", "id", item.ID, "err", err)
				} else {
					indexed++
				}
				if !wait(ctx, requestPace) {
					return ctx.Err()
				}
			}
			if page.NextPage == 0 {
				break
			}
			if page.NextPage < pageNo {
				return fmt.Errorf("shorten: invalid next page %d after %d in %s", page.NextPage, pageNo, section)
			}
			if page.NextPage == pageNo {
				break
			}
			pageNo = page.NextPage
			if !wait(ctx, requestPace) {
				return ctx.Err()
			}
			if pages == 999 {
				return fmt.Errorf("shorten: pagination safety limit reached for %s", section)
			}
		}
		log.Info("shorten catalogue section complete", "section", section, "indexed", indexed, "failed", failed)
	}
	if failed > 0 {
		return fmt.Errorf("shorten discovery incomplete: %d titles failed after indexing %d", failed, indexed)
	}
	if indexed == 0 {
		return fmt.Errorf("shorten discovery returned no titles")
	}
	log.Info("shorten discovery pass finished", "indexed", indexed, "sections", len(sections))
	return nil
}

func wait(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
