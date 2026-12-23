package drivertest

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/xdb-dev/xdb"
)

// benchListSizes are the page sizes of the List benchmarks.
var benchListSizes = []int{10, 100}

// benchTargets is the number of link targets that the edge benchmarks use.
const benchTargets = 100

// benchWalkDepth is the length of the task chain that Edge/Walk follows.
const benchWalkDepth = 5

// RunBenchmarks runs the driver benchmarks against drivers from newDriver.
// Each benchmark gets a fresh driver, wraps it in an [xdb.Store], and
// measures one [xdb.Store] call per iteration:
//
//   - Put, Get, Get/Expand, and Patch of one strict record.
//   - List/10, List/100, and List/Filter: pages of a strict schema.
//   - KV/Get and KV/Patch: reads and writes on a KV schema.
//   - Edge/Link, Edge/Neighbors, Edge/Backlinks, and Edge/Walk on a self edge.
//   - Tx/BatchPut: 10 puts in one single-namespace transaction.
//
// A driver module runs them from one benchmark:
//
//	func BenchmarkSQLite(b *testing.B) {
//		drivertest.RunBenchmarks(b, func(b *testing.B) xdb.Driver {
//			drv, err := sqlite.Open(b.TempDir())
//			if err != nil {
//				b.Fatal(err)
//			}
//			return drv
//		})
//	}
func RunBenchmarks(b *testing.B, newDriver func(b *testing.B) xdb.Driver) {
	b.Helper()
	if newDriver == nil {
		b.Fatal("drivertest: newDriver must not be nil")
	}

	h := &benchHarness{
		newDriver: newDriver,
	}

	b.Run("Put", h.benchPut)
	b.Run("PutMany", func(b *testing.B) {
		for _, n := range benchListSizes {
			b.Run(strconv.Itoa(n), func(b *testing.B) {
				h.benchPutMany(b, n)
			})
		}
	})
	b.Run("DeleteMany", func(b *testing.B) {
		for _, n := range benchListSizes {
			b.Run(strconv.Itoa(n), func(b *testing.B) {
				h.benchDeleteMany(b, n)
			})
		}
	})
	b.Run("Get", h.benchGet)
	b.Run("GetExpand", h.benchGetExpand)
	b.Run("GetMany", func(b *testing.B) {
		for _, n := range benchListSizes {
			b.Run(strconv.Itoa(n), func(b *testing.B) {
				h.benchGetMany(b, n)
			})
		}
	})
	b.Run("Patch", h.benchPatch)
	b.Run("List", func(b *testing.B) {
		for _, n := range benchListSizes {
			b.Run(strconv.Itoa(n), func(b *testing.B) {
				h.benchList(b, n)
			})
		}
		b.Run("Filter", h.benchListFilter)
		b.Run("Expand", h.benchListExpand)
	})
	b.Run("KV", func(b *testing.B) {
		b.Run("Get", h.benchKVGet)
		b.Run("Patch", h.benchKVPatch)
	})
	b.Run("Edge", func(b *testing.B) {
		b.Run("Link", h.benchLink)
		b.Run("Neighbors", h.benchNeighbors)
		b.Run("Backlinks", h.benchBacklinks)
		b.Run("Walk", h.benchWalk)
	})
	b.Run("Tx", func(b *testing.B) {
		b.Run("BatchPut", h.benchTxBatchPut)
	})
}

// benchHarness carries the driver factory to every benchmark.
type benchHarness struct {
	newDriver func(b *testing.B) xdb.Driver
}

// benchEnv is one fresh store for one benchmark.
type benchEnv struct {
	ctx   context.Context
	store *xdb.Store
}

// open returns a fresh store over a new driver. The store closes when b ends.
func (h *benchHarness) open(b *testing.B) *benchEnv {
	b.Helper()

	drv := h.newDriver(b)
	if drv == nil {
		b.Fatal("drivertest: newDriver returned a nil driver")
	}

	store, err := xdb.Open(drv)
	if err != nil {
		b.Fatalf("xdb.Open: %v", err)
	}
	b.Cleanup(func() {
		if err := store.Close(); err != nil {
			b.Errorf("Store.Close: %v", err)
		}
	})

	return &benchEnv{
		ctx:   b.Context(),
		store: store,
	}
}

