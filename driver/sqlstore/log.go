package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// An [xdb.ModeLog] schema is stored in a column table with the columns
// (seq, fields..., _ts). [Dialect.DDL] creates that table with seq as its
// integer primary key.
//
// Appends to one log are serialized by the write lock of its row in
// _xdb_log_seq, so records commit in seq order and a reader never sees a seq
// before a lower one. The row also keeps the last _ts, so that _ts never
// decreases when the clock steps back.
//
// A log with [xdb.PartitionBy] has one such table per period, listed in
// _xdb_partitions, and a view with the name of the schema for plain SQL
// clients. The _ts and seq ranges of its partitions never overlap. [Store]
// expands every partition change itself, so a dialect sees only plain log
// tables.
const (
	// LogSeqTable is the per-namespace table with one row per log
	// (schema, next_seq, last_ts).
	LogSeqTable = "_xdb_log_seq"

	// PartitionsTable is the per-namespace table with one row per log
	// partition (schema, table_name, min_ts, max_ts, min_seq, max_seq).
	// max_ts is exclusive, and max_seq is NULL for the partition that takes
	// new records.
	PartitionsTable = "_xdb_partitions"
)

// maxUnionTerms bounds the terms of one UNION ALL. SQLite recurses over the
// terms when it pushes a WHERE into them: the WebAssembly build of driver/sqlite
// overflows its stack near 300 terms, below SQLITE_MAX_COMPOUND_SELECT.
const maxUnionTerms = 50

// SetClock replaces the clock that stamps records, such as in a test of time
// partitions. Call it before s is in use.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// --- Partitions ---

// partition is one row of [PartitionsTable].
type partition struct {
	table  string
	minTS  time.Time
	maxTS  time.Time // exclusive
	minSeq int64
	maxSeq int64 // math.MaxInt64 for the open partition
}

// logBounds is a range of records that a query can match. The zero time means
// no bound.
type logBounds struct {
	minSeq int64
	maxSeq int64
	minTS  time.Time
	maxTS  time.Time // inclusive
}

func allRecords() logBounds {
	return logBounds{
		minSeq: 1,
		maxSeq: math.MaxInt64,
	}
}

func seqBounds(minSeq, maxSeq int64) logBounds {
	return logBounds{
		minSeq: minSeq,
		maxSeq: maxSeq,
	}
}

// overlaps reports whether p can hold a record in b.
func (b logBounds) overlaps(p partition) bool {
	seqOverlaps := p.minSeq <= b.maxSeq && p.maxSeq >= b.minSeq
	startsInTime := b.maxTS.IsZero() || !p.minTS.After(b.maxTS)
	endsInTime := b.minTS.IsZero() || p.maxTS.After(b.minTS)
	return seqOverlaps && startsInTime && endsInTime
}

// filterBounds returns bounds that hold every record that f matches. It uses
// the seq and _ts comparisons that f requires, and ignores every other term.
func filterBounds(f *xdb.Filter) logBounds {
	b := allRecords()
	if f != nil {
		b.narrow(*f)
	}
	return b
}

func (b *logBounds) narrow(f xdb.Filter) {
	for t := range f.AndTerms() {
		b.narrow(t)
	}

	switch f.Field() {
	case "seq":
		b.narrowSeq(f)
	case "_ts":
		b.narrowTS(f)
	}
}

func (b *logBounds) narrowSeq(f xdb.Filter) {
	n, ok := seqOperand(f.Value())
	if !ok {
		return
	}

	switch f.Op() {
	case xdb.OpEq:
		b.minSeq = max(b.minSeq, n)
		b.maxSeq = min(b.maxSeq, n)
	case xdb.OpGt, xdb.OpGte:
		b.minSeq = max(b.minSeq, n)
	case xdb.OpLt, xdb.OpLte:
		b.maxSeq = min(b.maxSeq, n)
	}
}

// seqOperand returns the integer operand of a seq comparison. A float gives
// no bound.
func seqOperand(v xdb.Value) (int64, bool) {
	n, err := v.AsInt()
	return n, err == nil
}

func (b *logBounds) narrowTS(f xdb.Filter) {
	v, ok := coerce(xdb.Time, f.Value())
	if !ok {
		return
	}
	t, err := v.AsTime()
	if err != nil {
		return
	}

	isLower := f.Op() == xdb.OpEq || f.Op() == xdb.OpGt || f.Op() == xdb.OpGte
	isUpper := f.Op() == xdb.OpEq || f.Op() == xdb.OpLt || f.Op() == xdb.OpLte
	if isLower && (b.minTS.IsZero() || t.After(b.minTS)) {
		b.minTS = t
	}
	if isUpper && (b.maxTS.IsZero() || t.Before(b.maxTS)) {
		b.maxTS = t
	}
}

