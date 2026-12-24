// Package sqlstore provides the shared relational SQL engine used by SQL
// drivers (such as driver/sqlite and driver/postgres).
//
// Adding a new SQL backend (e.g. DuckDB, libSQL, MySQL) only requires
// implementing [Dialect] and passing it to [New].
package sqlstore

import (
	"context"
	"database/sql"
	"iter"

	"github.com/xdb-dev/xdb"
)

// Exprs is the part of a [Dialect] that encodes values and writes SQL
// expressions. [CompileFilter] and [Analytics] need nothing else.
type Exprs interface {
	Placeholder(n int) string                                      // "?" vs "$1"
	SQLType(k xdb.Kind) string                                     // "TEXT" vs "TIMESTAMPTZ"/"JSONB"
	EncodeValue(v xdb.Value) (any, error)                          // e.g. time -> RFC3339Nano TEXT vs time.Time
	DecodeValue(k xdb.Kind, raw any) (xdb.Value, error)            // inverse of EncodeValue
	ContainsExpr(col, param string) string                         // instr vs strpos
	IContainsExpr(col, param string) string                        // case-insensitive substring match
	StartsWithExpr(col, param string) string                       // case-sensitive prefix match
	EndsWithExpr(col, param string) string                         // case-sensitive suffix match
	InExpr(col string, startParam int, vals []any) (string, []any) // IN (?,?) vs = ANY($1)

	// JSONExtractExpr returns the value at path inside the JSON column col,
	// or the whole document for an empty path. It is NULL for a missing key,
	// a JSON null, and a step into anything but an object. Path segments
	// match [a-zA-Z0-9_-]+ and name object keys, never array indexes.
	//
	// kind selects the SQL type: xdb.String is text, and the text of a value
	// of another kind; xdb.Int and xdb.Float are a number that keeps its
	// fraction; xdb.Bool is a bool in the form of EncodeValue; and xdb.JSON is
	// a normalized document, equal for equal scalars (1 and 1.0). Except for
	// xdb.String and xdb.JSON, the result for a value of another kind is
	// unspecified but not an error: [Exprs.JSONKindExpr] tells them apart.
	JSONExtractExpr(col string, path []string, kind xdb.Kind) string

	// JSONKindExpr returns the condition that the value at path has kind:
	// xdb.String, xdb.Bool, or a number for xdb.Int and xdb.Float.
	JSONKindExpr(col string, path []string, kind xdb.Kind) string

	// TimeBucketExpr returns the start of the UTC bucket that holds the time
	// column col, as [xdb.TimeBucket.Truncate] computes it.
	TimeBucketExpr(col string, bucket xdb.TimeBucket) string
}

// Dialect encapsulates the SQL, type-encoding, error-classification, and
// namespace-database differences between relational backends (SQLite,
// Postgres, DuckDB, etc.).
//
// [Store] owns every query shape. A dialect owns the physical details:
// placeholders, value encoding, string expressions, DDL, and the recursive
// walk. Tables follow the names in [EdgesTable], [SingleEdgeColumn],
// [SchemasTable], and [EventsTable], and the table shape of a schema follows
// [UsesKV] and [HasEdgesTable].
//
// The KV value column, the edge props column, the event data column, and the
// catalog def column hold JSON text. [Store] binds them as Go strings and
// reads them as string or []byte.
type Dialect interface {
	// Name returns the dialect name (e.g. "sqlite", "postgres").
	Name() string

	// Namespace database lifecycle (1 DB per namespace).
	ListNamespaces(ctx context.Context) ([]string, error)
	DB(ctx context.Context, ns string) (*sql.DB, error)
	InitNamespace(ctx context.Context, db *sql.DB) error // creates _xdb_schemas & _xdb_events
	Close() error

	// Error translation & post-write hooks.
	ClassifyError(err error) error                      // maps SQLite/PG codes -> ErrUniqueViolation, etc.
	AfterWriteTx(ctx context.Context, tx *sql.Tx) error // e.g. PG NOTIFY xdb_changes inside tx

	// Value encoding & SQL dialect expressions.
	Exprs

	// DDL returns the statements for one change. def is the desired schema,
	// or the current schema for [xdb.ChangeDropSchema]. Creating a schema
	// creates its <schema>_edges table when [HasEdgesTable] holds, and a
	// change that adds the first many edge creates it too. The statements
	// must not touch _xdb_schemas: [Store] writes the catalog. [Store] also
	// writes every rollup table, so DDL receives no rollup change.
	DDL(change xdb.Change, def *xdb.SchemaDef) ([]string, error)

	// WalkSQL returns a cycle-safe WITH RECURSIVE query over edgeTable that
	// stops at maxDepth hops (inlined as a literal). The query binds two
	// parameters: 1 is the start record ID and 2 is the edge name (SQLite
	// can repeat them as ?1 and ?2). It returns the columns (node, depth):
	// each reached dst once with its minimum depth, ordered by depth and
	// node, never including the start node.
	WalkSQL(edgeTable string, maxDepth int) string

	// Watch streams cross-process change events for a single-namespace scope.
	// The uri column of _xdb_events holds "schema/id" without a namespace.
	Watch(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error]
}

// NamespaceChecker is an optional [Dialect] interface that reports whether a
// namespace already exists without creating its database file on disk.
// Invalid namespace names or a closed driver return an error.
type NamespaceChecker interface {
	HasNamespace(ns string) (bool, error)
}

// RollupMerger is an optional [Dialect] interface for a database that cannot
// upsert on an expression index, such as DuckDB. When MergeRollups returns
// true, [Store] sets [Analytics.Merge].
type RollupMerger interface {
	MergeRollups() bool
}

// TableAlterer is an optional [Dialect] interface for a database that changes
// a table as a whole, such as DuckDB. When a dialect implements it, [Store]
// calls AlterTable once for each table of a changed [xdb.ModeLog] schema, and
// [Dialect.DDL] does not receive the field and index changes of a log.
type TableAlterer interface {
	// AlterTable returns the statements that change the table of cur to that
	// of want. renamed maps new field names to old ones.
	AlterTable(cur, want xdb.SchemaDef, renamed map[string]string) ([]string, error)
}
