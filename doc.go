// Package xdb provides a storage-neutral Go API over ejectable relational
// databases (SQLite and Postgres).
//
// # Layers
//
//   - Core model (package xdb): immutable [URI], [Value], [Record], [SchemaDef],
//     [Filter], [Event], [Plan], [Store], [Tx], [Session], and generic
//     [Collection]. Zero external dependencies.
//   - Driver contract ([Driver] + optional [TxDriver], [WalkDriver],
//     [MigrationDriver], [WatchDriver], [BatchGetDriver], [BatchWriteDriver]):
//     implemented by independent modules under driver/
//     ([github.com/xdb-dev/xdb/driver/sqlite],
//     [github.com/xdb-dev/xdb/driver/postgres]). SQL drivers share one engine
//     in [github.com/xdb-dev/xdb/driver/sqlstore].
//   - Direct CLI (cmd/xdb): opens the store directly with no mandatory daemon.
//
// # Namespaces as Isolation Boundaries
//
// Each namespace maps to its own database on both backends:
//
//   - SQLite: <dir>/<ns>.db (e.g. main.db, billing.db), or a single .db /
//     ":memory:" file in single-namespace mode.
//   - Postgres: one database per namespace on the server (e.g. main, billing),
//     or a single database DSN in single-namespace mode.
//
// Because each namespace is a separate database:
//   - Every table name is clean and unprefixed (posts, prefs, posts_edges).
//   - [Store.Tx] is single-namespace (crossing namespaces returns
//     [ErrCrossNamespaceTx]).
//   - [Single] and typed [Many] edges target schemas in the same namespace;
//     cross-namespace links use polymorphic edges ("*").
//
// # Storage Mapping (hidden from callers)
//
//   - [ModeStrict] schema -> relational table (<schema>) with typed columns,
//     indexes, and foreign-key columns for [Single] edges.
//   - [ModeKV] schema -> dedicated per-schema KV table
//     (<schema> with id, attr, value).
//   - [Many] or polymorphic ("*") edges on a schema -> one per-schema edge
//     table (<schema>_edges with src, rel, dst, props).
//   - Direct watch -> one per-namespace _xdb_events table with stateless
//     cursors (seq on SQLite, pg_snapshot on Postgres).
package xdb