// readPartitions returns the partitions of schema in time order.
func (s *Store) readPartitions(ctx context.Context, q execer, schema string) ([]partition, error) {
	b := newBuilder(s.dialect)
	query := "SELECT table_name, min_ts, max_ts, min_seq, max_seq FROM " + PartitionsTable +
		" WHERE schema = " + b.bind(schema) + " ORDER BY min_seq, min_ts"

	rows, err := q.QueryContext(ctx, query, b.args...)
	if err != nil {
		return nil, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var parts []partition
	for rows.Next() {
		var (
			p                              partition
			minTS, maxTS, minSeq, maxSeqAt any
		)
		if err := rows.Scan(&p.table, &minTS, &maxTS, &minSeq, &maxSeqAt); err != nil {
			return nil, s.classify(err)
		}
		if err := s.decodePartition(&p, minTS, maxTS, minSeq, maxSeqAt); err != nil {
			return nil, err
		}
		parts = append(parts, p)
	}
	return parts, s.classify(rows.Err())
}

func (s *Store) decodePartition(p *partition, minTS, maxTS, minSeq, maxSeq any) error {
	var errs [4]error
	p.minTS, errs[0] = s.decodeTime(minTS)
	p.maxTS, errs[1] = s.decodeTime(maxTS)
	p.minSeq, errs[2] = s.decodeInt(minSeq)
	p.maxSeq, errs[3] = s.decodeInt(maxSeq)
	if maxSeq == nil {
		p.maxSeq = math.MaxInt64
	}
	return errors.Join(errs[:]...)
}

// partitionsOf returns the partitions of every partitioned log in defs, by
// schema name.
func (s *Store) partitionsOf(ctx context.Context, q execer, defs []xdb.SchemaDef) (map[string][]partition, error) {
	out := map[string][]partition{}
	for _, def := range defs {
		if _, ok := def.Partition(); !ok {
			continue
		}

		name := def.URI().Schema()
		parts, err := s.readPartitions(ctx, q, name)
		if err != nil {
			return nil, err
		}
		out[name] = parts
	}
	return out, nil
}

// over returns l with its table replaced by the tables of parts, so that a
// query on the result reads only them.
func (l *layout) over(d Dialect, parts []partition) *layout {
	cp := *l
	switch len(parts) {
	case 0:
		cp.table = "(" + l.emptySelect(d) + ") AS " + l.name
	case 1:
		cp.table = parts[0].table
	default:
		cp.table = "(" + l.unionAll(parts) + ") AS " + l.name
	}
	return &cp
}

// emptySelect returns a SELECT of the columns of l that has no rows. The
// columns have their types, because DuckDB picks functions by type.
func (l *layout) emptySelect(d Dialect) string {
	kinds := l.logKinds()
	cols := make([]string, len(l.selectCols))
	for i, c := range l.selectCols {
		cols[i] = "CAST(NULL AS " + d.SQLType(kinds[i]) + ") AS " + c
	}
	return "SELECT " + strings.Join(cols, ", ") + " WHERE 1 = 0"
}

// logKinds returns the kind of each column of [layout.selectList] of a log.
func (l *layout) logKinds() []xdb.Kind {
	kinds := make([]xdb.Kind, 0, len(l.selectCols))
	kinds = append(kinds, xdb.Int)
	for _, c := range l.columns {
		kinds = append(kinds, c.kind)
	}
	return append(kinds, xdb.Time)
}

func (l *layout) unionAll(parts []partition) string {
	terms := make([]string, len(parts))
	for i, p := range parts {
		terms[i] = "SELECT " + l.selectCSV + " FROM " + p.table
	}

	for len(terms) > maxUnionTerms {
		var groups []string
		for start := 0; start < len(terms); start += maxUnionTerms {
			end := min(start+maxUnionTerms, len(terms))
			group := strings.Join(terms[start:end], " UNION ALL ")
			groups = append(groups, "SELECT "+l.selectCSV+" FROM ("+group+") AS g")
		}
		terms = groups
	}
	return strings.Join(terms, " UNION ALL ")
}

// readLog runs the read fn on the tables of log l that can hold a record in
// b. A partitioned log reads in one snapshot, so a concurrent prune cannot
// drop a table between the two queries.
func (s *Store) readLog(
	ctx context.Context,
	q execer,
	l *layout,
	ns string,
	b logBounds,
	fn func(q execer, l *layout) error,
) error {
	if !l.partitioned() {
		return fn(q, l)
	}

	return s.snapshot(ctx, q, ns, func(q execer) error {
		parts, err := s.readPartitions(ctx, q, l.name)
		if err != nil {
			return err
		}

		var hit []partition
		for _, p := range parts {
			if b.overlaps(p) {
				hit = append(hit, p)
			}
		}
		return fn(q, l.over(s.dialect, hit))
	})
}

// snapshot runs fn in a read-only transaction on namespace ns. When q is
// already a transaction, it runs fn on q: a second transaction deadlocks a
// single-connection database, and cannot see the writes of the first.
func (s *Store) snapshot(ctx context.Context, q execer, ns string, fn func(q execer) error) error {
	switch q.(type) {
	case *stmtTx, *sql.Tx:
		return fn(q)
	}
	db, err := s.db(ctx, ns)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return s.classify(err)
	}
	defer func() { _ = tx.Rollback() }()
	return fn(tx)
}

// --- Append ---

// logEntry is one record of an append. dupOf is the index of the earlier
// entry with the same key, or -1.
type logEntry struct {
	vals   map[string]xdb.Value // by column name
	key    string
	hasKey bool
	dupOf  int
}

// LogRows are the new rows of one append. They all go into one table.
type LogRows struct {
	Table   string
	Columns []string   // seq, the declared columns, and _ts
	Kinds   []xdb.Kind // of Columns
	Len     int

	// Row returns the values of row n, from 0, as [Exprs.EncodeValue] encodes
	// them.
	Row func(n int) ([]any, error)
}

// AppendRecords implements [xdb.LogDriver].
func (s *Store) AppendRecords(ctx context.Context, schema xdb.URI, recs []xdb.Record) ([]xdb.Record, error) {
	return s.appendRecords(ctx, schema, recs, s.insertLog)
}

// AppendRecordsWith is [Store.AppendRecords] with insert in place of the INSERT
// statements of s, such as for a bulk load. insert runs after s reserved the
// seqs and created the table, and before s updates the rollups. Call it on the
// [Store] of a [Store.Tx] whose transaction insert uses.
func (s *Store) AppendRecordsWith(
	ctx context.Context,
	schema xdb.URI,
	recs []xdb.Record,
	insert func(ctx context.Context, rows LogRows) error,
) ([]xdb.Record, error) {
	return s.appendRecords(ctx, schema, recs, func(ctx context.Context, _ execer, rows LogRows) error {
		return s.classify(insert(ctx, rows))
	})
}

// logInsert inserts rows on the transaction q.
type logInsert func(ctx context.Context, q execer, rows LogRows) error

