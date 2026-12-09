package publiccatalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackfillChecksEntireCatalogOnceAndPersistsAfterReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "catalog.db")
	s, e := Open(path)
	if e != nil {
		t.Fatal(e)
	}
	titles := []Title{}
	for i := 1; i <= 53; i++ {
		titles = append(titles, Title{Provider: "reelshort", ID: fmt.Sprintf("%024d", i), Name: fmt.Sprintf("Title %d", i), LanguageCode: "en"})
	}
	if e = s.Put(ctx, "fixture", titles); e != nil {
		t.Fatal(e)
	}
	var mu sync.Mutex
	seen := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || !strings.HasPrefix(r.URL.Path, "/movie/") {
			t.Error("unexpected nonmetadata request", r.URL)
			w.WriteHeader(400)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/movie/")
		mu.Lock()
		seen[id]++
		mu.Unlock()
		body := strings.ReplaceAll(string(languageFixture(`"lang":"en","is_dub":0`)), "636961a2c13cfc775854b1e5", id)
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	original := Sources[0]
	Sources[0].BaseURL = server.URL
	defer func() { Sources[0] = original }()
	if e = s.BackfillLanguages(ctx, server.Client(), 6, time.Millisecond); e != nil {
		t.Fatal(e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	r, e := s.LanguageProgress(ctx)
	if e != nil || r.Checked != 53 || r.Total != 53 || r.Failed != 0 || r.WithAudio != 0 || r.WithSubtitles != 0 {
		t.Fatalf("persisted %+v %v", r, e)
	}
	if e = s.BackfillLanguages(ctx, server.Client(), 4, 0); e != nil {
		t.Fatal(e)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 53 {
		t.Fatal("incomplete catalog", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatal("duplicate concurrent claim", id, n)
		}
	}
}

func TestBackfillFailureIsStoredAndNotImmediatelyRetried(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if e := s.Put(ctx, "fixture", []Title{{Provider: "reelshort", ID: "000000000000000000000001", Name: "Deferred"}}); e != nil {
		t.Fatal(e)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(404) }))
	defer server.Close()
	original := Sources[0]
	Sources[0].BaseURL = server.URL
	defer func() { Sources[0] = original }()
	if e := s.BackfillLanguages(ctx, server.Client(), 4, 0); e == nil {
		t.Fatal("failed pass reported complete")
	}
	r, e := s.LanguageProgress(ctx)
	if e != nil || r.Checked != 0 || r.Total != 1 || r.Failed != 1 {
		t.Fatal(r, e)
	}
	if e = s.BackfillLanguages(ctx, server.Client(), 4, 0); e != nil {
		t.Fatal(e)
	}
	if calls.Load() != 1 {
		t.Fatal("retry backoff ignored", calls.Load())
	}
}

func TestBackfillCancelledLeaseResumes(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if e := s.Put(ctx, "fixture", []Title{{Provider: "reelshort", ID: "000000000000000000000001", Name: "Resume"}}); e != nil {
		t.Fatal(e)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cancel(); <-r.Context().Done() }))
	defer server.Close()
	original := Sources[0]
	Sources[0].BaseURL = server.URL
	defer func() { Sources[0] = original }()
	if e := s.BackfillLanguages(ctx, server.Client(), 1, 0); e == nil {
		t.Fatal("cancellation lost")
	}
	var lease, failure string
	if e := s.db.QueryRow(`SELECT next_attempt_at,error FROM catalog_language_meta`).Scan(&lease, &failure); e != nil || lease != "" || failure != "" {
		t.Fatal("cancelled lease not released", lease, failure, e)
	}
}

type metadataRoundTripper func(*http.Request) (*http.Response, error)

func (f metadataRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestMetadataPacingRespectsRetryAfterAndCancellation(t *testing.T) {
	calls := 0
	p := &pacedMetadataTransport{base: metadataRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"2"}}, Body: http.NoBody, Request: r}, nil
	})}
	r, _ := http.NewRequest("GET", "https://example.test/movie/id", nil)
	response, e := p.RoundTrip(r)
	if e != nil {
		t.Fatal(e)
	}
	response.Body.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, e = p.RoundTrip(r.WithContext(ctx)); e == nil || calls != 1 {
		t.Fatal("Retry-After ignored", calls, e)
	}
}

