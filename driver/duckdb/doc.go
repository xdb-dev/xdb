// Package duckdb implements [xdb.Driver] (plus [xdb.TxDriver],
// [xdb.WalkDriver], [xdb.MigrationDriver], [xdb.WatchDriver],
// [xdb.AggregateDriver], [xdb.LogDriver], and the batch interfaces) over DuckDB with
// github.com/duckdb/duckdb-go/v2. The DuckDB driver needs CGO.
//
// [Open] picks the mode from its path:
//
//   - A directory (such as "./data"): one database file per namespace,
//     <dir>/<ns>.duckdb. The default namespace "" (alias "main") is
//     main.duckdb.
//   - A file (such as "app.duckdb") or ":memory:": one database that serves
//     only the default namespace.
//
// All shared SQL logic lives in [github.com/xdb-dev/xdb/driver/sqlstore].
// This module supplies the DuckDB dialect, the connection management, bulk
// writes, and the Parquet and SQLite helpers.
//
// # Storage
//
// The tables follow the shape of driver/sqlite: a column table for each
// [xdb.ModeStrict] schema, a KV table for each [xdb.ModeKV] schema, and a
// <schema>_edges table for [xdb.Many] edges. Values map to native types:
// string TEXT, int BIGINT, float DOUBLE, bool BOOLEAN, bytes BLOB, time
// TIMESTAMPTZ, and JSON JSON. TIMESTAMPTZ holds microseconds, so the driver
// truncates times to that precision on a write.
//
// # Rollups
//
// The table of an [xdb.Rollup] has no unique index: DuckDB cannot index a
// time expression or upsert on an index expression. A write merges into the
// table with MERGE INTO, and the single writer keeps each group to one row.
//
// # Logs
//
// An [xdb.ModeLog] schema is a column table with seq as its primary key and
// _ts. With [xdb.PartitionBy], each period has its own table, and the log is a
// view over them. DuckDB cannot index a JSON function, so the driver creates
// no index for an [xdb.Index] with a JSON path. A filter on the path scans the
// column.
//
// An append of 100 or more records loads through the DuckDB appender. A smaller
// one, or one to a log with an [xdb.IdempotencyKey], runs INSERT statements.
//
// # References
//
// The tables declare no FOREIGN KEY. DuckDB runs an update of an indexed
// column as a delete and an insert, so a foreign key rejects updates of a
// record that others reference, and it blocks changes to its table. The
// driver checks each [xdb.Single] edge itself, inside the write transaction.
// Writes that bypass the driver are not checked.
//
// # Concurrency
//
// DuckDB fails a write transaction that conflicts with another one. The
// driver gives each database one writer at a time: a write transaction waits
// for its turn, or for the end of its context. Readers never wait and see
// the last committed state. Drivers of one process that open the same file
// share the turn. DuckDB locks the file against every other process.
//
// # Watch
//
// [Driver.Watch] polls the _xdb_events table of the namespace, or the tables
// of a log, or both with [xdb.IncludeLogs].
package duckdb
