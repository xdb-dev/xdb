package drivertest

import (
	"slices"
	"testing"

	"github.com/xdb-dev/xdb"
)

// testSchemas covers namespaces, schema definition, validation, and modes.
func (h *harness) testSchemas(t *testing.T) {
	t.Run("DefineAndGet", h.testDefineAndGet)
	t.Run("DefineIsIdempotent", h.testDefineIsIdempotent)
	t.Run("DefineAddsField", h.testDefineAddsField)
	t.Run("DefineRejectsDestructive", h.testDefineRejectsDestructive)
	t.Run("DefineRejectsInvalid", h.testDefineRejectsInvalid)
	t.Run("GetSchemaNotFound", h.testGetSchemaNotFound)
	t.Run("ListSchemas", h.testListSchemas)
	t.Run("DeleteSchema", h.testDeleteSchema)
	t.Run("UndefinedSchema", h.testUndefinedSchema)
	t.Run("StrictMode", h.testStrictMode)
	t.Run("KVModeRejectsFieldsAndSingleEdges", h.testKVModeRejectsFieldsAndSingleEdges)
	t.Run("Namespaces", h.testNamespaces)
	t.Run("SingleNamespace", h.testSingleNamespace)
}

func (h *harness) testDefineAndGet(t *testing.T) {
	e := h.open(t)

	defs := []xdb.SchemaDef{
		articlesSchema(),
		kindsSchema(),
		prefsSchema(),
		usersSchema(),
		tagsSchema(),
		postsSchema(),
		tasksSchema(),
	}
	e.define(t, defs...)

	for _, want := range defs {
		t.Run(want.URI().Schema(), func(t *testing.T) {
			got := e.getSchema(t, schemaURI(want))

			requireEqual(t, got.URI(), want.URI(), "GetSchema URI")
			requireEqual(t, got.Mode(), want.Mode(), "GetSchema Mode")
			requireEqual(t, schemaShape(t, got), schemaShape(t, want), "GetSchema shape")
		})
	}
}

func (h *harness) testDefineIsIdempotent(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	e.put(t, recordURI("articles", "a-1"), xdb.Attr("title", "Kept"))

	e.define(t, articlesSchema())

	got := e.get(t, recordURI("articles", "a-1"))
	requireAttr(t, got, "title", xdb.StringVal("Kept"))
}

func (h *harness) testDefineAddsField(t *testing.T) {
	e := h.open(t)
	e.define(t, tagsSchema())
	e.put(t, recordURI("tags", "go"), xdb.Attr("label", "Go"))

	wider := xdb.Schema("tags",
		xdb.Field("label", xdb.String, xdb.Required),
		xdb.Field("color", xdb.String, xdb.Default(xdb.StringVal("blue"))),
	)
	e.define(t, wider)

	def := e.getSchema(t, "xdb:///tags")
	_, ok := def.Field("color")
	requireTrue(t, ok, "GetSchema(tags) has no field color after an additive Define")

	e.put(t, recordURI("tags", "db"), xdb.Attr("label", "DB"), xdb.Attr("color", "red"))
	got := e.get(t, recordURI("tags", "db"))
	requireAttr(t, got, "color", xdb.StringVal("red"))

	kept := e.get(t, recordURI("tags", "go"))
	requireAttr(t, kept, "label", xdb.StringVal("Go"))
}

func (h *harness) testDefineRejectsDestructive(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	e.put(t,
		recordURI("articles", "a-1"),
		xdb.Attr("title", "T"),
		xdb.Attr("body", "kept"),
	)

	narrower := xdb.Schema("articles",
		xdb.Field("title", xdb.String, xdb.Required),
	)
	err := e.store.Define(e.ctx, narrower)
	requireErrorIs(t, err, xdb.ErrDestructiveMigration, "Define(drop fields)")

	def := e.getSchema(t, "xdb:///articles")
	_, ok := def.Field("body")
	requireTrue(t, ok, "rejected Define dropped field body")

	got := e.get(t, recordURI("articles", "a-1"))
	requireAttr(t, got, "body", xdb.StringVal("kept"))
}

