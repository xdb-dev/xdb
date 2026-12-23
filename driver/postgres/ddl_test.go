package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

// ddl runs [dialect.DDL] for one change of def.
func ddl(t *testing.T, kind xdb.ChangeKind, def xdb.SchemaDef, target string, destructive bool) []string {
	t.Helper()
	d := &dialect{}
	change := xdb.NewChange(kind, def.URI(), target, "test", destructive)

	stmts, err := d.DDL(change, &def)
	require.NoError(t, err)
	return stmts
}

func TestDDLCreateColumnTable(t *testing.T) {
	def := xdb.Schema("articles",
		xdb.Description("Articles"),
		xdb.Field("title", xdb.String, xdb.Required, xdb.Description("Headline")),
		xdb.Field("status", xdb.String, xdb.Indexed, xdb.Default(xdb.StringVal("draft"))),
		xdb.Field("views", xdb.Int, xdb.Default(xdb.IntVal(0))),
		xdb.Field("slug", xdb.String, xdb.Unique),
		xdb.Field("score", xdb.Float),
		xdb.Field("live", xdb.Bool, xdb.Default(xdb.BoolVal(true))),
		xdb.Field("blob", xdb.Bytes),
		xdb.Field("at", xdb.Time),
		xdb.Field("doc", xdb.JSON),
	)

	stmts := ddl(t, xdb.ChangeCreateSchema, def, "", false)
	require.Len(t, stmts, 6)

	assert.Equal(t, `CREATE TABLE articles (
  id TEXT COLLATE "C" PRIMARY KEY,
  at TIMESTAMPTZ,
  blob BYTEA,
  doc JSONB,
  live BOOLEAN DEFAULT TRUE,
  score DOUBLE PRECISION,
  slug TEXT COLLATE "C",
  status TEXT COLLATE "C" DEFAULT 'draft',
  title TEXT COLLATE "C" NOT NULL,
  views BIGINT DEFAULT 0,
  _version BIGINT NOT NULL DEFAULT 1,
  _updated TIMESTAMPTZ NOT NULL DEFAULT now()
)`, stmts[0])
	assert.Equal(t, "CREATE UNIQUE INDEX IF NOT EXISTS ix_articles_slug ON articles (slug)", stmts[1])
	assert.Equal(t, "CREATE INDEX IF NOT EXISTS ix_articles_status ON articles (status)", stmts[2])
	assert.Equal(t, "COMMENT ON TABLE articles IS 'Articles'", stmts[3])
	assert.Equal(t, "COMMENT ON COLUMN articles.title IS 'Headline'", stmts[4])
	assert.Contains(t, stmts[5], "'xdb:ref articles'", "a new column table attaches the foreign keys that wait for it")
}

func TestDDLCreateKVTable(t *testing.T) {
	def := xdb.Schema("prefs",
		xdb.ModeKV,
		xdb.Description("Per-user preferences"),
	)

	stmts := ddl(t, xdb.ChangeCreateSchema, def, "", false)
	require.Len(t, stmts, 2)
	assert.Equal(t, `CREATE TABLE prefs (
  id TEXT COLLATE "C" NOT NULL,
  attr TEXT COLLATE "C" NOT NULL,
  value JSONB NOT NULL,
  _version BIGINT NOT NULL,
  _updated TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (id, attr)
)`, stmts[0])
	assert.Equal(t, "COMMENT ON TABLE prefs IS 'Per-user preferences'", stmts[1])
}

