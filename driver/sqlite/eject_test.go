package sqlite_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/ncruces/go-sqlite3/driver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

// TestEjectability checks that a namespace database stays a plain SQLite
// database: with the xdb catalog and event log dropped, plain SQL still
// reads every record, edge, and attribute, and the foreign keys and indexes
// still hold.
func TestEjectability(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	store := openStore(t, dir)
	migrate(t, store,
		xdb.Schema("users",
			xdb.Field("email", xdb.String, xdb.Required, xdb.Unique),
			xdb.Field("name", xdb.String, xdb.Required),
		),
		xdb.Schema("tags",
			xdb.Field("label", xdb.String, xdb.Required),
		),
		xdb.Schema("posts",
			xdb.Field("title", xdb.String, xdb.Required),
			xdb.Field("status", xdb.String, xdb.Indexed, xdb.Default(xdb.StringVal("draft"))),
			xdb.Field("views", xdb.Int),
			xdb.Edge("author", "users", xdb.Single, xdb.Required),
			xdb.Edge("tags", "tags"),
		),
		xdb.Schema("prefs", xdb.ModeKV),
	)

	put(t, store, "xdb:///users/u-1", xdb.Attr("email", "ada@example.com"), xdb.Attr("name", "Ada"))
	put(t, store, "xdb:///users/u-2", xdb.Attr("email", "alan@example.com"), xdb.Attr("name", "Alan"))
	put(t, store, "xdb:///tags/go", xdb.Attr("label", "Go"))
	put(t, store, "xdb:///tags/db", xdb.Attr("label", "Databases"))
	put(t, store, "xdb:///posts/p-1",
		xdb.Attr("title", "First principles"),
		xdb.Attr("author", "u-1"),
		xdb.Attr("views", 10),
	)
	put(t, store, "xdb:///posts/p-2",
		xdb.Attr("title", "Second"),
		xdb.Attr("status", "published"),
		xdb.Attr("author", "u-2"),
	)
	require.NoError(t, store.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/go"))
	require.NoError(t, store.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/db"))
	require.NoError(t, store.Link(ctx, "xdb:///posts/p-2", "tags", "xdb:///tags/go"))

	prefs, err := xdb.NewRecord("xdb:///prefs/u-1",
		xdb.Attr("theme", "dark"),
		xdb.Attr("editor.tab_size", 2),
	)
	require.NoError(t, err)
	_, err = store.Patch(ctx, prefs)
	require.NoError(t, err)

	require.NoError(t, store.Close())

	db, err := sql.Open("sqlite3", "file:"+filepath.Join(dir, "main.db")+"?_pragma=foreign_keys(1)")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	_, err = db.ExecContext(ctx, "DROP TABLE _xdb_schemas; DROP TABLE _xdb_events;")
	require.NoError(t, err)

	t.Run("NoSystemTablesLeft", func(t *testing.T) {
		tables := queryStrings(t, db,
			"SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
		assert.Equal(t, []string{"posts", "posts_edges", "prefs", "tags", "users"}, tables)
	})

	t.Run("JoinSingleEdge", func(t *testing.T) {
		got := queryStrings(t, db, `
			SELECT p.id || ' ' || p.title || ' by ' || u.name || ' (' || p.status || ')'
			FROM posts p
			JOIN users u ON u.id = p.author_id
			ORDER BY p.id`)
		assert.Equal(t, []string{
			"p-1 First principles by Ada (draft)",
			"p-2 Second by Alan (published)",
		}, got)
	})

	t.Run("JoinManyEdges", func(t *testing.T) {
		got := queryStrings(t, db, `
			SELECT e.src || ' -> ' || t.label
			FROM posts_edges e
			JOIN tags t ON t.id = e.dst
			WHERE e.rel = 'tags'
			ORDER BY e.src, t.label`)
		assert.Equal(t, []string{
			"p-1 -> Databases",
			"p-1 -> Go",
			"p-2 -> Go",
		}, got)
	})

	t.Run("ReadKVAttributes", func(t *testing.T) {
		got := queryStrings(t, db, `
			SELECT attr || '=' || (value ->> '$')
			FROM prefs
			WHERE id = 'u-1'
			ORDER BY attr`)
		assert.Equal(t, []string{"editor.tab_size=2", "theme=dark"}, got)
	})

	t.Run("TypedColumns", func(t *testing.T) {
		var views int64
		var version int64
		var updated string
		err := db.QueryRowContext(ctx,
			"SELECT views, _version, _updated FROM posts WHERE id = 'p-1'",
		).Scan(&views, &version, &updated)
		require.NoError(t, err)
		assert.Equal(t, int64(10), views)
		assert.Equal(t, int64(1), version)
		assert.Regexp(t, `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{9}Z$`, updated)
	})

	t.Run("ForeignKeysHold", func(t *testing.T) {
		fks := queryStrings(t, db,
			`SELECT "from" || ' -> ' || "table" || '.' || "to" FROM pragma_foreign_key_list('posts')`)
		assert.Equal(t, []string{"author_id -> users.id"}, fks)

		violations := queryStrings(t, db, "SELECT \"table\" FROM pragma_foreign_key_check")
		assert.Empty(t, violations)

		_, err := db.ExecContext(ctx,
			"INSERT INTO posts (id, title, author_id, _updated) VALUES ('p-3', 'T', 'u-missing', '2026-01-01T00:00:00.000000000Z')")
		require.ErrorContains(t, err, "FOREIGN KEY constraint failed")

		_, err = db.ExecContext(ctx, "DELETE FROM users WHERE id = 'u-1'")
		require.ErrorContains(t, err, "FOREIGN KEY constraint failed")
	})

	t.Run("IndexesHold", func(t *testing.T) {
		indexes := queryStrings(t, db, `
			SELECT name FROM sqlite_schema
			WHERE type = 'index' AND name NOT LIKE 'sqlite_%'
			ORDER BY name`)
		assert.Equal(t, []string{
			"posts.author_id_idx",
			"posts.status_idx",
			"posts_edges.rel_dst_idx",
			"users.email_idx",
		}, indexes)

		_, err := db.ExecContext(ctx,
			"INSERT INTO users (id, email, name, _updated) VALUES ('u-3', 'ada@example.com', 'Copy', '2026-01-01T00:00:00.000000000Z')")
		require.ErrorContains(t, err, "UNIQUE constraint failed")

		var id, parent, unused int64
		var detail string
		err = db.QueryRowContext(ctx,
			"EXPLAIN QUERY PLAN SELECT id FROM posts WHERE status = 'draft'",
		).Scan(&id, &parent, &unused, &detail)
		require.NoError(t, err)
		assert.Contains(t, detail, "posts.status_idx")
	})

	t.Run("IntegrityCheck", func(t *testing.T) {
		assert.Equal(t, []string{"ok"}, queryStrings(t, db, "PRAGMA integrity_check"))
	})
}

func queryStrings(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()

	rows, err := db.QueryContext(t.Context(), query)
	require.NoError(t, err, query)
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
