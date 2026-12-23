package xdb

import (
	"fmt"
	"strings"
	"testing"
)

type wantChange struct {
	kind        ChangeKind
	schema      string
	target      string
	destructive bool
}

func (w wantChange) String() string {
	return fmt.Sprintf("%s %s.%s destructive=%v", w.kind, w.schema, w.target, w.destructive)
}

func TestDiffSchemas(t *testing.T) {
	users := Schema("users",
		Field("email", String, Required, Unique),
		Field("name", String),
	)

	tests := []struct {
		name    string
		current []SchemaDef
		desired []SchemaDef
		want    []wantChange
	}{
		{
			name: "no schemas",
		},
		{
			name:    "identical schemas",
			current: []SchemaDef{users},
			desired: []SchemaDef{users},
		},
		{
			name:    "create schema",
			desired: []SchemaDef{users},
			want: []wantChange{
				{kind: ChangeCreateSchema, schema: "users"},
			},
		},
		{
			name:    "drop schema",
			current: []SchemaDef{users},
			want: []wantChange{
				{kind: ChangeDropSchema, schema: "users", destructive: true},
			},
		},
		{
			name: "schemas in name order",
			current: []SchemaDef{
				Schema("c", Field("x", String)),
				Schema("a"),
			},
			desired: []SchemaDef{
				Schema("c", Field("x", String), Field("y", Int)),
				Schema("b"),
			},
			want: []wantChange{
				{kind: ChangeDropSchema, schema: "a", destructive: true},
				{kind: ChangeCreateSchema, schema: "b"},
				{kind: ChangeAddField, schema: "c", target: "y"},
			},
		},
		{
			name:    "add optional field",
			current: []SchemaDef{Schema("posts")},
			desired: []SchemaDef{Schema("posts", Field("title", String))},
			want: []wantChange{
				{kind: ChangeAddField, schema: "posts", target: "title"},
			},
		},
		{
			name:    "add required field without default",
			current: []SchemaDef{Schema("posts")},
			desired: []SchemaDef{Schema("posts", Field("title", String, Required))},
			want: []wantChange{
				{kind: ChangeAddField, schema: "posts", target: "title", destructive: true},
			},
		},
		{
			name:    "add required field with default",
			current: []SchemaDef{Schema("posts")},
			desired: []SchemaDef{Schema("posts", Field("status", String, Required, Default(StringVal("draft"))))},
			want: []wantChange{
				{kind: ChangeAddField, schema: "posts", target: "status"},
			},
		},
		{
			name:    "add indexed field",
			current: []SchemaDef{Schema("posts")},
			desired: []SchemaDef{Schema("posts", Field("status", String, Indexed))},
			want: []wantChange{
				{kind: ChangeAddField, schema: "posts", target: "status"},
				{kind: ChangeAddIndex, schema: "posts", target: "status"},
			},
		},
		{
			name:    "add unique field to existing schema",
			current: []SchemaDef{Schema("posts")},
			desired: []SchemaDef{Schema("posts", Field("slug", String, Unique))},
			want: []wantChange{
				{kind: ChangeAddField, schema: "posts", target: "slug"},
				{kind: ChangeAddIndex, schema: "posts", target: "slug", destructive: true},
			},
		},
		{
			name:    "drop field",
			current: []SchemaDef{Schema("posts", Field("body", String, Indexed))},
			desired: []SchemaDef{Schema("posts")},
			want: []wantChange{
				{kind: ChangeDropField, schema: "posts", target: "body", destructive: true},
			},
		},
		{
			name:    "change field kind",
			current: []SchemaDef{Schema("posts", Field("views", String))},
			desired: []SchemaDef{Schema("posts", Field("views", Int))},
			want: []wantChange{
				{kind: ChangeAlterField, schema: "posts", target: "views", destructive: true},
			},
		},
		{
			name:    "relax required",
			current: []SchemaDef{Schema("posts", Field("title", String, Required))},
			desired: []SchemaDef{Schema("posts", Field("title", String))},
			want: []wantChange{
				{kind: ChangeAlterField, schema: "posts", target: "title"},
			},
		},
		{
			name:    "add required without default",
			current: []SchemaDef{Schema("posts", Field("title", String))},
			desired: []SchemaDef{Schema("posts", Field("title", String, Required))},
			want: []wantChange{
				{kind: ChangeAlterField, schema: "posts", target: "title", destructive: true},
			},
		},
		{
			name:    "add required with default",
			current: []SchemaDef{Schema("posts", Field("status", String))},
			desired: []SchemaDef{Schema("posts", Field("status", String, Required, Default(StringVal("draft"))))},
			want: []wantChange{
				{kind: ChangeAlterField, schema: "posts", target: "status"},
			},
		},
		{
			name:    "change default and description",
			current: []SchemaDef{Schema("posts", Field("status", String, Default(StringVal("draft"))))},
			desired: []SchemaDef{Schema("posts", Field("status", String, Default(StringVal("new")), Description("State")))},
			want: []wantChange{
				{kind: ChangeAlterField, schema: "posts", target: "status"},
			},
		},
		{
			name:    "add index",
			current: []SchemaDef{Schema("posts", Field("status", String))},
			desired: []SchemaDef{Schema("posts", Field("status", String, Indexed))},
			want: []wantChange{
				{kind: ChangeAddIndex, schema: "posts", target: "status"},
			},
		},
		{
			name:    "drop index",
			current: []SchemaDef{Schema("posts", Field("status", String, Indexed))},
			desired: []SchemaDef{Schema("posts", Field("status", String))},
			want: []wantChange{
				{kind: ChangeDropIndex, schema: "posts", target: "status"},
			},
		},
		{
			name:    "add unique to unindexed field",
			current: []SchemaDef{Schema("users", Field("email", String))},
			desired: []SchemaDef{Schema("users", Field("email", String, Unique))},
			want: []wantChange{
				{kind: ChangeAddIndex, schema: "users", target: "email", destructive: true},
			},
		},
		{
			name:    "upgrade index to unique",
			current: []SchemaDef{Schema("users", Field("email", String, Indexed))},
			desired: []SchemaDef{Schema("users", Field("email", String, Unique))},
			want: []wantChange{
				{kind: ChangeDropIndex, schema: "users", target: "email"},
				{kind: ChangeAddIndex, schema: "users", target: "email", destructive: true},
			},
		},
		{
			name:    "downgrade unique to plain index",
			current: []SchemaDef{Schema("users", Field("email", String, Unique))},
			desired: []SchemaDef{Schema("users", Field("email", String, Indexed))},
			want: []wantChange{
				{kind: ChangeDropIndex, schema: "users", target: "email"},
				{kind: ChangeAddIndex, schema: "users", target: "email"},
			},
		},
		{
			name:    "rename field",
			current: []SchemaDef{Schema("posts", Field("excerpt", String))},
			desired: []SchemaDef{Schema("posts", Field("summary", String, RenamedFrom("excerpt")))},
			want: []wantChange{
				{kind: ChangeRenameField, schema: "posts", target: "summary"},
			},
		},
		{
			name:    "rename field and add index",
			current: []SchemaDef{Schema("posts", Field("excerpt", String))},
			desired: []SchemaDef{Schema("posts", Field("summary", String, Indexed, RenamedFrom("excerpt")))},
			want: []wantChange{
				{kind: ChangeRenameField, schema: "posts", target: "summary"},
				{kind: ChangeAddIndex, schema: "posts", target: "summary"},
			},
		},
		{
			name:    "rename field with incompatible kind",
			current: []SchemaDef{Schema("posts", Field("excerpt", String))},
			desired: []SchemaDef{Schema("posts", Field("summary", Int, RenamedFrom("excerpt")))},
			want: []wantChange{
				{kind: ChangeDropField, schema: "posts", target: "excerpt", destructive: true},
				{kind: ChangeAddField, schema: "posts", target: "summary"},
			},
		},
		{
			name:    "rename hint already applied",
			current: []SchemaDef{Schema("posts", Field("summary", String))},
			desired: []SchemaDef{Schema("posts", Field("summary", String, RenamedFrom("excerpt")))},
		},
		{
			name: "rename source still desired",
			current: []SchemaDef{Schema("posts",
				Field("excerpt", String),
			)},
			desired: []SchemaDef{Schema("posts",
				Field("excerpt", String),
				Field("summary", String, RenamedFrom("excerpt")),
			)},
			want: []wantChange{
				{kind: ChangeAddField, schema: "posts", target: "summary"},
			},
		},
		{
			name:    "add many edge",
			current: []SchemaDef{Schema("posts")},
			desired: []SchemaDef{Schema("posts", Edge("tags", "tags"))},
			want: []wantChange{
				{kind: ChangeAddEdge, schema: "posts", target: "tags"},
			},
		},
		{
			name:    "add optional single edge",
			current: []SchemaDef{Schema("posts")},
			desired: []SchemaDef{Schema("posts", Edge("author", "users", Single))},
			want: []wantChange{
				{kind: ChangeAddEdge, schema: "posts", target: "author"},
			},
		},
		{
			name:    "add required single edge",
			current: []SchemaDef{Schema("posts")},
			desired: []SchemaDef{Schema("posts", Edge("author", "users", Single, Required))},
			want: []wantChange{
				{kind: ChangeAddEdge, schema: "posts", target: "author", destructive: true},
			},
		},
		{
			name:    "drop edge",
			current: []SchemaDef{Schema("posts", Edge("tags", "tags"))},
			desired: []SchemaDef{Schema("posts")},
			want: []wantChange{
				{kind: ChangeDropEdge, schema: "posts", target: "tags", destructive: true},
			},
		},
		{
			name:    "change edge target",
			current: []SchemaDef{Schema("posts", Edge("tags", "tags"))},
			desired: []SchemaDef{Schema("posts", Edge("tags", "labels"))},
			want: []wantChange{
				{kind: ChangeAlterEdge, schema: "posts", target: "tags", destructive: true},
			},
		},
		{
			name:    "change edge cardinality",
			current: []SchemaDef{Schema("posts", Edge("author", "users"))},
			desired: []SchemaDef{Schema("posts", Edge("author", "users", Single))},
			want: []wantChange{
				{kind: ChangeAlterEdge, schema: "posts", target: "author", destructive: true},
			},
		},
		{
			name:    "require single edge",
			current: []SchemaDef{Schema("posts", Edge("author", "users", Single))},
			desired: []SchemaDef{Schema("posts", Edge("author", "users", Single, Required))},
			want: []wantChange{
				{kind: ChangeAlterEdge, schema: "posts", target: "author", destructive: true},
			},
		},
		{
			name:    "relax single edge and describe it",
			current: []SchemaDef{Schema("posts", Edge("author", "users", Single, Required))},
			desired: []SchemaDef{Schema("posts", Edge("author", "users", Single, Description("Writer")))},
			want: []wantChange{
				{kind: ChangeAlterEdge, schema: "posts", target: "author"},
			},
		},
		{
			name:    "change mode",
			current: []SchemaDef{Schema("prefs", ModeKV)},
			desired: []SchemaDef{Schema("prefs", ModeStrict)},
			want: []wantChange{
				{kind: ChangeAlterSchema, schema: "prefs", destructive: true},
			},
		},
		{
			name:    "change schema description",
			current: []SchemaDef{Schema("posts")},
			desired: []SchemaDef{Schema("posts", Description("Articles"))},
			want: []wantChange{
				{kind: ChangeAlterSchema, schema: "posts"},
			},
		},
		{
			name:    "zero mode equals strict",
			current: []SchemaDef{{uri: URI{schema: "posts"}}},
			desired: []SchemaDef{Schema("posts")},
		},
		{
			name: "fields in name order then edges in name order",
			current: []SchemaDef{Schema("posts",
				Field("m", String),
				Edge("e2", "tags"),
			)},
			desired: []SchemaDef{Schema("posts",
				Description("d"),
				Field("z", String),
				Field("a", String, Indexed),
				Edge("e3", "tags"),
				Edge("e1", "tags"),
			)},
			want: []wantChange{
				{kind: ChangeAlterSchema, schema: "posts"},
				{kind: ChangeAddField, schema: "posts", target: "a"},
				{kind: ChangeAddIndex, schema: "posts", target: "a"},
				{kind: ChangeDropField, schema: "posts", target: "m", destructive: true},
				{kind: ChangeAddField, schema: "posts", target: "z"},
				{kind: ChangeAddEdge, schema: "posts", target: "e1"},
				{kind: ChangeDropEdge, schema: "posts", target: "e2", destructive: true},
				{kind: ChangeAddEdge, schema: "posts", target: "e3"},
			},
		},
		{
			name: "create schema with unique fields and required edges is safe",
			desired: []SchemaDef{Schema("posts",
				Field("slug", String, Unique, Required),
				Edge("author", "users", Single, Required),
			)},
			want: []wantChange{
				{kind: ChangeCreateSchema, schema: "posts"},
			},
		},
		{
			name:    "namespaced schema keeps its URI",
			current: []SchemaDef{Schema("billing/invoices")},
			desired: []SchemaDef{Schema("billing/invoices", Field("amount", Float))},
			want: []wantChange{
				{kind: ChangeAddField, schema: "invoices", target: "amount"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DiffSchemas(tt.current, tt.desired)
			assertChanges(t, got, tt.want)

			for range 20 {
				again := DiffSchemas(tt.current, tt.desired)
				if fmt.Sprint(again) != fmt.Sprint(got) {
					t.Fatalf("DiffSchemas() is not deterministic:\n%v\nvs\n%v", again, got)
				}
			}
		})
	}
}

func TestDiffSchemasDetails(t *testing.T) {
	current := []SchemaDef{Schema("posts",
		Field("excerpt", String),
		Field("views", String),
	)}
	desired := []SchemaDef{Schema("posts",
		Field("summary", String, RenamedFrom("excerpt")),
		Field("views", Int),
	)}

	changes := DiffSchemas(current, desired)
	if len(changes) != 2 {
		t.Fatalf("DiffSchemas() = %d changes, want 2", len(changes))
	}

	rename := changes[0]
	if !strings.Contains(rename.Detail(), "excerpt") || !strings.Contains(rename.Detail(), "summary") {
		t.Errorf("rename detail = %q, want both field names", rename.Detail())
	}

	alter := changes[1]
	if !strings.Contains(alter.Detail(), "string") || !strings.Contains(alter.Detail(), "int") {
		t.Errorf("alter detail = %q, want both kinds", alter.Detail())
	}

	if rename.Schema().Schema() != "posts" {
		t.Errorf("Schema() = %+v, want posts", rename.Schema())
	}
}

func TestDiffSchemasDoesNotMutateInput(t *testing.T) {
	current := []SchemaDef{Schema("b"), Schema("a")}
	desired := []SchemaDef{Schema("c"), Schema("a", Field("x", String))}

	DiffSchemas(current, desired)

	if current[0].URI().Schema() != "b" || desired[0].URI().Schema() != "c" {
		t.Fatalf("DiffSchemas() reordered its input slices")
	}
}

func TestPlanNewChange(t *testing.T) {
	u := URI{schema: "posts"}
	c := NewChange(ChangeAddField, u, "title", "add field title string", false)

	if c.Kind() != ChangeAddField {
		t.Errorf("Kind() = %q", c.Kind())
	}
	if c.Schema() != u {
		t.Errorf("Schema() = %+v", c.Schema())
	}
	if c.Target() != "title" {
		t.Errorf("Target() = %q", c.Target())
	}
	if c.Detail() != "add field title string" {
		t.Errorf("Detail() = %q", c.Detail())
	}
	if c.Destructive() {
		t.Errorf("Destructive() = true")
	}
}

func TestPlanImmutable(t *testing.T) {
	u := URI{schema: "posts"}
	changes := []Change{
		NewChange(ChangeAddField, u, "title", "", false),
		NewChange(ChangeDropField, u, "body", "", true),
	}
	sql := []string{"ALTER TABLE posts ADD COLUMN title TEXT", "ALTER TABLE posts DROP COLUMN body"}

	plan := NewPlan("billing", changes, sql)

	changes[0] = NewChange(ChangeDropSchema, u, "", "", true)
	sql[0] = "DROP TABLE posts"

	tests := []struct {
		name string
		got  any
		want any
	}{
		{name: "NS", got: plan.NS(), want: "billing"},
		{name: "Len", got: plan.Len(), want: 2},
		{name: "IsEmpty", got: plan.IsEmpty(), want: false},
		{name: "HasDestructive", got: plan.HasDestructive(), want: true},
		{name: "first SQL", got: plan.SQL()[0], want: "ALTER TABLE posts ADD COLUMN title TEXT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Fatalf("got %v, want %v", tt.got, tt.want)
			}
		})
	}

	var kinds []ChangeKind
	for c := range plan.Changes() {
		kinds = append(kinds, c.Kind())
	}
	if len(kinds) != 2 || kinds[0] != ChangeAddField || kinds[1] != ChangeDropField {
		t.Fatalf("Changes() = %v, want [add_field drop_field]", kinds)
	}

	count := 0
	for range plan.Changes() {
		count++
		break
	}
	if count != 1 {
		t.Fatalf("Changes() early break yielded %d, want 1", count)
	}

	plan.SQL()[1] = "mutated"
	if plan.SQL()[1] != "ALTER TABLE posts DROP COLUMN body" {
		t.Fatalf("SQL() returns an alias of the plan's statements")
	}
}

func TestPlanEmpty(t *testing.T) {
	plan := NewPlan("", nil, nil)

	if !plan.IsEmpty() || plan.Len() != 0 || plan.HasDestructive() {
		t.Fatalf("empty plan: IsEmpty=%v Len=%d HasDestructive=%v", plan.IsEmpty(), plan.Len(), plan.HasDestructive())
	}
	for c := range plan.Changes() {
		t.Fatalf("empty plan yielded %+v", c)
	}
}

func assertChanges(t *testing.T, got []Change, want []wantChange) {
	t.Helper()

	gotW := make([]wantChange, 0, len(got))
	for _, c := range got {
		gotW = append(gotW, wantChange{
			kind:        c.Kind(),
			schema:      c.Schema().Schema(),
			target:      c.Target(),
			destructive: c.Destructive(),
		})
		if c.Detail() == "" {
			t.Errorf("change %s has an empty Detail()", c.Kind())
		}
	}

	if fmt.Sprint(gotW) != fmt.Sprint(want) {
		t.Fatalf("DiffSchemas() =\n%v\nwant\n%v", gotW, want)
	}
}
