package publiccatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"shared/catalogapi"
	"strings"
	"testing"
	"time"
)

func languageFixture(fields string) []byte {
	return []byte(`<script id="__NEXT_DATA__">{"props":{"pageProps":{"data":{"book_id":"636961a2c13cfc775854b1e5","book_title":"Example",` + fields + `}}}}</script>`)
}
func TestLanguageEvidenceNotLocaleOrAlternateTitle(t *testing.T) {
	cases := []struct {
		fields, original, status string
		audio, dub, sub          []string
	}{
		{`"lang":"en","original_lang":"","is_dub":0,"has_dub":true,"book_sub_title":["Spanish alternate title"]`, "", "original", []string{}, []string{}, []string{}},
		{`"lang":"es","original_lang":"zh","is_dub":0`, "zh", "original", []string{"zh"}, []string{}, []string{}},
		{`"lang":"es","original_lang":"en","is_dub":1`, "en", "dubbed", []string{"es"}, []string{"es"}, []string{}},
		{`"lang":"pt","has_dub":true`, "", "unknown", []string{}, []string{}, []string{}},
		{`"lang":"en","audio_languages":["en_US","en-US","bad!!"],"subtitle_list":[{"language":"es"},{"lang":"pt_BR"}]`, "", "unknown", []string{"en-US"}, []string{}, []string{"es", "pt-BR"}},
	}
	for _, c := range cases {
		m, _, err := ParseReelLanguages(languageFixture(c.fields), "636961a2c13cfc775854b1e5")
		if err != nil {
			t.Fatal(err)
		}
		if m.OriginalLanguage != c.original || m.DubbingStatus != c.status || !reflect.DeepEqual(m.AudioLanguages, c.audio) || !reflect.DeepEqual(m.DubLanguages, c.dub) || !reflect.DeepEqual(m.SubtitleLanguages, c.sub) {
			t.Fatalf("%s: %+v", c.fields, m)
		}
		if len(c.sub) == 0 && m.SubtitleStatus != "unknown" {
			t.Fatal("missing subs became none")
		}
	}
	if _, _, err := ParseReelLanguages(languageFixture(`"lang":"en"`), "000000000000000000000000"); err == nil {
		t.Fatal("identity mismatch accepted")
	}
}
func TestLanguagePersistenceFiltersFacetsAndReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "metadata.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	titles := []Title{{Provider: "reelshort", ID: "000000000000000000000001", Name: "Spanish dub", LanguageCode: "es"}, {Provider: "reelshort", ID: "000000000000000000000002", Name: "English original", LanguageCode: "en"}, {Provider: "reelshort", ID: "000000000000000000000003", Name: "Unknown", LanguageCode: "en"}}
	if err = s.Put(ctx, "fixture", titles); err != nil {
		t.Fatal(err)
	}
	for i, fields := range []string{`"lang":"es","original_lang":"en","is_dub":1,"subtitle_languages":["pt-BR"]`, `"lang":"en","original_lang":"en","is_dub":0`} {
		m, _, e := ParseReelLanguages(languageFixture(fields), "636961a2c13cfc775854b1e5")
		if e != nil {
			t.Fatal(e)
		}
		if e = s.SaveLanguages(ctx, "reelshort", titles[i].ID, m); e != nil {
			t.Fatal(e)
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, c := range []struct {
		raw  string
		want int
	}{{"audioLanguage=es&dubbing=dubbed&originalLanguage=en", 1}, {"subtitleLanguage=pt", 1}, {"dubLanguage=es", 1}, {"audioLanguage=en", 1}, {"subtitleLanguage=unknown", 2}, {"dubbing=unknown", 1}, {"originalLanguage=zh", 0}, {"audioLanguage=es&subtitleLanguage=unknown", 0}} {
		v, _ := url.ParseQuery(c.raw)
		mq, e := ParseMediaQuery(v)
		if e != nil {
			t.Fatal(e)
		}
		r, e := s.Browse(ctx, "reelshort", query(""), 0, mq)
		if e != nil || r.Total != c.want || r.IndexedTotal != 3 {
			t.Fatalf("%s: count=%d indexed=%d err=%v", c.raw, r.Total, r.IndexedTotal, e)
		}
		if r.LanguageCoverage.Checked != 2 || r.LanguageCoverage.WithSubtitles != 1 || !reflect.DeepEqual(r.Facets.DubLanguages, []string{"es"}) {
			t.Fatalf("bad coverage/facets %+v", r)
		}
	}
	r, e := s.Browse(ctx, "reelshort", query("q=Spanish&language=es&sort=title_asc"), 0, MediaQuery{DubLanguage: "es"})
	if e != nil || r.Total != 1 {
		t.Fatal(e, r.Total)
	}
	if err = s.RetireMissing(ctx, "reelshort", "next-English-run"); err != nil {
		t.Fatal(err)
	}
	r, e = s.Browse(ctx, "reelshort", query(""), 0)
	if e != nil || r.Total != 1 || r.Dramas[0].LanguageCode != "es" {
		t.Fatal("English sync retired localized edition", e, r.Total)
	}
}
func TestLanguageQueryValidationAndNoSQLInterpolation(t *testing.T) {
	for _, raw := range []string{"audioLanguage=en%27+OR+1=1--", "subtitleLanguage=not_a_language!!", "dubbing=yes"} {
		v, _ := url.ParseQuery(raw)
		if _, e := ParseMediaQuery(v); e == nil {
			t.Fatal(raw)
		}
	}
	mq, e := ParseMediaQuery(url.Values{"audioLanguage": {"EN-us"}})
	if e != nil || mq.AudioLanguage != "en-US" {
		t.Fatal(mq, e)
	}
	clause, args := mediaSource(MediaQuery{AudioLanguage: "en", Dubbing: "dubbed"})
	if strings.Contains(clause, "dubbed") || len(args) != 4 {
		t.Fatal(clause, args)
	}
	s := testStore(t)
	w := httptest.NewRecorder()
	Handler(s).ServeHTTP(w, httptest.NewRequest("GET", "/reelshort/v1/dramas?dubbing=yes", nil))
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
}
func TestLanguageFailureBackoffPreservesKnownMetadata(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	id := "000000000000000000000001"
	if e := s.Put(ctx, "fixture", []Title{{Provider: "reelshort", ID: id, Name: "Known"}}); e != nil {
		t.Fatal(e)
	}
	m := UnknownLanguages()
	m.AudioLanguages = []string{"en"}
	m.AudioStatus = "reported"
	m.CheckedAt = time.Now().Add(-8 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if e := s.SaveLanguages(ctx, "reelshort", id, m); e != nil {
		t.Fatal(e)
	}
	// Persisting a deferred refresh only updates retry state, not known evidence.
	if _, e := s.db.Exec(`UPDATE catalog_language_meta SET error='deferred',next_attempt_at=? WHERE series_id=?`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), id); e != nil {
		t.Fatal(e)
	}
	worked, e := s.EnrichOne(ctx, MetadataClient())
	if e != nil || worked {
		t.Fatal("backoff ignored", worked, e)
	}
	r, e := s.Browse(ctx, "reelshort", query(""), 0)
	if e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(r.Dramas[0].Languages)
	if !strings.Contains(string(b), `"audioLanguages":["en"]`) {
		t.Fatal(fmt.Sprint(string(b)))
	}
	if e = s.SaveLanguages(ctx, "reelshort", "missing", &catalogapi.LanguageMetadata{}); e == nil {
		t.Fatal("orphan metadata")
	}
}
