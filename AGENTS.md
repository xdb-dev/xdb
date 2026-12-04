# XDB - Claude

XDB stores data as tuples (path, attribute, typed value) in memory, files, Redis, or SQLite. Think in tuples. Storage is a detail. See ./README.md for details.

## TDD (strict)

Write the tests before the implementation. Run the failing test. Write the minimum code to make it pass. Make sure that the test is green.

- Use `github.com/stretchr/testify` (`require` for fatal assertions, `assert` for non-fatal assertions). Prefer table-driven tests.

## Build

Use `make` for every build, test, and lint step. The Makefile pins the tool versions and the lint config, so a direct `go test`, `go build`, `go vet`, or `golangci-lint` call gives different results. Before you commit, run `make check`.

| Target               | Purpose                                                  |
| -------------------- | -------------------------------------------------------- |
| `make setup`         | Prepare the project and update dependencies              |
| `make build`         | Type-check all packages (writes no binary)               |
| `make install`       | Install the `xdb` binary with `go install`               |
| `make test`          | Run all tests (root and sub-modules)                     |
| `make bench`         | Run all benchmarks                                       |
| `make check`         | Tidy and lint (`make tidy` + `make lint`)                |
| `make lint`          | Run golangci-lint with auto-fix                          |
| `make tidy`          | Run go mod tidy                                          |
| `make coverage`      | Generate the coverage report                             |
| `make report`        | Generate and open the HTML coverage report               |
| `make services-up`   | Start the service containers (Apple container)           |
| `make services-down` | Stop the service containers                              |
| `make services-logs` | Tail the service container logs                          |

`make evals` is the only target that writes a binary. It builds `bin/xdb` and then runs the agent task evals under `internal/evals/`. See `internal/evals/README.md`.

## Go Style

Write vertical, readable code. Prefer more lines to longer lines:

- Keep packages small and focused. Do not create circular dependencies.
- For a long function call, put one argument per line, with a trailing comma on the last argument.
- Use intermediate variables instead of deeply nested expressions.
- Use named booleans for long conditionals.
- Use early returns to keep the logic flat.
- Write struct literals vertically, one field per line.

## Core Value Access

Use the typed `As*` methods (`AsStr()`, `AsInt()`, `AsBool()`, and the others) on `core.Tuple` or `core.Value`. Never use `Unwrap()`. Prefer `record.Get("title").AsStr()` to `Tuple.Value().As*()`.

## Documentation

- Write GoDoc for all public functions and types. Use `[pkg.Type]` links. Put package-level docs in `doc.go`.
- **Concept docs** (`docs/concepts/`): one file per concept, with YAML frontmatter (`title`, `description`, `package`). When you add an abstraction, create a concept doc. When an API or a behavior changes, update the concept doc. Include Go examples that match the actual API. Update the index in `docs/concepts/README.md`. The site shows the concept pages under Concepts, and its sidebar follows the index. Draw a flow, a sequence, or a state as a Mermaid block.
- **Site pages** (`site/src/content/docs/`): the overview, Get started, and one page per guide. A page draws a figure with a component from `site/src/components/figures/`. `site/README.md` has the rules.

## Project Structure

```
api/                # Transport-agnostic services: records, schemas, namespaces, batch, watch
  catalog/          # Source of truth for JSON-RPC methods and types (behind `xdb describe`)
cmd/xdb/            # The `xdb` binary
  cli/              # CLI commands, CONTEXT.md, and the embedded skills
core/               # URI, Tuple, Record, Value, Type: the data model
schema/             # Definitions and validation
store/              # Store facade, middleware, and driver interfaces
  xdbfs/            # Filesystem driver
  xdbmemory/        # In-memory driver (reference/testing)
  xdbredis/         # Redis driver [module] (requires `make services-up`)
  xdbsqlite/        # SQLite driver [module]
encoding/           # Format adapters: one package per external format
  xdbjson/          # JSON Schema import; JSON record encode/decode
  xdbproto/         # Protobuf message import; proto record encode/decode [module]
  xdbstruct/        # Go struct import; struct record encode/decode
filter/             # CEL filter parsing and evaluation
  sqlgen/           # Compiled CEL filter to parameterized SQL
rpc/                # JSON-RPC 2.0 server
  client/           # JSON-RPC 2.0 client used by the CLI
x/                  # Generic helpers: Map and Index
storetest/          # Shared conformance suites for drivers and stores
internal/evals/     # Agent task evaluations [module]: the harness and the xdb-eval command
  tasks/            # One directory per task: task.yaml and fixtures/
docs/
  concepts/         # Concept docs (one per concept)
  research/         # Research: YYYY-MM-DD-research-name.md
site/               # The landing page and the docs site; site/README.md has the layout
  src/content/docs/ # The pages for users: the overview, Get started, and the guides
```

`[module]` marks a directory with its own `go.mod`, alongside `cmd/xdb`. Each one exists to keep a heavy driver or codec dependency out of the root module, so it is a separate module only when the dependency justifies it. `make` targets discover these automatically; nothing needs registering.

## Plans and Research

- Plans go in the project folder, in `~/work/xdb/changes/`. The `project-changes` skill gives the layout.
- Research goes in `./docs/research/`. Name research `YYYY-MM-DD-name.md`.

## Impeccable

Impeccable keeps these data files in this repository:

- `PRODUCT.md`: the product facts.
- `.impeccable/config.json`: the workflow settings.
- `.impeccable/critique/`: the critique reports.

Git ignores `PRODUCT.md` and `.impeccable/`.
