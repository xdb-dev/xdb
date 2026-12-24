# XDB

XDB stores typed records, key-value (KV) attributes, and graph edges under one schema and one URI grammar (`xdb://[ns/]schema[/id][#attr]`). Use the same verbs in Go and in the `xdb` CLI directly against SQLite or Postgres. Both drivers write plain SQL tables with one database per namespace, and `xdb.Driver` plugs in any other backend.

Read the guides at [xdb.dev](https://xdb.dev) and the concept reference in [docs/concepts/README.md](docs/concepts/README.md).

## How XDB Maps Data to SQL

Each namespace maps to its own database: `<dir>/<ns>.db` on SQLite (`main.db` for the default namespace) and one database per namespace on Postgres (`main` by default). You can also open a single `.db` file, `:memory:`, or a single Postgres database DSN in single-namespace mode.

Inside each namespace database, XDB writes plain relational tables with unprefixed names:

- Strict schema (`xdb.ModeStrict`, default): a table `<schema>` with typed columns, indexes, unique constraints, `_version`, `_updated`, and `<edge>_id` foreign-key columns for `xdb.Single` edges.
- KV schema (`xdb.ModeKV`): a key-value table `<schema>` (`id`, `attr`, `value`, `_version`, `_updated`) for arbitrary attributes such as per-user preferences.
- Many and polymorphic (`*`) edges: an edge table `<schema>_edges` (`src`, `rel`, `dst`, `props`) supporting link properties, inbound backlinks, and cycle-safe multi-hop `Walk`.
- Change stream (`Watch`): an `_xdb_events` table with stateless cursors (`seq` on SQLite, `pg_snapshot` on Postgres).

Standard SQL tools can query every table directly. If you outgrow XDB, keep the database and eject cleanly.

## URI Grammar

Every resource has one URI shape:

```
Full form:       xdb://[ns]/schema[/id][#attr]
Default-ns path: schema[/id][#attr]
```

| Resource  | Default namespace                     | Named namespace                    |
| --------- | ------------------------------------- | ---------------------------------- |
| Namespace | `(default)`                           | `xdb://billing`                    |
| Schema    | `xdb:///posts` or `posts`             | `xdb://billing/invoices`           |
| Record    | `xdb:///posts/p-1` or `posts/p-1`     | `xdb://billing/invoices/i-1`       |
| Attribute | `xdb:///prefs/u-1#theme` or `prefs/u-1#theme` | `xdb://billing/invoices/i-1#total` |

## Value Types

| Type     | Go `xdb.Kind` | SQLite    | Postgres           | JSON Wire Format      |
| -------- | ------------- | --------- | ------------------ | --------------------- |
| `string` | `xdb.String`  | `TEXT`    | `TEXT`             | `"hello"`             |
| `int`    | `xdb.Int`     | `INTEGER` | `BIGINT`           | `42`                  |
| `float`  | `xdb.Float`   | `REAL`    | `DOUBLE PRECISION` | `3.14`                |
| `bool`   | `xdb.Bool`    | `INTEGER` | `BOOLEAN`          | `true`                |
| `bytes`  | `xdb.Bytes`   | `BLOB`    | `BYTEA`            | base64 string         |
| `time`   | `xdb.Time`    | `TEXT`    | `TIMESTAMPTZ`      | RFC 3339 UTC string   |
| `json`   | `xdb.JSON`    | `TEXT`    | `JSONB`            | any JSON document     |

## Go Quickstart

Add the core module and the driver module you want to open:

```bash
go get github.com/xdb-dev/xdb
go get github.com/xdb-dev/xdb/driver/sqlite
```

```go
package main

import (
	"context"
	"fmt"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlite"
)

type Post struct {
	ID     string `xdb:"_id"`
	Title  string `xdb:"title"`
	Status string `xdb:"status"`
	Author string `xdb:"author"`
}

func main() {
	ctx := context.Background()

	drv, _ := sqlite.Open("./data")
	st, _ := xdb.Open(drv)
	defer st.Close()

	plan, _ := st.Plan(ctx, "",
		xdb.Schema("users",
			xdb.Field("name", xdb.String, xdb.Required),
		),
		xdb.Schema("tags",
			xdb.Field("label", xdb.String, xdb.Required),
		),
		xdb.Schema("posts",
			xdb.Field("title", xdb.String, xdb.Required),
			xdb.Field("status", xdb.String, xdb.Indexed, xdb.Default(xdb.StringVal("draft"))),
			xdb.Edge("author", "users", xdb.Single, xdb.Required),
			xdb.Edge("tags", "tags"),
		),
		xdb.Schema("prefs", xdb.ModeKV),
	)
	_ = st.Apply(ctx, plan)

	user, _ := xdb.NewRecord("xdb:///users/u-1", xdb.Attr("name", "Ada"))
	_, _ = st.Put(ctx, user)

	tag, _ := xdb.NewRecord("xdb:///tags/go", xdb.Attr("label", "Go"))
	_, _ = st.Put(ctx, tag)

	posts := xdb.Collection[Post](st, "xdb:///posts")
	_, _ = posts.Put(ctx, "p-1", Post{
		Title:  "Plain tables",
		Status: "published",
		Author: "u-1",
	})

	_ = st.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/go",
		xdb.Props{xdb.Attr("pinned", true)},
	)

	prefs, _ := xdb.NewRecord("xdb:///prefs/u-1", xdb.Attr("theme", "dark"))
	_, _ = st.Put(ctx, prefs)

	page, _ := posts.List(ctx, xdb.Eq("status", "published"))
	for item := range page.All() {
		fmt.Println(item.Value().ID, item.Value().Title)
	}
}
```

Swap `sqlite.Open("./data")` for `postgres.Open("postgres://localhost:5432")` from `github.com/xdb-dev/xdb/driver/postgres` and the rest of the program stays identical.

## Direct CLI Quickstart

Install the `xdb` binary:

```bash
go install github.com/xdb-dev/xdb/cmd/xdb@latest
```

`xdb` opens the store directly on every command. By default it uses `~/.xdb/data` (one SQLite file per namespace). Pass `--store` or set `XDB_STORE` to select another store:

| `--store` | Store |
| --------- | ----- |
| `<dir>` or `<file.db>` | SQLite directory or file |
| `duckdb://<dir\|file.duckdb>` or `<file.duckdb>` | DuckDB directory or file |
| `postgres://...` | Postgres server or database |

A directory that has `.duckdb` files and no `.db` files opens as a DuckDB store without the scheme. DuckDB stores need an `xdb` binary built with CGO. See [Drivers](docs/concepts/drivers.md#duckdb-stores-in-the-cli).

```bash
# Create strict schemas with edges and a KV schema
xdb schemas create users --json '{"fields":{"name":{"type":"string","required":true}}}'
xdb schemas create tags  --json '{"fields":{"label":{"type":"string","required":true}}}'
xdb schemas create posts --json '{
  "fields": {
    "title":  {"type": "string", "required": true},
    "status": {"type": "string", "indexed": true, "default": "draft"},
    "views":  {"type": "int"}
  },
  "edges": {
    "author": {"target": "users", "cardinality": "single", "required": true},
    "tags":   {"target": "tags"}
  }
}'
xdb schemas create prefs --mode kv

# Write records and KV preferences
xdb put users/u-1 --json '{"name":"Ada"}'
xdb put tags/go   --json '{"label":"Go"}'
xdb put posts/p-1 --json '{"title":"Plain tables","status":"published","views":120,"author":"u-1"}'
xdb put prefs/u-1 --json '{"theme":"dark","editor.tab_size":2}'

# Link records along a many edge
xdb link posts/p-1 tags tags/go --json '{"pinned":true}'

# Read a record with its single edge hydrated, or read one attribute
xdb get posts/p-1 --expand author
xdb get prefs/u-1#theme

# Query with JSON filters, inspect links, and introspect the CLI or live schemas
xdb ls posts --filter '{"status":"published","views":{"gte":100}}' --order -views
xdb links posts/p-1 tags --include-records
xdb describe
xdb describe filters
xdb describe --uri posts
```

Output defaults to a table on a terminal and JSON on a pipe. Pass `-o json`, `-o ndjson`, or `-o table` to set the format explicitly. Every error prints one structured JSON object (`code`, `message`, `uri`, `hint`) on stderr.

### CLI Commands

| Command              | Purpose                                                             |
| -------------------- | ------------------------------------------------------------------- |
| `xdb schema diff`    | Plan declarative schema changes from `schemas/*.json`               |
| `xdb schema apply`   | Apply declarative schema changes (`--dry-run`, `--allow-destructive`) |
| `xdb schemas create` | Create one schema (`--mode strict` or `--mode kv`)                  |
| `xdb schemas get`    | Print one schema definition                                         |
| `xdb schemas ls`     | List schemas in a namespace                                         |
| `xdb schemas rm`     | Delete a schema and its data                                        |
| `xdb namespaces ls`  | List namespaces in the store                                        |
| `xdb get`            | Read one or more records (`--expand edge`) or a single attribute (`uri#attr`) |
| `xdb ls`             | List namespaces, schemas, or records (`--filter`, `--order`, `--expand`, `--limit`, `--after`) |
| `xdb scan`           | Stream every matching record as NDJSON (`--filter`, `--order`, `--limit`, `--after`) |
| `xdb count`          | Count the records that match `--filter`                                             |
| `xdb agg`            | Group records and compute metrics (`--group`, `--metric`)                           |
| `xdb put`            | Create or replace a record (`--if-version N`)                       |
| `xdb patch`          | Update present attributes; `null` unsets an attribute               |
| `xdb rm`             | Delete a record or single attribute (`uri#attr`)                    |
| `xdb link`           | Create or update a directed edge with optional JSON properties      |
| `xdb unlink`         | Remove a directed edge                                              |
| `xdb links`          | List outbound links or inbound backlinks (`--in`, `--include-records`) |
| `xdb walk`           | Traverse an edge across multiple hops (`--depth N`)                 |
| `xdb watch`          | Stream NDJSON change events from a stateless cursor (`--since`, `--filter`, `--include-logs`) |
| `xdb batch`          | Execute NDJSON `put`, `patch`, `append`, `delete`, `link`, `unlink` atomically |
| `xdb describe`       | Inspect commands, types, filters, errors, batch ops, or a live schema |

## Repository Layout

The repository splits into five Go modules so domain code stays dependency-free and applications import only the database driver they use:

| Module / Package                         | Role                                                                                   |
| ---------------------------------------- | -------------------------------------------------------------------------------------- |
| `github.com/xdb-dev/xdb`                 | Stdlib-only core: `URI`, `Value`, `Record`, `SchemaDef`, `Filter`, `Store`, `Tx`, `Collection[T]`, `Driver` |
| `github.com/xdb-dev/xdb/driver/sqlstore` | Shared SQL engine inside the core module: table layout, queries, migrations, events    |
| `github.com/xdb-dev/xdb/driver/drivertest` | Shared conformance, concurrency, and benchmark suites inside the core module         |
| `github.com/xdb-dev/xdb/driver/sqlite`   | Separate Go module: pure-Go SQLite driver (`ncruces/go-sqlite3`)                       |
| `github.com/xdb-dev/xdb/driver/postgres` | Separate Go module: Postgres driver (`jackc/pgx/v5`)                                   |
| `github.com/xdb-dev/xdb/driver/duckdb`   | Separate Go module: DuckDB driver (`duckdb/duckdb-go`, needs CGO)                      |
| `github.com/xdb-dev/xdb/cmd/xdb`         | Separate Go module: direct `xdb` CLI binary                                            |
