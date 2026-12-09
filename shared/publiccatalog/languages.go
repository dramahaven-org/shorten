package publiccatalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/language"
	"shared/catalogapi"
)

type MediaQuery struct{ OriginalLanguage, AudioLanguage, DubLanguage, SubtitleLanguage, Dubbing string }

func languageCode(raw string) string {
	raw = strings.ReplaceAll(strings.TrimSpace(raw), "_", "-")
	if raw == "" || len(raw) > 40 {
		return ""
	}
	tag, e := language.Parse(raw)
	if e != nil || tag.String() == "und" {
		return ""
	}
	return tag.String()
}
func ParseMediaQuery(v url.Values) (MediaQuery, error) {
	q := MediaQuery{Dubbing: v.Get("dubbing")}
	for _, f := range []struct {
		name string
		out  *string
	}{{"originalLanguage", &q.OriginalLanguage}, {"audioLanguage", &q.AudioLanguage}, {"dubLanguage", &q.DubLanguage}, {"subtitleLanguage", &q.SubtitleLanguage}} {
		raw := v.Get(f.name)
		if raw == "" {
			continue
		}
		if raw == "unknown" {
			*f.out = raw
			continue
		}
		*f.out = languageCode(raw)
		if *f.out == "" {
			return q, fmt.Errorf("invalid %s", f.name)
		}
	}
	switch q.Dubbing {
	case "", "original", "dubbed", "unknown":
	default:
		return q, fmt.Errorf("invalid dubbing")
	}
	return q, nil
}
func UnknownLanguages() *catalogapi.LanguageMetadata {
	return &catalogapi.LanguageMetadata{AudioLanguages: []string{}, DubLanguages: []string{}, SubtitleLanguages: []string{}, DubbingStatus: "unknown", AudioStatus: "unknown", SubtitleStatus: "unknown"}
}
func normalizedCodes(values []string) []string {
	set := map[string]bool{}
	for _, v := range values {
		if c := languageCode(v); c != "" {
			set[c] = true
		}
	}
	out := []string{}
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// ReelShort's book_sub_title contains alternative TITLES, not subtitle tracks.
// Only explicit language/track fields are accepted as subtitle evidence.
func ParseReelLanguages(body []byte, id string) (*catalogapi.LanguageMetadata, Title, error) {
	info := UnknownLanguages()
	title := Title{}
	m := nextData.FindSubmatch(body)
	if len(m) != 2 {
		return info, title, fmt.Errorf("public title metadata missing")
	}
	var p struct {
		Props struct {
			PageProps struct {
				Data struct {
					ID           string   `json:"book_id"`
					Name         string   `json:"book_title"`
					Cover        string   `json:"book_pic"`
					Description  string   `json:"special_desc"`
					Count        int      `json:"total"`
					Language     string   `json:"lang"`
					Original     string   `json:"original_lang"`
					Dub          *int     `json:"is_dub"`
					HasDub       *bool    `json:"has_dub"`
					Audio        []string `json:"audio_languages"`
					SubLanguages []string `json:"subtitle_languages"`
					Subtitles    []struct {
						Language string `json:"language"`
						Lang     string `json:"lang"`
					} `json:"subtitle_list"`
				} `json:"data"`
			} `json:"pageProps"`
		} `json:"props"`
	}
	if e := json.Unmarshal(m[1], &p); e != nil {
		return info, title, e
	}
	d := p.Props.PageProps.Data
	if d.ID != id || !reelID.MatchString(d.ID) || d.Name == "" {
		return info, title, fmt.Errorf("public title identity mismatch")
	}
	info.OriginalLanguage = languageCode(d.Original)
	info.EditionLanguage = languageCode(d.Language)
	info.HasDubbedEdition = d.HasDub
	info.AudioLanguages = normalizedCodes(d.Audio)
	if d.Dub != nil {
		switch *d.Dub {
		case 1:
			info.DubbingStatus = "dubbed"
			if info.EditionLanguage != "" {
				info.DubLanguages = []string{info.EditionLanguage}
				info.AudioLanguages = normalizedCodes(append(info.AudioLanguages, info.EditionLanguage))
			}
		case 0:
			info.DubbingStatus = "original"
			if info.OriginalLanguage != "" {
				info.AudioLanguages = normalizedCodes(append(info.AudioLanguages, info.OriginalLanguage))
			}
		}
	}
	subs := append([]string{}, d.SubLanguages...)
	for _, s := range d.Subtitles {
		if s.Language != "" {
			subs = append(subs, s.Language)
		} else {
			subs = append(subs, s.Lang)
		}
	}
	info.SubtitleLanguages = normalizedCodes(subs)
	if len(info.AudioLanguages) > 0 {
		info.AudioStatus = "reported"
	}
	if len(info.SubtitleLanguages) > 0 {
		info.SubtitleStatus = "reported"
	}
	info.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	info.Source = "reelshort-public-title"
	title = Title{Provider: "reelshort", ID: d.ID, Name: d.Name, Cover: d.Cover, Description: d.Description, Language: d.Language, LanguageCode: info.EditionLanguage, Episodes: d.Count}
	return info, title, nil
}

// A changed native ID is accepted only when the official final HTTP URL names
// that exact ID and the returned title JSON agrees. Similar titles are never
// used to merge editions. The originally indexed ID remains the storage key.
func ParseReelLanguagesPage(body []byte, id, finalURL string) (*catalogapi.LanguageMetadata, Title, error) {
	base, e := url.Parse(Sources[0].BaseURL)
	if e != nil {
		return nil, Title{}, e
	}
	u, e := url.Parse(finalURL)
	if e != nil || u.User != nil || u.Scheme != base.Scheme || u.Host != base.Host {
		return nil, Title{}, fmt.Errorf("unexpected public title origin")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	validPath := len(parts) == 2 && parts[0] == "movie"
	if len(parts) == 3 && parts[1] == "movie" && languageCode(parts[0]) != "" {
		validPath = true
	}
	if !validPath || !reelID.MatchString(id) {
		return nil, Title{}, fmt.Errorf("unexpected public title path")
	}
	resolved := parts[len(parts)-1]
	if dash := strings.LastIndex(resolved, "-"); dash >= 0 {
		resolved = resolved[dash+1:]
	}
	if !reelID.MatchString(resolved) {
		return nil, Title{}, fmt.Errorf("public title identity mismatch")
	}
	info, title, e := ParseReelLanguages(body, resolved)
	if e != nil {
		return nil, Title{}, e
	}
	if resolved != id {
		info.ResolvedSeriesID = resolved
		info.Source = "reelshort-public-title-redirect"
	}
	info.SourceURL = finalURL
	return info, title, nil
}

func (s *Store) SaveLanguages(ctx context.Context, provider, id string, info *catalogapi.LanguageMetadata) error {
	if info == nil {
		return fmt.Errorf("missing language metadata")
	}
	info.AudioLanguages = normalizedCodes(info.AudioLanguages)
	info.DubLanguages = normalizedCodes(info.DubLanguages)
	info.SubtitleLanguages = normalizedCodes(info.SubtitleLanguages)
	info.OriginalLanguage = languageCode(info.OriginalLanguage)
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_title WHERE provider=? AND series_id=?`, provider, id).Scan(&count); err != nil || count != 1 {
		return fmt.Errorf("language title not indexed")
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO catalog_language_meta(provider,series_id,payload,checked_at,next_attempt_at,error) VALUES(?,?,?,?,'','')
 ON CONFLICT(provider,series_id) DO UPDATE SET payload=excluded.payload,checked_at=excluded.checked_at,next_attempt_at='',error=''`, provider, id, string(b), info.CheckedAt); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM catalog_language_claim WHERE provider=? AND series_id=?`, provider, id); err != nil {
		return err
	}
	claims := map[string][]string{"audio": info.AudioLanguages, "dub": info.DubLanguages, "subtitle": info.SubtitleLanguages}
	if info.OriginalLanguage != "" {
		claims["original"] = []string{info.OriginalLanguage}
	}
	for kind, codes := range claims {
		for _, code := range codes {
			if _, err = tx.ExecContext(ctx, `INSERT INTO catalog_language_claim(provider,series_id,kind,language,base_language) VALUES(?,?,?,?,?)`, provider, id, kind, code, strings.Split(code, "-")[0]); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func mediaSource(q MediaQuery) (string, []any) {
	clause := ""
	args := []any{}
	for _, f := range []struct{ kind, value string }{{"original", q.OriginalLanguage}, {"audio", q.AudioLanguage}, {"dub", q.DubLanguage}, {"subtitle", q.SubtitleLanguage}} {
		if f.value == "" {
			continue
		}
		if f.value == "unknown" {
			switch f.kind {
			case "original":
				clause += ` AND COALESCE(json_extract(m.payload,'$.originalLanguage'),'')=''`
			case "dub":
				clause += ` AND COALESCE(json_extract(m.payload,'$.dubbingStatus'),'unknown')='unknown'`
			case "audio":
				clause += ` AND COALESCE(json_extract(m.payload,'$.audioStatus'),'unknown')='unknown'`
			case "subtitle":
				clause += ` AND COALESCE(json_extract(m.payload,'$.subtitleStatus'),'unknown')='unknown'`
			}
		} else {
			clause += ` AND EXISTS(SELECT 1 FROM catalog_language_claim c WHERE c.provider=t.provider AND c.series_id=t.series_id AND c.kind=? AND (c.language=? OR c.base_language=?))`
			args = append(args, f.kind, f.value, f.value)
		}
	}
	if q.Dubbing != "" {
		clause += ` AND COALESCE(json_extract(m.payload,'$.dubbingStatus'),'unknown')=?`
		args = append(args, q.Dubbing)
	}
	return clause, args
}

type LanguageCoverage struct {
	Total         int `json:"total"`
	Checked       int `json:"checked"`
	WithAudio     int `json:"withAudio"`
	WithSubtitles int `json:"withSubtitles"`
	Failed        int `json:"failed"`
}

// EnrichTitle imports an explicitly requested public edition without overwriting
// the discovery membership of an existing title. Its native ID stays distinct.
func (s *Store) EnrichTitle(ctx context.Context, client *http.Client, id string) error {
	if !reelID.MatchString(id) {
		return fmt.Errorf("invalid ReelShort ID")
	}
	body, finalURL, err := fetchMetadataPage(ctx, client, Sources[0].BaseURL+"/movie/"+id)
	if err != nil {
		return err
	}
	info, title, err := ParseReelLanguagesPage(body, id, finalURL)
	if err != nil {
		return err
	}
	info.SourceURL = finalURL
	title.CanonicalURL = finalURL
	title.ID = id
	_, err = s.db.ExecContext(ctx, `INSERT INTO catalog_title(provider,series_id,title,cover,description,language,language_code,edition,canonical_url,episode_count,updated_at,seen_run)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,'explicit-public-title') ON CONFLICT(provider,series_id) DO NOTHING`, title.Provider, title.ID, title.Name, title.Cover, title.Description, title.Language, title.LanguageCode, title.Edition, title.CanonicalURL, title.Episodes, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	return s.SaveLanguages(ctx, title.Provider, id, info)
}

func (s *Store) addLanguages(ctx context.Context, provider string, r *Result) error {
	for i := range r.Dramas {
		var text string
		info := UnknownLanguages()
		err := s.reader.QueryRowContext(ctx, `SELECT payload FROM catalog_language_meta WHERE provider=? AND series_id=? AND checked_at<>''`, provider, r.Dramas[i].SeriesID).Scan(&text)
		if err == nil {
			if err = json.Unmarshal([]byte(text), info); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		r.Dramas[i].Languages = info
	}
	var err error
	// Catalog-locale and edition options must not disappear when a media filter
	// is selected. These facets represent the active provider index, not matches.
	for _, f := range []struct {
		expr string
		out  *[]string
	}{{"COALESCE(NULLIF(LOWER(SUBSTR(language_code,1,INSTR(language_code||'-','-')-1)),''),language)", &r.Facets.Languages}, {"edition", &r.Facets.Editions}} {
		*f.out = []string{}
		rows, e := s.reader.QueryContext(ctx, `SELECT DISTINCT `+f.expr+` AS value FROM catalog_title WHERE active=1 AND provider=? AND `+f.expr+`<>'' ORDER BY value`, provider)
		if e != nil {
			return e
		}
		for rows.Next() {
			var code string
			if e = rows.Scan(&code); e != nil {
				rows.Close()
				return e
			}
			*f.out = append(*f.out, code)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
	}
	for _, f := range []struct {
		kind string
		out  *[]string
	}{{"original", &r.Facets.OriginalLanguages}, {"audio", &r.Facets.AudioLanguages}, {"dub", &r.Facets.DubLanguages}, {"subtitle", &r.Facets.SubtitleLanguages}} {
		*f.out = []string{}
		rows, e := s.reader.QueryContext(ctx, `SELECT DISTINCT c.language FROM catalog_language_claim c JOIN catalog_title t ON t.provider=c.provider AND t.series_id=c.series_id WHERE t.active=1 AND t.provider=? AND c.kind=? ORDER BY c.language`, provider, f.kind)
		if e != nil {
			return e
		}
		for rows.Next() {
			var code string
			if e = rows.Scan(&code); e != nil {
				rows.Close()
				return e
			}
			*f.out = append(*f.out, code)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
	}
	err = s.reader.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(m.checked_at<>''),0),
 COALESCE(SUM(json_extract(m.payload,'$.audioStatus')='reported'),0),COALESCE(SUM(json_extract(m.payload,'$.subtitleStatus')='reported'),0),COALESCE(SUM(m.error<>''),0)
 FROM catalog_title t LEFT JOIN catalog_language_meta m ON m.provider=t.provider AND m.series_id=t.series_id WHERE t.active=1 AND t.provider=?`, provider).Scan(&r.LanguageCoverage.Total, &r.LanguageCoverage.Checked, &r.LanguageCoverage.WithAudio, &r.LanguageCoverage.WithSubtitles, &r.LanguageCoverage.Failed)
	return err
}

