package drivertest

import (
	"context"
	"errors"
	"testing"

	"github.com/xdb-dev/xdb"
)

var errRollback = errors.New("drivertest: roll back")

// testTx covers single-namespace atomic transactions.
func (h *harness) testTx(t *testing.T) {
	t.Run("Commit", h.testTxCommit)
	t.Run("RollbackOnError", h.testTxRollbackOnError)
	t.Run("RollbackOnFailedWrite", h.testTxRollbackOnFailedWrite)
	t.Run("ReadsOwnWrites", h.testTxReadsOwnWrites)
	t.Run("Session", h.testTxSession)
	t.Run("CrossNamespace", h.testTxCrossNamespace)
	t.Run("NamedNamespace", h.testTxNamedNamespace)
}

func (h *harness) testTxCommit(t *testing.T) {
	e := h.open(t)
	e.requireTxDriver(t)
	e.define(t, notesSchema())
	n1 := recordURI("notes", "n-1")
	n2 := recordURI("notes", "n-2")

	err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		for _, uri := range []string{n1, n2} {
			if _, err := tx.Put(e.ctx, e.record(t, uri, xdb.Attr("title", uri))); err != nil {
				return err
			}
		}
		if err := tx.Link(e.ctx, n1, "refs", n2); err != nil {
			return err
		}
		_, err := tx.Patch(e.ctx, e.record(t, n1, xdb.Attr("status", "linked")))
		return err
	})
	requireNoError(t, err, "Tx")

	got := e.get(t, n1)
	requireAttr(t, got, "status", xdb.StringVal("linked"))
	requireEqual(t, got.Version(), int64(2), "version after Tx")
	e.get(t, n2)

	refs := e.neighbors(t, n1, "refs")
	requireStrings(t, linkDsts(refs), []string{n2}, "Neighbors after Tx")
}

func (h *harness) testTxRollbackOnError(t *testing.T) {
	e := h.open(t)
	e.requireTxDriver(t)
	e.define(t, notesSchema())
	kept := recordURI("notes", "kept")
	e.put(t, kept, xdb.Attr("title", "before"))

	err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		if _, err := tx.Put(e.ctx, e.record(t, recordURI("notes", "n-1"), xdb.Attr("title", "T"))); err != nil {
			return err
		}
		if _, err := tx.Patch(e.ctx, e.record(t, kept, xdb.Attr("title", "after"))); err != nil {
			return err
		}
		if err := tx.Link(e.ctx, kept, "refs", recordURI("notes", "n-1")); err != nil {
			return err
		}
		if err := tx.Delete(e.ctx, kept); err != nil {
			return err
		}
		return errRollback
	})
	requireErrorIs(t, err, errRollback, "Tx")

	e.requireNotFound(t, recordURI("notes", "n-1"))
	got := e.get(t, kept)
	requireAttr(t, got, "title", xdb.StringVal("before"))
	requireEqual(t, got.Version(), int64(1), "version after rollback")
	requireEqual(t, e.neighbors(t, kept, "refs").Len(), 0, "Neighbors after rollback")
}

func (h *harness) testTxRollbackOnFailedWrite(t *testing.T) {
	e := h.open(t)
	e.requireTxDriver(t)
	e.define(t, articlesSchema())
	e.put(t, recordURI("articles", "a-1"), xdb.Attr("title", "A"), xdb.Attr("slug", "taken"))

	err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		if _, err := tx.Put(e.ctx, e.record(t, recordURI("articles", "a-2"), xdb.Attr("title", "B"))); err != nil {
			return err
		}
		_, err := tx.Put(e.ctx, e.record(t,
			recordURI("articles", "a-3"),
			xdb.Attr("title", "C"),
			xdb.Attr("slug", "taken"),
		))
		return err
	})
	requireErrorIs(t, err, xdb.ErrUniqueViolation, "Tx")
	e.requireNotFound(t, recordURI("articles", "a-2"))
	e.requireNotFound(t, recordURI("articles", "a-3"))

	err = e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		_, err := tx.Patch(
			e.ctx,
			e.record(t, recordURI("articles", "a-1"), xdb.Attr("title", "stale")),
			xdb.IfVersion(99),
		)
		return err
	})
	requireErrorIs(t, err, xdb.ErrConflict, "Tx with stale IfVersion")
	requireAttr(t, e.get(t, recordURI("articles", "a-1")), "title", xdb.StringVal("A"))
}

func (h *harness) testTxReadsOwnWrites(t *testing.T) {
	e := h.open(t)
	e.requireTxDriver(t)
	e.define(t, notesSchema(), prefsSchema())
	n1 := recordURI("notes", "n-1")

	err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		if _, err := tx.Put(e.ctx, e.record(t, n1, xdb.Attr("title", "draft"))); err != nil {
			return err
		}
		if _, err := tx.Patch(e.ctx, e.record(t, recordURI("prefs", "u-1"), xdb.Attr("theme", "dark"))); err != nil {
			return err
		}

		got, err := tx.Get(e.ctx, n1)
		if err != nil {
			return err
		}
		requireAttr(t, got, "title", xdb.StringVal("draft"))

		theme, err := tx.GetField(e.ctx, fieldURI("prefs", "u-1", "theme"))
		if err != nil {
			return err
		}
		requireValue(t, theme, xdb.StringVal("dark"), "tx.GetField(theme)")

		page, err := tx.List(e.ctx, "xdb:///notes", xdb.Eq("title", "draft"))
		if err != nil {
			return err
		}
		requireStrings(t, recordIDs(page), []string{"n-1"}, "tx.List")

		if err := tx.DeleteField(e.ctx, fieldURI("prefs", "u-1", "theme")); err != nil {
			return err
		}
		_, err = tx.GetField(e.ctx, fieldURI("prefs", "u-1", "theme"))
		requireErrorIs(t, err, xdb.ErrNotFound, "tx.GetField after tx.DeleteField")
		return nil
	})
	requireNoError(t, err, "Tx")
}

