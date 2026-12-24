// Package postgres implements [xdb.Driver] (plus [xdb.TxDriver],
// [xdb.WalkDriver], [xdb.MigrationDriver], [xdb.WatchDriver], [xdb.LogDriver]) over PostgreSQL
// with one database per namespace (matching SQLite's <dir>/<ns>.db isolation),
// or a single database when a database-specific DSN is provided.
//
// The driver runs natively on pgx: one [pgxpool.Pool] per namespace
// database. It shares the table layout, the JSON codec, and the filter
// semantics of [github.com/xdb-dev/xdb/driver/sqlstore], so a database
// moves between the SQL drivers.
//
// # Namespaces
//
// [Open] with a server DSN, such as "postgres://user@host:5432", maps each
// namespace to its own database named [DatabasePrefix] + namespace, and
// creates the database on first use. The default namespace is the database
// named [DefaultNamespace] ("main"). [Open] with a database DSN, such as
// "postgres://user@host:5432/myapp", serves only the default namespace from
// that database.
//
// # Round trips
//
// Every repeated query is a server-side prepared statement that its
// connection caches ([pgx.QueryExecModeCacheStatement], 512 statements per
// connection), unless the DSN sets default_query_exec_mode or
// statement_cache_capacity.
//
// A write runs in one transaction and sends one [pgx.Batch]: the mutation,
// its _xdb_events row, the prune of expired events ([EventTTL]), and
// pg_notify. A patch reads the record back in the same batch. A list reads
// its page and its total in one batch, and an expand or an IncludeRecords
// read loads every linked record in two batches.
//
// A schema change runs its DDL and catalog statements in one pipeline of
// unnamed statements, so a statement may use a table that an earlier one
// creates. After the change commits, the pool closes its connections, so
// that no cached statement outlives the old column types.
//
// # Tables
//
// The tables are plain Postgres, so a database stays usable without xdb:
//
//   - A [xdb.ModeStrict] schema is a table with one typed column per field
//     (TEXT, BIGINT, DOUBLE PRECISION, BOOLEAN, BYTEA, TIMESTAMPTZ, JSONB),
//     plus <edge>_id for each single edge, _version, and _updated.
//   - A [xdb.ModeKV] schema is a KV table (id, attr, value JSONB).
//   - A [xdb.ModeLog] schema is a table (seq, fields..., _ts) with the
//     sequence <schema>_seq. With [xdb.PartitionBy] it is a native
//     PARTITION BY RANGE (_ts) table, and an append creates the partition of
//     its period. _xdb_logs holds the last _ts of each log.
//   - Many edges are rows of <schema>_edges (src, rel, dst, props JSONB).
//   - A single edge is a real FOREIGN KEY to the id of its target table.
//     A schema that a plan creates before its target gets the key when the
//     target table is created.
//   - Text keys use COLLATE "C", so that SQL order is byte order, as in Go.
//
// # Watch
//
// Each write transaction appends to _xdb_events and notifies the
// xdb_changes channel, which Postgres delivers on commit. Watch holds one
// dedicated connection that runs LISTEN xdb_changes and reads the events
// whose transactions became visible between two pg_current_snapshot()
// values. So a transaction that commits late is never skipped, even when it
// took a lower seq than an event that is already delivered. A fallback poll
// ([WatchPollInterval]) covers a lost notification.
//
// A watch of an [xdb.ModeLog] schema waits in the same way, and reads the
// records after its cursor, a seq, from the table of the log.
// With [xdb.IncludeLogs], one connection reads the events and every log.
package postgres
