package duckdb_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

func TestPlanSQLIsPlainDuckDB(t *testing.T) {
	ctx := t.Context()
	store, _ := openStore(t, ":memory:")

	posts := xdb.Schema("posts",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("slug", xdb.String, xdb.Unique),
		xdb.Field("at", xdb.Time),
		xdb.Field("doc", xdb.JSON),
		xdb.Edge("author", "users", xdb.Single, xdb.Required),
		xdb.Edge("tags", "tags"),
	)
	plan, err := store.Plan(ctx, "", posts)
	require.NoError(t, err)

	want := []string{
		"CREATE TABLE posts (\n" +
			"  id TEXT NOT NULL PRIMARY KEY,\n" +
			"  \"at\" TIMESTAMPTZ,\n" +
			"  doc JSON,\n" +
			"  slug TEXT,\n" +
			"  title TEXT NOT NULL,\n" +
			"  author_id TEXT NOT NULL,\n" +
			"  _version BIGINT NOT NULL DEFAULT 1,\n" +
			"  _updated TIMESTAMPTZ NOT NULL\n" +
			")",
		`CREATE UNIQUE INDEX IF NOT EXISTS "posts.slug_idx" ON posts (slug)`,
		`CREATE INDEX IF NOT EXISTS "posts.author_id_idx" ON posts (author_id)`,
		"CREATE TABLE IF NOT EXISTS posts_edges (\n" +
			"  src TEXT NOT NULL,\n" +
			"  rel TEXT NOT NULL,\n" +
			"  dst TEXT NOT NULL,\n" +
			"  props JSON,\n" +
			"  _updated TIMESTAMPTZ NOT NULL,\n" +
			"  PRIMARY KEY (src, rel, dst)\n" +
			")",
		`CREATE INDEX IF NOT EXISTS "posts_edges.rel_dst_idx" ON posts_edges (rel, dst)`,
	}
	got := plan.SQL()
	require.GreaterOrEqual(t, len(got), len(want))
	assert.Equal(t, want, got[:len(want)])
}

// migration is one schema change with data in the tables.
type migration struct {
	name string
	from xdb.SchemaDef
	to   xdb.SchemaDef
	put  []xdb.AttrPair
	link string // tag ID to link along "tag"
	want map[string]xdb.Value
	fail error
}

