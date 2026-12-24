---
title: Stores
description: The storage-neutral Store handle, Session interface, schema validation, pagination, and single-namespace transactions.
package: github.com/xdb-dev/xdb
---

# Stores

`xdb.Store` wraps an `xdb.Driver` to validate URIs and schemas, apply field defaults, compile filters, run single-namespace transactions, plan [migrations](migrations.md), and stream [watch](watch.md) events. Open a store with `xdb.Open(drv)`.

```mermaid
flowchart TD
  accTitle: Store, Tx, Session, and Driver layers
  accDescr: Callers and TypedCollection talk to Session, implemented by both Store and Tx. Store validates URIs, schemas, filters, and edges, then dispatches to Driver and its optional TxDriver, WalkDriver, MigrationDriver, and WatchDriver interfaces.
  App["Caller / xdb.Collection[T]"] --> Sess["xdb.Session (*Store or *Tx)"]
  Sess --> Check["URI, SchemaDef, Filter, and Edge checks + pure Go fallbacks"]
  Check --> Drv["xdb.Driver + TxDriver / WalkDriver / MigrationDriver / WatchDriver"]
```

## Opening and Closing a Store

```go
import (
	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/postgres"
	"github.com/xdb-dev/xdb/driver/sqlite"
)

// Embedded SQLite directory store (one <ns>.db per namespace, zero CGO).
drv, _ := sqlite.Open("./data")
store, _ := xdb.Open(drv)
defer store.Close()

// Or Postgres server store (one database per namespace over pgxpool).
pgDrv, _ := postgres.Open("postgres://user@localhost:5432")
```

## Store vs Session

`*xdb.Store` and `*xdb.Tx` both implement `xdb.Session`, the 20-method interface for reading and writing [records](records.md), fields, and [edges](edges.md):

| Category | Methods on `Session` (`*Store` and `*Tx`) | Methods on `*Store` Only |
| -------- | ----------------------------------------- | ------------------------ |
| Namespaces & Schemas | | `ListNamespaces`, `Define`, `GetSchema`, `ListSchemas`, `DeleteSchema`, `Plan`, `Apply` |
| Records & Fields | `Get`, `GetMany`, `GetField`, `List`, `Scan`, `Count`, `Aggregate`, `Put`, `PutMany`, `Patch`, `Delete`, `DeleteMany`, `DeleteField` | |
| [Logs](logs.md) | `Append`, `AppendMany` | `Prune`, `Compact` |
| Edges & Graph | `Link`, `Unlink`, `Neighbors`, `Backlinks`, `Walk` | |
| Transactions & Lifecycle | | `Tx`, `Watch`, `Close` |

Accept `xdb.Session` in domain helpers and pass it to `xdb.Collection[T](s, "posts")` so the exact same functions compose inside and outside `store.Tx`.

## Concrete Operation Options

Operation options are concrete value types that callers and drivers can inspect and compare without closure allocations:

| Verb(s) | Option Interface / Resolved Struct | Concrete Option Types |
| ------- | ---------------------------------- | --------------------- |
| `Get`, `GetMany` | `GetOption` / `GetOptions` | `xdb.Expand{"author"}` |
| `Put`, `Patch`, `Delete`, `DeleteField` | `WriteOption` / `WriteOptions` | `xdb.IfVersion(3)` |
| `List`, `Scan`, `Neighbors`, `Backlinks` | `ListOption` / `ListOptions` | `xdb.Filter` (`xdb.Eq(...)`), `xdb.FilterJSON(raw)`, `xdb.OrderBy{"-_updated"}`, `xdb.Limit(20)`, `xdb.Offset(40)`, `xdb.IncludeRecords`, `xdb.After(cursor)` and `xdb.Expand{"author"}` (`List` and `Scan` only) |
| `Count` | `ListOption` / `ListOptions` | `xdb.Filter`, `xdb.FilterJSON(raw)` |
| `Aggregate` | `AggOption` / `AggOptions` | `xdb.Filter`, `xdb.FilterJSON(raw)`, `xdb.GroupBy(...)`, `xdb.Metrics(...)`, `xdb.OrderBy{"-views"}`, `xdb.Limit(50)` |
| `Link` | `LinkOption` / `LinkOptions` | `xdb.Props{xdb.Attr("role", "owner")}` |
| `Walk` | `WalkOption` / `WalkOptions` | `xdb.MaxDepth(5)` |
| `Apply` | `ApplyOption` / `ApplyOptions` | `xdb.AllowDestructive`, `xdb.DryRun` |
| `Prune` | `PruneOption` / `PruneOptions` | `xdb.BeforeTime(t)`, `xdb.BeforeSeq(n)` |
| `Compact` | `CompactOption` / `CompactOptions` | `xdb.BeforeTime(t)`, `xdb.ToParquet(dir)`, `xdb.DropHot` |
| `Watch` | `WatchOption` / `WatchOptions` | `xdb.Since(cursor)`, `xdb.Filter`, `xdb.FilterJSON(raw)`, `xdb.IncludeLogs` |

## Validation Performed by Store

Before an operation reaches the driver, `Store` enforces shared rules across every backend:

