---
title: Concepts
description: One page for each part of the XDB data model, query layer, storage architecture, and error contract.
package: github.com/xdb-dev/xdb
---

# Concepts

XDB gives Go programs and the `xdb` CLI one schema and one URI grammar over plain SQLite and Postgres databases. Each page covers one abstraction, its Go and CLI usage, and its SQL layout.

## Data Model

- [URIs](uris.md): Immutable addresses for namespaces, schemas, records, and attributes

- [Namespaces](namespaces.md): Database-per-namespace isolation on SQLite and Postgres

- [Types](types.md): Compact 32-byte immutable values, kinds, and SQL column mappings

- [Records](records.md): Immutable record values, copy-on-write updates, and generic struct collections

- [Schemas](schemas.md): Declarative strict, KV, and log schemas, field constraints, and JSON definitions

- [Logs](logs.md): Append-only schemas with time partitions, idempotency keys, pruning, and compaction

- [Edges](edges.md): Directed single and many relationships, properties, backlinks, and graph traversal

- [Versioning](versioning.md): Stamped record versions, update timestamps, and optimistic concurrency

## Queries & Changes

- [Filters](filters.md): JSON query filters, typed Go predicate constructors, and SQL pushdown

- [Analytics](analytics.md): Counts, grouped aggregates, time buckets, and rollup tables

- [Migrations](migrations.md): Declarative schema diffs, migration plans, safety gates, and SQL output

- [Watch](watch.md): Direct cross-process change streams and stateless resume cursors

## Storage & Errors

- [Stores](stores.md): The Store handle, Session interface, request validation, and single-namespace transactions

- [Drivers](drivers.md): The backend contract, shared SQL engine, statement cache, and SQLite and Postgres drivers

- [Ejectability](ejectability.md): Clean relational tables, foreign keys, and indexes that work without XDB

- [Errors](errors.md): Structured error codes, sentinel errors, and CLI JSON error output
