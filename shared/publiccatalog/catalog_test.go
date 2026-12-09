package publiccatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"shared/catalogapi"
	"strconv"
	"strings"
	"testing"
	"time"
)

func fixturePage(page, pages, total int, ids ...string) string {
	books := []map[string]any{}
	for _, id := range ids {
		books = append(books, map[string]any{"book_id": id, "book_title": "Title " + id, "book_pic": "https://example.test/cover.jpg", "special_desc": "Public metadata", "chapter_count": 30, "play_info": "must never enter the index"})
	}
	raw, _ := json.Marshal(map[string]any{"props": map[string]any{"pageProps": map[string]any{"page": page, "totalPage": pages, "total": total, "tagBooks": map[string]any{"page": page, "total_items": total, "books": books}}}})
	return `<html><script id="__NEXT_DATA__" type="application/json">` + string(raw) + `</script></html>`
}
func testStore(t *testing.T) *Store {
	t.Helper()
	s, e := Open(filepath.Join(t.TempDir(), "metadata.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func query(raw string) catalogapi.Query {
	v, _ := url.ParseQuery(raw)
	q, _ := catalogapi.Parse(v)
	return q
}

func TestPublicReelMetadataProjection(t *testing.T) {
	source := Sources[0]
	p, e := source.Parse([]byte(fixturePage(1, 2, 2, "000000000000000000000001")), 1)
	if e != nil || len(p.Titles) != 1 || p.ExpectedTotal != 2 || p.Pages != 2 {
		t.Fatalf("%+v %v", p, e)
	}
	b, _ := json.Marshal(p.Titles)
	if strings.Contains(string(b), "play_info") || strings.Contains(string(b), "must never") {
		t.Fatal(string(b))
	}
	for _, body := range []string{`<html>unavailable</html>`, fixturePage(2, 2, 2, "000000000000000000000001"), fixturePage(1, 0, 2, "000000000000000000000001"), fixturePage(1, 1, 1, "invalid-id")} {
		if _, e = source.Parse([]byte(body), 1); e == nil {
			t.Fatal("accepted malformed catalog")
		}
	}
}

func TestDramaBoxHasNoInventedUniqueTotal(t *testing.T) {
	data := `<script id="__NEXT_DATA__">{"props":{"pageProps":{"pageNo":2,"pages":2,"bookList":[{"bookId":"42000030936","bookName":"Example","chapterCount":30,"simpleLanguage":"en"}]}}}</script>`
	p, e := Sources[1].Parse([]byte(data), 2)
	if e != nil || p.ExpectedTotal != 0 || p.Titles[0].ID != "42000030936" {
		t.Fatalf("%+v %v", p, e)
	}
}

func TestPagedBrowseSnapshotAndMetadataOnly(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	titles := []Title{}
	for i := 0; i < 601; i++ {
		titles = append(titles, Title{Provider: "reelshort", ID: fmt.Sprintf("%024d", i), Name: fmt.Sprintf("Story %04d", i), Episodes: 30, Language: "English", LanguageCode: "en"})
	}
	if e := s.Put(ctx, "first", titles); e != nil {
		t.Fatal(e)
	}
	r, e := s.Browse(ctx, "reelshort", query("limit=500&sort=title_asc"), 0)
	if e != nil || len(r.Dramas) != 500 || r.Total != 601 || !r.HasMore {
		t.Fatalf("%+v %v", r, e)
	}
	revision, _ := strconv.ParseInt(r.Revision, 10, 64)
	if e = s.Put(ctx, "second", []Title{{Provider: "reelshort", ID: "999999999999999999999999", Name: "New insertion", Episodes: 60}}); e != nil {
		t.Fatal(e)
	}
	next, e := s.Browse(ctx, "reelshort", query("limit=500&page=2&sort=title_asc"), revision)
	if e != nil || next.Total != 601 || len(next.Dramas) != 101 || next.HasMore {
		t.Fatalf("snapshot %+v %v", next, e)
	}
	if next.Scope != "provider-catalog" || next.CoverageBasis != "metadata-only" || next.Dramas[0].Playback != "unknown" || next.Dramas[0].PlayableCount != 0 || next.Dramas[0].ChapterCount != 30 {
		t.Fatal("metadata implied episode availability")
	}
	now, e := s.Browse(ctx, "reelshort", query("q=999999999999999999999999"), 0)
	if e != nil || now.Total != 1 {
		t.Fatal(e, now.Total)
	}
	if _, e = s.Browse(ctx, "bad'provider", query(""), 0); e == nil {
		t.Fatal("provider validation")
	}
}

func TestSyncFollowsAllPagesAndPreservesOnFailure(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if e := s.Put(ctx, "old", []Title{{Provider: "reelshort", ID: "999999999999999999999999", Name: "Removed from provider"}}); e != nil {
		t.Fatal(e)
	}
	fail := false
	seen := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected authenticated or mutating request")
		}
		seen[r.URL.Path]++
		if fail {
			w.WriteHeader(403)
			return
		}
		switch r.URL.Path {
		case "/movie-genres/all-movies":
			fmt.Fprint(w, fixturePage(1, 2, 2, "000000000000000000000001"))
		case "/movie-genres/all-movies/2":
			fmt.Fprint(w, fixturePage(2, 2, 2, "000000000000000000000002"))
		default:
			t.Error("unexpected non-catalog request", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	source := Source{"reelshort", server.URL, "/movie-genres/all-movies"}
	if e := Sync(ctx, s, source, server.Client(), 1, 0, nil); e != nil {
		t.Fatal(e)
	}
	d := s.Discovery(ctx, "reelshort")
	if d.Status != "complete" || d.ImportedTotal != 2 || d.PagesDone != 2 || d.LastCompletedAt == "" {
		t.Fatal(d)
	}
	if len(seen) != 2 {
		t.Fatal(seen)
	}
	complete, e := s.Browse(ctx, "reelshort", query(""), 0)
	if e != nil || complete.Total != 2 {
		t.Fatal("complete sync did not retire absent metadata", e, complete.Total)
	}
	fail = true
	if e := Sync(ctx, s, source, server.Client(), 1, 0, nil); e == nil {
		t.Fatal("403 silently succeeded")
	}
	r, e := s.Browse(ctx, "reelshort", query(""), 0)
	if e != nil || r.Total != 2 || r.Discovery.Status != "failed" {
		t.Fatal(e, r)
	}
}

func TestDramaBoxCompletenessUsesAllPagesAndDeduplicatedIDs(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if strings.HasSuffix(r.URL.Path, "/2") {
			page = 2
		}
		fmt.Fprintf(w, `<script id="__NEXT_DATA__">{"props":{"pageProps":{"pageNo":%d,"pages":2,"bookList":[{"bookId":"42000030936","bookName":"Same title on both pages","chapterCount":30,"simpleLanguage":"en"}]}}}</script>`, page)
	}))
	defer server.Close()
	if e := Sync(ctx, s, Source{"dramabox", server.URL, "/browse"}, server.Client(), 1, 0, nil); e != nil {
		t.Fatal(e)
	}
	d := s.Discovery(ctx, "dramabox")
	if d.Status != "complete" || d.ImportedTotal != 1 || d.ExpectedTotal != 1 || d.PagesDone != 2 || d.CountBasis != "unique-discovered-ids" {
		t.Fatal(d)
	}
}

