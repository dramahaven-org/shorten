// Command catalogsync publishes a local SQLite catalogue to a PostgreSQL
// projection consumed by the self-hosted connectors.
//
// Local scrapers, importers and probing CLIs can keep using SQLite. This
// command copies the public catalogue projection; production discovery writers
// are separate and use restricted credentials.
//
//	# create the schema and load every table
//	catalogsync -source ..\..\data\dramabox.db -provider dramabox
//
//	# inspect what would happen without writing
//	catalogsync -source ..\..\data\dramabox.db -provider dramabox -dry-run
//
// Two tables are deliberately never copied:
//
//	account   live ReelShort session tokens; they must not leave this machine
//	download  absolute paths on the owner's PC; the table is created empty so
//	          read-only stats queries still work
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"
)

// neverCopied holds material that must not reach a hosted database.
var neverCopied = map[string]bool{"account": true}

// emptyTables are created so read queries succeed but carry no rows.
var emptyTables = map[string]bool{"download": true}

func main() {
	source := flag.String("source", "", "SQLite catalogue to read (required)")
	target := flag.String("target", os.Getenv("DATABASE_URL"), "PostgreSQL DSN (defaults to DATABASE_URL)")
	provider := flag.String("provider", "catalogue", "label used in log lines")
	dryRun := flag.Bool("dry-run", false, "print the plan without writing")
	allowExisting := flag.Bool("allow-existing-target-overwrite", false, "allow legacy SQLite data to overwrite an existing populated Postgres catalogue")
	flag.Parse()

	log := func(format string, args ...any) {
		fmt.Fprintf(os.Stdout, "["+*provider+"] "+format+"\n", args...)
	}

	if *source == "" {
		fail("missing -source")
	}
	if *target == "" {
		fail("missing -target (or DATABASE_URL)")
	}
	if !strings.HasPrefix(*target, "postgres://") && !strings.HasPrefix(*target, "postgresql://") {
		fail("target must be a postgres:// URL")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	lit, err := sql.Open("sqlite", "file:"+url.PathEscape(*source)+"?mode=ro&_pragma=busy_timeout(10000)")
	if err != nil {
		fail("open sqlite: %v", err)
	}
	defer lit.Close()

	tables, err := listTables(ctx, lit)
	if err != nil {
		fail("read sqlite schema: %v", err)
	}
	if len(tables) == 0 {
		fail("no tables found in %s", *source)
	}

	conn, err := pgx.Connect(ctx, *target)
	if err != nil {
		fail("connect postgres: %v", err)
	}
	defer conn.Close(ctx)
	// After moving the authoritative catalogue to Postgres, a previously saved
	// SQLite snapshot can be older than live discoveries. Never silently replace
	// existing hosted rows. Inspect every target before writing any table.
	populated, err := populatedTargets(ctx, conn, tables)
	if err != nil {
		fail("inspect target: %v", err)
	}
	if len(populated) > 0 {
		log("existing populated target tables: %s", strings.Join(populated, ", "))
		if !*dryRun && !*allowExisting {
			fail("refusing legacy overwrite of populated Postgres catalogue; inspect carefully or explicitly pass -allow-existing-target-overwrite")
		}
	}

	for _, table := range tables {
		cols, err := columns(ctx, lit, table)
		if err != nil {
			fail("%s: read columns: %v", table, err)
		}
		if neverCopied[table] {
			log("%s: skipped (holds credentials; never leaves this machine)", table)
			continue
		}
		ddl := createTableSQL(table, cols)
		if *dryRun {
			log("would create %s (%d columns, pk=%v)", table, len(cols), primaryKey(cols))
			continue
		}
		if _, err := conn.Exec(ctx, ddl); err != nil {
			fail("%s: create: %v", table, err)
		}
		if err := ensureColumns(ctx, conn, table, cols); err != nil {
			fail("%s: reconcile columns: %v", table, err)
		}
		if emptyTables[table] {
			log("%s: created, no rows by design", table)
			continue
		}
		n, err := copyTable(ctx, lit, conn, table, cols)
		if err != nil {
			fail("%s: copy: %v", table, err)
		}
		log("%s: %d rows", table, n)
	}

	if *dryRun {
		return
	}
	if err := verify(ctx, conn, tables); err != nil {
		fail("verify: %v", err)
	}
	log("sync complete")
}

type targetQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func populatedTargets(ctx context.Context, conn targetQuerier, tables []string) ([]string, error) {
	var populated []string
	for _, table := range tables {
		if neverCopied[table] || emptyTables[table] {
			continue
		}
		var exists bool
		if err := conn.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", "public."+quoteIdent(table)).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		var hasRows bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM public."+quoteIdent(table)+" LIMIT 1)").Scan(&hasRows); err != nil {
			return nil, err
		}
		if hasRows {
			populated = append(populated, table)
		}
	}
	return populated, nil
}

