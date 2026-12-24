package xdb

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ModeLog stores immutable, append-only records in typed columns, and rejects
// undeclared attributes like [ModeStrict]. The store stamps each record with
// seq, its int64 position in the log and its record ID, and with _ts, its UTC
// ingestion time. Both only grow: _ts never decreases as seq increases.
//
// A log has no _version and no _updated, declares no edges, and writes no rows
// to the shared event log. Add records with [Store.Append], and remove old
// ones with [Store.Prune].
const ModeLog Mode = "log"

const (
	// seqField and tsField are the system fields of a [ModeLog] record.
	seqField = "seq"
	tsField  = "_ts"

	// seqSuffix names the sequence of a log on Postgres.
	seqSuffix = "_seq"
)

// IdempotencyIndex is the [Change.Target] of the unique index that enforces
// the [IdempotencyKey] of a log.
const IdempotencyIndex = "_idempotency_key"

// --- Schema options ---

type indexDecl []string

func (o indexDecl) applySchema(d *SchemaDef) { d.indexes = append(d.indexes, o) }

// Index declares a non-unique index over cols, in order, on a [ModeStrict] or
// [ModeLog] schema. Each column is one of:
//
//   - a declared field name, such as "status"
//   - a dot path into a declared [JSON] field, such as "props.utm_source"
//   - "seq" or "_ts", on a [ModeLog] schema
//
// Use [Indexed] for an index on one declared field.
func Index(cols ...string) SchemaOption {
	return indexDecl(slices.Clone(cols))
}

// PartitionInterval is the length of one time partition of a log. Periods
// align to UTC.
type PartitionInterval string

// The partition intervals of [PartitionBy].
const (
	Hour  PartitionInterval = "hour"
	Day   PartitionInterval = "day"
	Month PartitionInterval = "month"
)

// Period returns the UTC period of p that holds t: start is inclusive and end
// is exclusive.
func (p PartitionInterval) Period(t time.Time) (start, end time.Time) {
	t = t.UTC()
	switch p {
	case Hour:
		start = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.UTC)
		return start, start.Add(time.Hour)
	case Month:
		start = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0)
	default:
		start = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 0, 1)
	}
}

// Suffix returns the name of the period that holds t, such as "2026_12_23".
// SQL drivers store the period in the table "<schema>_<suffix>".
func (p PartitionInterval) Suffix(t time.Time) string {
	return t.UTC().Format(p.layout())
}

func (p PartitionInterval) layout() string {
	switch p {
	case Hour:
		return "2006_01_02_15"
	case Month:
		return "2006_01"
	default:
		return "2006_01_02"
	}
}

// Partition describes how a [ModeLog] schema splits its records by time.
// Partition directly implements [SchemaOption].
type Partition struct {
	field    string
	interval PartitionInterval
}

// Field returns the partition field, which is always "_ts".
func (p Partition) Field() string { return p.field }

// Interval returns the length of one partition.
func (p Partition) Interval() PartitionInterval { return p.interval }

func (p Partition) applySchema(d *SchemaDef) { d.partition = p }

// PartitionBy splits a [ModeLog] schema into one partition per interval of
// field, which must be "_ts". Reads skip partitions outside their _ts and seq
// bounds, and [Store.Prune] drops whole partitions.
func PartitionBy(field string, interval PartitionInterval) Partition {
	return Partition{
		field:    field,
		interval: interval,
	}
}

// IdempotencyKey names a declared [String] field of a [ModeLog] schema that
// identifies a record, such as a client UUIDv7. An append with the key of a
// stored record returns that record and writes nothing. A record without a key
// is always written.
type IdempotencyKey string

func (k IdempotencyKey) applySchema(d *SchemaDef) { d.idempotencyKey = string(k) }

// Indexes iterates over the indexes of d declared with [Index], in declaration
// order. Each slice is a fresh copy of the index columns.
func (d SchemaDef) Indexes() iter.Seq[[]string] {
	return func(yield func([]string) bool) {
		for _, idx := range d.indexes {
			if !yield(slices.Clone(idx)) {
				return
			}
		}
	}
}

