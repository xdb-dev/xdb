package duckdb_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/duckdb"
)

// pathsRollup is an on_compact rollup of [thingsLog].
func pathsRollup() xdb.SchemaOption {
	return xdb.Rollup("paths", xdb.RollupOnCompact, xdb.Group("path"), xdb.Metrics(xdb.CountAll("n")))
}

func parquetRows(t *testing.T, drv *duckdb.Driver, path string) []string {
	t.Helper()
	return queryStrings(t, drv, "SELECT seq || ' ' || path FROM read_parquet('"+path+"')")
}

func TestCompactRollups(t *testing.T) {
	const rollup = "SELECT path || ' ' || n FROM things_rollup_paths ORDER BY 1"
	for name, opts := range map[string][]xdb.SchemaOption{
		"plain":       {pathsRollup()},
		"partitioned": {pathsRollup(), xdb.PartitionBy("_ts", xdb.Day)},
	} {
		t.Run(name, func(t *testing.T) {
			store, drv, now := openLog(t, thingsLog(opts...))
			appendThing(t, store, "/a")
			*now = now.AddDate(0, 0, 1)
			appendThing(t, store, "/a")
			assert.Empty(t, queryStrings(t, drv, rollup))

			for range 2 {
				res, err := store.Compact(t.Context(), thingsURI)
				require.NoError(t, err)
				assert.Equal(t, xdb.CompactResult{RollupsUpdated: 1}, res)
				assert.Equal(t, []string{"/a 2"}, queryStrings(t, drv, rollup))
			}
		})
	}
}

func TestCompactToParquet(t *testing.T) {
	day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		opts  []xdb.SchemaOption
		args  []xdb.CompactOption
		files map[string][]string
		rows  int64
	}{
		{
			name:  "plain log",
			files: map[string][]string{"all": {"1 /a", "2 /b", "3 /c"}},
			rows:  3,
		},
		{
			name:  "plain log before a time",
			args:  []xdb.CompactOption{xdb.BeforeTime(day)},
			files: map[string][]string{"all": {"1 /a"}},
			rows:  1,
		},
		{
			name: "daily partitions",
			opts: []xdb.SchemaOption{xdb.PartitionBy("_ts", xdb.Day)},
			files: map[string][]string{
				"dt=2026_01_01": {"1 /a"},
				"dt=2026_01_02": {"2 /b", "3 /c"},
			},
			rows: 3,
		},
		{
			name:  "monthly partition before a time",
			opts:  []xdb.SchemaOption{xdb.PartitionBy("_ts", xdb.Month)},
			args:  []xdb.CompactOption{xdb.BeforeTime(day)},
			files: map[string][]string{"dt=2026_01": {"1 /a"}},
			rows:  1,
		},
		{
			name: "no matching rows",
			args: []xdb.CompactOption{xdb.BeforeTime(day.AddDate(-1, 0, 0))},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, drv, now := openLog(t, thingsLog(tc.opts...))
			appendThing(t, store, "/a")
			*now = now.AddDate(0, 0, 1)
			appendThing(t, store, "/b")
			appendThing(t, store, "/c")

			dir := filepath.Join(t.TempDir(), "it's cold")
			res, err := store.Compact(t.Context(), thingsURI, append(tc.args, xdb.ToParquet(dir))...)
			require.NoError(t, err)
			assert.Equal(t, tc.rows, res.RowsExported)
			assert.Zero(t, res.RowsDropped)

			require.Len(t, res.ParquetFiles, len(tc.files))
			for name, want := range tc.files {
				path := filepath.Join(dir, "main", "things", name+".parquet")
				assert.Contains(t, res.ParquetFiles, path)
				quoted := filepath.Join(filepath.Dir(dir), "it''s cold", "main", "things", name+".parquet")
				assert.Equal(t, want, parquetRows(t, drv, quoted))
			}

			n, err := store.Count(t.Context(), thingsURI)
			require.NoError(t, err)
			assert.Equal(t, int64(3), n)
		})
	}
}

func TestCompactNamespace(t *testing.T) {
	store, _ := openStore(t, t.TempDir())
	const uri = "xdb://billing/things"
	require.NoError(t, store.Define(t.Context(), xdb.Schema("billing/things", xdb.ModeLog, xdb.Field("path", xdb.String))))
	entry, err := xdb.NewEntry(xdb.Attr("path", "/a"))
	require.NoError(t, err)
	_, err = store.Append(t.Context(), uri, entry)
	require.NoError(t, err)

	dir := t.TempDir()
	res, err := store.Compact(t.Context(), uri, xdb.ToParquet(dir))
	require.NoError(t, err)
	want := filepath.Join(dir, "billing", "things", "all.parquet")
	assert.Equal(t, []string{want}, res.ParquetFiles)
	assert.FileExists(t, want)
}

