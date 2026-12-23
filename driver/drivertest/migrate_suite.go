package drivertest

import (
	"testing"

	"github.com/xdb-dev/xdb"
)

// testMigrations covers declarative Plan and Apply.
func (h *harness) testMigrations(t *testing.T) {
	t.Run("CreatePlan", h.testPlanCreate)
	t.Run("NoOpPlan", h.testPlanNoOp)
	t.Run("AdditivePlan", h.testPlanAdditive)
	t.Run("RequiredFieldPlan", h.testPlanRequiredField)
	t.Run("DestructivePlan", h.testPlanDestructive)
	t.Run("DropSchemaPlan", h.testPlanDropSchema)
	t.Run("DryRun", h.testApplyDryRun)
	t.Run("RenamedFrom", h.testPlanRenamedFrom)
	t.Run("NamedNamespace", h.testPlanNamedNamespace)
}

// plan computes a plan for the default namespace or fails the test.
func (e *env) plan(t *testing.T, defs ...xdb.SchemaDef) xdb.Plan {
	t.Helper()
	p, err := e.store.Plan(e.ctx, "", defs...)
	requireNoError(t, err, "Plan")
	return p
}

// changeKinds lists the kinds of the steps of p in order.
func changeKinds(p xdb.Plan) []string {
	var kinds []string
	for c := range p.Changes() {
		kinds = append(kinds, string(c.Kind()))
	}
	return kinds
}

// findChange returns the first step of p with kind and target.
func findChange(p xdb.Plan, kind xdb.ChangeKind, target string) (xdb.Change, bool) {
	for c := range p.Changes() {
		if c.Kind() == kind && c.Target() == target {
			return c, true
		}
	}
	return xdb.Change{}, false
}

// requirePlanSQL checks that a [xdb.MigrationDriver] plan carries its DDL.
func (e *env) requirePlanSQL(t *testing.T, p xdb.Plan) {
	t.Helper()
	if !e.isMigrationDriver() {
		return
	}
	requireTrue(t, len(p.SQL()) > 0, "Plan.SQL() is empty for changes %q", changeKinds(p))
}

