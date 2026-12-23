package drivertest

import (
	"testing"

	"github.com/xdb-dev/xdb"
)

// testRecords covers strict-schema record CRUD, kinds, defaults, constraints,
// and optimistic concurrency.
func (h *harness) testRecords(t *testing.T) {
	t.Run("Kinds", h.testKinds)
	t.Run("PutStampsVersion", h.testPutStampsVersion)
	t.Run("PutReplaces", h.testPutReplaces)
	t.Run("Defaults", h.testDefaults)
	t.Run("Unique", h.testUnique)
	t.Run("Patch", h.testPatch)
	t.Run("PatchUnset", h.testPatchUnset)
	t.Run("PatchMissing", h.testPatchMissing)
	t.Run("GetField", h.testGetField)
	t.Run("DeleteField", h.testDeleteField)
	t.Run("Delete", h.testDelete)
	t.Run("IfVersion", h.testIfVersion)
	t.Run("InvalidURI", h.testInvalidURI)
}

func (h *harness) testKinds(t *testing.T) {
	e := h.open(t)
	e.define(t, kindsSchema())

	for _, tc := range kindCases() {
		t.Run(tc.name, func(t *testing.T) {
			uri := recordURI("kinds", tc.name)
			want := e.expect(tc.value)

			put := e.put(t, uri, xdb.Attr(tc.field, tc.value))
			requireAttr(t, put, tc.field, want)

			got := e.get(t, uri)
			requireAttr(t, got, tc.field, want)

			field, err := e.store.GetField(e.ctx, fieldURI("kinds", tc.name, tc.field))
			requireNoError(t, err, "GetField(%s)", tc.name)
			requireValue(t, field, want, "GetField(%s)", tc.name)
		})
	}

	t.Run("all_kinds_in_one_record", func(t *testing.T) {
		var attrs []xdb.AttrPair
		want := map[string]xdb.Value{}
		for _, tc := range kindCases() {
			if _, seen := want[tc.field]; seen {
				continue
			}
			attrs = append(attrs, xdb.Attr(tc.field, tc.value))
			want[tc.field] = e.expect(tc.value)
		}

		uri := recordURI("kinds", "all")
		e.put(t, uri, attrs...)

		got := e.get(t, uri)
		for name, v := range want {
			requireAttr(t, got, name, v)
		}
	})
}

func (h *harness) testPutStampsVersion(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "a-1")

	first := e.put(t, uri, xdb.Attr("title", "One"))
	requireEqual(t, first.URI().String(), uri, "Put URI")
	requireEqual(t, first.Version(), int64(1), "first Put version")
	requireTrue(t, !first.Updated().IsZero(), "first Put has a zero Updated time")

	got := e.get(t, uri)
	requireEqual(t, got.Version(), first.Version(), "Get version after Put")
	requireTrue(t, got.Updated().Equal(first.Updated()), "Get Updated = %v, want %v", got.Updated(), first.Updated())

	second := e.put(t, uri, xdb.Attr("title", "Two"))
	requireEqual(t, second.Version(), int64(2), "second Put version")
	requireTrue(t, !second.Updated().Before(first.Updated()), "second Put Updated %v is before %v", second.Updated(), first.Updated())

	third := e.patch(t, uri, xdb.Attr("body", "text"))
	requireEqual(t, third.Version(), int64(3), "Patch version")

	// The version on the written record is ignored.
	stale, err := e.record(t, uri, xdb.Attr("title", "Four")).WithMeta(1, first.Updated())
	requireNoError(t, err, "WithMeta")
	fourth, err := e.store.Put(e.ctx, stale)
	requireNoError(t, err, "Put(record with stale version)")
	requireEqual(t, fourth.Version(), int64(4), "Put version ignores rec.Version")
}

func (h *harness) testPutReplaces(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "a-1")

	e.put(t, uri,
		xdb.Attr("title", "Old"),
		xdb.Attr("body", "old body"),
		xdb.Attr("status", "published"),
	)
	e.put(t, uri, xdb.Attr("title", "New"))

	got := e.get(t, uri)
	requireAttr(t, got, "title", xdb.StringVal("New"))
	requireAttrUnset(t, got, "body")
	requireAttr(t, got, "status", xdb.StringVal("draft"))
}

func (h *harness) testDefaults(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "a-1")

	put := e.put(t, uri, xdb.Attr("title", "T"))
	requireAttr(t, put, "status", xdb.StringVal("draft"))
	requireAttr(t, put, "views", xdb.IntVal(0))

	got := e.get(t, uri)
	requireAttr(t, got, "status", xdb.StringVal("draft"))
	requireAttr(t, got, "views", xdb.IntVal(0))
	requireAttrUnset(t, got, "body")

	// An explicit value wins over the default.
	e.put(t, recordURI("articles", "a-2"), xdb.Attr("title", "T"), xdb.Attr("status", "review"))
	requireAttr(t, e.get(t, recordURI("articles", "a-2")), "status", xdb.StringVal("review"))
}