func (e *benchEnv) define(b *testing.B, defs ...xdb.SchemaDef) {
	b.Helper()
	for _, def := range defs {
		if err := e.store.Define(e.ctx, def); err != nil {
			b.Fatalf("Define(%s): %v", def.URI(), err)
		}
	}
}

func (e *benchEnv) record(b *testing.B, uri string, attrs ...xdb.AttrPair) xdb.Record {
	b.Helper()
	rec, err := xdb.NewRecord(uri, attrs...)
	if err != nil {
		b.Fatalf("NewRecord(%s): %v", uri, err)
	}
	return rec
}

func (e *benchEnv) put(b *testing.B, uri string, attrs ...xdb.AttrPair) {
	b.Helper()
	if _, err := e.store.Put(e.ctx, e.record(b, uri, attrs...)); err != nil {
		b.Fatalf("Put(%s): %v", uri, err)
	}
}

func (e *benchEnv) link(b *testing.B, src, edge, dst string) {
	b.Helper()
	if err := e.store.Link(e.ctx, src, edge, dst); err != nil {
		b.Fatalf("Link(%s %s %s): %v", src, edge, dst, err)
	}
}

// seedItems writes n records of itemsSchema with IDs i-000, i-001, and so on.
func (e *benchEnv) seedItems(b *testing.B, n int) {
	b.Helper()
	for i := range n {
		e.put(b, itemURI(i),
			xdb.Attr("name", "item "+strconv.Itoa(i)),
			xdb.Attr("qty", i),
			xdb.Attr("active", i%2 == 0),
		)
	}
}

// seedTasks writes n records of tasksSchema with IDs t-000, t-001, and so
// on, and returns their URIs.
func (e *benchEnv) seedTasks(b *testing.B, n int) []string {
	b.Helper()
	uris := make([]string, n)
	for i := range n {
		uris[i] = taskURI(i)
		e.put(b, uris[i], xdb.Attr("title", "task "+strconv.Itoa(i)))
	}
	return uris
}

func itemURI(i int) string {
	return recordURI("items", fmt.Sprintf("i-%03d", i))
}

func taskURI(i int) string {
	return recordURI("tasks", fmt.Sprintf("t-%03d", i))
}

func (h *benchHarness) benchPut(b *testing.B) {
	e := h.open(b)
	e.define(b, itemsSchema())

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		uri := recordURI("items", "p-"+strconv.Itoa(i))
		rec := e.record(b, uri,
			xdb.Attr("name", "item"),
			xdb.Attr("qty", i),
		)
		if _, err := e.store.Put(e.ctx, rec); err != nil {
			b.Fatalf("Put(%s): %v", uri, err)
		}
		i++
	}
}

func (h *benchHarness) benchGet(b *testing.B) {
	e := h.open(b)
	e.define(b, itemsSchema())
	e.seedItems(b, 1)
	uri := itemURI(0)

	b.ReportAllocs()
	for b.Loop() {
		if _, err := e.store.Get(e.ctx, uri); err != nil {
			b.Fatalf("Get(%s): %v", uri, err)
		}
	}
}

func (h *benchHarness) benchPatch(b *testing.B) {
	e := h.open(b)
	e.define(b, itemsSchema())
	e.seedItems(b, 1)
	uri := itemURI(0)

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		rec := e.record(b, uri, xdb.Attr("qty", i))
		if _, err := e.store.Patch(e.ctx, rec); err != nil {
			b.Fatalf("Patch(%s): %v", uri, err)
		}
		i++
	}
}

func (h *benchHarness) benchList(b *testing.B, n int) {
	e := h.open(b)
	e.define(b, itemsSchema())
	e.seedItems(b, n)
	scope := schemaURI(itemsSchema())

	b.ReportAllocs()
	for b.Loop() {
		page, err := e.store.List(e.ctx, scope, xdb.Limit(n))
		if err != nil {
			b.Fatalf("List(%s): %v", scope, err)
		}
		if page.Len() != n {
			b.Fatalf("List(%s) returned %d records, want %d", scope, page.Len(), n)
		}
	}
}

