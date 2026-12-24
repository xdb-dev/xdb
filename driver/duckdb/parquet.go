package duckdb

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Execer runs a statement. A *[sql.DB] (from [Driver.DB]), a *[sql.Conn],
// and a *[sql.Tx] implement it.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ExportParquet writes source to the Parquet file at path and replaces an
// existing file. source is a table name or a SELECT query. The query runs as
// is, so do not build it from untrusted input.
func ExportParquet(ctx context.Context, db Execer, source, path string) error {
	source = strings.TrimRight(source, "; \t\r\n")
	if strings.TrimSpace(source) == "" {
		return invalidArgument("duckdb: export needs a table or a query")
	}
	if path == "" {
		return invalidArgument("duckdb: export needs a file path")
	}

	if identifier.MatchString(source) {
		source = `SELECT * FROM "` + source + `"`
	}
	stmt := "COPY (" + source + "\n) TO " + quoteLiteral(path) + " (FORMAT PARQUET)"
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("duckdb: export %s: %w", path, err)
	}
	return nil
}

// AttachSQLite attaches the SQLite database file at path read-only under
// alias, so that a query can read <alias>.<table> next to the tables of db.
// The attachment lasts until DETACH or until the database closes.
//
// It needs the DuckDB sqlite extension. When the extension is not installed,
// DuckDB downloads it, which needs network access once per DuckDB version.
func AttachSQLite(ctx context.Context, db Execer, path, alias string) error {
	if path == "" {
		return invalidArgument("duckdb: attach needs a file path")
	}
	if !identifier.MatchString(alias) {
		return invalidArgument("duckdb: invalid alias %q", alias)
	}

	// DuckDB attaches a missing file without an error.
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("duckdb: attach: %w", err)
	}

	if _, err := db.ExecContext(ctx, "LOAD sqlite"); err != nil {
		if _, err := db.ExecContext(ctx, "INSTALL sqlite"); err != nil {
			return fmt.Errorf("duckdb: install the sqlite extension: %w", err)
		}
		if _, err := db.ExecContext(ctx, "LOAD sqlite"); err != nil {
			return fmt.Errorf("duckdb: load the sqlite extension: %w", err)
		}
	}

	stmt := "ATTACH " + quoteLiteral(path) + ` AS "` + alias + `" (TYPE SQLITE, READ_ONLY)`
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("duckdb: attach %s: %w", path, err)
	}
	return nil
}
