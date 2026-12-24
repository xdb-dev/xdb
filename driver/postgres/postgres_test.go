package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/drivertest"
)

// The tests in this file need a Postgres 13+ server. Set
// XDB_TEST_POSTGRES_DSN to a server DSN, such as
// postgres://postgres@localhost:5432, to run them. Each test creates its own
// databases with a random xdbt_ prefix and drops them when it ends.
const dsnEnv = "XDB_TEST_POSTGRES_DSN"

// suiteOptions are the limits of Postgres for the conformance suite.
var suiteOptions = drivertest.SuiteOptions{
	TimePrecision: time.Microsecond,
	SetClock: func(drv xdb.Driver, now func() time.Time) {
		drv.(*Driver).now = now
	},
}

func TestConformance(t *testing.T) {
	server := requireServerDSN(t)

	drivertest.RunWithOptions(t, func(t *testing.T) xdb.Driver {
		return openServer(t, server)
	}, suiteOptions)
}

func TestConformanceSingleDatabase(t *testing.T) {
	server := requireServerDSN(t)

	opts := suiteOptions
	opts.SingleNamespace = true

	drivertest.RunWithOptions(t, func(t *testing.T) xdb.Driver {
		name := testPrefix(t) + "single"
		createDatabase(t, server, name)

		drv, err := Open(databaseDSN(t, server, name))
		require.NoError(t, err)
		return drv
	}, opts)
}

