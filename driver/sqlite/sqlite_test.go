package sqlite_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/drivertest"
	"github.com/xdb-dev/xdb/driver/sqlite"
)

func setClock(drv xdb.Driver, now func() time.Time) {
	drv.(*sqlite.Driver).SetClock(now)
}

func TestConformanceDirectory(t *testing.T) {
	drivertest.RunWithOptions(t, func(t *testing.T) xdb.Driver {
		drv, err := sqlite.Open(t.TempDir())
		require.NoError(t, err)
		return drv
	}, drivertest.SuiteOptions{
		SetClock: setClock,
	})
}

func TestConformanceMemory(t *testing.T) {
	drivertest.RunWithOptions(t, func(t *testing.T) xdb.Driver {
		drv, err := sqlite.Open(":memory:")
		require.NoError(t, err)
		return drv
	}, drivertest.SuiteOptions{
		SingleNamespace: true,
		SetClock:        setClock,
	})
}

func TestConformanceFile(t *testing.T) {
	drivertest.RunWithOptions(t, func(t *testing.T) xdb.Driver {
		drv, err := sqlite.Open(filepath.Join(t.TempDir(), "app.db"))
		require.NoError(t, err)
		return drv
	}, drivertest.SuiteOptions{
		SingleNamespace: true,
		SetClock:        setClock,
	})
}

func BenchmarkSQLite(b *testing.B) {
	drivertest.RunBenchmarks(b, func(b *testing.B) xdb.Driver {
		drv, err := sqlite.Open(b.TempDir())
		require.NoError(b, err)
		return drv
	})
}

func TestOpenModes(t *testing.T) {
	ctx := t.Context()

	t.Run("DirectoryCreatesOneFilePerNamespace", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "data")
		drv, err := sqlite.Open(dir)
		require.NoError(t, err)

		store, err := xdb.Open(drv)
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		require.NoError(t, store.Define(ctx, xdb.Schema("tags", xdb.Field("label", xdb.String))))
		require.NoError(t, store.Define(ctx, xdb.Schema("billing/invoices", xdb.Field("amount", xdb.Int))))

		assert.FileExists(t, filepath.Join(dir, "main.db"))
		assert.FileExists(t, filepath.Join(dir, "billing.db"))

		namespaces, err := store.ListNamespaces(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"", "billing"}, namespaces)
	})

	t.Run("DirectoryRejectsPathNamespace", func(t *testing.T) {
		drv, err := sqlite.Open(t.TempDir())
		require.NoError(t, err)
		defer func() { _ = drv.Close() }()

		_, err = drv.ListSchemas(ctx, "../escape")
		require.Error(t, err)
	})

	t.Run("ReadMissingNamespaceDoesNotCreateFile", func(t *testing.T) {
		dir := t.TempDir()
		drv, err := sqlite.Open(dir)
		require.NoError(t, err)
		store, err := xdb.Open(drv)
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		_, err = store.Get(ctx, "xdb://typo/things/1")
		require.ErrorIs(t, err, xdb.ErrNotFound)
		_, err = store.GetSchema(ctx, "xdb://typo/things")
		require.ErrorIs(t, err, xdb.ErrNotFound)
		schemas, err := store.ListSchemas(ctx, "typo")
		require.NoError(t, err)
		assert.Empty(t, schemas)
		got, err := store.GetMany(ctx, []string{"xdb://typo/things/1"})
		require.NoError(t, err)
		assert.Empty(t, got)

		assert.NoFileExists(t, filepath.Join(dir, "typo.db"))
		nss, err := store.ListNamespaces(ctx)
		require.NoError(t, err)
		assert.NotContains(t, nss, "typo")
	})

	t.Run("CrossProcessSchemaCacheRefreshes", func(t *testing.T) {
		dir := t.TempDir()
		drvA, err := sqlite.Open(dir)
		require.NoError(t, err)
		storeA, err := xdb.Open(drvA)
		require.NoError(t, err)
		defer func() { _ = storeA.Close() }()

		drvB, err := sqlite.Open(dir)
		require.NoError(t, err)
		storeB, err := xdb.Open(drvB)
		require.NoError(t, err)
		defer func() { _ = storeB.Close() }()

		require.NoError(t, storeA.Define(ctx, xdb.Schema("posts", xdb.Field("title", xdb.String, xdb.Required))))
		p1, err := xdb.NewRecord("xdb:///posts/p-1", xdb.Attr("title", "v1"))
		require.NoError(t, err)
		_, err = storeA.Put(ctx, p1)
		require.NoError(t, err)

		// Store B adds a new column externally.
		require.NoError(t, storeB.Define(ctx, xdb.Schema("posts",
			xdb.Field("title", xdb.String, xdb.Required),
			xdb.Field("body", xdb.String),
		)))

		// Store A must immediately see the updated schema without restarting.
		p2, err := xdb.NewRecord("xdb:///posts/p-2", xdb.Attr("title", "v2"), xdb.Attr("body", "hello"))
		require.NoError(t, err)
		_, err = storeA.Put(ctx, p2)
		require.NoError(t, err)

		got, err := storeA.Get(ctx, "xdb:///posts/p-2")
		require.NoError(t, err)
		body, ok := got.Get("body")
		require.True(t, ok)
		s, err := body.AsString()
		require.NoError(t, err)
		assert.Equal(t, "hello", s)
	})

	t.Run("BatchWriteOrdersSingleEdgeFKs", func(t *testing.T) {
		drv, err := sqlite.Open(t.TempDir())
		require.NoError(t, err)
		store, err := xdb.Open(drv)
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		require.NoError(t, store.Define(ctx, xdb.Schema("docs", xdb.Field("title", xdb.String, xdb.Required))))
		require.NoError(t, store.Define(ctx, xdb.Schema("blocks",
			xdb.Field("text", xdb.String, xdb.Required),
			xdb.Edge("doc", "docs", xdb.Single, xdb.Required),
		)))

		blockRec, err := xdb.NewRecord("xdb:///blocks/b-1", xdb.Attr("doc", "d-1"), xdb.Attr("text", "Hi"))
		require.NoError(t, err)
		docRec, err := xdb.NewRecord("xdb:///docs/d-1", xdb.Attr("title", "Spec"))
		require.NoError(t, err)

		// Child before parent succeeds because PutMany orders schemas parent-first.
		saved, err := store.PutMany(ctx, []xdb.Record{blockRec, docRec})
		require.NoError(t, err)
		require.Len(t, saved, 2)

		// Parent before child succeeds because DeleteMany orders schemas child-first.
		require.NoError(t, store.DeleteMany(ctx, []string{"xdb:///docs/d-1", "xdb:///blocks/b-1"}))
	})

	t.Run("FileServesOnlyDefaultNamespace", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "app.db")
		drv, err := sqlite.Open(path)
		require.NoError(t, err)

		store, err := xdb.Open(drv)
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		require.NoError(t, store.Define(ctx, xdb.Schema("tags", xdb.Field("label", xdb.String))))
		assert.FileExists(t, path)

		err = store.Define(ctx, xdb.Schema("billing/invoices", xdb.Field("amount", xdb.Int)))
		require.ErrorIs(t, err, xdb.ErrUnsupported)

		namespaces, err := store.ListNamespaces(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{""}, namespaces)
	})

	t.Run("ExistingFileIsSingleNamespace", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "data")
		require.NoError(t, os.WriteFile(path, nil, 0o600))

		drv, err := sqlite.Open(path)
		require.NoError(t, err)
		defer func() { _ = drv.Close() }()

		namespaces, err := drv.ListNamespaces(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{""}, namespaces)
	})

	t.Run("ClosedDriverRejectsUse", func(t *testing.T) {
		drv, err := sqlite.Open(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, drv.Close())

		_, err = drv.ListSchemas(ctx, "")
		require.Error(t, err)
	})
}

