---
title: Migrations
description: Declarative schema diffs, single-namespace migration plans, safety gates, and SQL file export.
package: github.com/xdb-dev/xdb, github.com/xdb-dev/xdb/driver/sqlstore
---

# Migrations

Declare the target [schemas](schemas.md) of a [namespace](namespaces.md), diff them against the live store with `Store.Plan`, inspect the semantic changes and generated DDL, and apply the plan atomically with `Store.Apply`. Destructive changes stay blocked unless you pass `xdb.AllowDestructive` or `--allow-destructive`.

```mermaid
flowchart LR
  accTitle: Declarative migration workflow
  accDescr: Desired SchemaDefs and the stored _xdb_schemas catalog enter Store.Plan to produce an immutable Plan with Changes and SQL. Store.Apply checks the destructive gate and runs the DDL in one namespace transaction.
  Desired["Desired SchemaDefs / schemas/*.json"] --> PlanCall["Store.Plan(ctx, ns, desired...)"]
  Catalog["Stored _xdb_schemas"] --> PlanCall
  PlanCall --> PlanObj["xdb.Plan (Changes, SQL, HasDestructive)"]
  PlanObj --> Gate{"HasDestructive?"}
  Gate -->|No, or AllowDestructive| Apply["Store.Apply (atomic tx + cache reset)"]
  Gate -->|Yes, without flag| Block["xdb.ErrDestructiveMigration"]
```

## Planning and Applying in Go

`Store.Plan(ctx, ns, desired...)` compares `desired` against all schemas currently stored in namespace `ns` (`""` for the default namespace) without modifying storage. Any stored schema omitted from `desired` is planned as a `ChangeDropSchema` step.

```go
plan, _ := store.Plan(ctx, "",
	xdb.Schema("users",
		xdb.Field("email", xdb.String, xdb.Required, xdb.Unique),
		xdb.Field("full_name", xdb.String, xdb.Required, xdb.RenamedFrom("name")),
	),
	xdb.Schema("posts",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("status", xdb.String, xdb.Indexed, xdb.Default(xdb.StringVal("draft"))),
		xdb.Edge("author", "users", xdb.Single, xdb.Required),
	),
)

for c := range plan.Changes() {
	fmt.Println(c.Kind(), c.Schema(), c.Target(), c.Destructive(), c.Detail())
}
for _, stmt := range plan.SQL() {
	fmt.Println(stmt)
}

// Validate DDL without persisting changes.
_ = store.Apply(ctx, plan, xdb.DryRun)

// Apply safe changes (refuses destructive plans unless xdb.AllowDestructive is passed).
_ = store.Apply(ctx, plan)
```

When you only want to create or additively update one schema without listing every other schema in the namespace, call `store.Define(ctx, def)`. `Define` merges `def` with the namespace's existing schemas, runs `Plan`, and calls `Apply` without `AllowDestructive`.

## Semantic Change Classification

`xdb.DiffSchemas(current, desired)` computes deterministic `xdb.Change` steps sorted by schema name, then schema-level alterations, then fields in name order, then edges in name order, then rollups in name order. Every step marks `Destructive() bool` according to whether existing records can lose data or fail a new constraint:

