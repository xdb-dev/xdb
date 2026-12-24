package duckdb_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/duckdb"
)

func viewsSchema(opts ...xdb.SchemaOption) xdb.SchemaDef {
	base := []xdb.SchemaOption{
		xdb.Field("at", xdb.Time),
		xdb.Field("path", xdb.String),
		xdb.Field("ms", xdb.Int),
	}
	return xdb.Schema("views", append(base, opts...)...)
}

func dailyRollup() xdb.SchemaOption {
	return xdb.Rollup("daily",
		xdb.Bucket("at", xdb.BucketDay),
		xdb.Group("path"),
		xdb.Metrics(xdb.CountAll("n"), xdb.Sum("ms", "ms"), xdb.Max("ms", "max_ms")),
	)
}

// viewRecords returns n records over 3 days and 4 paths, one of them null.
func viewRecords(t testing.TB, n, ms int) []xdb.Record {
	t.Helper()

	start := time.Date(2026, 3, 1, 23, 0, 0, 0, time.UTC)
	recs := make([]xdb.Record, n)
	for i := range recs {
		attrs := []xdb.AttrPair{
			xdb.Attr("at", start.AddDate(0, 0, i%3)),
			xdb.Attr("ms", ms+i),
		}
		if i%4 > 0 {
			attrs = append(attrs, xdb.Attr("path", fmt.Sprintf("/%d", i%4)))
		}
		recs[i] = record(t, fmt.Sprintf("xdb:///views/v-%06d", i), attrs...)
	}
	return recs
}

// requireDaily compares the stored rows of the daily rollup with the same
// aggregate over the records.
func requireDaily(t *testing.T, drv *duckdb.Driver, wantRows int) {
	t.Helper()

	db, err := drv.DB(t.Context(), "")
	require.NoError(t, err)

	const stored = `SELECT "day", path, n, ms, max_ms FROM views_rollup_daily`
	const computed = `SELECT date_trunc('day', "at"), path, COUNT(*), SUM(ms), MAX(ms) FROM views GROUP BY ALL`
	var rows, diff int
	query := "SELECT (SELECT COUNT(*) FROM views_rollup_daily)," +
		" (SELECT COUNT(*) FROM ((" + stored + " EXCEPT ALL " + computed + ")" +
		" UNION ALL (" + computed + " EXCEPT ALL " + stored + ")))"
	require.NoError(t, db.QueryRowContext(t.Context(), query).Scan(&rows, &diff))
	assert.Equal(t, wantRows, rows, "rollup rows")
	assert.Zero(t, diff, "rows that differ from the records")
}

// TestBulkPutUpdatesRollups covers the appender path, which bypasses the
// writes of sqlstore.
func TestBulkPutUpdatesRollups(t *testing.T) {
	ctx := t.Context()
	store, drv := openStore(t, ":memory:")
	require.NoError(t, store.Define(ctx, viewsSchema(dailyRollup())))

	_, err := store.PutMany(ctx, viewRecords(t, 2500, 0))
	require.NoError(t, err)
	requireDaily(t, drv, 12)

	// The same IDs with lower values: every group is computed again.
	_, err = store.PutMany(ctx, viewRecords(t, 1200, -5000))
	require.NoError(t, err)
	requireDaily(t, drv, 12)

	_, err = store.Put(ctx, record(t, "xdb:///views/one", xdb.Attr("ms", 1)))
	require.NoError(t, err)
	requireDaily(t, drv, 13)
	require.NoError(t, store.Delete(ctx, "xdb:///views/one"))
	requireDaily(t, drv, 12)
}

func TestBulkPutRollsBackRollups(t *testing.T) {
	ctx := t.Context()
	store, drv := openStore(t, ":memory:")
	require.NoError(t, store.Define(ctx, viewsSchema(dailyRollup())))

	err := store.Tx(ctx, "", func(tx *xdb.Tx) error {
		if _, err := tx.PutMany(ctx, viewRecords(t, 200, 0)); err != nil {
			return err
		}
		return assert.AnError
	})
	require.ErrorIs(t, err, assert.AnError)
	requireDaily(t, drv, 0)
}

// TestRollupWithSchemaChange adds a rollup in the same plan as the column that
// it reads, once in place and once with a rebuild of the table.
func TestRollupWithSchemaChange(t *testing.T) {
	ctx := t.Context()
	cases := map[string]xdb.SchemaOption{
		"add column": xdb.Field("site", xdb.String),
		"rebuild":    xdb.Field("site", xdb.String, xdb.Required, xdb.Default(xdb.StringVal("main"))),
	}
	for name, site := range cases {
		t.Run(name, func(t *testing.T) {
			store, _ := openStore(t, ":memory:")
			require.NoError(t, store.Define(ctx, viewsSchema()))
			_, err := store.PutMany(ctx, viewRecords(t, 10, 0))
			require.NoError(t, err)

			count := xdb.Metrics(xdb.CountAll("n"))
			want := viewsSchema(site, xdb.Rollup("sites", xdb.Group("site"), count))
			require.NoError(t, store.Define(ctx, want))

			rows, err := store.Aggregate(ctx, "views", xdb.GroupBy(xdb.Group("site")), count)
			require.NoError(t, err)
			got, err := json.Marshal(rows)
			require.NoError(t, err)
			if name == "rebuild" {
				assert.JSONEq(t, `[{"site":"main","n":10}]`, string(got))
			} else {
				assert.JSONEq(t, `[{"site":null,"n":10}]`, string(got))
			}
		})
	}
}
