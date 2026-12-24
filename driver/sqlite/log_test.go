package sqlite_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlite"
)

const hitsURI = "xdb:///hits"

func hitsSchema(opts ...xdb.SchemaOption) xdb.SchemaDef {
	base := []xdb.SchemaOption{
		xdb.ModeLog,
		xdb.Field("path", xdb.String, xdb.Required),
		xdb.Field("event_id", xdb.String),
		xdb.Field("props", xdb.JSON),
		xdb.Index("path", "_ts"),
		xdb.Index("props.utm.source"),
		xdb.IdempotencyKey("event_id"),
	}
	return xdb.Schema("hits", append(base, opts...)...)
}

// openLog opens a directory store at dir with a clock that the test moves.
func openLog(t testing.TB, dir string) (*xdb.Store, *time.Time) {
	t.Helper()
	drv, err := sqlite.Open(dir)
	require.NoError(t, err)

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	drv.SetClock(func() time.Time { return now })
	store, err := xdb.Open(drv)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, &now
}

func appendHit(t *testing.T, store *xdb.Store, path string, attrs ...xdb.AttrPair) xdb.Record {
	t.Helper()
	entry, err := xdb.NewEntry(append(attrs, xdb.Attr("path", path))...)
	require.NoError(t, err)
	rec, err := store.Append(t.Context(), hitsURI, entry)
	require.NoError(t, err)
	return rec
}

