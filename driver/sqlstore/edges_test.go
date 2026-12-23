package sqlstore

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/xdb-dev/xdb"
)

func graphSchemas(t *testing.T, db *fakeDB) {
	t.Helper()

	db.define(t, xdb.Schema("posts",
		xdb.Field("title", xdb.String),
		xdb.Edge("author", "users", xdb.Single),
		xdb.Edge("tags", "tags"),
		xdb.Edge("mentions", "*"),
	))
	db.define(t, xdb.Schema("tags", xdb.Field("label", xdb.String)))
	db.define(t, usersSchema())
}

func linkIDs(page xdb.Page[xdb.Link]) string {
	var parts []string
	for l := range page.All() {
		parts = append(parts, l.Src().String()+">"+l.Dst().String())
	}
	return strings.Join(parts, " ")
}

func TestLinkMany(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		style string
		sql   string
		ts    any
	}{
		{
			style: "?",
			sql: "INSERT INTO posts_edges (src, rel, dst, props, _updated) VALUES (?, ?, ?, ?, ?) " +
				"ON CONFLICT (src, rel, dst) DO UPDATE SET props = excluded.props, _updated = excluded._updated",
			ts: tsText,
		},
		{
			style: "$",
			sql: "INSERT INTO posts_edges (src, rel, dst, props, _updated) VALUES ($1, $2, $3, $4, $5) " +
				"ON CONFLICT (src, rel, dst) DO UPDATE SET props = excluded.props, _updated = excluded._updated",
			ts: fixedNow,
		},
	}

	for _, tc := range tests {
		t.Run(tc.style, func(t *testing.T) {
			env := newTestEnv(t, tc.style)
			graphSchemas(t, env.db)

			props := []xdb.AttrValue{mustAttr(t, "by", xdb.StringVal("ravi"))}
			err := env.store.Link(ctx, mustURI(t, "posts/p-1"), "tags", mustURI(t, "tags/go"), props)
			if err != nil {
				t.Fatalf("Link: %v", err)
			}

			call := env.db.find(t, "INSERT INTO posts_edges")
			if call.query != tc.sql {
				t.Errorf("query = %s", call.query)
			}
			want := []any{"p-1", "tags", "go", `{"by":"ravi"}`, tc.ts}
			if !reflect.DeepEqual(call.args, want) {
				t.Errorf("args = %#v, want %#v", call.args, want)
			}

			event := env.db.find(t, "INSERT INTO _xdb_events").args
			wantEvent := `{"edge":"tags","dst":"xdb:///tags/go","props":{"by":"ravi"}}`
			if event[0] != "link" || event[1] != "posts/p-1" || event[3] != wantEvent {
				t.Errorf("event = %#v", event)
			}
			if env.dialect.afterWriteCount() != 1 {
				t.Errorf("AfterWriteTx = %d", env.dialect.afterWriteCount())
			}
		})
	}
}

func TestLinkTargets(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name    string
		edge    string
		dst     string
		wantDst string
		wantErr error
	}{
		{name: "polymorphic same namespace", edge: "mentions", dst: "users/u-1", wantDst: "users/u-1"},
		{name: "polymorphic other namespace", edge: "mentions", dst: "xdb://billing/invoices/i-1", wantDst: "xdb://billing/invoices/i-1"},
		{name: "wrong target schema", edge: "tags", dst: "users/u-1", wantErr: xdb.ErrInvalidArgument},
		{name: "typed target in another namespace", edge: "tags", dst: "xdb://billing/tags/go", wantErr: xdb.ErrInvalidArgument},
		{name: "unknown edge", edge: "nope", dst: "tags/go", wantErr: xdb.ErrInvalidArgument},
		{name: "attribute uri", edge: "tags", dst: "tags/go#label", wantErr: xdb.ErrInvalidArgument},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, "?")
			graphSchemas(t, env.db)

			err := env.store.Link(ctx, mustURI(t, "posts/p-1"), tc.edge, mustURI(t, tc.dst), nil)
			if tc.wantErr != nil {
				assertErrorIs(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("Link: %v", err)
			}

			args := env.db.find(t, "INSERT INTO posts_edges").args
			if args[2] != tc.wantDst || args[3] != nil {
				t.Errorf("dst, props = %#v, %#v", args[2], args[3])
			}
		})
	}
}

