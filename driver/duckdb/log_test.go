package duckdb_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/duckdb"
)

const thingsURI = "xdb:///things"

func thingsLog(opts ...xdb.SchemaOption) xdb.SchemaDef {
	base := []xdb.SchemaOption{
		xdb.ModeLog,
		xdb.Field("event_id", xdb.String),
		xdb.Field("path", xdb.String, xdb.Required),
		xdb.Field("props", xdb.JSON),
		xdb.Index("path", "_ts"),
		xdb.Index("props.utm.source", "seq"),
		xdb.IdempotencyKey("event_id"),
	}
	return xdb.Schema("things", append(base, opts...)...)
}

// openLog opens a store with a settable clock and the log def.
func openLog(t *testing.T, def xdb.SchemaDef) (*xdb.Store, *duckdb.Driver, *time.Time) {
	t.Helper()

	store, drv := openStore(t, t.TempDir())
	now := time.Date(2026, time.January, 1, 10, 0, 0, 0, time.UTC)
	drv.SetClock(func() time.Time { return now })
	require.NoError(t, store.Define(t.Context(), def))
	return store, drv, &now
}

func appendThing(t *testing.T, store xdb.Session, path string, attrs ...xdb.AttrPair) xdb.Record {
	t.Helper()

	entry, err := xdb.NewEntry(append(attrs, xdb.Attr("path", path))...)
	require.NoError(t, err)
	rec, err := store.Append(t.Context(), thingsURI, entry)
	require.NoError(t, err)
	return rec
}

