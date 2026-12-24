---
title: Logs
description: Append-only schemas with a monotonic seq, ingestion time, time partitions, idempotency keys, pruning, and compaction.
package: github.com/xdb-dev/xdb, github.com/xdb-dev/xdb/driver/sqlstore, github.com/xdb-dev/xdb/driver/postgres, github.com/xdb-dev/xdb/driver/duckdb
---

# Logs

A [schema](schemas.md) with `xdb.ModeLog` is an append-only log for events, metrics, and traces. The store numbers and timestamps each record, and no write changes a record after its append. A log can split its records into one table per hour, day, or month, so that retention drops whole tables.

```mermaid
flowchart LR
  accTitle: The path of an append
  accDescr: Append validates the record and takes the lock of the log. A stored idempotency key returns the stored record. A new record gets the next seq and _ts and goes to the table of its period. List, Watch, and Prune use the same tables.
  Append["Store.Append"] --> Lock["Lock the log"]
  Lock --> Key{"Key stored?"}
  Key -->|Yes| Stored["Return the stored record"]
  Key -->|No| Stamp["Assign seq and _ts"]
  Stamp --> Part["Table of the period (created on first use)"]
  Part --> Read["Get, List, Watch"]
  Part --> Prune["Prune drops old tables"]
```

## Declaring a Log

```go
events := xdb.Schema("events",
	xdb.ModeLog,
	xdb.Field("event_id", xdb.String),
	xdb.Field("name", xdb.String, xdb.Required),
	xdb.Field("props", xdb.JSON),
	xdb.Index("name", "_ts"),
	xdb.Index("props.utm.source"),
	xdb.PartitionBy("_ts", xdb.Day),
	xdb.IdempotencyKey("event_id"),
)
_ = store.Define(ctx, events)
```

The same schema as JSON:

```json
{
  "name": "events",
  "mode": "log",
  "fields": {
    "event_id": { "type": "string" },
    "name": { "type": "string", "required": true },
    "props": { "type": "json" }
  },
  "indexes": [["name", "_ts"], ["props.utm.source"]],
  "partition": { "field": "_ts", "interval": "day" },
  "idempotency_key": "event_id"
}
```

Every log record has two system fields in place of `_version` and `_updated`:

| Field | Kind | Meaning |
| ----- | ---- | ------- |
| `seq` | `int` | Position in the log, from 1. It always increases, and it can have gaps. |
| `_ts` | `time` | UTC time of the append, stamped by the store. It never decreases, even when the clock steps back. |

The record URI is `xdb://[ns]/<schema>/<seq>`. Filters and `OrderBy` accept `seq` and `_ts`. A log lists its records in `seq` order by default.

A log cannot declare `Unique` fields or edges, and a typed edge of another schema cannot target a log.

## Appending Records

```go
entry, _ := xdb.NewEntry(
	xdb.Attr("event_id", "evt-1"),
	xdb.Attr("name", "signup"),
)
rec, _ := store.Append(ctx, "events", entry)
fmt.Println(rec.URI(), rec.Seq(), rec.Timestamp())

recs, _ := store.AppendMany(ctx, "events", entries) // all or none
```

`Append` and `AppendMany` are also on `xdb.Tx` and `xdb.Collection[T]`. In a struct, the tags `seq` and `_ts` receive the system fields:

```go
type Event struct {
	Seq  int64     `xdb:"seq"`
	At   time.Time `xdb:"_ts"`
	ID   string    `xdb:"event_id"`
	Name string    `xdb:"name"`
}

events := xdb.Collection[Event](store, "events")
rec, _ := events.Append(ctx, Event{ID: "evt-1", Name: "signup"})
```

`Put`, `Patch`, `Delete`, and `DeleteField` on a log return `xdb.ErrSchemaViolation`.

## Reading and Aggregating

`List`, `Scan`, `Count`, and `Aggregate` work on a log as on a strict schema, with `seq` and `_ts` as extra fields:

```go
page, _ := store.List(ctx, "events", xdb.Limit(50))
next, _ := store.List(ctx, "events", xdb.Limit(50), xdb.After(page.NextCursor()))

rows, _ := store.Aggregate(ctx, "events",
	xdb.Gte("_ts", since),
	xdb.GroupBy(
		xdb.Bucket("_ts", xdb.BucketDay),
		xdb.Group("props.utm.source", "source"),
	),
	xdb.Metrics(xdb.CountAll("views"), xdb.Max("seq", "last")),
)
```