func (s *Store) appendRecords(
	ctx context.Context,
	schema xdb.URI,
	recs []xdb.Record,
	insert logInsert,
) ([]xdb.Record, error) {
	if len(recs) == 0 {
		return nil, nil
	}

	var out []xdb.Record
	err := s.write(ctx, schema.NS(), func(q execer) error {
		l, err := s.logLayout(ctx, q, schema)
		if err != nil {
			return err
		}
		out, err = s.appendLog(ctx, q, l, schema, recs, insert)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// logLayout returns the layout of the log at schema.
func (s *Store) logLayout(ctx context.Context, q execer, schema xdb.URI) (*layout, error) {
	l, err := s.layout(ctx, q, schema)
	if err != nil {
		return nil, err
	}
	if !l.log {
		return nil, schemaViolation(schema.String(), "schema %q is not a log", l.name)
	}
	return l, nil
}

func (s *Store) appendLog(
	ctx context.Context,
	q execer,
	l *layout,
	schema xdb.URI,
	recs []xdb.Record,
	insert logInsert,
) ([]xdb.Record, error) {
	entries, err := l.logEntries(recs)
	if err != nil {
		return nil, err
	}
	stored, err := s.storedKeys(ctx, q, l, schema.NS(), entries)
	if err != nil {
		return nil, err
	}

	out := make([]xdb.Record, len(entries))
	var fresh []int
	for i, e := range entries {
		rec, isStored := stored[e.key]
		switch {
		case e.hasKey && isStored:
			out[i] = rec
		case e.dupOf < 0:
			fresh = append(fresh, i)
		}
	}

	if len(fresh) > 0 {
		first, ts, err := s.reserveSeq(ctx, q, l, len(fresh))
		if err != nil {
			return nil, err
		}
		table, err := s.openPartition(ctx, q, l, first, ts)
		if err != nil {
			return nil, err
		}
		rows, err := s.logRows(l, table, entries, fresh, first, ts)
		if err != nil {
			return nil, err
		}
		err = insert(ctx, q, rows)
		if err != nil {
			return nil, err
		}

		stored := l.over(s.dialect, []partition{{table: table}}).analyticsTable()
		last := first + int64(len(fresh)) - 1
		err = s.analytics().AddLog(ctx, sqlQuerier{s: s, q: q}, stored, first, last, ts)
		if err != nil {
			return nil, err
		}
		for n, i := range fresh {
			out[i], err = l.logRecord(schema, first+int64(n), ts, entries[i].vals)
			if err != nil {
				return nil, err
			}
		}
	}

	for i, e := range entries {
		if e.dupOf >= 0 {
			out[i] = out[e.dupOf]
		}
	}
	return out, nil
}

// logEntries maps recs to column values and finds the repeated keys.
func (l *layout) logEntries(recs []xdb.Record) ([]logEntry, error) {
	keyField := l.def.IdempotencyKey()
	firstByKey := map[string]int{}

	entries := make([]logEntry, len(recs))
	for i, rec := range recs {
		sets, err := l.split(rec)
		if err != nil {
			return nil, err
		}

		e := logEntry{
			vals:  make(map[string]xdb.Value, len(sets)),
			dupOf: -1,
		}
		for _, cv := range sets {
			e.vals[cv.col.name] = cv.val
		}

		if key := e.vals[keyField]; keyField != "" && !key.IsNull() {
			e.key, _ = key.AsString()
			e.hasKey = true
			if first, repeated := firstByKey[e.key]; repeated {
				e.dupOf = first
			} else {
				firstByKey[e.key] = i
			}
		}
		entries[i] = e
	}
	return entries, nil
}

// storedKeys returns the stored records that have the key of an entry, by key.
func (s *Store) storedKeys(
	ctx context.Context,
	q execer,
	l *layout,
	ns string,
	entries []logEntry,
) (map[string]xdb.Record, error) {
	var keys []any
	for _, e := range entries {
		if e.hasKey && e.dupOf < 0 {
			keys = append(keys, e.key)
		}
	}

	stored := map[string]xdb.Record{}
	if len(keys) == 0 {
		return stored, nil
	}

	keyField := l.def.IdempotencyKey()
	err := s.readLog(ctx, q, l, ns, allRecords(), func(q execer, l *layout) error {
		for start := 0; start < len(keys); start += maxInChunk {
			chunk := keys[start:min(start+maxInChunk, len(keys))]
			b := newBuilder(s.dialect)
			recs, err := s.queryLog(ctx, q, l, ns, b, " WHERE "+b.in(keyField, chunk))
			if err != nil {
				return err
			}
			for _, rec := range recs {
				v, _ := rec.Get(keyField)
				key, _ := v.AsString()
				stored[key] = rec
			}
		}
		return nil
	})
	return stored, err
}

// reserveSeq takes the next n seqs of log l and returns the first of them and
// the _ts of the records.
func (s *Store) reserveSeq(ctx context.Context, q execer, l *layout, n int) (int64, time.Time, error) {
	now, err := s.encodeNow()
	if err != nil {
		return 0, time.Time{}, err
	}

	b := newBuilder(s.dialect)
	query := "UPDATE " + LogSeqTable + " SET next_seq = next_seq + " + b.bind(int64(n)) +
		", last_ts = CASE WHEN last_ts > " + b.bind(now) + " THEN last_ts ELSE " + b.bind(now) + " END" +
		" WHERE schema = " + b.bind(l.name) + " RETURNING next_seq, last_ts"

	next, ts, err := s.scanStamp(q.QueryRowContext(ctx, query, b.args...))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, notFound("", "log %q has no row in %s", l.name, LogSeqTable)
	}
	if err != nil {
		return 0, time.Time{}, err
	}
	return next - int64(n), ts, nil
}

// openPartition returns the table that takes the records from seq first at
// ts. When ts is in a new period, it closes the last partition, and creates
// the next one.
func (s *Store) openPartition(ctx context.Context, q execer, l *layout, first int64, ts time.Time) (string, error) {
	part, partitioned := l.def.Partition()
	if !partitioned {
		return l.table, nil
	}

	table := l.name + "_" + part.Interval().Suffix(ts)
	parts, err := s.readPartitions(ctx, q, l.name)
	if err != nil {
		return "", err
	}
	for _, p := range parts {
		if p.table == table {
			return table, nil
		}
	}

	start, end := part.Interval().Period(ts)
	if err := s.addPartition(ctx, q, l, table, start, end, first); err != nil {
		return "", err
	}
	return table, s.replaceView(ctx, q, l, append(parts, partition{table: table}))
}

func (s *Store) addPartition(
	ctx context.Context,
	q execer,
	l *layout,
	table string,
	start time.Time,
	end time.Time,
	first int64,
) error {
	tableDef, err := partitionDef(l.def, table)
	if err != nil {
		return err
	}
	create := xdb.NewChange(xdb.ChangeCreateSchema, tableDef.URI(), "", "create partition "+table, false)
	stmts, err := s.dialect.DDL(create, &tableDef)
	if err != nil {
		return err
	}
	err = s.execAll(ctx, q, stmts)
	if err != nil {
		return err
	}

	b := newBuilder(s.dialect)
	closeLast := "UPDATE " + PartitionsTable + " SET max_seq = " + b.bind(first-1) +
		" WHERE schema = " + b.bind(l.name) + " AND max_seq IS NULL"
	_, err = q.ExecContext(ctx, closeLast, b.args...)
	if err != nil {
		return s.classify(err)
	}

	minTS, err := s.dialect.EncodeValue(xdb.TimeVal(start))
	if err != nil {
		return err
	}
	maxTS, err := s.dialect.EncodeValue(xdb.TimeVal(end))
	if err != nil {
		return err
	}
	b = newBuilder(s.dialect)
	add := "INSERT INTO " + PartitionsTable + " (schema, table_name, min_ts, max_ts, min_seq) VALUES (" +
		b.binds(l.name, table, minTS, maxTS, first) + ")"
	_, err = q.ExecContext(ctx, add, b.args...)
	return s.classify(err)
}

func (s *Store) replaceView(ctx context.Context, q execer, l *layout, parts []partition) error {
	return s.execAll(ctx, q, []string{
		dropView(l.name),
		l.createView(s.dialect, parts),
	})
}

func dropView(name string) string {
	return "DROP VIEW IF EXISTS " + name
}

// createView returns the view of a partitioned log over parts.
func (l *layout) createView(d Dialect, parts []partition) string {
	query := l.emptySelect(d)
	if len(parts) > 0 {
		query = l.unionAll(parts)
	}
	return "CREATE VIEW " + l.name + " AS " + query
}

// insertSizes are the row counts of one INSERT, largest first. A few fixed
// sizes keep the number of distinct prepared statements small.
var insertSizes = []int{256, 32, 4, 1}

// maxInsertArgs bounds the parameters of one INSERT, below the SQLite default
// SQLITE_MAX_VARIABLE_NUMBER of 32766.
const maxInsertArgs = 30000

// logRows returns the rows of the entries at the indexes fresh, from seq first
// on.
func (s *Store) logRows(
	l *layout,
	table string,
	entries []logEntry,
	fresh []int,
	first int64,
	ts time.Time,
) (LogRows, error) {
	stamp, err := s.dialect.EncodeValue(xdb.TimeVal(ts))
	if err != nil {
		return LogRows{}, err
	}

	row := func(n int) ([]any, error) {
		vals := entries[fresh[n]].vals
		args := make([]any, 0, len(l.selectCols))
		args = append(args, first+int64(n))
		for _, c := range l.columns {
			arg, err := s.dialect.EncodeValue(vals[c.name])
			if err != nil {
				return nil, err
			}
			args = append(args, arg)
		}
		return append(args, stamp), nil
	}
	return LogRows{
		Table:   table,
		Columns: l.selectCols,
		Kinds:   l.logKinds(),
		Len:     len(fresh),
		Row:     row,
	}, nil
}

// insertLog inserts rows with INSERT statements.
func (s *Store) insertLog(ctx context.Context, q execer, rows LogRows) error {
	columns := strings.Join(rows.Columns, ", ")

	done := 0
	for done < rows.Len {
		size := 1
		for _, n := range insertSizes {
			fits := n <= rows.Len-done && n*len(rows.Columns) <= maxInsertArgs
			if fits {
				size = n
				break
			}
		}

		b := newBuilder(s.dialect)
		tuples := make([]string, 0, size)
		for n := done; n < done+size; n++ {
			args, err := rows.Row(n)
			if err != nil {
				return err
			}
			tuples = append(tuples, "("+b.binds(args...)+")")
		}

		query := "INSERT INTO " + rows.Table + " (" + columns + ") VALUES " + strings.Join(tuples, ", ")
		if _, err := q.ExecContext(ctx, query, b.args...); err != nil {
			return s.classify(err)
		}
		done += size
	}
	return nil
}

// logRecord returns the stored record of an appended entry.
func (l *layout) logRecord(schema xdb.URI, seq int64, ts time.Time, vals map[string]xdb.Value) (xdb.Record, error) {
	attrs := make([]xdb.AttrValue, 0, len(vals))
	for _, c := range l.columns {
		v := vals[c.name]
		if v.IsNull() {
			continue
		}
		av, err := xdb.NewAttrValue(c.attr, v)
		if err != nil {
			return xdb.Record{}, err
		}
		attrs = append(attrs, av)
	}
	return xdb.NewLogRecord(schema.SchemaURI(), seq, ts, attrs...)
}

// --- Prune ---

// PruneRecords implements [xdb.LogDriver]. It drops every partition that is
// fully before the cutoff, and deletes rows from the others.
func (s *Store) PruneRecords(ctx context.Context, schema xdb.URI, opts xdb.PruneOptions) (int64, error) {
	var pruned int64
	err := s.write(ctx, schema.NS(), func(q execer) error {
		l, err := s.logLayout(ctx, q, schema)
		if err != nil {
			return err
		}
		if !l.partitioned() {
			pruned, err = s.pruneRows(ctx, q, l.table, opts)
			if err != nil || pruned == 0 {
				return err
			}
			return s.analytics().PruneLog(ctx, sqlQuerier{s: s, q: q}, l.analyticsTable(), opts)
		}
		pruned, err = s.prunePartitions(ctx, q, l, opts)
		return err
	})
	if err != nil {
		return 0, err
	}
	return pruned, nil
}

func (s *Store) prunePartitions(ctx context.Context, q execer, l *layout, opts xdb.PruneOptions) (int64, error) {
	parts, err := s.readPartitions(ctx, q, l.name)
	if err != nil {
		return 0, err
	}
	next, err := s.nextSeq(ctx, q, l.name)
	if err != nil {
		return 0, err
	}

	var pruned int64
	var kept []partition
	for _, p := range parts {
		lastSeq := min(p.maxSeq, next-1)
		allSeq := opts.BeforeSeq == 0 || lastSeq < opts.BeforeSeq
		allTime := opts.BeforeTime.IsZero() || !p.maxTS.After(opts.BeforeTime)
		noSeq := opts.BeforeSeq != 0 && p.minSeq >= opts.BeforeSeq
		noTime := !opts.BeforeTime.IsZero() && !p.minTS.Before(opts.BeforeTime)

		var n int64
		switch {
		case noSeq || noTime:
			kept = append(kept, p)
		case allSeq && allTime:
			n, err = s.dropPartition(ctx, q, l, p)
		default:
			kept = append(kept, p)
			n, err = s.pruneRows(ctx, q, p.table, opts)
		}
		if err != nil {
			return 0, err
		}
		pruned += n
	}

	if len(kept) < len(parts) {
		if err := s.replaceView(ctx, q, l, kept); err != nil {
			return 0, err
		}
	}
	if pruned == 0 {
		return 0, nil
	}
	rest := l.over(s.dialect, kept).analyticsTable()
	return pruned, s.analytics().PruneLog(ctx, sqlQuerier{s: s, q: q}, rest, opts)
}

// dropPartition drops p and returns how many records it held.
func (s *Store) dropPartition(ctx context.Context, q execer, l *layout, p partition) (int64, error) {
	n, err := s.count(ctx, q, "SELECT COUNT(*) FROM "+p.table, nil)
	if err != nil {
		return 0, err
	}

	// The view reads the table, so it goes first.
	stmts := []string{
		dropView(l.name),
		"DROP TABLE " + p.table,
	}
	if err := s.execAll(ctx, q, stmts); err != nil {
		return 0, err
	}

	b := newBuilder(s.dialect)
	query := "DELETE FROM " + PartitionsTable + " WHERE schema = " + b.bind(l.name) +
		" AND table_name = " + b.bind(p.table)
	if _, err := q.ExecContext(ctx, query, b.args...); err != nil {
		return 0, s.classify(err)
	}
	return int64(n), nil
}

func (s *Store) pruneRows(ctx context.Context, q execer, table string, opts xdb.PruneOptions) (int64, error) {
	b := newBuilder(s.dialect)
	var conds []string
	if opts.BeforeSeq != 0 {
		conds = append(conds, "seq < "+b.bind(opts.BeforeSeq))
	}
	if !opts.BeforeTime.IsZero() {
		cutoff, err := s.dialect.EncodeValue(xdb.TimeVal(opts.BeforeTime))
		if err != nil {
			return 0, err
		}
		conds = append(conds, "_ts < "+b.bind(cutoff))
	}
	if len(conds) == 0 {
		return 0, invalidArgument("", "prune needs a cutoff")
	}

	res, err := q.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+strings.Join(conds, " AND "), b.args...)
	if err != nil {
		return 0, s.classify(err)
	}
	n, err := res.RowsAffected()
	return n, s.classify(err)
}

// nextSeq returns the seq that the next record of log name gets.
func (s *Store) nextSeq(ctx context.Context, q execer, name string) (int64, error) {
	b := newBuilder(s.dialect)
	query := "SELECT next_seq FROM " + LogSeqTable + " WHERE schema = " + b.bind(name)

	var raw any
	err := q.QueryRowContext(ctx, query, b.args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, notFound("", "log %q not found", name)
	}
	if err != nil {
		return 0, s.classify(err)
	}
	return s.decodeInt(raw)
}

// --- Read ---

// parseSeq returns the seq of a log record ID. An ID that is not a positive
// decimal in its shortest form names no record.
func parseSeq(id string) (int64, bool) {
	seq, err := strconv.ParseInt(id, 10, 64)
	isSeq := err == nil && seq > 0 && strconv.FormatInt(seq, 10) == id
	return seq, isSeq
}

func (s *Store) readLogRecord(ctx context.Context, q execer, l *layout, uri xdb.URI) (xdb.Record, error) {
	found := map[xdb.URI]xdb.Record{}
	if err := s.logReadMany(ctx, q, l, uri.NS(), []string{uri.ID()}, found); err != nil {
		return xdb.Record{}, err
	}
	rec, ok := found[uri.RecordURI()]
	if !ok {
		return xdb.Record{}, notFound(uri.String(), "record not found")
	}
	return rec, nil
}

// logReadMany adds the existing records of ids to out.
func (s *Store) logReadMany(
	ctx context.Context,
	q execer,
	l *layout,
	ns string,
	ids []string,
	out map[xdb.URI]xdb.Record,
) error {
	b := seqBounds(math.MaxInt64, 0)
	seqs := make([]any, 0, len(ids))
	for _, id := range ids {
		seq, ok := parseSeq(id)
		if !ok {
			continue
		}
		seqs = append(seqs, seq)
		b.minSeq = min(b.minSeq, seq)
		b.maxSeq = max(b.maxSeq, seq)
	}
	if len(seqs) == 0 {
		return nil
	}

	return s.readLog(ctx, q, l, ns, b, func(q execer, l *layout) error {
		for start := 0; start < len(seqs); start += maxInChunk {
			chunk := seqs[start:min(start+maxInChunk, len(seqs))]
			b := newBuilder(s.dialect)
			recs, err := s.queryLog(ctx, q, l, ns, b, " WHERE "+b.in("seq", chunk))
			if err != nil {
				return err
			}
			for _, rec := range recs {
				out[rec.URI()] = rec
			}
		}
		return nil
	})
}

// queryLog returns the records of l that the clauses of tail select. b holds
// the arguments of tail.
func (s *Store) queryLog(
	ctx context.Context,
	q execer,
	l *layout,
	ns string,
	b *builder,
	tail string,
) ([]xdb.Record, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+l.selectCSV+" FROM "+l.table+tail, b.args...)
	if err != nil {
		return nil, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var recs []xdb.Record
	dest, ptrs := scanTargets(len(l.selectCols))
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, s.classify(err)
		}
		rec, err := s.decodeRow(l, ns, dest)
		if err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	return recs, s.classify(rows.Err())
}

