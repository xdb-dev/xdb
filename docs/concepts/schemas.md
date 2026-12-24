---
title: Schemas
description: Declarative schema definitions, strict, KV, and log modes, field constraints, and JSON files.
package: github.com/xdb-dev/xdb
---

# Schemas

An `xdb.SchemaDef` declares the validation mode, typed fields, and outgoing [edges](edges.md) for a collection of [records](records.md) in a [namespace](namespaces.md). SQL drivers compile each `SchemaDef` directly into relational tables, columns, foreign keys, and indexes.

## Validation Modes and Table Layouts

XDB supports three schema modes that map to SQL tables:

| Mode | Declared Fields & Single Edges | Arbitrary Attributes | SQL Physical Layout |
| ---- | ------------------------------ | -------------------- | ------------------- |
| `xdb.ModeStrict` (`"strict"`, default) | Allowed and type-checked | Rejected with `xdb.ErrSchemaViolation` | Typed column table `<schema>` |
| `xdb.ModeKV` (`"kv"`) | Rejected by `SchemaDef.Validate()` | Accepted (including dotted keys such as `ui.theme`) | Per-schema KV table `<schema>` (`id, attr, value, _version, _updated`) |
| `xdb.ModeLog` (`"log"`) | Fields allowed and type-checked; edges rejected | Rejected with `xdb.ErrSchemaViolation` | Append-only table `<schema>` (`seq, fields..., _ts`), or one table per period. See [Logs](logs.md). |

```mermaid
flowchart TD
  accTitle: How a SchemaDef maps to SQL tables
  accDescr: Strict schemas create a typed column table. KV schemas create a per-schema key-value table. Log schemas create an append-only table. Any schema with Many edges also creates a schema_edges table.
  Def["xdb.SchemaDef"] --> Mode{"Mode?"}
  Mode -->|ModeStrict| Col["Column table: id, fields..., edge_id..., _version, _updated"]
  Mode -->|ModeKV| KV["KV table: id, attr, value, _version, _updated"]
  Mode -->|ModeLog| Log["Log table: seq, fields..., _ts"]
  Def --> ManyCheck{"Declares Many edges?"}
  ManyCheck -->|Yes| Edges["Edge table: <schema>_edges"]
```

## Defining Schemas in Go

Construct an immutable `SchemaDef` with `xdb.Schema`, `xdb.Field`, and `xdb.Edge`. Every option is a concrete value:

```go
users := xdb.Schema("users",
	xdb.Description("Registered authors"),
	xdb.Field("email", xdb.String, xdb.Required, xdb.Unique),
	xdb.Field("name", xdb.String, xdb.Required),
)

posts := xdb.Schema("posts",
	xdb.ModeStrict,
	xdb.Field("title", xdb.String, xdb.Required),
	xdb.Field("status", xdb.String, xdb.Indexed, xdb.Default(xdb.StringVal("draft"))),
	xdb.Field("views", xdb.Int, xdb.Default(xdb.IntVal(0))),
	xdb.Edge("author", "users", xdb.Single, xdb.Required),
	xdb.Edge("tags", "tags", xdb.Many),
)

// KV schema for arbitrary per-user preferences.
prefs := xdb.Schema("prefs", xdb.ModeKV)

// Namespaced schema ("billing" namespace, "invoices" schema).
invoices := xdb.Schema("billing/invoices",
	xdb.Field("total", xdb.Int, xdb.Required),
)
```

### Field Options

| Option | Type | Behavior |
| ------ | ---- | -------- |
| `xdb.Required` | `RequiredFlag` | Mandatory on `Put` (after defaults apply); cannot be unset by `Patch` or `DeleteField` |
| `xdb.Indexed` | `IndexedFlag` | Creates a database index on the column for fast filtering and sorting |
| `xdb.Unique` | `UniqueFlag` | Enforces uniqueness across non-null values (`ErrUniqueViolation`) and implies `Indexed` |
| `xdb.Default(val)` | `Default` | Populates the field on `Put` when omitted or null; `val.Kind()` must match the field `Kind` |
| `xdb.RenamedFrom("old")` | `RenamedFrom` | Hints to [Store.Plan](migrations.md) to rename column `old` instead of dropping and adding |
| `xdb.Description("...")` | `Description` | Attaches human- and agent-readable documentation (stored in catalog and Postgres comments) |

