// Command shapi serves the Shorten metadata connector over HTTP.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"shared/catalog"
	"shared/httpauth"
	"shared/httpguard"
	"shorten/internal/httpapi"
	"shorten/internal/shortenapi"
	"shorten/internal/shortencatalog"
)

func main() {
	var (
		dbPath  = flag.String("db", "shorten.db", "SQLite catalogue path")
		addr    = flag.String("addr", "127.0.0.1:8096", "listen address")
		origins = flag.String("origins", "*", "comma-separated CORS origins")
		webBase = flag.String("web-base", "", "override the public website base URL")
	)
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	store, err := catalog.Open(*dbPath)
	if err != nil {
		log.Error("open catalogue", "err", err)
		os.Exit(1)
	}
	defer store.Close()

	client := shortenapi.New(shortenapi.Config{WebBase: *webBase})
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("SHORTEN_DISCOVERY_ENABLED")), "false") {
		go func() {
			for {
				ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
				err := shortencatalog.Sync(ctx, store, client, log)
				cancel()
				pause := 12 * time.Hour
				if err != nil {
					log.Error("shorten discovery pass failed", "err", err)
					pause = 15 * time.Minute
				}
				time.Sleep(pause)
			}
		}()
	}

	var allowedOrigins []string
	for _, origin := range strings.Split(*origins, ",") {
		if origin = strings.TrimSpace(origin); origin != "" {
			allowedOrigins = append(allowedOrigins, origin)
		}
	}
	handler := httpapi.New(store, client, log).WithOrigins(allowedOrigins).Routes()
	srv := &http.Server{
		Addr:              *addr,
		Handler:           httpauth.RequireConfigured(os.Getenv("CONNECTOR_TOKEN"), httpguard.NewPolicy(10000).MiddlewareWithKey(httpguard.EdgeClientKey, handler)),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Info("shorten api listening", "addr", *addr, "db", *dbPath)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
