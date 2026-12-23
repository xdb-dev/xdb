package drivertest

import (
	"fmt"
	"testing"

	"github.com/xdb-dev/xdb"
)

// testEdges covers Single, Many, and polymorphic edges, hydration, walks, and
// link cleanup on delete.
func (h *harness) testEdges(t *testing.T) {
	t.Run("SingleForeignKey", h.testSingleForeignKey)
	t.Run("SingleExpand", h.testSingleExpand)
	t.Run("ManyLinkUnlink", h.testManyLinkUnlink)
	t.Run("LinkUpsertsProps", h.testLinkUpsertsProps)
	t.Run("LinkRejectsBadEdge", h.testLinkRejectsBadEdge)
	t.Run("NeighborsPage", h.testNeighborsPage)
	t.Run("NeighborsFilter", h.testNeighborsFilter)
	t.Run("Backlinks", h.testBacklinks)
	t.Run("IncludeRecords", h.testIncludeRecords)
	t.Run("Polymorphic", h.testPolymorphic)
	t.Run("PolymorphicCrossNamespace", h.testPolymorphicCrossNamespace)
	t.Run("Walk", h.testWalk)
	t.Run("DeleteSourceRemovesLinks", h.testDeleteSourceRemovesLinks)
	t.Run("DeleteTargetRemovesLinks", h.testDeleteTargetRemovesLinks)
}

// seedGraph defines users, tags, and posts, and writes:
//
//	users: u-1 (Ada), u-2 (Linus)
//	tags:  go (Go), db (Databases), sql (SQL)
//	posts: p-1 (author u-1), p-2 (author u-2)
func (e *env) seedGraph(t *testing.T) {
	t.Helper()
	e.define(t, usersSchema(), tagsSchema(), postsSchema())

	e.put(t, recordURI("users", "u-1"), xdb.Attr("name", "Ada"))
	e.put(t, recordURI("users", "u-2"), xdb.Attr("name", "Linus"))
	e.put(t, recordURI("tags", "go"), xdb.Attr("label", "Go"))
	e.put(t, recordURI("tags", "db"), xdb.Attr("label", "Databases"))
	e.put(t, recordURI("tags", "sql"), xdb.Attr("label", "SQL"))
	e.put(t, recordURI("posts", "p-1"), xdb.Attr("title", "First"), xdb.Attr("author", "u-1"))
	e.put(t, recordURI("posts", "p-2"), xdb.Attr("title", "Second"), xdb.Attr("author", "u-2"))
}

func (h *harness) testSingleForeignKey(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)

	got := e.get(t, recordURI("posts", "p-1"))
	requireAttr(t, got, "author", xdb.StringVal("u-1"))

	cases := []struct {
		name  string
		attrs []xdb.AttrPair
	}{
		{"dangling_target", []xdb.AttrPair{
			xdb.Attr("title", "T"),
			xdb.Attr("author", "u-missing"),
		}},
		{"missing_required_edge", []xdb.AttrPair{
			xdb.Attr("title", "T"),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uri := recordURI("posts", tc.name)
			_, err := e.store.Put(e.ctx, e.record(t, uri, tc.attrs...))
			requireErrorIs(t, err, xdb.ErrSchemaViolation, "Put(%s)", tc.name)
			e.requireNotFound(t, uri)
		})
	}

	_, err := e.store.Patch(e.ctx, e.record(t, recordURI("posts", "p-1"), xdb.Attr("author", "u-missing")))
	requireErrorIs(t, err, xdb.ErrSchemaViolation, "Patch(dangling author)")

	e.patch(t, recordURI("posts", "p-1"), xdb.Attr("author", "u-2"))
	requireAttr(t, e.get(t, recordURI("posts", "p-1")), "author", xdb.StringVal("u-2"))

	byAuthor := e.list(t, "xdb:///posts", xdb.Eq("author", "u-2"))
	requireStrings(t, sortedRecordIDs(byAuthor), []string{"p-1", "p-2"}, "List(author=u-2)")
}

func (h *harness) testSingleExpand(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)

	got := e.get(t, recordURI("posts", "p-1"), xdb.Expand{"author"})
	requireEqual(t, got.URI().String(), recordURI("posts", "p-1"), "Get(Expand author) URI")
	requireAttr(t, got, "title", xdb.StringVal("First"))
}

