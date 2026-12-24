package duckdb_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/duckdb"
)

func noteRecords(t testing.TB, n int) []xdb.Record {
	t.Helper()

	recs := make([]xdb.Record, n)
	for i := range recs {
		recs[i] = record(t, fmt.Sprintf("xdb:///notes/n-%06d", i), xdb.Attr("n", i))
	}
	return recs
}

func kindsSchema() xdb.SchemaDef {
	return xdb.Schema("kinds",
		xdb.Field("s", xdb.String, xdb.Required),
		xdb.Field("i", xdb.Int, xdb.Indexed),
		xdb.Field("f", xdb.Float),
		xdb.Field("b", xdb.Bool),
		xdb.Field("raw", xdb.Bytes),
		xdb.Field("at", xdb.Time),
		xdb.Field("doc", xdb.JSON),
		xdb.Field("slug", xdb.String, xdb.Unique),
	)
}

func kindRecords(t testing.TB, n int) []xdb.Record {
	t.Helper()

	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	docs := []string{`{"a":1}`, `"text"`, `{"$time":"x"}`, `[1, 2]`}
	recs := make([]xdb.Record, n)
	for i := range recs {
		attrs := []xdb.AttrPair{
			xdb.Attr("s", fmt.Sprintf("it's \"%d\"", i)),
			xdb.Attr("slug", fmt.Sprintf("slug-%d", i)),
		}
		if i%2 == 0 {
			attrs = append(attrs,
				xdb.Attr("i", i),
				xdb.Attr("f", 1.5),
				xdb.Attr("b", true),
				xdb.Attr("raw", []byte{0, 255}),
				xdb.Attr("at", at),
				xdb.Attr("doc", xdb.JSONVal(json.RawMessage(docs[i/2%len(docs)]))),
			)
		}
		recs[i] = record(t, fmt.Sprintf("xdb:///kinds/k-%06d", i), attrs...)
	}
	return recs
}

// storedEvents returns every event without its seq and time.
func storedEvents(t *testing.T, drv *duckdb.Driver) []string {
	t.Helper()

	db, err := drv.DB(t.Context(), "")
	require.NoError(t, err)
	rows, err := db.QueryContext(t.Context(), "SELECT op, uri, version, data::TEXT FROM _xdb_events ORDER BY seq")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var (
			op, uri, data string
			version       int64
		)
		require.NoError(t, rows.Scan(&op, &uri, &version, &data))
		out = append(out, fmt.Sprintf("%s %s v%d %s", op, uri, version, data))
	}
	require.NoError(t, rows.Err())
	return out
}

// TestBulkPutMatchesSmallPuts writes the same records in one bulk call and in
// calls too small for the bulk path, and compares records and events.
func TestBulkPutMatchesSmallPuts(t *testing.T) {
	ctx := t.Context()
	recs := kindRecords(t, 1000)

	bulk, bulkDrv := openStore(t, ":memory:")
	small, smallDrv := openStore(t, ":memory:")
	require.NoError(t, bulk.Define(ctx, kindsSchema()))
	require.NoError(t, small.Define(ctx, kindsSchema()))

	for round := range 2 {
		saved, err := bulk.PutMany(ctx, recs)
		require.NoError(t, err)
		require.Len(t, saved, len(recs))
		for i, rec := range saved {
			require.Equal(t, recs[i].URI(), rec.URI())
			require.Equal(t, int64(round+1), rec.Version())
		}

		for start := 0; start < len(recs); start += 50 {
			_, err := small.PutMany(ctx, recs[start:start+50])
			require.NoError(t, err)
		}
	}

	assert.Equal(t, storedEvents(t, smallDrv), storedEvents(t, bulkDrv))
	for _, i := range []int{0, 1, 2, 4, 6, 999} {
		uri := recs[i].URI().String()
		want, err := small.Get(ctx, uri)
		require.NoError(t, err)
		got, err := bulk.Get(ctx, uri)
		require.NoError(t, err)
		for name, v := range want.Attrs() {
			gotV, ok := got.Get(name)
			require.True(t, ok, "%s %s", uri, name)
			assert.Equal(t, v, gotV, "%s %s", uri, name)
		}
		assert.Equal(t, want.Len(), got.Len())
	}
}

func TestBulkPutIsAtomic(t *testing.T) {
	ctx := t.Context()

	cases := []struct {
		name string
		last xdb.Record
		want error
	}{
		{"duplicate unique value", record(t, "xdb:///kinds/z", xdb.Attr("s", "x"), xdb.Attr("slug", "slug-1")), xdb.ErrUniqueViolation},
		{"missing required", record(t, "xdb:///kinds/z", xdb.Attr("i", 1)), xdb.ErrSchemaViolation},
		{"undeclared attribute", record(t, "xdb:///kinds/z", xdb.Attr("s", "x"), xdb.Attr("nope", 1)), xdb.ErrSchemaViolation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, drv := openStore(t, ":memory:")
			require.NoError(t, store.Define(ctx, kindsSchema()))

			_, err := store.PutMany(ctx, append(kindRecords(t, 500), tc.last))
			require.ErrorIs(t, err, tc.want)

			// The driver rejects the batch without the checks of the store too.
			_, err = drv.PutRecords(ctx, append(kindRecords(t, 500), tc.last))
			require.ErrorIs(t, err, tc.want)

			page, err := store.List(ctx, "xdb:///kinds", xdb.Limit(1))
			require.NoError(t, err)
			assert.Zero(t, page.Total())
			assert.Empty(t, storedEvents(t, drv))
		})
	}
}

