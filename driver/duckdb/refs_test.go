package duckdb_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/duckdb"
)

func defineBlog(t *testing.T, store *xdb.Store) {
	t.Helper()
	ctx := t.Context()

	require.NoError(t, store.Define(ctx, xdb.Schema("users",
		xdb.Field("name", xdb.String),
		xdb.Field("email", xdb.String, xdb.Unique),
		xdb.Edge("boss", "users", xdb.Single),
	)))
	require.NoError(t, store.Define(ctx, xdb.Schema("posts",
		xdb.Field("title", xdb.String),
		xdb.Edge("author", "users", xdb.Single),
	)))
}

func TestReferences(t *testing.T) {
	ctx := t.Context()
	const (
		ada  = "xdb:///users/ada"
		bob  = "xdb:///users/bob"
		post = "xdb:///posts/p"
	)

	open := func(t *testing.T) (*xdb.Store, *duckdb.Driver) {
		store, drv := openStore(t, ":memory:")
		defineBlog(t, store)
		_, err := store.PutMany(ctx, []xdb.Record{
			record(t, post, xdb.Attr("title", "T"), xdb.Attr("author", "ada")),
			record(t, ada, xdb.Attr("name", "Ada"), xdb.Attr("email", "a@x")),
			record(t, bob, xdb.Attr("name", "Bob"), xdb.Attr("boss", "bob")),
		})
		require.NoError(t, err)
		return store, drv
	}

	// DuckDB foreign keys reject this update, because email has an index.
	t.Run("ReferencedRecordStaysWritable", func(t *testing.T) {
		store, _ := open(t)
		_, err := store.Patch(ctx, record(t, ada, xdb.Attr("email", "b@x")))
		require.NoError(t, err)
		_, err = store.Put(ctx, record(t, ada, xdb.Attr("name", "A"), xdb.Attr("email", "c@x")))
		require.NoError(t, err)
	})

	t.Run("RejectsDanglingWrites", func(t *testing.T) {
		store, drv := open(t)
		dangling := record(t, "xdb:///posts/q", xdb.Attr("author", "nobody"))

		_, err := store.Put(ctx, dangling)
		require.ErrorIs(t, err, xdb.ErrSchemaViolation)
		_, err = store.PutMany(ctx, []xdb.Record{dangling})
		require.ErrorIs(t, err, xdb.ErrSchemaViolation)
		_, err = store.Patch(ctx, record(t, post, xdb.Attr("author", "nobody")))
		require.ErrorIs(t, err, xdb.ErrSchemaViolation)

		src, err := xdb.ParseURI(post)
		require.NoError(t, err)
		nobody, err := xdb.ParseURI("xdb:///users/nobody")
		require.NoError(t, err)
		require.ErrorIs(t, drv.Link(ctx, src, "author", nobody, nil), xdb.ErrSchemaViolation)
		target, err := xdb.ParseURI(bob)
		require.NoError(t, err)
		require.NoError(t, drv.Link(ctx, src, "author", target, nil))
	})

	t.Run("RejectsDeleteOfReferencedRecord", func(t *testing.T) {
		store, _ := open(t)
		require.ErrorIs(t, store.Delete(ctx, ada), xdb.ErrSchemaViolation)
		require.ErrorIs(t, store.DeleteMany(ctx, []string{ada}), xdb.ErrSchemaViolation)

		_, err := store.Get(ctx, ada)
		require.NoError(t, err)

		require.NoError(t, store.DeleteMany(ctx, []string{ada, post}))
	})

	t.Run("AllowsDeleteOfSelfReference", func(t *testing.T) {
		store, _ := open(t)
		require.NoError(t, store.Delete(ctx, bob))
	})

	t.Run("RejectsDropOfReferencedSchema", func(t *testing.T) {
		store, _ := open(t)
		require.ErrorIs(t, store.DeleteSchema(ctx, "xdb:///users"), xdb.ErrSchemaViolation)

		posts, err := store.GetSchema(ctx, "xdb:///posts")
		require.NoError(t, err)
		plan, err := store.Plan(ctx, "", posts)
		require.NoError(t, err)
		require.ErrorIs(t, store.Apply(ctx, plan, xdb.AllowDestructive), xdb.ErrSchemaViolation)

		_, err = store.Get(ctx, ada)
		require.NoError(t, err)
	})

	// A caller that ignores the error must not commit the broken reference.
	t.Run("SwallowedDropErrorDoesNotCommit", func(t *testing.T) {
		store, drv := open(t)
		users, err := xdb.NewURI("", "users", "")
		require.NoError(t, err)

		err = drv.Tx(ctx, "", func(tx xdb.Driver) error {
			_ = tx.DeleteSchema(ctx, users)
			return nil
		})
		require.ErrorIs(t, err, xdb.ErrSchemaViolation)
		_, err = store.Get(ctx, ada)
		assert.NoError(t, err)
	})

	t.Run("TxSeesItsOwnTargets", func(t *testing.T) {
		store, _ := open(t)
		err := store.Tx(ctx, "", func(tx *xdb.Tx) error {
			if _, err := tx.Put(ctx, record(t, "xdb:///users/eve", xdb.Attr("name", "Eve"))); err != nil {
				return err
			}
			_, err := tx.Put(ctx, record(t, "xdb:///posts/e", xdb.Attr("author", "eve")))
			return err
		})
		require.NoError(t, err)
	})
}
