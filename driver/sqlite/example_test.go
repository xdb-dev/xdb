package sqlite_test

import (
	"context"
	"time"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlite"
)

type Post struct {
	Title  string `xdb:"title"`
	Status string `xdb:"status"`
	Author string `xdb:"author"`
}

// Example_dxWalkthrough exercises the complete storage-neutral Go API wired
// with the independent driver/sqlite module.
func Example_dxWalkthrough() {
	ctx := context.Background()

	// 1. Only Open() names the backend. Directory mode = 1 DB per namespace.
	drv, err := sqlite.Open("./data",
		sqlite.BusyTimeout(5*time.Second),
		sqlite.EventTTL(24*time.Hour),
	)
	if err != nil {
		return
	}
	store, err := xdb.Open(drv)
	if err != nil {
		return
	}
	defer func() { _ = store.Close() }()

	// 2. Declarative schemas: fields, single/many/polymorphic edges, and mode.
	usersSchema := xdb.Schema("users",
		xdb.Field("email", xdb.String, xdb.Required, xdb.Unique),
		xdb.Field("name", xdb.String, xdb.Required),
	)

	postsSchema := xdb.Schema("posts",
		xdb.ModeStrict,
		xdb.Description("Published and draft articles"),
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("status", xdb.String, xdb.Indexed, xdb.Default(xdb.StringVal("draft"))),
		xdb.Field("summary", xdb.String, xdb.RenamedFrom("excerpt")),
		xdb.Edge("author", "users", xdb.Single, xdb.Required),
		xdb.Edge("tags", "tags"),
		xdb.Edge("mentions", "*"),
	)

	prefsSchema := xdb.Schema("prefs",
		xdb.ModeKV,
		xdb.Description("Per-user UI preferences"),
	)

	// 3. Single-namespace declarative plan & apply ("" = default namespace).
	plan, _ := store.Plan(ctx, "", usersSchema, postsSchema, prefsSchema)
	if !plan.HasDestructive() {
		_ = store.Apply(ctx, plan, xdb.DryRun)
		_ = store.Apply(ctx, plan)
	} else {
		_ = store.Apply(ctx, plan, xdb.AllowDestructive)
	}

	// 4. Typed collection + JSON query filters (Filter implements ListOption).
	posts := xdb.Collection[Post](store, "xdb:///posts")
	rec, _ := posts.Put(ctx, "p-1", Post{
		Title:  "First principles",
		Status: "draft",
		Author: "u-1",
	})

	page, _ := posts.List(ctx,
		xdb.In("status", "published", "review"),
		xdb.Or(
			xdb.Eq("author", "u-1"),
			xdb.Contains("title", "SQL"),
		),
		xdb.OrderBy{"-_updated"},
		xdb.Limit(20),
	)
	for item := range page.All() {
		_ = item.Value().Title
		_ = item.Record().Version()
	}

	_, _ = store.List(ctx, "xdb:///posts",
		xdb.FilterJSON(`{"status":"published","author":"u-1"}`),
	)
	_, _ = store.Get(ctx, "xdb:///posts/p-1", xdb.Expand{"author"})

	// 5. Immutable Record passed directly to Patch (KV schema).
	prefsPatch, _ := xdb.NewRecord("xdb:///prefs/u-1",
		xdb.Attr("theme", "dark"),
		xdb.Attr("editor.tab_size", 2),
	)
	_, _ = store.Patch(ctx, prefsPatch)
	_, _ = store.GetField(ctx, "xdb:///prefs/u-1#theme")

	// 6. Edges: link with immutable props, hydrated neighbors/backlinks, walk.
	_ = store.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/go",
		xdb.Props{xdb.Attr("by", "ravi")},
	)
	_, _ = store.Neighbors(ctx, "xdb:///posts/p-1", "tags", xdb.IncludeRecords)
	_, _ = store.Backlinks(ctx, "xdb:///tags/go", "posts.tags", xdb.IncludeRecords)
	_, _ = store.Walk(ctx, "xdb:///tasks/t-1", "blocks", xdb.MaxDepth(4))

	// 7. Optimistic concurrency + explicit single-namespace atomic Tx.
	published, _ := xdb.NewRecord("xdb:///posts/p-1", xdb.Attr("status", "published"))
	_, _ = store.Patch(ctx, published, xdb.IfVersion(rec.Version()))

	_ = store.Tx(ctx, "", func(tx *xdb.Tx) error {
		txPosts := xdb.Collection[Post](tx, "xdb:///posts")
		if _, err := txPosts.Put(ctx, "p-2", Post{Title: "Hi", Author: "u-1"}); err != nil {
			return err
		}
		return tx.Link(ctx, "xdb:///posts/p-2", "tags", "xdb:///tags/go")
	})

	// 8. Direct watch (no daemon, no cron, stateless per-namespace cursor).
	for ev, err := range store.Watch(ctx, "xdb:///posts", xdb.Since("142")) {
		if err != nil {
			break
		}
		_ = ev.Cursor()
	}
}
