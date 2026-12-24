---
title: Analytics
description: Counts, grouped aggregates, time buckets, JSON path fields, and pre-aggregated rollup tables.
package: github.com/xdb-dev/xdb, github.com/xdb-dev/xdb/driver/sqlstore
---

# Analytics

`Store.Count` counts records. `Store.Aggregate` groups records and computes metrics. A `Rollup` on a [schema](schemas.md) keeps a small pre-aggregated table, and `Aggregate` reads it when it can answer the query. No daemon runs: SQL backends do the work inside the query and inside each write transaction.

```mermaid
flowchart LR
  accTitle: How an aggregate runs
  accDescr: Store.Aggregate checks the query against the schema. A driver with AggregateDriver runs it in SQL, on a matching rollup table or on the records. Any other driver lists the records and the store groups them in memory.
  Agg["Store.Aggregate"] --> Check["Check fields and aliases"]
  Check --> Cap{"AggregateDriver?"}
  Cap -->|No| Mem["AggOptions.Evaluate over ListRecords"]
  Cap -->|Yes| Match{"Rollup matches?"}
  Match -->|Yes| Roll["GROUP BY on schema_rollup_name"]
  Match -->|No| Rec["GROUP BY on the records"]
```

## Count

`Count` takes the same filters as `List`. It ignores ordering and paging options.

```go
n, err := store.Count(ctx, "views", xdb.Eq("props.utm_source", "hn"))

views := xdb.Collection[View](store, "views")
n, err = views.Count(ctx, xdb.Gte("at", since))
```

## Aggregate

```go
rows, err := store.Aggregate(ctx, "views",
	xdb.Gte("at", since),
	xdb.GroupBy(
		xdb.Bucket("at", xdb.BucketDay),
		xdb.Group("props.utm_source", "source"),
	),
	xdb.Metrics(
		xdb.CountAll("views"),
		xdb.CountDistinct("session_id", "uniques"),
		xdb.Avg("duration_ms", "avg_ms"),
	),
	xdb.OrderBy{"-views"},
	xdb.Limit(50),
)
for _, row := range rows {
	source, _ := row.Get("source")
	views, _ := row.Get("views")
	fmt.Println(source, views)
}
```

| Option | Effect |
| ------ | ------ |
| `xdb.Filter`, `xdb.FilterJSON` | Selects the records. Several filters combine with `xdb.And` |
| `xdb.GroupBy(specs...)` | Returns one `Row` per distinct key. Without it, the result is one `Row` |
| `xdb.Metrics(specs...)` | Computes metrics for each group |
| `xdb.OrderBy{"-views"}` | Sorts by group and metric aliases. Ties sort by the group keys, with null first |
| `xdb.Limit(50)` | Keeps the first rows |

### Groups

| Constructor | Key | Default Alias |
| ----------- | --- | ------------- |
| `xdb.Group(field, alias...)` | The value of a field, a `Single` edge, a system field, or a JSON path | `field` |
| `xdb.Bucket(field, interval, alias...)` | The start of the UTC interval that holds a `Time` field | The interval name, such as `day` |

The intervals are `BucketMinute`, `BucketHour`, `BucketDay`, `BucketWeek`, and `BucketMonth`. A week starts on Monday. Records without a value form one group with a null key.

### Metrics

| Constructor | Reads | Result Kind |
| ----------- | ----- | ----------- |
| `xdb.CountAll(alias)` | Every record | `Int` |
| `xdb.CountDistinct(field, alias)` | Any field | `Int` |
| `xdb.Sum(field, alias)` | `Int`, `Float`, or JSON numbers | The kind of the field, or `Float` for a JSON path |
| `xdb.Avg(field, alias)` | `Int`, `Float`, or JSON numbers | `Float` |
| `xdb.Min(field, alias)`, `xdb.Max(field, alias)` | `String`, `Int`, `Float`, `Time`, or JSON numbers | The kind of the field, or `Float` for a JSON path |

Metrics skip null values. A `Sum`, `Avg`, `Min`, or `Max` of no values is null.

A dotted field such as `props.utm_source` reads a path inside a `JSON` field. [Filters](filters.md) describe the path rules.

An unknown field, a wrong kind, or a repeated alias returns `xdb.ErrInvalidArgument`. KV schemas have no typed columns, so they aggregate in memory.