func queryStrings(t *testing.T, drv *duckdb.Driver, query string) []string {
	t.Helper()

	db, err := drv.DB(t.Context(), "")
	require.NoError(t, err)
	rows, err := db.QueryContext(t.Context(), query)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestLogTable(t *testing.T) {
	store, drv, _ := openLog(t, thingsLog())
	appendThing(t, store, "/a", xdb.Attr("props", json.RawMessage(`{"utm":{"source":"ad"}}`)))

	assert.Equal(t,
		[]string{"seq BIGINT", "event_id VARCHAR", "path VARCHAR", "props JSON", "_ts TIMESTAMP WITH TIME ZONE"},
		queryStrings(t, drv, "SELECT column_name || ' ' || data_type FROM duckdb_columns() WHERE table_name = 'things' ORDER BY column_index"),
	)
	// DuckDB cannot index a JSON path, so that index is left out.
	assert.Equal(t, []string{"things._idempotency_key_idx", "things.path,_ts_idx"}, storedIndexes(t, drv))
	assert.Equal(t, []string{"0"}, queryStrings(t, drv, "SELECT CAST(COUNT(*) AS TEXT) FROM _xdb_events"))

	n, err := store.Count(t.Context(), thingsURI, xdb.Eq("props.utm.source", "ad"))
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
}

// TestLogPartitions checks that a partitioned log has one table per period and
// a view that plain SQL reads.
func TestLogPartitions(t *testing.T) {
	store, drv, now := openLog(t, thingsLog(xdb.PartitionBy("_ts", xdb.Day)))
	const tables = "SELECT table_name FROM duckdb_tables() WHERE table_name LIKE 'things%' ORDER BY 1"
	const view = "SELECT seq || ' ' || path FROM things ORDER BY seq"
	assert.Empty(t, queryStrings(t, drv, view), "the view of a new log")

	appendThing(t, store, "/a")
	*now = now.AddDate(0, 0, 1)
	appendThing(t, store, "/b")
	assert.Equal(t, []string{"things_2026_01_01", "things_2026_01_02"}, queryStrings(t, drv, tables))
	assert.Equal(t, []string{"1 /a", "2 /b"}, queryStrings(t, drv, view))

	n, err := store.Prune(t.Context(), thingsURI, xdb.BeforeTime(*now))
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	assert.Equal(t, []string{"things_2026_01_02"}, queryStrings(t, drv, tables))
	assert.Equal(t, []string{"2 /b"}, queryStrings(t, drv, view))
}

// TestLogReadDuringWrite checks that the snapshot of a read of a partitioned
// log does not wait for an open write transaction.
func TestLogReadDuringWrite(t *testing.T) {
	store, _, _ := openLog(t, thingsLog(xdb.PartitionBy("_ts", xdb.Day)))
	appendThing(t, store, "/a")

	err := store.Tx(t.Context(), "", func(tx *xdb.Tx) error {
		appendThing(t, tx, "/b")

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		outside, err := store.Count(ctx, thingsURI)
		require.NoError(t, err)
		assert.Equal(t, int64(1), outside)

		inside, err := tx.Count(ctx, thingsURI)
		require.NoError(t, err)
		assert.Equal(t, int64(2), inside)
		return nil
	})
	require.NoError(t, err)
}

// TestLogStalePlan checks that a plan made before a new partition does not
// leave that partition behind.
func TestLogStalePlan(t *testing.T) {
	ctx := t.Context()
	daily := xdb.PartitionBy("_ts", xdb.Day)
	store, _, now := openLog(t, thingsLog(daily))
	appendThing(t, store, "/a")

	wider := thingsLog(daily, xdb.Field("region", xdb.String))
	plan, err := store.Plan(ctx, "", wider)
	require.NoError(t, err)
	*now = now.AddDate(0, 0, 1)
	appendThing(t, store, "/b")
	require.ErrorIs(t, store.Apply(ctx, plan), xdb.ErrConflict)

	require.NoError(t, store.Define(ctx, wider))
	assert.Equal(t, int64(3), appendThing(t, store, "/c", xdb.Attr("region", "eu")).Seq())
}

// TestLogPruneCutoff checks a cutoff between two microseconds.
func TestLogPruneCutoff(t *testing.T) {
	store, _, _ := openLog(t, thingsLog())
	rec := appendThing(t, store, "/a")

	n, err := store.Prune(t.Context(), thingsURI, xdb.BeforeTime(rec.Timestamp()))
	require.NoError(t, err)
	assert.Zero(t, n)
	n, err = store.Prune(t.Context(), thingsURI, xdb.BeforeTime(rec.Timestamp().Add(time.Nanosecond)))
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
}

// TestLogPruneKeepsBuckets checks that a prune at the start of a bucket leaves
// the rollup rows of later buckets alone, and that any other prune computes
// them again. A changed rollup row shows the difference.
func TestLogPruneKeepsBuckets(t *testing.T) {
	const marked = "2026-01-02 100"
	const computed = "2026-01-02 1"
	midnight := time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC)
	daily := xdb.Rollup("daily", xdb.Bucket("_ts", xdb.BucketDay), xdb.Metrics(xdb.CountAll("n")))

	variants := map[string][]xdb.SchemaOption{
		"plain":       {daily},
		"partitioned": {daily, xdb.PartitionBy("_ts", xdb.Day)},
	}
	cases := []struct {
		name string
		opt  xdb.PruneOption
		want string
	}{
		{"day start", xdb.BeforeTime(midnight), marked},
		{"midday", xdb.BeforeTime(midnight.Add(time.Hour)), computed},
		{"seq", xdb.BeforeSeq(2), computed},
	}
	for variant, opts := range variants {
		for _, tc := range cases {
			t.Run(variant+"/"+tc.name, func(t *testing.T) {
				store, drv, now := openLog(t, thingsLog(opts...))
				appendThing(t, store, "/a")
				*now = now.AddDate(0, 0, 1)
				appendThing(t, store, "/b")
				db, err := drv.DB(t.Context(), "")
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), "UPDATE things_rollup_daily SET n = 100")
				require.NoError(t, err)

				n, err := store.Prune(t.Context(), thingsURI, tc.opt)
				require.NoError(t, err)
				assert.Equal(t, int64(1), n)
				assert.Equal(t, []string{tc.want}, queryStrings(t, drv,
					"SELECT strftime(day, '%Y-%m-%d') || ' ' || n FROM things_rollup_daily"))
			})
		}
	}
}
