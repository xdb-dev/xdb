---
title: Ejectability
description: Clean relational tables, foreign keys, and indexes that remain standard SQLite or Postgres databases without XDB.
package: github.com/xdb-dev/xdb/driver/sqlstore, github.com/xdb-dev/xdb/driver/sqlite, github.com/xdb-dev/xdb/driver/postgres
---

# Ejectability

XDB stores application data in plain relational tables. Each [namespace](namespaces.md) is a standard SQLite `.db` file or Postgres database with unprefixed table names, native column types, foreign keys, and indexes. Query the database directly from `sqlite3`, `psql`, DuckDB, an ORM, or a BI tool, or drop XDB's metadata tables and keep the schema and data as-is.

```mermaid
flowchart LR
  accTitle: Ejecting an XDB namespace database to plain SQL
  accDescr: A namespace database holds user tables (users, posts, posts_edges, prefs) and the metadata tables (_xdb_schemas and _xdb_events). Dropping the _xdb_* tables leaves an ordinary relational database with all rows, indexes, and foreign keys intact.
  subgraph DB["Namespace DB (main.db or Postgres main)"]
    AppTables["users, posts, posts_edges, prefs"]
    MetaTables["_xdb_schemas, _xdb_events"]
  end
  MetaTables -->|"DROP TABLE"| Clean["Plain SQLite / Postgres DB"]
  AppTables --> Clean
```

## Physical Table Layout

`driver/sqlstore` and `driver/postgres` produce identical logical schemas across SQLite (`STRICT` tables) and Postgres:

### 1. Strict Column Tables (`ModeStrict`)

A strict [schema](schemas.md) named `posts` creates a table named `posts`:

- `id`: primary key (`TEXT NOT NULL PRIMARY KEY` on SQLite; `TEXT COLLATE "C" PRIMARY KEY` on Postgres so byte order matches Go string order).
- Declared fields: one native typed column per `Field` ([Types](types.md)), with `NOT NULL` for `Required` fields, `DEFAULT` literals for `Default` values, and B-tree indexes (`UNIQUE` or plain) for `Unique` and `Indexed` fields.
- Single edges: one `<edge>_id` column per `Single` [edge](edges.md) (for example `author_id`), indexed automatically and constrained by a `FOREIGN KEY` referencing `<target>(id)`.
- System columns: `_version` (`INTEGER` / `BIGINT NOT NULL DEFAULT 1`) and `_updated` (`TEXT` UTC RFC 3339 nano / `TIMESTAMPTZ NOT NULL`).

### 2. Key-Value Tables (`ModeKV`)

A KV schema (`ModeKV`, such as `prefs`) creates a compact key-value table (`WITHOUT ROWID` on SQLite):

```sql
CREATE TABLE prefs (
  id TEXT NOT NULL,
  attr TEXT NOT NULL,
  value TEXT NOT NULL CHECK (json_valid(value)), -- JSONB on Postgres
  _version INTEGER NOT NULL DEFAULT 1,
  _updated TEXT NOT NULL,
  PRIMARY KEY (id, attr)
) STRICT, WITHOUT ROWID;
```

### 3. Log Tables (`ModeLog`)

A [log](logs.md) named `events` creates a table with the declared fields, `seq` as its key, and `_ts`. With `xdb.PartitionBy`, each period has its own table, such as `events_2026_12_23`. On SQLite and DuckDB, `events` is then a view over these tables. On Postgres, it is a native partitioned table:

```sql
CREATE SEQUENCE events_seq;
CREATE TABLE events (
  seq BIGINT NOT NULL DEFAULT nextval('events_seq'),
  name TEXT COLLATE "C" NOT NULL,
  _ts TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (_ts, seq)
) PARTITION BY RANGE (_ts);
```

### 4. Many-Edge Tables (`<schema>_edges`)

When a schema declares one or more `Many` edges (`sqlstore.HasEdgesTable(def) == true`), XDB creates `<schema>_edges` with a forward primary key `(src, rel, dst)` and a reverse index on `(rel, dst)` for fast `Backlinks`:

```sql
CREATE TABLE posts_edges (
  src TEXT NOT NULL,
  rel TEXT NOT NULL,
  dst TEXT NOT NULL,
  props TEXT CHECK (json_valid(props)), -- JSONB on Postgres
  _updated TEXT NOT NULL,
  PRIMARY KEY (src, rel, dst)
) STRICT, WITHOUT ROWID;

CREATE INDEX "posts_edges.rel_dst_idx" ON posts_edges (rel, dst);
```

For a typed `Many` edge (`target: "tags"`), `dst` stores the bare target ID (`"go"`). For a polymorphic `"*"` edge, `dst` stores `"schema/id"` within the same namespace or `"xdb://ns/schema/id"` across namespaces.

## Querying Directly and Ejecting

Only the `_xdb_` tables in a namespace database belong to XDB:

- `_xdb_schemas`: stores `(name, revision, def)` JSON definitions.
- `_xdb_events`: stores `(seq, op, uri, version, data, ts)` rows for [Watch](watch.md) (plus `txid XID8` on Postgres).
- `_xdb_log_seq` and `_xdb_partitions` (SQLite and DuckDB, after the first log) or `_xdb_logs` (Postgres): store the position and the partitions of each log.

To eject completely from XDB, close the store and drop those tables:

```sql
DROP TABLE _xdb_schemas;
DROP TABLE _xdb_events;
DROP TABLE IF EXISTS _xdb_log_seq;    -- SQLite, DuckDB
DROP TABLE IF EXISTS _xdb_partitions; -- SQLite, DuckDB
DROP TABLE IF EXISTS _xdb_logs;       -- Postgres
```

Every record, relationship, foreign key, and index continues working in standard SQL:

```sql
-- Join a Single edge via its <edge>_id foreign key column
SELECT p.id, p.title, u.name AS author_name
FROM posts p
JOIN users u ON u.id = p.author_id
WHERE p.status = 'published'
ORDER BY p.id;

-- Join a Many edge via <schema>_edges
SELECT p.title, t.label
FROM posts p
JOIN posts_edges e ON e.src = p.id AND e.rel = 'tags'
JOIN tags t ON t.id = e.dst
ORDER BY p.id, t.label;

-- Read attributes from a KV table
SELECT attr, value
FROM prefs
WHERE id = 'u-1'
ORDER BY attr;
```

You can also export dialect DDL directly to `.sql` files at any time with `xdb schema diff --name <slug> --out migrations`.

## Related Concepts

- [Schemas](schemas.md): How identifier rules guarantee clean SQL table and column names

- [Types](types.md): SQLite `STRICT` and Postgres native column mappings

- [Edges](edges.md): `<edge>_id` foreign keys and `<schema>_edges` tables

- [Migrations](migrations.md): Generating and exporting `.sql` migration files