// logField returns one attribute, seq, or _ts of a log record.
func (s *Store) logField(ctx context.Context, q execer, l *layout, uri xdb.URI) (xdb.Value, error) {
	attr := uri.Attr()
	isSystem := attr == "seq" || attr == "_ts"
	if _, isColumn := l.byAttr[attr]; !isColumn && !isSystem {
		return xdb.Value{}, invalidArgument(uri.String(), "schema %q has no field %q", l.name, attr)
	}

	rec, err := s.readLogRecord(ctx, q, l, uri)
	if err != nil {
		return xdb.Value{}, err
	}
	v, ok := recordField(rec, attr)
	if !ok {
		return xdb.Value{}, notFound(uri.String(), "attribute %q is not set", attr)
	}
	return v, nil
}

// decodeLogRow builds a log record from its scanned seq and _ts.
func (s *Store) decodeLogRow(l *layout, ns string, seqRaw, tsRaw any, attrs []xdb.AttrValue) (xdb.Record, error) {
	seq, err := s.decodeInt(seqRaw)
	if err != nil {
		return xdb.Record{}, err
	}
	ts, err := s.decodeTime(tsRaw)
	if err != nil {
		return xdb.Record{}, err
	}
	schema, err := xdb.NewURI(ns, l.name, "")
	if err != nil {
		return xdb.Record{}, err
	}
	return xdb.NewLogRecord(schema, seq, ts, attrs...)
}