func (h *harness) testManyLinkUnlink(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	p1 := recordURI("posts", "p-1")

	empty := e.neighbors(t, p1, "tags")
	requireEqual(t, empty.Len(), 0, "Neighbors before Link")

	e.link(t, p1, "tags", recordURI("tags", "go"))
	e.link(t, p1, "tags", recordURI("tags", "db"))

	page := e.neighbors(t, p1, "tags")
	requireStrings(t, linkDsts(page), []string{"xdb:///tags/db", "xdb:///tags/go"}, "Neighbors(p-1 tags)")
	for l := range page.All() {
		requireEqual(t, l.Src().String(), p1, "Link.Src")
		requireEqual(t, l.Edge(), "tags", "Link.Edge")
		requireTrue(t, !l.Updated().IsZero(), "Link.Updated is zero")
		_, hydrated := l.Record()
		requireTrue(t, !hydrated, "Link.Record hydrated without IncludeRecords")
	}

	err := e.store.Unlink(e.ctx, p1, "tags", recordURI("tags", "go"))
	requireNoError(t, err, "Unlink(p-1 tags go)")

	after := e.neighbors(t, p1, "tags")
	requireStrings(t, linkDsts(after), []string{"xdb:///tags/db"}, "Neighbors after Unlink")

	// Unlink leaves both records in place.
	e.get(t, recordURI("tags", "go"))
	e.get(t, p1)
}

func (h *harness) testLinkUpsertsProps(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	p1 := recordURI("posts", "p-1")
	goTag := recordURI("tags", "go")

	e.link(t, p1, "tags", goTag, xdb.Props{xdb.Attr("by", "ravi"), xdb.Attr("weight", 1)})
	e.link(t, p1, "tags", goTag, xdb.Props{xdb.Attr("by", "ada"), xdb.Attr("weight", 2)})

	page := e.neighbors(t, p1, "tags")
	requireEqual(t, page.Len(), 1, "Neighbors count after repeated Link")
	requireEqual(t, page.Total(), 1, "Neighbors total after repeated Link")

	for l := range page.All() {
		by, ok := l.Prop("by")
		requireTrue(t, ok, "Link prop by is missing")
		requireValue(t, by, xdb.StringVal("ada"), "Link prop by")

		weight, ok := l.Prop("weight")
		requireTrue(t, ok, "Link prop weight is missing")
		requireValue(t, weight, xdb.IntVal(2), "Link prop weight")
	}

	// A link with no props is valid.
	e.link(t, p1, "tags", recordURI("tags", "db"))
	requireEqual(t, e.neighbors(t, p1, "tags").Len(), 2, "Neighbors count")
}

func (h *harness) testLinkRejectsBadEdge(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	p1 := recordURI("posts", "p-1")

	cases := []struct {
		name string
		edge string
		dst  string
	}{
		{"undeclared_edge", "likes", recordURI("tags", "go")},
		{"wrong_target_schema", "tags", recordURI("users", "u-1")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := e.store.Link(e.ctx, p1, tc.edge, tc.dst)
			requireErrorIs(t, err, xdb.ErrSchemaViolation, "Link(%s)", tc.name)
		})
	}

	requireEqual(t, e.neighbors(t, p1, "tags").Len(), 0, "Neighbors after rejected Links")
}

func (h *harness) testNeighborsPage(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	p1 := recordURI("posts", "p-1")
	for _, tag := range []string{"go", "db", "sql"} {
		e.link(t, p1, "tags", recordURI("tags", tag))
	}

	first := e.neighbors(t, p1, "tags", xdb.Limit(2))
	requireEqual(t, first.Len(), 2, "Neighbors(Limit 2) count")
	requireEqual(t, first.Total(), 3, "Neighbors(Limit 2) total")
	requireEqual(t, first.NextOffset(), 2, "Neighbors(Limit 2) next offset")

	last := e.neighbors(t, p1, "tags", xdb.Limit(2), xdb.Offset(2))
	requireEqual(t, last.Len(), 1, "Neighbors(Offset 2) count")
	requireEqual(t, last.NextOffset(), 0, "Neighbors last page next offset")

	seen := append(linkDsts(first), linkDsts(last)...)
	requireEqual(t, len(seen), 3, "links across pages")
	requireTrue(t, seen[0] != seen[2] && seen[1] != seen[2], "pages repeat a link: %q", seen)
}