func TestPlanSQLIsPlainSQLite(t *testing.T) {
	ctx := t.Context()

	drv, err := sqlite.Open(":memory:")
	require.NoError(t, err)
	store, err := xdb.Open(drv)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	users := xdb.Schema("users",
		xdb.Field("email", xdb.String, xdb.Required, xdb.Unique),
	)
	posts := xdb.Schema("posts",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("status", xdb.String, xdb.Indexed, xdb.Default(xdb.StringVal("draft"))),
		xdb.Edge("author", "users", xdb.Single, xdb.Required),
		xdb.Edge("tags", "tags"),
	)

	plan, err := store.Plan(ctx, "", users, posts)
	require.NoError(t, err)

	want := []string{
		"CREATE TABLE posts (\n" +
			"  id TEXT NOT NULL PRIMARY KEY,\n" +
			"  status TEXT DEFAULT 'draft',\n" +
			"  title TEXT NOT NULL,\n" +
			"  author_id TEXT NOT NULL REFERENCES users (id),\n" +
			"  _version INTEGER NOT NULL DEFAULT 1,\n" +
			"  _updated TEXT NOT NULL\n" +
			") STRICT",
		`CREATE INDEX IF NOT EXISTS "posts.status_idx" ON posts (status)`,
		`CREATE INDEX IF NOT EXISTS "posts.author_id_idx" ON posts (author_id)`,
		"CREATE TABLE IF NOT EXISTS posts_edges (\n" +
			"  src TEXT NOT NULL,\n" +
			"  rel TEXT NOT NULL,\n" +
			"  dst TEXT NOT NULL,\n" +
			"  props TEXT CHECK (json_valid(props)),\n" +
			"  _updated TEXT NOT NULL,\n" +
			"  PRIMARY KEY (src, rel, dst)\n" +
			") STRICT, WITHOUT ROWID",
		`CREATE INDEX IF NOT EXISTS "posts_edges.rel_dst_idx" ON posts_edges (rel, dst)`,
		"CREATE TABLE users (\n" +
			"  id TEXT NOT NULL PRIMARY KEY,\n" +
			"  email TEXT NOT NULL,\n" +
			"  _version INTEGER NOT NULL DEFAULT 1,\n" +
			"  _updated TEXT NOT NULL\n" +
			") STRICT",
		`CREATE UNIQUE INDEX IF NOT EXISTS "users.email_idx" ON users (email)`,
	}
	got := plan.SQL()
	require.GreaterOrEqual(t, len(got), len(want))
	assert.Equal(t, want, got[:len(want)])
}