func TestDDLCreateWithEdges(t *testing.T) {
	def := xdb.Schema("posts",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Edge("author", "users", xdb.Single, xdb.Required),
		xdb.Edge("tags", "tags"),
	)

	stmts := ddl(t, xdb.ChangeCreateSchema, def, "", false)
	joined := strings.Join(stmts, "\n;\n")

	assert.Contains(t, stmts[0], "  title TEXT COLLATE \"C\" NOT NULL,\n  author_id TEXT COLLATE \"C\" NOT NULL,\n")
	assert.Contains(t, joined, "COMMENT ON COLUMN posts.author_id IS 'xdb:ref users'")
	assert.Contains(t, joined, "ALTER TABLE posts ADD CONSTRAINT posts_author_id_fkey FOREIGN KEY (author_id) REFERENCES users (id)")
	assert.Contains(t, joined, "to_regclass('users')")
	assert.Contains(t, joined, `CREATE TABLE IF NOT EXISTS posts_edges (
  src TEXT COLLATE "C" NOT NULL REFERENCES posts (id) ON DELETE CASCADE,
  rel TEXT COLLATE "C" NOT NULL,
  dst TEXT COLLATE "C" NOT NULL,
  props JSONB,
  _updated TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (src, rel, dst)
)`)
	assert.Contains(t, joined, "CREATE INDEX IF NOT EXISTS ix_posts_edges_rel_dst ON posts_edges (rel, dst)")
	assert.Contains(t, joined, "'xdb:ref posts'", "a new column table attaches the foreign keys that wait for it")
}

func TestDDLCreateKVWithManyEdges(t *testing.T) {
	def := xdb.Schema("bag",
		xdb.ModeKV,
		xdb.Edge("refs", "*"),
	)

	stmts := ddl(t, xdb.ChangeCreateSchema, def, "", false)
	joined := strings.Join(stmts, "\n;\n")

	assert.Contains(t, joined, "PRIMARY KEY (id, attr)")
	assert.Contains(t, joined, "CREATE TABLE IF NOT EXISTS bag_edges (\n  src TEXT COLLATE \"C\" NOT NULL,\n")
	assert.NotContains(t, joined, "REFERENCES bag", "a KV owner has no unique id to reference")
}

func TestDDLReservedNames(t *testing.T) {
	def := xdb.Schema("order",
		xdb.Field("user", xdb.String),
	)

	stmts := ddl(t, xdb.ChangeCreateSchema, def, "", false)
	assert.True(t, strings.HasPrefix(stmts[0], `CREATE TABLE "order" (`), stmts[0])
	assert.Contains(t, stmts[0], `  "user" TEXT COLLATE "C",`)
}

func TestDDLDropSchema(t *testing.T) {
	plain := xdb.Schema("notes", xdb.Field("title", xdb.String))
	assert.Equal(t,
		[]string{"DROP TABLE IF EXISTS notes CASCADE"},
		ddl(t, xdb.ChangeDropSchema, plain, "", true),
	)

	withEdges := xdb.Schema("tasks", xdb.Edge("blocks", "tasks"))
	assert.Equal(t,
		[]string{
			"DROP TABLE IF EXISTS tasks_edges",
			"DROP TABLE IF EXISTS tasks CASCADE",
		},
		ddl(t, xdb.ChangeDropSchema, withEdges, "", true),
	)
}