`seq` breaks the ties of every order, so a [cursor](stores.md) stays valid when a prune removes its record. `_version` and `_updated` do not exist on a log: a filter on them returns `xdb.ErrInvalidFilter`, and a group or metric returns `xdb.ErrInvalidArgument`.

A log can declare a [rollup](analytics.md), such as one on `xdb.Bucket("_ts", xdb.BucketDay)`. An append adds its new records to the rollup in the same transaction. A retry with a stored key adds nothing.

## Idempotency Keys

`xdb.IdempotencyKey("event_id")` makes a retry safe. An append whose key is already in the log adds nothing and returns the stored record. A key that repeats inside one `AppendMany` returns the first record. A record without a key is always new.

A key is unique across all partitions, so an append with a key probes one index per partition. Pruned keys can be used again.

## Indexes

`xdb.Index(cols...)` declares a plain index on a log or a strict schema. A column is a declared field, `seq` or `_ts` on a log, or a dot path into a `JSON` field. For one declared field, use `xdb.Indexed`.

| Declaration | SQLite | Postgres | DuckDB |
| ----------- | ------ | -------- | ------ |
| `Index("name", "_ts")` | `(name, _ts)` | `(name, _ts)` | `(name, _ts)` |
| `Index("props.utm.source")` | `(json_extract(props, '$.utm.source'))` | `((props#>>'{utm,source}') COLLATE "C")` | None |

The expression of a dot path is the one that a [filter](filters.md) with a string operand compiles to, so `xdb.Eq("props.utm.source", "ad")` uses the index. DuckDB cannot index a JSON function, so `driver/duckdb` creates no index that contains a dot path. The same filter then scans the column.

## Time Partitions

`xdb.PartitionBy("_ts", interval)` takes `xdb.Hour`, `xdb.Day`, or `xdb.Month`. The first append of a period creates its table, such as `events_2026_12_23`.

| | SQLite and DuckDB | Postgres |
| - | ------ | -------- |
| Parent | View `events` over the partitions | Native table `PARTITION BY RANGE (_ts)` |
| `seq` source | Row of `_xdb_log_seq` | Sequence `events_seq` |
| Partition list | `_xdb_partitions` | Postgres catalog |
| Pruned reads | xdb reads only the tables that match the `seq` and `_ts` filters | Postgres planner, on `_ts` |

Changing the partition, the mode, or a first idempotency key of an existing log is destructive. See [Migrations](migrations.md).

## Pruning

```go
n, _ := store.Prune(ctx, "events", xdb.BeforeTime(time.Now().AddDate(0, 0, -30)))
n, _ = store.Prune(ctx, "events", xdb.BeforeSeq(10_000))
```

`Prune` drops each partition that is fully before the cutoff and deletes rows from the others. With both cutoffs, it removes the records that are before each of them. It returns the number of removed records.

An `on_write` [rollup](analytics.md) always agrees with the records, so it does not keep the counts of pruned records. When a `BeforeTime` cutoff starts a `_ts` bucket of the rollup, such as midnight UTC for a day bucket, the prune deletes the old rollup rows. Any other cutoff computes the rollup again from every record that is left, which is slow on a large log.

## Compaction

```go
res, _ := store.Compact(ctx, "events",
	xdb.BeforeTime(time.Now().AddDate(0, 0, -30)),
	xdb.ToParquet("cold"),
	xdb.DropHot,
)
fmt.Println(res.RollupsUpdated, res.ParquetFiles, res.RowsExported, res.RowsDropped)
```

`Compact` always computes the `on_compact` [rollups](analytics.md) of the log again from its records. The options add a Parquet export:

| Option | Effect |
| ------ | ------ |
| `xdb.ToParquet(dir)` | Exports the records to Parquet files. Only `driver/duckdb` can export; SQLite and Postgres return `xdb.ErrUnsupported` |
| `xdb.BeforeTime(t)` | Exports only the records with `_ts` before `t`. It does not limit the rollups |
| `xdb.DropHot` | Removes the exported records from the log. It needs `ToParquet` and `BeforeTime` |

A partitioned log writes `<dir>/<ns>/<schema>/dt=2026_12_23.parquet` for each period. Any other log writes `<dir>/<ns>/<schema>/all.parquet`. The default namespace is `main`.

An export to an existing file replaces the records that the log still has and keeps the others, so repeated runs with `DropHot` lose no records. Two logs with the same name must not share a directory, because their `seq` values overlap. Use a new directory after you drop and create a log again.

