package drivertest

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/xdb-dev/xdb"
)

func (h *harness) testBatchGet(t *testing.T) {
	t.Run("StrictAndKV", func(t *testing.T) {
		e := h.open(t)
		e.define(t, usersSchema(), prefsSchema())
		e.put(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada"))
		e.put(t, recordURI("users", "u-2"), xdb.Attr("name", "Grace"))
		e.put(t, recordURI("prefs", "p-1"), xdb.Attr("theme", "dark"), xdb.Attr("tab_size", 2))

		got, err := e.store.GetMany(e.ctx, []string{
			recordURI("users", "u-1"),
			recordURI("users", "u-1"), // duplicate
			recordURI("users", "u-2"),
			recordURI("users", "missing"),
			recordURI("prefs", "p-1"),
			recordURI("prefs", "missing"),
		})
		requireNoError(t, err, "GetMany")
		requireEqual(t, len(got), 3, "GetMany count")

		u1, ok := got[recordURI("users", "u-1")]
		requireTrue(t, ok, "u-1 present")
		assertAttrString(t, u1, "name", "Ada")

		u2, ok := got[recordURI("users", "u-2")]
		requireTrue(t, ok, "u-2 present")
		assertAttrString(t, u2, "name", "Grace")

		p1, ok := got[recordURI("prefs", "p-1")]
		requireTrue(t, ok, "p-1 present")
		assertAttrString(t, p1, "theme", "dark")
	})

	t.Run("Empty", func(t *testing.T) {
		e := h.open(t)
		got, err := e.store.GetMany(e.ctx, nil)
		requireNoError(t, err, "GetMany(nil)")
		requireEqual(t, len(got), 0, "GetMany(nil) len")
	})

	t.Run("ExpandAndListExpand", func(t *testing.T) {
		e := h.open(t)
		e.define(t, usersSchema(), postsSchema())
		e.put(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada"))
		e.put(t, recordURI("users", "u-2"), xdb.Attr("name", "Grace"))
		e.put(t, recordURI("posts", "p-1"), xdb.Attr("title", "First"), xdb.Attr("author", "u-1"))
		e.put(t, recordURI("posts", "p-2"), xdb.Attr("title", "Second"), xdb.Attr("author", "u-1"))
		e.put(t, recordURI("posts", "p-3"), xdb.Attr("title", "Third"), xdb.Attr("author", "u-2"))

		got, err := e.store.GetMany(e.ctx, []string{
			recordURI("posts", "p-1"),
			recordURI("posts", "p-3"),
		}, xdb.Expand{"author"})
		requireNoError(t, err, "GetMany(Expand)")
		requireEqual(t, len(got), 2, "GetMany(Expand) count")
		assertExpandedAuthor(t, got[recordURI("posts", "p-1")], "u-1", "Ada")
		assertExpandedAuthor(t, got[recordURI("posts", "p-3")], "u-2", "Grace")

		page, err := e.store.List(e.ctx, schemaURI(postsSchema()), xdb.Expand{"author"}, xdb.OrderBy{"id"})
		requireNoError(t, err, "List(Expand)")
		requireEqual(t, page.Len(), 3, "List(Expand) len")

		recs := slices.Collect(page.All())
		assertExpandedAuthor(t, recs[0], "u-1", "Ada")
		assertExpandedAuthor(t, recs[1], "u-1", "Ada")
		assertExpandedAuthor(t, recs[2], "u-2", "Grace")
	})

	t.Run("MultiNamespace", func(t *testing.T) {
		if h.opts.SingleNamespace {
			t.Skip("single-namespace backend")
		}
		e := h.open(t)
		e.define(t, usersSchema(), xdb.Schema("billing/accounts", xdb.Field("label", xdb.String, xdb.Required)))
		e.put(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada"))
		e.put(t, "xdb://billing/accounts/a-1", xdb.Attr("label", "Main"))

		got, err := e.store.GetMany(e.ctx, []string{
			recordURI("users", "u-1"),
			"xdb://billing/accounts/a-1",
		})
		requireNoError(t, err, "GetMany multi-ns")
		requireEqual(t, len(got), 2, "GetMany multi-ns count")
		assertAttrString(t, got[recordURI("users", "u-1")], "name", "Ada")
		assertAttrString(t, got["xdb://billing/accounts/a-1"], "label", "Main")
	})

	t.Run("TxCrossNamespace", func(t *testing.T) {
		if h.opts.SingleNamespace {
			t.Skip("single-namespace backend")
		}
		e := h.open(t)
		e.define(t, usersSchema())

		err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
			_, err := tx.GetMany(e.ctx, []string{
				recordURI("users", "u-1"),
				"xdb://billing/accounts/a-1",
			})
			return err
		})
		requireErrorIs(t, err, xdb.ErrCrossNamespaceTx, "Tx.GetMany cross-ns")
	})

	t.Run("CollectionGetMany", func(t *testing.T) {
		type userRow struct {
			ID   string `xdb:"_id"`
			Name string `xdb:"name"`
		}

		e := h.open(t)
		e.define(t, usersSchema())
		e.put(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada"))
		e.put(t, recordURI("users", "u-2"), xdb.Attr("name", "Grace"))

		users := xdb.Collection[userRow](e.store, schemaURI(usersSchema()))
		items, err := users.GetMany(e.ctx, []string{"u-1", "u-2", "missing"})
		requireNoError(t, err, "Collection.GetMany")
		requireEqual(t, len(items), 2, "Collection.GetMany count")
		requireEqual(t, items["u-1"].Value().Name, "Ada", "u-1 name")
		requireEqual(t, items["u-2"].Value().Name, "Grace", "u-2 name")
	})
}

func assertAttrString(t *testing.T, rec xdb.Record, attr, want string) {
	t.Helper()
	v, ok := rec.Get(attr)
	requireTrue(t, ok, "attr %s present", attr)
	got, err := v.AsString()
	requireNoError(t, err, "attr %s AsString", attr)
	requireEqual(t, got, want, "attr %s", attr)
}

func assertExpandedAuthor(t *testing.T, rec xdb.Record, wantID, wantName string) {
	t.Helper()
	v, ok := rec.Get("author")
	requireTrue(t, ok, "author present")
	raw, err := v.AsJSON()
	requireNoError(t, err, "author AsJSON")

	var doc map[string]any
	requireNoError(t, json.Unmarshal(raw, &doc), "unmarshal expanded author")
	requireEqual(t, doc["id"], any(wantID), "expanded author id")
	requireEqual(t, doc["name"], any(wantName), "expanded author name")
}