// Partition returns the time partitioning of d and whether d has one.
func (d SchemaDef) Partition() (Partition, bool) {
	return d.partition, d.partition != Partition{}
}

// IdempotencyKey returns the idempotency key field of d, or "" for none.
func (d SchemaDef) IdempotencyKey() string { return d.idempotencyKey }

// --- Validation ---

// validateLog checks the rules of a [ModeLog] schema, and that no other mode
// uses its options.
func validateLog(d SchemaDef, report func(string, ...any)) {
	part, partitioned := d.Partition()

	if d.Mode() != ModeLog {
		if partitioned {
			report("only a log schema can have a partition")
		}
		if d.idempotencyKey != "" {
			report("only a log schema can have an idempotency key")
		}
		return
	}

	suffix := seqSuffix
	if partitioned {
		validatePartition(part, report)
		if name := "_" + part.interval.layout(); len(name) > len(suffix) {
			suffix = name
		}
	}
	maxName := maxSQLName - len(suffix)
	if len(d.uri.schema) > maxName {
		report("log schema name %q must have at most %d bytes to fit its table names", d.uri.schema, maxName)
	}

	for name, f := range d.Fields() {
		if name == seqField {
			report("field %q is reserved: seq is the position of a log record", name)
		}
		if f.unique {
			report("log field %q cannot be unique: use IdempotencyKey to reject duplicates", name)
		}
	}
	if len(d.edges) > 0 {
		report("log schema %q must not declare edges", d.uri.schema)
	}
	validateIdempotencyKey(d, report)
}

func validatePartition(p Partition, report func(string, ...any)) {
	if p.field != tsField {
		report("partition field %q must be %q", p.field, tsField)
	}

	known := p.interval == Hour || p.interval == Day || p.interval == Month
	if !known {
		report("partition interval %q must be %q, %q, or %q", p.interval, Hour, Day, Month)
	}
}

func validateIdempotencyKey(d SchemaDef, report func(string, ...any)) {
	key := d.idempotencyKey
	if key == "" {
		return
	}

	f, ok := d.fields[key]
	switch {
	case !ok:
		report("idempotency key %q is not a declared field", key)
	case f.kind != String:
		report("idempotency key %q is a %s, want a string", key, f.kind)
	}
}

func validateIndexes(d SchemaDef, report func(string, ...any)) {
	if len(d.indexes) > 0 && d.Mode() == ModeKV {
		report("kv schema %q must not declare indexes", d.uri.schema)
		return
	}

	seen := map[string]bool{}
	for _, idx := range d.indexes {
		name := indexTarget(idx)
		if len(idx) == 0 {
			report("an index needs at least one column")
			continue
		}
		if seen[name] {
			report("index (%s) is declared twice", name)
		}
		seen[name] = true

		if _, isField := d.fields[idx[0]]; isField && len(idx) == 1 {
			report("index (%s) has one field: use Indexed on the field", name)
		}

		cols := map[string]bool{}
		for _, col := range idx {
			if cols[col] {
				report("index (%s) has column %q twice", name, col)
			}
			cols[col] = true
			validateIndexColumn(d, name, col, report)
		}
	}
}

func validateIndexColumn(d SchemaDef, name, col string, report func(string, ...any)) {
	if _, ok := d.fields[col]; ok {
		return
	}

	isSystem := col == seqField || col == tsField
	if isSystem {
		if d.Mode() != ModeLog {
			report("index (%s) column %q exists only on a log schema", name, col)
		}
		return
	}

	root, path, isPath := strings.Cut(col, ".")
	if !isPath {
		report("index (%s) column %q is not a declared field", name, col)
		return
	}
	if f, ok := d.fields[root]; !ok || f.kind != JSON {
		report("index (%s) path %q must start with a declared json field", name, col)
		return
	}
	for key := range strings.SplitSeq(path, ".") {
		if !isPathKey(key) {
			report("index (%s) path %q must have keys of [a-zA-Z0-9_]", name, col)
			return
		}
	}
}