func TestLinkSingle(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	graphSchemas(t, env.db)
	env.db.on("UPDATE posts SET author_id", fakeResult{cols: []string{"_version"}, rows: [][]any{{int64(4)}}})

	if err := env.store.Link(ctx, mustURI(t, "posts/p-1"), "author", mustURI(t, "users/u-1"), nil); err != nil {
		t.Fatalf("Link: %v", err)
	}

	call := env.db.find(t, "UPDATE posts")
	if call.query != "UPDATE posts SET author_id = ?, _version = _version + 1, _updated = ? WHERE id = ? RETURNING _version" {
		t.Errorf("query = %s", call.query)
	}
	if !reflect.DeepEqual(call.args, []any{"u-1", tsText, "p-1"}) {
		t.Errorf("args = %#v", call.args)
	}
	if event := env.db.find(t, "INSERT INTO _xdb_events").args; event[2] != int64(4) {
		t.Errorf("event version = %#v", event[2])
	}

	props := []xdb.AttrValue{mustAttr(t, "by", xdb.StringVal("x"))}
	err := env.store.Link(ctx, mustURI(t, "posts/p-1"), "author", mustURI(t, "users/u-1"), props)
	assertErrorIs(t, err, xdb.ErrInvalidArgument)

	missing := newTestEnv(t, "?")
	graphSchemas(t, missing.db)
	missing.db.on("UPDATE posts", fakeResult{cols: []string{"_version"}})
	err = missing.store.Link(ctx, mustURI(t, "posts/p-1"), "author", mustURI(t, "users/u-1"), nil)
	assertErrorIs(t, err, xdb.ErrNotFound)
}

func TestUnlink(t *testing.T) {
	ctx := context.Background()

	t.Run("many", func(t *testing.T) {
		env := newTestEnv(t, "?")
		graphSchemas(t, env.db)

		if err := env.store.Unlink(ctx, mustURI(t, "posts/p-1"), "tags", mustURI(t, "tags/go")); err != nil {
			t.Fatalf("Unlink: %v", err)
		}
		call := env.db.find(t, "DELETE FROM posts_edges")
		if call.query != "DELETE FROM posts_edges WHERE src = ? AND rel = ? AND dst = ?" {
			t.Errorf("query = %s", call.query)
		}
		if event := env.db.find(t, "INSERT INTO _xdb_events").args; event[0] != "unlink" {
			t.Errorf("event = %#v", event)
		}
	})

	t.Run("many missing", func(t *testing.T) {
		env := newTestEnv(t, "?")
		graphSchemas(t, env.db)
		env.db.on("DELETE FROM posts_edges", fakeResult{affected: 0})

		err := env.store.Unlink(ctx, mustURI(t, "posts/p-1"), "tags", mustURI(t, "tags/go"))
		assertErrorIs(t, err, xdb.ErrNotFound)
	})

	t.Run("single", func(t *testing.T) {
		env := newTestEnv(t, "?")
		graphSchemas(t, env.db)
		env.db.on("UPDATE posts", fakeResult{cols: []string{"_version"}, rows: [][]any{{int64(2)}}})

		if err := env.store.Unlink(ctx, mustURI(t, "posts/p-1"), "author", mustURI(t, "users/u-1")); err != nil {
			t.Fatalf("Unlink: %v", err)
		}
		call := env.db.find(t, "UPDATE posts")
		want := "UPDATE posts SET author_id = NULL, _version = _version + 1, _updated = ? WHERE id = ? AND author_id = ? RETURNING _version"
		if call.query != want {
			t.Errorf("query = %s", call.query)
		}
	})
}

