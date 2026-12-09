package publiccatalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// BackfillLanguages drains all currently due ReelShort titles into SQLite.
// A single global request cadence applies across the bounded worker pool.
// Success, missing fields and deferred failures are persisted per native ID.
func (s *Store) BackfillLanguages(ctx context.Context, client *http.Client, workers int, interval time.Duration) error {
	if workers < 1 || workers > 8 {
		return fmt.Errorf("language workers must be 1-8")
	}
	if interval < 0 {
		return fmt.Errorf("negative language interval")
	}
	copyClient := *client
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	pacer := &pacedMetadataTransport{base: transport, interval: interval, outerPacing: true}
	copyClient.Transport = pacer
	var wg sync.WaitGroup
	var failures atomic.Int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				// Wait before claiming a title, outside the HTTP client's timeout.
				// A long Retry-After must not create failed checks without a fetch.
				if err := pacer.wait(ctx); err != nil {
					return
				}
				worked, err := s.EnrichOne(ctx, &copyClient)
				if err != nil && ctx.Err() == nil {
					failures.Add(1)
				}
				if !worked {
					return
				}
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if n := failures.Load(); n > 0 {
		return fmt.Errorf("%d language checks deferred; retry state saved", n)
	}
	return nil
}

// Progress reads persisted state, so callers can also verify after reopening DB.
func (s *Store) LanguageProgress(ctx context.Context) (LanguageCoverage, error) {
	var r LanguageCoverage
	err := s.reader.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(m.checked_at<>''),0),
 COALESCE(SUM(json_extract(m.payload,'$.audioStatus')='reported'),0),COALESCE(SUM(json_extract(m.payload,'$.subtitleStatus')='reported'),0),COALESCE(SUM(m.error<>''),0)
 FROM catalog_title t LEFT JOIN catalog_language_meta m ON m.provider=t.provider AND m.series_id=t.series_id WHERE t.active=1 AND t.provider='reelshort'`).Scan(&r.Total, &r.Checked, &r.WithAudio, &r.WithSubtitles, &r.Failed)
	return r, err
}

type pacedMetadataTransport struct {
	base        http.RoundTripper
	interval    time.Duration
	mu          sync.Mutex
	next        time.Time
	outerPacing bool
}

type metadataHTTPError struct {
	status     int
	retryAfter string
}

func (e *metadataHTTPError) Error() string { return fmt.Sprintf("metadata HTTP %d", e.status) }
func retryDelay(raw string, fallback time.Duration) time.Duration {
	if seconds, e := strconv.ParseInt(raw, 10, 32); e == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, e := http.ParseTime(raw); e == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return fallback
}
func languageFailure(err error) (string, time.Duration) {
	var status *metadataHTTPError
	if errors.As(err, &status) {
		delay := time.Hour
		if status.status == 403 {
			delay = 5 * time.Minute
		} else if status.status == 429 || status.status >= 500 {
			delay = time.Minute
		}
		delay = retryDelay(status.retryAfter, delay)
		if delay < time.Second {
			delay = time.Second
		}
		return fmt.Sprintf("public-metadata-http-%d", status.status), delay
	}
	var request *url.Error
	if errors.As(err, &request) {
		return "public-metadata-request-failed", time.Minute
	}
	if strings.Contains(err.Error(), "identity mismatch") {
		return "public-metadata-identity-mismatch", time.Hour
	}
	return "public-metadata-check-failed", time.Minute
}

// Legacy rows lacked a classified error. Explicitly retry them once under the
// same pacing; new status-specific Retry-After/backoff records are left intact.
func (s *Store) RetryLegacyLanguageFailures(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE catalog_language_meta SET next_attempt_at='' WHERE provider='reelshort' AND error='Public title metadata temporarily unavailable'`)
	return err
}

func (t *pacedMetadataTransport) wait(ctx context.Context) error {
	// Recheck after a wait so a Retry-After received by another worker applies
	// to this request too. Reserve a slot only when it is actually ready.
	for {
		t.mu.Lock()
		delay := time.Until(t.next)
		if delay <= 0 {
			t.next = time.Now().Add(t.interval)
			t.mu.Unlock()
			return nil
		}
		t.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (t *pacedMetadataTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.outerPacing {
		if err := t.wait(req.Context()); err != nil {
			return nil, err
		}
	}
	response, err := t.base.RoundTrip(req)
	if err == nil && (response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusServiceUnavailable) {
		delay := time.Minute
		if response.StatusCode == http.StatusForbidden {
			delay = 5 * time.Minute
		}
		delay = retryDelay(response.Header.Get("Retry-After"), delay)
		if delay < time.Second {
			delay = time.Second
		}
		t.mu.Lock()
		until := time.Now().Add(delay)
		if until.After(t.next) {
			t.next = until
		}
		t.mu.Unlock()
	}
	return response, err
}