func migrations() []migration {
	indexed := xdb.Field("keep", xdb.String, xdb.Indexed)
	base := func(opts ...xdb.SchemaOption) xdb.SchemaDef {
		return xdb.Schema("things", append([]xdb.SchemaOption{indexed}, opts...)...)
	}
	str := xdb.StringVal

	return []migration{
		{
			name: "several changes next to indexes",
			from: base(xdb.Field("a", xdb.String, xdb.Indexed), xdb.Field("b", xdb.String, xdb.Unique), xdb.Field("c", xdb.Int)),
			to: base(
				xdb.Field("a2", xdb.String, xdb.Indexed, xdb.RenamedFrom("a")),
				xdb.Field("c", xdb.String, xdb.Unique),
				xdb.Field("d", xdb.Int, xdb.Required, xdb.Default(xdb.IntVal(4)), xdb.Indexed),
			),
			put:  []xdb.AttrPair{xdb.Attr("a", "x"), xdb.Attr("b", "y"), xdb.Attr("c", 5)},
			want: map[string]xdb.Value{"a2": str("x"), "c": str("5"), "d": xdb.IntVal(4)},
		},
		{
			name: "required with default fills missing values",
			from: base(xdb.Field("a", xdb.String)),
			to:   base(xdb.Field("a", xdb.String, xdb.Required, xdb.Default(str("it's")))),
			want: map[string]xdb.Value{"a": str("it's")},
		},
		{
			name: "required without default fails on a missing value",
			from: base(xdb.Field("a", xdb.String)),
			to:   base(xdb.Field("a", xdb.String, xdb.Required)),
			fail: xdb.ErrSchemaViolation,
		},
		{
			name: "new required field fails on existing records",
			from: base(),
			to:   base(xdb.Field("a", xdb.String, xdb.Required)),
			fail: xdb.ErrSchemaViolation,
		},
		{
			name: "optional again",
			from: base(xdb.Field("a", xdb.String, xdb.Required)),
			to:   base(xdb.Field("a", xdb.String, xdb.Default(str("z")))),
			put:  []xdb.AttrPair{xdb.Attr("a", "x")},
			want: map[string]xdb.Value{"a": str("x")},
		},
		{
			name: "drop single edge",
			from: base(xdb.Edge("tag", "tags", xdb.Single)),
			to:   base(),
			put:  []xdb.AttrPair{xdb.Attr("tag", "go")},
			want: map[string]xdb.Value{},
		},
		{
			name: "drop many edge keeps a field named like its column",
			from: base(xdb.Edge("tag", "tags"), xdb.Field("tag_id", xdb.String)),
			to:   base(xdb.Field("tag_id", xdb.String)),
			put:  []xdb.AttrPair{xdb.Attr("tag_id", "mine")},
			link: "go",
			want: map[string]xdb.Value{"tag_id": str("mine")},
		},
		{
			name: "many edge to single",
			from: base(xdb.Edge("tag", "tags")),
			to:   base(xdb.Edge("tag", "tags", xdb.Single, xdb.Required)),
			link: "go",
			want: map[string]xdb.Value{"tag": str("go")},
		},
		{
			name: "dangling many edge to single fails",
			from: base(xdb.Edge("tag", "tags")),
			to:   base(xdb.Edge("tag", "tags", xdb.Single)),
			link: "missing",
			fail: xdb.ErrSchemaViolation,
		},
		{
			name: "polymorphic edge to single",
			from: base(xdb.Edge("tag", "*")),
			to:   base(xdb.Edge("tag", "tags", xdb.Single)),
			link: "go",
			want: map[string]xdb.Value{"tag": str("go")},
		},
		{
			name: "single edge to another target",
			from: base(xdb.Edge("tag", "tags", xdb.Single)),
			to:   base(xdb.Edge("tag", "things", xdb.Single)),
			put:  []xdb.AttrPair{xdb.Attr("tag", "go")},
			want: map[string]xdb.Value{},
		},
		{
			name: "names that are keywords",
			from: base(xdb.Field("order", xdb.String, xdb.Indexed), xdb.Field("group", xdb.Int)),
			to:   base(xdb.Field("select", xdb.String, xdb.RenamedFrom("order")), xdb.Field("group", xdb.Float, xdb.Unique)),
			put:  []xdb.AttrPair{xdb.Attr("order", "first"), xdb.Attr("group", 2)},
			want: map[string]xdb.Value{"select": str("first"), "group": xdb.FloatVal(2)},
		},
	}
}

func TestMigrationsKeepData(t *testing.T) {
	ctx := t.Context()
	const uri = "xdb:///things/1"
	tags := xdb.Schema("tags", xdb.Field("label", xdb.String))

	for _, m := range migrations() {
		t.Run(m.name, func(t *testing.T) {
			dir := t.TempDir()
			store, _ := openStore(t, dir)
			require.NoError(t, store.Define(ctx, tags))
			require.NoError(t, store.Define(ctx, m.from))
			_, err := store.Put(ctx, record(t, "xdb:///tags/go", xdb.Attr("label", "Go")))
			require.NoError(t, err)
			_, err = store.Put(ctx, record(t, uri, append(m.put, xdb.Attr("keep", "k"))...))
			require.NoError(t, err)
			if m.link != "" {
				require.NoError(t, store.Link(ctx, uri, "tag", "xdb:///tags/"+m.link))
			}

			plan, err := store.Plan(ctx, "", tags, m.to)
			require.NoError(t, err)
			err = store.Apply(ctx, plan, xdb.AllowDestructive)
			if m.fail != nil {
				require.ErrorIs(t, err, m.fail)
				def, err := store.GetSchema(ctx, "xdb:///things")
				require.NoError(t, err)
				assert.Empty(t, xdb.DiffSchemas([]xdb.SchemaDef{m.from}, []xdb.SchemaDef{def}))
				return
			}
			require.NoError(t, err)

			// Reopen, so that the change also replays from the WAL.
			require.NoError(t, store.Close())
			store, drv := openStore(t, dir)

			got, err := store.Get(ctx, uri)
			require.NoError(t, err)
			attrs := map[string]xdb.Value{}
			for name, v := range got.Attrs() {
				attrs[name] = v
			}
			m.want["keep"] = xdb.StringVal("k")
			assert.Equal(t, m.want, attrs)
			assert.Equal(t, indexColumns(m.to), storedIndexes(t, drv))

			_, err = store.Patch(ctx, record(t, uri, xdb.Attr("keep", "k2")))
			require.NoError(t, err)
			again, err := store.Plan(ctx, "", tags, m.to)
			require.NoError(t, err)
			assert.True(t, again.IsEmpty())
		})
	}
}