func TestNeighborsPlain(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "$")
	graphSchemas(t, env.db)
	env.db.on("SELECT COUNT(*) FROM posts_edges", fakeResult{rows: [][]any{{int64(3)}}})
	env.db.on("SELECT dst, props, _updated FROM posts_edges", fakeResult{rows: [][]any{
		{"db", nil, fixedNow},
		{"go", []byte(`{"by":"ravi"}`), fixedNow},
	}})

	page, err := env.store.Neighbors(ctx, mustURI(t, "posts/p-1"), "tags", xdb.ListOptions{Limit: 2})
	if err != nil {
		t.Fatalf("Neighbors: %v", err)
	}

	call := env.db.find(t, "SELECT dst")
	if call.query != "SELECT dst, props, _updated FROM posts_edges WHERE src = $1 AND rel = $2 ORDER BY dst ASC LIMIT $3 OFFSET $4" {
		t.Errorf("query = %s", call.query)
	}
	if q := env.db.find(t, "SELECT COUNT(*)").query; q != "SELECT COUNT(*) FROM posts_edges WHERE src = $1 AND rel = $2" {
		t.Errorf("count = %s", q)
	}

	if got := linkIDs(page); got != "xdb:///posts/p-1>xdb:///tags/db xdb:///posts/p-1>xdb:///tags/go" {
		t.Errorf("links = %s", got)
	}
	if page.Total() != 3 || page.NextOffset() != 2 {
		t.Errorf("total %d next %d", page.Total(), page.NextOffset())
	}

	var second xdb.Link
	for l := range page.All() {
		second = l
	}
	if v, ok := second.Prop("by"); !ok || v.String() != "ravi" {
		t.Errorf("props = %v %v", v, ok)
	}
}

func TestNeighborsJoin(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	graphSchemas(t, env.db)
	env.db.on("SELECT COUNT(*) FROM posts_edges", fakeResult{rows: [][]any{{int64(1)}}})
	env.db.on("SELECT e.dst", fakeResult{rows: [][]any{
		{"go", nil, tsText, "go", "Go", int64(1), tsText},
	}})

	filter := xdb.Eq("label", "Go")
	page, err := env.store.Neighbors(ctx, mustURI(t, "posts/p-1"), "tags", xdb.ListOptions{
		Filter:         &filter,
		IncludeRecords: true,
	})
	if err != nil {
		t.Fatalf("Neighbors: %v", err)
	}

	call := env.db.find(t, "SELECT e.dst")
	want := "SELECT e.dst, e.props, e._updated, r.id, r.label, r._version, r._updated " +
		"FROM posts_edges e JOIN tags r ON r.id = e.dst " +
		"WHERE e.src = ? AND e.rel = ? AND r.label = ? ORDER BY r.id ASC LIMIT ? OFFSET ?"
	if call.query != want {
		t.Errorf("query = %s", call.query)
	}
	count := env.db.find(t, "SELECT COUNT(*)").query
	if count != "SELECT COUNT(*) FROM posts_edges e JOIN tags r ON r.id = e.dst WHERE e.src = ? AND e.rel = ? AND r.label = ?" {
		t.Errorf("count = %s", count)
	}

	for l := range page.All() {
		rec, ok := l.Record()
		if !ok {
			t.Fatal("link not hydrated")
		}
		if v, _ := rec.Get("label"); v.String() != "Go" {
			t.Errorf("record = %s", attrsOf(rec))
		}
	}
}

