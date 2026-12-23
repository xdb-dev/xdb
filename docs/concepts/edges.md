---
title: Edges
description: First-class directed relationships, properties, backlinks, inline expansion, and cycle-safe graph traversal.
package: github.com/xdb-dev/xdb
---

# Edges

Edges connect [records](records.md) with directed relationships. Declare edges on the source [schema](schemas.md) with `xdb.Edge`, then query outbound neighbors (`Neighbors`), inbound backlinks (`Backlinks`), inline hydrated targets (`Expand`), or multi-hop paths (`Walk`).

## Cardinality and Targets

Every edge has a cardinality (`xdb.Many` by default, or `xdb.Single`) and a target (`"<schema>"` in the same namespace, or `"*"` for polymorphic targets).

| Declaration | Cardinality | Target | SQL Storage | Written With |
| ----------- | ----------- | ------ | ----------- | ------------ |
| `xdb.Edge("author", "users", xdb.Single)` | `Single` (N:1 / 1:1) | Same-namespace schema | `<edge>_id` column + index + `FOREIGN KEY` on source table | `Put` / `Patch` attribute (`xdb.Attr("author", "u-1")`) |
| `xdb.Edge("tags", "tags")` | `Many` (M:N) | Same-namespace schema | Row in `<schema>_edges` (`dst` stores target `id`) | `Store.Link` / `Store.Unlink` |
| `xdb.Edge("refs", "*")` | `Many` (M:N) | Any schema, any namespace | Row in `<schema>_edges` (`dst` stores `schema/id` or `xdb://ns/schema/id`) | `Store.Link` / `Store.Unlink` |

```mermaid
flowchart LR
  accTitle: Single, typed many, and polymorphic edge layouts
  accDescr: A Single edge lives on the posts row as author_id referencing users.id. Many edges live in posts_edges, pointing either to tags by ID or across namespaces by full URI.
  Post["posts row (id: p-1, author_id: u-1)"] -->|Single FK| User["users row (id: u-1)"]
  Post --> EdgeTbl["posts_edges (src: p-1, rel, dst, props)"]
  EdgeTbl -->|"rel = tags"| Tag["tags row (id: go)"]
  EdgeTbl -->|"rel = refs (*)"| Cross["xdb://archive/docs/d-9"]
```

Rules enforced by [Store](stores.md) and `SchemaDef.Validate()`:

- A `Single` edge cannot target `"*"` and cannot carry edge properties. Only a `Single` edge can be marked `xdb.Required`.
- `Store.Link` and `Store.Unlink` operate on `Many` edges. Calling `Link` on a `Single` edge returns `xdb.ErrSchemaViolation`; update `Single` edges as string record IDs with `Put` or `Patch`.
- Deleting a record automatically removes its outgoing `Many` edges and any same-namespace `Many` edges pointing to it. Cross-namespace polymorphic (`"*"`) links are weak references across separate [namespace](namespaces.md) databases and do not cascade across databases.

## Single Edges and Inline Expansion

Write a `Single` edge by passing the target record ID string as an attribute:

```go
post, _ := xdb.NewRecord("posts/p-1",
	xdb.Attr("title", "Relational Graphs"),
	xdb.Attr("author", "u-1"),
)
_, _ = store.Put(ctx, post)
```

On read, `rec.Get("author")` returns `"u-1"` as an `xdb.String`. Pass `xdb.Expand` to `Get` to hydrate the target record inline as an `xdb.JSON` object (`{"id": "u-1", ...}`):

```go
hydrated, _ := store.Get(ctx, "posts/p-1", xdb.Expand{"author"})
authorJSON, ok := hydrated.Get("author") // Kind == xdb.JSON when u-1 exists
```

## Linking and Edge Properties

Create or update `Many` edges with `Link`, attach optional typed properties with `xdb.Props`, and remove edges with `Unlink`:

```go
// Link posts/p-1 -> tags/go with edge properties.
_ = store.Link(ctx, "posts/p-1", "tags", "tags/go", xdb.Props{
	xdb.Attr("weight", 10),
	xdb.Attr("pinned", true),
})

// Re-linking the same (src, edge, dst) triple replaces its properties.
_ = store.Link(ctx, "posts/p-1", "tags", "tags/go", xdb.Props{
	xdb.Attr("weight", 20),
})

// Remove the link (returns ErrNotFound if absent).
_ = store.Unlink(ctx, "posts/p-1", "tags", "tags/go")
```

## Neighbors and Backlinks

`Neighbors` lists outbound `xdb.Link` items from a source record along an edge (both `Many` and `Single`). `Backlinks` lists inbound `xdb.Link` items pointing to a destination record along `schema.edge` (or `ns/schema.edge` across namespaces, using `/schema.edge` for the default namespace).

```go
// Outbound links from posts/p-1 along "tags", hydrated with target tag records.
out, _ := store.Neighbors(ctx, "posts/p-1", "tags",
	xdb.IncludeRecords,
	xdb.Eq("label", "Go"),
	xdb.OrderBy{"label"},
)
for link := range out.All() {
	weight, _ := link.Prop("weight")
	if target, ok := link.Record(); ok {
		fmt.Println(link.Dst(), target.Version(), weight)
	}
}

// Inbound links to tags/go from posts.tags.
in, _ := store.Backlinks(ctx, "tags/go", "posts.tags", xdb.IncludeRecords)
```

When `xdb.IncludeRecords` is supplied, [filters](filters.md) and `xdb.OrderBy` apply to the hydrated linked record (`Dst` for `Neighbors`, `Src` for `Backlinks`). Without `IncludeRecords`, filters and `OrderBy` apply to the edge properties.

## Multi-Hop Graph Walk

`Walk` runs a cycle-safe breadth-first traversal from `src` along `edge`, capped by `xdb.MaxDepth` (default `16` when omitted or `<= 0`). SQL backends push traversal down to a single `WITH RECURSIVE` query; non-SQL drivers use the built-in BFS fallback in `Store`.

```go
nodes, _ := store.Walk(ctx, "tasks/t-1", "blocks", xdb.MaxDepth(5))
for _, n := range nodes {
	fmt.Println(n.Depth(), n.URI())
}
```

`Walk` never includes `src` in the result, visits cycles without looping, and returns each reached `xdb.WalkNode` once at its shortest hop count, ordered by `Depth()` ascending and then `URI()`.

## CLI Commands

```bash
xdb link posts/p-1 tags tags/go --json '{"weight":10}'
xdb links posts/p-1 tags --include-records
xdb links tags/go posts.tags --in --include-records
xdb walk tasks/t-1 blocks --depth 5
xdb unlink posts/p-1 tags tags/go
```

## Related Concepts

- [Schemas](schemas.md): Declaring `Edge`, `Single`, `Many`, and `Required`

- [Records](records.md): Writing `Single` edges and reading with `Expand`

- [Namespaces](namespaces.md): Cross-namespace polymorphic `"*"` links

- [Watch](watch.md): `link` and `unlink` change events
