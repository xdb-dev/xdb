---
title: Overview
description: One schema and one URI grammar for typed records, key-value (KV) data, and graph edges on SQLite and Postgres.
read_when:
  - You open the XDB docs for the first time
  - You choose between the quickstart, workflow guides, reference pages, and architecture docs
---

XDB models typed records, key-value (KV) attributes, and directed graph edges with one schema and one URI grammar:

```
xdb://[namespace/]schema[/id][#attr]
```

The `xdb` CLI and the Go SDK open SQLite and Postgres stores directly. Both backends isolate each namespace in its own database and compile schemas to plain, ejectable SQL tables.

## Get started

- [Get started](./start.mdx): Install XDB, define a schema, write and filter records, enforce optimistic concurrency, and store KV preferences from the CLI or Go.

## Guides

Follow end-to-end workflows with synced CLI and Go steps:

- [Schemas and migrations](./guides/schemas-and-migrations.mdx): Declare strict and KV schemas, preview declarative diffs, and apply safe or destructive SQL migrations.
- [Records and KV](./guides/records-and-kv.mdx): Put, patch, filter, version-check, and batch records across typed tables and KV schemas.
- [Edges and graph queries](./guides/edges-and-graph.mdx): Model single foreign keys, many-to-many edges with properties, polymorphic links, backlinks, and cycle-safe graph walks.
- [Watch and events](./guides/watch-and-events.mdx): Stream committed record and edge mutations from SQLite or Postgres and resume with stateless cursors.
- [SQLite, Postgres, and ejecting](./guides/sqlite-postgres-and-ejecting.mdx): Configure single-file, directory, or server namespace layouts, inspect generated SQL tables, and eject to plain SQL.
- [Use XDB from an agent](./guides/use-with-agents.mdx): Discover commands and live schemas with `xdb describe`, pass explicit flags, pipe JSON and NDJSON, and parse structured errors.
- [Embed XDB in Go](./guides/embed-in-go.mdx): Bind Go structs with `xdb.Collection[T]`, run single-namespace transactions, and implement custom storage drivers.

## Reference

Look up exact CLI flags, Go signatures, filter operators, and wire payloads:

- [URIs](./reference/uris.mdx): URI syntax, shorthand resolution, and SQL identifier rules.
- [Schemas](./reference/schemas.mdx): Strict and KV modes, field types, constraints, and JSON schema definitions.
- [Records](./reference/records.mdx): Record mutations, metadata stamps, single-attribute operations, and NDJSON batches.
- [Edges](./reference/edges.mdx): `single`, `many`, and `*` edge declarations, inline expansion, backlinks, and multi-hop walks.
- [Filters](./reference/filters.mdx): JSON filter operators, Go predicate builders, three-valued logic, ordering, and pagination.
- [Migrations](./reference/migrations.mdx): Change classifications, `renamed_from` hints, plans, and destructive safety gates.
- [Watch](./reference/watch.mdx): Event operations, NDJSON wire shapes, cursor formats, and log retention.
- [Errors](./reference/errors.mdx): Error codes, CLI exit codes, JSON `stderr` payloads, and Go sentinels.

## xdb.js

Use XDB in TypeScript and the browser with `@xdb-dev/xdb`:

- [xdb.js Guide](./js/index.mdx): Install `@xdb-dev/xdb`, open `memory` or `idb` stores, define optimistic Zod collections with graph edges, run field-level live queries with React 19 hooks, query `ModeKV` graphs with Datalog, and sync with `xdb serve` or LittleWork.
- [xdb.js Live Playground](./js/examples.mdx): Mutate an IMDb movie catalog (`ModeStrict`) and cast & influence graph (`ModeKV`) in the browser and watch fluent joins, JSON filters, Datalog rules, and `Watch` events update live.
- [xdb.js API Reference](./js/reference.mdx): Package exports, `createDB`, `createCollection`, `QueryBuilder`, `datalog` / `liveDatalog`, React hooks, `SyncAdapter`, and `xdb serve` HTTP/SSE endpoints.

## Architecture

Explore how the core model, shared SQL engine, and backend drivers fit together:

- [All architecture concepts](../../../../docs/concepts/README.md): Full index of the data model, query layer, storage contract, and error design.
- [Namespaces](../../../../docs/concepts/namespaces.md) and [Types](../../../../docs/concepts/types.md): Database-per-namespace isolation and 32-byte immutable scalar values.
- [Versioning](../../../../docs/concepts/versioning.md) and [Stores](../../../../docs/concepts/stores.md): Optimistic concurrency stamps, request validation, and `Session` transactions.
- [Drivers](../../../../docs/concepts/drivers.md) and [Ejectability](../../../../docs/concepts/ejectability.md): The `Driver` capability contract, `sqlstore` dialect engine, and unprefixed SQL table invariants.
- [Go API on pkg.go.dev](https://pkg.go.dev/github.com/xdb-dev/xdb): Exported types and package documentation.

| Package | Contents |
| --- | --- |
| `github.com/xdb-dev/xdb` | Core model (`URI`, `Value`, `Record`, `SchemaDef`, `Filter`, `Event`, `Plan`), `Store`, `Tx`, `Session`, generic `Collection[T]`, and `Driver` interfaces. Zero external dependencies. |
| `github.com/xdb-dev/xdb/driver/sqlite` | Pure-Go SQLite driver (`sqlite.Open`) with directory-per-namespace or single-file mode, WAL, and `PRAGMA data_version` watch. |
| `github.com/xdb-dev/xdb/driver/postgres` | Native `pgx` Postgres driver (`postgres.Open`) with database-per-namespace or single-database mode, `LISTEN/NOTIFY`, and snapshot watch. |
| `github.com/xdb-dev/xdb/driver/sqlstore` | Shared SQL query, edge, migration, and KV engine for relational `Dialect` implementations. |
| `github.com/xdb-dev/xdb/driver/drivertest` | Conformance and benchmark suite for `Driver` implementations. |
| `github.com/xdb-dev/xdb/cmd/xdb` | Direct CLI binary and `xdb serve` HTTP/SSE sync daemon. Opens `~/.xdb/data`, a SQLite path, or a `postgres://` DSN. |
| `@xdb-dev/xdb` ([xdb.js](https://github.com/xdb-dev/xdb.js)) | TypeScript and browser edition with `memory` and `idb` drivers, optimistic Zod collections, fluent live joins, `ModeKV` Datalog, React 19 hooks, and daemon sync. |
