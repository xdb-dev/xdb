package duckdb_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/duckdb"
)

const kindsURI = "xdb:///kinds"

// kindsLog is a log with a field of each kind, and fields that are DuckDB
// keywords.
func kindsLog(opts ...xdb.SchemaOption) xdb.SchemaDef {
	base := []xdb.SchemaOption{
		xdb.ModeLog,
		xdb.Field("s", xdb.String, xdb.Required),
		xdb.Field("i", xdb.Int, xdb.Indexed),
		xdb.Field("f", xdb.Float),
		xdb.Field("b", xdb.Bool),
		xdb.Field("raw", xdb.Bytes),
		xdb.Field("at", xdb.Time),
		xdb.Field("doc", xdb.JSON),
		xdb.Field("slug", xdb.String),
		xdb.Index("s", "_ts"),
	}
	return xdb.Schema("kinds", append(base, opts...)...)
}

func kindsRollup() xdb.SchemaOption {
	return xdb.Rollup("daily",
		xdb.Bucket("_ts", xdb.BucketDay),
		xdb.Group("b"),
		xdb.Metrics(xdb.CountAll("n"), xdb.Sum("i", "sum_i"), xdb.Max("seq", "last")),
	)
}

// entries returns n log entries with the attributes of [kindRecords].
func entries(t testing.TB, n int) []xdb.Record {
	t.Helper()

	recs := kindRecords(t, n)
	for i, rec := range recs {
		attrs := make([]xdb.AttrPair, 0, rec.Len())
		for name, v := range rec.Attrs() {
			attrs = append(attrs, xdb.Attr(name, v))
		}
		entry, err := xdb.NewEntry(attrs...)
		require.NoError(t, err)
		recs[i] = entry
	}
	return recs
}

func openKinds(t testing.TB, path string, opts ...xdb.SchemaOption) (*xdb.Store, *duckdb.Driver, *time.Time) {
	t.Helper()

	store, drv := openStore(t, path)
	now := time.Date(2026, time.January, 1, 10, 0, 0, 0, time.UTC)
	drv.SetClock(func() time.Time { return now })
	require.NoError(t, store.Define(t.Context(), kindsLog(opts...)))
	return store, drv, &now
}

// dumpKinds returns every row that the log kinds stores: its records,
// partitions, position, and rollup.
func dumpKinds(t *testing.T, drv *duckdb.Driver) map[string][]string {
	t.Helper()

	dump := map[string][]string{}
	for name, query := range map[string]string{
		"records":    "SELECT CAST(k AS TEXT) FROM kinds k ORDER BY seq",
		"tables":     "SELECT table_name FROM duckdb_tables() WHERE table_name LIKE 'kinds%' ORDER BY 1",
		"partitions": "SELECT CAST(p AS TEXT) FROM _xdb_partitions p ORDER BY table_name",
		"position":   "SELECT CAST(s AS TEXT) FROM _xdb_log_seq s",
		"rollup":     "SELECT CAST(r AS TEXT) FROM kinds_rollup_daily r ORDER BY 1",
		"events":     "SELECT CAST(e AS TEXT) FROM _xdb_events e",
	} {
		dump[name] = queryStrings(t, drv, query)
	}
	return dump
}