// EnrichOne fetches only the public title page, never episode pages or media.
func (s *Store) EnrichOne(ctx context.Context, client *http.Client) (bool, error) {
	// Claim before fetching. A lease prevents concurrent workers/processes from
	// all selecting the same unchecked title, and expires after a crash.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT t.series_id FROM catalog_title t LEFT JOIN catalog_language_meta m ON m.provider=t.provider AND m.series_id=t.series_id
 WHERE t.active=1 AND t.provider='reelshort' AND (m.checked_at IS NULL OR m.checked_at='' OR m.checked_at<?) AND (m.next_attempt_at IS NULL OR m.next_attempt_at='' OR m.next_attempt_at<=?)
 ORDER BY CASE WHEN t.language_code='en' THEN 1 ELSE 0 END,t.seq DESC LIMIT 1`, time.Now().Add(-7*24*time.Hour).UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339)).Scan(&id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	payload, _ := json.Marshal(UnknownLanguages())
	_, err = tx.ExecContext(ctx, `INSERT INTO catalog_language_meta(provider,series_id,payload,checked_at,next_attempt_at,error) VALUES('reelshort',?,?,'',?,'')
 ON CONFLICT(provider,series_id) DO UPDATE SET next_attempt_at=excluded.next_attempt_at`, id, string(payload), time.Now().Add(2*time.Minute).UTC().Format(time.RFC3339))
	if err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	source := Sources[0]
	body, finalURL, err := fetchMetadataPage(ctx, client, source.BaseURL+"/movie/"+id)
	if err == nil {
		var info *catalogapi.LanguageMetadata
		info, _, err = ParseReelLanguagesPage(body, id, finalURL)
		if err == nil {
			info.SourceURL = finalURL
			err = s.SaveLanguages(ctx, "reelshort", id, info)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			// A normal shutdown is not an upstream failure; make the lease due.
			_, saveErr := s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE catalog_language_meta SET next_attempt_at='' WHERE provider='reelshort' AND series_id=?`, id)
			if saveErr != nil {
				return true, saveErr
			}
			return true, ctx.Err()
		}
		payload, _ := json.Marshal(UnknownLanguages())
		message, delay := languageFailure(err)
		_, saveErr := s.db.ExecContext(context.WithoutCancel(ctx), `INSERT INTO catalog_language_meta(provider,series_id,payload,checked_at,next_attempt_at,error) VALUES('reelshort',?,?,'',?,?)
	 ON CONFLICT(provider,series_id) DO UPDATE SET next_attempt_at=excluded.next_attempt_at,error=excluded.error`, id, string(payload), time.Now().Add(delay).UTC().Format(time.RFC3339), message)
		if saveErr != nil {
			return true, saveErr
		}
	}
	return true, err
}
