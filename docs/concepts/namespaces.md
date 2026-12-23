---
title: Namespaces
description: Database-per-namespace isolation on SQLite and Postgres.
package: github.com/xdb-dev/xdb
---

# Namespaces

A namespace isolates a set of [schemas](schemas.md) for an application, domain, or tenant. Each namespace maps to its own physical SQLite file or Postgres database, giving every namespace unprefixed table names and independent transactions.

## Physical Isolation

When a [URI](uris.md) omits the namespace (`posts/p-1` or `xdb:///posts/p-1`), XDB routes the request to the default namespace `""`. Named namespaces (`xdb://billing/invoices/inv-1`) route to dedicated databases created on first use.

```mermaid
flowchart LR
  accTitle: Namespace routing to isolated databases
  accDescr: Default-namespace URIs route to main.db or the main Postgres database, while billing URIs route to billing.db or the billing Postgres database.
  U1["xdb:///posts/p-1"] --> Store["xdb.Store"]
  U2["xdb://billing/invoices/inv-1"] --> Store
  Store --> DB1["Default DB (main.db / main)"]
  Store --> DB2["Namespace DB (billing.db / billing)"]
```

| Driver Mode | Configuration | Namespace Mapping |
| ----------- | ------------- | ----------------- |
| SQLite directory | `sqlite.Open("./data")` | `<dir>/<ns>.db` per namespace (`main.db` for `""` and `"main"`) |
| SQLite single DB | `sqlite.Open("app.db")` or `sqlite.Open(":memory:")` | Default namespace `""` only; named namespaces return `xdb.ErrUnsupported` |
| Postgres server | `postgres.Open("postgres://user@host:5432")` | One database `<prefix><ns>` per namespace (`main` by default for `""`) |
| Postgres single DB | `postgres.Open("postgres://user@host:5432/myapp")` | Default namespace `""` only; other namespaces return `xdb.ErrUnsupported` |

On Postgres server mode, `postgres.DefaultNamespace("app_main")` changes the database name used for `""`, and `postgres.DatabasePrefix("tenant_")` prefixes every created database so multiple services or test runs can share one Postgres server.

## Consequences of One Database per Namespace

Database-per-namespace isolation shapes four parts of the API:

1. Clean table names: every namespace database owns unprefixed relational tables (`posts`, `posts_edges`, `prefs`), keeping each database [ejectable](ejectability.md).
2. Single-namespace transactions: `store.Tx(ctx, ns, fn)` runs on one namespace database. Accessing a URI from another namespace inside `fn` returns `xdb.ErrCrossNamespaceTx`.
3. Single-namespace migrations and watch cursors: `store.Plan(ctx, ns, schemas...)` diffs one namespace catalog (`_xdb_schemas`), and `store.Watch` reads one namespace event log (`_xdb_events`).
4. Cross-namespace edges: `Single` edges and typed `Many` edges stay within one namespace where foreign keys and cascade cleanups hold. Cross-namespace relationships use polymorphic `Many` edges (`target: "*"`), which act as weak references across databases.

## Naming Rules

A namespace name in a URI must match `[a-zA-Z0-9._-]` and cannot be `.` or `..`. In Go calls that accept a `ns string` argument (`ListSchemas`, `Plan`, `Tx`), pass `""` for the default namespace or a valid namespace name such as `"billing"`.

## Listing Namespaces

Namespaces require no separate creation call. Defining a schema in a namespace initializes its database, `_xdb_schemas` catalog, and `_xdb_events` table automatically.

```go
// Define a schema in the "billing" namespace.
_ = store.Define(ctx, xdb.Schema("billing/invoices",
	xdb.Field("total", xdb.Int, xdb.Required),
))

// List all initialized namespaces in sorted order ("" represents default).
namespaces, _ := store.ListNamespaces(ctx)

// List schemas in "billing".
schemas, _ := store.ListSchemas(ctx, "billing")
```

In the CLI:

```bash
xdb namespaces ls
xdb ls
xdb ls xdb://billing
xdb schemas ls --ns billing
```

## Related Concepts

- [URIs](uris.md): Default and named namespace syntax

- [Stores](stores.md): `Store.Tx` namespace scoping

- [Edges](edges.md): Same-namespace typed edges versus cross-namespace polymorphic edges

- [Drivers](drivers.md): SQLite directory mode and Postgres server mode

- [Ejectability](ejectability.md): Per-namespace SQLite files and Postgres databases
