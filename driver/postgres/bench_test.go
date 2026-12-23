package postgres

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

// benchUsers is the number of users that the read benchmarks cycle over.
const benchUsers = 100

// BenchmarkPostgres measures the common operations against the server of
// XDB_TEST_POSTGRES_DSN.
func BenchmarkPostgres(b *testing.B) {
	store, ctx := openBench(b)

	b.Run("Put", func(b *testing.B) {
		i := 0
		for b.Loop() {
			rec := benchUser(b, fmt.Sprintf("put-%d", i%benchUsers), i)
			_, err := store.Put(ctx, rec)
			require.NoError(b, err)
			i++
		}
	})

	b.Run("Get", func(b *testing.B) {
		i := 0
		for b.Loop() {
			_, err := store.Get(ctx, fmt.Sprintf("xdb:///users/u-%d", i%benchUsers))
			require.NoError(b, err)
			i++
		}
	})

	b.Run("Patch", func(b *testing.B) {
		i := 0
		for b.Loop() {
			rec, err := xdb.NewRecord(
				fmt.Sprintf("xdb:///users/u-%d", i%benchUsers),
				xdb.Attr("age", i),
			)
			require.NoError(b, err)
			_, err = store.Patch(ctx, rec)
			require.NoError(b, err)
			i++
		}
	})

	b.Run("KV/Patch", func(b *testing.B) {
		i := 0
		for b.Loop() {
			rec, err := xdb.NewRecord(
				fmt.Sprintf("xdb:///prefs/p-%d", i%benchUsers),
				xdb.Attr("theme", "dark"),
				xdb.Attr("lang", "en"),
				xdb.Attr("size", i),
			)
			require.NoError(b, err)
			_, err = store.Patch(ctx, rec)
			require.NoError(b, err)
			i++
		}
	})

	b.Run("List", func(b *testing.B) {
		for b.Loop() {
			page, err := store.List(ctx, "xdb:///users",
				xdb.Gte("age", 10),
				xdb.OrderBy{"-age"},
				xdb.Limit(20),
			)
			require.NoError(b, err)
			require.NotZero(b, page.Len())
		}
	})

	b.Run("Link", func(b *testing.B) {
		i := 0
		for b.Loop() {
			src := fmt.Sprintf("xdb:///users/u-%d", i%benchUsers)
			dst := fmt.Sprintf("xdb:///users/u-%d", (i+7)%benchUsers)
			require.NoError(b, store.Link(ctx, src, "knows", dst))
			i++
		}
	})

	b.Run("Walk", func(b *testing.B) {
		for b.Loop() {
			nodes, err := store.Walk(ctx, "xdb:///users/u-0", "follows", xdb.MaxDepth(10))
			require.NoError(b, err)
			require.Len(b, nodes, 10)
		}
	})
}

// openBench opens a store over fresh databases with users (a column table
// with a "follows" chain of benchUsers records) and prefs (a KV table).
func openBench(b *testing.B) (*xdb.Store, context.Context) {
	b.Helper()
	ctx := b.Context()

	server := requireServerDSN(b)
	prefix := testPrefix(b)
	drv, err := Open(server, DatabasePrefix(prefix))
	require.NoError(b, err)
	b.Cleanup(func() { dropDatabases(b, server, prefix) })

	store, err := xdb.Open(drv)
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	users := xdb.Schema("users",
		xdb.Field("name", xdb.String),
		xdb.Field("age", xdb.Int),
		xdb.Field("score", xdb.Float),
		xdb.Edge("follows", "users"),
		xdb.Edge("knows", "users"),
	)
	prefs := xdb.Schema("prefs", xdb.ModeKV)
	plan, err := store.Plan(ctx, "", users, prefs)
	require.NoError(b, err)
	require.NoError(b, store.Apply(ctx, plan))

	for i := range benchUsers {
		_, err := store.Put(ctx, benchUser(b, fmt.Sprintf("u-%d", i), i))
		require.NoError(b, err)
	}
	for i := range benchUsers - 1 {
		src := fmt.Sprintf("xdb:///users/u-%d", i)
		dst := fmt.Sprintf("xdb:///users/u-%d", i+1)
		require.NoError(b, store.Link(ctx, src, "follows", dst))
	}
	return store, ctx
}

func benchUser(b *testing.B, id string, i int) xdb.Record {
	b.Helper()
	rec, err := xdb.NewRecord("xdb:///users/"+id,
		xdb.Attr("name", "user "+id),
		xdb.Attr("age", 18+i%60),
		xdb.Attr("score", float64(i)/3),
	)
	require.NoError(b, err)
	return rec
}