| `ChangeKind` | Safe When | Destructive When |
| ------------ | --------- | ---------------- |
| `ChangeCreateSchema` (`"create_schema"`) | Always | Never |
| `ChangeDropSchema` (`"drop_schema"`) | Never | Always (drops table and all records) |
| `ChangeAlterSchema` (`"alter_schema"`) | `Description` changes | `Mode` changes (`strict` <-> `kv`). A change to or from `log`, or of the partition of a log, plans `drop_schema` and `create_schema`. |
| `ChangeAddField` (`"add_field"`) | Optional, or `Required` with a `Default` | `Required` with no `Default` |
| `ChangeDropField` (`"drop_field"`) | Never | Always (drops column and stored values) |
| `ChangeAlterField` (`"alter_field"`) | Relaxing `Required`, changing `Default` or `Description` | Changing `Kind`, or adding `Required` without a `Default` |
| `ChangeRenameField` (`"rename_field"`) | `RenamedFrom` matches a dropped field of the same `Kind` | Never |
| `ChangeAddIndex` (`"add_index"`) | Non-unique index (`Indexed` or `Index`) | Unique index (`Unique` or `IdempotencyKey`) on an existing schema |
| `ChangeDropIndex` (`"drop_index"`) | Always | Never |
| `ChangeAddEdge` (`"add_edge"`) | `Many` edge, or optional `Single` edge | `Required` `Single` edge |
| `ChangeDropEdge` (`"drop_edge"`) | Never | Always (drops links or FK column) |
| `ChangeAlterEdge` (`"alter_edge"`) | Relaxing `Required`, changing `Description` | Changing `Target`, `Cardinality`, or adding `Required` |
| `ChangeAddRollup` (`"add_rollup"`) | Always (creates the table and fills it from the records) | Never |
| `ChangeDropRollup` (`"drop_rollup"`) | Always (the table holds only derived data) | Never |

A changed [rollup](analytics.md), or a rollup that reads a changed field, plans as `drop_rollup` and `add_rollup`.

## Renaming Fields Without Data Loss

Removing field `name` and adding `full_name` normally produces a destructive `drop_field` plus `add_field`. Attach `xdb.RenamedFrom("name")` in Go (or `"renamed_from": "name"` in JSON) to emit a non-destructive `ChangeRenameField` (`ALTER TABLE ... RENAME COLUMN`):

```json
{
  "name": "users",
  "fields": {
    "email": { "type": "string", "required": true, "unique": true },
    "full_name": { "type": "string", "required": true, "renamed_from": "name" }
  }
}
```

A `RenamedFrom` hint applies when the new field does not exist yet, the old field exists in the current schema and is absent from the desired schema, and both fields share the exact same `Kind`. Once applied, you can remove `renamed_from` from the JSON file on a later commit without triggering any diff.

## SQL Execution and Dry Runs

On SQL backends (`MigrationDriver`), `plan.SQL()` contains the complete sequence of dialect DDL statements followed by `_xdb_schemas` catalog upserts (incrementing `revision` by 1 for each changed schema) or deletes:

- Dry runs: `store.Apply(ctx, plan, xdb.DryRun)` executes the planned DDL inside a real database transaction and rolls it back, catching data-dependent errors (such as duplicate rows blocking a new unique index) before production changes commit.
- Statement cache invalidation: committing a migration invalidates the namespace database's prepared statement cache in `sqlstore` and resets pooled `pgxpool` connections on Postgres so subsequent queries never use stale column metadata.
- Partitions: on SQLite and DuckDB, a plan names each partition table of a [log](logs.md). `Apply` returns `xdb.ErrConflict` when an append or a prune changed the partitions after the plan. Plan again.

## CLI Workflow and SQL Export

Keep declarative `*.json` files in a directory (default `schemas/`), inspect or export the SQL plan with `xdb schema diff`, and apply it with `xdb schema apply`:

```bash
# Preview changes and SQL against the store
xdb schema diff --dir schemas -o json

# Export a timestamped SQL file to migrations/<timestamp>_add_posts.sql
xdb schema diff --dir schemas --name add_posts --out migrations

# Dry-run and apply
xdb schema apply --dir schemas --dry-run
xdb schema apply --dir schemas
xdb schema apply --dir schemas --allow-destructive
```

## Related Concepts

- [Schemas](schemas.md): `SchemaDef`, modes, field options, and `ParseSchemaJSON`

- [Drivers](drivers.md): `MigrationDriver`, `Dialect.DDL`, and statement cache invalidation

- [Ejectability](ejectability.md): Inspecting the resulting SQLite and Postgres tables

- [Errors](errors.md): `xdb.ErrDestructiveMigration` (`DESTRUCTIVE_MIGRATION`)
