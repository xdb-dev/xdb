---
title: Drivers
description: The minimal Driver contract, optional capabilities, sqlstore statement cache, and the SQLite, Postgres, and DuckDB implementations.
package: github.com/xdb-dev/xdb, github.com/xdb-dev/xdb/driver/sqlstore, github.com/xdb-dev/xdb/driver/sqlite, github.com/xdb-dev/xdb/driver/postgres, github.com/xdb-dev/xdb/driver/duckdb, github.com/xdb-dev/xdb/driver/drivertest
---

# Drivers

An `xdb.Driver` persists [namespaces](namespaces.md), [schemas](schemas.md), [records](records.md), and 1-hop [edges](edges.md). The core `xdb` module has zero external dependencies. Concrete backends live in separate Go modules under `driver/`, so applications import only the database drivers they use.

```mermaid
flowchart TD
  accTitle: Driver architecture across SQLite and Postgres
  accDescr: xdb.Store dispatches to xdb.Driver. The SQLite driver wraps sqlstore.Store with a 256-entry LRU prepared statement cache per namespace DB and a SQLite Dialect. The Postgres driver uses native pgxpool per namespace DB with QueryExecModeCacheStatement and single-round-trip pgx.Batch pipelines.
  Facade["xdb.Store"] --> Contract["xdb.Driver + Optional Capabilities"]
  Contract --> SQLite["driver/sqlite (pure-Go go-sqlite3)"]
  SQLite --> Engine["driver/sqlstore (256-stmt LRU cache per namespace DB)"]
  Contract --> PG["driver/postgres (native pgxpool + pgx.Batch + statement cache)"]
```

## The Driver Contract

`Store` validates URIs, schemas, defaults, edge rules, and JSON filters before calling `Driver`:

```go
type Driver interface {
	Close() error

	// Namespaces & schema metadata.
	ListNamespaces(ctx context.Context) ([]string, error)
	DefineSchema(ctx context.Context, def SchemaDef) error
	GetSchema(ctx context.Context, uri URI) (SchemaDef, error)
	ListSchemas(ctx context.Context, ns string) ([]SchemaDef, error)
	DeleteSchema(ctx context.Context, uri URI) error

	// Record & attribute operations (strict and KV schemas).
	GetRecord(ctx context.Context, uri URI, opts GetOptions) (Record, error)
	GetField(ctx context.Context, uri URI) (Value, error)
	ListRecords(ctx context.Context, uri URI, opts ListOptions) (Page[Record], error)
	PutRecord(ctx context.Context, rec Record, opts WriteOptions) (Record, error)
	PatchRecord(ctx context.Context, rec Record, opts WriteOptions) (Record, error)
	DeleteRecord(ctx context.Context, uri URI, opts WriteOptions) error
	DeleteField(ctx context.Context, uri URI, opts WriteOptions) error

	// 1-hop edge operations.
	Link(ctx context.Context, src URI, edge string, dst URI, props []AttrValue) error
	Unlink(ctx context.Context, src URI, edge string, dst URI) error
	Neighbors(ctx context.Context, src URI, edge string, opts ListOptions) (Page[Link], error)
	Backlinks(ctx context.Context, dst URI, ownerSchema URI, edge string, opts ListOptions) (Page[Link], error)
}
```

## Optional Capability Interfaces

Backends implement up to nine optional interfaces detected by `Store`:

| Interface | Methods | Behavior When Absent |
| --------- | ------- | -------------------- |
| `xdb.TxDriver` | `Tx(ctx, ns, func(tx Driver) error) error` | `Store.Tx` returns `xdb.ErrUnsupported` |
| `xdb.WalkDriver` | `Walk(ctx, src, edge, opts) ([]WalkNode, error)` | `Store.Walk` runs a cycle-safe BFS over `Driver.Neighbors` |
| `xdb.MigrationDriver` | `PlanSchemas(ctx, ns, desired)`, `ApplyPlan(ctx, plan, opts)` | `Store.Plan` runs `DiffSchemas`; `Store.Apply` calls `DefineSchema` / `DeleteSchema` |
| `xdb.WatchDriver` | `Watch(ctx, scope, opts) iter.Seq2[Event, error]` | `Store.Watch` yields `xdb.ErrUnsupported` |
| `xdb.BatchGetDriver` | `GetRecords(ctx, uris, opts) (map[URI]Record, error)` | `Store.GetMany` loops over `Driver.GetRecord` |
| `xdb.BatchWriteDriver` | `PutRecords(ctx, recs)`, `DeleteRecords(ctx, uris)` | `Store.PutMany` / `DeleteMany` loop over `PutRecord` / `DeleteRecord` |
| `xdb.AggregateDriver` | `CountRecords(ctx, uri, opts)`, `AggregateRecords(ctx, uri, opts)` | `Store.Count` reads the total of `ListRecords`; `Store.Aggregate` groups every matching record in memory |
| `xdb.LogDriver` | `AppendRecords(ctx, schema, recs)`, `PruneRecords(ctx, schema, opts)` | `Store.Append`, `AppendMany`, and `Prune` return `xdb.ErrUnsupported` |
| `xdb.CompactDriver` | `CompactLog(ctx, schema, opts)` | `Store.Compact` returns `xdb.ErrUnsupported` |