func (h *harness) testNeighborsFilter(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	p1 := recordURI("posts", "p-1")
	e.link(t, p1, "tags", recordURI("tags", "go"), xdb.Props{xdb.Attr("by", "ravi")})
	e.link(t, p1, "tags", recordURI("tags", "db"), xdb.Props{xdb.Attr("by", "ada")})
	e.link(t, p1, "tags", recordURI("tags", "sql"), xdb.Props{xdb.Attr("by", "ravi")})

	// Without IncludeRecords, filters apply to edge properties.
	byRavi := e.neighbors(t, p1, "tags", xdb.Eq("by", "ravi"))
	requireStrings(t, linkDsts(byRavi), []string{"xdb:///tags/go", "xdb:///tags/sql"}, "Neighbors(by=ravi)")

	// With IncludeRecords, filters and order apply to the linked records.
	labeled := e.neighbors(t, p1, "tags",
		xdb.IncludeRecords,
		xdb.StartsWith("label", "Go"),
	)
	requireStrings(t, linkDsts(labeled), []string{"xdb:///tags/go"}, "Neighbors(label starts_with Go)")

	ordered := e.neighbors(t, p1, "tags", xdb.IncludeRecords, xdb.OrderBy{"-label"})
	var order []string
	for l := range ordered.All() {
		order = append(order, l.Dst().ID())
	}
	requireStrings(t, order, []string{"sql", "go", "db"}, "Neighbors(order -label)")
}

func (h *harness) testBacklinks(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	goTag := recordURI("tags", "go")
	e.link(t, recordURI("posts", "p-1"), "tags", goTag)
	e.link(t, recordURI("posts", "p-2"), "tags", goTag)
	e.link(t, recordURI("posts", "p-2"), "tags", recordURI("tags", "db"))

	page := e.backlinks(t, goTag, "posts.tags")
	requireStrings(t, linkSrcs(page), []string{"xdb:///posts/p-1", "xdb:///posts/p-2"}, "Backlinks(go)")
	for l := range page.All() {
		requireEqual(t, l.Dst().String(), goTag, "Backlink Dst")
		requireEqual(t, l.Edge(), "tags", "Backlink Edge")
	}

	db := e.backlinks(t, recordURI("tags", "db"), "posts.tags")
	requireStrings(t, linkSrcs(db), []string{"xdb:///posts/p-2"}, "Backlinks(db)")

	none := e.backlinks(t, recordURI("tags", "sql"), "posts.tags")
	requireEqual(t, none.Len(), 0, "Backlinks(sql) count")

	limited := e.backlinks(t, goTag, "posts.tags", xdb.Limit(1))
	requireEqual(t, limited.Len(), 1, "Backlinks(Limit 1) count")
	requireEqual(t, limited.Total(), 2, "Backlinks(Limit 1) total")
}

func (h *harness) testIncludeRecords(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	p1 := recordURI("posts", "p-1")
	goTag := recordURI("tags", "go")
	e.link(t, p1, "tags", goTag, xdb.Props{xdb.Attr("by", "ravi")})
	e.link(t, p1, "tags", recordURI("tags", "db"))
	e.link(t, recordURI("posts", "p-2"), "tags", goTag)

	labels := map[string]string{
		"go": "Go",
		"db": "Databases",
	}
	out := e.neighbors(t, p1, "tags", xdb.IncludeRecords)
	requireEqual(t, out.Len(), 2, "Neighbors(IncludeRecords) count")
	for l := range out.All() {
		rec, ok := l.Record()
		requireTrue(t, ok, "Neighbors(IncludeRecords) link to %s has no record", l.Dst())
		requireEqual(t, rec.URI(), l.Dst(), "hydrated record URI")
		requireTrue(t, rec.Version() > 0, "hydrated record has no version")
		requireAttr(t, rec, "label", xdb.StringVal(labels[l.Dst().ID()]))
	}

	titles := map[string]string{
		"p-1": "First",
		"p-2": "Second",
	}
	in := e.backlinks(t, goTag, "posts.tags", xdb.IncludeRecords)
	requireEqual(t, in.Len(), 2, "Backlinks(IncludeRecords) count")
	for l := range in.All() {
		rec, ok := l.Record()
		requireTrue(t, ok, "Backlinks(IncludeRecords) link from %s has no record", l.Src())
		requireEqual(t, rec.URI(), l.Src(), "hydrated record URI")
		requireAttr(t, rec, "title", xdb.StringVal(titles[l.Src().ID()]))
	}
}

