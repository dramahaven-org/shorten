// Package pgstore lets the connectors run on SQLite locally and PostgreSQL in
// production from the same query code.
//
// The catalogue SQL is written once with "?" placeholders. SQLite understands
// those directly; PostgreSQL needs "$1".."$n". Open registers a driver wrapper
// that rewrites placeholders on the way to pgx, so the repository layer does
// not care which backend it is talking to.
package pgstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

const driverName = "pgx-rebind"

var registerOnce sync.Once

// IsPostgres reports whether dsn addresses a PostgreSQL server rather than a
// SQLite file. PostgreSQL URLs and libpq keyword strings are both accepted.
func IsPostgres(dsn string) bool {
	s := strings.ToLower(strings.TrimSpace(dsn))
	for _, prefix := range []string{"postgres://", "postgresql://", "host=", "dbname="} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// Open returns a handle for either backend.
//
// PostgreSQL gets a real pool. SQLite stays limited to one connection because
// modernc's driver serialises access anyway; a larger pool only produces
// "database is locked" retries.
func Open(dsn string) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errEmptyDSN{}
	}
	if IsPostgres(dsn) {
		registerOnce.Do(func() {
			sql.Register(driverName, &rebindDriver{base: stdlib.GetDefaultDriver()})
		})
		db, err := sql.Open(driverName, dsn)
		if err != nil {
			return nil, err
		}
		// The hosted admin renders an overview by fanning out several bounded
		// count queries, and discovery keeps writing in the background. A pool of
		// eight was exhausted by that combination, which surfaced as intermittent
		// 503s on /v1/dramas. Twenty-four keeps both paths served; the server's
		// max_connections is 100 and each connector process owns its own pool.
		db.SetMaxOpenConns(24)
		db.SetMaxIdleConns(12)
		db.SetConnMaxIdleTime(5 * time.Minute)
		db.SetConnMaxLifetime(30 * time.Minute)
		return db, nil
	}
	if dsn != ":memory:" {
		if dir := filepath.Dir(dsn); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
		}
	}
	db, err := sql.Open("sqlite", sqliteDSN(dsn))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

type errEmptyDSN struct{}

func (errEmptyDSN) Error() string { return "pgstore: empty connection string" }

// sqliteDSN keeps WAL for concurrent readers and a busy timeout so a slow
// writer does not surface as a random test failure.
func sqliteDSN(path string) string {
	if path == ":memory:" {
		return path
	}
	return "file:" + url.PathEscape(path) +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)"
}

// rebind rewrites "?" placeholders as "$1".."$n".
//
// Question marks inside single-quoted literals are left alone, so
// "WHERE note = '?'" keeps working.
func rebind(query string) string {
	if !strings.ContainsRune(query, '?') {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 8)
	quoted := false
	n := 0
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch {
		case c == '\'':
			quoted = !quoted
			b.WriteByte(c)
		case c == '?' && !quoted:
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// rebindDriver wraps a driver so every statement and query is rewritten before
// it reaches the server.
type rebindDriver struct{ base driver.Driver }

func (d *rebindDriver) Open(name string) (driver.Conn, error) {
	c, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &rebindConn{Conn: c}, nil
}

func (d *rebindDriver) OpenConnector(name string) (driver.Connector, error) {
	if dc, ok := d.base.(driver.DriverContext); ok {
		base, err := dc.OpenConnector(name)
		if err != nil {
			return nil, err
		}
		return &rebindConnector{base: base}, nil
	}
	return &rebindConnector{base: &dsnConnector{name: name, drv: d}}, nil
}

type dsnConnector struct {
	name string
	drv  driver.Driver
}

func (c *dsnConnector) Connect(context.Context) (driver.Conn, error) { return c.drv.Open(c.name) }
func (c *dsnConnector) Driver() driver.Driver                        { return c.drv }

type rebindConnector struct{ base driver.Connector }

func (c *rebindConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &rebindConn{Conn: conn}, nil
}

// Driver returns the underlying driver so callers can still recognise pgx
// (catalogapi uses this to pick dialect-specific SQL).
func (c *rebindConnector) Driver() driver.Driver { return c.base.Driver() }

type rebindConn struct{ driver.Conn }

func (c *rebindConn) Prepare(query string) (driver.Stmt, error) {
	return c.Conn.Prepare(rebind(query))
}

func (c *rebindConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, rebind(query))
	}
	return c.Prepare(query)
}

func (c *rebindConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if e, ok := c.Conn.(driver.ExecerContext); ok {
		return e.ExecContext(ctx, rebind(query), args)
	}
	return nil, driver.ErrSkip
}

func (c *rebindConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := c.Conn.(driver.QueryerContext); ok {
		return q.QueryContext(ctx, rebind(query), args)
	}
	return nil, driver.ErrSkip
}

func (c *rebindConn) Begin() (driver.Tx, error) {
	t, err := c.Conn.Begin()
	if err != nil {
		return nil, err
	}
	return &rebindTx{Tx: t}, nil
}

func (c *rebindConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		t, err := b.BeginTx(ctx, opts)
		if err != nil {
			return nil, err
		}
		return &rebindTx{Tx: t}, nil
	}
	return nil, driver.ErrSkip
}

func (c *rebindConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *rebindConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *rebindConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

type rebindTx struct{ driver.Tx }

func (t *rebindTx) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if e, ok := t.Tx.(driver.ExecerContext); ok {
		return e.ExecContext(ctx, rebind(query), args)
	}
	return nil, driver.ErrSkip
}

func (t *rebindTx) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := t.Tx.(driver.QueryerContext); ok {
		return q.QueryContext(ctx, rebind(query), args)
	}
	return nil, driver.ErrSkip
}

func (t *rebindTx) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if p, ok := t.Tx.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, rebind(query))
	}
	return nil, driver.ErrSkip
}

// Backend names the storage in use, for log lines that must not echo a DSN
// containing credentials.
func Backend(dsn string) string {
	if IsPostgres(dsn) {
		return "postgres"
	}
	return "sqlite"
}