// TestEjectable checks that the tables written through xdb are plain
// Postgres: native column types, real foreign keys, JSONB documents, and a
// plan that runs as a migration script without xdb.
func TestEjectable(t *testing.T) {
	server := requireServerDSN(t)
	ctx := t.Context()

	prefix := testPrefix(t)
	drv, err := Open(server, DatabasePrefix(prefix))
	require.NoError(t, err)
	t.Cleanup(func() { dropDatabases(t, server, prefix) })

	store, err := xdb.Open(drv)
	require.NoError(t, err)

	users := xdb.Schema("users",
		xdb.Field("name", xdb.String, xdb.Required),
		xdb.Field("age", xdb.Int),
		xdb.Field("score", xdb.Float),
		xdb.Field("active", xdb.Bool),
		xdb.Field("avatar", xdb.Bytes),
		xdb.Field("joined", xdb.Time),
		xdb.Field("meta", xdb.JSON),
		xdb.Field("email", xdb.String, xdb.Unique),
	)
	posts := xdb.Schema("posts",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Edge("author", "users", xdb.Single, xdb.Required),
		xdb.Edge("likes", "users"),
	)
	prefs := xdb.Schema("prefs", xdb.ModeKV)

	for _, def := range []xdb.SchemaDef{users, posts, prefs} {
		require.NoError(t, store.Define(ctx, def))
	}

	joined := time.Date(2024, time.May, 1, 10, 0, 0, 0, time.UTC)
	put := func(uri string, attrs ...xdb.AttrPair) {
		t.Helper()
		rec, err := xdb.NewRecord(uri, attrs...)
		require.NoError(t, err)
		_, err = store.Put(ctx, rec)
		require.NoError(t, err)
	}
	put("xdb:///users/u-1",
		xdb.Attr("name", "Ada"),
		xdb.Attr("age", 36),
		xdb.Attr("score", 9.5),
		xdb.Attr("active", true),
		xdb.Attr("avatar", []byte{1, 2}),
		xdb.Attr("joined", joined),
		xdb.Attr("meta", xdb.JSONVal([]byte(`{"lang":"en"}`))),
	)
	put("xdb:///posts/p-1", xdb.Attr("title", "Hello"), xdb.Attr("author", "u-1"))
	put("xdb:///prefs/u-1", xdb.Attr("theme", "dark"))

	err = store.Link(ctx, "xdb:///posts/p-1", "likes", "xdb:///users/u-1")
	require.NoError(t, err)

	require.NoError(t, store.Close())

	conn := connect(t, server, prefix+"main")

	t.Run("NativeColumnTypes", func(t *testing.T) {
		rows, err := conn.Query(ctx,
			"SELECT column_name, data_type FROM information_schema.columns"+
				" WHERE table_name = 'users' ORDER BY column_name",
		)
		require.NoError(t, err)
		types, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
			var pair [2]string
			err := r.Scan(&pair[0], &pair[1])
			return pair, err
		})
		require.NoError(t, err)

		got := map[string]string{}
		for _, p := range types {
			got[p[0]] = p[1]
		}
		assert.Equal(t, map[string]string{
			"id":       "text",
			"name":     "text",
			"age":      "bigint",
			"score":    "double precision",
			"active":   "boolean",
			"avatar":   "bytea",
			"joined":   "timestamp with time zone",
			"meta":     "jsonb",
			"email":    "text",
			"_version": "bigint",
			"_updated": "timestamp with time zone",
		}, got)
	})

	t.Run("PlainSQLReads", func(t *testing.T) {
		var (
			name   string
			age    int64
			at     time.Time
			lang   string
			author string
		)
		err := conn.QueryRow(ctx,
			"SELECT u.name, u.age, u.joined, u.meta->>'lang', p.author_id"+
				" FROM posts p JOIN users u ON u.id = p.author_id WHERE p.id = 'p-1'",
		).Scan(&name, &age, &at, &lang, &author)
		require.NoError(t, err)
		assert.Equal(t, "Ada", name)
		assert.Equal(t, int64(36), age)
		assert.True(t, joined.Equal(at))
		assert.Equal(t, "en", lang)
		assert.Equal(t, "u-1", author)

		var theme string
		err = conn.QueryRow(ctx, "SELECT value #>> '{}' FROM prefs WHERE id = 'u-1' AND attr = 'theme'").Scan(&theme)
		require.NoError(t, err)
		assert.Equal(t, "dark", theme)

		var liked string
		err = conn.QueryRow(ctx, "SELECT dst FROM posts_edges WHERE src = 'p-1' AND rel = 'likes'").Scan(&liked)
		require.NoError(t, err)
		assert.Equal(t, "u-1", liked)
	})

	t.Run("RealForeignKeys", func(t *testing.T) {
		var refs []string
		rows, err := conn.Query(ctx,
			"SELECT conrelid::regclass::text || '->' || confrelid::regclass::text"+
				" FROM pg_constraint WHERE contype = 'f' ORDER BY 1",
		)
		require.NoError(t, err)
		refs, err = pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		assert.Equal(t, []string{"posts->users", "posts_edges->posts"}, refs)

		_, err = conn.Exec(ctx, "UPDATE posts SET author_id = 'nobody' WHERE id = 'p-1'")
		require.Error(t, err, "the database itself rejects a dangling author")
	})

	t.Run("EventLog", func(t *testing.T) {
		var n int64
		err := conn.QueryRow(ctx,
			"SELECT count(*) FROM _xdb_events WHERE txid IS NOT NULL AND ts IS NOT NULL",
		).Scan(&n)
		require.NoError(t, err)
		assert.Equal(t, int64(4), n, "three puts and one link")
	})

	t.Run("PlanIsAMigrationScript", func(t *testing.T) {
		drv, err := Open(server, DatabasePrefix(prefix))
		require.NoError(t, err)
		store, err := xdb.Open(drv)
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		plan, err := store.Plan(ctx, "copy", users, posts, prefs)
		require.NoError(t, err)

		// Running the plan SQL by hand gives the same schemas as Apply.
		target := connect(t, server, prefix+"copy")
		tx, err := target.Begin(ctx)
		require.NoError(t, err)
		for _, stmt := range plan.SQL() {
			_, err := tx.Exec(ctx, stmt)
			require.NoError(t, err, "statement:\n%s", stmt)
		}
		require.NoError(t, tx.Commit(ctx))

		got, err := store.ListSchemas(ctx, "copy")
		require.NoError(t, err)
		require.Len(t, got, 3)

		rec, err := xdb.NewRecord("xdb://copy/posts/p-1", xdb.Attr("title", "T"), xdb.Attr("author", "u-9"))
		require.NoError(t, err)
		_, err = store.Put(ctx, rec)
		require.ErrorIs(t, err, xdb.ErrSchemaViolation, "the copied foreign key rejects a dangling author")
	})
}