`driver/sqlite`, `driver/postgres`, and `driver/duckdb` implement `Driver` and all nine optional capabilities, and validate an in-memory schema/layout cache against `_xdb_schemas` so cross-process DDL is observed immediately.

## Shared SQL Engine (`driver/sqlstore`)

`github.com/xdb-dev/xdb/driver/sqlstore` implements `Driver`, `TxDriver`, `WalkDriver`, `MigrationDriver`, `WatchDriver`, `AggregateDriver`, `LogDriver`, and `CompactDriver` (without Parquet export) over `database/sql` and a compact `sqlstore.Dialect` interface. Adding another relational backend such as libSQL or MySQL only requires implementing `Dialect` (namespace DB lifecycle, placeholders, value encoding, string, `IN`, JSON path, and time bucket expressions, DDL generation, recursive walk SQL, and watch) and calling `sqlstore.New(dialect)`. The `DDL` of a [log](logs.md) creates one plain table with `seq` as its primary key and `_ts`; `sqlstore` creates, reads, and drops the time partitions itself. A dialect that changes a table as a whole implements `sqlstore.TableAlterer`, as DuckDB does.

### Analytics

`sqlstore.Analytics` compiles [counts, aggregates, and rollups](analytics.md) from the expression part of a dialect (`sqlstore.Exprs`) over a two-method `sqlstore.Querier`. `sqlstore.Store` runs it over `database/sql`, and the Postgres driver runs it over `pgx`. It also writes the DDL of rollup tables, so `Dialect.DDL` never receives a rollup change. A dialect that cannot upsert on an expression index implements `sqlstore.RollupMerger`, as DuckDB does. A driver that writes records without `sqlstore.Store`, such as a bulk load, wraps the write in `Store.WithRollups`. A driver that loads the rows of a log append itself passes the load to `Store.AppendRecordsWith`, which still assigns `seq`, creates the partition, and updates the rollups. `driver/duckdb` does so for 100 or more records on a log without an idempotency key.

### Keyset Cursors

`sqlstore` owns the format of the `xdb.After` cursor and compiles it to a `WHERE` condition with `sqlstore.Keyset`. `driver/postgres` uses the same code. A driver receives the cursor in `ListOptions.After`, returns the next one with `xdb.NewPageWithCursor`, and can skip the total when `ListOptions.SkipTotal` is set. When a driver returns only `NextOffset`, `Store.Scan` continues by offset.

### Prepared Statement Cache

`sqlstore.Store` maintains a dedicated prepared statement cache (`stmtCache`) for each namespace `*sql.DB`:

- Bounded LRU per namespace DB: caches up to 256 prepared DML statements (`SELECT`, `INSERT`, `UPDATE`, `DELETE`, `WITH`) per `*sql.DB` (`maxCachedStmts = 256`), evicting least-recently-used entries with reference counting so in-flight callers finish safely before a dropped `*sql.Stmt` closes.
- Transaction-safe binding and post-commit warming: outside a transaction (`stmtDB`), a cache miss prepares the `*sql.Stmt` immediately on `*sql.DB`. Inside a transaction (`stmtTx`), hits bind the cached statement to `*sql.Tx` via `tx.StmtContext`, while misses execute directly on `*sql.Tx` without calling `db.PrepareContext` (which would open a second connection, deadlock single-connection stores, and miss uncommitted tables). Up to 32 misses (`maxTxMisses = 32`) are recorded and warmed on `*sql.DB` after the transaction commits.
- Invalidation on DDL: DDL statements bypass the cache. Whenever a schema change runs inside a transaction, the rest of that transaction bypasses the cache (`markDDL`), and committing a migration invalidates every cached statement for that namespace database (`cache.invalidate()`).

## SQLite Driver (`driver/sqlite`)

`github.com/xdb-dev/xdb/driver/sqlite` pairs `sqlstore.Store` with the pure-Go `github.com/ncruces/go-sqlite3` engine, requiring zero CGO:

```go
// Directory mode: one <ns>.db file per namespace (main.db for default).
drv, _ := sqlite.Open("./data",
	sqlite.BusyTimeout(5*time.Second),
	sqlite.JournalMode("WAL"),
	sqlite.EventTTL(24*time.Hour),
)

// Single-database mode: default namespace only.
memDrv, _ := sqlite.Open(":memory:")
fileDrv, _ := sqlite.Open("./app.db")
```

Every SQLite connection enables `PRAGMA foreign_keys = ON`, configures `busy_timeout` (default `5s`), sets `journal_mode = WAL` with `synchronous = NORMAL` for file databases, and starts transactions with `_txlock=immediate` so concurrent writers wait on `busy_timeout` instead of failing mid-transaction on lock upgrades.

## Postgres Driver (`driver/postgres`)

`github.com/xdb-dev/xdb/driver/postgres` shares the physical table layout, JSON codec, and filter semantics of `sqlstore`, while running natively on `github.com/jackc/pgx/v5` rather than `database/sql`:

```go
// Server mode: one Postgres database per namespace (<prefix><ns>), created on first use.
drv, _ := postgres.Open("postgres://user@localhost:5432",
	postgres.DefaultNamespace("main"),
	postgres.DatabasePrefix("acme_"),
	postgres.EventTTL(7*24*time.Hour),
	postgres.WatchPollInterval(2*time.Second),
)

// Single-database mode: default namespace only.
singleDrv, _ := postgres.Open("postgres://user@localhost:5432/myapp")
```

Key execution details of the Postgres driver:

- Native `pgxpool` per namespace: manages one `*pgxpool.Pool` per namespace database, initialized once under a transactional advisory lock (`pg_advisory_xact_lock`).
- Connection-level statement caching (`QueryExecModeCacheStatement`): configures every pool connection with `pgx.QueryExecModeCacheStatement` and a 512-statement cache (`statementCacheCapacity = 512`) unless overridden in the DSN. When a schema migration commits, the executing connection deallocates its statements (`DeallocateAll`) and the namespace pool resets (`pool.Reset()`) so no connection retains stale column plans.
- Single-round-trip `pgx.Batch` pipelining: each write transaction sends one `pgx.Batch` containing the mutation and `_xdb_events` insert (linked with a data-modifying CTE `WITH w AS (...), e AS (INSERT INTO _xdb_events ...)` so unmatched conditional writes emit no event), optional `EventTTL` pruning, and `SELECT pg_notify('xdb_changes', '')`. `ListRecords` batches the page query and `COUNT(*)` into one round trip, and `Expand` / `IncludeRecords` batch target record hydration. Schema migrations execute through a low-level `pgconn.Batch` of unnamed statements so later statements can reference tables created earlier in the same batch without polluting the prepared statement cache.
- Append in two batches: the first batch locks the row of the log in `_xdb_logs`, looks up the idempotency keys, and checks the partition. The second batch inserts the records. A missing partition is attached with `ATTACH PARTITION`, which does not block readers.
- Microsecond timestamp alignment: truncates `Time` values to microseconds (`TIMESTAMPTZ` precision) on write so round-trip reads match written records in both typed columns and JSONB fields.

## DuckDB Driver (`driver/duckdb`)

`github.com/xdb-dev/xdb/driver/duckdb` pairs `sqlstore.Store` with `github.com/duckdb/duckdb-go/v2`, which needs CGO:

```go
// Directory mode: one <ns>.duckdb file per namespace (main.duckdb for default).
drv, _ := duckdb.Open("./analytics", duckdb.EventTTL(24*time.Hour))

// Single-database mode: default namespace only.
fileDrv, _ := duckdb.Open("./events.duckdb")
memDrv, _ := duckdb.Open(":memory:")
```

It is the only driver that exports Parquet files in a log [compaction](logs.md#compaction).

### DuckDB Stores in the CLI

The `--store` flag and `XDB_STORE` select a DuckDB store in three ways:

| Target | Store |
| ------ | ----- |
| `duckdb://<path>`, such as `duckdb://./analytics`, `duckdb://~/.xdb/analytics`, or `duckdb://:memory:` | A directory, a file, or memory, as in `duckdb.Open` |
| `<file.duckdb>` | One file |
| An existing directory with `.duckdb` files and no `.db` files | The directory |

A new or empty directory without the scheme is a SQLite store, so use `duckdb://` in the first command:

```bash
xdb --store duckdb://./analytics schemas create events --mode log --file events.json
xdb --store ./analytics append events --json '{"name":"signup"}'
```

An `xdb` binary built with `CGO_ENABLED=0` returns `UNSUPPORTED` for a DuckDB store.

DuckDB locks a database file for one process. While `xdb watch` or `xdb serve` has a namespace open, every other `xdb` command on that namespace fails. To write during a watch, run `xdb serve` and send the writes to its HTTP API, or use SQLite or Postgres.

## Conformance and Benchmark Suite (`driver/drivertest`)

Every backend verifies compliance against `github.com/xdb-dev/xdb/driver/drivertest`, which exercises schemas, records, KV schemas, edges, filters, aggregates, rollups, transactions, migrations, logs, watch cursors, `Collection[T]`, and 16-way optimistic concurrency races through the public `xdb.Store` API:

```go
func TestConformance(t *testing.T) {
	drivertest.Run(t, func(t *testing.T) xdb.Driver {
		drv, _ := sqlite.Open(t.TempDir())
		return drv
	})
}
```

Use `drivertest.RunWithOptions(t, factory, drivertest.SuiteOptions{SingleNamespace: true, TimePrecision: time.Microsecond})` for single-namespace or microsecond-precision backends. Set `SuiteOptions.SetClock` to test time partitions. Use `drivertest.RunBenchmarks(b, factory)` for throughput benchmarks.

## Related Concepts

- [Stores](stores.md): Request validation and capability fallbacks above `Driver`

- [Ejectability](ejectability.md): Exact table, column, index, and foreign-key layout

- [Migrations](migrations.md): `MigrationDriver` and dialect DDL generation

- [Watch](watch.md): SQLite `PRAGMA data_version` and Postgres `LISTEN/NOTIFY` + snapshot cursors