func (h *benchHarness) benchKVPatch(b *testing.B) {
	e := h.open(b)
	e.define(b, prefsSchema())
	uri := recordURI("prefs", "u-1")
	e.put(b, uri, xdb.Attr("theme", "dark"))

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		rec := e.record(b, uri, xdb.Attr("visits", i))
		if _, err := e.store.Patch(e.ctx, rec); err != nil {
			b.Fatalf("Patch(%s): %v", uri, err)
		}
		i++
	}
}

func (h *benchHarness) benchLink(b *testing.B) {
	e := h.open(b)
	e.define(b, tasksSchema())
	targets := e.seedTasks(b, benchTargets)
	src := targets[0]

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		dst := targets[i%len(targets)]
		if err := e.store.Link(e.ctx, src, "blocks", dst); err != nil {
			b.Fatalf("Link(%s blocks %s): %v", src, dst, err)
		}
		i++
	}
}

func (h *benchHarness) benchNeighbors(b *testing.B) {
	e := h.open(b)
	e.define(b, tasksSchema())
	targets := e.seedTasks(b, 11)
	src := targets[0]
	for _, dst := range targets[1:] {
		e.link(b, src, "blocks", dst)
	}

	b.ReportAllocs()
	for b.Loop() {
		page, err := e.store.Neighbors(e.ctx, src, "blocks")
		if err != nil {
			b.Fatalf("Neighbors(%s blocks): %v", src, err)
		}
		if page.Len() != len(targets)-1 {
			b.Fatalf("Neighbors(%s blocks) returned %d links, want %d", src, page.Len(), len(targets)-1)
		}
	}
}

func (h *benchHarness) benchWalk(b *testing.B) {
	e := h.open(b)
	e.define(b, tasksSchema())
	chain := e.seedTasks(b, benchWalkDepth+1)
	for i := range benchWalkDepth {
		e.link(b, chain[i], "blocks", chain[i+1])
	}
	src := chain[0]

	b.ReportAllocs()
	for b.Loop() {
		nodes, err := e.store.Walk(e.ctx, src, "blocks")
		if err != nil {
			b.Fatalf("Walk(%s blocks): %v", src, err)
		}
		if len(nodes) != benchWalkDepth {
			b.Fatalf("Walk(%s blocks) returned %d nodes, want %d", src, len(nodes), benchWalkDepth)
		}
	}
}

func (h *benchHarness) benchGetExpand(b *testing.B) {
	e := h.open(b)
	e.define(b, usersSchema(), postsSchema())
	e.put(b, recordURI("users", "u-1"), xdb.Attr("name", "Ada"))
	postURI := recordURI("posts", "p-1")
	e.put(b, postURI, xdb.Attr("title", "Hello"), xdb.Attr("author", "u-1"))

	b.ReportAllocs()
	for b.Loop() {
		if _, err := e.store.Get(e.ctx, postURI, xdb.Expand{"author"}); err != nil {
			b.Fatalf("Get(%s, Expand): %v", postURI, err)
		}
	}
}

func (h *benchHarness) benchListFilter(b *testing.B) {
	e := h.open(b)
	e.define(b, itemsSchema())
	e.seedItems(b, 100)
	scope := schemaURI(itemsSchema())
	filter := xdb.And(xdb.Eq("active", true), xdb.Gte("qty", 50))

	b.ReportAllocs()
	for b.Loop() {
		page, err := e.store.List(e.ctx, scope, filter, xdb.OrderBy{"-qty"}, xdb.Limit(20))
		if err != nil {
			b.Fatalf("List(%s, filter): %v", scope, err)
		}
		if page.Len() != 20 {
			b.Fatalf("List(%s, filter) returned %d records, want 20", scope, page.Len())
		}
	}
}

func (h *benchHarness) benchKVGet(b *testing.B) {
	e := h.open(b)
	e.define(b, prefsSchema())
	uri := recordURI("prefs", "u-1")
	e.put(b, uri,
		xdb.Attr("theme", "dark"),
		xdb.Attr("editor.tab_size", 2),
		xdb.Attr("notifications", true),
	)

	b.ReportAllocs()
	for b.Loop() {
		if _, err := e.store.Get(e.ctx, uri); err != nil {
			b.Fatalf("Get(%s): %v", uri, err)
		}
	}
}

