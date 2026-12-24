package sqlstore

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// A rollup is the table <schema>_rollup_<name>. It has one nullable column per
// group and metric alias, and one row per group. A unique index on
// (COALESCE(key, zero), key IS NULL) of every key keeps a null key to one row,
// because a plain unique index treats nulls as distinct. With
// [Analytics.Merge], the table has no index.

// RollupTable returns the name of the table that holds a rollup of schema:
// "<schema>_rollup_<name>".
func RollupTable(schema, rollup string) string {
	return schema + "_rollup_" + rollup
}

// HasWriteRollups reports whether def declares a rollup that every write
// updates.
func HasWriteRollups(def xdb.SchemaDef) bool {
	for _, r := range def.Rollups() {
		if r.Mode() == xdb.RollupOnWrite {
			return true
		}
	}
	return false
}

// rollup is one rollup of a schema, resolved to SQL.
type rollup struct {
	a       Analytics
	base    Table
	def     xdb.RollupDef
	table   string // quoted
	keys    []rollupKey
	metrics []rollupMetric
}

type rollupKey struct {
	spec   xdb.GroupSpec
	column string  // quoted
	expr   sqlExpr // over the records
}

type rollupMetric struct {
	spec   xdb.MetricSpec
	column string  // quoted
	expr   sqlExpr // over the records
}

func (a Analytics) rollup(t Table, name string, def xdb.RollupDef) (rollup, error) {
	r := rollup{
		a:     a,
		base:  t,
		def:   def,
		table: quoted(RollupTable(t.Def.URI().Schema(), name)),
	}

	for g := range def.Groups() {
		e, ok := a.keyExpr(t, g)
		if !ok {
			return rollup{}, invalidArgument(t.Def.URI().String(), "rollup %q: cannot group by %q", name, g.Field())
		}
		r.keys = append(r.keys, rollupKey{
			spec:   g,
			column: quoted(g.Alias()),
			expr:   e,
		})
	}
	for m := range def.Metrics() {
		e, ok := a.metricExpr(t, m)
		if !ok {
			return rollup{}, invalidArgument(t.Def.URI().String(), "rollup %q: cannot compute %s of %q", name, m.Op(), m.Field())
		}
		r.metrics = append(r.metrics, rollupMetric{
			spec:   m,
			column: quoted(m.Alias()),
			expr:   e,
		})
	}
	return r, nil
}

// writeRollups returns the rollups of t that every write updates.
func (a Analytics) writeRollups(t Table) ([]rollup, error) {
	if !HasWriteRollups(t.Def) {
		return nil, nil
	}
	return a.rollupsOf(t, xdb.RollupOnWrite)
}

