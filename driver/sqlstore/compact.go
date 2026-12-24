package sqlstore

import (
	"context"

	"github.com/xdb-dev/xdb"
)

// CompactLog implements [xdb.CompactDriver]. It computes the
// [xdb.RollupOnCompact] rollups again, and cannot export Parquet files.
func (s *Store) CompactLog(ctx context.Context, schema xdb.URI, opts xdb.CompactOptions) (xdb.CompactResult, error) {
	if opts.ToParquet != "" {
		return xdb.CompactResult{}, NoParquet(schema)
	}

	var res xdb.CompactResult
	err := s.write(ctx, schema.NS(), func(q execer) error {
		l, err := s.logLayout(ctx, q, schema)
		if err != nil {
			return err
		}
		res.RollupsUpdated, err = s.analytics().RebuildOnCompact(ctx, sqlQuerier{s: s, q: q}, l.analyticsTable())
		return err
	})
	if err != nil {
		return xdb.CompactResult{}, err
	}
	return res, nil
}

// NoParquet returns the [xdb.ErrUnsupported] error of a driver that cannot
// export the log at schema to Parquet files.
func NoParquet(schema xdb.URI) error {
	return newError(
		xdb.CodeUnsupported,
		xdb.ErrUnsupported,
		schema.String(),
		"the driver cannot export Parquet files: use driver/duckdb",
	)
}

var _ xdb.CompactDriver = (*Store)(nil)