### Schema Options

| Option | Modes | Behavior |
| ------ | ----- | -------- |
| `xdb.Index("name", "props.utm.source")` | strict, log | Creates a plain index over fields, `seq` and `_ts` of a log, and dot paths into `JSON` fields |
| `xdb.PartitionBy("_ts", xdb.Day)` | log | Splits the log into one table per hour, day, or month |
| `xdb.IdempotencyKey("event_id")` | log | Returns the stored record when an append repeats a key |

## Identifier and Validation Rules

`def.Validate()` checks every rule and joins all faults into one error matching `xdb.ErrInvalidArgument`:

- Plain SQL identifiers: schema, field, and edge names must match `[a-z][a-z0-9_]*` with a maximum length of 63 bytes.
- Reserved prefixes and names: names starting with `_` are reserved for system tables and columns (`_xdb_schemas`, `_xdb_events`, `_version`, `_updated`). The field name `id` is reserved for the primary key column. Schema names ending in `_edges` are reserved for edge tables.
- KV mode rules: a `ModeKV` schema cannot declare `fields` or `Single` edges. It can declare `Many` edges, which are stored in `<schema>_edges`.
- Log mode rules: a `ModeLog` schema cannot declare `Unique` fields, edges, or a field named `seq`. The table names `<schema>_seq` and `<schema>_<period>` belong to the log.
- Edge constraints: an edge name cannot collide with a field name. A `Single` edge `<edge>` stores its target ID in column `<edge>_id`, so it cannot collide with a field named `<edge>_id`. A `Single` edge cannot target `"*"`, and only a `Single` edge can be `Required`.

## Rollups

`xdb.Rollup(name, opts...)` declares a pre-aggregated table `<schema>_rollup_<name>` of a `ModeStrict` schema. [Analytics](analytics.md) covers its groups, metrics, and modes. In JSON, rollups are the `rollups` object of the schema.

## Declarative JSON Format

Schemas serialize cleanly to and from JSON for declarative `schemas/*.json` directories and the `_xdb_schemas` catalog. Use `xdb.ParseSchemaJSON(data)` to decode with unknown-field rejection and run `Validate()` in one step:

```json
{
  "name": "posts",
  "mode": "strict",
  "description": "Blog posts",
  "fields": {
    "title": { "type": "string", "required": true },
    "status": { "type": "string", "indexed": true, "default": "draft" },
    "views": { "type": "int", "default": 0 }
  },
  "edges": {
    "author": { "target": "users", "cardinality": "single", "required": true },
    "tags": { "target": "tags", "cardinality": "many" }
  }
}
```

When `mode` is omitted in JSON, `ParseSchemaJSON` defaults to `"strict"`. When edge `cardinality` is omitted, it defaults to `"many"`. The optional keys `indexes`, `partition`, and `idempotency_key` declare the schema options, as [Logs](logs.md) shows.

## Registering and Inspecting Schemas

For single-schema additive setup in Go, call `store.Define(ctx, def)`. `Define` plans `def` alongside existing schemas in its namespace and refuses destructive changes with `xdb.ErrDestructiveMigration`. For multi-schema diffs and controlled destructive updates, use `store.Plan` and `store.Apply` as covered in [Migrations](migrations.md).

```go
_ = store.Define(ctx, users)
_ = store.Define(ctx, posts)

def, _ := store.GetSchema(ctx, "posts")
all, _ := store.ListSchemas(ctx, "")
```

In the CLI:

```bash
xdb schemas create posts --file schemas/posts.json
xdb schemas create prefs --mode kv
xdb schemas get posts
xdb schemas ls
xdb schemas rm prefs
```

## Related Concepts

- [Types](types.md): Field kinds and default value encodings

- [Edges](edges.md): `Single`, `Many`, and polymorphic `"*"` edge declarations

- [Logs](logs.md): Append-only schemas

- [Migrations](migrations.md): `Store.Plan`, `Store.Apply`, and `xdb schema diff` / `apply`

- [Analytics](analytics.md): Aggregates and rollup tables

- [Ejectability](ejectability.md): Exact DDL produced for strict and KV schemas