func (s *Store) logList(
	ctx context.Context,
	q execer,
	l *layout,
	ns string,
	opts xdb.ListOptions,
) (xdb.Page[xdb.Record], error) {
	opts.OrderBy = logOrder(opts.OrderBy)
	bounds, err := pageBounds(opts)
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	var page xdb.Page[xdb.Record]
	err = s.readLog(ctx, q, l, ns, bounds, func(q execer, l *layout) error {
		page, err = s.rowList(ctx, q, l, ns, opts)
		return err
	})
	return page, err
}

// pageBounds returns bounds that hold every record of a page: those of the
// filter and, in seq order, the records after the cursor. So each page of a
// scan reads only the partitions that are left. A page with a total counts the
// records before the cursor too.
func pageBounds(opts xdb.ListOptions) (logBounds, error) {
	b := filterBounds(opts.Filter)
	if opts.After == "" || !opts.SkipTotal {
		return b, nil
	}

	c, err := ParseCursor(opts.After, opts.OrderBy)
	if err != nil {
		return logBounds{}, err
	}
	seq, ok := parseSeq(c.ID)
	if !ok {
		return logBounds{}, invalidCursor("%q is not a log seq", c.ID)
	}

	switch {
	case len(opts.OrderBy) == 0 || opts.OrderBy[0] == "seq":
		b.minSeq = max(b.minSeq, seq)
	case opts.OrderBy[0] == "-seq":
		b.maxSeq = min(b.maxSeq, seq)
	}
	return b, nil
}