func openRaw(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(dir, "main.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestLogDDL(t *testing.T) {
	store, _ := openLog(t, t.TempDir())
	plan, err := store.Plan(t.Context(), "", hitsSchema())
	require.NoError(t, err)
	ddl := strings.Join(plan.SQL(), ";\n")

	assert.Contains(t, ddl, "CREATE TABLE hits (\n  seq INTEGER PRIMARY KEY,")
	assert.Contains(t, ddl, "_ts TEXT NOT NULL\n) STRICT")
	assert.NotContains(t, ddl, "_version INTEGER")
	assert.Contains(t, ddl, `ON hits (path, _ts)`)
	assert.Contains(t, ddl, `ON hits (json_extract(props, '$.utm.source'))`)
	assert.Contains(t, ddl, `CREATE UNIQUE INDEX IF NOT EXISTS "hits._idempotency_key_idx" ON hits (event_id)`)
}

// TestLogIsPlainSQL checks that a client without xdb reads a partitioned log
// through its view, and that an append writes no event row.
func TestLogIsPlainSQL(t *testing.T) {
	dir := t.TempDir()
	store, now := openLog(t, dir)
	require.NoError(t, store.Define(t.Context(), hitsSchema(xdb.PartitionBy("_ts", xdb.Day))))
	appendHit(t, store, "/a")
	*now = now.AddDate(0, 0, 1)
	appendHit(t, store, "/b")

	db := openRaw(t, dir)
	tables := queryStrings(t, db, "SELECT name FROM sqlite_schema WHERE type = 'table' AND name LIKE 'hits%' ORDER BY name")
	assert.Equal(t, []string{"hits_2026_01_01", "hits_2026_01_02"}, tables)
	assert.Equal(t, []string{"1 /a", "2 /b"}, queryStrings(t, db, "SELECT seq || ' ' || path FROM hits ORDER BY seq"))
	assert.Equal(t, []string{"0"}, queryStrings(t, db, "SELECT COUNT(*) FROM _xdb_events"))
	assert.Equal(t,
		[]string{"hits_2026_01_01 1..1", "hits_2026_01_02 2..open"},
		queryStrings(t, db, "SELECT table_name || ' ' || min_seq || '..' || COALESCE(max_seq, 'open') FROM _xdb_partitions ORDER BY min_seq"),
	)

	n, err := store.Prune(t.Context(), hitsURI, xdb.BeforeTime(*now))
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	assert.Equal(t, []string{"/b"}, queryStrings(t, db, "SELECT path FROM hits"))
}

// TestLogQueriesUseIndexes checks the plans of the three index forms.
func TestLogQueriesUseIndexes(t *testing.T) {
	dir := t.TempDir()
	store, _ := openLog(t, dir)
	require.NoError(t, store.Define(t.Context(), hitsSchema()))
	db := openRaw(t, dir)

	explain := func(where string) string {
		rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN SELECT * FROM hits WHERE "+where)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var plan strings.Builder
		for rows.Next() {
			var id, parent, unused int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
			plan.WriteString(detail + "\n")
		}
		require.NoError(t, rows.Err())
		return plan.String()
	}
	assert.Contains(t, explain("path = '/a' AND _ts > '2026'"), "hits.path,_ts_idx (path=? AND _ts>?)")
	assert.Contains(t, explain("json_extract(props, '$.utm.source') = 'ad'"), "hits.props.utm.source_idx")
	assert.Contains(t, explain("event_id = 'k'"), "hits._idempotency_key_idx")
}

// TestLogManyPartitions has more partitions than one compound SELECT can read.
func TestLogManyPartitions(t *testing.T) {
	store, now := openLog(t, t.TempDir())
	total := xdb.Metrics(xdb.CountAll("n"), xdb.Max("seq", "last"))
	require.NoError(t, store.Define(t.Context(), hitsSchema(
		xdb.PartitionBy("_ts", xdb.Hour),
		xdb.Rollup("paths", xdb.Group("path"), total),
	)))

	const n = 320
	err := store.Tx(t.Context(), "", func(tx *xdb.Tx) error {
		for i := range n {
			attrs := []xdb.AttrPair{xdb.Attr("path", "/a")}
			if i == 0 {
				attrs = append(attrs, xdb.Attr("event_id", "first"))
			}
			entry, err := xdb.NewEntry(attrs...)
			if err != nil {
				return err
			}
			if _, err := tx.Append(t.Context(), hitsURI, entry); err != nil {
				return err
			}
			*now = now.Add(time.Hour)
		}
		return nil
	})
	require.NoError(t, err)

	page, err := store.List(t.Context(), hitsURI, xdb.OrderBy{"-seq"}, xdb.Limit(2))
	require.NoError(t, err)
	assert.Equal(t, n, page.Total())
	ids := make([]string, 0, page.Len())
	for rec := range page.All() {
		ids = append(ids, rec.URI().ID())
	}
	assert.Equal(t, []string{"320", "319"}, ids)

	views, err := store.Count(t.Context(), hitsURI, xdb.Eq("path", "/a"))
	require.NoError(t, err)
	assert.Equal(t, int64(n), views)
	days, err := store.Aggregate(t.Context(), hitsURI, total, xdb.GroupBy(xdb.Bucket("_ts", xdb.BucketDay)))
	require.NoError(t, err)
	assert.Greater(t, len(days), n/25)

	again := appendHit(t, store, "/retry", xdb.Attr("event_id", "first"))
	assert.Equal(t, int64(1), again.Seq())

	pruned, err := store.Prune(t.Context(), hitsURI, xdb.BeforeSeq(n))
	require.NoError(t, err)
	assert.Equal(t, int64(n-1), pruned)
	left, err := store.Aggregate(t.Context(), hitsURI, total)
	require.NoError(t, err)
	require.Len(t, left, 1)
	raw, err := json.Marshal(left[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"n":1,"last":320}`, string(raw))
}

// TestLogStalePlan checks that a plan made before a new partition does not
// leave that partition behind.
func TestLogStalePlan(t *testing.T) {
	ctx := t.Context()
	store, now := openLog(t, t.TempDir())
	daily := xdb.PartitionBy("_ts", xdb.Day)
	require.NoError(t, store.Define(ctx, hitsSchema(daily)))
	appendHit(t, store, "/a")

	wider := hitsSchema(daily, xdb.Field("region", xdb.String))
	alter, err := store.Plan(ctx, "", wider)
	require.NoError(t, err)
	drop, err := store.Plan(ctx, "")
	require.NoError(t, err)

	*now = now.AddDate(0, 0, 1)
	appendHit(t, store, "/b")
	require.ErrorIs(t, store.Apply(ctx, alter), xdb.ErrConflict)
	require.ErrorIs(t, store.Apply(ctx, drop, xdb.AllowDestructive), xdb.ErrConflict)

	require.NoError(t, store.Define(ctx, wider))
	assert.Equal(t, int64(3), appendHit(t, store, "/c", xdb.Attr("region", "eu")).Seq())
}

// TestLogTwoProcesses appends from two drivers over one file, across a new
// partition that only one of them creates.
func TestLogTwoProcesses(t *testing.T) {
	dir := t.TempDir()
	a, nowA := openLog(t, dir)
	b, nowB := openLog(t, dir)
	require.NoError(t, a.Define(t.Context(), hitsSchema(xdb.PartitionBy("_ts", xdb.Day))))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	appendHit(t, a, "/a")
	appendHit(t, b, "/b")
	*nowA = nowA.AddDate(0, 0, 1)
	appendHit(t, a, "/c")
	late := appendHit(t, b, "/d")
	assert.Equal(t, *nowA, late.Timestamp(), "a slow clock must not write to a closed partition")
	*nowB = nowB.AddDate(0, 0, 2)
	appendHit(t, b, "/e")

	seen := make([]string, 0, 5)
	for ev, err := range a.Watch(ctx, hitsURI, xdb.Since("0")) {
		require.NoError(t, err)
		seen = append(seen, ev.URI().ID())
		if len(seen) == 5 {
			break
		}
	}
	assert.Equal(t, []string{"1", "2", "3", "4", "5"}, seen)
}

// TestLogCompact checks the contents of an on_compact rollup, which only
// [xdb.Store.Compact] writes.
func TestLogCompact(t *testing.T) {
	dir := t.TempDir()
	store, now := openLog(t, dir)
	paths := xdb.Rollup("paths", xdb.RollupOnCompact, xdb.Group("path"), xdb.Metrics(xdb.CountAll("n")))
	require.NoError(t, store.Define(t.Context(), hitsSchema(paths, xdb.PartitionBy("_ts", xdb.Day))))
	appendHit(t, store, "/a")
	*now = now.AddDate(0, 0, 1)
	appendHit(t, store, "/a")

	db := openRaw(t, dir)
	const rollup = "SELECT path || ' ' || n FROM hits_rollup_paths ORDER BY 1"
	assert.Empty(t, queryStrings(t, db, rollup))
	for range 2 {
		res, err := store.Compact(t.Context(), hitsURI)
		require.NoError(t, err)
		assert.Equal(t, xdb.CompactResult{RollupsUpdated: 1}, res)
		assert.Equal(t, []string{"/a 2"}, queryStrings(t, db, rollup))
	}

	_, err := store.Compact(t.Context(), hitsURI, xdb.ToParquet(t.TempDir()))
	require.ErrorIs(t, err, xdb.ErrUnsupported)
	assert.ErrorContains(t, err, "cannot export Parquet files")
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
				dir := t.TempDir()
				store, now := openLog(t, dir)
				require.NoError(t, store.Define(t.Context(), hitsSchema(opts...)))
				appendHit(t, store, "/a")
				*now = now.AddDate(0, 0, 1).Add(12 * time.Hour)
				appendHit(t, store, "/b")
				db := openRaw(t, dir)
				_, err := db.ExecContext(t.Context(), "UPDATE hits_rollup_daily SET n = 100")
				require.NoError(t, err)

				n, err := store.Prune(t.Context(), hitsURI, tc.opt)
				require.NoError(t, err)
				assert.Equal(t, int64(1), n)
				assert.Equal(t, []string{tc.want}, queryStrings(t, db,
					"SELECT substr(day, 1, 10) || ' ' || n FROM hits_rollup_daily"))
			})
		}
	}
}

// BenchmarkPruneRollup drops the oldest of 7 days from a log with a rollup. A
// cutoff at the start of a day deletes rollup rows, and one just after it
// computes the rollup again from the other 6 days.
func BenchmarkPruneRollup(b *testing.B) {
	const days, perDay = 7, 20_000
	recs := make([]xdb.Record, perDay)
	for i := range recs {
		rec, err := xdb.NewEntry(xdb.Attr("path", "/"+strconv.Itoa(i%50)))
		require.NoError(b, err)
		recs[i] = rec
	}

	for name, late := range map[string]time.Duration{"day_start": 0, "within_day": 1} {
		b.Run(name, func(b *testing.B) {
			store, now := openLog(b, b.TempDir())
			*now = now.Add(12 * time.Hour)
			cutoff := now.Truncate(24 * time.Hour)
			require.NoError(b, store.Define(b.Context(), hitsSchema(
				xdb.PartitionBy("_ts", xdb.Day),
				xdb.Rollup("daily", xdb.Bucket("_ts", xdb.BucketDay), xdb.Group("path"), xdb.Metrics(xdb.CountAll("n"))),
			)))
			appendDay := func() {
				_, err := store.AppendMany(b.Context(), hitsURI, recs)
				require.NoError(b, err)
				*now = now.AddDate(0, 0, 1)
			}
			for range days - 1 {
				appendDay()
			}

			b.ResetTimer()
			for range b.N {
				b.StopTimer()
				appendDay()
				cutoff = cutoff.AddDate(0, 0, 1)
				b.StartTimer()

				n, err := store.Prune(b.Context(), hitsURI, xdb.BeforeTime(cutoff.Add(late)))
				require.NoError(b, err)
				require.Equal(b, int64(perDay), n)
			}
		})
	}
}
