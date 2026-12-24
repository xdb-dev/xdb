package duckdb_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/duckdb"
)

func openNotes(t *testing.T) *sql.DB {
	t.Helper()
	ctx := t.Context()

	store, drv := openStore(t, t.TempDir())
	require.NoError(t, store.Define(ctx, xdb.Schema("notes", xdb.Field("n", xdb.Int))))
	_, err := store.PutMany(ctx, noteRecords(t, 10))
	require.NoError(t, err)

	db, err := drv.DB(ctx, "")
	require.NoError(t, err)
	return db
}

func TestExportParquet(t *testing.T) {
	ctx := t.Context()
	db := openNotes(t)

	cases := []struct {
		name   string
		source string
		sum    int64
	}{
		{"table", "notes", 45},
		{"query", "SELECT n FROM notes WHERE n >= 8;", 17},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "it's.parquet")
			require.NoError(t, duckdb.ExportParquet(ctx, db, tc.source, path))

			var sum int64
			err := db.QueryRowContext(ctx, "SELECT sum(n)::BIGINT FROM read_parquet($1)", path).Scan(&sum)
			require.NoError(t, err)
			assert.Equal(t, tc.sum, sum)
		})
	}

	t.Run("invalid arguments", func(t *testing.T) {
		require.ErrorIs(t, duckdb.ExportParquet(ctx, db, " ", "x.parquet"), xdb.ErrInvalidArgument)
		require.ErrorIs(t, duckdb.ExportParquet(ctx, db, "notes", ""), xdb.ErrInvalidArgument)
	})
	t.Run("missing table", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "x.parquet")
		require.Error(t, duckdb.ExportParquet(ctx, db, "nope", path))
		assert.NoFileExists(t, path)
	})
}

func TestAttachSQLite(t *testing.T) {
	ctx := t.Context()
	db := openNotes(t)

	require.ErrorIs(t, duckdb.AttachSQLite(ctx, db, "hot.db", "bad name"), xdb.ErrInvalidArgument)
	require.ErrorIs(t, duckdb.AttachSQLite(ctx, db, "", "hot"), xdb.ErrInvalidArgument)

	if _, err := db.ExecContext(ctx, "INSTALL sqlite"); err != nil {
		t.Skipf("the DuckDB sqlite extension is not available: %v", err)
	}

	path := filepath.Join(t.TempDir(), "hot.db")
	for _, stmt := range []string{
		"LOAD sqlite",
		"ATTACH '" + path + "' AS seed (TYPE SQLITE)",
		"CREATE TABLE seed.notes (id TEXT, n BIGINT)",
		"INSERT INTO seed.notes VALUES ('hot', 100)",
		"DETACH seed",
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	require.NoError(t, duckdb.AttachSQLite(ctx, db, path, "hot"))

	var sum int64
	const query = "SELECT sum(n)::BIGINT FROM (SELECT n FROM notes UNION ALL SELECT n FROM hot.notes)"
	require.NoError(t, db.QueryRowContext(ctx, query).Scan(&sum))
	assert.Equal(t, int64(145), sum)

	_, err := db.ExecContext(ctx, "INSERT INTO hot.notes VALUES ('x', 1)")
	require.Error(t, err)

	missing := filepath.Join(t.TempDir(), "missing.db")
	require.Error(t, duckdb.AttachSQLite(ctx, db, missing, "missing"))
	assert.NoFileExists(t, missing)
}