// logOrder orders by seq in place of _ts and id: both have the order of seq,
// which is the primary key. Fields after seq cannot change the order.
func logOrder(order []string) []string {
	var out []string
	for _, raw := range order {
		field, desc := strings.CutPrefix(raw, "-")
		isSeq := field == "seq" || field == "_ts" || field == "id"
		if !isSeq {
			out = append(out, raw)
			continue
		}
		if desc {
			return append(out, "-seq")
		}
		return append(out, "seq")
	}
	return out
}

// --- Watch ---

const (
	// logPollInterval is the wait between two checks of a watched log.
	logPollInterval = 25 * time.Millisecond

	// logWatchBatch is the most records read by one query of a watch.
	logWatchBatch = 256
)

// logWatch is the state of one watch of a log. The cursor of an event is the
// seq of its record.
type logWatch struct {
	s      *Store
	scope  xdb.URI
	bounds logBounds // the records in scope
	filter *xdb.Filter
	cursor int64
}

// watchesLog reports whether scope is a log or a record of a log.
func (s *Store) watchesLog(ctx context.Context, scope xdb.URI) (bool, error) {
	if scope.Schema() == "" {
		return false, nil
	}
	def, err := s.GetSchema(ctx, scope.SchemaURI())
	if errors.Is(err, xdb.ErrNotFound) {
		return false, nil
	}
	return def.Mode() == xdb.ModeLog, err
}

