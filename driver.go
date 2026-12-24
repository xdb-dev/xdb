package xdb

import (
	"context"
	"iter"
)

// Driver is the minimal storage-neutral backend contract.
//
// Core [Store] owns URI validation, schema validation, FilterJSON parsing,
// pure [Filter.Match], pure [DiffSchemas], and default BFS [Store.Walk] so
// non-SQL backends only implement these namespace, schema, record, and link
// primitives.
//
// SQL backends (such as [github.com/xdb-dev/xdb/driver/sqlite] and
// [github.com/xdb-dev/xdb/driver/postgres]) share a single engine in
// [github.com/xdb-dev/xdb/driver/sqlstore] and implement all optional
// capability interfaces below.
type Driver interface {
	Close() error

	// Namespaces & schema metadata.
	ListNamespaces(ctx context.Context) ([]string, error)
	DefineSchema(ctx context.Context, def SchemaDef) error
	GetSchema(ctx context.Context, uri URI) (SchemaDef, error)
	ListSchemas(ctx context.Context, ns string) ([]SchemaDef, error)
	DeleteSchema(ctx context.Context, uri URI) error

	// Record & attribute operations (strict and KV schemas).
	GetRecord(ctx context.Context, uri URI, opts GetOptions) (Record, error)
	GetField(ctx context.Context, uri URI) (Value, error)
	ListRecords(ctx context.Context, uri URI, opts ListOptions) (Page[Record], error)
	PutRecord(ctx context.Context, rec Record, opts WriteOptions) (Record, error)
	PatchRecord(ctx context.Context, rec Record, opts WriteOptions) (Record, error)
	DeleteRecord(ctx context.Context, uri URI, opts WriteOptions) error
	DeleteField(ctx context.Context, uri URI, opts WriteOptions) error

	// 1-hop edge operations.
	// props holds validated, immutable attribute name/value pairs.
	Link(ctx context.Context, src URI, edge string, dst URI, props []AttrValue) error
	Unlink(ctx context.Context, src URI, edge string, dst URI) error
	Neighbors(ctx context.Context, src URI, edge string, opts ListOptions) (Page[Link], error)
	Backlinks(ctx context.Context, dst, ownerSchema URI, edge string, opts ListOptions) (Page[Link], error)
}

// TxDriver is an optional capability for backends with native atomic
// single-namespace transactions. ns selects the namespace database (empty =
// default namespace).
type TxDriver interface {
	Tx(ctx context.Context, ns string, fn func(tx Driver) error) error
}

// WalkDriver is an optional capability for backends with native multi-hop
// traversal (e.g. SQL WITH RECURSIVE). When absent, [Store.Walk] runs a
// cycle-safe BFS over [Driver.Neighbors].
type WalkDriver interface {
	Walk(ctx context.Context, src URI, edge string, opts WalkOptions) ([]WalkNode, error)
}

// MigrationDriver is an optional capability for backends that generate and
// execute single-namespace declarative DDL plans (e.g. SQLite and Postgres).
// When absent, [Store.Plan] computes a pure [DiffSchemas] plan and
// [Store.Apply] updates metadata via [Driver.DefineSchema] / [Driver.DeleteSchema].
type MigrationDriver interface {
	PlanSchemas(ctx context.Context, ns string, desired []SchemaDef) (Plan, error)
	ApplyPlan(ctx context.Context, plan Plan, opts ApplyOptions) error
}

// WatchDriver is an optional capability for backends that stream cross-process
// change events (SQLite -wal fsnotify, Postgres LISTEN/NOTIFY, or remote SSE).
type WatchDriver interface {
	Watch(ctx context.Context, scope URI, opts WatchOptions) iter.Seq2[Event, error]
}

// BatchGetDriver is an optional capability for backends that fetch multiple
// records in a single namespace in one batched operation. Missing records are
// omitted from the returned map. When absent, [Store.GetMany] loops over
// [Driver.GetRecord].
type BatchGetDriver interface {
	GetRecords(ctx context.Context, uris []URI, opts GetOptions) (map[URI]Record, error)
}

// AggregateDriver is an optional capability for backends that count and
// aggregate records natively (e.g. SQL GROUP BY). opts holds a resolved filter,
// and [Store] has checked every group, metric, and order alias against the
// schema. When absent, [Store.Count] reads [Page.Total] of [Driver.ListRecords],
// and [Store.Aggregate] runs [AggOptions.Evaluate] over every matching record.
type AggregateDriver interface {
	CountRecords(ctx context.Context, uri URI, opts ListOptions) (int64, error)
	AggregateRecords(ctx context.Context, uri URI, opts AggOptions) ([]Row, error)
}

// BatchWriteDriver is an optional capability for backends that upsert or
// delete multiple records in a single namespace in one batched transaction.
// DeleteRecords ignores missing records. When absent, [Store.PutMany] and
// [Store.DeleteMany] loop over [Driver.PutRecord] and [Driver.DeleteRecord].
type BatchWriteDriver interface {
	PutRecords(ctx context.Context, recs []Record) ([]Record, error)
	DeleteRecords(ctx context.Context, uris []URI) error
}

// LogDriver is an optional capability for backends that store [ModeLog]
// schemas. When absent, [Store.Append] and [Store.Prune] return
// [ErrUnsupported].
type LogDriver interface {
	// AppendRecords adds recs to the log at schema in one atomic write and
	// returns them, built with [NewLogRecord], in the order of recs. The URI
	// of each rec is the schema URI. The seq of a record is larger than the
	// seq of every record committed before it, and is never used again. The
	// _ts of a record is not before the _ts of any lower seq. A rec with the
	// [IdempotencyKey] of a stored record, or of an earlier rec, returns that
	// record.
	AppendRecords(ctx context.Context, schema URI, recs []Record) ([]Record, error)

	// PruneRecords removes the records of the log at schema that are before
	// every cutoff of opts, and returns how many it removed.
	PruneRecords(ctx context.Context, schema URI, opts PruneOptions) (int64, error)
}

// CompactDriver is an optional capability for backends that compact [ModeLog]
// schemas. When absent, [Store.Compact] returns [ErrUnsupported].
type CompactDriver interface {
	// CompactLog computes the [RollupOnCompact] rollups of the log at schema
	// again. With opts.ToParquet, it exports the records before
	// opts.BeforeTime, and with opts.DropHot it removes exactly the exported
	// ones. A driver without Parquet export returns [ErrUnsupported] and
	// changes nothing.
	CompactLog(ctx context.Context, schema URI, opts CompactOptions) (CompactResult, error)
}