func (h *harness) testDefineRejectsInvalid(t *testing.T) {
	cases := []struct {
		name string
		def  xdb.SchemaDef
	}{
		{"uppercase_name", xdb.Schema("Posts")},
		{"reserved_prefix", xdb.Schema("_secret")},
		{"edges_suffix", xdb.Schema("posts_edges")},
		{"field_id", xdb.Schema("things", xdb.Field("id", xdb.String))},
		{"field_system", xdb.Schema("things", xdb.Field("_version", xdb.Int))},
		{"field_bad_kind", xdb.Schema("things", xdb.Field("n", xdb.KindNull))},
		{"default_kind_mismatch", xdb.Schema("things",
			xdb.Field("n", xdb.Int, xdb.Default(xdb.StringVal("x"))),
		)},
		{"single_polymorphic", xdb.Schema("things", xdb.Edge("owner", "*", xdb.Single))},
		{"required_many", xdb.Schema("things", xdb.Edge("tags", "tags", xdb.Required))},
		{"edge_field_clash", xdb.Schema("things",
			xdb.Field("owner", xdb.String),
			xdb.Edge("owner", "users", xdb.Single),
		)},
	}

	e := h.open(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := e.store.Define(e.ctx, tc.def)
			requireErrorIs(t, err, xdb.ErrInvalidArgument, "Define(%s)", tc.name)
		})
	}

	defs, err := e.store.ListSchemas(e.ctx, "")
	requireNoError(t, err, "ListSchemas")
	requireEqual(t, len(defs), 0, "schemas stored after rejected Defines")
}

func (h *harness) testGetSchemaNotFound(t *testing.T) {
	e := h.open(t)

	_, err := e.store.GetSchema(e.ctx, "xdb:///missing")
	requireErrorIs(t, err, xdb.ErrNotFound, "GetSchema(missing)")

	err = e.store.DeleteSchema(e.ctx, "xdb:///missing")
	requireErrorIs(t, err, xdb.ErrNotFound, "DeleteSchema(missing)")
}

func (h *harness) testListSchemas(t *testing.T) {
	e := h.open(t)

	empty, err := e.store.ListSchemas(e.ctx, "")
	requireNoError(t, err, "ListSchemas(empty store)")
	requireEqual(t, len(empty), 0, "ListSchemas(empty store) count")

	e.define(t, usersSchema(), tagsSchema(), postsSchema(), prefsSchema())

	defs, err := e.store.ListSchemas(e.ctx, "")
	requireNoError(t, err, "ListSchemas")
	requireStrings(t, schemaNames(defs), []string{"posts", "prefs", "tags", "users"}, "ListSchemas names")

	for _, def := range defs {
		if def.URI().Schema() != "prefs" {
			continue
		}
		requireEqual(t, def.Mode(), xdb.ModeKV, "ListSchemas prefs mode")
	}
}

func (h *harness) testDeleteSchema(t *testing.T) {
	e := h.open(t)
	e.define(t, tagsSchema(), prefsSchema())
	e.put(t, recordURI("tags", "go"), xdb.Attr("label", "Go"))
	e.patch(t, recordURI("prefs", "u-1"), xdb.Attr("theme", "dark"))

	for _, uri := range []string{"xdb:///tags", "xdb:///prefs"} {
		err := e.store.DeleteSchema(e.ctx, uri)
		requireNoError(t, err, "DeleteSchema(%s)", uri)

		_, err = e.store.GetSchema(e.ctx, uri)
		requireErrorIs(t, err, xdb.ErrNotFound, "GetSchema(%s) after delete", uri)
	}

	defs, err := e.store.ListSchemas(e.ctx, "")
	requireNoError(t, err, "ListSchemas")
	requireEqual(t, len(defs), 0, "schemas left after DeleteSchema")

	// A schema defined again starts with no records.
	e.define(t, tagsSchema(), prefsSchema())
	e.requireNotFound(t, recordURI("tags", "go"))
	e.requireNotFound(t, recordURI("prefs", "u-1"))

	page := e.list(t, "xdb:///tags")
	requireEqual(t, page.Total(), 0, "List(tags) total after redefine")
}

func (h *harness) testUndefinedSchema(t *testing.T) {
	e := h.open(t)

	_, err := e.store.Put(e.ctx, e.record(t, recordURI("ghosts", "g-1"), xdb.Attr("x", 1)))
	requireErrorIs(t, err, xdb.ErrNotFound, "Put(undefined schema)")

	_, err = e.store.Get(e.ctx, recordURI("ghosts", "g-1"))
	requireErrorIs(t, err, xdb.ErrNotFound, "Get(undefined schema)")

	_, err = e.store.List(e.ctx, "xdb:///ghosts")
	requireErrorIs(t, err, xdb.ErrNotFound, "List(undefined schema)")
}

func (h *harness) testStrictMode(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())

	cases := []struct {
		name  string
		attrs []xdb.AttrPair
	}{
		{"undeclared_attr", []xdb.AttrPair{
			xdb.Attr("title", "T"),
			xdb.Attr("color", "red"),
		}},
		{"wrong_kind", []xdb.AttrPair{
			xdb.Attr("title", 42),
		}},
		{"wrong_kind_optional", []xdb.AttrPair{
			xdb.Attr("title", "T"),
			xdb.Attr("views", "many"),
		}},
		{"missing_required", []xdb.AttrPair{
			xdb.Attr("body", "no title"),
		}},
		{"null_required", []xdb.AttrPair{
			xdb.Attr("title", nil),
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uri := recordURI("articles", tc.name)
			_, err := e.store.Put(e.ctx, e.record(t, uri, tc.attrs...))
			requireErrorIs(t, err, xdb.ErrSchemaViolation, "Put(%s)", tc.name)
			e.requireNotFound(t, uri)
		})
	}
}