// isPathKey reports whether s is a non-empty JSON key of [a-zA-Z0-9_], which
// every SQL dialect can inline in a path expression.
func isPathKey(s string) bool {
	for i := range len(s) {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isUpper && !isDigit && c != '_' {
			return false
		}
	}
	return s != ""
}

// checkLogNames checks the rules between a log and the other schemas of its
// namespace: a log cannot be the target of an edge, and no schema can have the
// name of a partition table or of the sequence of a log.
func checkLogNames(schemas []SchemaDef) error {
	logs := map[string]SchemaDef{}
	for _, def := range schemas {
		if def.Mode() == ModeLog {
			logs[def.uri.schema] = def
		}
	}
	if len(logs) == 0 {
		return nil
	}

	for _, def := range schemas {
		for edge, e := range def.Edges() {
			if _, isLog := logs[e.target]; isLog {
				return invalidArg(
					ErrInvalidArgument,
					def.uri.String(),
					"edge %q cannot target log schema %q: use a many edge to *",
					edge,
					e.target,
				)
			}
		}

		name := def.uri.schema
		for owner, log := range logs {
			if ownsTable(log, name) {
				return invalidArg(
					ErrInvalidArgument,
					def.uri.String(),
					"schema name %q is reserved for a table of log schema %q",
					name,
					owner,
				)
			}
		}
	}
	return nil
}

// ownsTable reports whether log uses table for its sequence or a partition.
func ownsTable(log SchemaDef, table string) bool {
	suffix, ok := strings.CutPrefix(table, log.uri.schema)
	if !ok {
		return false
	}
	if suffix == seqSuffix {
		return true
	}

	part, partitioned := log.Partition()
	if !partitioned {
		return false
	}
	_, err := time.Parse("_"+part.interval.layout(), suffix)
	return err == nil
}

// --- Diff ---

// indexTarget returns the [Change.Target] of the index over cols: the columns
// joined by ",". [Index] rejects a single field, so the target never equals
// the target of an [Indexed] field.
func indexTarget(cols []string) string {
	return strings.Join(cols, ",")
}

// recreateNote returns why moving from cur to want must drop and create the
// schema, or "" when it can be altered.
func recreateNote(cur, want SchemaDef) string {
	modeChanged := cur.Mode() != want.Mode()
	fromOrToLog := cur.Mode() == ModeLog || want.Mode() == ModeLog
	if modeChanged && fromOrToLog {
		return fmt.Sprintf("mode %s -> %s", cur.Mode(), want.Mode())
	}
	if cur.partition != want.partition {
		return fmt.Sprintf("partition %s -> %s", cur.partition, want.partition)
	}
	return ""
}

// String returns the interval of p, or "none".
func (p Partition) String() string {
	if p.interval == "" {
		return "none"
	}
	return string(p.interval)
}

// recreateSchema replaces a schema whose tables cannot be altered in place.
func recreateSchema(want SchemaDef, note string) []Change {
	name := want.uri.schema
	return []Change{
		{
			kind:        ChangeDropSchema,
			schema:      want.uri,
			detail:      "drop schema " + name + " and all its records: " + note,
			destructive: true,
		},
		{
			kind:   ChangeCreateSchema,
			schema: want.uri,
			detail: "create schema " + name + ": " + note,
		},
	}
}

