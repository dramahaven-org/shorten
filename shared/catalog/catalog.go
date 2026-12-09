// Package catalog is the SQLite store shared by the HLS providers.
//
// The schema is deliberately provider-neutral and mirrors the ReelShort
// connector so a single admin surface can read every provider:
//
//	series     one row per title
//	episode    one row per chapter, with its capability
//	media_url  resolved CDN URLs (cached; these never expire in practice)
//	download   what is on disk
//
// Written in portable SQL with RFC3339 timestamps so a move to Postgres is a
// driver swap. No provider-specific columns: anything a provider alone needs
// lives in that connector's own tables.
package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"shared/pgstore"
)

// Capability describes what a provider will serve for an episode.
type Capability string

const (
	// CapFull means the provider issues media for this episode.
	CapFull Capability = "full"
	// CapPartial means media exists but the provider withholds it (paywall).
	CapPartial Capability = "partial"
	// CapLocked means the provider refuses and no unlock path exists.
	CapLocked Capability = "locked"
)

const schema = `
CREATE TABLE IF NOT EXISTS series (
    series_id     TEXT PRIMARY KEY,
    provider      TEXT NOT NULL,
    title         TEXT NOT NULL DEFAULT '',
    cover         TEXT NOT NULL DEFAULT '',
    description   TEXT NOT NULL DEFAULT '',
    language      TEXT NOT NULL DEFAULT '',
    language_code TEXT NOT NULL DEFAULT '',
    edition       TEXT NOT NULL DEFAULT '',
    canonical_url TEXT NOT NULL DEFAULT '',
    episode_count INTEGER NOT NULL DEFAULT 0,
    tags           TEXT NOT NULL DEFAULT '',
    tags_en        TEXT NOT NULL DEFAULT '',
    genres         TEXT NOT NULL DEFAULT '',
    view_count     TEXT NOT NULL DEFAULT '',
    follow_count   TEXT NOT NULL DEFAULT '',
    original_language  TEXT NOT NULL DEFAULT '',
    audio_languages    TEXT NOT NULL DEFAULT '',
    dub_languages      TEXT NOT NULL DEFAULT '',
    subtitle_languages TEXT NOT NULL DEFAULT '',
    updated_at    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS episode (
    episode_id    TEXT PRIMARY KEY,
    series_id     TEXT NOT NULL REFERENCES series(series_id),
    provider      TEXT NOT NULL,
    ordinal       INTEGER NOT NULL,
    name          TEXT NOT NULL DEFAULT '',
    duration      INTEGER NOT NULL DEFAULT 0,
    capability    TEXT NOT NULL DEFAULT 'partial',
    entitlement_required INTEGER NOT NULL DEFAULT 0,
    reason        TEXT NOT NULL DEFAULT '',
    hero_url      TEXT NOT NULL DEFAULT '',
    checked_at    TEXT
);

CREATE INDEX IF NOT EXISTS episode_series_ordinal ON episode(series_id, ordinal);

CREATE TABLE IF NOT EXISTS media_url (
    episode_id  TEXT NOT NULL REFERENCES episode(episode_id),
    quality     INTEGER NOT NULL,
    url         TEXT NOT NULL,
    codec       TEXT NOT NULL DEFAULT '',
    kind        TEXT NOT NULL DEFAULT 'hls',
    verified_at TEXT,
    alive       INTEGER NOT NULL DEFAULT 1,
    PRIMARY KEY (episode_id, quality)
);

CREATE TABLE IF NOT EXISTS download (
    episode_id    TEXT PRIMARY KEY REFERENCES episode(episode_id),
    path          TEXT NOT NULL DEFAULT '',
    quality       INTEGER NOT NULL DEFAULT 0,
    bytes         INTEGER NOT NULL DEFAULT 0,
    downloaded_at TEXT
);
`

// DB wraps the handle.
type DB struct {
	sql *sql.DB
}

// Open opens (and migrates) a SQLite database at path, or connects to the
// PostgreSQL projection when dsn is a postgres:// URL.
func Open(dsn string) (*DB, error) {
	sqldb, err := pgstore.Open(dsn)
	if err != nil {
		return nil, err
	}
	// The SQLite file belongs to this process, so it is migrated here. The
	// PostgreSQL projection is SELECT-only for the connector and is built by
	// catalogsync; issuing DDL from a read-only role would fail.
	if !pgstore.IsPostgres(dsn) {
		if _, err := sqldb.Exec(schema); err != nil {
			sqldb.Close()
			return nil, fmt.Errorf("catalog: migrate: %w", err)
		}
		if err := migrate(sqldb); err != nil {
			sqldb.Close()
			return nil, err
		}
	}
	return &DB{sql: sqldb}, nil
}