// indexColumns returns the wanted index names of the columns of def.
func indexColumns(def xdb.SchemaDef) []string {
	names := map[string]bool{}
	for name, f := range def.Fields() {
		if f.Indexed() {
			names[name] = true
		}
	}
	for name, e := range def.Edges() {
		if e.Cardinality() == xdb.Single {
			names[name+"_id"] = true
		}
	}
	return sortedIndexNames(names)
}

func TestMigrationMovesLinks(t *testing.T) {
	ctx := t.Context()
	const uri = "xdb:///things/1"

	cases := []struct {
		name string
		from xdb.SchemaOption
		to   xdb.SchemaOption
		want []string
	}{
		{"single to many", xdb.Edge("tag", "tags", xdb.Single), xdb.Edge("tag", "tags"), []string{"xdb:///tags/go"}},
		{"single to any", xdb.Edge("tag", "tags", xdb.Single), xdb.Edge("tag", "*"), []string{"xdb:///tags/go"}},
		{"typed to any", xdb.Edge("tag", "tags"), xdb.Edge("tag", "*"), []string{"xdb:///tags/go"}},
		{"any to typed", xdb.Edge("tag", "*"), xdb.Edge("tag", "tags"), []string{"xdb:///tags/go"}},
		{"other target", xdb.Edge("tag", "tags"), xdb.Edge("tag", "things"), []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, drv := openStore(t, ":memory:")
			tags := xdb.Schema("tags", xdb.Field("label", xdb.String))
			require.NoError(t, store.Define(ctx, tags))
			require.NoError(t, store.Define(ctx, xdb.Schema("things", tc.from, xdb.Edge("also", "things"))))
			_, err := store.Put(ctx, record(t, "xdb:///tags/go", xdb.Attr("label", "Go")))
			require.NoError(t, err)
			_, err = store.Put(ctx, record(t, uri))
			require.NoError(t, err)

			src, err := xdb.ParseURI(uri)
			require.NoError(t, err)
			dst, err := xdb.ParseURI("xdb:///tags/go")
			require.NoError(t, err)
			require.NoError(t, drv.Link(ctx, src, "tag", dst, nil))
			require.NoError(t, store.Link(ctx, uri, "also", uri))

			plan, err := store.Plan(ctx, "", tags, xdb.Schema("things", tc.to, xdb.Edge("also", "things")))
			require.NoError(t, err)
			require.NoError(t, store.Apply(ctx, plan, xdb.AllowDestructive))

			assert.Equal(t, tc.want, targets(t, store, uri, "tag"))
			assert.Equal(t, []string{uri}, targets(t, store, uri, "also"))
		})
	}
}

func targets(t *testing.T, store *xdb.Store, src, edge string) []string {
	t.Helper()

	page, err := store.Neighbors(t.Context(), src, edge)
	require.NoError(t, err)
	out := []string{}
	for l := range page.All() {
		out = append(out, l.Dst().String())
	}
	return out
}

func TestModeChangeRecreatesTable(t *testing.T) {
	ctx := t.Context()
	store, _ := openStore(t, ":memory:")
	strict := xdb.Schema("things", xdb.Field("a", xdb.String, xdb.Indexed))
	kv := xdb.Schema("things", xdb.ModeKV)

	for _, def := range []xdb.SchemaDef{strict, kv, strict} {
		plan, err := store.Plan(ctx, "", def)
		require.NoError(t, err)
		require.NoError(t, store.Apply(ctx, plan, xdb.AllowDestructive))

		page, err := store.List(ctx, "xdb:///things")
		require.NoError(t, err)
		assert.Zero(t, page.Total())
		_, err = store.Put(ctx, record(t, "xdb:///things/1", xdb.Attr("a", "x")))
		require.NoError(t, err)
	}
}
