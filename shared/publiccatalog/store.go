package publiccatalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite"
	"shared/catalogapi"
)

type Store struct{ db, reader *sql.DB }
type Discovery struct {
	Status          string `json:"status"`
	SourceURL       string `json:"sourceUrl"`
	Language        string `json:"language"`
	CountBasis      string `json:"countBasis"`
	ExpectedTotal   int    `json:"expectedTotal"`
	ImportedTotal   int    `json:"importedTotal"`
	PagesDone       int    `json:"pagesDone"`
	TotalPages      int    `json:"totalPages"`
	LastCompletedAt string `json:"lastCompletedAt"`
	Error           string `json:"error,omitempty"`
}
type Result struct {
	catalogapi.Result
	Revision         string           `json:"revision"`
	Discovery        Discovery        `json:"discovery"`
	LanguageCoverage LanguageCoverage `json:"languageCoverage"`
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=10000;
 CREATE TABLE IF NOT EXISTS catalog_title (
  seq INTEGER PRIMARY KEY AUTOINCREMENT, provider TEXT NOT NULL, series_id TEXT NOT NULL,
  title TEXT NOT NULL, cover TEXT NOT NULL, description TEXT NOT NULL, language TEXT NOT NULL,
  language_code TEXT NOT NULL, edition TEXT NOT NULL, canonical_url TEXT NOT NULL,
  episode_count INTEGER NOT NULL, updated_at TEXT NOT NULL, seen_run TEXT NOT NULL, active INTEGER NOT NULL DEFAULT 1,
  UNIQUE(provider,series_id));
 CREATE INDEX IF NOT EXISTS catalog_provider ON catalog_title(provider,active,seq);
 CREATE TABLE IF NOT EXISTS catalog_sync (provider TEXT PRIMARY KEY, state TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS catalog_language_meta (
 provider TEXT NOT NULL, series_id TEXT NOT NULL, payload TEXT NOT NULL,
 checked_at TEXT NOT NULL DEFAULT '', next_attempt_at TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(provider,series_id));
 CREATE TABLE IF NOT EXISTS catalog_language_claim (
 provider TEXT NOT NULL, series_id TEXT NOT NULL, kind TEXT NOT NULL, language TEXT NOT NULL, base_language TEXT NOT NULL,
 PRIMARY KEY(provider,series_id,kind,language));
 CREATE INDEX IF NOT EXISTS catalog_language_lookup ON catalog_language_claim(provider,kind,base_language,series_id);
 `)
	if err != nil {
		db.Close()
		return nil, err
	}
	reader := db
	if path != ":memory:" {
		// WAL readers must not queue behind the single metadata writer while a
		// bulk scan is running. Read-only URI mode also protects this boundary.
		reader, err = sql.Open("sqlite", "file:"+url.PathEscape(path)+"?mode=ro&_pragma=busy_timeout(5000)")
		if err != nil {
			db.Close()
			return nil, err
		}
		reader.SetMaxOpenConns(4)
	}
	return &Store{db: db, reader: reader}, nil
}
func (s *Store) Close() error {
	if s.reader != s.db {
		if err := s.reader.Close(); err != nil {
			s.db.Close()
			return err
		}
	}
	return s.db.Close()
}

func (s *Store) Put(ctx context.Context, run string, titles []Title) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO catalog_title(provider,series_id,title,cover,description,language,language_code,edition,canonical_url,episode_count,updated_at,seen_run)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(provider,series_id) DO UPDATE SET
 title=excluded.title,cover=excluded.cover,description=excluded.description,language=excluded.language,
 language_code=excluded.language_code,edition=excluded.edition,canonical_url=excluded.canonical_url,
 episode_count=excluded.episode_count,seen_run=excluded.seen_run,active=1`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	for _, t := range titles {
		if _, err = stmt.ExecContext(ctx, t.Provider, t.ID, t.Name, t.Cover, t.Description, t.Language, t.LanguageCode, t.Edition, t.CanonicalURL, t.Episodes, now, run); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) CountRun(ctx context.Context, provider, run string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_title WHERE provider=? AND seen_run=?`, provider, run).Scan(&n)
	return n, err
}
func (s *Store) SetDiscovery(ctx context.Context, provider string, d Discovery) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO catalog_sync VALUES(?,?) ON CONFLICT(provider) DO UPDATE SET state=excluded.state`, provider, string(b))
	return err
}
func (s *Store) Discovery(ctx context.Context, provider string) Discovery {
	d := Discovery{Status: "pending", Language: "en"}
	var text string
	if err := s.reader.QueryRowContext(ctx, `SELECT state FROM catalog_sync WHERE provider=?`, provider).Scan(&text); err == nil {
		json.Unmarshal([]byte(text), &d)
	}
	return d
}
func (s *Store) RetireMissing(ctx context.Context, provider, run string) error {
	// These discovery sources enumerate English only; localized editions are independent.
	_, err := s.db.ExecContext(ctx, `UPDATE catalog_title SET active=0 WHERE provider=? AND (language_code='en' OR language_code='') AND seen_run<>? AND seen_run<>'explicit-public-title'`, provider, run)
	return err
}
func (s *Store) Browse(ctx context.Context, provider string, q catalogapi.Query, revision int64, media ...MediaQuery) (Result, error) {
	result := Result{}
	if provider != "reelshort" && provider != "dramabox" {
		return result, fmt.Errorf("unsupported provider")
	}
	// This store is metadata-only: it carries no episode availability, so a
	// completeness rule would hide every row. The connector's own "ingested"
	// route enforces it instead.
	q.CompleteOnly = false
	if revision == 0 {
		if err := s.reader.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM catalog_title WHERE provider=?`, provider).Scan(&revision); err != nil {
			return result, err
		}
	}
	filter := MediaQuery{}
	if len(media) > 0 {
		filter = media[0]
	}
	clause, args := mediaSource(filter)
	source := `SELECT t.series_id,t.title,t.cover,t.description,t.language,t.language_code,t.edition,t.canonical_url,
 t.episode_count AS declared_count,0 AS indexed_count,0 AS available_count,0 AS entitlement_count,0 AS premium_episode_count,'' AS view_count,'' AS release_date,t.updated_at,'' AS tags,'' AS tags_en FROM catalog_title t
 LEFT JOIN catalog_language_meta m ON m.provider=t.provider AND m.series_id=t.series_id WHERE t.active=1 AND t.provider=? AND t.seq<=?` + clause
	bindings := append([]any{provider, revision}, args...)
	r, err := catalogapi.ListSource(ctx, s.reader, provider, source, q, bindings...)
	if err != nil {
		return result, err
	}
	r.Scope = "provider-catalog"
	r.CoverageBasis = "metadata-only"
	if err = s.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_title WHERE active=1 AND provider=? AND seq<=?`, provider, revision).Scan(&r.IndexedTotal); err != nil {
		return result, err
	}
	result = Result{Result: r, Revision: strconv.FormatInt(revision, 10), Discovery: s.Discovery(ctx, provider)}
	err = s.addLanguages(ctx, provider, &result)
	return result, err
}
