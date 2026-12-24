package sqlstore

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/xdb-dev/xdb"
)

// Querier runs the statements of [Analytics] on one database or transaction.
// Errors carry the xdb sentinels of [Dialect.ClassifyError].
type Querier interface {
	Exec(ctx context.Context, query string, args ...any) error

	// Query calls row with the scanned columns of each row. kinds holds the
	// kind of each column.
	Query(ctx context.Context, query string, args []any, kinds []xdb.Kind, row func(vals []any) error) error
}

// Table is the column table of one schema.
type Table struct {
	Def     xdb.SchemaDef
	Name    string        // SQL name, quoted when needed
	Resolve FieldResolver // columns by field, without an alias
}

// Analytics compiles counts, aggregates, and rollups for column tables. A
// backend that does not use [Store] can run it over its own [Querier].
type Analytics struct {
	Exprs

	// ColumnType returns the column type of a rollup table. Nil means
	// [Exprs.SQLType].
	ColumnType func(xdb.Kind) string

	// Merge updates rollups with MERGE INTO instead of INSERT ... ON CONFLICT.
	// The rollup tables then have no unique index, and the single writer of
	// [Analytics.Write] keeps each group to one row.
	Merge bool
}

// Count returns the number of rows of t that match filter. A nil filter
// matches every row. Errors match [xdb.ErrInvalidFilter].
func (a Analytics) Count(ctx context.Context, q Querier, t Table, filter *xdb.Filter) (int64, error) {
	b := newBuilder(a)
	where, err := whereClause(b, filter, t.Resolve, "")
	if err != nil {
		return 0, err
	}

	var n int64
	query := "SELECT COUNT(*) FROM " + t.Name + where
	err = q.Query(ctx, query, b.args, []xdb.Kind{xdb.Int}, func(vals []any) error {
		v, decodeErr := a.DecodeValue(xdb.Int, vals[0])
		if decodeErr != nil {
			return decodeErr
		}
		n, decodeErr = v.AsInt()
		return decodeErr
	})
	return n, err
}

// Aggregate runs opts on t, or on a rollup of t that gives the same rows.
// Errors match [xdb.ErrInvalidFilter] or [xdb.ErrInvalidArgument].
func (a Analytics) Aggregate(ctx context.Context, q Querier, t Table, opts xdb.AggOptions) ([]xdb.Row, error) {
	src, ok := a.rollupFor(t, opts)
	if !ok {
		src = a.recordSource(t)
	}

	b := newBuilder(a)
	query, cols, err := a.aggregateSQL(b, src, opts)
	if err != nil {
		return nil, err
	}

	kinds := make([]xdb.Kind, len(cols))
	for i, c := range cols {
		kinds[i] = c.kind
	}

	var out []xdb.Row
	err = q.Query(ctx, query, b.args, kinds, func(vals []any) error {
		row, decodeErr := a.decodeAggRow(cols, vals)
		if decodeErr != nil {
			return decodeErr
		}
		out = append(out, row)
		return nil
	})
	return out, err
}

// aggSource is the table that answers an aggregate: the records of a schema,
// or one of its rollups.
type aggSource struct {
	table   string
	key     func(xdb.GroupSpec) (sqlExpr, bool)
	metric  func(xdb.MetricSpec) (sqlExpr, bool)
	resolve FieldResolver
}

// sqlExpr is a SQL expression and the kind of its values.
type sqlExpr struct {
	sql  string
	kind xdb.Kind
}

// aggColumn is one output column of an aggregate.
type aggColumn struct {
	name  string // SQL name in the inner query
	alias string // name in the [xdb.Row]
	kind  xdb.Kind
}

// aggregateSQL returns the query for opts on src and its output columns. The
// inner query groups under generated names, so that the outer ORDER BY never
// confuses an alias with a column of the table.
func (a Analytics) aggregateSQL(b *builder, src aggSource, opts xdb.AggOptions) (string, []aggColumn, error) {
	width := len(opts.GroupBy) + len(opts.Metrics)
	cols := make([]aggColumn, 0, width)
	selects := make([]string, 0, width)
	ordinals := make([]string, 0, len(opts.GroupBy))
	add := func(name, alias string, e sqlExpr) {
		cols = append(cols, aggColumn{
			name:  name,
			alias: alias,
			kind:  e.kind,
		})
		selects = append(selects, e.sql+" AS "+name)
	}

	for i, g := range opts.GroupBy {
		e, ok := src.key(g)
		if !ok {
			return "", nil, invalidArgument("", "cannot group by %q", g.Field())
		}
		add("k"+strconv.Itoa(i), g.Alias(), e)
		ordinals = append(ordinals, strconv.Itoa(i+1))
	}
	for i, m := range opts.Metrics {
		e, ok := src.metric(m)
		if !ok {
			return "", nil, invalidArgument("", "cannot compute %s of %q", m.Op(), m.Field())
		}
		add("m"+strconv.Itoa(i), m.Alias(), e)
	}

	where, err := whereClause(b, opts.Filter, src.resolve, "")
	if err != nil {
		return "", nil, err
	}

	inner := "SELECT " + strings.Join(selects, ", ") + " FROM " + src.table + where
	if len(ordinals) > 0 {
		inner += " GROUP BY " + strings.Join(ordinals, ", ")
	}

	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.name
	}
	query := "SELECT " + strings.Join(names, ", ") + " FROM (" + inner + ") AS agg"

	order, err := a.aggOrder(opts.Order(), cols)
	if err != nil {
		return "", nil, err
	}
	if order != "" {
		query += " ORDER BY " + order
	}
	if opts.Limit > 0 {
		query += " LIMIT " + strconv.Itoa(opts.Limit)
	}
	return query, cols, nil
}