// rollupsOf returns the rollups of t with mode.
func (a Analytics) rollupsOf(t Table, mode xdb.RollupMode) ([]rollup, error) {
	out := make([]rollup, 0, 1)
	for name, def := range t.Def.Rollups() {
		if def.Mode() != mode {
			continue
		}
		r, err := a.rollup(t, name, def)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// --- Migrations ---

// RollupDDL returns the statements of change that create, fill, and drop the
// rollup tables of t. t describes the desired schema, or the current schema
// for [xdb.ChangeDropSchema]. A [Dialect.DDL] never receives
// [xdb.ChangeAddRollup] or [xdb.ChangeDropRollup].
func (a Analytics) RollupDDL(change xdb.Change, t Table) ([]string, error) {
	schema := change.Schema().Schema()

	switch change.Kind() {
	case xdb.ChangeAddRollup:
		return a.createRollup(t, change.Target())

	case xdb.ChangeDropRollup:
		return []string{dropRollup(schema, change.Target())}, nil

	case xdb.ChangeCreateSchema, xdb.ChangeDropSchema:
		var stmts []string
		for name := range t.Def.Rollups() {
			if change.Kind() == xdb.ChangeDropSchema {
				stmts = append(stmts, dropRollup(schema, name))
				continue
			}
			ddl, err := a.createRollup(t, name)
			if err != nil {
				return nil, err
			}
			stmts = append(stmts, ddl...)
		}
		return stmts, nil

	default:
		return nil, nil
	}
}

// IsRollupChange reports whether kind changes only a rollup table.
func IsRollupChange(kind xdb.ChangeKind) bool {
	return kind == xdb.ChangeAddRollup || kind == xdb.ChangeDropRollup
}

func dropRollup(schema, name string) string {
	return "DROP TABLE IF EXISTS " + quoted(RollupTable(schema, name))
}

func (a Analytics) createRollup(t Table, name string) ([]string, error) {
	def, ok := t.Def.Rollup(name)
	if !ok {
		return nil, invalidArgument(t.Def.URI().String(), "schema has no rollup %q", name)
	}
	r, err := a.rollup(t, name, def)
	if err != nil {
		return nil, err
	}

	columnType := a.ColumnType
	if columnType == nil {
		columnType = a.SQLType
	}
	cols := make([]string, 0, len(r.keys)+len(r.metrics))
	for _, k := range r.keys {
		cols = append(cols, "  "+k.column+" "+columnType(k.expr.kind))
	}
	for _, m := range r.metrics {
		cols = append(cols, "  "+m.column+" "+columnType(m.expr.kind))
	}

	stmts := []string{"CREATE TABLE " + r.table + " (\n" + strings.Join(cols, ",\n") + "\n)"}
	if !a.Merge {
		index := quoted(RollupTable(t.Def.URI().Schema(), name) + "_key")
		stmts = append(stmts, "CREATE UNIQUE INDEX "+index+" ON "+r.table+" ("+r.uniqueKey()+")")
	}
	if def.Mode() == xdb.RollupOnWrite {
		stmts = append(stmts, r.insertSQL(""))
	}
	return stmts, nil
}

// uniqueKey returns the index expressions that identify one group.
func (r rollup) uniqueKey() string {
	parts := make([]string, 0, 2*len(r.keys))
	for _, k := range r.keys {
		parts = append(parts, r.a.notNull(k), "("+k.column+" IS NULL)")
	}
	return strings.Join(parts, ", ")
}

// notNull returns the column of k with null as the zero value of its kind.
func (a Analytics) notNull(k rollupKey) string {
	var zero string
	switch k.expr.kind {
	case xdb.Int, xdb.Float:
		zero = "0"
	case xdb.Bool:
		zero = "(1 = 0)"
	case xdb.Time:
		zero = a.cast("'0001-01-01T00:00:00Z'", xdb.Time)
	case xdb.JSON:
		zero = a.cast("'null'", xdb.JSON)
	case xdb.Bytes:
		zero = a.cast("''", xdb.Bytes)
	default:
		zero = "''"
	}
	return "COALESCE(" + k.column + ", " + zero + ")"
}

// insertSQL returns the statement that aggregates the records that match where
// into the rollup. An empty where aggregates every record.
func (r rollup) insertSQL(where string) string {
	return "INSERT INTO " + r.table + " (" + strings.Join(r.columns(), ", ") + ") " + r.selectSQL(where)
}

// columns returns the columns of the keys and metrics, in the order of
// [rollup.selectSQL].
func (r rollup) columns() []string {
	cols := make([]string, 0, len(r.keys)+len(r.metrics))
	for _, k := range r.keys {
		cols = append(cols, k.column)
	}
	for _, m := range r.metrics {
		cols = append(cols, m.column)
	}
	return cols
}

// selectSQL returns the query that aggregates the records that match where.
func (r rollup) selectSQL(where string) string {
	exprs := make([]string, 0, len(r.keys)+len(r.metrics))
	ordinals := make([]string, 0, len(r.keys))
	for i, k := range r.keys {
		exprs = append(exprs, k.expr.sql)
		ordinals = append(ordinals, fmt.Sprint(i+1))
	}
	for _, m := range r.metrics {
		exprs = append(exprs, m.expr.sql)
	}

	query := "SELECT " + strings.Join(exprs, ", ") + " FROM " + r.base.Name
	if where != "" {
		query += " WHERE " + where
	}
	return query + " GROUP BY " + strings.Join(ordinals, ", ")
}

// --- Writes ---

// Write runs write, which changes the records ids of t, and updates every
// [xdb.RollupOnWrite] rollup of t on the same transaction.
//
// A new record is added to its group. Min and max cannot be reversed, so a
// group that loses or changes a record is computed again from the records.
//
// Writes to one schema must not run concurrently: a group that is computed
// again does not see the uncommitted records of another transaction. A backend
// without a single writer must lock the schema before it calls Write.
func (a Analytics) Write(ctx context.Context, q Querier, t Table, ids []string, write func() error) error {
	rollups, err := a.writeRollups(t)
	if err != nil {
		return err
	}
	if len(rollups) == 0 {
		return write()
	}

	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	stale := make([][][]any, len(rollups))
	for i, r := range rollups {
		if stale[i], err = r.groupsOf(ctx, q, ids); err != nil {
			return err
		}
	}

	if err := write(); err != nil {
		return err
	}

	for i, r := range rollups {
		if err := r.add(ctx, q, ids); err != nil {
			return err
		}
		for _, key := range stale[i] {
			if err := r.recompute(ctx, q, key); err != nil {
				return err
			}
		}
	}
	return nil
}

// AddLog adds the records of the log t with a seq from first to last, which
// one append stored at ts, to every [xdb.RollupOnWrite] rollup of t. Appends to
// one log must not run concurrently.
func (a Analytics) AddLog(ctx context.Context, q Querier, t Table, first, last int64, ts time.Time) error {
	rollups, err := a.writeRollups(t)
	if err != nil {
		return err
	}

	for _, r := range rollups {
		at, err := a.EncodeValue(xdb.TimeVal(ts))
		if err != nil {
			return err
		}
		b := newBuilder(a)
		where := "_ts = " + b.bind(at) + " AND seq >= " + b.bind(first) + " AND seq <= " + b.bind(last)
		if err := q.Exec(ctx, r.addSQL(where), b.args...); err != nil {
			return err
		}
	}
	return nil
}

// RebuildOnCompact computes every [xdb.RollupOnCompact] rollup of t again from
// its records, and returns how many there are. No other transaction may
// rebuild them until this one ends.
func (a Analytics) RebuildOnCompact(ctx context.Context, q Querier, t Table) (int, error) {
	rollups, err := a.rollupsOf(t, xdb.RollupOnCompact)
	if err != nil {
		return 0, err
	}

	for _, r := range rollups {
		if err := r.rebuild(ctx, q); err != nil {
			return 0, err
		}
	}
	return len(rollups), nil
}

// PruneLog updates every [xdb.RollupOnWrite] rollup of the log t after a prune
// with opts. t holds the records that are left. No other transaction may write
// to t until this one ends.
//
// A time cutoff that starts a bucket of _ts removes whole groups, so their
// rows are deleted. Any other rollup is computed again from the records.
func (a Analytics) PruneLog(ctx context.Context, q Querier, t Table, opts xdb.PruneOptions) error {
	rollups, err := a.writeRollups(t)
	if err != nil {
		return err
	}

	for _, r := range rollups {
		prune := r.rebuild
		if bucket, ok := r.prunedBucket(opts); ok {
			prune = func(ctx context.Context, q Querier) error {
				return r.deleteBefore(ctx, q, bucket, opts.BeforeTime)
			}
		}
		if err := prune(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// prunedBucket returns a bucket of _ts that starts at the cutoff of opts, so
// that no group has records on both sides of the cutoff.
func (r rollup) prunedBucket(opts xdb.PruneOptions) (rollupKey, bool) {
	isTimeOnly := opts.BeforeSeq == 0 && !opts.BeforeTime.IsZero()
	if !isTimeOnly {
		return rollupKey{}, false
	}

	for _, k := range r.keys {
		isBucket := k.spec.Field() == "_ts" && k.spec.Interval() != ""
		if isBucket && k.spec.Interval().Truncate(opts.BeforeTime).Equal(opts.BeforeTime) {
			return k, true
		}
	}
	return rollupKey{}, false
}

// deleteBefore deletes the groups whose bucket starts before cutoff.
func (r rollup) deleteBefore(ctx context.Context, q Querier, bucket rollupKey, cutoff time.Time) error {
	at, err := r.a.EncodeValue(xdb.TimeVal(cutoff))
	if err != nil {
		return err
	}
	b := newBuilder(r.a)
	stmt := "DELETE FROM " + r.table + " WHERE " + bucket.column + " < " + b.bind(at)
	return q.Exec(ctx, stmt, b.args...)
}

// rebuild computes every group again from the records.
func (r rollup) rebuild(ctx context.Context, q Querier) error {
	if err := q.Exec(ctx, "DELETE FROM "+r.table); err != nil {
		return err
	}
	return q.Exec(ctx, r.insertSQL(""))
}

// groupsOf returns the distinct encoded group keys of the stored records ids.
func (r rollup) groupsOf(ctx context.Context, q Querier, ids []string) ([][]any, error) {
	exprs := make([]string, 0, len(r.keys))
	kinds := make([]xdb.Kind, 0, len(r.keys))
	for _, k := range r.keys {
		exprs = append(exprs, k.expr.sql)
		kinds = append(kinds, k.expr.kind)
	}

	var keys [][]any
	seen := map[string]bool{}
	for chunk := range slices.Chunk(ids, maxInChunk) {
		b := newBuilder(r.a)
		query := "SELECT DISTINCT " + strings.Join(exprs, ", ") +
			" FROM " + r.base.Name +
			" WHERE " + b.in("id", anys(chunk))

		err := q.Query(ctx, query, b.args, kinds, func(vals []any) error {
			key := make([]any, len(vals))
			for i, raw := range vals {
				v, err := r.a.DecodeValue(kinds[i], raw)
				if err != nil {
					return err
				}
				if key[i], err = r.a.EncodeValue(v); err != nil {
					return err
				}
			}

			id := fmt.Sprintf("%#v", key)
			if !seen[id] {
				seen[id] = true
				keys = append(keys, key)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// add merges the stored records ids into their groups.
func (r rollup) add(ctx context.Context, q Querier, ids []string) error {
	for chunk := range slices.Chunk(ids, maxInChunk) {
		b := newBuilder(r.a)
		stmt := r.addSQL(b.in("id", anys(chunk)))
		if err := q.Exec(ctx, stmt, b.args...); err != nil {
			return err
		}
	}
	return nil
}

// addSQL returns the statement that merges the records that match where into
// their groups.
func (r rollup) addSQL(where string) string {
	merges := make([]string, 0, len(r.metrics))
	for _, m := range r.metrics {
		merges = append(merges, m.column+" = "+r.merge(m))
	}
	set := strings.Join(merges, ", ")
	if !r.a.Merge {
		return r.insertSQL(where) + " ON CONFLICT (" + r.uniqueKey() + ") DO UPDATE SET " + set
	}

	sameGroup := make([]string, 0, len(r.keys))
	for _, k := range r.keys {
		sameGroup = append(sameGroup, r.table+"."+k.column+" IS NOT DISTINCT FROM excluded."+k.column)
	}
	columns := r.columns()
	added := make([]string, 0, len(columns))
	for _, col := range columns {
		added = append(added, "excluded."+col)
	}
	names := strings.Join(columns, ", ")
	return "MERGE INTO " + r.table +
		" USING (" + r.selectSQL(where) + ") AS excluded (" + names + ")" +
		" ON " + strings.Join(sameGroup, " AND ") +
		" WHEN MATCHED THEN UPDATE SET " + set +
		" WHEN NOT MATCHED THEN INSERT (" + names + ") VALUES (" + strings.Join(added, ", ") + ")"
}

// merge returns the value of m after an upsert. A null side has no values.
func (r rollup) merge(m rollupMetric) string {
	stored := r.table + "." + m.column
	added := "excluded." + m.column

	switch m.spec.Op() {
	case xdb.MetricMin:
		return "CASE WHEN " + stored + " IS NULL OR " + added + " < " + stored +
			" THEN " + added + " ELSE " + stored + " END"
	case xdb.MetricMax:
		return "CASE WHEN " + stored + " IS NULL OR " + added + " > " + stored +
			" THEN " + added + " ELSE " + stored + " END"
	default:
		return "COALESCE(" + stored + " + " + added + ", " + stored + ", " + added + ")"
	}
}

// recompute replaces the row of the group key with the aggregate of its
// stored records, or deletes it when the group is empty.
func (r rollup) recompute(ctx context.Context, q Querier, key []any) error {
	del := newBuilder(r.a)
	conds := make([]string, 0, 2*len(r.keys))
	for i, k := range r.keys {
		conds = append(conds, r.a.notNull(k)+" = "+r.boundKey(del, k, key[i]), nullTest(k.column, key[i]))
	}
	stmt := "DELETE FROM " + r.table + " WHERE " + strings.Join(conds, " AND ")
	if err := q.Exec(ctx, stmt, del.args...); err != nil {
		return err
	}

	ins := newBuilder(r.a)
	conds = conds[:0]
	for i, k := range r.keys {
		cond, err := r.inGroup(ins, k, key[i])
		if err != nil {
			return err
		}
		conds = append(conds, cond)
	}
	return q.Exec(ctx, r.insertSQL(strings.Join(conds, " AND ")), ins.args...)
}

// boundKey returns the index form of an encoded key value, which matches
// [Analytics.notNull].
func (r rollup) boundKey(b *builder, k rollupKey, val any) string {
	if val == nil {
		return r.a.notNull(k)
	}
	return b.bind(val)
}

func nullTest(expr string, val any) string {
	if val == nil {
		return expr + " IS NULL"
	}
	return expr + " IS NOT NULL"
}

// inGroup returns the condition for the records whose key k is val. A bucket
// is a range of its column, so that an index on the column can serve it.
func (r rollup) inGroup(b *builder, k rollupKey, val any) (string, error) {
	if val == nil {
		return k.expr.sql + " IS NULL", nil
	}
	if k.spec.Interval() == "" {
		return k.expr.sql + " = " + b.bind(val), nil
	}

	v, err := r.a.DecodeValue(xdb.Time, val)
	if err != nil {
		return "", err
	}
	start, err := v.AsTime()
	if err != nil {
		return "", err
	}

	col, _, _ := r.base.Resolve(k.spec.Field())
	cond := col + " >= " + b.bind(val)

	// The last bucket that the backend can store has no upper bound.
	end, endErr := r.a.EncodeValue(xdb.TimeVal(k.spec.Interval().Next(start)))
	if endErr == nil {
		cond += " AND " + col + " < " + b.bind(end)
	}
	return cond, nil
}

// --- Queries ---

// rollupFor returns the smallest rollup of t that gives the same rows as opts
// on the records.
func (a Analytics) rollupFor(t Table, opts xdb.AggOptions) (aggSource, bool) {
	rollups, err := a.writeRollups(t)
	if err != nil {
		return aggSource{}, false
	}

	slices.SortStableFunc(rollups, func(x, y rollup) int { return len(x.keys) - len(y.keys) })
	for _, r := range rollups {
		if r.answers(opts) {
			return r.source(), true
		}
	}
	return aggSource{}, false
}

func (r rollup) answers(opts xdb.AggOptions) bool {
	for _, g := range opts.GroupBy {
		if _, ok := r.key(g); !ok {
			return false
		}
	}
	for _, m := range opts.Metrics {
		if _, ok := r.metric(m); !ok {
			return false
		}
	}
	return opts.Filter == nil || r.answersFilter(*opts.Filter)
}

// answersFilter reports whether f has the same result for every record of a
// group, so that it can run on the group keys.
func (r rollup) answersFilter(f xdb.Filter) bool {
	if inner, ok := f.NotTerm(); ok {
		return r.answersFilter(inner)
	}
	for t := range f.AndTerms() {
		if !r.answersFilter(t) {
			return false
		}
	}
	for t := range f.OrTerms() {
		if !r.answersFilter(t) {
			return false
		}
	}

	isLeaf := f.Field() != "" || f.Op() != ""
	if !isLeaf {
		return true
	}

	k, ok := r.filterKey(f.Field())
	if !ok {
		return false
	}
	if k.spec.Interval() == "" || f.Op() == xdb.OpIsNull {
		return true
	}

	// A bucket is entirely before or after a time that starts a bucket.
	isBound := f.Op() == xdb.OpGte || f.Op() == xdb.OpLt
	operand, ok := coerce(xdb.Time, f.Value())
	if !isBound || !ok {
		return false
	}
	at, err := operand.AsTime()
	return err == nil && k.spec.Interval().Truncate(at).Equal(at)
}

// filterKey returns the key that a filter on field can read. A plain group is
// better than a bucket, and a JSON key does not keep the paths of its column.
func (r rollup) filterKey(field string) (rollupKey, bool) {
	var bucket rollupKey
	found := false
	for _, k := range r.keys {
		if k.spec.Field() != field || k.expr.kind == xdb.JSON {
			continue
		}
		if k.spec.Interval() == "" {
			return k, true
		}
		bucket, found = k, true
	}
	return bucket, found
}

func (r rollup) source() aggSource {
	return aggSource{
		table:  r.table,
		key:    r.key,
		metric: r.metric,
		resolve: func(field string) (string, xdb.Kind, bool) {
			k, ok := r.filterKey(field)
			return k.column, k.expr.kind, ok
		},
	}
}

func (r rollup) key(g xdb.GroupSpec) (sqlExpr, bool) {
	for _, k := range r.keys {
		if k.spec.Field() == g.Field() && k.spec.Interval() == g.Interval() {
			return sqlExpr{sql: k.column, kind: k.expr.kind}, true
		}
	}
	return sqlExpr{}, false
}

// metric returns the expression that combines a stored metric across groups.
func (r rollup) metric(m xdb.MetricSpec) (sqlExpr, bool) {
	for _, rm := range r.metrics {
		if rm.spec.Op() != m.Op() || rm.spec.Field() != m.Field() {
			continue
		}

		stored := sqlExpr{sql: rm.column, kind: rm.expr.kind}
		switch m.Op() {
		case xdb.MetricCount:
			return sqlExpr{sql: "COALESCE(" + r.a.sum(stored).sql + ", 0)", kind: xdb.Int}, true
		case xdb.MetricMin:
			return sqlExpr{sql: "MIN(" + rm.column + ")", kind: stored.kind}, true
		case xdb.MetricMax:
			return sqlExpr{sql: "MAX(" + rm.column + ")", kind: stored.kind}, true
		default:
			return r.a.sum(stored), true
		}
	}
	return sqlExpr{}, false
}

// quoted returns a rollup table or column name as a SQL identifier. An alias
// can be a SQL keyword, and a validated name has no quotes.
func quoted(name string) string {
	return `"` + name + `"`
}

func anys(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// withRollups runs write, which changes the records ids of l, and updates the
// rollups of l. The transaction of q is the only writer of its database.
func (s *Store) withRollups(ctx context.Context, q execer, l *layout, ids []string, write func() error) error {
	if !HasWriteRollups(l.def) {
		return write()
	}
	return s.analytics().Write(ctx, sqlQuerier{s: s, q: q}, l.analyticsTable(), ids, write)
}

// WithRollups runs write, which changes the records ids of the schema at uri
// without s, and updates the rollups of the schema. Call it on the [Store] of
// a [Store.Tx] whose transaction write uses, such as for a bulk load. Errors
// match [xdb.ErrNotFound].
func (s *Store) WithRollups(ctx context.Context, uri xdb.URI, ids []string, write func() error) error {
	return s.write(ctx, uri.NS(), func(q execer) error {
		l, err := s.layout(ctx, q, uri.SchemaURI())
		if err != nil {
			return err
		}
		return s.withRollups(ctx, q, l, ids, write)
	})
}
