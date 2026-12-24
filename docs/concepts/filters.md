---
title: Filters
description: JSON query filters, typed Go predicate constructors, SQL NULL semantics, and SQL pushdown.
package: github.com/xdb-dev/xdb, github.com/xdb-dev/xdb/driver/sqlstore
---

# Filters

An `xdb.Filter` selects records, links, or events in `Store.List`, `Store.Scan`, `Store.Count`, `Store.Aggregate`, `Store.Neighbors`, `Store.Backlinks`, `Store.Watch`, and the `List` and `Scan` methods of `Collection`. Build a filter from JSON (`xdb.ParseFilter`, `xdb.FilterJSON`, or CLI `--filter`) or from typed Go constructors (`xdb.Eq`, `xdb.Gte`, `xdb.And`).

```mermaid
flowchart LR
  accTitle: Filter resolution and execution
  accDescr: Store.List parses FilterJSON options, AND-combines them with Go Filter options, and passes one Filter to the driver. Column tables compile the filter to SQL WHERE clauses; KV tables and edge properties run Filter.Match in memory.
  JSON["xdb.FilterJSON / --filter"] --> Resolve["Store combines with xdb.And"]
  GoAST["xdb.Eq / xdb.Or / xdb.Not"] --> Resolve
  Resolve --> ColSQL["Column table: parameterized SQL WHERE"]
  Resolve --> Mem["KV table / edge props: Filter.Match(rec)"]
```

## JSON Query Syntax

`xdb.ParseFilter(data)` and the CLI `--filter` flag accept structured JSON objects:

```json
{"status": "published"}
{"views": {"gte": 100, "lt": 5000}}
{"status": {"in": ["published", "featured"]}, "subtitle": {"is_null": false}}
{"$or": [{"author": "u-1"}, {"title": {"contains": "SQL"}}]}
{"$not": {"status": "draft"}}
{"props.utm_source": "hn"}
```

Parsing rules:

- Scalar shorthand: `{"status": "published"}` expands to `{"status": {"eq": "published"}}`.
- Implicit conjunction: multiple keys in one object and multiple operators on one field combine with `$and` in sorted key order.
- Combinators: `$and` and `$or` take arrays of filter objects. `$not` takes a single filter object.
- Numbers: numbers without a fractional part or exponent parse as `xdb.Int`; other numbers parse as `xdb.Float`.
- Null checks: passing literal `null` to a comparison operator is rejected with `xdb.ErrInvalidFilter`. Test absence or null with `{"is_null": true}` or `{"is_null": false}`.

## Operators and Go Constructors

Every `xdb.Filter` implements `xdb.ListOption` and `xdb.WatchOption` directly. See [Watch](watch.md) for how a filter reads an event. Passing multiple `Filter` or `FilterJSON` options to one query combines them with `xdb.And`.

| `FilterOp` | JSON Form | Go Constructor | Operand Rule |
| ---------- | --------- | -------------- | ------------ |
| `xdb.OpEq` (`"eq"`) | `{"f": {"eq": v}}` or `{"f": v}` | `xdb.Eq(field, val)` | String, number, bool, bytes, or time |
| `xdb.OpNe` (`"ne"`) | `{"f": {"ne": v}}` | `xdb.Ne(field, val)` | String, number, bool, bytes, or time |
| `xdb.OpGt` (`"gt"`) | `{"f": {"gt": v}}` | `xdb.Gt(field, val)` | String, number, bool, bytes, or time |
| `xdb.OpGte` (`"gte"`) | `{"f": {"gte": v}}` | `xdb.Gte(field, val)` | String, number, bool, bytes, or time |
| `xdb.OpLt` (`"lt"`) | `{"f": {"lt": v}}` | `xdb.Lt(field, val)` | String, number, bool, bytes, or time |
| `xdb.OpLte` (`"lte"`) | `{"f": {"lte": v}}` | `xdb.Lte(field, val)` | String, number, bool, bytes, or time |
| `xdb.OpIn` (`"in"`) | `{"f": {"in": [v1, v2]}}` | `xdb.In(field, vals...)` | List of scalar values |
| `xdb.OpContains` (`"contains"`) | `{"f": {"contains": "s"}}` | `xdb.Contains(field, substr)` | String only (case-sensitive) |
| `xdb.OpIContains` (`"icontains"`) | `{"f": {"icontains": "s"}}` | `xdb.IContains(field, substr)` | String only (case-insensitive) |
| `xdb.OpStartsWith` (`"starts_with"`) | `{"f": {"starts_with": "s"}}` | `xdb.StartsWith(field, prefix)` | String only (case-sensitive) |
| `xdb.OpEndsWith` (`"ends_with"`) | `{"f": {"ends_with": "s"}}` | `xdb.EndsWith(field, suffix)` | String only (case-sensitive) |
| `xdb.OpIsNull` (`"is_null"`) | `{"f": {"is_null": true}}` | `xdb.IsNull(field, null)` | Bool (`true` or `false`) |