// diffIndexes returns the [Index] and [IdempotencyKey] changes. The drops run
// before the field changes, because a column in an index cannot be dropped,
// and the adds run after them.
func diffIndexes(cur, want SchemaDef) (drops, adds []Change) {
	keeps := func(d SchemaDef, target string) bool {
		return slices.ContainsFunc(d.indexes, func(idx []string) bool {
			rebuild := slices.ContainsFunc(idx, func(col string) bool {
				field, _, _ := strings.Cut(col, ".")
				return columnChanged(cur, want, field)
			})
			return indexTarget(idx) == target && !rebuild
		})
	}
	for _, idx := range cur.indexes {
		target := indexTarget(idx)
		if !keeps(want, target) {
			drops = append(drops, Change{
				kind:   ChangeDropIndex,
				schema: want.uri,
				target: target,
				detail: "drop index on (" + target + ")",
			})
		}
	}
	for _, idx := range want.indexes {
		target := indexTarget(idx)
		if !keeps(cur, target) {
			adds = append(adds, Change{
				kind:   ChangeAddIndex,
				schema: want.uri,
				target: target,
				detail: "add index on (" + target + ")",
			})
		}
	}

	sameKey := cur.idempotencyKey == want.idempotencyKey
	if sameKey && !columnChanged(cur, want, want.idempotencyKey) {
		return drops, adds
	}
	if cur.idempotencyKey != "" {
		drops = append(drops, Change{
			kind:   ChangeDropIndex,
			schema: want.uri,
			target: IdempotencyIndex,
			detail: "drop idempotency key " + cur.idempotencyKey,
		})
	}
	if want.idempotencyKey != "" {
		adds = append(adds, Change{
			kind:        ChangeAddIndex,
			schema:      want.uri,
			target:      IdempotencyIndex,
			detail:      "add idempotency key " + want.idempotencyKey,
			destructive: !sameKey,
		})
	}
	return drops, adds
}

// columnChanged reports whether field exists in both schemas with a different
// column: another kind, [Required], or [Default]. SQL backends may replace
// such a column, so the indexes that use it are dropped and added again.
func columnChanged(cur, want SchemaDef, field string) bool {
	cf, inCur := cur.fields[field]
	wf, inWant := want.fields[field]
	sameColumn := cf.kind == wf.kind && cf.required == wf.required && cf.defVal == wf.defVal
	return inCur && inWant && !sameColumn
}

// --- Records ---

// NewEntry constructs a [Record] without a URI for [Store.Append], which
// stamps its URI, seq, and _ts. Errors match [ErrInvalidArgument].
func NewEntry(attrs ...AttrPair) (Record, error) {
	values := make([]AttrValue, 0, len(attrs))
	for _, pair := range attrs {
		av, err := pair.attrValue()
		if err != nil {
			return Record{}, err
		}
		values = append(values, av)
	}

	m, err := attrMap(values)
	if err != nil {
		return Record{}, err
	}
	return Record{attrs: m}, nil
}

// NewLogRecord constructs the stored [ModeLog] record seq of schema. Drivers
// use it to return appended and read records. The record ID is seq in decimal,
// and ts is stored in UTC.
// Errors match [ErrInvalidURI] or [ErrInvalidArgument].
func NewLogRecord(schema URI, seq int64, ts time.Time, attrs ...AttrValue) (Record, error) {
	isSchema := schema.Depth() == 2 && schema.attr == ""
	if !isSchema {
		return Record{}, invalidArg(ErrInvalidURI, schema.String(), "invalid URI: want a schema URI xdb://[ns]/schema")
	}
	if seq < 1 {
		return Record{}, invalidArg(ErrInvalidArgument, schema.String(), "log seq %d must be positive", seq)
	}

	uri := schema
	uri.id = strconv.FormatInt(seq, 10)
	rec, err := NewRecordWithMeta(uri, 0, time.Time{}, attrs...)
	if err != nil {
		return Record{}, err
	}
	rec.seq = seq
	rec.ts = ts.UTC()
	return rec, nil
}

// Seq returns the position of a stored [ModeLog] record in its log, or 0 for
// any other record.
func (r Record) Seq() int64 { return r.seq }

// Timestamp returns the ingestion time of a stored [ModeLog] record, or the
// zero time for any other record.
func (r Record) Timestamp() time.Time { return r.ts }

// logField returns the system field seq or _ts of a [ModeLog] record.
func logField(rec Record, field string) (Value, bool) {
	if rec.seq == 0 {
		return Value{}, false
	}

	switch field {
	case seqField:
		return IntVal(rec.seq), true
	case tsField:
		return TimeVal(rec.ts), true
	}
	return Value{}, false
}