- URI shape: checks depth and `#attr` presence for each verb (`ErrInvalidURI`).
- Schema writes on `Put`: loads the record's `SchemaDef`, populates omitted or null fields that declare a `Default`, verifies all `Required` fields and `Required` `Single` edges are present, checks every attribute `Kind`, verifies `Single` edges hold valid record ID strings, and rejects undeclared attributes in `ModeStrict` (`ErrSchemaViolation`).
- Partial writes on `Patch` and `DeleteField`: type-checks present attributes, applies no defaults, and rejects unsetting (`Attr(name, nil)` or `DeleteField`) any `Required` field or `Required` `Single` edge (`ErrSchemaViolation`).
- Appends on `Append` and `AppendMany`: apply the same rules as `Put`. Every other record write to a [log](logs.md) returns `ErrSchemaViolation`.
- Edges on `Link` and `Unlink`: verifies the edge is declared with cardinality `Many` and checks that `dst` matches the declared target schema and namespace unless `target` is `"*"` (`ErrSchemaViolation`).
- Filters: parses all `FilterJSON` options, checks `Filter.Err()`, and combines multiple filters with `xdb.And` (`ErrInvalidFilter`).
- Aggregates: checks every group, metric, and order alias against the schema (`ErrInvalidArgument`).
- Capability fallbacks: when a driver omits `WalkDriver`, `Store.Walk` runs a cycle-safe BFS over `Driver.Neighbors`. When a driver omits `MigrationDriver`, `Store.Plan` uses `xdb.DiffSchemas` and `Store.Apply` updates schema metadata via `DefineSchema` and `DeleteSchema`.

## Pagination and Ordering

`List`, `Neighbors`, and `Backlinks` return an immutable `xdb.Page[T]`:

```go
cursor := ""
for {
	page, _ := store.List(ctx, "posts",
		xdb.Eq("status", "published"),
		xdb.OrderBy{"-_updated", "title"},
		xdb.Limit(50),
		xdb.After(cursor),
	)
	for rec := range page.All() {
		fmt.Println(rec.URI(), rec.Version())
	}
	if !page.HasMore() {
		break
	}
	cursor = page.NextCursor()
}
```

- `page.Len()` returns the item count on the current page.
- `page.Total()` returns the total count of matching items across all pages.
- `page.HasMore()` reports whether another page follows.
- `page.NextCursor()` returns an opaque, URL-safe cursor for `xdb.After`, or `""` on the final page.
- `page.NextOffset()` returns the next offset for `xdb.Offset`, or `0` on the final page and on pages read with `xdb.After`.
- `xdb.OrderBy` sorts ascending by default and descending when prefixed with `"-"` (`"-views"`). `id ASC` breaks ties deterministically. Missing or null values sort first ascending, except in a strict schema on Postgres, where they sort last ascending.

### Cursors and Offsets

A cursor holds the sort values and the ID of the last record on a page. The next page starts right after that position, so writes between two pages do not shift it, and the database does not read the skipped records. An offset counts records, so it shifts when an earlier record is added or removed.

- Pass the same `OrderBy` and filters with the cursor. A malformed cursor, a cursor of another `OrderBy`, and `After` together with `Offset` return `xdb.ErrInvalidArgument`.
- For a fast deep page, order by `id`, or by a field that is `Indexed` and `Required`. When a nullable column sorts its nulls last, the database cannot seek its index.
- `List` counts all matching records for `Total` on every page. `Scan` does not.
- `Neighbors` and `Backlinks` page by offset only.

### Scanning Every Record

`Scan` streams all matching records and fetches them in pages of 256 as the loop advances:

```go
for rec, err := range store.Scan(ctx, "posts", xdb.Eq("status", "published")) {
	if err != nil {
		return err
	}
	fmt.Println(rec.URI())
}
```

`xdb.Limit` caps the total number of records. The iterator yields an error when a page fails or `ctx` ends, so a loop without an error saw every record. A scan is not a snapshot: it can see writes that commit while it runs.

A scan of a KV schema in the default order reads one window of records at a time. With `xdb.OrderBy`, each page reads the whole KV table, because KV attributes sort in memory.

## Single-Namespace Transactions

`store.Tx(ctx, ns, fn)` runs `fn` inside one atomic transaction on [namespace](namespaces.md) `ns` (`""` for the default namespace):

```go
_ = store.Tx(ctx, "", func(tx *xdb.Tx) error {
	posts := xdb.Collection[Post](tx, "posts")
	_, _ = posts.Put(ctx, "p-1", Post{Title: "Hello", Author: "u-1"})
	return tx.Link(ctx, "posts/p-1", "tags", "tags/go")
})
```

Returning a non-nil error from `fn` rolls back every write in the transaction. Because each namespace is backed by an independent database on SQLite and Postgres, touching any URI outside `ns` inside `fn` fails immediately with `xdb.ErrCrossNamespaceTx`. Nested `Tx` calls return `xdb.ErrUnsupported`.

## Direct CLI and Batch Transactions

The `xdb` CLI opens the store directly in-process with `--store <path|dsn>` (or `XDB_STORE`, defaulting to `~/.xdb/data`) with no background daemon. To run multiple writes atomically from the shell or an agent pipeline, pipe NDJSON operations (`put`, `patch`, `append`, `delete`, `link`, `unlink`) into `xdb batch`:

```bash
xdb batch - <<'EOF'
{"op":"put","uri":"posts/p-1","data":{"title":"Hello","author":"u-1"}}
{"op":"link","src":"posts/p-1","edge":"tags","dst":"tags/go","props":{"weight":1}}
EOF
```

## Related Concepts

- [Drivers](drivers.md): How `sqlite`, `postgres`, and `sqlstore` implement persistence

- [Records](records.md): `Record` and `TypedCollection[T]`

- [Analytics](analytics.md): `Count`, `Aggregate`, and rollups

- [Filters](filters.md): `Filter`, `FilterJSON`, and three-valued NULL matching

- [Namespaces](namespaces.md): Why transactions scope to one namespace