// listTables returns the user tables in stable order, dropping SQLite's own.
func listTables(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

type column struct {
	Name    string
	SQLType string
	PK      int
}

func columns(ctx context.Context, db *sql.DB, table string) ([]column, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(`+quoteLiteral(table)+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []column
	for rows.Next() {
		var (
			cid       int
			name      string
			declared  string
			notNull   int
			defaultV  any
			pkOrdinal int
		)
		if err := rows.Scan(&cid, &name, &declared, &notNull, &defaultV, &pkOrdinal); err != nil {
			return nil, err
		}
		out = append(out, column{Name: name, SQLType: postgresType(declared), PK: pkOrdinal})
	}
	return out, rows.Err()
}

// postgresType maps SQLite's declared affinity onto a concrete PostgreSQL type.
func postgresType(declared string) string {
	up := strings.ToUpper(declared)
	switch {
	case strings.Contains(up, "INT"):
		return "bigint"
	case strings.Contains(up, "REAL"), strings.Contains(up, "FLOA"), strings.Contains(up, "DOUB"), strings.Contains(up, "NUM"):
		return "double precision"
	case strings.Contains(up, "BLOB"):
		return "bytea"
	default:
		return "text"
	}
}

func primaryKey(cols []column) []string {
	type scored struct {
		name string
		ord  int
	}
	var pk []scored
	for _, c := range cols {
		if c.PK > 0 {
			pk = append(pk, scored{c.Name, c.PK})
		}
	}
	sort.Slice(pk, func(i, j int) bool { return pk[i].ord < pk[j].ord })
	out := make([]string, len(pk))
	for i, c := range pk {
		out[i] = c.name
	}
	return out
}

// ensureColumns adds source columns that a pre-existing target table lacks.
// CREATE TABLE IF NOT EXISTS leaves an older projection untouched, so an
// upgraded connector would otherwise read a column the hosted table never got.
func ensureColumns(ctx context.Context, conn *pgx.Conn, table string, cols []column) error {
	rows, err := conn.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1`, table)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range cols {
		if have[c.Name] {
			continue
		}
		def := ""
		if c.SQLType == "bigint" || c.SQLType == "double precision" {
			def = " DEFAULT 0"
		}
		if _, err := conn.Exec(ctx, "ALTER TABLE "+quoteIdent(table)+" ADD COLUMN "+quoteIdent(c.Name)+" "+c.SQLType+def); err != nil {
			return err
		}
	}
	return nil
}

func createTableSQL(table string, cols []column) string {
	var b strings.Builder
	b.WriteString("CREATE TABLE IF NOT EXISTS " + quoteIdent(table) + " (\n")
	for i, c := range cols {
		b.WriteString("    " + quoteIdent(c.Name) + " " + c.SQLType)
		if i < len(cols)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	if pk := primaryKey(cols); len(pk) > 0 {
		quoted := make([]string, len(pk))
		for i, name := range pk {
			quoted[i] = quoteIdent(name)
		}
		b.WriteString("    ,PRIMARY KEY (" + strings.Join(quoted, ", ") + ")\n")
	}
	b.WriteString(")")
	return b.String()
}

// copyTable streams rows through a temporary staging table so the round trip
// is a handful of statements rather than one per row.
func copyTable(ctx context.Context, lit *sql.DB, conn *pgx.Conn, table string, cols []column) (int64, error) {
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}

	rows, err := lit.QueryContext(ctx, "SELECT "+quoteList(names)+" FROM "+quoteIdent(table))
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	stage := "stage_" + table
	// LIKE with WHERE false copies the column list and types, not the
	// constraints, which keeps a nullable source column nullable here too.
	if _, err := tx.Exec(ctx, "CREATE TEMP TABLE "+quoteIdent(stage)+" ON COMMIT DROP AS SELECT * FROM "+quoteIdent(table)+" WHERE false"); err != nil {
		return 0, err
	}

	values := make([]any, len(cols))
	holders := make([]any, len(cols))
	for i := range holders {
		holders[i] = &values[i]
	}
	src := &rowSource{rows: rows, values: values, holders: holders}

	n, err := tx.CopyFrom(ctx, pgx.Identifier{"pg_temp", stage}, names, src)
	if err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, stmt := range mergeSQL(table, cols, stage) {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return n, nil
}

// mergeSQL upserts on the primary key, or replaces the table when there is
// none. Statements are returned separately: pgx's extended protocol runs one
// statement per call.
func mergeSQL(table string, cols []column, stage string) []string {
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}
	list := quoteList(names)
	insert := "INSERT INTO " + quoteIdent(table) + " (" + list + ") SELECT " + list + " FROM " + quoteIdent(stage)
	pk := primaryKey(cols)
	if len(pk) == 0 {
		return []string{"TRUNCATE " + quoteIdent(table), insert}
	}
	var updates []string
	for _, c := range cols {
		if c.PK > 0 {
			continue
		}
		updates = append(updates, quoteIdent(c.Name)+"=EXCLUDED."+quoteIdent(c.Name))
	}
	if len(updates) == 0 {
		return []string{insert + " ON CONFLICT DO NOTHING"}
	}
	quotedPK := make([]string, len(pk))
	for i, name := range pk {
		quotedPK[i] = quoteIdent(name)
	}
	return []string{insert + " ON CONFLICT (" + strings.Join(quotedPK, ", ") + ") DO UPDATE SET " + strings.Join(updates, ", ")}
}

type rowSource struct {
	rows    *sql.Rows
	values  []any
	holders []any
	err     error
}

func (s *rowSource) Next() bool {
	if !s.rows.Next() {
		return false
	}
	for i := range s.values {
		s.values[i] = nil
	}
	if err := s.rows.Scan(s.holders...); err != nil {
		s.err = err
		return false
	}
	// The SQLite driver hands back []byte for text; pgx wants a real string.
	for i, v := range s.values {
		if b, ok := v.([]byte); ok {
			s.values[i] = string(b)
		}
	}
	return true
}

func (s *rowSource) Values() ([]any, error) { return s.values, nil }

func (s *rowSource) Err() error {
	if s.err != nil {
		return s.err
	}
	return s.rows.Err()
}

func verify(ctx context.Context, conn *pgx.Conn, tables []string) error {
	for _, table := range tables {
		if neverCopied[table] {
			fmt.Fprintf(os.Stdout, "  verify %-10s skipped (not hosted)\n", table)
			continue
		}
		var n int64
		if err := conn.QueryRow(ctx, "SELECT COUNT(*) FROM "+quoteIdent(table)).Scan(&n); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
		fmt.Fprintf(os.Stdout, "  verify %-10s %d rows\n", table, n)
	}
	return nil
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func quoteList(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = quoteIdent(n)
	}
	return strings.Join(out, ",")
}

func quoteLiteral(s string) string { return `'` + strings.ReplaceAll(s, `'`, `''`) + `'` }

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "catalogsync: "+format+"\n", args...)
	os.Exit(1)
}