Logical combinators in Go:

- `xdb.And(filters...)`: matches when all terms match (`And()` with zero terms matches every record).
- `xdb.Or(filters...)`: matches when any term matches (`Or()` with zero terms matches no record).
- `xdb.Not(filter)`: negates `filter` under three-valued logic.

If an unsupported Go type is passed to a constructor such as `xdb.Eq`, the constructor captures the error on `f.Err()` and `Store.List` or `f.MarshalJSON()` returns it wrapped in `xdb.ErrInvalidFilter`.

```go
page, _ := store.List(ctx, "posts",
	xdb.Eq("status", "published"),
	xdb.Or(
		xdb.Gte("views", 100),
		xdb.Contains("title", "SQLite"),
	),
	xdb.Not(xdb.IsNull("author", true)),
	xdb.OrderBy{"-views", "id"},
	xdb.Limit(20),
)
```

## JSON Paths

A dotted field reads a value inside a `JSON` field. `props.utm.source` reads the key `source` of the object `utm` in the field `props`:

```go
page, _ := store.List(ctx, "views",
	xdb.Eq("props.utm.source", "hn"),
	xdb.Gt("props.cart.total", 10),
)
```

- Each segment after the field matches `[a-zA-Z0-9_-]+` and names an object key. A path does not index arrays. Any other path returns `xdb.ErrInvalidFilter`.
- A missing key and a JSON `null` are null, and the NULL rules below apply.
- A value compares with an operand of its own JSON type: string, number, or bool. JSON has one number type, so `1` equals `1.0`. A value of another type matches only `ne`.
- On a KV schema, an attribute whose name is the whole dotted field, such as `ui.theme`, comes first.

SQLite compiles a path to `json_extract(props, '$.utm.source')`, and Postgres compiles it to `props#>>'{utm,source}'` with byte-order collation, or to a cast of that text for a number or bool. DuckDB compiles it to `json_extract_string` and reads a number as `DOUBLE`, so an integer beyond 2^53 compares as the nearest `DOUBLE`. On SQLite and Postgres, an index on the same expression serves the filter.

## Evaluation and SQL NULL Semantics

In-memory evaluation (`filter.Match(rec)`) and SQL compilation (`sqlstore`) share identical semantics:

1. Three-valued NULL logic: comparing a missing or null attribute with `eq`, `ne`, `gt`, `gte`, `lt`, `lte`, `in`, `contains`, `icontains`, `starts_with`, or `ends_with` yields `unknown`. `$not` of `unknown` stays `unknown`, and only `true` selects a record. As a result, `xdb.Ne("status", "draft")` and `xdb.Not(xdb.Eq("status", "draft"))` do not match records where `status` is unset; use `xdb.IsNull("status", true)` to match unset fields.
2. Literal string matching: `contains`, `starts_with`, and `ends_with` compare exact bytes (case-sensitive) and `icontains` compares case-insensitively; all four treat `%` and `_` as plain characters. SQLite compiles them to `instr` and `substr`, and Postgres compiles them to `strpos`, `left`, and `right` instead of `LIKE`.
3. Cross-kind coercion: `Int` and `Float` operands compare numerically, and a `String` operand formatted as RFC 3339 compares against `Time` fields.
4. System metadata fields: `id`, `_version`, and `_updated` are queryable and sortable on every schema.

## SQL Pushdown vs In-Memory Matching

- Strict column tables (`ModeStrict`): every field resolves to its typed SQL column (`id`, declared fields, `<edge>_id` for `Single` edges, `_version`, `_updated`), or to a path inside its `JSON` column. Referencing an undeclared field returns `xdb.ErrInvalidFilter`.
- KV tables (`ModeKV`) and unhydrated edge links: `sqlstore` evaluates `Filter.Match` in memory and sorts stably with `id ASC` as the tiebreaker.

In the CLI:

```bash
xdb ls posts --filter '{"status":"published","views":{"gte":100}}' --order -views --limit 10
xdb links posts/p-1 tags --include-records --filter '{"label":{"starts_with":"G"}}'
```

## Related Concepts

- [Types](types.md): Value kinds and time formatting

- [Schemas](schemas.md): Indexed fields, strict mode, and KV mode

- [Analytics](analytics.md): Filters on counts and aggregates

- [Stores](stores.md): `ListOptions`, `OrderBy`, `Limit`, `Offset`, and `Page[T]`

- [Drivers](drivers.md): Dialect expressions in `sqlstore`
