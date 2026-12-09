package publiccatalog

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Sync walks every advertised all-catalog page. Progress commits after each page;
// readers keep working during refresh or an upstream outage. Only a complete,
// count-matched run retires titles that disappeared from the provider's list.
func Sync(ctx context.Context, store *Store, source Source, client *http.Client, workers int, delay time.Duration, log *slog.Logger) error {
	if workers < 1 || workers > 4 {
		return fmt.Errorf("workers must be 1..4")
	}
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	previous := store.Discovery(ctx, source.Provider)
	state := Discovery{Status: "running", SourceURL: source.PageURL(1), Language: "en", LastCompletedAt: previous.LastCompletedAt}
	state.CountBasis = "advertised-total"
	if source.Provider == "dramabox" {
		state.CountBasis = "unique-discovered-ids"
	}
	if err := store.SetDiscovery(ctx, source.Provider, state); err != nil {
		return err
	}
	first, err := source.Fetch(ctx, client, 1)
	if err != nil {
		state.Status = "failed"
		state.Error = "Public catalog is temporarily unavailable"
		store.SetDiscovery(ctx, source.Provider, state)
		return err
	}
	state.TotalPages = first.Pages
	state.ExpectedTotal = first.ExpectedTotal
	if err = store.Put(ctx, run, first.Titles); err != nil {
		return err
	}
	state.PagesDone = 1
	state.ImportedTotal = len(first.Titles)
	if err = store.SetDiscovery(ctx, source.Provider, state); err != nil {
		return err
	}
	var mu sync.Mutex
	var firstError error
	jobs := make(chan int)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for page := range jobs {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				p, e := source.Fetch(ctx, client, page)
				mu.Lock()
				if e == nil && p.Pages != first.Pages {
					e = fmt.Errorf("catalog pagination changed during sync")
				}
				if e == nil {
					e = store.Put(ctx, run, p.Titles)
				}
				if e == nil {
					state.PagesDone++
					if p.ExpectedTotal > 0 {
						if state.ExpectedTotal > 0 && state.ExpectedTotal != p.ExpectedTotal {
							e = fmt.Errorf("catalog total changed during sync")
						} else {
							state.ExpectedTotal = p.ExpectedTotal
						}
					}
					if e == nil {
						state.ImportedTotal, e = store.CountRun(ctx, source.Provider, run)
					}
				}
				if e != nil {
					if firstError == nil {
						firstError = e
					}
					state.Error = "Some public catalog pages need a retry"
				}
				if updateErr := store.SetDiscovery(ctx, source.Provider, state); updateErr != nil && firstError == nil {
					firstError = updateErr
				}
				if log != nil && (state.PagesDone%25 == 0 || page == first.Pages) {
					log.Info("catalog sync progress", "provider", source.Provider, "pages", state.PagesDone, "totalPages", state.TotalPages, "titles", state.ImportedTotal)
				}
				mu.Unlock()
			}
		}()
	}
send:
	for p := 2; p <= first.Pages; p++ {
		select {
		case jobs <- p:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()
	state.ImportedTotal, err = store.CountRun(context.WithoutCancel(ctx), source.Provider, run)
	if err != nil && firstError == nil {
		firstError = err
	}
	if ctx.Err() != nil {
		firstError = ctx.Err()
	}
	if state.CountBasis == "unique-discovered-ids" && state.PagesDone == state.TotalPages && firstError == nil {
		state.ExpectedTotal = state.ImportedTotal
	}
	if state.PagesDone != state.TotalPages || state.ExpectedTotal <= 0 || state.ImportedTotal != state.ExpectedTotal {
		if firstError == nil {
			firstError = fmt.Errorf("catalog count did not match advertised total")
		}
	}
	if firstError == nil {
		if err = store.RetireMissing(ctx, source.Provider, run); err != nil {
			firstError = err
		}
	}
	if firstError == nil {
		state.Status = "complete"
		state.Error = ""
		state.LastCompletedAt = time.Now().UTC().Format(time.RFC3339)
	} else {
		state.Status = "partial"
		state.Error = "Catalog refresh incomplete; cached titles remain available"
	}
	saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = store.SetDiscovery(saveCtx, source.Provider, state); err != nil {
		return err
	}
	if log != nil {
		log.Info("catalog sync finished", "provider", source.Provider, "status", state.Status, "titles", state.ImportedTotal, "expected", state.ExpectedTotal)
	}
	return firstError
}
