package drivertest

import (
	"testing"

	"github.com/xdb-dev/xdb"
)

// testKVSchemas covers KV schemas, which SQL backends store in a per-schema
// KV table.
func (h *harness) testKVSchemas(t *testing.T) {
	t.Run("PatchCreates", h.testKVPatchCreates)
	t.Run("PatchMerges", h.testKVPatchMerges)
	t.Run("Kinds", h.testKVKinds)
	t.Run("GetField", h.testKVGetField)
	t.Run("DeleteField", h.testKVDeleteField)
	t.Run("PutReplaces", h.testKVPutReplaces)
	t.Run("Delete", h.testKVDelete)
	t.Run("IfVersion", h.testKVIfVersion)
	t.Run("List", h.testKVList)
	t.Run("Isolation", h.testKVIsolation)
}

func (h *harness) testKVPatchCreates(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema())
	uri := recordURI("prefs", "u-1")

	rec := e.patch(t, uri,
		xdb.Attr("theme", "dark"),
		xdb.Attr("editor.tab_size", 2),
		xdb.Attr("editor.word_wrap", true),
	)
	requireEqual(t, rec.Version(), int64(1), "Patch(new KV record) version")

	got := e.get(t, uri)
	requireEqual(t, got.Len(), 3, "attribute count")
	requireEqual(t, got.Version(), int64(1), "Get version")
	requireAttr(t, got, "theme", xdb.StringVal("dark"))
	requireAttr(t, got, "editor.tab_size", xdb.IntVal(2))
	requireAttr(t, got, "editor.word_wrap", xdb.BoolVal(true))
}

func (h *harness) testKVPatchMerges(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema())
	uri := recordURI("prefs", "u-1")

	e.patch(t, uri,
		xdb.Attr("theme", "dark"),
		xdb.Attr("editor.tab_size", 2),
		xdb.Attr("editor.word_wrap", true),
	)
	second := e.patch(t, uri,
		xdb.Attr("theme", "light"),
		xdb.Attr("font", "mono"),
		xdb.Attr("editor.word_wrap", nil),
	)
	requireEqual(t, second.Version(), int64(2), "second Patch version")

	got := e.get(t, uri)
	requireAttr(t, got, "theme", xdb.StringVal("light"))
	requireAttr(t, got, "font", xdb.StringVal("mono"))
	requireAttr(t, got, "editor.tab_size", xdb.IntVal(2))
	requireAttrUnset(t, got, "editor.word_wrap")
	e.requireFieldUnset(t, fieldURI("prefs", "u-1", "editor.word_wrap"))
}

func (h *harness) testKVKinds(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema())

	for _, tc := range kindCases() {
		t.Run(tc.name, func(t *testing.T) {
			uri := recordURI("prefs", tc.name)
			want := e.expect(tc.value)

			e.patch(t, uri, xdb.Attr("value", tc.value))

			got := e.get(t, uri)
			requireAttr(t, got, "value", want)

			field, err := e.store.GetField(e.ctx, fieldURI("prefs", tc.name, "value"))
			requireNoError(t, err, "GetField(%s)", tc.name)
			requireValue(t, field, want, "GetField(%s)", tc.name)
		})
	}
}

func (h *harness) testKVGetField(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema())
	e.patch(t, recordURI("prefs", "u-1"),
		xdb.Attr("theme", "dark"),
		xdb.Attr("editor.tab_size", 4),
	)

	theme, err := e.store.GetField(e.ctx, fieldURI("prefs", "u-1", "theme"))
	requireNoError(t, err, "GetField(theme)")
	requireValue(t, theme, xdb.StringVal("dark"), "GetField(theme)")

	size, err := e.store.GetField(e.ctx, fieldURI("prefs", "u-1", "editor.tab_size"))
	requireNoError(t, err, "GetField(editor.tab_size)")
	requireValue(t, size, xdb.IntVal(4), "GetField(editor.tab_size)")

	_, err = e.store.GetField(e.ctx, fieldURI("prefs", "u-1", "missing"))
	requireErrorIs(t, err, xdb.ErrNotFound, "GetField(missing attr)")

	// A prefix of a dotted attribute is not an attribute.
	_, err = e.store.GetField(e.ctx, fieldURI("prefs", "u-1", "editor"))
	requireErrorIs(t, err, xdb.ErrNotFound, "GetField(prefix of dotted attr)")

	_, err = e.store.GetField(e.ctx, fieldURI("prefs", "u-2", "theme"))
	requireErrorIs(t, err, xdb.ErrNotFound, "GetField(missing record)")
}