// watchLog streams the records of a log from its tables. Without
// [xdb.WatchOptions.Since] it starts at the end of the log. It stops without
// an error when ctx ends or s closes.
func (s *Store) watchLog(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	return s.watchSeq(ctx, func(yield func(xdb.Event, error) bool) error {
		return s.runLogWatch(ctx, scope, opts, yield)
	})
}

func (s *Store) runLogWatch(
	ctx context.Context,
	scope xdb.URI,
	opts xdb.WatchOptions,
	yield func(xdb.Event, error) bool,
) error {
	w := &logWatch{
		s:      s,
		scope:  scope,
		bounds: allRecords(),
		filter: opts.Filter,
	}
	if scope.ID() != "" {
		seq, _ := parseSeq(scope.ID())
		w.bounds = seqBounds(seq, seq)
	}
	if err := w.start(ctx, opts.Since); err != nil {
		return err
	}
	return s.poll(ctx, func() (bool, error) { return w.drain(ctx, yield) })
}

func (w *logWatch) start(ctx context.Context, since string) error {
	if since == "" {
		last, err := w.last(ctx)
		w.cursor = last
		return err
	}

	cursor, err := strconv.ParseInt(since, 10, 64)
	if err != nil || cursor < 0 {
		return invalidArgument(w.scope.String(), "invalid watch cursor %q: want a log seq", since)
	}
	w.cursor = cursor
	return nil
}

// last returns the last seq that the log assigned.
func (w *logWatch) last(ctx context.Context) (int64, error) {
	q, err := w.s.conn(ctx, w.scope.NS())
	if err != nil {
		return 0, err
	}
	next, err := w.s.nextSeq(ctx, q, w.scope.Schema())
	return next - 1, err
}

// drain yields every record after the cursor. It reports false when yield
// stops the watch.
func (w *logWatch) drain(ctx context.Context, yield func(xdb.Event, error) bool) (bool, error) {
	for {
		events, more, err := w.Next(ctx)
		if err != nil {
			return false, err
		}
		for _, ev := range events {
			if !yield(ev, nil) {
				return false, nil
			}
		}
		if !more {
			return true, nil
		}
	}
}

// Next implements [WatchReader].
func (w *logWatch) Next(ctx context.Context) ([]xdb.Event, bool, error) {
	last, err := w.last(ctx)
	if err != nil || w.cursor >= last {
		return nil, false, err
	}
	recs, err := w.fetch(ctx)
	if err != nil {
		return nil, false, err
	}

	events := make([]xdb.Event, 0, len(recs))
	for _, rec := range recs {
		w.cursor = rec.Seq()
		if w.filter != nil && !w.filter.Match(rec) {
			continue
		}
		ev, err := logEvent(rec)
		if err != nil {
			return nil, false, err
		}
		events = append(events, ev)
	}
	if len(recs) < logWatchBatch {
		w.cursor = max(w.cursor, last)
		return events, false, nil
	}
	return events, true, nil
}

func (w *logWatch) fetch(ctx context.Context) ([]xdb.Record, error) {
	ns := w.scope.NS()
	q, err := w.s.conn(ctx, ns)
	if err != nil {
		return nil, err
	}
	l, err := w.s.logLayout(ctx, q, w.scope.SchemaURI())
	if err != nil {
		return nil, err
	}

	bounds := seqBounds(max(w.bounds.minSeq, w.cursor+1), w.bounds.maxSeq)
	read := func(q execer, l *layout) ([]xdb.Record, error) {
		b := newBuilder(w.s.dialect)
		tail := " WHERE seq >= " + b.bind(bounds.minSeq) + " AND seq <= " + b.bind(bounds.maxSeq) +
			" ORDER BY seq LIMIT " + strconv.Itoa(logWatchBatch)
		return w.s.queryLog(ctx, q, l, ns, b, tail)
	}

	var recs []xdb.Record
	err = w.s.readLog(ctx, q, l, ns, bounds, func(q execer, l *layout) (err error) {
		recs, err = read(q, l)
		return err
	})
	return recs, err
}

func logEvent(rec xdb.Record) (xdb.Event, error) {
	data, err := encodeAttrsJSON(recordAttrs(rec))
	if err != nil {
		return xdb.Event{}, err
	}
	return xdb.NewEvent(rec.URI().ID(), xdb.EventAppend, rec.URI(), 0, data, rec.Timestamp()), nil
}

// --- Migrations ---

// partitionDef returns the plain log schema of the partition table of def.
func partitionDef(def xdb.SchemaDef, table string) (xdb.SchemaDef, error) {
	raw, err := json.Marshal(def)
	if err != nil {
		return xdb.SchemaDef{}, err
	}
	var obj map[string]json.RawMessage
	err = json.Unmarshal(raw, &obj)
	if err != nil {
		return xdb.SchemaDef{}, err
	}

	delete(obj, "partition")
	delete(obj, "rollups")
	obj["name"], err = json.Marshal(table)
	if err != nil {
		return xdb.SchemaDef{}, err
	}
	raw, err = json.Marshal(obj)
	if err != nil {
		return xdb.SchemaDef{}, err
	}

	var out xdb.SchemaDef
	err = json.Unmarshal(raw, &out)
	return out, err
}

// changeSQL returns the statements of change c to def: those of the schema
// tables, then those of its rollup tables. parts holds the partitions of the
// stored schema.
func (s *Store) changeSQL(c xdb.Change, def xdb.SchemaDef, parts []partition) ([]string, error) {
	stmts, err := s.tableSQL(c, def, parts)
	if err != nil {
		return nil, err
	}

	l := newLayout(def)
	if l.partitioned() {
		// A new log has no partitions. parts belong to the log that it replaces.
		if c.Kind() == xdb.ChangeCreateSchema {
			parts = nil
		}
		l = l.over(s.dialect, parts)
	}
	rollups, err := s.analytics().RollupDDL(c, l.analyticsTable())
	if err != nil {
		return nil, err
	}
	return append(stmts, rollups...), nil
}