func TestRetryAfterWaitDoesNotClaimUntouchedTitles(t *testing.T) {
	s := testStore(t)
	if e := s.Put(context.Background(), "fixture", []Title{{Provider: "reelshort", ID: "000000000000000000000001", Name: "First"}, {Provider: "reelshort", ID: "000000000000000000000002", Name: "Second"}}); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(429)
	}))
	defer server.Close()
	original := Sources[0]
	Sources[0].BaseURL = server.URL
	defer func() { Sources[0] = original }()
	client := server.Client()
	client.Timeout = 500 * time.Millisecond
	if e := s.BackfillLanguages(ctx, client, 1, 0); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal(e)
	}
	var touched int
	if e := s.db.QueryRow(`SELECT COUNT(*) FROM catalog_language_meta`).Scan(&touched); e != nil || touched != 1 || calls.Load() != 1 {
		t.Fatal("cooldown created fake failed checks", touched, calls.Load(), e)
	}
}

func TestLanguageFailureClassificationAndLongRetryAfter(t *testing.T) {
	for _, c := range []struct {
		err   error
		want  string
		delay time.Duration
	}{
		{&metadataHTTPError{status: 403}, "public-metadata-http-403", 5 * time.Minute},
		{&metadataHTTPError{status: 429, retryAfter: "7200"}, "public-metadata-http-429", 2 * time.Hour},
		{&url.Error{Op: "Get", URL: "https://example.test/private", Err: errors.New("network")}, "public-metadata-request-failed", time.Minute},
		{errors.New("public title identity mismatch"), "public-metadata-identity-mismatch", time.Hour},
	} {
		message, delay := languageFailure(c.err)
		if message != c.want || delay != c.delay {
			t.Fatal(message, delay)
		}
	}
}

func TestCatalogReadersStayResponsiveDuringMetadataWrite(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if e := s.Put(ctx, "fixture", []Title{{Provider: "reelshort", ID: "000000000000000000000001", Name: "Committed"}}); e != nil {
		t.Fatal(e)
	}
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e = tx.Exec(`UPDATE catalog_title SET title='Uncommitted'`); e != nil {
		t.Fatal(e)
	}
	deadline, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	r, e := s.Browse(deadline, "reelshort", query(""), 0)
	if e != nil || r.Total != 1 || r.Dramas[0].Title != "Committed" {
		t.Fatalf("reader blocked by writer or saw uncommitted metadata: %+v %v", r, e)
	}
	if _, e = s.reader.ExecContext(deadline, `UPDATE catalog_title SET title='Reader must not write'`); e == nil {
		t.Fatal("catalog reader is writable")
	}
}

func TestOfficialRedirectKeepsRequestedIDAndRecordsResolvedID(t *testing.T) {
	const oldID = "65fc15bf59135e45d802844b"
	const newID = "67aaaffa39850916ba0e14d0"
	body := []byte(strings.ReplaceAll(string(languageFixture(`"lang":"en","is_dub":0`)), "636961a2c13cfc775854b1e5", newID))
	for _, address := range []string{"https://www.reelshort.com/movie/the-heiress-" + newID, "https://www.reelshort.com/es/movie/title-" + newID} {
		info, _, e := ParseReelLanguagesPage(body, oldID, address)
		if e != nil || info.ResolvedSeriesID != newID || info.Source != "reelshort-public-title-redirect" {
			t.Fatal(info, e)
		}
	}
	for _, address := range []string{"https://evil.test/movie/title-" + newID, "https://www.reelshort.com/movie/title-" + oldID, "https://www.reelshort.com/episodes/title-" + newID} {
		if _, _, e := ParseReelLanguagesPage(body, oldID, address); e == nil {
			t.Fatal("unverified identity accepted", address)
		}
	}
	s := testStore(t)
	ctx := context.Background()
	if e := s.Put(ctx, "fixture", []Title{{Provider: "reelshort", ID: oldID, Name: "Old provider ID"}}); e != nil {
		t.Fatal(e)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/movie/"+oldID {
			http.Redirect(w, r, "/movie/title-"+newID, http.StatusMovedPermanently)
			return
		}
		fmt.Fprint(w, string(body))
	}))
	defer server.Close()
	original := Sources[0]
	Sources[0].BaseURL = server.URL
	defer func() { Sources[0] = original }()
	if e := s.EnrichTitle(ctx, server.Client(), oldID); e != nil {
		t.Fatal(e)
	}
	r, e := s.Browse(ctx, "reelshort", query(""), 0)
	if e != nil || r.Total != 1 || r.Dramas[0].SeriesID != oldID || r.Dramas[0].Languages.ResolvedSeriesID != newID || r.LanguageCoverage.Checked != 1 {
		t.Fatalf("redirect identity lost: %+v %v", r, e)
	}
}