func (h *harness) testKVDeleteField(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema())
	uri := recordURI("prefs", "u-1")
	e.patch(t, uri,
		xdb.Attr("theme", "dark"),
		xdb.Attr("editor.word_wrap", true),
	)

	err := e.store.DeleteField(e.ctx, fieldURI("prefs", "u-1", "editor.word_wrap"))
	requireNoError(t, err, "DeleteField(editor.word_wrap)")

	_, err = e.store.GetField(e.ctx, fieldURI("prefs", "u-1", "editor.word_wrap"))
	requireErrorIs(t, err, xdb.ErrNotFound, "GetField after DeleteField")

	got := e.get(t, uri)
	requireEqual(t, got.Len(), 1, "attribute count after DeleteField")
	requireAttr(t, got, "theme", xdb.StringVal("dark"))
	requireEqual(t, got.Version(), int64(2), "version after DeleteField")
}

func (h *harness) testKVPutReplaces(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema())
	uri := recordURI("prefs", "u-1")
	e.patch(t, uri,
		xdb.Attr("theme", "dark"),
		xdb.Attr("font", "mono"),
	)

	put := e.put(t, uri, xdb.Attr("theme", "solarized"))
	requireEqual(t, put.Version(), int64(2), "Put version")

	got := e.get(t, uri)
	requireEqual(t, got.Len(), 1, "attribute count after Put")
	requireAttr(t, got, "theme", xdb.StringVal("solarized"))
	requireAttrUnset(t, got, "font")
}

func (h *harness) testKVDelete(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema())
	uri := recordURI("prefs", "u-1")
	e.patch(t, uri, xdb.Attr("theme", "dark"), xdb.Attr("font", "mono"))
	e.patch(t, recordURI("prefs", "u-2"), xdb.Attr("theme", "light"))

	err := e.store.Delete(e.ctx, uri)
	requireNoError(t, err, "Delete")
	e.requireNotFound(t, uri)

	_, err = e.store.GetField(e.ctx, fieldURI("prefs", "u-1", "theme"))
	requireErrorIs(t, err, xdb.ErrNotFound, "GetField after Delete")

	err = e.store.Delete(e.ctx, uri)
	requireErrorIs(t, err, xdb.ErrNotFound, "second Delete")

	page := e.list(t, "xdb:///prefs")
	requireStrings(t, sortedRecordIDs(page), []string{"u-2"}, "List after Delete")
}

func (h *harness) testKVIfVersion(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema())
	uri := recordURI("prefs", "u-1")
	e.patch(t, uri, xdb.Attr("theme", "dark"))
	current := e.patch(t, uri, xdb.Attr("theme", "light"))

	_, err := e.store.Patch(e.ctx, e.record(t, uri, xdb.Attr("theme", "x")), xdb.IfVersion(1))
	requireErrorIs(t, err, xdb.ErrConflict, "Patch(stale IfVersion)")
	requireAttr(t, e.get(t, uri), "theme", xdb.StringVal("light"))

	err = e.store.DeleteField(e.ctx, fieldURI("prefs", "u-1", "theme"), xdb.IfVersion(1))
	requireErrorIs(t, err, xdb.ErrConflict, "DeleteField(stale IfVersion)")

	_, err = e.store.Patch(e.ctx, e.record(t, uri, xdb.Attr("theme", "x")), xdb.IfVersion(current.Version()))
	requireNoError(t, err, "Patch(current IfVersion)")
}

