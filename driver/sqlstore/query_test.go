package sqlstore

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

func postsSchema() xdb.SchemaDef {
	return xdb.Schema("posts",
		xdb.Field("title", xdb.String),
		xdb.Field("views", xdb.Int),
		xdb.Field("score", xdb.Float),
		xdb.Field("published", xdb.Bool),
		xdb.Field("created", xdb.Time),
		xdb.Edge("author", "users", xdb.Single),
		xdb.Edge("tags", "tags"),
	)
}

type filterCase struct {
	name    string
	def     xdb.SchemaDef
	alias   string
	filter  xdb.Filter
	lite    string
	liteArg []any
	pg      string
	pgArg   []any
	wantErr error
}

func TestCompileFilter(t *testing.T) {
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []filterCase{
		{
			name:    "eq string",
			filter:  xdb.Eq("title", "a"),
			lite:    "title = ?",
			liteArg: []any{"a"},
			pg:      "title = $1",
			pgArg:   []any{"a"},
		},
		{
			name:    "ne",
			filter:  xdb.Ne("views", 3),
			lite:    "views <> ?",
			liteArg: []any{int64(3)},
			pg:      "views <> $1",
			pgArg:   []any{int64(3)},
		},
		{
			name:    "gt gte lt lte",
			filter:  xdb.And(xdb.Gt("views", 1), xdb.Gte("views", 2), xdb.Lt("views", 3), xdb.Lte("views", 4)),
			lite:    "(views > ? AND views >= ? AND views < ? AND views <= ?)",
			liteArg: []any{int64(1), int64(2), int64(3), int64(4)},
			pg:      "(views > $1 AND views >= $2 AND views < $3 AND views <= $4)",
			pgArg:   []any{int64(1), int64(2), int64(3), int64(4)},
		},
		{
			name:    "in",
			filter:  xdb.In("title", "a", "b"),
			lite:    "title IN (?, ?)",
			liteArg: []any{"a", "b"},
			pg:      "title = ANY($1)",
			pgArg:   []any{[]any{"a", "b"}},
		},
		{
			name:    "in drops incompatible operands",
			filter:  xdb.In("views", "x", 2),
			lite:    "views IN (?)",
			liteArg: []any{int64(2)},
			pg:      "views = ANY($1)",
			pgArg:   []any{[]any{int64(2)}},
		},
		{
			name:   "in with no compatible operands",
			filter: xdb.In("views", "x"),
			lite:   "views <> views",
			pg:     "views <> views",
		},
		{
			name:    "contains",
			filter:  xdb.Contains("title", "SQL"),
			lite:    "instr(title, ?) > 0",
			liteArg: []any{"SQL"},
			pg:      "strpos(title, $1) > 0",
			pgArg:   []any{"SQL"},
		},
		{
			name:    "starts and ends with",
			filter:  xdb.Or(xdb.StartsWith("title", "a"), xdb.EndsWith("title", "z")),
			lite:    "(starts_with(title, ?) OR ends_with(title, ?))",
			liteArg: []any{"a", "z"},
			pg:      "(starts_with(title, $1) OR ends_with(title, $2))",
			pgArg:   []any{"a", "z"},
		},
		{
			name:   "contains on a non-string column",
			filter: xdb.Contains("views", "1"),
			lite:   "views <> views",
			pg:     "views <> views",
		},
		{
			name:   "is null",
			filter: xdb.And(xdb.IsNull("title", true), xdb.IsNull("views", false)),
			lite:   "(title IS NULL AND views IS NOT NULL)",
			pg:     "(title IS NULL AND views IS NOT NULL)",
		},
		{
			name:    "not",
			filter:  xdb.Not(xdb.Eq("title", "a")),
			lite:    "NOT (title = ?)",
			liteArg: []any{"a"},
			pg:      "NOT (title = $1)",
			pgArg:   []any{"a"},
		},
		{
			name:   "empty and",
			filter: xdb.And(),
			lite:   "1=1",
			pg:     "1=1",
		},
		{
			name:   "empty or",
			filter: xdb.Or(),
			lite:   "1=0",
			pg:     "1=0",
		},
		{
			name:   "zero filter",
			filter: xdb.Filter{},
			lite:   "1=1",
			pg:     "1=1",
		},
		{
			name:    "single edge maps to its column",
			filter:  xdb.Eq("author", "u-1"),
			lite:    "author_id = ?",
			liteArg: []any{"u-1"},
			pg:      "author_id = $1",
			pgArg:   []any{"u-1"},
		},
		{
			name:    "system fields",
			filter:  xdb.And(xdb.Eq("id", "p-1"), xdb.Gt("_version", 2)),
			lite:    "(id = ? AND _version > ?)",
			liteArg: []any{"p-1", int64(2)},
			pg:      "(id = $1 AND _version > $2)",
			pgArg:   []any{"p-1", int64(2)},
		},
		{
			name:    "string operand on a time column",
			filter:  xdb.Gt("_updated", "2026-01-01T00:00:00Z"),
			lite:    "_updated > ?",
			liteArg: []any{"2026-01-01T00:00:00Z"},
			pg:      "_updated > $1",
			pgArg:   []any{jan},
		},
		{
			name:    "int operand on a float column",
			filter:  xdb.Gt("score", 1),
			lite:    "score > ?",
			liteArg: []any{float64(1)},
			pg:      "score > $1",
			pgArg:   []any{float64(1)},
		},
		{
			name:    "bool operand",
			filter:  xdb.Eq("published", true),
			lite:    "published = ?",
			liteArg: []any{int64(1)},
			pg:      "published = $1",
			pgArg:   []any{true},
		},
		{
			name:   "eq with a mismatched kind is false or unknown",
			filter: xdb.Eq("title", 5),
			lite:   "title <> title",
			pg:     "title <> title",
		},
		{
			name:   "ne with a mismatched kind is true or unknown",
			filter: xdb.Ne("title", 5),
			lite:   "title = title",
			pg:     "title = title",
		},
		{
			name:    "numbering across nested terms",
			filter:  xdb.And(xdb.Eq("title", "a"), xdb.Or(xdb.In("views", 1, 2), xdb.Not(xdb.Eq("score", 1.5)))),
			lite:    "(title = ? AND (views IN (?, ?) OR NOT (score = ?)))",
			liteArg: []any{"a", int64(1), int64(2), 1.5},
			pg:      "(title = $1 AND (views = ANY($2) OR NOT (score = $3)))",
			pgArg:   []any{"a", []any{int64(1), int64(2)}, 1.5},
		},
		{
			name:    "alias prefixes columns",
			alias:   "t",
			filter:  xdb.And(xdb.Eq("title", "a"), xdb.Eq("id", "p")),
			lite:    "(t.title = ? AND t.id = ?)",
			liteArg: []any{"a", "p"},
			pg:      "(t.title = $1 AND t.id = $2)",
			pgArg:   []any{"a", "p"},
		},
		{
			name:    "unknown field in a strict schema",
			filter:  xdb.Eq("nope", "x"),
			wantErr: xdb.ErrInvalidFilter,
		},
		{
			name:    "filter construction error",
			filter:  xdb.Eq("title", struct{}{}),
			wantErr: xdb.ErrInvalidFilter,
		},
		{
			name:    "null operand",
			filter:  xdb.Eq("title", nil),
			wantErr: xdb.ErrInvalidFilter,
		},
	}

	for _, style := range []string{"?", "$"} {
		for _, tc := range tests {
			t.Run(style+" "+tc.name, func(t *testing.T) {
				d := newFakeDialect(style)
				def := tc.def
				if def.URI().Schema() == "" {
					def = postsSchema()
				}

				b := newBuilder(d)
				got, err := compileFilter(b, tc.filter, newLayout(def).resolver(tc.alias))

				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("err = %v, want %v", err, tc.wantErr)
					}
					return
				}
				if err != nil {
					t.Fatalf("compileFilter: %v", err)
				}

				wantSQL, wantArgs := tc.lite, tc.liteArg
				if style == "$" {
					wantSQL, wantArgs = tc.pg, tc.pgArg
				}
				if got != wantSQL {
					t.Errorf("sql = %q, want %q", got, wantSQL)
				}
				if len(wantArgs) == 0 && len(b.args) == 0 {
					return
				}
				if !reflect.DeepEqual(b.args, wantArgs) {
					t.Errorf("args = %#v, want %#v", b.args, wantArgs)
				}
			})
		}
	}
}