// migrate adds columns introduced after a database was first created.
func migrate(db *sql.DB) error {
	added := []struct{ name, ddl string }{
		{"tags", "ALTER TABLE series ADD COLUMN tags TEXT NOT NULL DEFAULT ''"},
		{"tags_en", "ALTER TABLE series ADD COLUMN tags_en TEXT NOT NULL DEFAULT ''"},
		{"genres", "ALTER TABLE series ADD COLUMN genres TEXT NOT NULL DEFAULT ''"},
		{"view_count", "ALTER TABLE series ADD COLUMN view_count TEXT NOT NULL DEFAULT ''"},
		{"follow_count", "ALTER TABLE series ADD COLUMN follow_count TEXT NOT NULL DEFAULT ''"},
		{"original_language", "ALTER TABLE series ADD COLUMN original_language TEXT NOT NULL DEFAULT ''"},
		{"audio_languages", "ALTER TABLE series ADD COLUMN audio_languages TEXT NOT NULL DEFAULT ''"},
		{"dub_languages", "ALTER TABLE series ADD COLUMN dub_languages TEXT NOT NULL DEFAULT ''"},
		{"subtitle_languages", "ALTER TABLE series ADD COLUMN subtitle_languages TEXT NOT NULL DEFAULT ''"},
	}
	have := map[string]bool{}
	rows, err := db.Query(`SELECT name FROM pragma_table_info('series')`)
	if err != nil {
		return fmt.Errorf("catalog: migrate: %w", err)
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err == nil {
			have[n] = true
		}
	}
	rows.Close()
	for _, c := range added {
		if have[c.name] {
			continue
		}
		if _, err := db.Exec(c.ddl); err != nil {
			return fmt.Errorf("catalog: migrate %s: %w", c.name, err)
		}
	}
	episodeColumns := map[string]bool{}
	episodeRows, err := db.Query(`SELECT name FROM pragma_table_info('episode')`)
	if err != nil {
		return fmt.Errorf("catalog: inspect episode schema: %w", err)
	}
	for episodeRows.Next() {
		var name string
		if err := episodeRows.Scan(&name); err != nil {
			episodeRows.Close()
			return err
		}
		episodeColumns[name] = true
	}
	if err := episodeRows.Close(); err != nil {
		return err
	}
	if !episodeColumns["entitlement_required"] {
		if _, err := db.Exec(`ALTER TABLE episode ADD COLUMN entitlement_required INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("catalog: migrate entitlement coverage: %w", err)
		}
	}
	return nil
}

// Close releases the handle.
func (d *DB) Close() error { return d.sql.Close() }

// QualifyEpisodeIDs rewrites legacy chapter IDs to a series-qualified form.
// Some provider APIs number chapters from one for every title, while the
// catalogue requires episode_id to be unique across the provider database.
// The migration preserves availability and cached child rows when it moves an
// ID. Call it only for catalogues whose legacy IDs are known to be ordinals.
func (d *DB) QualifyEpisodeIDs(ctx context.Context, provider string) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT episode_id, series_id, ordinal, provider, name,
		duration, capability, entitlement_required, reason, hero_url, COALESCE(checked_at, '') FROM episode WHERE provider = ?`, provider)
	if err != nil {
		return err
	}
	type episodeRow struct {
		id, seriesID, provider, name, capability, reason, heroURL, checkedAt string
		ordinal, duration                                                    int
		entitlementRequired                                                  bool
	}
	var episodes []episodeRow
	for rows.Next() {
		var e episodeRow
		if err := rows.Scan(&e.id, &e.seriesID, &e.ordinal, &e.provider, &e.name,
			&e.duration, &e.capability, &e.entitlementRequired, &e.reason, &e.heroURL, &e.checkedAt); err != nil {
			rows.Close()
			return err
		}
		episodes = append(episodes, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, e := range episodes {
		id := fmt.Sprintf("%s:%d", e.seriesID, e.ordinal)
		if e.id == id {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO episode
			(episode_id, series_id, provider, ordinal, name, duration, capability, entitlement_required, reason, hero_url, checked_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(episode_id) DO NOTHING`,
			id, e.seriesID, e.provider, e.ordinal, e.name, e.duration, e.capability, e.entitlementRequired, e.reason, e.heroURL, e.checkedAt); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO media_url
			(episode_id, quality, url, codec, kind, verified_at, alive)
			SELECT ?, quality, url, codec, kind, verified_at, alive FROM media_url WHERE episode_id = ?`, id, e.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO download
			(episode_id, path, quality, bytes, downloaded_at)
			SELECT ?, path, quality, bytes, downloaded_at FROM download WHERE episode_id = ?`, id, e.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM media_url WHERE episode_id = ?`, e.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM download WHERE episode_id = ?`, e.id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM episode WHERE episode_id = ?`, e.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Series is a stored title.
type Series struct {
	SeriesID     string
	Provider     string
	Title        string
	Cover        string
	Description  string
	Language     string
	LanguageCode string
	Edition      string
	CanonicalURL string
	EpisodeCount int

	// Metadata reported by the provider. Track languages are only set when the
	// provider actually lists them; empty means "not reported", not "none".
	Tags              []string
	Genres            []string
	ViewCount         string
	FollowCount       string
	OriginalLanguage  string
	AudioLanguages    []string
	DubLanguages      []string
	SubtitleLanguages []string
}

type sqlExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// SaveDiscovery writes one complete observed series atomically. A failed episode
// or rendition write rolls back the metadata too, so readers never see a partial
// first import as a complete discovery. No existing episodes are deleted.
func (d *DB) SaveDiscovery(ctx context.Context, series Series, episodes []Episode, media map[string]MediaURL) error {
	if series.SeriesID == "" || series.Provider == "" || len(episodes) == 0 {
		return fmt.Errorf("invalid discovery")
	}
	seen := make(map[string]bool, len(episodes))
	for _, e := range episodes {
		if e.EpisodeID == "" || e.SeriesID != series.SeriesID || e.Provider != series.Provider || seen[e.EpisodeID] {
			return fmt.Errorf("invalid discovery episode")
		}
		seen[e.EpisodeID] = true
	}
	for id := range media {
		if !seen[id] {
			return fmt.Errorf("unknown discovery media episode")
		}
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveSeries(ctx, tx, series); err != nil {
		return err
	}
	for _, e := range episodes {
		if err := saveEpisode(ctx, tx, e); err != nil {
			return err
		}
		if m, ok := media[e.EpisodeID]; ok {
			if err := saveMediaURL(ctx, tx, e.EpisodeID, m); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Ping checks connectivity without returning connection details.
func (d *DB) Ping(ctx context.Context) error { return d.sql.PingContext(ctx) }

// SaveSeries upserts metadata.
func (d *DB) SaveSeries(ctx context.Context, s Series) error { return saveSeries(ctx, d.sql, s) }

func saveSeries(ctx context.Context, exec sqlExecutor, s Series) error {
	_, err := exec.ExecContext(ctx, `
        INSERT INTO series (series_id, provider, title, cover, description, language,
                            language_code, edition, canonical_url, episode_count,
                            tags, tags_en, genres, view_count, follow_count,
                            original_language, audio_languages, dub_languages,
                            subtitle_languages, updated_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(series_id) DO UPDATE SET
            provider=excluded.provider, title=excluded.title, cover=excluded.cover,
            description=excluded.description, language=excluded.language,
            language_code=excluded.language_code, edition=excluded.edition,
            canonical_url=excluded.canonical_url, episode_count=excluded.episode_count,
            tags=excluded.tags, tags_en=excluded.tags_en, genres=excluded.genres,
            view_count=excluded.view_count, follow_count=excluded.follow_count,
            original_language=excluded.original_language,
            audio_languages=excluded.audio_languages, dub_languages=excluded.dub_languages,
            subtitle_languages=excluded.subtitle_languages,
            updated_at=excluded.updated_at`,
		s.SeriesID, s.Provider, s.Title, s.Cover, s.Description, s.Language,
		s.LanguageCode, s.Edition, s.CanonicalURL, s.EpisodeCount,
		strings.Join(s.Tags, ","), strings.Join(s.Tags, ","), strings.Join(s.Genres, ","),
		s.ViewCount, s.FollowCount, s.OriginalLanguage,
		strings.Join(s.AudioLanguages, ","), strings.Join(s.DubLanguages, ","),
		strings.Join(s.SubtitleLanguages, ","), ts(time.Now()))
	return err
}

// SeriesIDs lists every stored series id.
func (d *DB) SeriesIDs(ctx context.Context) ([]string, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT series_id FROM series ORDER BY series_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// GetSeries returns one title.
func (d *DB) GetSeries(ctx context.Context, seriesID string) (*Series, error) {
	row := d.sql.QueryRowContext(ctx, `
        SELECT series_id, provider, title, cover, description, language,
               language_code, edition, canonical_url, episode_count,
               tags, genres, view_count, follow_count, original_language,
               audio_languages, dub_languages, subtitle_languages
        FROM series WHERE series_id = ?`, seriesID)
	var s Series
	var tags, genres, audio, dub, subs string
	if err := row.Scan(&s.SeriesID, &s.Provider, &s.Title, &s.Cover, &s.Description,
		&s.Language, &s.LanguageCode, &s.Edition, &s.CanonicalURL, &s.EpisodeCount,
		&tags, &genres, &s.ViewCount, &s.FollowCount, &s.OriginalLanguage,
		&audio, &dub, &subs); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	s.Tags = splitCSV(tags)
	s.Genres = splitCSV(genres)
	s.AudioLanguages = splitCSV(audio)
	s.DubLanguages = splitCSV(dub)
	s.SubtitleLanguages = splitCSV(subs)
	return &s, nil
}

func splitCSV(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// Episode is a stored chapter.
type Episode struct {
	EpisodeID  string
	SeriesID   string
	Provider   string
	Ordinal    int
	Name       string
	Duration   int
	Capability Capability
	// EntitlementRequired means the provider marks the episode as paywalled or
	// membership-gated while still identifying it as an entitled source.
	EntitlementRequired bool
	Reason              string
	HeroURL             string
}

// SaveEpisode upserts one chapter.
func (d *DB) SaveEpisode(ctx context.Context, e Episode) error { return saveEpisode(ctx, d.sql, e) }

func saveEpisode(ctx context.Context, exec sqlExecutor, e Episode) error {
	if e.Capability == "" {
		e.Capability = CapPartial
	}
	result, err := exec.ExecContext(ctx, `
		INSERT INTO episode (episode_id, series_id, provider, ordinal, name, duration,
		                     capability, entitlement_required, reason, hero_url, checked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(episode_id) DO UPDATE SET
            ordinal=excluded.ordinal, name=excluded.name, duration=excluded.duration,
		    capability=excluded.capability, entitlement_required=excluded.entitlement_required, reason=excluded.reason,
            hero_url=excluded.hero_url, checked_at=excluded.checked_at
        WHERE episode.series_id=excluded.series_id AND episode.provider=excluded.provider`,
		e.EpisodeID, e.SeriesID, e.Provider, e.Ordinal, e.Name, e.Duration,
		string(e.Capability), e.EntitlementRequired, e.Reason, e.HeroURL, ts(time.Now()))
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("episode identity conflict")
	}
	return nil
}

// Episodes returns a series' chapters ordered by ordinal.
func (d *DB) Episodes(ctx context.Context, seriesID string) ([]Episode, error) {
	rows, err := d.sql.QueryContext(ctx, `
		SELECT episode_id, series_id, provider, ordinal, name, duration, capability, entitlement_required, reason, hero_url
        FROM episode WHERE series_id = ? ORDER BY ordinal`, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Episode
	for rows.Next() {
		var e Episode
		var cap string
		if err := rows.Scan(&e.EpisodeID, &e.SeriesID, &e.Provider, &e.Ordinal,
			&e.Name, &e.Duration, &cap, &e.EntitlementRequired, &e.Reason, &e.HeroURL); err != nil {
			return nil, err
		}
		e.Capability = Capability(cap)
		out = append(out, e)
	}
	return out, rows.Err()
}

// EpisodeByID returns one chapter.
func (d *DB) EpisodeByID(ctx context.Context, episodeID string) (*Episode, error) {
	row := d.sql.QueryRowContext(ctx, `
		SELECT episode_id, series_id, provider, ordinal, name, duration, capability, entitlement_required, reason, hero_url
        FROM episode WHERE episode_id = ?`, episodeID)
	var e Episode
	var cap string
	if err := row.Scan(&e.EpisodeID, &e.SeriesID, &e.Provider, &e.Ordinal,
		&e.Name, &e.Duration, &cap, &e.EntitlementRequired, &e.Reason, &e.HeroURL); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	e.Capability = Capability(cap)
	return &e, nil
}

// SetCapability records an episode's availability.
func (d *DB) SetCapability(ctx context.Context, episodeID string, cap Capability, reason string) error {
	_, err := d.sql.ExecContext(ctx, `
        UPDATE episode SET capability = ?, reason = ?, checked_at = ? WHERE episode_id = ?`,
		string(cap), reason, ts(time.Now()), episodeID)
	return err
}

// SetHeroURL stores the master playlist for an episode.
func (d *DB) SetHeroURL(ctx context.Context, episodeID, url string) error {
	_, err := d.sql.ExecContext(ctx, `
        UPDATE episode SET hero_url = ?, checked_at = ? WHERE episode_id = ?`,
		url, ts(time.Now()), episodeID)
	return err
}

// --- media cache ---

// MediaURL is one cached rendition.
type MediaURL struct {
	Quality int
	URL     string
	Codec   string
	Kind    string
}

// SaveMediaURL caches a rendition.
func (d *DB) SaveMediaURL(ctx context.Context, episodeID string, m MediaURL) error {
	return saveMediaURL(ctx, d.sql, episodeID, m)
}

func saveMediaURL(ctx context.Context, exec sqlExecutor, episodeID string, m MediaURL) error {
	if m.Kind == "" {
		m.Kind = "hls"
	}
	_, err := exec.ExecContext(ctx, `
        INSERT INTO media_url (episode_id, quality, url, codec, kind, verified_at, alive)
        VALUES (?, ?, ?, ?, ?, ?, 1)
        ON CONFLICT(episode_id, quality) DO UPDATE SET
            url=excluded.url, codec=excluded.codec, kind=excluded.kind,
            verified_at=excluded.verified_at, alive=1`,
		episodeID, m.Quality, m.URL, m.Codec, m.Kind, ts(time.Now()))
	return err
}

// MediaURLs returns cached renditions, highest quality first.
func (d *DB) MediaURLs(ctx context.Context, episodeID string) ([]MediaURL, error) {
	rows, err := d.sql.QueryContext(ctx, `
        SELECT quality, url, codec, kind FROM media_url
        WHERE episode_id = ? AND alive = 1 ORDER BY quality DESC`, episodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MediaURL
	for rows.Next() {
		var m MediaURL
		if err := rows.Scan(&m.Quality, &m.URL, &m.Codec, &m.Kind); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// --- downloads ---

// SaveDownload records a completed file.
func (d *DB) SaveDownload(ctx context.Context, episodeID, path string, quality int, size int64) error {
	_, err := d.sql.ExecContext(ctx, `
        INSERT INTO download (episode_id, path, quality, bytes, downloaded_at)
        VALUES (?, ?, ?, ?, ?)
        ON CONFLICT(episode_id) DO UPDATE SET
            path=excluded.path, quality=excluded.quality,
            bytes=excluded.bytes, downloaded_at=excluded.downloaded_at`,
		episodeID, path, quality, size, ts(time.Now()))
	return err
}

// SeriesSummary is one catalogue row with resolved coverage counts.
type SeriesSummary struct {
	Series     Series
	Total      int
	Playable   int
	Downloaded int
}

// ListSeries returns ingested series, newest first, with coverage counts.
func (d *DB) ListSeries(ctx context.Context, limit int) ([]SeriesSummary, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := d.sql.QueryContext(ctx, `
        SELECT s.series_id, s.provider, s.title, s.cover, s.description, s.language,
               s.language_code, s.edition, s.canonical_url, s.episode_count,
               (SELECT COUNT(1) FROM episode e WHERE e.series_id = s.series_id) AS total,
               (SELECT COUNT(1) FROM episode e WHERE e.series_id = s.series_id AND e.capability = 'full') AS playable
        FROM series s
        ORDER BY s.updated_at DESC
        LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SeriesSummary
	for rows.Next() {
		var s SeriesSummary
		if err := rows.Scan(&s.Series.SeriesID, &s.Series.Provider, &s.Series.Title,
			&s.Series.Cover, &s.Series.Description, &s.Series.Language,
			&s.Series.LanguageCode, &s.Series.Edition, &s.Series.CanonicalURL,
			&s.Series.EpisodeCount, &s.Total, &s.Playable); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Stats summarises a series.
func (d *DB) Stats(ctx context.Context, seriesID string) (total, playable, downloaded int, err error) {
	if err = d.sql.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM episode WHERE series_id = ?`, seriesID).Scan(&total); err != nil {
		return
	}
	if err = d.sql.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM episode WHERE series_id = ? AND capability = 'full'`,
		seriesID).Scan(&playable); err != nil {
		return
	}
	err = d.sql.QueryRowContext(ctx, `
        SELECT COUNT(1) FROM download d JOIN episode e ON e.episode_id = d.episode_id
        WHERE e.series_id = ? AND d.path <> ''`, seriesID).Scan(&downloaded)
	return
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Totals reports catalogue-wide counts, for import progress and operator
// summaries. Series is the number of distinct titles, not feed entries.
func (d *DB) Totals(ctx context.Context) (series, episodes, playable int, err error) {
	if err = d.sql.QueryRowContext(ctx, `SELECT COUNT(1) FROM series`).Scan(&series); err != nil {
		return
	}
	if err = d.sql.QueryRowContext(ctx, `SELECT COUNT(1) FROM episode`).Scan(&episodes); err != nil {
		return
	}
	err = d.sql.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM episode WHERE capability = 'full'`).Scan(&playable)
	return
}