func (h *harness) testKVList(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema())

	seed := []struct {
		id    string
		theme string
		size  int
	}{
		{"u-1", "dark", 2},
		{"u-2", "light", 4},
		{"u-3", "dark", 4},
		{"u-4", "dark", 8},
	}
	for _, s := range seed {
		e.patch(t, recordURI("prefs", s.id),
			xdb.Attr("theme", s.theme),
			xdb.Attr("editor.tab_size", s.size),
		)
	}
	e.patch(t, recordURI("prefs", "u-5"), xdb.Attr("font", "mono"))

	all := e.list(t, "xdb:///prefs")
	requireEqual(t, all.Total(), 5, "List total")
	requireStrings(t, sortedRecordIDs(all), []string{"u-1", "u-2", "u-3", "u-4", "u-5"}, "List IDs")

	for rec := range all.All() {
		if rec.URI().ID() != "u-2" {
			continue
		}
		requireAttr(t, rec, "theme", xdb.StringVal("light"))
		requireAttr(t, rec, "editor.tab_size", xdb.IntVal(4))
	}

	dark := e.list(t, "xdb:///prefs", xdb.Eq("theme", "dark"))
	requireStrings(t, sortedRecordIDs(dark), []string{"u-1", "u-3", "u-4"}, "List(theme=dark)")

	wide := e.list(t, "xdb:///prefs", xdb.FilterJSON(`{"editor.tab_size":{"gte":4}}`))
	requireStrings(t, sortedRecordIDs(wide), []string{"u-2", "u-3", "u-4"}, "List(editor.tab_size>=4)")

	noTheme := e.list(t, "xdb:///prefs", xdb.IsNull("theme", true))
	requireStrings(t, sortedRecordIDs(noTheme), []string{"u-5"}, "List(theme is null)")

	both := e.list(t, "xdb:///prefs",
		xdb.Eq("theme", "dark"),
		xdb.FilterJSON(`{"editor.tab_size":{"lt":8}}`),
	)
	requireStrings(t, sortedRecordIDs(both), []string{"u-1", "u-3"}, "List(dark and size<8)")

	// The filter drops u-5, because backends order nulls differently.
	page1 := e.list(t, "xdb:///prefs",
		xdb.IsNull("editor.tab_size", false),
		xdb.OrderBy{"editor.tab_size", "id"},
		xdb.Limit(2),
	)
	requireStrings(t, recordIDs(page1), []string{"u-1", "u-2"}, "List page 1")
	requireEqual(t, page1.Total(), 4, "List page 1 total")
	requireEqual(t, page1.NextOffset(), 2, "List page 1 next offset")

	page2 := e.list(t, "xdb:///prefs",
		xdb.OrderBy{"-editor.tab_size", "id"},
		xdb.Eq("theme", "dark"),
		xdb.Limit(2),
		xdb.Offset(1),
	)
	requireStrings(t, recordIDs(page2), []string{"u-3", "u-1"}, "List(dark, size desc) page 2")
	requireEqual(t, page2.Total(), 3, "List(dark) total")
	requireEqual(t, page2.NextOffset(), 0, "List(dark) last page next offset")
}

func (h *harness) testKVIsolation(t *testing.T) {
	e := h.open(t)
	e.define(t, prefsSchema(), configSchema())

	e.patch(t, recordURI("prefs", "u-1"), xdb.Attr("theme", "dark"))
	e.patch(t, recordURI("config", "u-1"), xdb.Attr("theme", "corporate"), xdb.Attr("region", "in"))
	e.patch(t, recordURI("config", "global"), xdb.Attr("region", "eu"))

	prefs := e.get(t, recordURI("prefs", "u-1"))
	requireEqual(t, prefs.Len(), 1, "prefs/u-1 attribute count")
	requireAttr(t, prefs, "theme", xdb.StringVal("dark"))

	config := e.get(t, recordURI("config", "u-1"))
	requireAttr(t, config, "theme", xdb.StringVal("corporate"))

	requireStrings(t, sortedRecordIDs(e.list(t, "xdb:///prefs")), []string{"u-1"}, "List(prefs)")
	requireStrings(t, sortedRecordIDs(e.list(t, "xdb:///config")), []string{"global", "u-1"}, "List(config)")

	err := e.store.Delete(e.ctx, recordURI("config", "u-1"))
	requireNoError(t, err, "Delete(config/u-1)")
	requireAttr(t, e.get(t, recordURI("prefs", "u-1")), "theme", xdb.StringVal("dark"))

	err = e.store.DeleteSchema(e.ctx, "xdb:///config")
	requireNoError(t, err, "DeleteSchema(config)")
	requireAttr(t, e.get(t, recordURI("prefs", "u-1")), "theme", xdb.StringVal("dark"))
}
