# XDB - Claude

One schema, one grammar. Any database underneath.

XDB models typed records, key-value (KV) attributes, and graph edges with one schema and URI grammar (`xdb://[ns]/schema[/id][#attr]`). Call the same verbs from Go or the direct `xdb` CLI over ejectable SQLite and Postgres databases (one database per namespace), or implement `xdb.Driver` for another backend. See ./README.md for details.

## TDD (strict)

Write the tests before the implementation. Run the failing test. Write the minimum code to make it pass. Make sure that the test is green.

- Prefer table-driven tests.
- In the root module (`github.com/xdb-dev/xdb`), use the standard `testing` package so `go.mod` keeps zero external dependencies.
- In sub-modules (`driver/sqlite`, `driver/postgres`, `driver/duckdb`, `cmd/xdb`), use `github.com/stretchr/testify` (`require` for fatal assertions, `assert` for non-fatal assertions).

## Build

Use `make` for every build, test, and lint step. The Makefile pins the tool versions and the lint config, so a direct `go test`, `go build`, `go vet`, or `golangci-lint` call gives different results. Before you commit, run `make check`.

| Target            | Purpose                                                |
| ----------------- | ------------------------------------------------------ |
| `make setup`      | Prepare the project and update dependencies            |
| `make build`      | Type-check all packages (writes no binary)             |
| `make install`    | Install the `xdb` binary with `go install`             |
| `make test`       | Run all tests (root and sub-modules)                   |
| `make bench`      | Run all benchmarks                                     |
| `make check`      | Tidy and lint (`make tidy` + `make lint`)              |
| `make lint`       | Run golangci-lint with auto-fix                        |
| `make tidy`       | Run go mod tidy                                        |
| `make coverage`   | Generate the coverage report                           |
| `make report`     | Generate and open the HTML coverage report             |
| `make site-build` | Build the landing page and docs site into `site/dist`  |
| `make docs-links` | Check relative links in `docs/` and the site doc pages |

Set `XDB_TEST_POSTGRES_DSN=postgres://localhost:5432` before `make test` to run the live Postgres integration tests in `driver/postgres`. Without it, `driver/postgres` runs its unit tests and skips the live server tests.

## Go Style

Write vertical, readable code. Prefer more lines to longer lines:

- Keep packages small and focused. Do not create circular dependencies.
- For a long function call, put one argument per line, with a trailing comma on the last argument.
- Use intermediate variables instead of deeply nested expressions.
- Use named booleans for long conditionals.
- Use early returns to keep the logic flat.
- Write struct literals vertically, one field per line.

## Core Value Access

Read attributes from an immutable `xdb.Record` with `rec.Get(attr)`, which returns `(xdb.Value, bool)`. Inspect `v.Kind()` or `v.IsNull()`, and extract Go values with the typed accessors on `xdb.Value`:

- `AsString() (string, error)`
- `AsInt() (int64, error)`
- `AsFloat() (float64, error)`
- `AsBool() (bool, error)`
- `AsTime() (time.Time, error)`
- `AsBytes() ([]byte, error)`
- `AsJSON() (json.RawMessage, error)`

Each accessor returns `xdb.ErrTypeMismatch` when the value has a different kind. `AsBytes` and `AsJSON` return fresh copies so `xdb.Value` stays immutable. For compile-time struct mapping, bind a struct type with `xdb.Collection[T](session, schemaURI)`.

## Documentation

- Write GoDoc for all public functions and types. Use `[pkg.Type]` links. Put package-level docs in `doc.go`.
- Concept docs (`docs/concepts/`): one file per concept, with YAML frontmatter (`title`, `description`, `package`). When you add an abstraction, create a concept doc. When an API or a behavior changes, update the concept doc. Include Go examples that match the actual API. Update the index in `docs/concepts/README.md`. The site shows the concept pages under Concepts, and its sidebar follows the index. Draw a flow, a sequence, or a state as a Mermaid block.
- Site pages (`site/src/content/docs/`): the overview, Get started, and one page per guide. A page draws a figure with a component from `site/src/components/figures/`. `site/README.md` has the rules.

## Project Structure

```
*.go                # Root package xdb (stdlib-only): URI, Value, Record, SchemaDef,
                    # Filter, Event, Plan, Store, Tx, Session, Collection[T], Driver
driver/
  sqlstore/         # Shared SQL engine: column tables, KV tables, edges, migrations, events
  drivertest/       # Shared conformance, concurrency, and benchmark suites for drivers
  sqlite/           # SQLite driver [module] (pure-Go ncruces/go-sqlite3)
  postgres/         # Postgres driver [module] (native pgx/v5 pools and batching)
  duckdb/           # DuckDB driver [module] (duckdb-go/v2, needs CGO)
cmd/
  xdb/              # Direct xdb CLI binary [module] (SQLite, Postgres, and DuckDB with CGO)
docs/
  concepts/         # Concept docs (one per concept)
  research/         # Research notes: YYYY-MM-DD-name.md
site/               # Landing page and docs site; site/README.md has the layout
  src/content/docs/ # Overview, Get started, and user guides
```

`[module]` marks a directory with its own `go.mod` (`driver/sqlite`, `driver/postgres`, `driver/duckdb`, and `cmd/xdb`). Each sub-module isolates a database driver dependency or the CLI binary so the root `github.com/xdb-dev/xdb` module stays stdlib-only. `make` targets discover sub-modules automatically.

## Plans and Research

- Plans go in the project folder, in `~/work/xdb/changes/`. The `project-changes` skill gives the layout.
- Research goes in `./docs/research/`. Name research `YYYY-MM-DD-name.md`.

## Impeccable

Impeccable keeps these data files in this repository:

- `PRODUCT.md`: the product facts.
- `.impeccable/config.json`: the workflow settings.
- `.impeccable/critique/`: the critique reports.

Git ignores `PRODUCT.md` and `.impeccable/`.