func (h *harness) testUnique(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())

	e.put(t, recordURI("articles", "a-1"), xdb.Attr("title", "A"), xdb.Attr("slug", "hello"))

	_, err := e.store.Put(e.ctx, e.record(t,
		recordURI("articles", "a-2"),
		xdb.Attr("title", "B"),
		xdb.Attr("slug", "hello"),
	))
	requireErrorIs(t, err, xdb.ErrUniqueViolation, "Put(duplicate slug)")
	e.requireNotFound(t, recordURI("articles", "a-2"))

	e.put(t, recordURI("articles", "a-2"), xdb.Attr("title", "B"), xdb.Attr("slug", "other"))
	_, err = e.store.Patch(e.ctx, e.record(t, recordURI("articles", "a-2"), xdb.Attr("slug", "hello")))
	requireErrorIs(t, err, xdb.ErrUniqueViolation, "Patch(duplicate slug)")
	requireAttr(t, e.get(t, recordURI("articles", "a-2")), "slug", xdb.StringVal("other"))

	// A record may keep its own unique value, and nulls never collide.
	e.put(t, recordURI("articles", "a-1"), xdb.Attr("title", "A2"), xdb.Attr("slug", "hello"))
	e.put(t, recordURI("articles", "a-3"), xdb.Attr("title", "C"))
	e.put(t, recordURI("articles", "a-4"), xdb.Attr("title", "D"))

	// A freed value can be reused.
	err = e.store.Delete(e.ctx, recordURI("articles", "a-1"))
	requireNoError(t, err, "Delete(a-1)")
	e.patch(t, recordURI("articles", "a-2"), xdb.Attr("slug", "hello"))
}

func (h *harness) testPatch(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "a-1")

	e.put(t, uri,
		xdb.Attr("title", "T"),
		xdb.Attr("body", "B"),
		xdb.Attr("views", 10),
	)

	patched := e.patch(t, uri, xdb.Attr("status", "published"), xdb.Attr("views", 11))
	requireEqual(t, patched.Version(), int64(2), "Patch version")
	requireAttr(t, patched, "status", xdb.StringVal("published"))
	requireAttr(t, patched, "title", xdb.StringVal("T"))

	got := e.get(t, uri)
	requireAttr(t, got, "title", xdb.StringVal("T"))
	requireAttr(t, got, "body", xdb.StringVal("B"))
	requireAttr(t, got, "status", xdb.StringVal("published"))
	requireAttr(t, got, "views", xdb.IntVal(11))

	cases := []struct {
		name  string
		attrs []xdb.AttrPair
	}{
		{"undeclared_attr", []xdb.AttrPair{xdb.Attr("color", "red")}},
		{"wrong_kind", []xdb.AttrPair{xdb.Attr("views", "many")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.store.Patch(e.ctx, e.record(t, uri, tc.attrs...))
			requireErrorIs(t, err, xdb.ErrSchemaViolation, "Patch(%s)", tc.name)
		})
	}

	unchanged := e.get(t, uri)
	requireEqual(t, unchanged.Version(), int64(2), "version after rejected Patches")
}

func (h *harness) testPatchUnset(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "a-1")

	e.put(t, uri, xdb.Attr("title", "T"), xdb.Attr("body", "B"))

	patched := e.patch(t, uri, xdb.Attr("body", nil))
	requireAttrUnset(t, patched, "body")

	got := e.get(t, uri)
	requireAttrUnset(t, got, "body")
	requireAttr(t, got, "title", xdb.StringVal("T"))
	e.requireFieldUnset(t, fieldURI("articles", "a-1", "body"))

	_, err := e.store.Patch(e.ctx, e.record(t, uri, xdb.Attr("title", nil)))
	requireErrorIs(t, err, xdb.ErrSchemaViolation, "Patch(unset required title)")
	requireAttr(t, e.get(t, uri), "title", xdb.StringVal("T"))
}

func (h *harness) testPatchMissing(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())

	// A strict Patch that creates a record must still satisfy Required.
	uri := recordURI("articles", "missing")
	_, err := e.store.Patch(e.ctx, e.record(t, uri, xdb.Attr("body", "B")))
	requireError(t, err, "Patch(missing strict record without required title)")
	e.requireNotFound(t, uri)
}

func (h *harness) testGetField(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	e.put(t, recordURI("articles", "a-1"), xdb.Attr("title", "T"), xdb.Attr("views", 7))

	title, err := e.store.GetField(e.ctx, fieldURI("articles", "a-1", "title"))
	requireNoError(t, err, "GetField(title)")
	requireValue(t, title, xdb.StringVal("T"), "GetField(title)")

	views, err := e.store.GetField(e.ctx, fieldURI("articles", "a-1", "views"))
	requireNoError(t, err, "GetField(views)")
	requireValue(t, views, xdb.IntVal(7), "GetField(views)")

	_, err = e.store.GetField(e.ctx, fieldURI("articles", "missing", "title"))
	requireErrorIs(t, err, xdb.ErrNotFound, "GetField(missing record)")
}