// TestPlanCreatesTargetsLater checks that a single edge gets its foreign key
// when its target schema sorts after its owner in one plan.
func TestPlanCreatesTargetsLater(t *testing.T) {
	server := requireServerDSN(t)
	ctx := t.Context()

	store, err := xdb.Open(openServer(t, server))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	posts := xdb.Schema("posts",
		xdb.Field("title", xdb.String),
		xdb.Edge("author", "writers", xdb.Single),
	)
	writers := xdb.Schema("writers", xdb.Field("name", xdb.String))

	plan, err := store.Plan(ctx, "", posts, writers)
	require.NoError(t, err)
	require.NoError(t, store.Apply(ctx, plan))

	rec, err := xdb.NewRecord("xdb:///posts/p-1", xdb.Attr("title", "T"), xdb.Attr("author", "w-404"))
	require.NoError(t, err)
	_, err = store.Put(ctx, rec)
	require.ErrorIs(t, err, xdb.ErrSchemaViolation)
}

// TestLayoutChanges checks the moves between a column table and a KV table.
func TestLayoutChanges(t *testing.T) {
	server := requireServerDSN(t)
	ctx := t.Context()

	store, err := xdb.Open(openServer(t, server))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	kv := xdb.Schema("notes", xdb.ModeKV)
	require.NoError(t, store.Define(ctx, kv))

	rec, err := xdb.NewRecord("xdb:///notes/n-1",
		xdb.Attr("title", "T"),
		xdb.Attr("stars", 3),
	)
	require.NoError(t, err)
	_, err = store.Put(ctx, rec)
	require.NoError(t, err)

	// KV -> column table: the declared field moves to its column and
	// undeclared KV attributes are dropped.
	strict := xdb.Schema("notes", xdb.ModeStrict, xdb.Field("title", xdb.String))
	plan, err := store.Plan(ctx, "", strict)
	require.NoError(t, err)
	require.ErrorIs(t, store.Apply(ctx, plan), xdb.ErrDestructiveMigration)
	require.NoError(t, store.Apply(ctx, plan, xdb.AllowDestructive))

	got, err := store.Get(ctx, "xdb:///notes/n-1")
	require.NoError(t, err)
	assert.True(t, xdb.StringVal("T").Equal(attrValue(t, got, "title")))
	_, hasStars := got.Get("stars")
	assert.False(t, hasStars)
	assert.Equal(t, int64(1), got.Version())

	// Column table -> KV: declared columns are dropped and the KV table
	// accepts arbitrary attributes again.
	plan, err = store.Plan(ctx, "", kv)
	require.NoError(t, err)
	require.NoError(t, store.Apply(ctx, plan, xdb.AllowDestructive))

	_, err = store.Get(ctx, "xdb:///notes/n-1")
	require.ErrorIs(t, err, xdb.ErrNotFound)

	kvRec, err := xdb.NewRecord("xdb:///notes/n-2", xdb.Attr("ui.theme", "dark"))
	require.NoError(t, err)
	_, err = store.Put(ctx, kvRec)
	require.NoError(t, err)

	got, err = store.Get(ctx, "xdb:///notes/n-2")
	require.NoError(t, err)
	assert.True(t, xdb.StringVal("dark").Equal(attrValue(t, got, "ui.theme")))
}

