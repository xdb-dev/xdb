package xdb

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSchemaFieldsSorted(t *testing.T) {
	def := Schema("posts",
		Field("title", String),
		Field("body", String),
		Field("views", Int),
		Field("archived", Bool),
	)

	var names []string
	for name, f := range def.Fields() {
		names = append(names, name)
		if f.Kind() == KindNull {
			t.Errorf("field %q has null kind", name)
		}
	}

	want := []string{"archived", "body", "title", "views"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("Fields() order = %v, want %v", names, want)
	}

	var first []string
	for name := range def.Fields() {
		first = append(first, name)
		break
	}
	if len(first) != 1 || first[0] != "archived" {
		t.Fatalf("Fields() early break = %v, want [archived]", first)
	}
}

func TestSchemaEdgesSorted(t *testing.T) {
	def := Schema("posts",
		Edge("tags", "tags"),
		Edge("author", "users", Single),
		Edge("mentions", "*"),
	)

	var names []string
	for name := range def.Edges() {
		names = append(names, name)
	}

	want := []string{"author", "mentions", "tags"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("Edges() order = %v, want %v", names, want)
	}

	count := 0
	for range def.Edges() {
		count++
		break
	}
	if count != 1 {
		t.Fatalf("Edges() early break yielded %d items, want 1", count)
	}
}

func TestSchemaZeroValueIterators(t *testing.T) {
	var def SchemaDef

	for name := range def.Fields() {
		t.Fatalf("zero SchemaDef yielded field %q", name)
	}
	for name := range def.Edges() {
		t.Fatalf("zero SchemaDef yielded edge %q", name)
	}
	if def.Mode() != ModeStrict {
		t.Fatalf("zero SchemaDef Mode() = %q, want %q", def.Mode(), ModeStrict)
	}
}

