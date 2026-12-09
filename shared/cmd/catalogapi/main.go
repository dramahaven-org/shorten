// catalogapi caches complete public English browse lists, without episode work.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"shared/publiccatalog"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	data := os.Getenv("LOCALAPPDATA")
	if data == "" {
		data, _ = os.UserCacheDir()
	}
	path := flag.String("db", filepath.Join(data, "drama-stream", "catalog", "public-catalog.db"), "metadata index, separate from playback/account databases")
	addr := flag.String("addr", "127.0.0.1:8084", "loopback catalog API address")
	once := flag.Bool("once", false, "sync catalog metadata once and exit; no HTTP server")
	force := flag.Bool("sync-now", false, "refresh even when the cache is recent")
	enrich := flag.Bool("language-enrichment", true, "backfill public title language metadata, resumable in SQLite")
	enrichTitles := flag.String("enrich-titles", "", "comma-separated ReelShort title IDs to index and enrich, then exit")
	enrichAll := flag.Bool("enrich-all", false, "check every due saved ReelShort title, persist results and exit")
	languageStatus := flag.Bool("language-status", false, "print persisted ReelShort language coverage and exit without fetching")
	retryLegacy := flag.Bool("retry-language-failures", false, "requeue old unclassified failed checks under normal pacing; retain status-specific backoff")
	workers := flag.Int("language-workers", 4, "bounded title metadata workers (1-8)")
	interval := flag.Duration("language-interval", 500*time.Millisecond, "global minimum time between title metadata requests")
	flag.Parse()
	if *workers < 1 || *workers > 8 || *interval < 200*time.Millisecond {
		slog.Error("invalid language worker configuration")
		os.Exit(2)
	}
	log := slog.Default()
	store, err := publiccatalog.Open(*path)
	if err != nil {
		log.Error("open metadata index", "error", err)
		os.Exit(1)
	}
	defer store.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *retryLegacy {
		if err = store.RetryLegacyLanguageFailures(ctx); err != nil {
			log.Error("requeue language metadata", "error", err)
			os.Exit(1)
		}
	}
	if *languageStatus || *enrichAll {
		if *enrichAll {
			if err = store.BackfillLanguages(ctx, publiccatalog.MetadataClient(), *workers, *interval); err != nil {
				log.Warn("language backfill incomplete", "error", err)
			}
		}
		progress, e := store.LanguageProgress(ctx)
		if e != nil {
			log.Error("language progress", "error", e)
			os.Exit(1)
		}
		json.NewEncoder(os.Stdout).Encode(progress)
		if *enrichAll && (err != nil || progress.Checked < progress.Total || progress.Failed > 0) {
			os.Exit(1)
		}
		return
	}
	if *enrichTitles != "" {
		for _, id := range strings.Split(*enrichTitles, ",") {
			if err = store.EnrichTitle(ctx, publiccatalog.MetadataClient(), strings.TrimSpace(id)); err != nil {
				log.Error("title metadata", "error", err)
				os.Exit(1)
			}
		}
		return
	}
	refresh := func() {
		var wg sync.WaitGroup
		for _, source := range publiccatalog.Sources {
			source := source
			last := store.Discovery(ctx, source.Provider)
			when, _ := time.Parse(time.RFC3339, last.LastCompletedAt)
			if !*force && last.Status == "complete" && time.Since(when) < 6*time.Hour {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				if e := publiccatalog.Sync(ctx, store, source, publiccatalog.MetadataClient(), 2, 350*time.Millisecond, log); e != nil {
					log.Warn("catalog sync incomplete", "provider", source.Provider, "error", e)
				}
			}()
		}
		wg.Wait()
	}
	if *once {
		refresh()
		for _, s := range publiccatalog.Sources {
			if store.Discovery(ctx, s.Provider).Status != "complete" {
				os.Exit(1)
			}
		}
		return
	}
	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Error("listen catalog", "error", err)
		os.Exit(1)
	}
	var background sync.WaitGroup
	if *enrich {
		background.Add(1)
		go func() {
			defer background.Done()
			client := publiccatalog.MetadataClient()
			for ctx.Err() == nil {
				e := store.BackfillLanguages(ctx, client, *workers, *interval)
				if e != nil && ctx.Err() == nil {
					log.Warn("language metadata deferred", "error", e)
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Minute):
				}
			}
		}()
	}
	background.Add(1)
	go func() {
		defer background.Done()
		refresh()
		ticker := time.NewTicker(30 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
	server := &http.Server{Addr: *addr, Handler: publiccatalog.Handler(store), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		server.Shutdown(shutdown)
	}()
	log.Info("public catalog API listening", "addr", *addr, "db", *path)
	if err = server.Serve(listener); err != nil && err != http.ErrServerClosed {
		log.Error("serve catalog", "error", err)
		cancel()
	}
	cancel()
	background.Wait()
	if err != nil && err != http.ErrServerClosed {
		os.Exit(1)
	}
}