## Rollups

A rollup is a table that a strict schema or a [log](logs.md) keeps next to its records:

```go
views := xdb.Schema("views",
	xdb.Field("path", xdb.String),
	xdb.Field("duration_ms", xdb.Int),
	xdb.Field("at", xdb.Time, xdb.Indexed),
	xdb.Rollup("daily",
		xdb.RollupOnWrite,
		xdb.Bucket("at", xdb.BucketDay),
		xdb.Group("path"),
		xdb.Metrics(xdb.CountAll("views"), xdb.Sum("duration_ms", "ms")),
	),
)
```

The JSON form of the same rollup:

```json
{
  "rollups": {
    "daily": {
      "mode": "on_write",
      "groups": [{ "field": "at", "bucket": "day" }, { "field": "path" }],
      "metrics": [{ "op": "count", "as": "views" }, { "op": "sum", "field": "duration_ms", "as": "ms" }]
    }
  }
}
```

The table is `views_rollup_daily`, with the columns `day`, `path`, `views`, and `ms`. Any SQL client can read it.

Rules:

- A rollup needs at least one group and one metric.
- Only `CountAll`, `Sum`, `Min`, and `Max` combine across writes, so a rollup rejects `Avg` and `CountDistinct`. Store a sum and a count to compute an average.
- Each alias names a column, so it must match `[a-z][a-z0-9_]*`. A group on a JSON path needs an alias.
- The name `edges` is reserved, and `<schema>_rollup_<name>` has a maximum length of 59 bytes.

### Modes

| Mode | Table Contents | Read by `Aggregate` |
| ---- | -------------- | ------------------- |
| `xdb.RollupOnWrite` (`"on_write"`, default) | Updated in each write transaction | Yes |
| `xdb.RollupOnCompact` (`"on_compact"`) | Created empty. `Store.Compact` computes it from the records of a [log](logs.md) | No |

`Aggregate` does not read an `on_compact` rollup, because it lags behind the records. Query its table with SQL, such as through `Driver.DB` of `driver/duckdb`. No operation fills an `on_compact` rollup of a strict schema.

### Write Cost

A new record costs one lookup and one `INSERT ... ON CONFLICT DO UPDATE` (`MERGE INTO` on DuckDB) per rollup. A change or delete of a stored record also computes its old group again from the records, because a minimum or maximum cannot be reversed. Index the first group field of a rollup when records change often.

An append to a [log](logs.md) costs one upsert per rollup, because its records are always new. A prune with only a `BeforeTime` cutoff that starts a `_ts` bucket of the rollup deletes the old rollup rows. Any other prune that removes records computes the rollup again from all the records that are left.

On Postgres, writers of a schema with an `on_write` rollup take a transactional advisory lock, so they run one at a time. SQLite and DuckDB have one writer already.

### When Aggregate Reads a Rollup

`Aggregate` reads an `on_write` rollup when all of these are true:

- Each group of the query is a group of the rollup, with the same interval.
- Each metric of the query is a metric of the rollup. Aliases can differ.
- Each filter is on a group field that is not a JSON path. On a bucket field, only `is_null`, and `gte` and `lt` with a time that starts a bucket, can use the rollup.

Any other query reads the records. The rows are the same.

### Migrations

Adding a rollup creates the table and fills it from the stored records. Changing a rollup, or a field that it reads, drops the table and builds it again. A rollup holds only derived data, so these steps are never destructive. [Migrations](migrations.md) list the change kinds.

## CLI

```bash
xdb count views --filter '{"props.utm_source":"hn"}'

xdb agg views \
  --group 'day:at,path,source:props.utm_source' \
  --metric 'views:count,uniques:count_distinct(session_id),avg_ms:avg(duration_ms)' \
  --order -views --limit 50
```

A `--group` item is `field`, `alias:field`, or `interval:field`. A `--metric` item is `count` or `op(field)`, with an optional `alias:` before it. Run `xdb describe aggregates` for every form.

## Related Concepts

- [Filters](filters.md): Operators and JSON paths

- [Schemas](schemas.md): Fields, edges, and rollup declarations

- [Logs](logs.md): Append-only records with `seq` and `_ts`

- [Migrations](migrations.md): `add_rollup` and `drop_rollup`

- [Drivers](drivers.md): `AggregateDriver` and the SQL engine