// TestBulkAppendMatchesSmallAppends appends the same entries in bulk calls and
// in calls too small for the appender, and compares all that they store.
func TestBulkAppendMatchesSmallAppends(t *testing.T) {
	ctx := t.Context()
	const n = 2500 // more than one data chunk of the appender
	recs := entries(t, n)

	for name, opts := range map[string][]xdb.SchemaOption{
		"plain":       {kindsRollup()},
		"partitioned": {kindsRollup(), xdb.PartitionBy("_ts", xdb.Day)},
	} {
		t.Run(name, func(t *testing.T) {
			bulk, bulkDrv, bulkNow := openKinds(t, ":memory:", opts...)
			small, smallDrv, smallNow := openKinds(t, ":memory:", opts...)

			// The clock steps back in the last round, and _ts must not.
			for _, days := range []int{0, 1, -1} {
				*bulkNow = bulkNow.AddDate(0, 0, days)
				*smallNow = *bulkNow
				saved, err := bulk.AppendMany(ctx, kindsURI, recs)
				require.NoError(t, err)

				var want []xdb.Record
				for chunk := range slices.Chunk(recs, 50) {
					part, err := small.AppendMany(ctx, kindsURI, chunk)
					require.NoError(t, err)
					want = append(want, part...)
				}
				require.Equal(t, want, saved)
			}

			got := dumpKinds(t, bulkDrv)
			assert.Equal(t, dumpKinds(t, smallDrv), got)
			assert.Len(t, got["records"], 3*n)
			assert.Empty(t, got["events"])
			first, err := bulk.Get(ctx, kindsURI+"/1")
			require.NoError(t, err)
			doc, _ := first.Get("doc")
			assert.Equal(t, xdb.JSON, doc.Kind())
		})
	}
}

// TestBulkAppendAfterFieldChange appends to partitions whose columns are not in
// the order of the schema.
func TestBulkAppendAfterFieldChange(t *testing.T) {
	ctx := t.Context()
	daily := xdb.PartitionBy("_ts", xdb.Day)
	store, drv, _ := openKinds(t, ":memory:", daily, kindsRollup())
	_, err := store.AppendMany(ctx, kindsURI, entries(t, 200))
	require.NoError(t, err)

	require.NoError(t, store.Define(ctx, kindsLog(daily, kindsRollup(), xdb.Field("a", xdb.String))))
	_, err = store.AppendMany(ctx, kindsURI, entries(t, 200))
	require.NoError(t, err)
	assert.Equal(t, []string{"400 0"},
		queryStrings(t, drv, "SELECT COUNT(*) || ' ' || COUNT(a) FROM kinds WHERE s LIKE 'it''s%'"))
}

func TestBulkAppendIsAtomic(t *testing.T) {
	ctx := t.Context()
	entry := func(attrs ...xdb.AttrPair) xdb.Record {
		rec, err := xdb.NewEntry(attrs...)
		require.NoError(t, err)
		return rec
	}
	uri, err := xdb.ParseURI(kindsURI)
	require.NoError(t, err)

	cases := []struct {
		name string
		last xdb.Record
		want error
	}{
		{"missing required", entry(xdb.Attr("i", 1)), xdb.ErrSchemaViolation},
		{"undeclared attribute", entry(xdb.Attr("s", "x"), xdb.Attr("nope", 1)), xdb.ErrSchemaViolation},
		{"wrong kind", entry(xdb.Attr("s", 1)), xdb.ErrSchemaViolation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, drv, _ := openKinds(t, ":memory:", kindsRollup(), xdb.PartitionBy("_ts", xdb.Day))
			before := dumpKinds(t, drv)

			// The driver rejects the batch without the checks of the store too.
			_, err := drv.AppendRecords(ctx, uri, append(entries(t, 3000), tc.last))
			require.ErrorIs(t, err, tc.want)
			assert.Equal(t, before, dumpKinds(t, drv))

			saved, err := store.AppendMany(ctx, kindsURI, entries(t, 200))
			require.NoError(t, err)
			assert.Equal(t, int64(1), saved[0].Seq())
		})
	}
}

func TestBulkAppendInsideTx(t *testing.T) {
	ctx := t.Context()
	store, drv, _ := openKinds(t, ":memory:", kindsRollup(), xdb.PartitionBy("_ts", xdb.Day))
	before := dumpKinds(t, drv)

	appendAll := func(tx *xdb.Tx) error {
		if _, err := tx.AppendMany(ctx, kindsURI, entries(t, 500)); err != nil {
			return err
		}
		n, err := tx.Count(ctx, kindsURI)
		assert.Equal(t, int64(500), n)
		return err
	}
	err := store.Tx(ctx, "", func(tx *xdb.Tx) error {
		require.NoError(t, appendAll(tx))
		return assert.AnError
	})
	require.ErrorIs(t, err, assert.AnError)
	assert.Equal(t, before, dumpKinds(t, drv))

	require.NoError(t, store.Tx(ctx, "", appendAll))
	assert.Len(t, dumpKinds(t, drv)["records"], 500)
}