// TestCompactDropHot checks that a later run adds to a file of rows that the
// log no longer has, instead of replacing it.
func TestCompactDropHot(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		opts []xdb.SchemaOption
	}{
		"plain":       {file: "all"},
		"partitioned": {file: "dt=2026_01", opts: []xdb.SchemaOption{xdb.PartitionBy("_ts", xdb.Month)}},
	} {
		t.Run(name, func(t *testing.T) {
			store, drv, now := openLog(t, thingsLog(append(tc.opts, pathsRollup())...))
			// The name has characters that are special in a glob pattern.
			dir := filepath.Join(t.TempDir(), "env=x[1]*")
			compact := func() xdb.CompactResult {
				t.Helper()
				res, err := store.Compact(
					t.Context(),
					thingsURI,
					xdb.BeforeTime(*now),
					xdb.ToParquet(dir),
					xdb.DropHot,
				)
				require.NoError(t, err)
				return res
			}

			appendThing(t, store, "/a", xdb.Attr("props", json.RawMessage(`{"n":12345678901234567890}`)))
			*now = now.Add(time.Hour)
			appendThing(t, store, "/b")
			first := compact()
			path := filepath.Join(dir, "main", "things", tc.file+".parquet")
			assert.Equal(t, xdb.CompactResult{
				RollupsUpdated: 1,
				ParquetFiles:   []string{path},
				RowsExported:   1,
				RowsDropped:    1,
			}, first)
			assert.Equal(t, []string{"2"}, queryStrings(t, drv, "SELECT CAST(seq AS TEXT) FROM things"))

			// The archived row keeps its values when the log gets a new field.
			require.NoError(t, store.Define(t.Context(), thingsLog(
				append(tc.opts, pathsRollup(), xdb.Field("region", xdb.String))...,
			)))
			*now = now.Add(time.Hour)
			second := compact()
			assert.Equal(t, int64(1), second.RowsExported)
			assert.Equal(t, int64(1), second.RowsDropped)

			// Without DropHot, a repeated export writes each row once.
			appendThing(t, store, "/c")
			for range 2 {
				_, err := store.Compact(t.Context(), thingsURI, xdb.ToParquet(dir))
				require.NoError(t, err)
			}

			got := queryStrings(t, drv, "SELECT seq || ' ' || path || ' ' || coalesce(props::TEXT, '-')"+
				" FROM read_parquet('"+filepath.Join(filepath.Dir(dir), "*", "main", "things", tc.file+".parquet")+"')")
			assert.Equal(t, []string{`1 /a {"n":12345678901234567890}`, "2 /b -", "3 /c -"}, got)
		})
	}
}

// TestCompactFailedExport checks that a failed export drops no row.
func TestCompactFailedExport(t *testing.T) {
	store, _, now := openLog(t, thingsLog())
	appendThing(t, store, "/a")
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	_, err := store.Compact(
		t.Context(),
		thingsURI,
		xdb.BeforeTime(now.Add(time.Hour)),
		xdb.ToParquet(file),
		xdb.DropHot,
	)
	require.Error(t, err)
	n, err := store.Count(t.Context(), thingsURI)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
}

// TestCompactDropHotKeepsBuckets compacts a bulk-loaded log with a rollup of
// each mode, and drops a whole day. The drop leaves the on_write row of the next
// day alone, which a changed row shows. The on_compact rollup covers the dropped
// day until the next compaction.
func TestCompactDropHotKeepsBuckets(t *testing.T) {
	ctx := t.Context()
	n := xdb.Metrics(xdb.CountAll("n"))
	store, drv, now := openKinds(t, ":memory:",
		xdb.PartitionBy("_ts", xdb.Day),
		xdb.Rollup("written", xdb.Bucket("_ts", xdb.BucketDay), n),
		xdb.Rollup("compacted", xdb.RollupOnCompact, xdb.Bucket("_ts", xdb.BucketDay), n),
	)
	recs := entries(t, 200)
	for range 2 {
		_, err := store.AppendMany(ctx, kindsURI, recs)
		require.NoError(t, err)
		*now = now.AddDate(0, 0, 1)
	}
	db, err := drv.DB(ctx, "")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE kinds_rollup_written SET n = 1000 WHERE day = '2026-01-02'")
	require.NoError(t, err)

	rows := func(rollup string) []string {
		return queryStrings(t, drv, "SELECT strftime(day, '%d') || ' ' || n FROM kinds_rollup_"+rollup+" ORDER BY 1")
	}
	cutoff := time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC)
	res, err := store.Compact(ctx, kindsURI, xdb.ToParquet(t.TempDir()), xdb.BeforeTime(cutoff), xdb.DropHot)
	require.NoError(t, err)
	assert.Equal(t, int64(200), res.RowsExported)
	assert.Equal(t, int64(200), res.RowsDropped)
	assert.Equal(t, []string{"02 1000"}, rows("written"))
	assert.Equal(t, []string{"01 200", "02 200"}, rows("compacted"))

	_, err = store.Compact(ctx, kindsURI)
	require.NoError(t, err)
	assert.Equal(t, []string{"02 1000"}, rows("written"))
	assert.Equal(t, []string{"02 200"}, rows("compacted"))
}
