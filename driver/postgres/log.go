package postgres

import (
	"context"
	"errors"
	"iter"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// An [xdb.ModeLog] schema is a column table (seq, fields..., _ts), where seq
// comes from the sequence <schema>_seq. A log with [xdb.PartitionBy] is a
// native table PARTITION BY RANGE (_ts), and an append creates the partition
// of its period when it is missing. Indexes declared on the log reach every
// partition.
//
// Appends to one log are serialized by the lock of its row in _xdb_logs, so
// records commit in seq order and a reader never sees a seq before a lower
// one. The row also keeps the last _ts, so that _ts never decreases when the
// clock steps back.

// logsTable is the per-namespace table with one row per log (schema, last_ts).
const logsTable = "_xdb_logs"

// seqIndex is the index of seq on a partitioned log, whose primary key starts
// with _ts.
const seqIndex = "_seq"

// --- Append ---

// logEntry is one record of an append. dupOf is the index of the earlier
// entry with the same key, or -1.
type logEntry struct {
	vals   map[string]xdb.Value // by attribute name
	key    string
	hasKey bool
	dupOf  int
}

// AppendRecords implements [xdb.LogDriver]. It sends the lock, the key lookup,
// and the partition check as one batch, and the inserts as another.
func (s *Driver) AppendRecords(ctx context.Context, schema xdb.URI, recs []xdb.Record) ([]xdb.Record, error) {
	if len(recs) == 0 {
		return nil, nil
	}

	var out []xdb.Record
	err := s.write(ctx, schema.NS(), func(tx pgx.Tx) error {
		l, err := s.logLayout(ctx, tx, schema)
		if err != nil {
			return err
		}
		out, err = s.appendLog(ctx, tx, l, schema, recs)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// logLayout returns the layout of the log at schema.
func (s *Driver) logLayout(ctx context.Context, q querier, schema xdb.URI) (*layout, error) {
	def, err := s.schema(ctx, q, schema)
	if err != nil {
		return nil, err
	}
	l := newLayout(def)
	if !l.log {
		return nil, schemaViolation(schema.String(), "schema %q is not a log", l.schema)
	}
	return l, nil
}

func (s *Driver) appendLog(
	ctx context.Context,
	tx pgx.Tx,
	l *layout,
	schema xdb.URI,
	recs []xdb.Record,
) ([]xdb.Record, error) {
	entries, err := l.logEntries(recs)
	if err != nil {
		return nil, err
	}
	stored, ts, err := s.openLog(ctx, tx, l, schema.NS(), entries)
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
		seqs, err := s.insertLog(ctx, tx, l, entries, fresh, ts)
		if err != nil {
			return nil, err
		}
		err = s.analytics().AddLog(ctx, pgQuerier{s: s, q: tx}, l.analyticsTable(), seqs[0], seqs[len(seqs)-1], ts)
		if err != nil {
			return nil, err
		}
		for n, i := range fresh {
			out[i], err = l.logRecord(schema, seqs[n], ts, entries[i].vals)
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

// logEntries maps recs to column values, with times truncated to
// [timePrecision], and finds the repeated keys.
func (l *layout) logEntries(recs []xdb.Record) ([]logEntry, error) {
	keyField := l.def.IdempotencyKey()
	firstByKey := map[string]int{}
	entries := make([]logEntry, len(recs))

	for i, raw := range recs {
		rec, err := truncateTimes(raw)
		if err != nil {
			return nil, err
		}
		sets, err := l.split(rec)
		if err != nil {
			return nil, err
		}
		e := logEntry{
			vals:  make(map[string]xdb.Value, len(sets)),
			dupOf: -1,
		}
		for _, cv := range sets {
			e.vals[cv.col.attr] = cv.val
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

// openLog locks log l until the transaction ends. It returns the stored
// records that have the key of an entry, by key, and the _ts of the new
// records, whose partition then exists.
func (s *Driver) openLog(
	ctx context.Context,
	tx pgx.Tx,
	l *layout,
	ns string,
	entries []logEntry,
) (map[string]xdb.Record, time.Time, error) {
	now := s.now().Truncate(timePrecision)
	stored := map[string]xdb.Record{}
	var (
		ts       time.Time
		hasTable bool
	)

	batch := &pgx.Batch{}
	lock := "UPDATE " + logsTable + " SET last_ts = greatest(last_ts, $1) WHERE schema = $2 RETURNING last_ts"
	batch.Queue(lock, now, l.schema).QueryRow(func(row pgx.Row) error {
		err := row.Scan(&ts)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("", "log %q has no row in %s", l.schema, logsTable)
		}
		return err
	})

	// The batch parses the key lookup before the wait for the row lock, and
	// another append can attach a partition during that wait. A new lock on the
	// log makes the connection read its partitions again.
	part, partitioned := l.def.Partition()
	if partitioned {
		batch.Queue("LOCK TABLE ONLY " + l.table + " IN ROW EXCLUSIVE MODE")
	}

	if keys := newKeys(entries); len(keys) > 0 {
		keyField := l.def.IdempotencyKey()
		query := l.logSelect() + " WHERE " + l.byAttr[keyField].name + " = ANY($1)"
		batch.Queue(query, keys).Query(func(rows pgx.Rows) error {
			recs, err := s.scanLog(l, ns, rows)
			for _, rec := range recs {
				v, _ := rec.Get(keyField)
				key, _ := v.AsString()
				stored[key] = rec
			}
			return err
		})
	}

	table := ""
	if partitioned {
		table = l.partitionTable(part, now)
		batch.Queue(hasTableSQL, table).QueryRow(func(row pgx.Row) error {
			return row.Scan(&hasTable)
		})
	}
	if err := s.sendBatch(ctx, tx, batch); err != nil {
		return nil, time.Time{}, err
	}
	ts = ts.UTC()
	if !partitioned {
		return stored, ts, nil
	}

	// The clock is behind the last record, whose period can be a later one.
	if later := l.partitionTable(part, ts); later != table {
		table = later
		if err := tx.QueryRow(ctx, hasTableSQL, table).Scan(&hasTable); err != nil {
			return nil, time.Time{}, s.classify(err)
		}
	}
	if hasTable {
		return stored, ts, nil
	}
	return stored, ts, s.addPartition(ctx, tx, l, table, part, ts)
}

func newKeys(entries []logEntry) []string {
	var keys []string
	for _, e := range entries {
		if e.hasKey && e.dupOf < 0 {
			keys = append(keys, e.key)
		}
	}
	return keys
}

// hasTableSQL tells whether the table with the quoted name $1 exists.
const hasTableSQL = "SELECT to_regclass($1::text) IS NOT NULL"

// partitionTable returns the quoted name of the partition that holds ts.
func (l *layout) partitionTable(part xdb.Partition, ts time.Time) string {
	return quoteIdent(l.schema + "_" + part.Interval().Suffix(ts))
}

// addPartition creates the partition of the period that holds ts. It attaches
// a complete table, because CREATE TABLE ... PARTITION OF blocks every read of
// the log until the transaction ends, and ATTACH PARTITION does not.
func (s *Driver) addPartition(
	ctx context.Context,
	tx pgx.Tx,
	l *layout,
	table string,
	part xdb.Partition,
	ts time.Time,
) error {
	start, end := part.Interval().Period(ts)
	from, err := sqlLiteral(xdb.TimeVal(start))
	if err != nil {
		return err
	}
	to, err := sqlLiteral(xdb.TimeVal(end))
	if err != nil {
		return err
	}
	return s.classify(execPipeline(ctx, tx, []string{
		"CREATE TABLE " + table + " (LIKE " + l.table + " INCLUDING ALL)",
		"ALTER TABLE " + l.table + " ATTACH PARTITION " + table + " FOR VALUES FROM (" + from + ") TO (" + to + ")",
	}))
}

// insertSizes are the row counts of one INSERT, largest first. A few fixed
// sizes keep the number of distinct prepared statements small.
var insertSizes = []int{256, 32, 4, 1}

// maxInsertArgs bounds the parameters of one INSERT, below the limit of 65535
// of the Postgres protocol.
const maxInsertArgs = 60000

// insertLog inserts the entries at the indexes fresh in one batch and returns
// their seqs in the same order.
func (s *Driver) insertLog(
	ctx context.Context,
	tx pgx.Tx,
	l *layout,
	entries []logEntry,
	fresh []int,
	ts time.Time,
) ([]int64, error) {
	cols := make([]string, 0, len(l.columns)+1)
	cols = append(cols, "_ts")
	for _, c := range l.columns {
		cols = append(cols, c.name)
	}
	insert := "INSERT INTO " + l.table + " (" + strings.Join(cols, ", ") + ") VALUES "

	seqs := make([]int64, 0, len(fresh))
	collect := func(rows pgx.Rows) error {
		for rows.Next() {
			var seq int64
			if err := rows.Scan(&seq); err != nil {
				return err
			}
			seqs = append(seqs, seq)
		}
		return rows.Err()
	}

	batch := &pgx.Batch{}
	for len(fresh) > 0 {
		size := 1
		for _, n := range insertSizes {
			fits := n <= len(fresh) && n*len(cols) <= maxInsertArgs
			if fits {
				size = n
				break
			}
		}

		b := newBuilder(s.d)
		stamp := b.bind(ts)
		tuples := make([]string, 0, size)
		for _, i := range fresh[:size] {
			marks := make([]string, 0, len(cols))
			marks = append(marks, stamp)
			for _, c := range l.columns {
				arg, err := s.d.EncodeValue(entries[i].vals[c.attr])
				if err != nil {
					return nil, err
				}
				marks = append(marks, b.bind(arg))
			}
			tuples = append(tuples, "("+strings.Join(marks, ", ")+")")
		}
		batch.Queue(insert+strings.Join(tuples, ", ")+" RETURNING seq", b.args...).Query(collect)
		fresh = fresh[size:]
	}
	if err := s.sendWrite(ctx, tx, batch); err != nil {
		return nil, err
	}
	return seqs, nil
}

// logRecord returns the stored record of an appended entry.
func (l *layout) logRecord(schema xdb.URI, seq int64, ts time.Time, vals map[string]xdb.Value) (xdb.Record, error) {
	attrs := make([]xdb.AttrValue, 0, len(vals))
	for name, v := range vals {
		if v.IsNull() {
			continue
		}
		av, err := xdb.NewAttrValue(name, v)
		if err != nil {
			return xdb.Record{}, err
		}
		attrs = append(attrs, av)
	}
	return xdb.NewLogRecord(schema.SchemaURI(), seq, ts, attrs...)
}

// --- Prune ---

// PruneRecords implements [xdb.LogDriver]. It drops every partition whose
// records are all before the cutoff, and deletes rows from the others.
func (s *Driver) PruneRecords(ctx context.Context, schema xdb.URI, opts xdb.PruneOptions) (int64, error) {
	opts = roundCutoff(opts)
	where, args, err := s.pruneWhere(opts)
	if err != nil {
		return 0, err
	}

	var pruned int64
	writeErr := s.write(ctx, schema.NS(), func(tx pgx.Tx) error {
		l, err := s.logLayout(ctx, tx, schema)
		if err != nil {
			return err
		}
		_, partitioned := l.def.Partition()
		if partitioned || sqlstore.HasWriteRollups(l.def) {
			// The lock keeps an append from adding records between the check of a
			// partition and its drop, or while the rollups are computed again.
			lock := "SELECT 1 FROM " + logsTable + " WHERE schema = $1 FOR UPDATE"
			if _, lockErr := tx.Exec(ctx, lock, l.schema); lockErr != nil {
				return s.classify(lockErr)
			}
		}

		prune := s.pruneTable
		if partitioned {
			prune = s.prunePartitions
		}
		pruned, err = prune(ctx, tx, l, where, args)
		if err != nil || pruned == 0 {
			return err
		}
		return s.analytics().PruneLog(ctx, pgQuerier{s: s, q: tx}, l.analyticsTable(), opts)
	})
	if writeErr != nil {
		return 0, writeErr
	}
	return pruned, nil
}

func (s *Driver) pruneTable(ctx context.Context, tx pgx.Tx, l *layout, where string, args []any) (int64, error) {
	tag, err := tx.Exec(ctx, "DELETE FROM "+l.table+where, args...)
	return tag.RowsAffected(), s.classify(err)
}

// roundCutoff rounds the time cutoff of opts up to [timePrecision], so that a
// stored _ts just before it still matches.
func roundCutoff(opts xdb.PruneOptions) xdb.PruneOptions {
	if !opts.BeforeTime.IsZero() {
		opts.BeforeTime = opts.BeforeTime.Add(timePrecision - 1).Truncate(timePrecision)
	}
	return opts
}

// pruneWhere returns the condition of the records that opts removes.
func (s *Driver) pruneWhere(opts xdb.PruneOptions) (string, []any, error) {
	b := newBuilder(s.d)
	var conds []string
	if opts.BeforeSeq != 0 {
		conds = append(conds, "seq < "+b.bind(opts.BeforeSeq))
	}
	if !opts.BeforeTime.IsZero() {
		conds = append(conds, "_ts < "+b.bind(opts.BeforeTime))
	}
	if len(conds) == 0 {
		return "", nil, invalidArg("prune needs a cutoff")
	}
	return " WHERE " + strings.Join(conds, " AND "), b.args, nil
}

// partitionsSQL returns the quoted names of the partitions of table $1.
const partitionsSQL = "SELECT inhrelid::regclass::text FROM pg_inherits" +
	" WHERE inhparent = to_regclass($1::text) ORDER BY 1"

func (s *Driver) prunePartitions(ctx context.Context, tx pgx.Tx, l *layout, where string, args []any) (int64, error) {
	rows, err := tx.Query(ctx, partitionsSQL, l.table)
	if err != nil {
		return 0, s.classify(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, s.classify(err)
	}

	var pruned int64
	for _, table := range tables {
		n, err := s.prunePartition(ctx, tx, table, where, args)
		if err != nil {
			return 0, err
		}
		pruned += n
	}
	return pruned, nil
}

func (s *Driver) prunePartition(ctx context.Context, tx pgx.Tx, table, where string, args []any) (int64, error) {
	// EXISTS stops at the first row, so a partition that keeps every record
	// or none costs no scan of the other rows.
	matches := strings.TrimPrefix(where, " WHERE ")
	query := "SELECT EXISTS (SELECT 1 FROM " + table + where + ")," +
		" EXISTS (SELECT 1 FROM " + table + " WHERE NOT (" + matches + "))"
	var hasOld, hasKept bool
	err := tx.QueryRow(ctx, query, append([]any{pgx.QueryExecModeExec}, args...)...).Scan(&hasOld, &hasKept)
	if err != nil {
		return 0, s.classify(err)
	}

	switch {
	case !hasOld && hasKept:
		return 0, nil
	case hasKept:
		tag, err := tx.Exec(ctx, "DELETE FROM "+table+where, append([]any{pgx.QueryExecModeExec}, args...)...)
		return tag.RowsAffected(), s.classify(err)
	}

	var n int64
	count := "SELECT count(*) FROM " + table
	if err := tx.QueryRow(ctx, count, pgx.QueryExecModeExec).Scan(&n); err != nil {
		return 0, s.classify(err)
	}
	return n, s.classify(execPipeline(ctx, tx, []string{"DROP TABLE " + table}))
}

// --- Read ---

// parseSeq returns the seq of a log record ID. An ID that is not a positive
// decimal in its shortest form names no record.
func parseSeq(id string) (int64, bool) {
	seq, err := strconv.ParseInt(id, 10, 64)
	isSeq := err == nil && seq > 0 && strconv.FormatInt(seq, 10) == id
	return seq, isSeq
}

// parseSeqs returns the seqs of the ids that name a log record.
func parseSeqs(ids []string) []int64 {
	seqs := make([]int64, 0, len(ids))
	for _, id := range ids {
		if seq, ok := parseSeq(id); ok {
			seqs = append(seqs, seq)
		}
	}
	return seqs
}

// logSelect returns the SELECT of every column of log l, without a WHERE.
func (l *layout) logSelect() string {
	return "SELECT " + strings.Join(l.selectList(""), ", ") + " FROM " + l.table
}

// scanLog decodes every row of a [layout.logSelect] query.
func (s *Driver) scanLog(l *layout, ns string, rows pgx.Rows) ([]xdb.Record, error) {
	var recs []xdb.Record
	for rows.Next() {
		dest := l.rowDest()
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		rec, err := s.decodeRow(l, ns, dest)
		if err != nil {
			return nil, err
		}
		recs = append(recs, rec)
	}
	return recs, rows.Err()
}

func (s *Driver) readLogRecord(ctx context.Context, q querier, l *layout, uri xdb.URI) (xdb.Record, error) {
	missing := notFound(uri.String(), "record not found")
	seq, ok := parseSeq(uri.ID())
	if !ok {
		return xdb.Record{}, missing
	}

	dest := l.rowDest()
	err := q.QueryRow(ctx, l.logSelect()+" WHERE seq = $1", seq).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return xdb.Record{}, missing
	}
	if err != nil {
		return xdb.Record{}, s.classify(err)
	}
	return s.decodeRow(l, uri.NS(), dest)
}

// logField returns one attribute, seq, or _ts of a log record.
func (s *Driver) logField(ctx context.Context, q querier, l *layout, uri xdb.URI) (xdb.Value, error) {
	attr := uri.Attr()
	isSystem := attr == "seq" || attr == "_ts"
	if _, isColumn := l.byAttr[attr]; !isColumn && !isSystem {
		return xdb.Value{}, invalidArgument(uri.String(), "schema %q has no field %q", l.schema, attr)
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

// decodeLogRow builds a log record from the destinations of its seq and _ts.
func decodeLogRow(l *layout, ns string, seq, ts any, attrs []xdb.AttrValue) (xdb.Record, error) {
	schema, err := xdb.NewURI(ns, l.schema, "")
	if err != nil {
		return xdb.Record{}, err
	}
	return xdb.NewLogRecord(schema, *seq.(*int64), ts.(*time.Time).UTC(), attrs...)
}

// logOrder orders by seq in place of _ts and id: both have the order of seq,
// which has an index. Fields after seq cannot change the order.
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

// logWatchBatch is the most records read by one query of a watch.
const logWatchBatch = 256

// logWatch is the state of one watch of a log. The cursor of an event is the
// seq of its record.
type logWatch struct {
	s      *Driver
	conn   *pgx.Conn
	scope  xdb.URI
	filter *xdb.Filter
	maxSeq int64
	cursor int64
}

// watchesLog reports whether scope is a log or a record of a log.
func (s *Driver) watchesLog(ctx context.Context, scope xdb.URI) (bool, error) {
	if scope.Schema() == "" {
		return false, nil
	}
	def, err := s.GetSchema(ctx, scope.SchemaURI())
	if errors.Is(err, xdb.ErrNotFound) {
		return false, nil
	}
	return def.Mode() == xdb.ModeLog, err
}

// watchLog streams the records of a log from its table. Without
// [xdb.WatchOptions.Since] it starts at the end of the log. Like
// [dialect.Watch], it holds one connection that waits for a notification, and
// ends without an error when ctx ends.
func (s *Driver) watchLog(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	return func(yield func(xdb.Event, error) bool) {
		err := s.runLogWatch(ctx, scope, opts, yield)
		if err != nil && ctx.Err() == nil {
			yield(xdb.Event{}, err)
		}
	}
}

func (s *Driver) runLogWatch(
	ctx context.Context,
	scope xdb.URI,
	opts xdb.WatchOptions,
	yield func(xdb.Event, error) bool,
) error {
	conn, err := s.d.listen(ctx, scope.NS())
	if err != nil {
		return err
	}
	defer closeConn(conn)

	w := &logWatch{
		s:      s,
		conn:   conn,
		scope:  scope,
		filter: opts.Filter,
		maxSeq: math.MaxInt64,
	}
	if err := w.start(ctx, opts.Since); err != nil {
		return err
	}
	if scope.ID() != "" {
		seq, _ := parseSeq(scope.ID())
		w.cursor = max(w.cursor, seq-1)
		w.maxSeq = seq
	}

	for {
		more, err := w.drain(ctx, yield)
		if err != nil || !more {
			return err
		}
		if err := s.d.wait(ctx, conn); err != nil || ctx.Err() != nil {
			return err
		}
	}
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

// last returns the seq of the last record.
func (w *logWatch) last(ctx context.Context) (int64, error) {
	l, err := w.s.logLayout(ctx, w.conn, w.scope.SchemaURI())
	if err != nil {
		return 0, err
	}
	var last int64
	err = w.conn.QueryRow(ctx, "SELECT COALESCE(MAX(seq), 0) FROM "+l.table).Scan(&last)
	return last, w.s.classify(err)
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

// Next implements [sqlstore.WatchReader].
func (w *logWatch) Next(ctx context.Context) ([]xdb.Event, bool, error) {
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
	return events, len(recs) == logWatchBatch, nil
}

func (w *logWatch) fetch(ctx context.Context) ([]xdb.Record, error) {
	l, err := w.s.logLayout(ctx, w.conn, w.scope.SchemaURI())
	if err != nil {
		return nil, err
	}

	// A migration can change the columns between two reads, so the query is
	// not prepared.
	query := l.logSelect() + " WHERE seq > $1 AND seq <= $2 ORDER BY seq LIMIT " + strconv.Itoa(logWatchBatch)
	rows, err := w.conn.Query(ctx, query, pgx.QueryExecModeDescribeExec, w.cursor, w.maxSeq)
	if err != nil {
		return nil, w.s.classify(err)
	}
	defer rows.Close()

	recs, err := w.s.scanLog(l, w.scope.NS(), rows)
	return recs, w.s.classify(err)
}

func logEvent(rec xdb.Record) (xdb.Event, error) {
	data, err := encodeAttrsJSON(recordAttrs(rec))
	if err != nil {
		return xdb.Event{}, err
	}
	return xdb.NewEvent(rec.URI().ID(), xdb.EventAppend, rec.URI(), 0, data, rec.Timestamp()), nil
}
