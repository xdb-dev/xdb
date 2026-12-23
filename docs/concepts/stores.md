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

`*xdb.Store` and `*xdb.Tx` both implement `xdb.Session`, the 15-method interface for reading and writing [records](records.md), fields, and [edges](edges.md):

| Category | Methods on `Session` (`*Store` and `*Tx`) | Methods on `*Store` Only |
| -------- | ----------------------------------------- | ------------------------ |
| Namespaces & Schemas | | `ListNamespaces`, `Define`, `GetSchema`, `ListSchemas`, `DeleteSchema`, `Plan`, `Apply` |
| Records & Fields | `Get`, `GetMany`, `GetField`, `List`, `Put`, `PutMany`, `Patch`, `Delete`, `DeleteMany`, `DeleteField` | |
| Edges & Graph | `Link`, `Unlink`, `Neighbors`, `Backlinks`, `Walk` | |
| Transactions & Lifecycle | | `Tx`, `Watch`, `Close` |

Accept `xdb.Session` in domain helpers and pass it to `xdb.Collection[T](s, "posts")` so the exact same functions compose inside and outside `store.Tx`.

## Concrete Operation Options

Operation options are concrete value types that callers and drivers can inspect and compare without closure allocations:

| Verb(s) | Option Interface / Resolved Struct | Concrete Option Types |
| ------- | ---------------------------------- | --------------------- |
| `Get`, `GetMany` | `GetOption` / `GetOptions` | `xdb.Expand{"author"}` |
| `Put`, `Patch`, `Delete`, `DeleteField` | `WriteOption` / `WriteOptions` | `xdb.IfVersion(3)` |
| `List`, `Neighbors`, `Backlinks` | `ListOption` / `ListOptions` | `xdb.Filter` (`xdb.Eq(...)`), `xdb.FilterJSON(raw)`, `xdb.OrderBy{"-_updated"}`, `xdb.Limit(20)`, `xdb.Offset(40)`, `xdb.IncludeRecords`, `xdb.Expand{"author"}` (`List` only) |
| `Link` | `LinkOption` / `LinkOptions` | `xdb.Props{xdb.Attr("role", "owner")}` |
| `Walk` | `WalkOption` / `WalkOptions` | `xdb.MaxDepth(5)` |
| `Apply` | `ApplyOption` / `ApplyOptions` | `xdb.AllowDestructive`, `xdb.DryRun` |
| `Watch` | `WatchOption` / `WatchOptions` | `xdb.Since(cursor)` |

## Validation Performed by Store

Before an operation reaches the driver, `Store` enforces shared rules across every backend:

- URI shape: checks depth and `#attr` presence for each verb (`ErrInvalidURI`).
- Schema writes on `Put`: loads the record's `SchemaDef`, populates omitted or null fields that declare a `Default`, verifies all `Required` fields and `Required` `Single` edges are present, checks every attribute `Kind`, verifies `Single` edges hold valid record ID strings, and rejects undeclared attributes in `ModeStrict` (`ErrSchemaViolation`).
- Partial writes on `Patch` and `DeleteField`: type-checks present attributes, applies no defaults, and rejects unsetting (`Attr(name, nil)` or `DeleteField`) any `Required` field or `Required` `Single` edge (`ErrSchemaViolation`).
- Edges on `Link` and `Unlink`: verifies the edge is declared with cardinality `Many` and checks that `dst` matches the declared target schema and namespace unless `target` is `"*"` (`ErrSchemaViolation`).
- Filters: parses all `FilterJSON` options, checks `Filter.Err()`, and combines multiple filters with `xdb.And` (`ErrInvalidFilter`).
- Capability fallbacks: when a driver omits `WalkDriver`, `Store.Walk` runs a cycle-safe BFS over `Driver.Neighbors`. When a driver omits `MigrationDriver`, `Store.Plan` uses `xdb.DiffSchemas` and `Store.Apply` updates schema metadata via `DefineSchema` and `DeleteSchema`.

## Pagination and Ordering

`List`, `Neighbors`, and `Backlinks` return an immutable `xdb.Page[T]`:

```go
offset := 0
for {
	page, _ := store.List(ctx, "posts",
		xdb.Eq("status", "published"),
		xdb.OrderBy{"-_updated", "title"},
		xdb.Limit(50),
		xdb.Offset(offset),
	)
	for rec := range page.All() {
		fmt.Println(rec.URI(), rec.Version())
	}
	if page.NextOffset() == 0 {
		break
	}
	offset = page.NextOffset()
}
```

- `page.Len()` returns the item count on the current page.
- `page.Total()` returns the total count of matching items across all pages.
- `page.NextOffset()` returns the next offset, or `0` on the final page.
- `xdb.OrderBy` sorts ascending by default and descending when prefixed with `"-"` (`"-views"`). Missing or null values sort first ascending, and `id ASC` breaks ties deterministically.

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

The `xdb` CLI opens the store directly in-process with `--store <path|dsn>` (or `XDB_STORE`, defaulting to `~/.xdb/data`) with no background daemon. To run multiple writes atomically from the shell or an agent pipeline, pipe NDJSON operations (`put`, `patch`, `delete`, `link`, `unlink`) into `xdb batch`:

```bash
xdb batch - <<'EOF'
{"op":"put","uri":"posts/p-1","data":{"title":"Hello","author":"u-1"}}
{"op":"link","src":"posts/p-1","edge":"tags","dst":"tags/go","props":{"weight":1}}
EOF
```

## Related Concepts

- [Drivers](drivers.md): How `sqlite`, `postgres`, and `sqlstore` implement persistence

- [Records](records.md): `Record` and `TypedCollection[T]`

- [Filters](filters.md): `Filter`, `FilterJSON`, and three-valued NULL matching

- [Namespaces](namespaces.md): Why transactions scope to one namespace