func TestDDLFields(t *testing.T) {
	at := time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)
	def := xdb.Schema("tags",
		xdb.Field("label", xdb.String, xdb.Required),
		xdb.Field("weight", xdb.Int, xdb.Indexed, xdb.Default(xdb.IntVal(1))),
		xdb.Field("slug", xdb.String, xdb.Required, xdb.Default(xdb.StringVal("it's"))),
		xdb.Field("seen", xdb.Time, xdb.Default(xdb.TimeVal(at))),
		xdb.Field("raw", xdb.Bytes, xdb.Default(xdb.BytesVal([]byte{0xca, 0xfe}))),
		xdb.Field("meta", xdb.JSON, xdb.Default(xdb.JSONVal([]byte(`{"a": 1}`)))),
		xdb.Field("summary", xdb.String, xdb.RenamedFrom("excerpt")),
	)

	cases := []struct {
		name   string
		kind   xdb.ChangeKind
		target string
		want   []string
	}{
		{
			name:   "add_field_with_default",
			kind:   xdb.ChangeAddField,
			target: "weight",
			want:   []string{"ALTER TABLE tags ADD COLUMN IF NOT EXISTS weight BIGINT DEFAULT 1"},
		},
		{
			name:   "add_required_field_backfills_default",
			kind:   xdb.ChangeAddField,
			target: "slug",
			want:   []string{`ALTER TABLE tags ADD COLUMN IF NOT EXISTS slug TEXT COLLATE "C" NOT NULL DEFAULT 'it''s'`},
		},
		{
			name:   "add_time_field",
			kind:   xdb.ChangeAddField,
			target: "seen",
			want:   []string{"ALTER TABLE tags ADD COLUMN IF NOT EXISTS seen TIMESTAMPTZ DEFAULT '2024-01-02T03:04:05Z'::timestamptz"},
		},
		{
			name:   "add_bytes_field",
			kind:   xdb.ChangeAddField,
			target: "raw",
			want:   []string{`ALTER TABLE tags ADD COLUMN IF NOT EXISTS raw BYTEA DEFAULT '\xcafe'::bytea`},
		},
		{
			name:   "add_json_field",
			kind:   xdb.ChangeAddField,
			target: "meta",
			want:   []string{`ALTER TABLE tags ADD COLUMN IF NOT EXISTS meta JSONB DEFAULT '{"a":1}'::jsonb`},
		},
		{
			name:   "drop_field",
			kind:   xdb.ChangeDropField,
			target: "body",
			want:   []string{"ALTER TABLE tags DROP COLUMN IF EXISTS body"},
		},
		{
			name:   "add_index",
			kind:   xdb.ChangeAddIndex,
			target: "weight",
			want:   []string{"CREATE INDEX IF NOT EXISTS ix_tags_weight ON tags (weight)"},
		},
		{
			name:   "drop_index",
			kind:   xdb.ChangeDropIndex,
			target: "weight",
			want:   []string{"DROP INDEX IF EXISTS ix_tags_weight"},
		},
		{
			name:   "rename_field",
			kind:   xdb.ChangeRenameField,
			target: "summary",
			want: []string{
				"ALTER TABLE tags RENAME COLUMN excerpt TO summary",
				"ALTER INDEX IF EXISTS ix_tags_excerpt RENAME TO ix_tags_summary",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ddl(t, tc.kind, def, tc.target, false))
		})
	}
}

func TestDDLAlterField(t *testing.T) {
	def := xdb.Schema("tags",
		xdb.Field("weight", xdb.Float, xdb.Required, xdb.Default(xdb.FloatVal(1.5))),
		xdb.Field("note", xdb.String),
	)

	required := ddl(t, xdb.ChangeAlterField, def, "weight", true)
	joined := strings.Join(required, "\n;\n")
	assert.Contains(t, joined, "<> 'double precision'")
	assert.Contains(t, joined, "ALTER TABLE tags ALTER COLUMN weight TYPE DOUBLE PRECISION USING")
	assert.Contains(t, joined, "ALTER TABLE tags ALTER COLUMN weight SET DEFAULT 1.5")
	assert.Contains(t, joined, "UPDATE tags SET weight = 1.5 WHERE weight IS NULL")
	assert.Contains(t, joined, "ALTER TABLE tags ALTER COLUMN weight SET NOT NULL")

	optional := ddl(t, xdb.ChangeAlterField, def, "note", false)
	joined = strings.Join(optional, "\n;\n")
	assert.Contains(t, joined, "ALTER TABLE tags ALTER COLUMN note DROP DEFAULT")
	assert.Contains(t, joined, "ALTER TABLE tags ALTER COLUMN note DROP NOT NULL")
	assert.Contains(t, joined, "COMMENT ON COLUMN tags.note IS NULL")
}

