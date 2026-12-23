---
title: Errors
description: Sentinel errors, machine-readable error codes, structured Error values, and CLI JSON output.
package: github.com/xdb-dev/xdb
---

# Errors

Every XDB failure returns a structured `*xdb.Error` that wraps a sentinel error in package `xdb`. Match sentinels in Go with `errors.Is`, read structured fields with `errors.As`, or parse the single-line JSON error that the CLI writes to `stderr`.

```mermaid
flowchart LR
  accTitle: Error propagation from Store and Driver to Go and CLI
  accDescr: Store checks and SQL driver ClassifyError produce an *xdb.Error wrapping a sentinel. Go callers match with errors.Is or errors.As; the CLI serializes the Error as single-line JSON on stderr with exit code 1 or 2.
  Source["Store check / Dialect.ClassifyError"] --> StructErr["*xdb.Error (Code, Message, URI, Hint, Err)"]
  StructErr --> GoCall["Go: errors.Is(err, xdb.Err...) / errors.As"]
  StructErr --> CLICall["CLI stderr: single-line JSON + exit code 1 or 2"]
```

## Structured Error Type

```go
type Error struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
	URI     string    `json:"uri,omitempty"`
	Hint    string    `json:"hint,omitempty"`
	Err     error     `json:"-"`
}
```

`Error()` formats as `xdb [CODE] uri: message` when `URI` is present, or `xdb [CODE]: message` otherwise. `Unwrap()` returns `Err` so `errors.Is` and `errors.As` traverse the full chain, including underlying SQLite or Postgres driver errors.

## Error Codes and Sentinels

| `ErrorCode` | Sentinel(s) | Typical Cause |
| ----------- | ----------- | ------------- |
| `CodeNotFound` (`"NOT_FOUND"`) | `xdb.ErrNotFound` | Missing record, `#attr` field, schema, or unlinked edge |
| `CodeAlreadyExists` (`"ALREADY_EXISTS"`) | `xdb.ErrAlreadyExists` | `xdb schemas create` on an existing schema, or concurrent create collision |
| `CodeConflict` (`"CONFLICT"`) | `xdb.ErrConflict` | `xdb.IfVersion` precondition did not match the stored record `_version` |
| `CodeUniqueViolation` (`"UNIQUE_VIOLATION"`) | `xdb.ErrUniqueViolation` | Duplicate value on a `Unique` field (SQLite `UNIQUE` / Postgres `23505`) |
| `CodeSchemaViolation` (`"SCHEMA_VIOLATION"`) | `xdb.ErrSchemaViolation` | Undeclared attribute in `ModeStrict`, wrong `Kind`, missing or unset `Required` field, invalid edge target, or SQL `FOREIGN KEY` / `NOT NULL` / `CHECK` violation |
| `CodeInvalidArgument` (`"INVALID_ARGUMENT"`) | `xdb.ErrInvalidArgument`, `xdb.ErrInvalidURI`, `xdb.ErrInvalidFilter`, `xdb.ErrTypeMismatch` | Malformed URI, invalid schema identifier, bad filter syntax, wrong `Value` accessor kind, or negative pagination offset |
| `CodeCrossNamespaceTx` (`"CROSS_NAMESPACE_TX"`) | `xdb.ErrCrossNamespaceTx` | Accessing a URI outside the namespace passed to `Store.Tx` |
| `CodeDestructiveMigration` (`"DESTRUCTIVE_MIGRATION"`) | `xdb.ErrDestructiveMigration` | Applying a destructive `Plan` (or `Store.Define`) without `xdb.AllowDestructive` |
| `CodeUnsupported` (`"UNSUPPORTED"`) | `xdb.ErrUnsupported` | Missing optional driver capability, nested transaction, or named namespace on a single-database store |
| `CodeNotImplemented` (`"NOT_IMPLEMENTED"`) | `xdb.ErrNotImplemented` | Unimplemented stub method |

Notice that `ErrConflict` does not wrap `ErrNotFound`, and `ErrInvalidURI`, `ErrInvalidFilter`, and `ErrTypeMismatch` are distinct sentinels even though they share `CodeInvalidArgument` on the wire. `ValueOf` errors wrap both `ErrInvalidArgument` and `ErrTypeMismatch` via `errors.Join`, and `SchemaDef.Validate()` joins all validation problems into a single error so every fault is reported at once.

## Handling Errors in Go

Use `errors.Is` to match sentinels and `errors.As` (or `errors.AsType`) to read `Code`, `URI`, and `Hint`:

```go
rec, err := store.Get(ctx, "posts/p-404")
if errors.Is(err, xdb.ErrNotFound) {
	// Handle missing record.
}

if err := store.Apply(ctx, plan); errors.Is(err, xdb.ErrDestructiveMigration) {
	var xe *xdb.Error
	if errors.As(err, &xe) {
		fmt.Println(xe.Code, xe.Message, xe.Hint)
	}
}
```

## SQL Constraint Translation

SQLite (`sqlite3.Error`) and Postgres (`pgconn.PgError`) constraint failures map automatically to XDB sentinels while keeping the native database error reachable via `errors.As`:

- Unique and primary key collisions (`CONSTRAINT_UNIQUE`, `CONSTRAINT_PRIMARYKEY`, SQLSTATE `23505`) wrap `xdb.ErrUniqueViolation`.
- Foreign key, not-null, check, and strict datatype violations (`CONSTRAINT_FOREIGNKEY`, `CONSTRAINT_NOTNULL`, `CONSTRAINT_CHECK`, `CONSTRAINT_DATATYPE`, SQLSTATE `23503`, `23502`, `23514`) wrap `xdb.ErrSchemaViolation`.

## CLI JSON Errors and Exit Codes

When a CLI command fails, `xdb` writes a single-line JSON `xdb.Error` object to `stderr` (with `code: "INTERNAL"` for unexpected non-XDB errors):

```json
{"code":"DESTRUCTIVE_MIGRATION","message":"plan has destructive changes: drop field legacy and its data","hint":"review the plan with xdb schema diff, then rerun with --allow-destructive"}
```

CLI exit codes:

- `0`: command succeeded.
- `1`: store, validation, conflict, or runtime error.
- `2`: command-line flag or argument usage error (`INVALID_ARGUMENT`).

## Related Concepts

- [Schemas](schemas.md): Identifier rules and `ErrSchemaViolation`

- [Versioning](versioning.md): `IfVersion` and `ErrConflict`

- [Migrations](migrations.md): `ErrDestructiveMigration` and `AllowDestructive`

- [Namespaces](namespaces.md): `ErrCrossNamespaceTx` in `Store.Tx`