// tableSQL returns the statements of c that change the tables of def. The
// tables of a partitioned log are its parts.
func (s *Store) tableSQL(c xdb.Change, def xdb.SchemaDef, parts []partition) ([]string, error) {
	if IsRollupChange(c.Kind()) {
		return nil, nil
	}
	if def.Mode() != xdb.ModeLog {
		return s.dialect.DDL(c, &def)
	}

	altersTables := c.Kind() != xdb.ChangeCreateSchema && c.Kind() != xdb.ChangeDropSchema
	if _, ok := s.dialect.(TableAlterer); ok && altersTables {
		return nil, nil // [Store.alterLog] did it
	}

	name := def.URI().Schema()
	_, partitioned := def.Partition()
	tables, err := tableDefs(def, parts)
	if err != nil {
		return nil, err
	}

	var stmts []string
	switch c.Kind() {
	case xdb.ChangeCreateSchema:
		stmts = s.logTables(name)
		if partitioned {
			return append(stmts, newLayout(def).createView(s.dialect, nil)), nil
		}
	case xdb.ChangeDropSchema:
		stmts = []string{"DELETE FROM " + LogSeqTable + " WHERE schema = " + quoteLiteral(name)}
		if partitioned {
			stmts = []string{
				partitionGuard(name, parts),
				dropView(name),
				"DELETE FROM " + PartitionsTable + " WHERE schema = " + quoteLiteral(name),
				stmts[0],
			}
		}
	}

	for _, tableDef := range tables {
		ddl, err := s.dialect.DDL(c, &tableDef)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, ddl...)
	}
	return stmts, nil
}

// alterLog returns the statements of a [TableAlterer] that change each table of
// the log cur to want. It returns none for any other schema or dialect.
func (s *Store) alterLog(cur, want xdb.SchemaDef, changes []xdb.Change, parts []partition) ([]string, error) {
	alterer, ok := s.dialect.(TableAlterer)
	if !ok || want.Mode() != xdb.ModeLog {
		return nil, nil
	}

	renamed := map[string]string{}
	for _, c := range changes {
		if c.Kind() == xdb.ChangeRenameField && c.Schema() == want.URI() {
			f, _ := want.Field(c.Target())
			renamed[c.Target()] = f.RenamedFrom()
		}
	}

	from, err := tableDefs(cur, parts)
	if err != nil {
		return nil, err
	}
	to, err := tableDefs(want, parts)
	if err != nil {
		return nil, err
	}

	var stmts []string
	for i := range to {
		alter, err := alterer.AlterTable(from[i], to[i], renamed)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, alter...)
	}
	return stmts, nil
}

// tableDefs returns the plain log schema of each table of the log def: its
// parts, or def itself without partitions.
func tableDefs(def xdb.SchemaDef, parts []partition) ([]xdb.SchemaDef, error) {
	if _, partitioned := def.Partition(); !partitioned {
		return []xdb.SchemaDef{def}, nil
	}

	defs := make([]xdb.SchemaDef, len(parts))
	for i, p := range parts {
		var err error
		if defs[i], err = partitionDef(def, p.table); err != nil {
			return nil, err
		}
	}
	return defs, nil
}

// logTables returns the statements that create the log catalog and the row of
// log name.
func (s *Store) logTables(name string) []string {
	text := s.dialect.SQLType(xdb.String)
	integer := s.dialect.SQLType(xdb.Int)
	timestamp := s.dialect.SQLType(xdb.Time)

	return []string{
		"CREATE TABLE IF NOT EXISTS " + LogSeqTable + " (\n" +
			"  schema " + text + " NOT NULL PRIMARY KEY,\n" +
			"  next_seq " + integer + " NOT NULL,\n" +
			"  last_ts " + timestamp + "\n" +
			")",
		"CREATE TABLE IF NOT EXISTS " + PartitionsTable + " (\n" +
			"  schema " + text + " NOT NULL,\n" +
			"  table_name " + text + " NOT NULL,\n" +
			"  min_ts " + timestamp + " NOT NULL,\n" +
			"  max_ts " + timestamp + " NOT NULL,\n" +
			"  min_seq " + integer + " NOT NULL,\n" +
			"  max_seq " + integer + ",\n" +
			"  PRIMARY KEY (schema, table_name)\n" +
			")",
		"INSERT INTO " + LogSeqTable + " (schema, next_seq) VALUES (" + quoteLiteral(name) + ", 1)",
	}
}

// guardPrefix starts the statement of [partitionGuard].
const guardPrefix = "UPDATE " + LogSeqTable + " SET next_seq = CASE "

// partitionGuard returns a statement that fails when the partitions of log
// name are not parts. A plan names each partition table, so it must not run
// after an append or a prune changed them.
func partitionGuard(name string, parts []partition) string {
	last := ""
	for _, p := range parts {
		last = max(last, p.table)
	}

	schema := quoteLiteral(name)
	return guardPrefix +
		"WHEN (SELECT COUNT(*) FROM " + PartitionsTable + " WHERE schema = " + schema + ") = " + strconv.Itoa(len(parts)) +
		" AND (SELECT COALESCE(MAX(table_name), '') FROM " + PartitionsTable + " WHERE schema = " + schema + ") = " +
		quoteLiteral(last) + " THEN next_seq END" +
		" WHERE schema = " + schema
}

// guardError explains the failure of [partitionGuard]. It returns nil for any
// other statement.
func guardError(stmt string, err error) error {
	if !strings.HasPrefix(stmt, guardPrefix) || !errors.Is(err, xdb.ErrSchemaViolation) {
		return nil
	}
	return newError(
		xdb.CodeConflict,
		xdb.ErrConflict,
		"",
		"the partitions of a log changed after the plan was made: plan again",
	)
}

var _ xdb.LogDriver = (*Store)(nil)