The export and the drop run in one transaction that holds the write lock of the namespace, so appends wait for it. `DropHot` removes exactly the exported records.

An `on_compact` rollup covers only the records in the log. After `DropHot` or `Prune`, the next `Compact` leaves the removed records out of it. xdb queries do not read the Parquet files. Read them with DuckDB:

```sql
SELECT path, count(*) FROM read_parquet('cold/main/events/*.parquet', union_by_name = true) GROUP BY path;
```

## Watching a Log

An append writes no row to `_xdb_events`. `store.Watch(ctx, "events")` reads the log itself, and the cursor of an event is the `seq` of its record:

```go
for ev, err := range store.Watch(ctx, "events", xdb.Since("41")) {
	if err != nil {
		return err
	}
	fmt.Println(ev.Cursor(), ev.Op(), string(ev.Data())) // 42 append {...}
}
```

A filter selects events by the fields of their records, with `seq`, `_ts`, and JSON paths:

```go
store.Watch(ctx, "events", xdb.Eq("name", "signup"), xdb.Eq("props.utm.source", "ad"))
```

A watch of a whole namespace does not include its logs. Pass `xdb.IncludeLogs` to [add them](watch.md#including-logs):

```go
store.Watch(ctx, "", xdb.IncludeLogs)
```

Appends to one log run one at a time and commit in `seq` order, so a watcher never skips a record. A plain SQL `INSERT` from another client does not take the lock of the log on Postgres, so a watcher can miss such a row.

## CLI

```bash
xdb schemas create events --mode log --file events.json
xdb append events --json '{"event_id":"evt-1","name":"signup"}'
xdb append events --stdin < events.ndjson
xdb ls events --filter '{"_ts":{"gte":"2026-12-23T00:00:00Z"}}' --order -seq
xdb scan events --filter '{"props.utm.source":"ad"}'
xdb agg events --group day:_ts,source:props.utm.source --metric 'views:count,last:max(seq)'
xdb watch events --filter '{"name":"signup"}'
xdb watch --include-logs
xdb prune events --before 2026-11-23T00:00:00Z
xdb prune events --before-seq 10000
xdb compact events
```

`--stdin` reads one JSON object per record and appends all of them in one transaction.

`xdb compact` also takes `--before`, `--to-parquet`, and `--drop-hot`. The Parquet export needs a [DuckDB store](drivers.md#duckdb-stores-in-the-cli). On SQLite and Postgres, `--to-parquet` returns `UNSUPPORTED`.

```bash
export XDB_STORE=duckdb://./analytics
xdb schemas create events --mode log --file events.json
xdb append events --stdin < events.ndjson
xdb compact events --before 2026-12-23T00:00:00Z --to-parquet cold --drop-hot
```

The last command writes the records before the cutoff to `cold/main/events/`, removes them from the log, and prints the files:

```json
{
  "uri": "xdb:///events",
  "rollups_updated": 0,
  "parquet_files": ["cold/main/events/dt=2026_12_22.parquet"],
  "rows_exported": 1200,
  "rows_dropped": 1200
}
```

`xdb batch` appends in the same transaction as other writes. The `uri` of an `append` op is the schema URI of the log, and the result has the URI, `seq`, and `ts` of the record:

```bash
xdb batch - <<'EOF'
{"op":"put","uri":"users/u-1","data":{"name":"Ada"}}
{"op":"append","uri":"events","data":{"event_id":"evt-2","name":"signup"}}
EOF
```

## HTTP

`xdb serve` appends the `append` events of `POST /v1/events`. The server assigns `seq` and `_ts`, and ignores a record ID in the URI:

```bash
curl localhost:7777/v1/events -d '{"events":[
  {"cursor":"c1","op":"append","uri":"xdb:///events","data":{"event_id":"evt-3","name":"signup"}}
]}'
```

The server applies the events one by one, not in one transaction. Declare an `IdempotencyKey`, so that a client can send a failed request again without duplicates.

## Related Concepts

- [Schemas](schemas.md): Modes, field options, and the JSON format

- [Watch](watch.md): Change streams of strict and KV schemas

- [Analytics](analytics.md): Counts, aggregates, and rollups

- [Drivers](drivers.md): The optional `LogDriver` and `CompactDriver` capabilities

- [Ejectability](ejectability.md): The physical tables of each mode