// TestWatchFallbackPoll checks that Watch sees an event whose NOTIFY never
// came, through its fallback poll.
func TestWatchFallbackPoll(t *testing.T) {
	server := requireServerDSN(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	prefix := testPrefix(t)
	drv, err := Open(server, DatabasePrefix(prefix), WatchPollInterval(100*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(func() { dropDatabases(t, server, prefix) })
	store, err := xdb.Open(drv)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.Define(ctx, xdb.Schema("notes", xdb.Field("title", xdb.String))))

	events := make(chan xdb.Event, 1)
	go func() {
		for ev, err := range store.Watch(ctx, "xdb:///notes") {
			if err != nil {
				return
			}
			events <- ev
			return
		}
	}()

	conn := connect(t, server, prefix+"main")
	deadline := time.After(10 * time.Second)
	for {
		// Insert without pg_notify, as a writer that lost its NOTIFY would.
		_, err := conn.Exec(ctx, "INSERT INTO _xdb_events (op, uri, version) VALUES ('put', 'notes/quiet', 1)")
		require.NoError(t, err)

		select {
		case ev := <-events:
			assert.Equal(t, xdb.EventPut, ev.Op())
			assert.Equal(t, "xdb:///notes/quiet", ev.URI().String())
			return
		case <-time.After(300 * time.Millisecond):
		case <-deadline:
			t.Fatal("Watch saw no event through its fallback poll")
		}
	}
}

func TestWatchRejectsBadCursor(t *testing.T) {
	server := requireServerDSN(t)

	store, err := xdb.Open(openServer(t, server))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	for _, err := range store.Watch(t.Context(), "xdb:///notes", xdb.Since("bogus")) {
		require.ErrorIs(t, err, xdb.ErrInvalidArgument)
		return
	}
	t.Fatal("Watch with a bad cursor yielded nothing")
}

// --- Helpers ---

// attrValue returns attribute name of rec, or fails t when it is not set.
func attrValue(t *testing.T, rec xdb.Record, name string) xdb.Value {
	t.Helper()
	v, ok := rec.Get(name)
	require.True(t, ok, "attribute %q is not set", name)
	return v
}

// requireServerDSN returns the server DSN of dsnEnv without a database, or
// skips t when dsnEnv is not set.
func requireServerDSN(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skipf("%s is not set", dsnEnv)
	}

	u, err := url.Parse(dsn)
	require.NoError(t, err, "%s must be a postgres:// URL", dsnEnv)
	u.Path = ""
	u.RawPath = ""
	return u.String()
}

// databaseDSN returns server with the database name.
func databaseDSN(t testing.TB, server, name string) string {
	t.Helper()
	u, err := url.Parse(server)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// openServer opens a server-mode driver over databases with a fresh prefix,
// and drops them when t ends.
func openServer(t *testing.T, server string) *Driver {
	t.Helper()
	prefix := testPrefix(t)

	drv, err := Open(server, DatabasePrefix(prefix))
	require.NoError(t, err)
	t.Cleanup(func() { dropDatabases(t, server, prefix) })
	return drv
}

// testPrefix returns a random database prefix such as "xdbt_1a2b3c4d_".
func testPrefix(t testing.TB) string {
	t.Helper()
	b := make([]byte, 4)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return "xdbt_" + hex.EncodeToString(b) + "_"
}

// connect opens a plain pgx connection to database name.
func connect(t *testing.T, server, name string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), databaseDSN(t, server, name))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func createDatabase(t *testing.T, server, name string) {
	t.Helper()
	conn := connect(t, server, maintenanceDB)
	_, err := conn.Exec(t.Context(), "CREATE DATABASE "+quoteIdent(name))
	require.NoError(t, err)
	t.Cleanup(func() { dropDatabases(t, server, name) })
}

// dropDatabases drops every database whose name starts with prefix.
func dropDatabases(t testing.TB, server, prefix string) {
	t.Helper()
	ctx := context.Background()

	conn, err := pgx.Connect(ctx, databaseDSN(t, server, maintenanceDB))
	if err != nil {
		t.Errorf("drop databases %s*: %v", prefix, err)
		return
	}
	defer func() { _ = conn.Close(ctx) }()

	rows, err := conn.Query(ctx, "SELECT datname FROM pg_database WHERE left(datname, length($1)) = $1", prefix)
	if err != nil {
		t.Errorf("list databases %s*: %v", prefix, err)
		return
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Errorf("list databases %s*: %v", prefix, err)
		return
	}

	for _, name := range names {
		if !strings.HasPrefix(name, "xdbt_") {
			continue
		}
		_, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+quoteIdent(name)+" WITH (FORCE)")
		if err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
	}
}