func (h *harness) testKVModeRejectsFieldsAndSingleEdges(t *testing.T) {
	e := h.open(t)
	e.define(t, usersSchema())

	withField := xdb.Schema("events",
		xdb.ModeKV,
		xdb.Field("kind", xdb.String),
	)
	err := e.store.Define(e.ctx, withField)
	requireErrorIs(t, err, xdb.ErrInvalidArgument, "Define(KV schema with field)")

	withSingleEdge := xdb.Schema("events",
		xdb.ModeKV,
		xdb.Edge("owner", "users", xdb.Single),
	)
	err = e.store.Define(e.ctx, withSingleEdge)
	requireErrorIs(t, err, xdb.ErrInvalidArgument, "Define(KV schema with single edge)")

	withManyEdge := xdb.Schema("prefs",
		xdb.ModeKV,
		xdb.Edge("links", "*", xdb.Many),
	)
	e.define(t, withManyEdge)

	got := e.getSchema(t, "xdb:///prefs")
	requireEqual(t, got.Mode(), xdb.ModeKV, "GetSchema(prefs) mode")
	edge, ok := got.Edge("links")
	requireTrue(t, ok, "GetSchema(prefs) missing links edge")
	requireEqual(t, edge.Cardinality(), xdb.Many, "GetSchema(prefs) links cardinality")
}

func (h *harness) testNamespaces(t *testing.T) {
	e := h.open(t)
	e.requireMultiNamespace(t)

	invoices := xdb.Schema("billing/invoices",
		xdb.Field("amount", xdb.Int, xdb.Required),
	)
	billingTags := xdb.Schema("billing/tags",
		xdb.Field("label", xdb.String, xdb.Required),
	)
	e.define(t, tagsSchema(), invoices, billingTags)

	got := e.getSchema(t, "xdb://billing/invoices")
	requireEqual(t, got.URI().NS(), "billing", "GetSchema(billing/invoices) NS")

	namespaces, err := e.store.ListNamespaces(e.ctx)
	requireNoError(t, err, "ListNamespaces")
	requireTrue(t, slices.Contains(namespaces, "billing"), "ListNamespaces = %q, want billing", namespaces)
	requireTrue(t, len(namespaces) >= 2, "ListNamespaces = %q, want the default namespace and billing", namespaces)
	requireTrue(t, slices.IsSorted(namespaces), "ListNamespaces = %q, want sorted", namespaces)

	billing, err := e.store.ListSchemas(e.ctx, "billing")
	requireNoError(t, err, "ListSchemas(billing)")
	requireStrings(t, schemaNames(billing), []string{"invoices", "tags"}, "ListSchemas(billing)")

	main, err := e.store.ListSchemas(e.ctx, "")
	requireNoError(t, err, "ListSchemas(default)")
	requireStrings(t, schemaNames(main), []string{"tags"}, "ListSchemas(default)")

	// The same schema and ID in two namespaces are two records.
	e.put(t, "xdb:///tags/go", xdb.Attr("label", "default"))
	e.put(t, "xdb://billing/tags/go", xdb.Attr("label", "billing"))

	requireAttr(t, e.get(t, "xdb:///tags/go"), "label", xdb.StringVal("default"))
	requireAttr(t, e.get(t, "xdb://billing/tags/go"), "label", xdb.StringVal("billing"))

	err = e.store.Delete(e.ctx, "xdb://billing/tags/go")
	requireNoError(t, err, "Delete(billing tag)")
	requireAttr(t, e.get(t, "xdb:///tags/go"), "label", xdb.StringVal("default"))

	// A schema missing from a namespace is not found there.
	_, err = e.store.GetSchema(e.ctx, "xdb:///invoices")
	requireErrorIs(t, err, xdb.ErrNotFound, "GetSchema(default/invoices)")
}

func (h *harness) testSingleNamespace(t *testing.T) {
	e := h.open(t)
	if !e.opts.SingleNamespace {
		t.Skip("backend serves many namespaces")
	}

	err := e.store.Define(e.ctx, xdb.Schema("billing/invoices", xdb.Field("amount", xdb.Int)))
	requireError(t, err, "Define(billing/invoices) on a single-namespace backend")

	e.define(t, tagsSchema())
	namespaces, err := e.store.ListNamespaces(e.ctx)
	requireNoError(t, err, "ListNamespaces")
	requireEqual(t, len(namespaces), 1, "ListNamespaces count on a single-namespace backend")
}