// putNote writes a note through any [xdb.Session].
func putNote(ctx context.Context, s xdb.Session, id, title string) error {
	rec, err := xdb.NewRecord(recordURI("notes", id), xdb.Attr("title", title))
	if err != nil {
		return err
	}
	_, err = s.Put(ctx, rec)
	return err
}

func (h *harness) testTxSession(t *testing.T) {
	e := h.open(t)
	e.requireTxDriver(t)
	e.define(t, notesSchema(), booksSchema())

	err := putNote(e.ctx, e.store, "outside", "store session")
	requireNoError(t, err, "putNote(store)")

	err = e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		if err := putNote(e.ctx, tx, "inside", "tx session"); err != nil {
			return err
		}

		books := xdb.Collection[book](tx, "xdb:///books")
		if _, err := books.Put(e.ctx, "b-1", book{Title: "Dune", Pages: 412}); err != nil {
			return err
		}
		got, rec, err := books.Get(e.ctx, "b-1")
		if err != nil {
			return err
		}
		requireEqual(t, got.Title, "Dune", "tx Collection.Get title")
		requireEqual(t, rec.Version(), int64(1), "tx Collection.Get version")

		walked, err := tx.Walk(e.ctx, recordURI("notes", "inside"), "refs")
		if err != nil {
			return err
		}
		requireEqual(t, len(walked), 0, "tx.Walk count")
		return nil
	})
	requireNoError(t, err, "Tx")

	requireAttr(t, e.get(t, recordURI("notes", "inside")), "title", xdb.StringVal("tx session"))
	requireAttr(t, e.get(t, recordURI("books", "b-1")), "title", xdb.StringVal("Dune"))

	err = e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		books := xdb.Collection[book](tx, "xdb:///books")
		if _, err := books.Put(e.ctx, "b-2", book{Title: "Emma"}); err != nil {
			return err
		}
		return errRollback
	})
	requireErrorIs(t, err, errRollback, "Tx with Collection")
	e.requireNotFound(t, recordURI("books", "b-2"))
}

func (h *harness) testTxCrossNamespace(t *testing.T) {
	e := h.open(t)
	e.requireTxDriver(t)
	e.define(t, notesSchema())
	if !e.opts.SingleNamespace {
		e.define(t, xdb.Schema("billing/invoices", xdb.Field("amount", xdb.Int)))
	}
	n1 := recordURI("notes", "n-1")

	cases := []struct {
		name string
		op   func(tx *xdb.Tx) error
	}{
		{"put", func(tx *xdb.Tx) error {
			_, err := tx.Put(e.ctx, e.record(t, "xdb://billing/invoices/i-1", xdb.Attr("amount", 1)))
			return err
		}},
		{"get", func(tx *xdb.Tx) error {
			_, err := tx.Get(e.ctx, "xdb://billing/invoices/i-1")
			return err
		}},
		{"list", func(tx *xdb.Tx) error {
			_, err := tx.List(e.ctx, "xdb://billing/invoices")
			return err
		}},
		{"delete", func(tx *xdb.Tx) error {
			return tx.Delete(e.ctx, "xdb://billing/invoices/i-1")
		}},
		{"link", func(tx *xdb.Tx) error {
			return tx.Link(e.ctx, "xdb://billing/invoices/i-1", "refs", n1)
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
				if err := putNote(e.ctx, tx, "n-1", "inside"); err != nil {
					return err
				}
				return tc.op(tx)
			})
			requireErrorIs(t, err, xdb.ErrCrossNamespaceTx, "Tx(%s in another namespace)", tc.name)
			e.requireNotFound(t, n1)
		})
	}
}

func (h *harness) testTxNamedNamespace(t *testing.T) {
	e := h.open(t)
	e.requireTxDriver(t)
	e.requireMultiNamespace(t)
	e.define(t,
		notesSchema(),
		xdb.Schema("billing/invoices", xdb.Field("amount", xdb.Int, xdb.Required)),
	)

	err := e.store.Tx(e.ctx, "billing", func(tx *xdb.Tx) error {
		_, err := tx.Put(e.ctx, e.record(t, "xdb://billing/invoices/i-1", xdb.Attr("amount", 10)))
		return err
	})
	requireNoError(t, err, "Tx(billing)")
	requireAttr(t, e.get(t, "xdb://billing/invoices/i-1"), "amount", xdb.IntVal(10))

	err = e.store.Tx(e.ctx, "billing", func(tx *xdb.Tx) error {
		if _, err := tx.Put(e.ctx, e.record(t, "xdb://billing/invoices/i-2", xdb.Attr("amount", 20))); err != nil {
			return err
		}
		return putNote(e.ctx, tx, "n-1", "default namespace")
	})
	requireErrorIs(t, err, xdb.ErrCrossNamespaceTx, "Tx(billing) touching the default namespace")
	e.requireNotFound(t, "xdb://billing/invoices/i-2")
	e.requireNotFound(t, recordURI("notes", "n-1"))
}
