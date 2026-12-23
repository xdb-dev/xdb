package drivertest

import (
	"testing"

	"github.com/xdb-dev/xdb"
)

func (h *harness) testBatchWrite(t *testing.T) {
	t.Run("PutManyStrictAndKV", func(t *testing.T) {
		e := h.open(t)
		e.define(t, usersSchema(), prefsSchema())

		r1 := e.record(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada"))
		r2 := e.record(t, recordURI("users", "u-2"), xdb.Attr("name", "Grace"))
		r3 := e.record(t, recordURI("prefs", "p-1"), xdb.Attr("theme", "dark"))

		saved, err := e.store.PutMany(e.ctx, []xdb.Record{r1, r2, r3})
		requireNoError(t, err, "PutMany")
		requireEqual(t, len(saved), 3, "PutMany len")
		requireEqual(t, saved[0].Version(), int64(1), "u-1 version")
		requireEqual(t, saved[1].Version(), int64(1), "u-2 version")
		requireEqual(t, saved[2].Version(), int64(1), "p-1 version")

		// Upsert same ID twice in one PutMany increments version cleanly.
		r1v2 := e.record(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada L."))
		r1v3 := e.record(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada Lovelace"))
		saved2, err := e.store.PutMany(e.ctx, []xdb.Record{r1v2, r1v3})
		requireNoError(t, err, "PutMany duplicate ID")
		requireEqual(t, saved2[0].Version(), int64(2), "u-1 v2")
		requireEqual(t, saved2[1].Version(), int64(3), "u-1 v3")

		got, err := e.store.Get(e.ctx, recordURI("users", "u-1"))
		requireNoError(t, err, "Get u-1")
		assertAttrString(t, got, "name", "Ada Lovelace")
		requireEqual(t, got.Version(), int64(3), "stored version")
	})

	t.Run("DeleteManyStrictKVAndEdges", func(t *testing.T) {
		e := h.open(t)
		e.define(t, tasksSchema(), prefsSchema())

		e.put(t, recordURI("tasks", "t-1"), xdb.Attr("title", "One"))
		e.put(t, recordURI("tasks", "t-2"), xdb.Attr("title", "Two"))
		e.put(t, recordURI("tasks", "t-3"), xdb.Attr("title", "Three"))
		e.put(t, recordURI("prefs", "p-1"), xdb.Attr("theme", "dark"))
		e.link(t, recordURI("tasks", "t-1"), "blocks", recordURI("tasks", "t-2"))
		e.link(t, recordURI("tasks", "t-2"), "blocks", recordURI("tasks", "t-3"))

		err := e.store.DeleteMany(e.ctx, []string{
			recordURI("tasks", "t-2"),
			recordURI("tasks", "missing"),
			recordURI("prefs", "p-1"),
		})
		requireNoError(t, err, "DeleteMany")

		_, err = e.store.Get(e.ctx, recordURI("tasks", "t-2"))
		requireErrorIs(t, err, xdb.ErrNotFound, "t-2 deleted")
		_, err = e.store.Get(e.ctx, recordURI("prefs", "p-1"))
		requireErrorIs(t, err, xdb.ErrNotFound, "p-1 deleted")

		// Incoming edge from t-1 -> t-2 must have been cleaned up.
		page, err := e.store.Neighbors(e.ctx, recordURI("tasks", "t-1"), "blocks")
		requireNoError(t, err, "Neighbors t-1")
		requireEqual(t, page.Len(), 0, "t-1 blocks cleaned up")
	})

	t.Run("MultiNamespaceAndTxScope", func(t *testing.T) {
		if h.opts.SingleNamespace {
			t.Skip("single-namespace backend")
		}
		e := h.open(t)
		e.define(t, usersSchema(), xdb.Schema("billing/accounts", xdb.Field("label", xdb.String, xdb.Required)))

		r1 := e.record(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada"))
		r2 := e.record(t, "xdb://billing/accounts/a-1", xdb.Attr("label", "Main"))

		saved, err := e.store.PutMany(e.ctx, []xdb.Record{r1, r2})
		requireNoError(t, err, "PutMany multi-ns")
		requireEqual(t, len(saved), 2, "PutMany multi-ns len")

		err = e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
			_, err := tx.PutMany(e.ctx, []xdb.Record{r1, r2})
			return err
		})
		requireErrorIs(t, err, xdb.ErrCrossNamespaceTx, "Tx.PutMany cross-ns")

		err = e.store.DeleteMany(e.ctx, []string{recordURI("users", "u-1"), "xdb://billing/accounts/a-1"})
		requireNoError(t, err, "DeleteMany multi-ns")

		got, err := e.store.GetMany(e.ctx, []string{recordURI("users", "u-1"), "xdb://billing/accounts/a-1"})
		requireNoError(t, err, "GetMany after DeleteMany")
		requireEqual(t, len(got), 0, "both deleted")
	})

	t.Run("CollectionPutAndDeleteMany", func(t *testing.T) {
		type userRow struct {
			ID   string `xdb:"_id"`
			Name string `xdb:"name"`
		}

		e := h.open(t)
		e.define(t, usersSchema())
		users := xdb.Collection[userRow](e.store, schemaURI(usersSchema()))

		saved, err := users.PutMany(e.ctx, map[string]userRow{
			"u-1": {Name: "Ada"},
			"u-2": {Name: "Grace"},
		})
		requireNoError(t, err, "Collection.PutMany")
		requireEqual(t, len(saved), 2, "Collection.PutMany len")

		err = users.DeleteMany(e.ctx, []string{"u-1", "u-2", "missing"})
		requireNoError(t, err, "Collection.DeleteMany")

		items, err := users.GetMany(e.ctx, []string{"u-1", "u-2"})
		requireNoError(t, err, "Collection.GetMany after delete")
		requireEqual(t, len(items), 0, "all deleted")
	})
}