func TestSchemaValidate(t *testing.T) {
	tests := []struct {
		name    string
		def     SchemaDef
		wantErr []string // substrings; nil means valid
	}{
		{
			name: "minimal",
			def:  Schema("posts"),
		},
		{
			name: "design doc posts schema",
			def: Schema("posts",
				ModeStrict,
				Description("Published and draft articles"),
				Field("title", String, Required),
				Field("status", String, Indexed, Default(StringVal("draft"))),
				Field("summary", String, RenamedFrom("excerpt")),
				Field("email", String, Unique),
				Edge("author", "users", Single, Required),
				Edge("tags", "tags"),
				Edge("mentions", "*"),
			),
		},
		{
			name: "kv schema without fields",
			def:  Schema("prefs", ModeKV),
		},
		{
			name: "kv schema with many edges",
			def: Schema("prefs",
				ModeKV,
				Edge("links", "*", Many),
				Edge("tags", "tags", Many),
			),
		},
		{
			name: "namespaced schema",
			def:  Schema("billing/invoices", Field("amount", Float)),
		},
		{
			name: "all field kinds with matching defaults",
			def: Schema("kinds",
				Field("s", String, Default(StringVal("x"))),
				Field("i", Int, Default(IntVal(1))),
				Field("f", Float, Default(FloatVal(1.5))),
				Field("b", Bool, Default(BoolVal(true))),
				Field("y", Bytes, Default(BytesVal([]byte("hi")))),
				Field("t", Time, Default(TimeVal(time.Unix(0, 0)))),
				Field("j", JSON, Default(JSONVal(json.RawMessage(`{"a":1}`)))),
			),
		},
		{
			name:    "empty schema name",
			def:     Schema(""),
			wantErr: []string{"schema name"},
		},
		{
			name:    "zero value schema",
			def:     SchemaDef{},
			wantErr: []string{"schema name"},
		},
		{
			name:    "uppercase schema name",
			def:     Schema("Posts"),
			wantErr: []string{`schema name "Posts"`},
		},
		{
			name:    "schema name starts with digit",
			def:     Schema("1posts"),
			wantErr: []string{"schema name"},
		},
		{
			name:    "schema name with hyphen",
			def:     Schema("blog-posts"),
			wantErr: []string{"schema name"},
		},
		{
			name:    "schema name with system prefix",
			def:     Schema("_xdb_schemas"),
			wantErr: []string{"reserved"},
		},
		{
			name:    "schema name collides with edge table",
			def:     Schema("posts_edges"),
			wantErr: []string{"_edges"},
		},
		{
			name:    "nested schema path",
			def:     Schema("a/b/c"),
			wantErr: []string{"schema name"},
		},
		{
			name:    "unknown mode",
			def:     Schema("posts", Mode("loose")),
			wantErr: []string{`mode "loose"`, `"strict"`, `"kv"`},
		},
		{
			name:    "kv schema declares fields",
			def:     Schema("prefs", ModeKV, Field("theme", String)),
			wantErr: []string{`kv schema "prefs" must not declare fields`},
		},
		{
			name:    "kv schema declares single edge",
			def:     Schema("prefs", ModeKV, Edge("owner", "users", Single)),
			wantErr: []string{`kv schema "prefs" edge "owner" must have cardinality "many", not "single"`},
		},
		{
			name:    "empty field name",
			def:     Schema("posts", Field("", String)),
			wantErr: []string{"field name"},
		},
		{
			name:    "field with system prefix",
			def:     Schema("posts", Field("_version", Int)),
			wantErr: []string{`field "_version"`, "reserved"},
		},
		{
			name:    "field named id",
			def:     Schema("posts", Field("id", String)),
			wantErr: []string{`field "id"`, "reserved"},
		},
		{
			name:    "field with invalid identifier",
			def:     Schema("posts", Field("Title", String)),
			wantErr: []string{`field "Title"`},
		},
		{
			name:    "field with null kind",
			def:     Schema("posts", Field("title", KindNull)),
			wantErr: []string{`field "title"`, "kind"},
		},
		{
			name:    "field with unknown kind",
			def:     Schema("posts", Field("title", Kind(99))),
			wantErr: []string{`field "title"`, "kind"},
		},
		{
			name:    "default kind mismatch",
			def:     Schema("posts", Field("views", Int, Default(StringVal("ten")))),
			wantErr: []string{`field "views"`, "default"},
		},
		{
			name:    "renamed from invalid identifier",
			def:     Schema("posts", Field("summary", String, RenamedFrom("Excerpt"))),
			wantErr: []string{`field "summary"`, "renamed_from"},
		},
		{
			name:    "renamed from itself",
			def:     Schema("posts", Field("summary", String, RenamedFrom("summary"))),
			wantErr: []string{`field "summary"`, "renamed_from"},
		},
		{
			name:    "empty edge name",
			def:     Schema("posts", Edge("", "users")),
			wantErr: []string{"edge name"},
		},
		{
			name:    "edge with system prefix",
			def:     Schema("posts", Edge("_owner", "users")),
			wantErr: []string{`edge "_owner"`, "reserved"},
		},
		{
			name:    "edge with empty target",
			def:     Schema("posts", Edge("author", "")),
			wantErr: []string{`edge "author"`, "target"},
		},
		{
			name:    "edge with invalid target",
			def:     Schema("posts", Edge("author", "Users!")),
			wantErr: []string{`edge "author"`, "target"},
		},
		{
			name:    "edge with unknown cardinality",
			def:     Schema("posts", Edge("author", "users", Cardinality("both"))),
			wantErr: []string{`edge "author"`, "cardinality"},
		},
		{
			name:    "single edge to polymorphic target",
			def:     Schema("posts", Edge("subject", "*", Single)),
			wantErr: []string{`edge "subject"`, "*"},
		},
		{
			name:    "required many edge",
			def:     Schema("posts", Edge("tags", "tags", Required)),
			wantErr: []string{`edge "tags"`, "required"},
		},
		{
			name: "field and edge share a name",
			def: Schema("posts",
				Field("author", String),
				Edge("author", "users"),
			),
			wantErr: []string{`edge "author"`, "field"},
		},
		{
			name: "single edge column collides with field",
			def: Schema("posts",
				Field("author_id", String),
				Edge("author", "users", Single),
			),
			wantErr: []string{`edge "author"`, "author_id"},
		},
		{
			name: "all problems are reported",
			def: Schema("posts",
				Mode("loose"),
				Field("_a", String),
				Edge("tags", "tags", Required),
			),
			wantErr: []string{"mode", `field "_a"`, `edge "tags"`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.def.Validate()

			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}

			if err == nil {
				t.Fatalf("Validate() = nil, want error containing %q", tt.wantErr)
			}
			if !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("Validate() error %v does not wrap ErrInvalidArgument", err)
			}
			var xerr *Error
			if !errors.As(err, &xerr) || xerr.Code != CodeInvalidArgument {
				t.Errorf("Validate() error %v is not an *Error with CodeInvalidArgument", err)
			}
			for _, sub := range tt.wantErr {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("Validate() error %q does not contain %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestSchemaMarshalJSON(t *testing.T) {
	tests := []struct {
		name string
		def  SchemaDef
		want string
	}{
		{
			name: "minimal",
			def:  Schema("posts"),
			want: `{"name":"posts","mode":"strict"}`,
		},
		{
			name: "kv namespaced",
			def:  Schema("billing/prefs", ModeKV, Description("Prefs")),
			want: `{"name":"billing/prefs","mode":"kv","description":"Prefs"}`,
		},
		{
			name: "fields and edges in key order",
			def: Schema("posts",
				Description("Articles"),
				Field("title", String, Required, Description("Headline")),
				Field("status", String, Indexed, Default(StringVal("draft"))),
				Field("slug", String, Unique),
				Field("summary", String, RenamedFrom("excerpt")),
				Edge("tags", "tags"),
				Edge("author", "users", Single, Required, Description("Writer")),
			),
			want: `{"name":"posts","mode":"strict","description":"Articles",` +
				`"fields":{` +
				`"slug":{"type":"string","indexed":true,"unique":true},` +
				`"status":{"type":"string","indexed":true,"default":"draft"},` +
				`"summary":{"type":"string","renamed_from":"excerpt"},` +
				`"title":{"type":"string","description":"Headline","required":true}},` +
				`"edges":{` +
				`"author":{"target":"users","cardinality":"single","description":"Writer","required":true},` +
				`"tags":{"target":"tags","cardinality":"many"}}}`,
		},
		{
			name: "zero value uses strict mode",
			def:  SchemaDef{},
			want: `{"name":"","mode":"strict"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.def)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("Marshal() =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestSchemaJSONRoundTrip(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)

	tests := []struct {
		name string
		def  SchemaDef
	}{
		{
			name: "design doc posts schema",
			def: Schema("posts",
				Description("Published and draft articles"),
				Field("title", String, Required),
				Field("status", String, Indexed, Default(StringVal("draft"))),
				Field("summary", String, RenamedFrom("excerpt")),
				Edge("author", "users", Single, Required),
				Edge("tags", "tags"),
				Edge("mentions", "*"),
			),
		},
		{
			name: "defaults of every kind",
			def: Schema("kinds",
				Field("s", String, Default(StringVal("x"))),
				Field("i", Int, Default(IntVal(-42))),
				Field("f", Float, Default(FloatVal(1.5))),
				Field("g", Float, Default(FloatVal(2))),
				Field("b", Bool, Default(BoolVal(true))),
				Field("y", Bytes, Default(BytesVal([]byte{0, 1, 2, 255}))),
				Field("t", Time, Default(TimeVal(ts))),
				Field("j", JSON, Default(JSONVal(json.RawMessage(`{"a":[1,2]}`)))),
			),
		},
		{
			name: "kv namespaced",
			def:  Schema("billing/prefs", ModeKV, Edge("links", "*", Many)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.def)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}

			got, err := ParseSchemaJSON(data)
			if err != nil {
				t.Fatalf("ParseSchemaJSON(%s) error = %v", data, err)
			}

			assertSchemaEqual(t, got, tt.def)

			var viaUnmarshal SchemaDef
			if err := json.Unmarshal(data, &viaUnmarshal); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			assertSchemaEqual(t, viaUnmarshal, tt.def)
		})
	}
}

func TestSchemaParseJSON(t *testing.T) {
	doc := `{
		"name": "posts",
		"revision": 3,
		"fields": {
			"title":  {"type": "string", "required": true},
			"slug":   {"type": "string", "unique": true},
			"views":  {"type": "int", "default": 0},
			"meta":   {"type": "json", "default": { "a" : 1 }},
			"note":   {"type": "string", "default": null}
		},
		"edges": {
			"author": {"target": "users", "cardinality": "single"},
			"tags":   {"target": "tags"}
		}
	}`

	def, err := ParseSchemaJSON([]byte(doc))
	if err != nil {
		t.Fatalf("ParseSchemaJSON() error = %v", err)
	}

	if def.URI().Schema() != "posts" || def.URI().NS() != "" {
		t.Errorf("URI = %+v, want schema posts in default ns", def.URI())
	}
	if def.Mode() != ModeStrict {
		t.Errorf("Mode() = %q, want strict", def.Mode())
	}
	if def.Revision() != 3 {
		t.Errorf("Revision() = %d, want 3", def.Revision())
	}

	slug, _ := def.Field("slug")
	if !slug.Unique() || !slug.Indexed() {
		t.Errorf("slug unique=%v indexed=%v, want both true", slug.Unique(), slug.Indexed())
	}

	views, _ := def.Field("views")
	if views.Default() != IntVal(0) {
		t.Errorf("views default = %+v, want IntVal(0)", views.Default())
	}

	meta, _ := def.Field("meta")
	if meta.Default() != JSONVal(json.RawMessage(`{"a":1}`)) {
		t.Errorf("meta default = %+v, want compact JSON", meta.Default())
	}

	note, _ := def.Field("note")
	if !note.Default().IsNull() {
		t.Errorf("note default = %+v, want null", note.Default())
	}

	tags, _ := def.Edge("tags")
	if tags.Cardinality() != Many {
		t.Errorf("tags cardinality = %q, want many", tags.Cardinality())
	}
}

func TestSchemaParseJSONErrors(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantSub string
	}{
		{
			name:    "malformed",
			doc:     `{"name":`,
			wantSub: "",
		},
		{
			name:    "not an object",
			doc:     `["posts"]`,
			wantSub: "",
		},
		{
			name:    "unknown top-level key",
			doc:     `{"name":"posts","color":"red"}`,
			wantSub: "color",
		},
		{
			name:    "unknown field key",
			doc:     `{"name":"posts","fields":{"title":{"type":"string","nullable":true}}}`,
			wantSub: "nullable",
		},
		{
			name:    "missing field type",
			doc:     `{"name":"posts","fields":{"title":{}}}`,
			wantSub: "type",
		},
		{
			name:    "unknown field type",
			doc:     `{"name":"posts","fields":{"title":{"type":"text"}}}`,
			wantSub: "text",
		},
		{
			name:    "default does not match type",
			doc:     `{"name":"posts","fields":{"views":{"type":"int","default":"ten"}}}`,
			wantSub: "views",
		},
		{
			name:    "fractional default for int",
			doc:     `{"name":"posts","fields":{"views":{"type":"int","default":1.5}}}`,
			wantSub: "views",
		},
		{
			name:    "bad time default",
			doc:     `{"name":"posts","fields":{"at":{"type":"time","default":"yesterday"}}}`,
			wantSub: "at",
		},
		{
			name:    "bad bytes default",
			doc:     `{"name":"posts","fields":{"raw":{"type":"bytes","default":"!!"}}}`,
			wantSub: "raw",
		},
		{
			name:    "fails validation",
			doc:     `{"name":"posts","edges":{"tags":{"target":"tags","required":true}}}`,
			wantSub: "required",
		},
		{
			name:    "trailing data",
			doc:     `{"name":"posts"} {}`,
			wantSub: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseSchemaJSON([]byte(tt.doc))
			if err == nil {
				t.Fatalf("ParseSchemaJSON(%s) = nil error, want error", tt.doc)
			}
			if !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("error %v does not wrap ErrInvalidArgument", err)
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.wantSub)
			}
		})
	}
}

func TestSchemaUnmarshalReplacesValue(t *testing.T) {
	def := Schema("old", Field("a", String))
	shared := def

	if err := json.Unmarshal([]byte(`{"name":"new"}`), &def); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}

	if def.URI().Schema() != "new" {
		t.Errorf("Schema() = %q, want new", def.URI().Schema())
	}
	if _, ok := def.Field("a"); ok {
		t.Errorf("unmarshaled schema kept field a from the previous value")
	}
	if _, ok := shared.Field("a"); !ok {
		t.Errorf("copy of the previous value lost field a")
	}
}

func assertSchemaEqual(t *testing.T, got, want SchemaDef) {
	t.Helper()

	if got.URI() != want.URI() {
		t.Errorf("URI = %+v, want %+v", got.URI(), want.URI())
	}
	if got.Mode() != want.Mode() {
		t.Errorf("Mode = %q, want %q", got.Mode(), want.Mode())
	}
	if got.Description() != want.Description() {
		t.Errorf("Description = %q, want %q", got.Description(), want.Description())
	}
	if got.Revision() != want.Revision() {
		t.Errorf("Revision = %d, want %d", got.Revision(), want.Revision())
	}

	gotFields := map[string]FieldDef{}
	for name, f := range got.Fields() {
		gotFields[name] = f
	}
	wantFields := map[string]FieldDef{}
	for name, f := range want.Fields() {
		wantFields[name] = f
	}
	if len(gotFields) != len(wantFields) {
		t.Errorf("field count = %d, want %d", len(gotFields), len(wantFields))
	}
	for name, w := range wantFields {
		g, ok := gotFields[name]
		if !ok {
			t.Errorf("missing field %q", name)
			continue
		}
		if g != w {
			t.Errorf("field %q = %+v, want %+v", name, g, w)
		}
	}

	gotEdges := map[string]EdgeDef{}
	for name, e := range got.Edges() {
		gotEdges[name] = e
	}
	wantEdges := map[string]EdgeDef{}
	for name, e := range want.Edges() {
		wantEdges[name] = e
	}
	if len(gotEdges) != len(wantEdges) {
		t.Errorf("edge count = %d, want %d", len(gotEdges), len(wantEdges))
	}
	for name, w := range wantEdges {
		if g := gotEdges[name]; g != w {
			t.Errorf("edge %q = %+v, want %+v", name, g, w)
		}
	}
}