func TestIncompleteOrChangingFeedDoesNotRetireCachedTitles(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	s.Put(ctx, "old", []Title{{Provider: "reelshort", ID: "999999999999999999999999", Name: "Cached"}})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/2") {
			fmt.Fprint(w, fixturePage(2, 2, 3, "000000000000000000000002"))
		} else {
			fmt.Fprint(w, fixturePage(1, 2, 2, "000000000000000000000001"))
		}
	}))
	defer server.Close()
	if e := Sync(ctx, s, Source{"reelshort", server.URL, "/movie-genres/all-movies"}, server.Client(), 1, 0, nil); e == nil {
		t.Fatal("changed advertised total was ignored")
	}
	r, e := s.Browse(ctx, "reelshort", query(""), 0)
	if e != nil || r.Total != 3 || r.Discovery.Status != "partial" {
		t.Fatal(e, r)
	}
}

func TestHTTPValidationAndNoAdminSurface(t *testing.T) {
	handler := Handler(testStore(t))
	for _, tc := range []struct {
		path string
		code int
	}{{"/reelshort/v1/dramas?limit=501", 400}, {"/reelshort/v1/dramas?revision=-1", 400}, {"/reelshort/v1/dramas?revision=abc", 400}, {"/unknown/v1/dramas", 404}, {"/reelshort/v1/accounts", 404}, {"/reelshort/v1/dramas", 200}} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != tc.code {
			t.Fatal(tc.path, w.Code)
		}
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/reelshort/v1/dramas", nil))
	if w.Code != 405 {
		t.Fatal(w.Code)
	}
}

func TestCancelledSyncExits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &http.Client{Timeout: time.Second}
	s := testStore(t)
	if e := Sync(ctx, s, Sources[0], client, 1, 0, nil); e == nil {
		t.Fatal("cancelled request succeeded")
	}
}