func (h *harness) testDeleteField(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "a-1")
	e.put(t, uri, xdb.Attr("title", "T"), xdb.Attr("body", "B"))

	err := e.store.DeleteField(e.ctx, fieldURI("articles", "a-1", "body"))
	requireNoError(t, err, "DeleteField(body)")

	got := e.get(t, uri)
	requireAttrUnset(t, got, "body")
	requireAttr(t, got, "title", xdb.StringVal("T"))
	requireEqual(t, got.Version(), int64(2), "version after DeleteField")
	e.requireFieldUnset(t, fieldURI("articles", "a-1", "body"))

	err = e.store.DeleteField(e.ctx, fieldURI("articles", "a-1", "title"))
	requireErrorIs(t, err, xdb.ErrSchemaViolation, "DeleteField(required title)")
	requireAttr(t, e.get(t, uri), "title", xdb.StringVal("T"))

	err = e.store.DeleteField(e.ctx, fieldURI("articles", "missing", "body"))
	requireErrorIs(t, err, xdb.ErrNotFound, "DeleteField(missing record)")
}

func (h *harness) testDelete(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())
	uri := recordURI("articles", "a-1")
	e.put(t, uri, xdb.Attr("title", "T"))
	e.put(t, recordURI("articles", "a-2"), xdb.Attr("title", "Other"))

	err := e.store.Delete(e.ctx, uri)
	requireNoError(t, err, "Delete")
	e.requireNotFound(t, uri)

	err = e.store.Delete(e.ctx, uri)
	requireErrorIs(t, err, xdb.ErrNotFound, "second Delete")

	_, err = e.store.GetField(e.ctx, fieldURI("articles", "a-1", "title"))
	requireErrorIs(t, err, xdb.ErrNotFound, "GetField after Delete")

	page := e.list(t, "xdb:///articles")
	requireStrings(t, sortedRecordIDs(page), []string{"a-2"}, "List after Delete")

	// A deleted ID starts again at version 1.
	again := e.put(t, uri, xdb.Attr("title", "Again"))
	requireEqual(t, again.Version(), int64(1), "version after re-create")
}

func (h *harness) testIfVersion(t *testing.T) {
	cases := []struct {
		name  string
		write func(e *env, t *testing.T, uri string, version int64) error
	}{
		{"patch", func(e *env, t *testing.T, uri string, version int64) error {
			_, err := e.store.Patch(e.ctx, e.record(t, uri, xdb.Attr("body", "new")), xdb.IfVersion(version))
			return err
		}},
		{"put", func(e *env, t *testing.T, uri string, version int64) error {
			_, err := e.store.Put(e.ctx, e.record(t, uri, xdb.Attr("title", "new")), xdb.IfVersion(version))
			return err
		}},
		{"delete_field", func(e *env, t *testing.T, uri string, version int64) error {
			return e.store.DeleteField(e.ctx, uri+"#body", xdb.IfVersion(version))
		}},
		{"delete", func(e *env, t *testing.T, uri string, version int64) error {
			return e.store.Delete(e.ctx, uri, xdb.IfVersion(version))
		}},
	}

	e := h.open(t)
	e.define(t, articlesSchema())

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uri := recordURI("articles", tc.name)
			e.put(t, uri, xdb.Attr("title", "v1"), xdb.Attr("body", "old"))
			current := e.patch(t, uri, xdb.Attr("body", "older"))

			err := tc.write(e, t, uri, current.Version()-1)
			requireErrorIs(t, err, xdb.ErrConflict, "%s with stale IfVersion", tc.name)

			unchanged := e.get(t, uri)
			requireEqual(t, unchanged.Version(), current.Version(), "version after conflict")
			requireAttr(t, unchanged, "body", xdb.StringVal("older"))

			err = tc.write(e, t, uri, current.Version())
			requireNoError(t, err, "%s with current IfVersion", tc.name)
		})
	}
}

func (h *harness) testInvalidURI(t *testing.T) {
	e := h.open(t)
	e.define(t, articlesSchema())

	_, err := e.store.Get(e.ctx, "xdb:///articles")
	requireErrorIs(t, err, xdb.ErrInvalidURI, "Get(schema URI)")

	_, err = e.store.Get(e.ctx, "xdb:///articles/a-1#title")
	requireErrorIs(t, err, xdb.ErrInvalidURI, "Get(attribute URI)")

	_, err = e.store.GetField(e.ctx, "xdb:///articles/a-1")
	requireErrorIs(t, err, xdb.ErrInvalidURI, "GetField(record URI)")

	err = e.store.Delete(e.ctx, "http://articles/a-1")
	requireErrorIs(t, err, xdb.ErrInvalidURI, "Delete(foreign scheme)")

	_, err = e.store.List(e.ctx, "xdb:///articles/a-1")
	requireErrorIs(t, err, xdb.ErrInvalidURI, "List(record URI)")
}