func TestBulkPutRepeatedID(t *testing.T) {
	ctx := t.Context()
	store, _ := openStore(t, ":memory:")
	require.NoError(t, store.Define(ctx, xdb.Schema("notes", xdb.Field("n", xdb.Int))))

	recs := append(noteRecords(t, 300), record(t, "xdb:///notes/n-000000", xdb.Attr("n", 7)))
	_, err := store.PutMany(ctx, recs)
	require.NoError(t, err)

	got, err := store.Get(ctx, "xdb:///notes/n-000000")
	require.NoError(t, err)
	assert.Equal(t, int64(2), got.Version())
}

func TestBulkPutInsideTx(t *testing.T) {
	ctx := t.Context()
	store, drv := openStore(t, ":memory:")
	require.NoError(t, store.Define(ctx, xdb.Schema("notes", xdb.Field("n", xdb.Int))))

	errStop := errors.New("stop")
	err := store.Tx(ctx, "", func(tx *xdb.Tx) error {
		if _, err := tx.PutMany(ctx, noteRecords(t, 500)); err != nil {
			return err
		}
		if _, err := tx.Get(ctx, "xdb:///notes/n-000499"); err != nil {
			return err
		}
		return errStop
	})
	require.ErrorIs(t, err, errStop)
	assert.Empty(t, storedEvents(t, drv))

	_, err = store.PutMany(ctx, noteRecords(t, 500))
	require.NoError(t, err)
	assert.Len(t, storedEvents(t, drv), 500)
}

// TestConcurrentWriters mixes single, bulk, and transaction writes on one
// file from two drivers while readers run. DuckDB fails a write that overlaps
// another one, so every write must wait its turn.
func TestConcurrentWriters(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	first, drv := openStore(t, dir)
	second, _ := openStore(t, dir)
	require.NoError(t, first.Define(ctx, xdb.Schema("notes", xdb.Field("n", xdb.Int, xdb.Indexed))))
	bulk := noteRecords(t, 300)

	const workers = 8
	const rounds = 5
	errs := make([]error, 2*workers)

	var wg sync.WaitGroup
	for i := range workers {
		store := first
		if i%2 == 1 {
			store = second
		}
		wg.Go(func() {
			errs[i] = writeRounds(ctx, store, rounds, bulk)
		})
		wg.Go(func() {
			for range rounds {
				if _, err := store.List(ctx, "xdb:///notes", xdb.Limit(10)); err != nil {
					errs[workers+i] = err
					return
				}
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}

	hot, err := first.Get(ctx, "xdb:///notes/hot")
	require.NoError(t, err)
	assert.Equal(t, int64(2*workers*rounds), hot.Version())
	assert.Len(t, storedEvents(t, drv), workers*rounds*(2+len(bulk)))
}

func writeRounds(ctx context.Context, store *xdb.Store, rounds int, bulk []xdb.Record) error {
	hot, err := xdb.NewRecord("xdb:///notes/hot", xdb.Attr("n", 1))
	if err != nil {
		return err
	}
	for range rounds {
		if _, err := store.Put(ctx, hot); err != nil {
			return err
		}
		err := store.Tx(ctx, "", func(tx *xdb.Tx) error {
			_, err := tx.Patch(ctx, hot)
			return err
		})
		if err != nil {
			return err
		}
		if _, err := store.PutMany(ctx, bulk); err != nil {
			return err
		}
	}
	return nil
}

func TestCanceledWriterReleasesLock(t *testing.T) {
	store, _ := openStore(t, ":memory:")
	require.NoError(t, store.Define(t.Context(), xdb.Schema("notes", xdb.Field("n", xdb.Int))))
	rec := record(t, "xdb:///notes/a", xdb.Attr("n", 1))

	err := store.Tx(t.Context(), "", func(*xdb.Tx) error {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		_, err := store.Put(ctx, rec)
		return err
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)

	_, err = store.Put(t.Context(), rec)
	require.NoError(t, err)

	// A transaction whose context ends must not write outside of itself.
	ctx, cancel := context.WithCancel(t.Context())
	err = store.Tx(ctx, "", func(tx *xdb.Tx) error {
		cancel()
		_, err := tx.PutMany(context.WithoutCancel(ctx), noteRecords(t, 500))
		return err
	})
	require.Error(t, err)

	page, err := store.List(t.Context(), "xdb:///notes", xdb.Limit(1))
	require.NoError(t, err)
	assert.Equal(t, 1, page.Total())
}

func BenchmarkPutMany(b *testing.B) {
	for _, n := range []int{50, 100, 1000, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			store, _ := openStore(b, b.TempDir())
			require.NoError(b, store.Define(b.Context(), kindsSchema()))
			recs := kindRecords(b, n)

			for b.Loop() {
				_, err := store.PutMany(b.Context(), recs)
				require.NoError(b, err)
			}
			b.ReportMetric(float64(n*b.N)/b.Elapsed().Seconds(), "records/s")
		})
	}
}
