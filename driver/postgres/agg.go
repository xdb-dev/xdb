package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// CountRecords counts the records of the schema at uri. A KV table filters in
// memory. Errors match [xdb.ErrNotFound] or [xdb.ErrInvalidFilter].
func (s *Driver) CountRecords(ctx context.Context, uri xdb.URI, opts xdb.ListOptions) (int64, error) {
	q, l, err := s.readTable(ctx, uri)
	if err != nil {
		return 0, err
	}

	if l.kv {
		page, err := s.kvList(ctx, q, l, uri.NS(), xdb.ListOptions{Filter: opts.Filter, Limit: 1})
		return int64(page.Total()), err
	}
	return s.analytics().Count(ctx, pgQuerier{s: s, q: q}, l.analyticsTable(), opts.Filter)
}

// AggregateRecords aggregates the records of the schema at uri in SQL. It
// reads a rollup of the schema when one gives the same rows. A KV table
// aggregates in memory. Errors match [xdb.ErrNotFound],
// [xdb.ErrInvalidFilter], or [xdb.ErrInvalidArgument].
func (s *Driver) AggregateRecords(ctx context.Context, uri xdb.URI, opts xdb.AggOptions) ([]xdb.Row, error) {
	q, l, err := s.readTable(ctx, uri)
	if err != nil {
		return nil, err
	}

	if l.kv {
		page, err := s.kvList(ctx, q, l, uri.NS(), xdb.ListOptions{Filter: opts.Filter})
		if err != nil {
			return nil, err
		}
		return opts.Evaluate(page.All())
	}
	return s.analytics().Aggregate(ctx, pgQuerier{s: s, q: q}, l.analyticsTable(), opts)
}

// readTable returns the query handle and layout for a read of the schema at
// uri.
func (s *Driver) readTable(ctx context.Context, uri xdb.URI) (querier, *layout, error) {
	q, err := s.conn(ctx, uri.NS())
	if err != nil {
		return nil, nil, err
	}

	def, err := s.schema(ctx, q, uri.SchemaURI())
	if err != nil {
		return nil, nil, err
	}
	return q, newLayout(def), nil
}

func (s *Driver) analytics() sqlstore.Analytics {
	g := &ddlGen{d: s.d}
	return sqlstore.Analytics{
		Exprs:      s.d,
		ColumnType: g.columnType,
	}
}

func (l *layout) analyticsTable() sqlstore.Table {
	return sqlstore.Table{
		Def:     l.def,
		Name:    l.table,
		Resolve: sqlstore.FieldResolver(l.resolver("")),
	}
}

// changeDDL returns the statements of one change: the [dialect.DDL] of the
// schema tables, then the DDL of its rollup tables.
func (s *Driver) changeDDL(c xdb.Change, def xdb.SchemaDef) ([]string, error) {
	var stmts []string
	if !sqlstore.IsRollupChange(c.Kind()) {
		ddl, err := s.d.DDL(c, &def)
		if err != nil {
			return nil, err
		}
		stmts = ddl
	}

	rollups, err := s.analytics().RollupDDL(c, newLayout(def).analyticsTable())
	if err != nil {
		return nil, err
	}
	return append(stmts, rollups...), nil
}

// withRollups runs write, which changes the records ids of l, and updates the
// rollups of l in the same transaction. An advisory lock per schema makes the
// writers of a schema with rollups wait for each other, as
// [sqlstore.Analytics.Write] requires. It releases when tx ends.
func (s *Driver) withRollups(ctx context.Context, tx pgx.Tx, l *layout, ids []string, write func() error) error {
	if !sqlstore.HasWriteRollups(l.def) {
		return write()
	}

	const lock = "SELECT pg_advisory_xact_lock(hashtextextended('xdb_rollup:' || $1, 0))"
	if _, err := tx.Exec(ctx, lock, l.schema); err != nil {
		return s.classify(err)
	}
	return s.analytics().Write(ctx, pgQuerier{s: s, q: tx}, l.analyticsTable(), ids, write)
}

// pgQuerier is the [sqlstore.Querier] of a [Driver].
type pgQuerier struct {
	s *Driver
	q querier
}

func (pq pgQuerier) Exec(ctx context.Context, query string, args ...any) error {
	_, err := pq.q.Exec(ctx, query, args...)
	return pq.s.classify(err)
}

func (pq pgQuerier) Query(
	ctx context.Context,
	query string,
	args []any,
	kinds []xdb.Kind,
	row func(vals []any) error,
) error {
	rows, err := pq.q.Query(ctx, query, args...)
	if err != nil {
		return pq.s.classify(err)
	}
	defer rows.Close()

	for rows.Next() {
		dest := make([]any, len(kinds))
		for i, k := range kinds {
			dest[i] = columnDest(k)
		}
		if err := rows.Scan(dest...); err != nil {
			return pq.s.classify(err)
		}

		vals := make([]any, len(dest))
		for i, d := range dest {
			vals[i] = scanned(d)
		}
		if err := row(vals); err != nil {
			return err
		}
	}
	return pq.s.classify(rows.Err())
}

var (
	_ sqlstore.Exprs      = (*dialect)(nil)
	_ xdb.AggregateDriver = (*Driver)(nil)
)
