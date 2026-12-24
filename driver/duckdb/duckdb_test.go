package duckdb_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/drivertest"
	"github.com/xdb-dev/xdb/driver/duckdb"
)

// openStore opens a store at path and closes it when t ends.
func openStore(t testing.TB, path string, opts ...duckdb.Option) (*xdb.Store, *duckdb.Driver) {
	t.Helper()

	drv, err := duckdb.Open(path, opts...)
	require.NoError(t, err)
	store, err := xdb.Open(drv)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store, drv
}

func record(t testing.TB, uri string, attrs ...xdb.AttrPair) xdb.Record {
	t.Helper()

	rec, err := xdb.NewRecord(uri, attrs...)
	require.NoError(t, err)
	return rec
}

func setClock(drv xdb.Driver, now func() time.Time) {
	drv.(*duckdb.Driver).SetClock(now)
}

func TestConformanceDirectory(t *testing.T) {
	drivertest.RunWithOptions(t, func(t *testing.T) xdb.Driver {
		drv, err := duckdb.Open(t.TempDir())
		require.NoError(t, err)
		return drv
	}, drivertest.SuiteOptions{
		TimePrecision: time.Microsecond,
		SetClock:      setClock,
	})
}

func TestConformanceMemory(t *testing.T) {
	drivertest.RunWithOptions(t, func(t *testing.T) xdb.Driver {
		drv, err := duckdb.Open(":memory:")
		require.NoError(t, err)
		return drv
	}, drivertest.SuiteOptions{
		SingleNamespace: true,
		TimePrecision:   time.Microsecond,
		SetClock:        setClock,
	})
}

func TestConformanceFile(t *testing.T) {
	drivertest.RunWithOptions(t, func(t *testing.T) xdb.Driver {
		drv, err := duckdb.Open(filepath.Join(t.TempDir(), "app.duckdb"))
		require.NoError(t, err)
		return drv
	}, drivertest.SuiteOptions{
		SingleNamespace: true,
		TimePrecision:   time.Microsecond,
		SetClock:        setClock,
	})
}

func BenchmarkDuckDB(b *testing.B) {
	drivertest.RunBenchmarks(b, func(b *testing.B) xdb.Driver {
		drv, err := duckdb.Open(b.TempDir())
		require.NoError(b, err)
		return drv
	})
}

func TestOpenModes(t *testing.T) {
	ctx := t.Context()
	tags := xdb.Schema("tags", xdb.Field("label", xdb.String))
	invoices := xdb.Schema("billing/invoices", xdb.Field("amount", xdb.Int))

	t.Run("DirectoryCreatesOneFilePerNamespace", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "data")
		store, _ := openStore(t, dir)

		require.NoError(t, store.Define(ctx, tags))
		require.NoError(t, store.Define(ctx, invoices))

		assert.FileExists(t, filepath.Join(dir, "main.duckdb"))
		assert.FileExists(t, filepath.Join(dir, "billing.duckdb"))

		namespaces, err := store.ListNamespaces(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"", "billing"}, namespaces)
	})

	t.Run("DirectoryRejectsPathNamespace", func(t *testing.T) {
		_, drv := openStore(t, t.TempDir())
		_, err := drv.ListSchemas(ctx, "../escape")
		require.ErrorIs(t, err, xdb.ErrInvalidArgument)
	})

	t.Run("ReservedCatalogNamesAreNamespaces", func(t *testing.T) {
		store, _ := openStore(t, t.TempDir())
		for _, ns := range []string{"temp", "system", "memory", "a.b"} {
			def := xdb.Schema(ns+"/things", xdb.Field("n", xdb.Int))
			require.NoError(t, store.Define(ctx, def), ns)

			uri := "xdb://" + ns + "/things/1"
			_, err := store.Put(ctx, record(t, uri, xdb.Attr("n", 1)))
			require.NoError(t, err, ns)
			_, err = store.Get(ctx, uri)
			require.NoError(t, err, ns)
		}
	})

	t.Run("MissingNamespaceDoesNotCreateFile", func(t *testing.T) {
		dir := t.TempDir()
		store, _ := openStore(t, dir)

		_, err := store.Get(ctx, "xdb://typo/things/1")
		require.ErrorIs(t, err, xdb.ErrNotFound)
		err = store.Delete(ctx, "xdb://typo/things/1")
		require.ErrorIs(t, err, xdb.ErrNotFound)
		require.NoError(t, store.DeleteMany(ctx, []string{"xdb://typo/things/1"}))
		err = store.DeleteSchema(ctx, "xdb://typo/things")
		require.ErrorIs(t, err, xdb.ErrNotFound)

		assert.NoFileExists(t, filepath.Join(dir, "typo.duckdb"))
	})

	t.Run("FileServesOnlyDefaultNamespace", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "app.duckdb")
		store, _ := openStore(t, path)

		require.NoError(t, store.Define(ctx, tags))
		assert.FileExists(t, path)
		require.ErrorIs(t, store.Define(ctx, invoices), xdb.ErrUnsupported)
	})

	t.Run("ExistingFileIsSingleNamespace", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "data")
		require.NoError(t, os.WriteFile(path, nil, 0o600))

		_, drv := openStore(t, path)
		namespaces, err := drv.ListNamespaces(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{""}, namespaces)
	})

	t.Run("RejectsPathWithQuery", func(t *testing.T) {
		_, err := duckdb.Open(filepath.Join(t.TempDir(), "a?b.duckdb"))
		require.ErrorIs(t, err, xdb.ErrInvalidArgument)
	})

	t.Run("ClosedDriverRejectsUse", func(t *testing.T) {
		drv, err := duckdb.Open(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, drv.Close())
		require.NoError(t, drv.Close())

		_, err = drv.ListSchemas(ctx, "")
		require.ErrorIs(t, err, xdb.ErrInvalidArgument)
	})
}

