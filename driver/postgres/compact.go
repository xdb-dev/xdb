package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// CompactLog implements [xdb.CompactDriver]. It computes the
// [xdb.RollupOnCompact] rollups again, and cannot export Parquet files.
func (s *Driver) CompactLog(ctx context.Context, schema xdb.URI, opts xdb.CompactOptions) (xdb.CompactResult, error) {
	if opts.ToParquet != "" {
		return xdb.CompactResult{}, sqlstore.NoParquet(schema)
	}

	var res xdb.CompactResult
	err := s.write(ctx, schema.NS(), func(tx pgx.Tx) error {
		l, err := s.logLayout(ctx, tx, schema)
		if err != nil {
			return err
		}
		// The lock keeps two compactions from filling a rollup at the same time.
		lock := "SELECT 1 FROM " + logsTable + " WHERE schema = $1 FOR UPDATE"
		if _, lockErr := tx.Exec(ctx, lock, l.schema); lockErr != nil {
			return s.classify(lockErr)
		}
		res.RollupsUpdated, err = s.analytics().RebuildOnCompact(ctx, pgQuerier{s: s, q: tx}, l.analyticsTable())
		return err
	})
	if err != nil {
		return xdb.CompactResult{}, err
	}
	return res, nil
}

var _ xdb.CompactDriver = (*Driver)(nil)