// --- Store verbs ---

// PruneOptions holds resolved options for [Store.Prune]. A record is removed
// when it is before every cutoff that is set.
type PruneOptions struct {
	BeforeSeq  int64     // 0 means no seq cutoff
	BeforeTime time.Time // the zero time means no _ts cutoff
}

// PruneOption configures [Store.Prune].
type PruneOption interface{ applyPrune(*PruneOptions) }

// BeforeSeq removes the records with a seq below it.
type BeforeSeq int64

func (s BeforeSeq) applyPrune(p *PruneOptions) { p.BeforeSeq = int64(s) }

// BeforeTime removes the records with an _ts before it:
//
//	store.Prune(ctx, "xdb:///page_events", xdb.BeforeTime(cutoff))
//
// In [Store.Compact], it selects the records to export.
type BeforeTime time.Time

func (t BeforeTime) applyPrune(p *PruneOptions) { p.BeforeTime = time.Time(t) }

// Append adds rec to the [ModeLog] schema at schemaURI and returns the stored
// [Record], stamped with its URI, [Record.Seq], and [Record.Timestamp].
//
// Build rec with [NewEntry]. A rec with a URI must belong to the schema, and
// its ID is ignored. Append checks rec against the schema like [Store.Put].
// When the schema has an [IdempotencyKey] and a stored record has the same
// key, Append returns that record and writes nothing.
//
// Errors match [ErrSchemaViolation], or [ErrUnsupported] for a driver without
// [LogDriver].
func (s *Store) Append(ctx context.Context, schemaURI string, rec Record) (Record, error) {
	return s.ops().append(ctx, schemaURI, rec)
}

// AppendMany adds recs to the [ModeLog] schema at schemaURI in one atomic
// write, and returns the stored [Record]s in the order of recs. Every record
// is validated before any write runs. See [Store.Append].
func (s *Store) AppendMany(ctx context.Context, schemaURI string, recs []Record) ([]Record, error) {
	return s.ops().appendMany(ctx, schemaURI, recs)
}

// Prune removes old records from the [ModeLog] schema at schemaURI and returns
// how many it removed. It needs [BeforeSeq], [BeforeTime], or both; with both,
// it removes the records that are before both cutoffs.
//
// On a schema with [PartitionBy], Prune drops each partition that is fully
// before the cutoff, and deletes rows only from a partition that spans it. A
// pruned seq is never used again.
func (s *Store) Prune(ctx context.Context, schemaURI string, opts ...PruneOption) (int64, error) {
	var po PruneOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyPrune(&po)
		}
	}

	if po.BeforeSeq < 0 {
		return 0, invalidArg(ErrInvalidArgument, schemaURI, "prune seq %d must be positive", po.BeforeSeq)
	}
	noCutoff := po.BeforeSeq == 0 && po.BeforeTime.IsZero()
	if noCutoff {
		return 0, invalidArg(ErrInvalidArgument, schemaURI, "prune needs a BeforeSeq or BeforeTime cutoff")
	}

	o := s.ops()
	def, err := o.logSchema(ctx, schemaURI)
	if err != nil {
		return 0, err
	}

	ld, ok := s.drv.(LogDriver)
	if !ok {
		return 0, unsupportedOp("append logs")
	}
	return ld.PruneRecords(ctx, def.uri, po)
}

// Append adds one record inside the transaction. See [Store.Append].
func (t *Tx) Append(ctx context.Context, schemaURI string, rec Record) (Record, error) {
	return t.ops().append(ctx, schemaURI, rec)
}

// AppendMany adds records inside the transaction. See [Store.AppendMany].
func (t *Tx) AppendMany(ctx context.Context, schemaURI string, recs []Record) ([]Record, error) {
	return t.ops().appendMany(ctx, schemaURI, recs)
}