func TestNeighborsPolymorphicInMemory(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	graphSchemas(t, env.db)
	env.db.on("SELECT dst, props, _updated FROM posts_edges", fakeResult{rows: [][]any{
		{"users/u-1", `{"weight":1}`, tsText},
		{"users/u-2", `{"weight":5}`, tsText},
		{"xdb://billing/invoices/i-1", `{"weight":9}`, tsText},
	}})
	env.db.on("SELECT id, name, _version, _updated FROM users WHERE id IN (?, ?)", fakeResult{
		rows: [][]any{
			{"u-1", "Ravi", int64(1), tsText},
			{"u-2", "Ada", int64(1), tsText},
		},
	})

	filter := xdb.Gt("weight", 2)
	page, err := env.store.Neighbors(ctx, mustURI(t, "posts/p-1"), "mentions", xdb.ListOptions{
		Filter:  &filter,
		OrderBy: []string{"-weight"},
	})
	if err != nil {
		t.Fatalf("Neighbors: %v", err)
	}

	call := env.db.find(t, "SELECT dst")
	if call.query != "SELECT dst, props, _updated FROM posts_edges WHERE src = ? AND rel = ? ORDER BY dst ASC" {
		t.Errorf("query = %s", call.query)
	}
	got := linkIDs(page)
	want := "xdb:///posts/p-1>xdb://billing/invoices/i-1 xdb:///posts/p-1>xdb:///users/u-2"
	if got != want {
		t.Errorf("links = %s, want %s", got, want)
	}

	hydrated, err := env.store.Neighbors(ctx, mustURI(t, "posts/p-1"), "mentions", xdb.ListOptions{IncludeRecords: true})
	if err != nil {
		t.Fatalf("Neighbors: %v", err)
	}
	n := 0
	for l := range hydrated.All() {
		if _, ok := l.Record(); ok {
			n++
		}
	}
	if n != 2 {
		t.Errorf("hydrated = %d, want 2 (u-1 and u-2 found, invoice in another namespace)", n)
	}
}