func (h *harness) testPolymorphic(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	p1 := recordURI("posts", "p-1")
	targets := []string{
		recordURI("users", "u-1"),
		recordURI("tags", "go"),
		recordURI("posts", "p-2"),
	}
	for _, dst := range targets {
		e.link(t, p1, "mentions", dst, xdb.Props{xdb.Attr("at", 1)})
	}

	page := e.neighbors(t, p1, "mentions")
	requireStrings(t, linkDsts(page), []string{
		"xdb:///posts/p-2",
		"xdb:///tags/go",
		"xdb:///users/u-1",
	}, "Neighbors(mentions)")

	hydrated := e.neighbors(t, p1, "mentions", xdb.IncludeRecords)
	for l := range hydrated.All() {
		rec, ok := l.Record()
		requireTrue(t, ok, "mention of %s has no record", l.Dst())
		requireEqual(t, rec.URI(), l.Dst(), "hydrated mention URI")
	}

	back := e.backlinks(t, recordURI("users", "u-1"), "posts.mentions")
	requireStrings(t, linkSrcs(back), []string{"xdb:///posts/p-1"}, "Backlinks(u-1 posts.mentions)")

	// Typed edges stay separate from polymorphic ones.
	requireEqual(t, e.neighbors(t, p1, "tags").Len(), 0, "Neighbors(tags) after mentions")
}

func (h *harness) testPolymorphicCrossNamespace(t *testing.T) {
	e := h.open(t)
	e.requireMultiNamespace(t)
	e.seedGraph(t)
	e.define(t, xdb.Schema("billing/invoices", xdb.Field("amount", xdb.Int, xdb.Required)))
	e.put(t, "xdb://billing/invoices/i-1", xdb.Attr("amount", 100))

	p1 := recordURI("posts", "p-1")
	e.link(t, p1, "mentions", "xdb://billing/invoices/i-1")
	e.link(t, p1, "mentions", recordURI("users", "u-1"))

	page := e.neighbors(t, p1, "mentions")
	requireStrings(t, linkDsts(page), []string{
		"xdb:///users/u-1",
		"xdb://billing/invoices/i-1",
	}, "Neighbors(mentions) across namespaces")

	// A Many edge with a typed target stays in its namespace.
	err := e.store.Link(e.ctx, p1, "tags", "xdb://billing/invoices/i-1")
	requireErrorIs(t, err, xdb.ErrSchemaViolation, "Link(typed edge to another namespace)")
}