func (h *harness) testPlanCreate(t *testing.T) {
	e := h.open(t)

	p := e.plan(t, usersSchema(), tagsSchema(), postsSchema(), prefsSchema())
	requireEqual(t, p.NS(), "", "Plan NS")
	requireTrue(t, !p.IsEmpty(), "Plan(new schemas) is empty")
	requireTrue(t, !p.HasDestructive(), "Plan(new schemas) is destructive: %q", changeKinds(p))

	created := 0
	for c := range p.Changes() {
		if c.Kind() == xdb.ChangeCreateSchema {
			created++
		}
	}
	requireEqual(t, created, 4, "create_schema steps")
	e.requirePlanSQL(t, p)

	// Plan does not change storage.
	_, err := e.store.GetSchema(e.ctx, "xdb:///users")
	requireErrorIs(t, err, xdb.ErrNotFound, "GetSchema(users) before Apply")

	err = e.store.Apply(e.ctx, p)
	requireNoError(t, err, "Apply")

	for _, name := range []string{"users", "tags", "posts", "prefs"} {
		e.getSchema(t, "xdb:///"+name)
	}
	e.put(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada"))
	e.put(t, recordURI("posts", "p-1"), xdb.Attr("title", "T"), xdb.Attr("author", "u-1"))
	e.patch(t, recordURI("prefs", "u-1"), xdb.Attr("theme", "dark"))
}

func (h *harness) testPlanNoOp(t *testing.T) {
	e := h.open(t)
	e.define(t, usersSchema(), articlesSchema())

	p := e.plan(t, usersSchema(), articlesSchema())
	requireTrue(t, p.IsEmpty(), "Plan(same schemas) = %q, want empty", changeKinds(p))
	requireEqual(t, p.Len(), 0, "Plan(same schemas) Len")
	requireTrue(t, !p.HasDestructive(), "empty Plan is destructive")

	err := e.store.Apply(e.ctx, p)
	requireNoError(t, err, "Apply(empty plan)")
}

func (h *harness) testPlanAdditive(t *testing.T) {
	e := h.open(t)
	e.define(t, tagsSchema())
	e.put(t, recordURI("tags", "go"), xdb.Attr("label", "Go"))

	wider := xdb.Schema("tags",
		xdb.Field("label", xdb.String, xdb.Required),
		xdb.Field("color", xdb.String),
		xdb.Field("weight", xdb.Int, xdb.Indexed, xdb.Default(xdb.IntVal(1))),
	)
	p := e.plan(t, wider)
	requireTrue(t, !p.HasDestructive(), "additive Plan is destructive: %q", changeKinds(p))

	for _, field := range []string{"color", "weight"} {
		_, ok := findChange(p, xdb.ChangeAddField, field)
		requireTrue(t, ok, "Plan = %q, want add_field %s", changeKinds(p), field)
	}
	_, ok := findChange(p, xdb.ChangeAddIndex, "weight")
	requireTrue(t, ok, "Plan = %q, want add_index weight", changeKinds(p))
	e.requirePlanSQL(t, p)

	err := e.store.Apply(e.ctx, p)
	requireNoError(t, err, "Apply(additive)")

	def := e.getSchema(t, "xdb:///tags")
	_, ok = def.Field("color")
	requireTrue(t, ok, "GetSchema(tags) has no color after Apply")

	old := e.get(t, recordURI("tags", "go"))
	requireAttr(t, old, "label", xdb.StringVal("Go"))
	requireAttrUnset(t, old, "color")

	e.put(t, recordURI("tags", "db"), xdb.Attr("label", "DB"), xdb.Attr("color", "red"))
	fresh := e.get(t, recordURI("tags", "db"))
	requireAttr(t, fresh, "color", xdb.StringVal("red"))
	requireAttr(t, fresh, "weight", xdb.IntVal(1))

	again := e.plan(t, wider)
	requireTrue(t, again.IsEmpty(), "Plan after Apply = %q, want empty", changeKinds(again))
}

func (h *harness) testPlanRequiredField(t *testing.T) {
	e := h.open(t)
	e.define(t, tagsSchema())
	e.put(t, recordURI("tags", "go"), xdb.Attr("label", "Go"))

	withDefault := xdb.Schema("tags",
		xdb.Field("label", xdb.String, xdb.Required),
		xdb.Field("slug", xdb.String, xdb.Required, xdb.Default(xdb.StringVal("none"))),
	)
	safe := e.plan(t, withDefault)
	requireTrue(t, !safe.HasDestructive(), "Plan(required with default) is destructive: %q", changeKinds(safe))

	noDefault := xdb.Schema("tags",
		xdb.Field("label", xdb.String, xdb.Required),
		xdb.Field("slug", xdb.String, xdb.Required),
	)
	unsafe := e.plan(t, noDefault)
	requireTrue(t, unsafe.HasDestructive(), "Plan(required without default) is not destructive: %q", changeKinds(unsafe))

	err := e.store.Apply(e.ctx, unsafe)
	requireErrorIs(t, err, xdb.ErrDestructiveMigration, "Apply(required without default)")

	err = e.store.Apply(e.ctx, safe)
	requireNoError(t, err, "Apply(required with default)")
	requireAttr(t, e.get(t, recordURI("tags", "go")), "slug", xdb.StringVal("none"))
}

func (h *harness) testPlanDestructive(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "a-1")
	e.put(t, uri, xdb.Attr("title", "T"), xdb.Attr("body", "B"))

	narrower := xdb.Schema("articles",
		xdb.Description("Articles with defaults and a unique slug"),
		xdb.Field("title", xdb.String, xdb.Required, xdb.Description("Headline")),
		xdb.Field("status", xdb.String, xdb.Indexed, xdb.Default(xdb.StringVal("draft"))),
		xdb.Field("views", xdb.Int, xdb.Default(xdb.IntVal(0))),
		xdb.Field("slug", xdb.String, xdb.Unique),
	)
	p := e.plan(t, narrower)
	requireTrue(t, p.HasDestructive(), "Plan(drop body) is not destructive: %q", changeKinds(p))

	drop, ok := findChange(p, xdb.ChangeDropField, "body")
	requireTrue(t, ok, "Plan = %q, want drop_field body", changeKinds(p))
	requireTrue(t, drop.Destructive(), "drop_field body is not destructive")
	requireEqual(t, drop.Schema().Schema(), "articles", "drop_field schema")
	e.requirePlanSQL(t, p)

	err := e.store.Apply(e.ctx, p)
	requireErrorIs(t, err, xdb.ErrDestructiveMigration, "Apply(destructive) without AllowDestructive")

	def := e.getSchema(t, "xdb:///articles")
	_, ok = def.Field("body")
	requireTrue(t, ok, "rejected Apply dropped field body")
	requireAttr(t, e.get(t, uri), "body", xdb.StringVal("B"))

	err = e.store.Apply(e.ctx, p, xdb.AllowDestructive)
	requireNoError(t, err, "Apply(destructive, AllowDestructive)")

	def = e.getSchema(t, "xdb:///articles")
	_, ok = def.Field("body")
	requireTrue(t, !ok, "GetSchema(articles) still has body after Apply")

	got := e.get(t, uri)
	requireAttr(t, got, "title", xdb.StringVal("T"))
	requireAttrUnset(t, got, "body")

	_, err = e.store.Put(e.ctx, e.record(t, uri, xdb.Attr("title", "T"), xdb.Attr("body", "B")))
	requireErrorIs(t, err, xdb.ErrSchemaViolation, "Put(dropped field)")
}