// TestBulkAppendWithIdempotencyKey checks that a large batch with stored and
// repeated keys appends each key once.
func TestBulkAppendWithIdempotencyKey(t *testing.T) {
	ctx := t.Context()
	store, _, _ := openKinds(t, ":memory:", kindsRollup(), xdb.IdempotencyKey("slug"))
	recs := entries(t, 300)
	_, err := store.AppendMany(ctx, kindsURI, recs[:150])
	require.NoError(t, err)

	saved, err := store.AppendMany(ctx, kindsURI, append(recs, recs...))
	require.NoError(t, err)
	for i, rec := range saved {
		require.Equal(t, int64(i%300+1), rec.Seq())
	}
}

// TestConcurrentBulkAppends mixes bulk and single appends on one file from two
// drivers. The seqs of a batch must follow each other, and none may be missing.
func TestConcurrentBulkAppends(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	first, drv, _ := openKinds(t, dir, kindsRollup(), xdb.PartitionBy("_ts", xdb.Hour))
	second, _ := openStore(t, dir)
	recs := entries(t, 300)

	const workers = 6
	const rounds = 3
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := range workers {
		store := first
		if w%2 == 1 {
			store = second
		}
		wg.Go(func() { errs[w] = appendRounds(ctx, store, rounds, recs) })
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}

	total := workers * rounds * (len(recs) + 1)
	assert.Equal(t, []string{fmt.Sprintf("%d 1 %d", total, total)},
		queryStrings(t, drv, "SELECT COUNT(*) || ' ' || MIN(seq) || ' ' || MAX(seq) FROM kinds"))
	assert.Equal(t, []string{fmt.Sprint(total)},
		queryStrings(t, drv, "SELECT CAST(SUM(n) AS TEXT) FROM kinds_rollup_daily"))
}

func appendRounds(ctx context.Context, store *xdb.Store, rounds int, recs []xdb.Record) error {
	for range rounds {
		saved, err := store.AppendMany(ctx, kindsURI, recs)
		if err != nil {
			return err
		}
		for i, rec := range saved {
			if rec.Seq() != saved[0].Seq()+int64(i) {
				return fmt.Errorf("record %d has seq %d after a batch start of %d", i, rec.Seq(), saved[0].Seq())
			}
		}
		if _, err := store.Append(ctx, kindsURI, recs[0]); err != nil {
			return err
		}
	}
	return nil
}

// BenchmarkAppendMany compares the appender with the INSERT statements of
// sqlstore, which take every batch of a log with an idempotency key. The
// entries have no key, so that log looks up none.
func BenchmarkAppendMany(b *testing.B) {
	paths := []struct {
		name string
		opts []xdb.SchemaOption
	}{
		{"appender", nil},
		{"insert", []xdb.SchemaOption{xdb.IdempotencyKey("key"), xdb.Field("key", xdb.String)}},
	}
	for _, n := range []int{100, 1000, 10000} {
		recs := entries(b, n)
		for _, p := range paths {
			b.Run(fmt.Sprintf("%d/%s", n, p.name), func(b *testing.B) {
				opts := append([]xdb.SchemaOption{kindsRollup(), xdb.PartitionBy("_ts", xdb.Day)}, p.opts...)
				store, _, _ := openKinds(b, b.TempDir(), opts...)

				for b.Loop() {
					_, err := store.AppendMany(b.Context(), kindsURI, recs)
					require.NoError(b, err)
				}
				b.ReportMetric(float64(n*b.N)/b.Elapsed().Seconds(), "records/s")
			})
		}
	}
}
