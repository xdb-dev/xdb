// Command xdb is the direct, storage-neutral CLI for XDB.
//
// It opens the store directly, with no background daemon. The default store
// is ~/.xdb/data: one SQLite database per namespace. Pass --store or set
// XDB_STORE to select another SQLite directory, a single .db file, a DuckDB
// directory or file (duckdb://<path>, or a path with the .duckdb extension),
// or a Postgres DSN (postgres://...).
//
// A directory with .duckdb files and no .db files opens as a DuckDB store
// without the scheme. DuckDB stores need a binary built with CGO.
//
// Command tree:
//
//	xdb schema diff   --dir schemas/ [--ns <ns>] [--name <slug> --out migrations/]
//	xdb schema apply  --dir schemas/ [--ns <ns>] [--dry-run] [--allow-destructive]
//	xdb schemas create --uri <uri> [--mode strict|kv|log] [--json '...' | --file <path> | -]
//	xdb schemas get    --uri <uri>
//	xdb schemas ls     [--ns <ns>]
//	xdb schemas rm     --uri <uri>
//	xdb namespaces ls
//	xdb get    --uri <uri> [--expand edge,...]
//	xdb ls     [--uri <uri>] [--filter '<json>'] [--order -_updated] [--limit 20] [--offset 0]
//	xdb put    --uri <uri> [--if-version N] [--json '...' | --file <path> | -]
//	xdb patch  --uri <uri> [--if-version N] [--json '...' | --file <path> | -]
//	xdb rm     --uri <uri> [--if-version N]
//	xdb append --uri <schema> [--json '...' | --file <path> | --stdin]
//	xdb prune  --uri <schema> [--before <time>] [--before-seq N]
//	xdb compact --uri <schema> [--before <time>] [--to-parquet <dir>] [--drop-hot]
//	xdb link   --src <uri> --edge <name> --dst <uri> [--json '<props>' | -]
//	xdb unlink --src <uri> --edge <name> --dst <uri>
//	xdb links  --uri <uri> --edge <edge|schema.edge> [--in] [--include-records] [--filter '<json>']
//	xdb walk   --uri <uri> --edge <name> [--depth N]
//	xdb watch  [--uri <uri>] [--since <cursor>]
//	xdb batch  [- | --file <path>]
//	xdb describe [topic] [--uri <schema>]
//
// Positional shorthand (e.g. `xdb get posts/p-1` or `xdb link posts/p-1 tags tags/go`)
// also works for interactive shells; mixing flags and positional arguments is rejected.
//
// Every command takes --store and --output (-o) json, ndjson, or table. The
// output is a table on a terminal and JSON otherwise. An error prints one
// JSON object (code, message, uri, hint) on stderr and exits with code 1, or
// with code 2 for a bad command line.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, nil)
	stop()
	os.Exit(code)
}