// aggOrder returns the ORDER BY list of order, with null below every value.
func (a Analytics) aggOrder(order []string, cols []aggColumn) (string, error) {
	byAlias := map[string]aggColumn{}
	for _, c := range cols {
		byAlias[c.alias] = c
	}

	var terms []string
	for _, raw := range order {
		alias, desc := strings.CutPrefix(raw, "-")
		c, ok := byAlias[alias]
		if !ok {
			return "", invalidArgument("", "cannot order by %q", raw)
		}

		dir := " ASC NULLS FIRST"
		if desc {
			dir = " DESC NULLS LAST"
		}

		// A JSON path holds values of any kind: numbers sort by value after
		// every other value, which sorts by its text.
		exprs := []string{c.name}
		if c.kind == xdb.JSON {
			isNumber := a.JSONKindExpr(c.name, nil, xdb.Int)
			exprs = []string{
				isNumber,
				"CASE WHEN " + isNumber + " THEN " + a.JSONExtractExpr(c.name, nil, xdb.Int) + " END",
				a.JSONExtractExpr(c.name, nil, xdb.String),
			}
		}
		for _, e := range exprs {
			terms = append(terms, e+dir)
		}
	}
	return strings.Join(terms, ", "), nil
}

func (a Analytics) decodeAggRow(cols []aggColumn, vals []any) (xdb.Row, error) {
	attrs := make([]xdb.AttrValue, len(cols))
	for i, c := range cols {
		v, err := a.DecodeValue(c.kind, vals[i])
		if err != nil {
			return xdb.Row{}, err
		}
		if c.kind == xdb.JSON {
			v, _ = v.JSONPath()
		}

		attrs[i], err = xdb.NewAttrValue(c.alias, v)
		if err != nil {
			return xdb.Row{}, err
		}
	}
	return xdb.NewRow(attrs...)
}

// --- Records as the source ---

func (a Analytics) recordSource(t Table) aggSource {
	return aggSource{
		table:   t.Name,
		key:     func(g xdb.GroupSpec) (sqlExpr, bool) { return a.keyExpr(t, g) },
		metric:  func(m xdb.MetricSpec) (sqlExpr, bool) { return a.metricExpr(t, m) },
		resolve: t.Resolve,
	}
}

// keyExpr returns the expression of a group key. A JSON value is normalized,
// so that equal values have equal text.
func (a Analytics) keyExpr(t Table, g xdb.GroupSpec) (sqlExpr, bool) {
	col, kind, ok := t.Resolve(g.Field())
	switch {
	case ok && g.Interval() != "":
		return sqlExpr{sql: a.TimeBucketExpr(col, g.Interval()), kind: xdb.Time}, kind == xdb.Time
	case ok && kind == xdb.JSON:
		return sqlExpr{sql: a.JSONExtractExpr(col, nil, xdb.JSON), kind: xdb.JSON}, true
	case ok:
		return sqlExpr{sql: col, kind: kind}, true
	}

	col, path, ok := resolveJSONPath(g.Field(), t.Resolve)
	if !ok {
		return sqlExpr{}, false
	}
	return sqlExpr{sql: a.JSONExtractExpr(col, path, xdb.JSON), kind: xdb.JSON}, true
}

func (a Analytics) metricExpr(t Table, m xdb.MetricSpec) (sqlExpr, bool) {
	switch m.Op() {
	case xdb.MetricCount:
		return sqlExpr{sql: "COUNT(*)", kind: xdb.Int}, true
	case xdb.MetricCountDistinct:
		key, ok := a.keyExpr(t, xdb.Group(m.Field()))
		return sqlExpr{sql: "COUNT(DISTINCT " + key.sql + ")", kind: xdb.Int}, ok
	}

	arg, ok := a.metricArg(t, m.Field())
	if !ok {
		return sqlExpr{}, false
	}

	switch m.Op() {
	case xdb.MetricSum:
		return a.sum(arg), true
	case xdb.MetricAvg:
		return sqlExpr{sql: "AVG(" + a.cast(arg.sql, xdb.Float) + ")", kind: xdb.Float}, true
	case xdb.MetricMin:
		return sqlExpr{sql: "MIN(" + arg.sql + ")", kind: arg.kind}, true
	case xdb.MetricMax:
		return sqlExpr{sql: "MAX(" + arg.sql + ")", kind: arg.kind}, true
	default:
		return sqlExpr{}, false
	}
}

