package sqlite_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlite"
)

// openStore opens a directory store that closes when t ends.
func openStore(t *testing.T, dir string) *xdb.Store {
	t.Helper()

	drv, err := sqlite.Open(dir)
	require.NoError(t, err)
	store, err := xdb.Open(drv)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// migrate plans and applies defs with AllowDestructive.
func migrate(t *testing.T, store *xdb.Store, defs ...xdb.SchemaDef) {
	t.Helper()
	ctx := t.Context()

	plan, err := store.Plan(ctx, "", defs...)
	require.NoError(t, err)
	require.NoError(t, store.Apply(ctx, plan, xdb.AllowDestructive), "plan SQL: %q", plan.SQL())
}

func put(t *testing.T, store *xdb.Store, uri string, attrs ...xdb.AttrPair) {
	t.Helper()
	rec, err := xdb.NewRecord(uri, attrs...)
	require.NoError(t, err)
	_, err = store.Put(t.Context(), rec)
	require.NoError(t, err)
}

func attr(t *testing.T, store *xdb.Store, uri, name string) (xdb.Value, bool) {
	t.Helper()
	rec, err := store.Get(t.Context(), uri)
	require.NoError(t, err)
	return rec.Get(name)
}

func TestMigrateFields(t *testing.T) {
	store := openStore(t, t.TempDir())
	ctx := t.Context()

	v1 := xdb.Schema("items",
		xdb.Field("name", xdb.String, xdb.Required),
		xdb.Field("qty", xdb.Int, xdb.Indexed),
		xdb.Field("code", xdb.String, xdb.Unique),
		xdb.Field("note", xdb.String),
	)
	migrate(t, store, v1)
	put(t, store, "xdb:///items/i-1",
		xdb.Attr("name", "a"),
		xdb.Attr("qty", 3),
		xdb.Attr("code", "A"),
		xdb.Attr("note", "n"),
	)

	t.Run("KindChangeConverts", func(t *testing.T) {
		v2 := xdb.Schema("items",
			xdb.Field("name", xdb.String, xdb.Required),
			xdb.Field("qty", xdb.Float, xdb.Indexed),
			xdb.Field("code", xdb.String, xdb.Unique),
			xdb.Field("note", xdb.String),
		)
		migrate(t, store, v2)

		got, ok := attr(t, store, "xdb:///items/i-1", "qty")
		require.True(t, ok)
		assert.True(t, xdb.FloatVal(3).Equal(got), "qty = %v", got)

		page, err := store.List(ctx, "xdb:///items", xdb.Gt("qty", 2.5))
		require.NoError(t, err)
		assert.Equal(t, 1, page.Len())
	})

	t.Run("RequiredWithoutValueFails", func(t *testing.T) {
		v3 := xdb.Schema("items",
			xdb.Field("name", xdb.String, xdb.Required),
			xdb.Field("qty", xdb.Float, xdb.Indexed),
			xdb.Field("code", xdb.String, xdb.Unique),
			xdb.Field("note", xdb.String),
			xdb.Field("owner", xdb.String),
		)
		migrate(t, store, v3)

		v4 := xdb.Schema("items",
			xdb.Field("name", xdb.String, xdb.Required),
			xdb.Field("qty", xdb.Float, xdb.Indexed),
			xdb.Field("code", xdb.String, xdb.Unique),
			xdb.Field("note", xdb.String),
			xdb.Field("owner", xdb.String, xdb.Required),
		)
		plan, err := store.Plan(ctx, "", v4)
		require.NoError(t, err)
		require.Error(t, store.Apply(ctx, plan, xdb.AllowDestructive))

		// The failed plan rolls back.
		def, err := store.GetSchema(ctx, "xdb:///items")
		require.NoError(t, err)
		owner, _ := def.Field("owner")
		assert.False(t, owner.Required())
		migrate(t, store, v3)
	})

	t.Run("DropIndexedAndUniqueFields", func(t *testing.T) {
		v5 := xdb.Schema("items",
			xdb.Field("name", xdb.String, xdb.Required),
		)
		migrate(t, store, v5)

		got, ok := attr(t, store, "xdb:///items/i-1", "name")
		require.True(t, ok)
		assert.True(t, xdb.StringVal("a").Equal(got))
	})

	t.Run("RenameKeepsIndex", func(t *testing.T) {
		v6 := xdb.Schema("items",
			xdb.Field("name", xdb.String, xdb.Required),
			xdb.Field("sku", xdb.String, xdb.Unique),
		)
		migrate(t, store, v6)
		put(t, store, "xdb:///items/i-2", xdb.Attr("name", "b"), xdb.Attr("sku", "S"))

		v7 := xdb.Schema("items",
			xdb.Field("name", xdb.String, xdb.Required),
			xdb.Field("code", xdb.String, xdb.Unique, xdb.RenamedFrom("sku")),
		)
		migrate(t, store, v7)

		got, ok := attr(t, store, "xdb:///items/i-2", "code")
		require.True(t, ok)
		assert.True(t, xdb.StringVal("S").Equal(got))

		rec, err := xdb.NewRecord("xdb:///items/i-3", xdb.Attr("name", "c"), xdb.Attr("code", "S"))
		require.NoError(t, err)
		_, err = store.Put(ctx, rec)
		require.ErrorIs(t, err, xdb.ErrUniqueViolation)
	})
}

func TestMigrateModeChange(t *testing.T) {
	store := openStore(t, t.TempDir())
	ctx := t.Context()

	kv := xdb.Schema("prefs",
		xdb.ModeKV,
		xdb.Edge("links", "*", xdb.Many),
	)
	migrate(t, store, kv)
	put(t, store, "xdb:///prefs/u-1", xdb.Attr("ui.theme", "dark"))

	strict := xdb.Schema("prefs",
		xdb.ModeStrict,
		xdb.Field("theme", xdb.String, xdb.Required, xdb.Indexed),
		xdb.Edge("links", "*", xdb.Many),
	)
	plan, err := store.Plan(ctx, "", strict)
	require.NoError(t, err)
	assert.True(t, plan.HasDestructive())

	require.ErrorIs(t, store.Apply(ctx, plan), xdb.ErrDestructiveMigration)
	got, ok := attr(t, store, "xdb:///prefs/u-1", "ui.theme")
	require.True(t, ok)
	assert.True(t, xdb.StringVal("dark").Equal(got))

	require.NoError(t, store.Apply(ctx, plan, xdb.AllowDestructive))
	put(t, store, "xdb:///prefs/u-2", xdb.Attr("theme", "light"))
	got, ok = attr(t, store, "xdb:///prefs/u-2", "theme")
	require.True(t, ok)
	assert.True(t, xdb.StringVal("light").Equal(got))

	badRec, err := xdb.NewRecord("xdb:///prefs/u-3", xdb.Attr("theme", "dark"), xdb.Attr("extra", "nope"))
	require.NoError(t, err)
	_, err = store.Put(ctx, badRec)
	require.ErrorIs(t, err, xdb.ErrSchemaViolation)

	// Switch back from ModeStrict to ModeKV.
	backPlan, err := store.Plan(ctx, "", kv)
	require.NoError(t, err)
	assert.True(t, backPlan.HasDestructive())
	require.ErrorIs(t, store.Apply(ctx, backPlan), xdb.ErrDestructiveMigration)
	require.NoError(t, store.Apply(ctx, backPlan, xdb.AllowDestructive))

	put(t, store, "xdb:///prefs/u-4", xdb.Attr("editor.tab_size", 4))
	got, ok = attr(t, store, "xdb:///prefs/u-4", "editor.tab_size")
	require.True(t, ok)
	assert.True(t, xdb.IntVal(4).Equal(got))
}

func TestMigrateEdges(t *testing.T) {
	store := openStore(t, t.TempDir())
	ctx := t.Context()

	users := xdb.Schema("users", xdb.Field("name", xdb.String))
	tags := xdb.Schema("tags", xdb.Field("label", xdb.String))
	v1 := xdb.Schema("posts",
		xdb.Field("title", xdb.String),
		xdb.Edge("author", "users", xdb.Single),
		xdb.Edge("tags", "tags"),
	)
	migrate(t, store, users, tags, v1)
	put(t, store, "xdb:///users/u-1", xdb.Attr("name", "Ada"))
	put(t, store, "xdb:///tags/go", xdb.Attr("label", "Go"))
	put(t, store, "xdb:///posts/p-1", xdb.Attr("title", "T"), xdb.Attr("author", "u-1"))
	require.NoError(t, store.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/go"))

	t.Run("SingleToMany", func(t *testing.T) {
		v2 := xdb.Schema("posts",
			xdb.Field("title", xdb.String),
			xdb.Edge("author", "users", xdb.Many),
			xdb.Edge("tags", "tags"),
		)
		migrate(t, store, users, tags, v2)

		page, err := store.Neighbors(ctx, "xdb:///posts/p-1", "author")
		require.NoError(t, err)
		require.Equal(t, 1, page.Len())
		for l := range page.All() {
			assert.Equal(t, "xdb:///users/u-1", l.Dst().String())
		}
	})

	t.Run("ManyToSingle", func(t *testing.T) {
		v3 := xdb.Schema("posts",
			xdb.Field("title", xdb.String),
			xdb.Edge("author", "users", xdb.Single),
			xdb.Edge("tags", "tags"),
		)
		migrate(t, store, users, tags, v3)

		got, ok := attr(t, store, "xdb:///posts/p-1", "author")
		require.True(t, ok)
		assert.True(t, xdb.StringVal("u-1").Equal(got))
	})

	t.Run("DropManyEdge", func(t *testing.T) {
		v4 := xdb.Schema("posts",
			xdb.Field("title", xdb.String),
			xdb.Edge("author", "users", xdb.Single),
		)
		migrate(t, store, users, tags, v4)

		_, err := store.Neighbors(ctx, "xdb:///posts/p-1", "tags")
		require.Error(t, err)
	})

	t.Run("DropSingleEdgeFailsLoudly", func(t *testing.T) {
		v5 := xdb.Schema("posts", xdb.Field("title", xdb.String))
		plan, err := store.Plan(ctx, "", users, tags, v5)
		require.NoError(t, err)
		require.Error(t, store.Apply(ctx, plan, xdb.AllowDestructive))
	})
}

func TestWatchAcrossHandles(t *testing.T) {
	dir := t.TempDir()
	writer := openStore(t, dir)
	reader := openStore(t, dir)
	migrate(t, writer, xdb.Schema("notes", xdb.Field("title", xdb.String)))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	events := make(chan xdb.Event, 16)
	go func() {
		for ev, err := range reader.Watch(ctx, "xdb:///notes", xdb.Since("0")) {
			if err != nil {
				return
			}
			events <- ev
		}
	}()

	put(t, writer, "xdb:///notes/n-1", xdb.Attr("title", "from another handle"))

	select {
	case ev := <-events:
		assert.Equal(t, xdb.EventPut, ev.Op())
		assert.Equal(t, "xdb:///notes/n-1", ev.URI().String())
		assert.Equal(t, "1", ev.Cursor())
	case <-ctx.Done():
		t.Fatal("no event from the other handle")
	}
}

func TestWatchRejectsBadCursor(t *testing.T) {
	store := openStore(t, t.TempDir())

	for _, err := range store.Watch(t.Context(), "xdb:///notes", xdb.Since("abc")) {
		require.ErrorIs(t, err, xdb.ErrInvalidArgument)
		return
	}
	t.Fatal("Watch returned no error")
}
