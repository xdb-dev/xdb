package drivertest

import (
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// testCollection covers the typed [xdb.TypedCollection] codec over a store.
func (h *harness) testCollection(t *testing.T) {
	t.Run("PutGet", h.testCollectionPutGet)
	t.Run("Patch", h.testCollectionPatch)
	t.Run("List", h.testCollectionList)
	t.Run("Delete", h.testCollectionDelete)
	t.Run("IfVersion", h.testCollectionIfVersion)
	t.Run("SchemaViolation", h.testCollectionSchemaViolation)
}

func (e *env) requireBook(t *testing.T, got, want book) {
	t.Helper()
	requireEqual(t, got.Title, want.Title, "book Title")
	requireEqual(t, got.Status, want.Status, "book Status")
	requireEqual(t, got.Pages, want.Pages, "book Pages")
	requireEqual(t, got.Rating, want.Rating, "book Rating")
	requireEqual(t, got.Available, want.Available, "book Available")

	wantTime := e.expectTime(want.Published)
	requireTrue(t, got.Published.Equal(wantTime), "book Published = %v, want %v", got.Published, wantTime)
}

func (h *harness) testCollectionPutGet(t *testing.T) {
	e := h.open(t)
	e.define(t, booksSchema())
	books := xdb.Collection[book](e.store, "xdb:///books")

	want := book{
		Title:     "Dune",
		Status:    "shelved",
		Pages:     412,
		Rating:    4.5,
		Available: true,
		Published: time.Date(1965, 8, 1, 12, 30, 0, 123456789, time.UTC),
	}
	rec, err := books.Put(e.ctx, "b-1", want)
	requireNoError(t, err, "Collection.Put")
	requireEqual(t, rec.URI().String(), recordURI("books", "b-1"), "Collection.Put URI")
	requireEqual(t, rec.Version(), int64(1), "Collection.Put version")

	got, meta, err := books.Get(e.ctx, "b-1")
	requireNoError(t, err, "Collection.Get")
	e.requireBook(t, got, want)
	requireEqual(t, meta.Version(), int64(1), "Collection.Get version")
	requireEqual(t, meta.URI().ID(), "b-1", "Collection.Get ID")

	// The struct and the untyped record see the same data.
	raw := e.get(t, recordURI("books", "b-1"))
	requireAttr(t, raw, "title", xdb.StringVal("Dune"))
	requireAttr(t, raw, "pages", xdb.IntVal(412))
	requireAttr(t, raw, "rating", xdb.FloatVal(4.5))
	requireAttr(t, raw, "available", xdb.BoolVal(true))

	_, _, err = books.Get(e.ctx, "missing")
	requireErrorIs(t, err, xdb.ErrNotFound, "Collection.Get(missing)")
}

func (h *harness) testCollectionPatch(t *testing.T) {
	e := h.open(t)
	e.define(t, booksSchema())
	books := xdb.Collection[book](e.store, "xdb:///books")

	_, err := books.Put(e.ctx, "b-1", book{Title: "Emma", Status: "new", Pages: 300})
	requireNoError(t, err, "Collection.Put")

	rec, err := books.Patch(e.ctx, "b-1", []xdb.AttrPair{
		xdb.Attr("status", "read"),
		xdb.Attr("rating", 4.0),
	})
	requireNoError(t, err, "Collection.Patch")
	requireEqual(t, rec.Version(), int64(2), "Collection.Patch version")

	got, _, err := books.Get(e.ctx, "b-1")
	requireNoError(t, err, "Collection.Get")
	requireEqual(t, got.Title, "Emma", "Title after Patch")
	requireEqual(t, got.Status, "read", "Status after Patch")
	requireEqual(t, got.Pages, 300, "Pages after Patch")
	requireEqual(t, got.Rating, 4.0, "Rating after Patch")
}

func (h *harness) testCollectionList(t *testing.T) {
	e := h.open(t)
	e.define(t, booksSchema())
	books := xdb.Collection[book](e.store, "xdb:///books")

	seed := []struct {
		id   string
		book book
	}{
		{"b-1", book{Title: "Dune", Pages: 412, Available: true}},
		{"b-2", book{Title: "Emma", Pages: 474, Available: false}},
		{"b-3", book{Title: "Ulysses", Pages: 730, Available: true}},
		{"b-4", book{Title: "Beloved", Pages: 324, Available: true}},
	}
	for _, s := range seed {
		_, err := books.Put(e.ctx, s.id, s.book)
		requireNoError(t, err, "Collection.Put(%s)", s.id)
	}
	_, err := books.Patch(e.ctx, "b-3", []xdb.AttrPair{xdb.Attr("status", "read")})
	requireNoError(t, err, "Collection.Patch(b-3)")

	page, err := books.List(e.ctx,
		xdb.Eq("available", true),
		xdb.FilterJSON(`{"pages":{"gt":400}}`),
		xdb.OrderBy{"-pages"},
	)
	requireNoError(t, err, "Collection.List")
	requireEqual(t, page.Total(), 2, "Collection.List total")

	var titles []string
	versions := map[string]int64{}
	for item := range page.All() {
		titles = append(titles, item.Value().Title)
		versions[item.Record().URI().ID()] = item.Record().Version()
		requireTrue(t, !item.Record().Updated().IsZero(), "item %s has a zero Updated time", item.Record().URI())
	}
	requireStrings(t, titles, []string{"Ulysses", "Dune"}, "Collection.List titles")
	requireEqual(t, versions["b-3"], int64(2), "b-3 version")
	requireEqual(t, versions["b-1"], int64(1), "b-1 version")

	paged, err := books.List(e.ctx, xdb.OrderBy{"pages"}, xdb.Limit(3))
	requireNoError(t, err, "Collection.List(Limit 3)")
	requireEqual(t, paged.Len(), 3, "Collection.List(Limit 3) count")
	requireEqual(t, paged.Total(), 4, "Collection.List(Limit 3) total")
	requireEqual(t, paged.NextOffset(), 3, "Collection.List(Limit 3) next offset")

	var first []string
	for item := range paged.All() {
		first = append(first, item.Value().Title)
	}
	requireStrings(t, first, []string{"Beloved", "Dune", "Emma"}, "Collection.List(order pages) titles")
}

func (h *harness) testCollectionDelete(t *testing.T) {
	e := h.open(t)
	e.define(t, booksSchema())
	books := xdb.Collection[book](e.store, "xdb:///books")

	_, err := books.Put(e.ctx, "b-1", book{Title: "Dune"})
	requireNoError(t, err, "Collection.Put")

	err = books.Delete(e.ctx, "b-1")
	requireNoError(t, err, "Collection.Delete")

	_, _, err = books.Get(e.ctx, "b-1")
	requireErrorIs(t, err, xdb.ErrNotFound, "Collection.Get after Delete")

	err = books.Delete(e.ctx, "b-1")
	requireErrorIs(t, err, xdb.ErrNotFound, "second Collection.Delete")
}

func (h *harness) testCollectionIfVersion(t *testing.T) {
	e := h.open(t)
	e.define(t, booksSchema())
	books := xdb.Collection[book](e.store, "xdb:///books")

	rec, err := books.Put(e.ctx, "b-1", book{Title: "Dune"})
	requireNoError(t, err, "Collection.Put")

	_, err = books.Put(e.ctx, "b-1", book{Title: "Dune II"}, xdb.IfVersion(rec.Version()+1))
	requireErrorIs(t, err, xdb.ErrConflict, "Collection.Put(stale IfVersion)")

	_, err = books.Patch(e.ctx, "b-1", []xdb.AttrPair{xdb.Attr("pages", 1)}, xdb.IfVersion(rec.Version()+1))
	requireErrorIs(t, err, xdb.ErrConflict, "Collection.Patch(stale IfVersion)")

	err = books.Delete(e.ctx, "b-1", xdb.IfVersion(rec.Version()+1))
	requireErrorIs(t, err, xdb.ErrConflict, "Collection.Delete(stale IfVersion)")

	_, err = books.Put(e.ctx, "b-1", book{Title: "Dune II"}, xdb.IfVersion(rec.Version()))
	requireNoError(t, err, "Collection.Put(current IfVersion)")
}

func (h *harness) testCollectionSchemaViolation(t *testing.T) {
	e := h.open(t)
	e.define(t, booksSchema())

	type wrongKind struct {
		Title string `xdb:"title"`
		Pages string `xdb:"pages"`
	}
	_, err := xdb.Collection[wrongKind](e.store, "xdb:///books").Put(e.ctx, "b-1", wrongKind{Title: "T", Pages: "many"})
	requireErrorIs(t, err, xdb.ErrSchemaViolation, "Collection.Put(wrong kind)")

	type undeclared struct {
		Title string `xdb:"title"`
		Color string `xdb:"color"`
	}
	_, err = xdb.Collection[undeclared](e.store, "xdb:///books").Put(e.ctx, "b-2", undeclared{Title: "T", Color: "red"})
	requireErrorIs(t, err, xdb.ErrSchemaViolation, "Collection.Put(undeclared field)")

	e.requireNotFound(t, recordURI("books", "b-1"))
	e.requireNotFound(t, recordURI("books", "b-2"))
}