func (h *harness) testWalk(t *testing.T) {
	e := h.open(t)
	e.define(t, tasksSchema())

	chain := func(ids ...string) [][2]string {
		var edges [][2]string
		for i := 0; i+1 < len(ids); i++ {
			edges = append(edges, [2]string{ids[i], ids[i+1]})
		}
		return edges
	}

	var long []string
	for i := range 21 {
		long = append(long, fmt.Sprintf("l%02d", i))
	}
	var longWant []string
	for i := 1; i <= 16; i++ {
		longWant = append(longWant, fmt.Sprintf("l%02d@%d", i, i))
	}

	cases := []struct {
		name  string
		edges [][2]string
		start string
		opts  []xdb.WalkOption
		want  []string
	}{
		{
			name:  "no_edges",
			edges: nil,
			start: "n1",
			want:  []string{},
		},
		{
			name:  "chain",
			edges: chain("c1", "c2", "c3", "c4"),
			start: "c1",
			want:  []string{"c2@1", "c3@2", "c4@3"},
		},
		{
			name:  "chain_max_depth",
			edges: chain("m1", "m2", "m3", "m4"),
			start: "m1",
			opts:  []xdb.WalkOption{xdb.MaxDepth(2)},
			want:  []string{"m2@1", "m3@2"},
		},
		{
			name:  "chain_mid_start",
			edges: chain("s1", "s2", "s3", "s4"),
			start: "s3",
			want:  []string{"s4@1"},
		},
		{
			name: "diamond",
			edges: [][2]string{
				{"d1", "d2"},
				{"d1", "d3"},
				{"d2", "d4"},
				{"d3", "d4"},
				{"d4", "d5"},
			},
			start: "d1",
			want:  []string{"d2@1", "d3@1", "d4@2", "d5@3"},
		},
		{
			name:  "two_cycle",
			edges: [][2]string{{"y1", "y2"}, {"y2", "y1"}},
			start: "y1",
			want:  []string{"y2@1"},
		},
		{
			name: "cycle_with_shortcut",
			edges: [][2]string{
				{"z1", "z2"},
				{"z2", "z3"},
				{"z3", "z1"},
				{"z1", "z3"},
				{"z3", "z4"},
			},
			start: "z1",
			want:  []string{"z2@1", "z3@1", "z4@2"},
		},
		{
			name:  "self_loop",
			edges: [][2]string{{"o1", "o1"}, {"o1", "o2"}},
			start: "o1",
			want:  []string{"o2@1"},
		},
		{
			name:  "default_depth_cap",
			edges: chain(long...),
			start: "l00",
			want:  longWant,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e.put(t, recordURI("tasks", tc.start), xdb.Attr("title", tc.start))
			for _, edge := range tc.edges {
				for _, id := range edge {
					e.put(t, recordURI("tasks", id), xdb.Attr("title", id))
				}
			}
			for _, edge := range tc.edges {
				e.link(t, recordURI("tasks", edge[0]), "blocks", recordURI("tasks", edge[1]))
			}

			got := e.walk(t, recordURI("tasks", tc.start), "blocks", tc.opts...)
			requireStrings(t, got, tc.want, "Walk(%s)", tc.start)
		})
	}
}

func (h *harness) testDeleteSourceRemovesLinks(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	p1 := recordURI("posts", "p-1")
	p2 := recordURI("posts", "p-2")
	goTag := recordURI("tags", "go")

	e.link(t, p1, "tags", goTag)
	e.link(t, p2, "tags", goTag)
	e.link(t, p1, "mentions", recordURI("users", "u-2"))

	err := e.store.Delete(e.ctx, p1)
	requireNoError(t, err, "Delete(p-1)")

	tagged := e.backlinks(t, goTag, "posts.tags")
	requireStrings(t, linkSrcs(tagged), []string{p2}, "Backlinks(go) after deleting p-1")

	mentioned := e.backlinks(t, recordURI("users", "u-2"), "posts.mentions")
	requireEqual(t, mentioned.Len(), 0, "Backlinks(u-2 mentions) after deleting p-1")

	// A new record with the same ID starts with no links.
	e.put(t, p1, xdb.Attr("title", "Reborn"), xdb.Attr("author", "u-1"))
	requireEqual(t, e.neighbors(t, p1, "tags").Len(), 0, "Neighbors(new p-1)")
}

func (h *harness) testDeleteTargetRemovesLinks(t *testing.T) {
	e := h.open(t)
	e.seedGraph(t)
	p1 := recordURI("posts", "p-1")
	dbTag := recordURI("tags", "db")

	e.link(t, p1, "tags", dbTag)
	e.link(t, p1, "tags", recordURI("tags", "go"))
	e.link(t, p1, "mentions", dbTag)
	e.link(t, p1, "mentions", recordURI("users", "u-2"))

	err := e.store.Delete(e.ctx, dbTag)
	requireNoError(t, err, "Delete(tags/db)")

	tags := e.neighbors(t, p1, "tags")
	requireStrings(t, linkDsts(tags), []string{"xdb:///tags/go"}, "Neighbors(tags) after deleting db")

	mentions := e.neighbors(t, p1, "mentions")
	requireStrings(t, linkDsts(mentions), []string{"xdb:///users/u-2"}, "Neighbors(mentions) after deleting db")

	hydrated := e.neighbors(t, p1, "tags", xdb.IncludeRecords)
	requireEqual(t, hydrated.Len(), 1, "Neighbors(IncludeRecords) after deleting db")
}