func TestDDLEdges(t *testing.T) {
	def := xdb.Schema("posts",
		xdb.Field("title", xdb.String),
		xdb.Edge("author", "users", xdb.Single),
		xdb.Edge("tags", "tags"),
	)

	single := strings.Join(ddl(t, xdb.ChangeAddEdge, def, "author", false), "\n;\n")
	assert.Contains(t, single, `ALTER TABLE posts ADD COLUMN IF NOT EXISTS author_id TEXT COLLATE "C"`)
	assert.Contains(t, single, "COMMENT ON COLUMN posts.author_id IS 'xdb:ref users'")
	assert.Contains(t, single, "FOREIGN KEY (author_id) REFERENCES users (id)")

	many := ddl(t, xdb.ChangeAddEdge, def, "tags", false)
	assert.Contains(t, strings.Join(many, "\n;\n"), "CREATE TABLE IF NOT EXISTS posts_edges (")

	dropMany := ddl(t, xdb.ChangeDropEdge, def, "mentions", true)
	joined := strings.Join(dropMany, "\n;\n")
	assert.Contains(t, joined, "ALTER TABLE posts DROP COLUMN IF EXISTS mentions_id")
	assert.Contains(t, joined, "DELETE FROM posts_edges WHERE rel = 'mentions'")

	lastMany := xdb.Schema("posts", xdb.Field("title", xdb.String))
	dropLast := ddl(t, xdb.ChangeDropEdge, lastMany, "tags", true)
	assert.Contains(t, dropLast, "DROP TABLE IF EXISTS posts_edges")

	alterSingle := strings.Join(ddl(t, xdb.ChangeAlterEdge, def, "author", true), "\n;\n")
	assert.Contains(t, alterSingle, "ALTER TABLE posts DROP CONSTRAINT IF EXISTS posts_author_id_fkey")
	assert.Contains(t, alterSingle, "UPDATE posts SET author_id = NULL")
	assert.Contains(t, alterSingle, "ALTER TABLE posts ALTER COLUMN author_id DROP NOT NULL")
	assert.Contains(t, alterSingle, "DELETE FROM posts_edges WHERE rel = 'author'")

	alterMany := strings.Join(ddl(t, xdb.ChangeAlterEdge, def, "tags", true), "\n;\n")
	assert.Contains(t, alterMany, "ALTER TABLE posts DROP COLUMN IF EXISTS tags_id")
	assert.Contains(t, alterMany, "DELETE FROM posts_edges WHERE rel = 'tags'")

	describeMany := strings.Join(ddl(t, xdb.ChangeAlterEdge, def, "tags", false), "\n;\n")
	assert.NotContains(t, describeMany, "DELETE FROM", "a safe edge change keeps its links")
}

func TestDDLAlterSchema(t *testing.T) {
	strict := xdb.Schema("notes", xdb.Field("title", xdb.String))
	stmts := ddl(t, xdb.ChangeAlterSchema, strict, "", true)
	joined := strings.Join(stmts, "\n;\n")
	assert.Contains(t, joined, "cardinality(conkey) = 2", "a strict table converts a KV table back")
	assert.Contains(t, joined, "COMMENT ON TABLE notes IS NULL")

	kv := xdb.Schema("notes", xdb.ModeKV)
	joined = strings.Join(ddl(t, xdb.ChangeAlterSchema, kv, "", true), "\n;\n")
	assert.Contains(t, joined, "cardinality(conkey) = 1", "a KV schema converts a column table")
}

func TestDDLKVSkipsColumns(t *testing.T) {
	kv := xdb.Schema("prefs", xdb.ModeKV)

	stmts := ddl(t, xdb.ChangeDropField, kv, "theme", true)
	for _, s := range stmts {
		assert.NotContains(t, s, "DROP COLUMN", "a KV table has no field columns")
	}
}

func TestDDLRejectsNilDef(t *testing.T) {
	d := &dialect{}
	def := xdb.Schema("tags")
	change := xdb.NewChange(xdb.ChangeCreateSchema, def.URI(), "", "", false)

	_, err := d.DDL(change, nil)
	require.ErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestDDLUnknownKind(t *testing.T) {
	d := &dialect{}
	def := xdb.Schema("tags")
	change := xdb.NewChange(xdb.ChangeKind("rewrite"), def.URI(), "", "", false)

	_, err := d.DDL(change, &def)
	require.ErrorIs(t, err, xdb.ErrUnsupported)
}