func TestNeighborsSingle(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	graphSchemas(t, env.db)
	env.db.on("SELECT author_id, _updated FROM posts WHERE id = ?", fakeResult{rows: [][]any{{"u-1", tsText}}})

	page, err := env.store.Neighbors(ctx, mustURI(t, "posts/p-1"), "author", xdb.ListOptions{})
	if err != nil {
		t.Fatalf("Neighbors: %v", err)
	}
	if got := linkIDs(page); got != "xdb:///posts/p-1>xdb:///users/u-1" {
		t.Errorf("links = %s", got)
	}

	_, err = env.store.Neighbors(ctx, mustURI(t, "posts/p-2"), "nope", xdb.ListOptions{})
	assertErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestBacklinksJoin(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	graphSchemas(t, env.db)
	env.db.on("SELECT COUNT(*)", fakeResult{rows: [][]any{{int64(1)}}})
	env.db.on("SELECT e.src", fakeResult{rows: [][]any{
		{"p-1", nil, tsText, "p-1", "Hi", "u-1", int64(2), tsText},
	}})

	page, err := env.store.Backlinks(ctx, mustURI(t, "tags/go"), mustURI(t, "posts"), "tags", xdb.ListOptions{IncludeRecords: true})
	if err != nil {
		t.Fatalf("Backlinks: %v", err)
	}

	call := env.db.find(t, "SELECT e.src")
	want := "SELECT e.src, e.props, e._updated, r.id, r.title, r.author_id, r._version, r._updated " +
		"FROM posts_edges e JOIN posts r ON r.id = e.src " +
		"WHERE e.rel = ? AND e.dst = ? ORDER BY r.id ASC LIMIT ? OFFSET ?"
	if call.query != want {
		t.Errorf("query = %s", call.query)
	}
	if got := linkIDs(page); got != "xdb:///posts/p-1>xdb:///tags/go" {
		t.Errorf("links = %s", got)
	}
	for l := range page.All() {
		if rec, ok := l.Record(); !ok || rec.Version() != 2 {
			t.Errorf("record = %v %v", rec, ok)
		}
	}
}

func TestBacklinksPlainAndPolymorphic(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	graphSchemas(t, env.db)
	env.db.on("SELECT src, props, _updated FROM posts_edges", fakeResult{rows: [][]any{{"p-1", nil, tsText}}})

	page, err := env.store.Backlinks(ctx, mustURI(t, "xdb://billing/invoices/i-1"), mustURI(t, "posts"), "mentions", xdb.ListOptions{})
	if err != nil {
		t.Fatalf("Backlinks: %v", err)
	}

	call := env.db.find(t, "SELECT src")
	if call.query != "SELECT src, props, _updated FROM posts_edges WHERE rel = ? AND dst = ? ORDER BY src ASC LIMIT ? OFFSET ?" {
		t.Errorf("query = %s", call.query)
	}
	if !reflect.DeepEqual(call.args[:2], []any{"mentions", "xdb://billing/invoices/i-1"}) {
		t.Errorf("args = %#v", call.args)
	}
	if got := linkIDs(page); got != "xdb:///posts/p-1>xdb://billing/invoices/i-1" {
		t.Errorf("links = %s", got)
	}
}

func TestBacklinksSingle(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	graphSchemas(t, env.db)
	env.db.on("SELECT COUNT(*)", fakeResult{rows: [][]any{{int64(1)}}})
	env.db.on("SELECT id, title, author_id", fakeResult{rows: [][]any{{"p-1", "Hi", "u-1", int64(2), tsText}}})

	filter := xdb.Eq("title", "Hi")
	page, err := env.store.Backlinks(ctx, mustURI(t, "users/u-1"), mustURI(t, "posts"), "author", xdb.ListOptions{Filter: &filter})
	if err != nil {
		t.Fatalf("Backlinks: %v", err)
	}

	call := env.db.find(t, "SELECT id, title")
	want := "SELECT id, title, author_id, _version, _updated FROM posts WHERE author_id = ? AND title = ? ORDER BY id ASC LIMIT ? OFFSET ?"
	if call.query != want {
		t.Errorf("query = %s", call.query)
	}
	if got := linkIDs(page); got != "xdb:///posts/p-1>xdb:///users/u-1" {
		t.Errorf("links = %s", got)
	}
	for l := range page.All() {
		if _, ok := l.Record(); ok {
			t.Error("record must not be hydrated without IncludeRecords")
		}
	}
}

func TestWalkSQL(t *testing.T) {
	ctx := context.Background()

	for _, style := range []string{"?", "$"} {
		t.Run(style, func(t *testing.T) {
			env := newTestEnv(t, style)
			env.db.define(t, xdb.Schema("tasks", xdb.Edge("blocks", "tasks")))
			env.db.on("WITH RECURSIVE", fakeResult{rows: [][]any{
				{"t-2", int64(1)},
				{"t-3", int64(2)},
			}})

			nodes, err := env.store.Walk(ctx, mustURI(t, "tasks/t-1"), "blocks", xdb.WalkOptions{MaxDepth: 4})
			if err != nil {
				t.Fatalf("Walk: %v", err)
			}

			call := env.db.find(t, "WITH RECURSIVE")
			if call.query != env.dialect.WalkSQL("tasks_edges", 4) {
				t.Errorf("query = %s", call.query)
			}
			if !reflect.DeepEqual(call.args, []any{"t-1", "blocks"}) {
				t.Errorf("args = %#v", call.args)
			}

			var got []string
			for _, n := range nodes {
				got = append(got, n.URI().String()+"@"+string(rune('0'+n.Depth())))
			}
			if strings.Join(got, " ") != "xdb:///tasks/t-2@1 xdb:///tasks/t-3@2" {
				t.Errorf("nodes = %v", got)
			}
		})
	}
}

func TestWalkDefaultDepth(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, xdb.Schema("tasks", xdb.Edge("blocks", "tasks")))

	if _, err := env.store.Walk(ctx, mustURI(t, "tasks/t-1"), "blocks", xdb.WalkOptions{}); err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if q := env.db.find(t, "WITH RECURSIVE").query; q != env.dialect.WalkSQL("tasks_edges", DefaultMaxDepth) {
		t.Errorf("query = %s", q)
	}
}

func TestWalkSingleEdgeFallback(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, xdb.Schema("tasks", xdb.Edge("parent", "tasks", xdb.Single)))
	env.db.once("SELECT parent_id", fakeResult{rows: [][]any{{"t-2", tsText}}})
	env.db.once("SELECT parent_id", fakeResult{rows: [][]any{{"t-3", tsText}}})
	env.db.once("SELECT parent_id", fakeResult{rows: [][]any{{"t-1", tsText}}})

	nodes, err := env.store.Walk(ctx, mustURI(t, "tasks/t-1"), "parent", xdb.WalkOptions{})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}

	var got []string
	for _, n := range nodes {
		got = append(got, n.URI().ID())
	}
	if strings.Join(got, " ") != "t-2 t-3" {
		t.Errorf("nodes = %v (cycle back to t-1 must stop)", got)
	}
}