func (h *benchHarness) benchBacklinks(b *testing.B) {
	e := h.open(b)
	e.define(b, tasksSchema())
	targets := e.seedTasks(b, 11)
	dst := targets[0]
	for _, src := range targets[1:] {
		e.link(b, src, "blocks", dst)
	}

	b.ReportAllocs()
	for b.Loop() {
		page, err := e.store.Backlinks(e.ctx, dst, "tasks.blocks")
		if err != nil {
			b.Fatalf("Backlinks(%s tasks.blocks): %v", dst, err)
		}
		if page.Len() != len(targets)-1 {
			b.Fatalf("Backlinks(%s tasks.blocks) returned %d links, want %d", dst, page.Len(), len(targets)-1)
		}
	}
}

func (h *benchHarness) benchTxBatchPut(b *testing.B) {
	e := h.open(b)
	e.define(b, itemsSchema())

	b.ReportAllocs()
	batch := 0
	for b.Loop() {
		err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
			for j := range 10 {
				uri := recordURI("items", fmt.Sprintf("tx-%d-%d", batch, j))
				rec, err := xdb.NewRecord(uri,
					xdb.Attr("name", "item"),
					xdb.Attr("qty", j),
				)
				if err != nil {
					return err
				}
				if _, err := tx.Put(e.ctx, rec); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatalf("Tx(BatchPut): %v", err)
		}
		batch++
	}
}

func (h *benchHarness) benchGetMany(b *testing.B, n int) {
	e := h.open(b)
	e.define(b, itemsSchema())
	e.seedItems(b, n)

	uris := make([]string, n)
	for i := range n {
		uris[i] = itemURI(i)
	}

	b.ReportAllocs()
	for b.Loop() {
		got, err := e.store.GetMany(e.ctx, uris)
		if err != nil {
			b.Fatalf("GetMany(%d): %v", n, err)
		}
		if len(got) != n {
			b.Fatalf("GetMany(%d) returned %d records", n, len(got))
		}
	}
}

func (h *benchHarness) benchListExpand(b *testing.B) {
	e := h.open(b)
	e.define(b, usersSchema(), postsSchema())
	for i := range 5 {
		e.put(b, recordURI("users", fmt.Sprintf("u-%d", i)), xdb.Attr("name", fmt.Sprintf("User %d", i)))
	}
	for i := range 50 {
		e.put(b, recordURI("posts", fmt.Sprintf("p-%03d", i)),
			xdb.Attr("title", fmt.Sprintf("Post %d", i)),
			xdb.Attr("author", fmt.Sprintf("u-%d", i%5)),
		)
	}
	scope := schemaURI(postsSchema())

	b.ReportAllocs()
	for b.Loop() {
		page, err := e.store.List(e.ctx, scope, xdb.Expand{"author"}, xdb.Limit(50))
		if err != nil {
			b.Fatalf("List(Expand): %v", err)
		}
		if page.Len() != 50 {
			b.Fatalf("List(Expand) returned %d records, want 50", page.Len())
		}
	}
}

func (h *benchHarness) benchPutMany(b *testing.B, n int) {
	e := h.open(b)
	e.define(b, itemsSchema())

	recs := make([]xdb.Record, n)
	for i := range n {
		recs[i] = e.record(b, itemURI(i),
			xdb.Attr("name", "item "+strconv.Itoa(i)),
			xdb.Attr("qty", i),
			xdb.Attr("active", i%2 == 0),
		)
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := e.store.PutMany(e.ctx, recs); err != nil {
			b.Fatalf("PutMany(%d): %v", n, err)
		}
	}
}

func (h *benchHarness) benchDeleteMany(b *testing.B, n int) {
	e := h.open(b)
	e.define(b, itemsSchema())

	recs := make([]xdb.Record, n)
	uris := make([]string, n)
	for i := range n {
		uris[i] = itemURI(i)
		recs[i] = e.record(b, uris[i],
			xdb.Attr("name", "item "+strconv.Itoa(i)),
			xdb.Attr("qty", i),
		)
	}

	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		if _, err := e.store.PutMany(e.ctx, recs); err != nil {
			b.Fatalf("PutMany(%d): %v", n, err)
		}
		b.StartTimer()
		if err := e.store.DeleteMany(e.ctx, uris); err != nil {
			b.Fatalf("DeleteMany(%d): %v", n, err)
		}
	}
}