// metricArg returns the value that a metric reads: a column, or the numbers
// at a JSON path as floats.
func (a Analytics) metricArg(t Table, field string) (sqlExpr, bool) {
	if col, kind, ok := t.Resolve(field); ok {
		return sqlExpr{sql: col, kind: kind}, true
	}

	col, path, ok := resolveJSONPath(field, t.Resolve)
	if !ok {
		return sqlExpr{}, false
	}
	number := "CASE WHEN " + a.JSONKindExpr(col, path, xdb.Float) +
		" THEN " + a.JSONExtractExpr(col, path, xdb.Float) + " END"
	return sqlExpr{sql: a.cast(number, xdb.Float), kind: xdb.Float}, true
}

// sum adds arg in its own kind. Postgres sums BIGINT as NUMERIC.
func (a Analytics) sum(arg sqlExpr) sqlExpr {
	return sqlExpr{
		sql:  a.cast("SUM("+arg.sql+")", arg.kind),
		kind: arg.kind,
	}
}

func (a Analytics) cast(expr string, kind xdb.Kind) string {
	return "CAST(" + expr + " AS " + a.SQLType(kind) + ")"
}

// --- Driver methods ---

// CountRecords counts the records of the schema at uri. A KV table filters in
// memory. Errors match [xdb.ErrNotFound] or [xdb.ErrInvalidFilter].
func (s *Store) CountRecords(ctx context.Context, uri xdb.URI, opts xdb.ListOptions) (int64, error) {
	q, l, err := s.readTable(ctx, uri)
	if err != nil {
		return 0, err
	}

	if l.kv {
		page, err := s.kvList(ctx, q, l, uri.NS(), xdb.ListOptions{Filter: opts.Filter, Limit: 1})
		return int64(page.Total()), err
	}

	var n int64
	err = s.readLog(ctx, q, l, uri.NS(), filterBounds(opts.Filter), func(q execer, l *layout) error {
		n, err = s.analytics().Count(ctx, sqlQuerier{s: s, q: q}, l.analyticsTable(), opts.Filter)
		return err
	})
	return n, err
}

// AggregateRecords aggregates the records of the schema at uri in SQL. It
// reads a rollup of the schema when one gives the same rows. A KV table
// aggregates in memory. Errors match [xdb.ErrNotFound],
// [xdb.ErrInvalidFilter], or [xdb.ErrInvalidArgument].
func (s *Store) AggregateRecords(ctx context.Context, uri xdb.URI, opts xdb.AggOptions) ([]xdb.Row, error) {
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

	var rows []xdb.Row
	err = s.readLog(ctx, q, l, uri.NS(), filterBounds(opts.Filter), func(q execer, l *layout) error {
		rows, err = s.analytics().Aggregate(ctx, sqlQuerier{s: s, q: q}, l.analyticsTable(), opts)
		return err
	})
	return rows, err
}

// readTable returns the query handle and layout for a read of the schema at
// uri.
func (s *Store) readTable(ctx context.Context, uri xdb.URI) (execer, *layout, error) {
	q, err := s.readConn(ctx, uri.NS())
	if errors.Is(err, errNamespaceNotFound) {
		return nil, nil, notFound(uri.SchemaURI().String(), "schema %q not found", uri.Schema())
	}
	if err != nil {
		return nil, nil, err
	}

	l, err := s.layout(ctx, q, uri.SchemaURI())
	return q, l, err
}

func (s *Store) analytics() Analytics {
	m, ok := s.dialect.(RollupMerger)
	return Analytics{
		Exprs: s.dialect,
		Merge: ok && m.MergeRollups(),
	}
}

func (l *layout) analyticsTable() Table {
	return Table{
		Def:     l.def,
		Name:    l.table,
		Resolve: l.resolver(""),
	}
}

// sqlQuerier is the [Querier] of a [Store].
type sqlQuerier struct {
	s *Store
	q execer
}

func (sq sqlQuerier) Exec(ctx context.Context, query string, args ...any) error {
	_, err := sq.q.ExecContext(ctx, query, args...)
	return sq.s.classify(err)
}

func (sq sqlQuerier) Query(
	ctx context.Context,
	query string,
	args []any,
	kinds []xdb.Kind,
	row func(vals []any) error,
) error {
	rows, err := sq.q.QueryContext(ctx, query, args...)
	if err != nil {
		return sq.s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		dest, ptrs := scanTargets(len(kinds))
		if err := rows.Scan(ptrs...); err != nil {
			return sq.s.classify(err)
		}
		if err := row(dest); err != nil {
			return err
		}
	}
	return sq.s.classify(rows.Err())
}

var _ xdb.AggregateDriver = (*Store)(nil)