func (h *harness) testPlanDropSchema(t *testing.T) {
	e := h.open(t)
	e.define(t, tagsSchema(), notesSchema())
	e.put(t, recordURI("notes", "n-1"), xdb.Attr("title", "T"))

	p := e.plan(t, tagsSchema())
	requireTrue(t, p.HasDestructive(), "Plan(omit notes) is not destructive: %q", changeKinds(p))

	var dropped string
	for c := range p.Changes() {
		if c.Kind() == xdb.ChangeDropSchema {
			dropped = c.Schema().Schema()
		}
	}
	requireEqual(t, dropped, "notes", "drop_schema target")

	err := e.store.Apply(e.ctx, p)
	requireErrorIs(t, err, xdb.ErrDestructiveMigration, "Apply(drop schema)")
	e.get(t, recordURI("notes", "n-1"))

	err = e.store.Apply(e.ctx, p, xdb.AllowDestructive)
	requireNoError(t, err, "Apply(drop schema, AllowDestructive)")

	_, err = e.store.GetSchema(e.ctx, "xdb:///notes")
	requireErrorIs(t, err, xdb.ErrNotFound, "GetSchema(notes) after drop")
	e.getSchema(t, "xdb:///tags")
}

func (h *harness) testApplyDryRun(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "a-1")
	e.put(t, uri, xdb.Attr("title", "T"), xdb.Attr("body", "B"))

	additive := e.plan(t, articlesSchema(), tagsSchema())
	err := e.store.Apply(e.ctx, additive, xdb.DryRun)
	requireNoError(t, err, "Apply(additive, DryRun)")

	_, err = e.store.GetSchema(e.ctx, "xdb:///tags")
	requireErrorIs(t, err, xdb.ErrNotFound, "GetSchema(tags) after DryRun")

	destructive := e.plan(t, xdb.Schema("articles", xdb.Field("title", xdb.String, xdb.Required)))
	requireTrue(t, destructive.HasDestructive(), "Plan(drop fields) is not destructive")

	err = e.store.Apply(e.ctx, destructive, xdb.DryRun)
	requireErrorIs(t, err, xdb.ErrDestructiveMigration, "Apply(destructive, DryRun)")

	err = e.store.Apply(e.ctx, destructive, xdb.DryRun, xdb.AllowDestructive)
	requireNoError(t, err, "Apply(destructive, DryRun, AllowDestructive)")

	def := e.getSchema(t, "xdb:///articles")
	_, ok := def.Field("body")
	requireTrue(t, ok, "DryRun dropped field body")
	requireAttr(t, e.get(t, uri), "body", xdb.StringVal("B"))
}

func (h *harness) testPlanRenamedFrom(t *testing.T) {
	e := h.open(t)
	v1 := xdb.Schema("docs",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("excerpt", xdb.String),
	)
	e.define(t, v1)
	uri := recordURI("docs", "d-1")
	e.put(t, uri, xdb.Attr("title", "T"), xdb.Attr("excerpt", "hello"))

	v2 := xdb.Schema("docs",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("summary", xdb.String, xdb.RenamedFrom("excerpt")),
	)
	p := e.plan(t, v2)
	requireTrue(t, !p.HasDestructive(), "Plan(rename) is destructive: %q", changeKinds(p))

	_, ok := findChange(p, xdb.ChangeRenameField, "summary")
	requireTrue(t, ok, "Plan = %q, want rename_field summary", changeKinds(p))
	_, dropped := findChange(p, xdb.ChangeDropField, "excerpt")
	requireTrue(t, !dropped, "Plan(rename) drops excerpt: %q", changeKinds(p))
	e.requirePlanSQL(t, p)

	err := e.store.Apply(e.ctx, p)
	requireNoError(t, err, "Apply(rename)")

	got := e.get(t, uri)
	requireAttr(t, got, "summary", xdb.StringVal("hello"))
	requireAttrUnset(t, got, "excerpt")

	def := e.getSchema(t, "xdb:///docs")
	_, hasOld := def.Field("excerpt")
	requireTrue(t, !hasOld, "GetSchema(docs) still has excerpt")

	again := e.plan(t, v2)
	requireTrue(t, again.IsEmpty(), "Plan after rename = %q, want empty", changeKinds(again))

	// A rename to a field of another kind is a drop and an add.
	v3 := xdb.Schema("docs",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("score", xdb.Int, xdb.RenamedFrom("summary")),
	)
	retyped := e.plan(t, v3)
	requireTrue(t, retyped.HasDestructive(), "Plan(rename across kinds) is not destructive: %q", changeKinds(retyped))
}

func (h *harness) testPlanNamedNamespace(t *testing.T) {
	e := h.open(t)
	e.requireMultiNamespace(t)
	e.define(t, tagsSchema())

	invoices := xdb.Schema("billing/invoices", xdb.Field("amount", xdb.Int, xdb.Required))
	p, err := e.store.Plan(e.ctx, "billing", invoices)
	requireNoError(t, err, "Plan(billing)")
	requireEqual(t, p.NS(), "billing", "Plan NS")
	requireTrue(t, !p.HasDestructive(), "Plan(billing) is destructive: %q", changeKinds(p))

	err = e.store.Apply(e.ctx, p)
	requireNoError(t, err, "Apply(billing)")

	e.getSchema(t, "xdb://billing/invoices")
	e.getSchema(t, "xdb:///tags")

	_, err = e.store.Plan(e.ctx, "billing", tagsSchema(), xdb.Schema("other/x"))
	requireError(t, err, "Plan(billing) with a schema of another namespace")
}
