package duckdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"

	"github.com/xdb-dev/xdb"
)

// CompactLog computes the [xdb.RollupOnCompact] rollups of the log at schema
// again, and exports and drops records as opts asks. It runs in one
// transaction, so it drops exactly the records that it exported.
func (s *Driver) CompactLog(
	ctx context.Context,
	schema xdb.URI,
	opts xdb.CompactOptions,
) (res xdb.CompactResult, err error) {
	err = s.tx(ctx, schema.NS(), func(tx *txDriver) error {
		res, err = tx.CompactLog(ctx, schema, opts)
		return err
	})
	if err != nil {
		return xdb.CompactResult{}, err
	}
	return res, nil
}

func (t *txDriver) CompactLog(
	ctx context.Context,
	schema xdb.URI,
	opts xdb.CompactOptions,
) (xdb.CompactResult, error) {
	res, err := t.Store.CompactLog(ctx, schema, xdb.CompactOptions{})
	if err != nil || opts.ToParquet == "" {
		return res, err
	}

	prune := roundCutoff(xdb.PruneOptions{BeforeTime: opts.BeforeTime})
	exports, err := t.logExports(ctx, schema, prune.BeforeTime)
	if err != nil {
		return xdb.CompactResult{}, err
	}

	stem, err := t.d.stem(schema.NS())
	if err != nil {
		return xdb.CompactResult{}, err
	}
	dir := filepath.Join(opts.ToParquet, stem, schema.Schema())
	for _, e := range exports {
		path := filepath.Join(dir, e.file)
		if err = t.exportLog(ctx, e.query, path); err != nil {
			return xdb.CompactResult{}, err
		}
		res.ParquetFiles = append(res.ParquetFiles, path)
		res.RowsExported += e.rows
	}

	if opts.DropHot {
		res.RowsDropped, err = t.PruneRecords(ctx, schema, prune)
		if err != nil {
			return xdb.CompactResult{}, err
		}
	}
	return res, nil
}

// logExport is one Parquet file of a compaction.
type logExport struct {
	file  string
	query string
	rows  int64
}

// logExports returns the files that hold the records of the log at schema
// before the time before, or every record when before is zero. A file without
// records is left out.
func (t *txDriver) logExports(ctx context.Context, schema xdb.URI, before time.Time) ([]logExport, error) {
	def, err := t.GetSchema(ctx, schema)
	if err != nil {
		return nil, err
	}

	agg := xdb.AggOptions{Metrics: []xdb.MetricSpec{xdb.CountAll("n")}}
	where := "true"
	if !before.IsZero() {
		filter := xdb.Lt("_ts", before)
		agg.Filter = &filter
		where = "_ts < " + timeLiteral(before)
	}
	part, partitioned := def.Partition()
	if partitioned {
		agg.GroupBy = []xdb.GroupSpec{xdb.Bucket("_ts", xdb.TimeBucket(part.Interval()), "period")}
	}

	rows, err := t.AggregateRecords(ctx, schema, agg)
	if err != nil {
		return nil, err
	}

	exports := make([]logExport, 0, len(rows))
	for _, row := range rows {
		n, _ := row.Get("n")
		e := logExport{file: "all.parquet"}
		if e.rows, err = n.AsInt(); err != nil {
			return nil, err
		}
		if e.rows == 0 {
			continue
		}

		table := schema.Schema()
		if partitioned {
			period, _ := row.Get("period")
			start, err := period.AsTime()
			if err != nil {
				return nil, err
			}
			suffix := part.Interval().Suffix(start)
			table += "_" + suffix
			e.file = "dt=" + suffix + ".parquet"
		}
		e.query = `SELECT * FROM "` + table + `" WHERE ` + where
		exports = append(exports, e)
	}
	return exports, nil
}

func timeLiteral(t time.Time) string {
	return "TIMESTAMPTZ " + quoteLiteral(t.UTC().Format(time.RFC3339Nano))
}

// globEscaper escapes a path for read_parquet, which takes a glob pattern.
var globEscaper = strings.NewReplacer("[", "[[]", "*", "[*]", "?", "[?]")

// exportLog writes the records of query to the Parquet file at path. An
// existing file can hold records that the log dropped, so exportLog keeps
// every record of the file that query does not return.
func (t *txDriver) exportLog(ctx context.Context, query, path string) error {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		archived := "read_parquet(" + quoteLiteral(globEscaper.Replace(path)) + ", hive_partitioning = false)"
		query = "WITH hot AS (" + query + ")" +
			" SELECT * FROM hot UNION ALL BY NAME" +
			" SELECT * FROM " + archived + " WHERE seq NOT IN (SELECT seq FROM hot)"
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("duckdb: export: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("duckdb: export: %w", err)
	}
	return ExportParquet(ctx, txExecer{conn: t.conn}, query+" ORDER BY seq", path)
}

// txExecer is the [Execer] of the open transaction of conn.
type txExecer struct {
	conn *conn
}

func (e txExecer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	var res sql.Result
	err := e.conn.inTx(func(dc *duckdb.Conn) error {
		var err error
		res, err = dc.ExecContext(ctx, query, namedArgs(args...))
		return err
	})
	return res, err
}