func (o ops) append(ctx context.Context, schemaURI string, rec Record) (Record, error) {
	saved, err := o.appendMany(ctx, schemaURI, []Record{rec})
	if err != nil {
		return Record{}, err
	}
	return saved[0], nil
}

func (o ops) appendMany(ctx context.Context, schemaURI string, recs []Record) ([]Record, error) {
	def, err := o.logSchema(ctx, schemaURI)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}

	checked := make([]Record, len(recs))
	for i, rec := range recs {
		checked[i], err = checkAppend(def, rec)
		if err != nil {
			return nil, err
		}
	}

	ld, ok := o.drv.(LogDriver)
	if !ok {
		return nil, unsupportedOp("append logs")
	}
	return ld.AppendRecords(ctx, def.uri, checked)
}

// logSchema loads the schema at raw and checks that it is a [ModeLog] schema.
func (o ops) logSchema(ctx context.Context, raw string) (SchemaDef, error) {
	u, err := parseSchemaURI(raw)
	if err != nil {
		return SchemaDef{}, err
	}
	if err = o.inScope(u); err != nil {
		return SchemaDef{}, err
	}

	def, err := o.drv.GetSchema(ctx, u)
	if err != nil {
		return SchemaDef{}, err
	}
	if def.Mode() != ModeLog {
		problem := fmt.Sprintf("schema %q is a %s schema, not a log", u.Schema(), def.Mode())
		return SchemaDef{}, schemaViolation(u, []string{problem})
	}
	return inNamespace(def, u.NS()), nil
}

// checkAppend checks rec against the log schema def and applies the field
// defaults. The result has the schema URI, because it has no seq yet.
func checkAppend(def SchemaDef, rec Record) (Record, error) {
	hasURI := rec.uri != URI{}
	if hasURI && rec.uri.SchemaURI() != def.uri.SchemaURI() {
		return Record{}, invalidArg(
			ErrInvalidArgument,
			rec.uri.String(),
			"record does not belong to log schema %q",
			def.uri.Schema(),
		)
	}

	entry, err := withDefaults(def, Record{uri: def.uri, attrs: rec.attrs})
	if err != nil {
		return Record{}, err
	}

	problems := checkAttrs(def, entry, false)
	problems = append(problems, missingRequired(def, entry)...)
	if len(problems) > 0 {
		return Record{}, schemaViolation(def.uri, problems)
	}
	return entry, nil
}

// rejectLog returns an [ErrSchemaViolation] for a write to record u that is
// not an append, when def is a log.
func rejectLog(def SchemaDef, u URI) error {
	if def.Mode() != ModeLog {
		return nil
	}
	problem := fmt.Sprintf("schema %q is an append-only log: use Append and Prune", u.Schema())
	return schemaViolation(u, []string{problem})
}

// checkDelete rejects the delete of a [ModeLog] record. The driver reports a
// missing schema, which a batch delete ignores.
func (o ops) checkDelete(ctx context.Context, u URI) error {
	def, err := o.drv.GetSchema(ctx, u.SchemaURI())
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return rejectLog(def, u)
}

// --- Collection ---

// Append encodes val, appends it to the [ModeLog] schema of c, and returns the
// stored [Record]. It ignores the fields tagged `xdb:"seq"` and `xdb:"_ts"`,
// which receive the stamped values on reads. See [Store.Append].
func (c *TypedCollection[T]) Append(ctx context.Context, val T) (Record, error) {
	rec, err := encodeEntry(val)
	if err != nil {
		return Record{}, err
	}
	return c.session.Append(ctx, c.schemaURI, rec)
}

// AppendMany encodes vals and appends them in one atomic write. It returns the
// stored [Record]s in the order of vals. See [Store.AppendMany].
func (c *TypedCollection[T]) AppendMany(ctx context.Context, vals []T) ([]Record, error) {
	recs := make([]Record, len(vals))
	for i, val := range vals {
		rec, err := encodeEntry(val)
		if err != nil {
			return nil, err
		}
		recs[i] = rec
	}
	return c.session.AppendMany(ctx, c.schemaURI, recs)
}
