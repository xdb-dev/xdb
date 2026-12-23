---
title: Versioning
description: Stamped record versions, update timestamps, and explicit optimistic concurrency.
package: github.com/xdb-dev/xdb
---

# Versioning

Every stored [record](records.md) carries a monotonic `int64` version counter and a UTC update timestamp. Read them with `rec.Version()` and `rec.Updated()`, and pass `xdb.IfVersion` on writes to enforce compare-and-swap optimistic concurrency.

## Stamped Metadata

| Accessor | SQL Column / Filter Field | Struct Tag | Behavior |
| -------- | ------------------------- | ---------- | -------- |
| `rec.URI().ID()` | `id` | `xdb:"_id"` | Record identifier from the URI |
| `rec.Version()` | `_version` | `xdb:"_version"` | `0` before saving, `1` on first create, `+1` on each write |
| `rec.Updated()` | `_updated` | `xdb:"_updated"` | UTC timestamp stamped by the driver on every write |

Every mutation of a record increments `_version` by 1 and updates `_updated`: `Put`, `Patch`, `DeleteField`, and updating or unlinking a `Single` [edge](edges.md). Deleting a record removes its row; creating a new record at the same ID later starts fresh at version `1`.

Schema field names starting with `_` and the field name `id` are reserved (`SchemaDef.Validate`), so user attributes never collide with system metadata.

## Unconditional Writes vs Optimistic Concurrency

`Store.Put` and `Store.Patch` ignore `rec.Version()` by default and write unconditionally. To enforce compare-and-swap (CAS) optimistic concurrency, pass the concrete `xdb.IfVersion(n)` `WriteOption`:

```mermaid
sequenceDiagram
  accTitle: Optimistic concurrency with IfVersion
  accDescr: Writer A and Writer B both read version 2. Writer A writes with IfVersion(2) and advances the record to version 3. Writer B writes with stale IfVersion(2) and receives ErrConflict without modifying data.
  participant A as Writer A
  participant S as xdb.Store
  participant B as Writer B
  A->>S: Get("posts/p-1") -> Version 2
  B->>S: Get("posts/p-1") -> Version 2
  A->>S: Patch(recA, xdb.IfVersion(2))
  S-->>A: Record (Version 3)
  B->>S: Patch(recB, xdb.IfVersion(2))
  S-->>B: xdb.ErrConflict (stored version stays 3)
```

```go
rec, _ := store.Get(ctx, "posts/p-1")
next, _ := rec.With("title", "Edited Title")

_, err := store.Put(ctx, next, xdb.IfVersion(rec.Version()))
if errors.Is(err, xdb.ErrConflict) {
	// Another writer modified posts/p-1; re-read and retry.
}
```

### IfVersion Semantics Across Operations

`xdb.IfVersion` works on every write verb (`Put`, `Patch`, `Delete`, and `DeleteField`):

| Operation | Stored Record State | Result |
| --------- | ------------------- | ------ |
| `Put` with `IfVersion(0)` | Absent | Creates record at version `1` (insert-only) |
| `Put` with `IfVersion(0)` | Exists (version >= 1) | Returns `xdb.ErrConflict` |
| `Put` with `IfVersion(n)` (`n > 0`) | Exists at version `n` | Replaces record and stamps version `n + 1` |
| `Put` with `IfVersion(n)` (`n > 0`) | Exists at version `!= n` | Returns `xdb.ErrConflict` |
| `Put` with `IfVersion(n)` (`n > 0`) | Absent | Returns `xdb.ErrNotFound` |
| `Patch`, `Delete`, `DeleteField` with `IfVersion(n)` | Exists at version `n` | Applies change (or deletes record) |
| `Patch`, `Delete`, `DeleteField` with `IfVersion(n)` | Exists at version `!= n` | Returns `xdb.ErrConflict` |

On SQLite and Postgres, the version check and write execute atomically inside a single SQL statement (`WHERE _version = ?`), so concurrent writers with the same `IfVersion` have exactly one winner.

## Querying and Sorting by Metadata

[Filters](filters.md) and `xdb.OrderBy` resolve `id`, `_version`, and `_updated` on every schema:

```go
page, _ := store.List(ctx, "posts",
	xdb.Gt("_version", 3),
	xdb.Gte("_updated", "2026-01-01T00:00:00Z"),
	xdb.OrderBy{"-_updated"},
)
```

## CLI Representation

The CLI prints `_uri`, `_version`, and `_updated` in JSON record output, skips `_`-prefixed keys when reading JSON payloads back into `put` or `patch`, and exposes `--if-version` on `put`, `patch`, and `rm` (plus `"if_version"` in `xdb batch` lines):

```bash
xdb get posts/p-1 -o json
xdb patch posts/p-1 --if-version 2 --json '{"title":"Edited"}'
xdb rm posts/p-1 --if-version 3
```

## Related Concepts

- [Records](records.md): Reading `Version()` and `Updated()`, and mapping `_version` in `Collection[T]`

- [Filters](filters.md): Filtering on `id`, `_version`, and `_updated`

- [Watch](watch.md): Record `version` carried on emitted change events

- [Errors](errors.md): Handling `xdb.ErrConflict` (`CONFLICT`)