func TestReopenKeepsRecordsAndEventOrder(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	for i := range 3 {
		drv, err := duckdb.Open(dir)
		require.NoError(t, err)
		store, err := xdb.Open(drv)
		require.NoError(t, err)

		require.NoError(t, store.Define(ctx, xdb.Schema("notes", xdb.Field("n", xdb.Int, xdb.Indexed))))
		rec, err := store.Put(ctx, record(t, "xdb:///notes/a", xdb.Attr("n", i)))
		require.NoError(t, err)
		assert.Equal(t, int64(i+1), rec.Version())

		db, err := drv.DB(ctx, "")
		require.NoError(t, err)
		var last, count int64
		err = db.QueryRowContext(ctx, "SELECT max(seq), count(*) FROM _xdb_events").Scan(&last, &count)
		require.NoError(t, err)
		assert.Equal(t, int64(i+1), count)
		assert.GreaterOrEqual(t, last, count)
		require.NoError(t, store.Close())
	}
}

func TestStoredTimesMatchReturnedRecord(t *testing.T) {
	ctx := t.Context()
	store, _ := openStore(t, ":memory:")
	require.NoError(t, store.Define(ctx, xdb.Schema("runs", xdb.Field("at", xdb.Time))))
	require.NoError(t, store.Define(ctx, xdb.Schema("prefs", xdb.ModeKV)))

	at := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	for _, uri := range []string{"xdb:///runs/1", "xdb:///prefs/1"} {
		saved, err := store.Put(ctx, record(t, uri, xdb.Attr("at", at)))
		require.NoError(t, err)
		got, err := store.Get(ctx, uri)
		require.NoError(t, err)

		savedAt, _ := saved.Get("at")
		gotAt, _ := got.Get("at")
		assert.Equal(t, gotAt, savedAt, uri)
		// The KV put of sqlstore reads the clock again for the record it returns.
		if uri == "xdb:///runs/1" {
			assert.True(t, got.Updated().Equal(saved.Updated()))
		}
	}
}

func TestJSONKeepsExactText(t *testing.T) {
	ctx := t.Context()
	store, _ := openStore(t, ":memory:")
	require.NoError(t, store.Define(ctx, xdb.Schema("docs", xdb.Field("doc", xdb.JSON))))

	const doc = `{"b":1.0,"a":12345678901234567890,"s":"é"}`
	_, err := store.Put(ctx, record(t, "xdb:///docs/1", xdb.Attr("doc", xdb.JSONVal([]byte(doc)))))
	require.NoError(t, err)

	got, err := store.Get(ctx, "xdb:///docs/1")
	require.NoError(t, err)
	v, ok := got.Get("doc")
	require.True(t, ok)
	raw, err := v.AsJSON()
	require.NoError(t, err)
	assert.True(t, bytes.Equal([]byte(doc), raw), "got %s", raw)
}

func TestEventTTLPrunesOldEvents(t *testing.T) {
	ctx := t.Context()
	store, drv := openStore(t, ":memory:", duckdb.EventTTL(time.Hour))
	require.NoError(t, store.Define(ctx, xdb.Schema("notes", xdb.Field("n", xdb.Int))))

	db, err := drv.DB(ctx, "")
	require.NoError(t, err)

	writes := map[string]func() error{
		"put": func() error {
			_, err := store.Put(ctx, record(t, "xdb:///notes/a", xdb.Attr("n", 1)))
			return err
		},
		"bulk": func() error {
			_, err := store.PutMany(ctx, noteRecords(t, 500))
			return err
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, "INSERT INTO _xdb_events (op, uri, ts) VALUES ('put', 'notes/old', now() - INTERVAL 2 HOUR)")
			require.NoError(t, err)
			require.NoError(t, write())

			var n int
			err = db.QueryRowContext(ctx, "SELECT count(*) FROM _xdb_events WHERE uri = 'notes/old'").Scan(&n)
			require.NoError(t, err)
			assert.Zero(t, n)
		})
	}
}
