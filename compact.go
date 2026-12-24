package xdb

import (
	"context"
	"time"
)

// CompactOptions holds resolved options for [Store.Compact].
type CompactOptions struct {
	BeforeTime time.Time // the zero time exports every record
	ToParquet  string    // directory of the Parquet files, or "" for no export
	DropHot    bool      // remove the exported records from the log
}

// CompactOption configures [Store.Compact].
type CompactOption interface{ applyCompact(*CompactOptions) }

func (t BeforeTime) applyCompact(c *CompactOptions) { c.BeforeTime = time.Time(t) }

// ToParquet exports records to Parquet files below the directory, with one
// file per time partition:
//
//	<dir>/<ns>/<schema>/dt=2026_12_23.parquet
//	<dir>/<ns>/<schema>/all.parquet // a log without partitions
//
// The default namespace is "main". An export adds to an existing file: it
// replaces the records that the log still has, and keeps the others. So use
// one directory for one store, and a new one after a log is created again.
type ToParquet string

func (dir ToParquet) applyCompact(c *CompactOptions) { c.ToParquet = string(dir) }

// DropHotFlag is the type of [DropHot].
type DropHotFlag struct{}

// DropHot removes the records from the log after their export. It needs
// [ToParquet] and [BeforeTime].
var DropHot DropHotFlag

func (DropHotFlag) applyCompact(c *CompactOptions) { c.DropHot = true }

// CompactResult reports what [Store.Compact] did.
type CompactResult struct {
	RollupsUpdated int
	ParquetFiles   []string
	RowsExported   int64
	RowsDropped    int64
}

// Compact computes every [RollupOnCompact] rollup of the [ModeLog] schema at
// schemaURI again from the records of the log. With [ToParquet], it then
// exports the records, or only those before [BeforeTime], and with [DropHot]
// it removes the exported ones:
//
//	store.Compact(ctx, "events", xdb.BeforeTime(cutoff), xdb.ToParquet("cold"), xdb.DropHot)
//
// The rollups cover only the records in the log. After a [DropHot] or a
// [Store.Prune], the next Compact leaves the removed records out of them.
//
// Errors match [ErrSchemaViolation] for a schema that is not a log,
// [ErrInvalidArgument], or [ErrUnsupported] for a driver without
// [CompactDriver] or without Parquet export.
func (s *Store) Compact(ctx context.Context, schemaURI string, opts ...CompactOption) (CompactResult, error) {
	var co CompactOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyCompact(&co)
		}
	}

	dropsUnexported := co.DropHot && (co.ToParquet == "" || co.BeforeTime.IsZero())
	if dropsUnexported {
		return CompactResult{}, invalidArg(ErrInvalidArgument, schemaURI, "DropHot needs ToParquet and BeforeTime")
	}

	def, err := s.ops().logSchema(ctx, schemaURI)
	if err != nil {
		return CompactResult{}, err
	}

	cd, ok := s.drv.(CompactDriver)
	if !ok {
		return CompactResult{}, unsupportedOp("log compactions")
	}
	return cd.CompactLog(ctx, def.uri, co)
}
