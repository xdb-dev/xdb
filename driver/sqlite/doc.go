// Package sqlite implements [xdb.Driver] (plus [xdb.TxDriver],
// [xdb.WalkDriver], [xdb.MigrationDriver], [xdb.WatchDriver], and [xdb.LogDriver]) over SQLite
// with the pure-Go github.com/ncruces/go-sqlite3 driver, so it needs no CGO.
//
// [Open] picks the mode from its path:
//
//   - A directory (such as "./data"): one database file per namespace,
//     <dir>/<ns>.db. The default namespace "" (alias "main") is main.db.
//   - A file (such as "app.db") or ":memory:": one database that serves only
//     the default namespace.
//
// All shared SQL logic lives in [github.com/xdb-dev/xdb/driver/sqlstore].
// This module supplies the SQLite dialect and the connection management.
//
// # Ejectable storage
//
// Each schema is a plain STRICT table that other SQLite tools can read:
//
//   - A column table (id, <fields>..., <edge>_id..., _version, _updated) for
//     a [xdb.ModeStrict] schema, with NOT NULL, DEFAULT, unique and plain
//     indexes, and a REFERENCES foreign key for each [xdb.Single] edge.
//   - A KV table (id, attr, value, _version, _updated) for a [xdb.ModeKV]
//     schema.
//   - A log table (seq, <fields>..., _ts) for a [xdb.ModeLog] schema. With
//     [xdb.PartitionBy], one such table per period, and a view with the name
//     of the schema.
//   - A <schema>_edges table (src, rel, dst, props, _updated) for the
//     [xdb.Many] edges of the schema.
//
// Values map to SQLite types: string TEXT, int INTEGER, float REAL, bool
// INTEGER 0 or 1, bytes BLOB, JSON TEXT, and time TEXT in UTC RFC 3339 with
// nine fraction digits, so that text order is time order.
//
// The xdb tables are the _xdb_schemas catalog, the _xdb_events log, and, after
// the first [xdb.ModeLog] schema, _xdb_log_seq and _xdb_partitions. Drop them and the database is an ordinary SQLite database.
//
// # Watch
//
// [Driver.Watch] polls the _xdb_events table of the namespace. A file
// database checks PRAGMA data_version first, so an idle poll reads no rows.
// It sees writes from every process that shares the file. A watch of an
// [xdb.ModeLog] schema polls the tables of the log instead, and
// [xdb.IncludeLogs] polls the events and every log.
package sqlite