func TestCompileOrder(t *testing.T) {
	tests := []struct {
		name    string
		def     xdb.SchemaDef
		alias   string
		order   []string
		want    string
		wantErr error
	}{
		{name: "default", want: "id ASC"},
		{name: "descending", order: []string{"-views"}, want: "views DESC NULLS LAST, id ASC"},
		{name: "id given", order: []string{"title", "-id"}, want: "title ASC NULLS FIRST, id DESC"},
		{name: "system field", order: []string{"-_updated"}, want: "_updated DESC, id ASC"},
		{name: "single edge", order: []string{"author"}, want: "author_id ASC NULLS FIRST, id ASC"},
		{name: "alias", alias: "t", order: []string{"title"}, want: "t.title ASC NULLS FIRST, t.id ASC"},
		{name: "unknown field", order: []string{"bad"}, wantErr: xdb.ErrInvalidArgument},
		{name: "empty field", order: []string{"-"}, wantErr: xdb.ErrInvalidArgument},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			def := tc.def
			if def.URI().Schema() == "" {
				def = postsSchema()
			}

			got, err := compileOrder(tc.order, newLayout(def).resolver(tc.alias))
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("compileOrder: %v", err)
			}
			if got != tc.want {
				t.Errorf("order = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuilderInContinuesNumbering(t *testing.T) {
	d := newFakeDialect("$")
	b := newBuilder(d)

	first := b.bind("x")
	in := b.in("col", []any{1, 2})
	last := b.bind("y")

	got := first + " " + in + " " + last
	want := "$1 col = ANY($2) $3"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if len(b.args) != 3 {
		t.Errorf("args = %d, want 3", len(b.args))
	}
}
