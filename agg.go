package xdb

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"iter"
	"maps"
	"slices"
	"strings"
	"time"
)

// TimeBucket is a calendar interval in UTC that [Bucket] groups times by.
type TimeBucket string

const (
	BucketMinute TimeBucket = "minute"
	BucketHour   TimeBucket = "hour"
	BucketDay    TimeBucket = "day"
	BucketWeek   TimeBucket = "week" // starts on Monday
	BucketMonth  TimeBucket = "month"
)

var timeBuckets = []TimeBucket{
	BucketMinute,
	BucketHour,
	BucketDay,
	BucketWeek,
	BucketMonth,
}

// Truncate returns the start of the bucket that holds t, in UTC.
func (b TimeBucket) Truncate(t time.Time) time.Time {
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)

	switch b {
	case BucketMinute:
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
	case BucketHour:
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.UTC)
	case BucketWeek:
		sinceMonday := (int(day.Weekday()) + 6) % 7
		return day.AddDate(0, 0, -sinceMonday)
	case BucketMonth:
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	default:
		return day
	}
}

// Next returns the start of the bucket after the bucket that starts at start.
func (b TimeBucket) Next(start time.Time) time.Time {
	switch b {
	case BucketMinute:
		return start.Add(time.Minute)
	case BucketHour:
		return start.Add(time.Hour)
	case BucketWeek:
		return start.AddDate(0, 0, 7)
	case BucketMonth:
		return start.AddDate(0, 1, 0)
	default:
		return start.AddDate(0, 0, 1)
	}
}

// GroupSpec is an immutable grouping key of [Store.Aggregate] or a [Rollup].
// Construct it with [Group] or [Bucket].
type GroupSpec struct {
	field  string
	alias  string
	bucket TimeBucket
}

// Group groups by the value of field: an attribute, a [Single] edge, a system
// field, or a JSON path such as "props.utm_source". The alias names the key in
// each [Row] and defaults to field.
func Group(field string, alias ...string) GroupSpec {
	return GroupSpec{
		field: field,
		alias: firstOr(alias, field),
	}
}

// Bucket groups by the start of the interval that holds the time field. The
// alias names the key in each [Row] and defaults to the interval name, such as
// "day".
func Bucket(field string, interval TimeBucket, alias ...string) GroupSpec {
	return GroupSpec{
		field:  field,
		alias:  firstOr(alias, string(interval)),
		bucket: interval,
	}
}

func firstOr(vals []string, fallback string) string {
	if len(vals) == 0 {
		return fallback
	}
	return vals[0]
}

// Field returns the grouped field.
func (g GroupSpec) Field() string { return g.field }

// Alias returns the name of the key in each [Row].
func (g GroupSpec) Alias() string { return g.alias }

// Interval returns the interval of a [Bucket], or "" for a [Group].
func (g GroupSpec) Interval() TimeBucket { return g.bucket }

// MetricOp identifies the function of a [MetricSpec].
type MetricOp string

const (
	MetricCount         MetricOp = "count"
	MetricCountDistinct MetricOp = "count_distinct"
	MetricSum           MetricOp = "sum"
	MetricAvg           MetricOp = "avg"
	MetricMin           MetricOp = "min"
	MetricMax           MetricOp = "max"
)

// MetricSpec is an immutable metric of [Store.Aggregate] or a [Rollup].
type MetricSpec struct {
	op    MetricOp
	field string
	alias string
}

// Op returns the metric function.
func (m MetricSpec) Op() MetricOp { return m.op }

// Field returns the measured field, or "" for [CountAll].
func (m MetricSpec) Field() string { return m.field }

// Alias returns the name of the metric in each [Row].
func (m MetricSpec) Alias() string { return m.alias }

// CountAll counts records.
func CountAll(alias string) MetricSpec {
	return MetricSpec{op: MetricCount, alias: alias}
}

// CountDistinct counts the distinct non-null values of field.
func CountDistinct(field, alias string) MetricSpec {
	return MetricSpec{op: MetricCountDistinct, field: field, alias: alias}
}

// Sum adds an [Int] or [Float] field, or the numbers at a JSON path. The sum
// has the kind of the field, and is a [Float] for a JSON path. A sum of no
// values is null.
func Sum(field, alias string) MetricSpec {
	return MetricSpec{op: MetricSum, field: field, alias: alias}
}

// Avg averages an [Int] or [Float] field, or the numbers at a JSON path, as a
// [Float]. An average of no values is null.
func Avg(field, alias string) MetricSpec {
	return MetricSpec{op: MetricAvg, field: field, alias: alias}
}

// Min returns the smallest value of a [String], [Int], [Float], or [Time]
// field, or the smallest number at a JSON path as a [Float].
func Min(field, alias string) MetricSpec {
	return MetricSpec{op: MetricMin, field: field, alias: alias}
}

// Max returns the largest value of a [String], [Int], [Float], or [Time]
// field, or the largest number at a JSON path as a [Float].
func Max(field, alias string) MetricSpec {
	return MetricSpec{op: MetricMax, field: field, alias: alias}
}

// AggOptions holds resolved options for [Store.Aggregate]. Drivers receive
// only the resolved Filter, and every field and alias is valid for the schema.
type AggOptions struct {
	Filter  *Filter
	GroupBy []GroupSpec
	Metrics []MetricSpec
	OrderBy []string // output aliases; prefix with "-" for descending
	Limit   int      // <= 0 returns every row

	rawFilters []json.RawMessage
}

// AggOption configures [Store.Aggregate].
type AggOption interface{ applyAgg(*AggOptions) }

type groupByOption []GroupSpec

func (o groupByOption) applyAgg(a *AggOptions) { a.GroupBy = append(a.GroupBy, o...) }

// GroupBy returns one [Row] for each distinct combination of specs.
func GroupBy(specs ...GroupSpec) AggOption {
	return groupByOption(slices.Clone(specs))
}

// MetricSpecs is the list of metrics that [Metrics] returns. It implements
// [AggOption] and [RollupOption].
type MetricSpecs []MetricSpec

func (o MetricSpecs) applyAgg(a *AggOptions) { a.Metrics = append(a.Metrics, o...) }

// Metrics computes specs for each group, or over all matching records without
// a [GroupBy].
func Metrics(specs ...MetricSpec) MetricSpecs {
	return slices.Clone(specs)
}

func (f Filter) applyAgg(a *AggOptions) {
	l := ListOptions{Filter: a.Filter}
	f.applyList(&l)
	a.Filter = l.Filter
}

func (raw FilterJSON) applyAgg(a *AggOptions) {
	a.rawFilters = append(a.rawFilters, json.RawMessage(slices.Clone(raw)))
}

func (o OrderBy) applyAgg(a *AggOptions) { a.OrderBy = append(a.OrderBy, o...) }
func (n Limit) applyAgg(a *AggOptions)   { a.Limit = int(n) }

// Order returns the complete sort order of the result: OrderBy, then every
// group alias that OrderBy does not name, ascending.
func (a AggOptions) Order() []string {
	order := slices.Clone(a.OrderBy)

	named := map[string]bool{}
	for _, term := range order {
		named[strings.TrimPrefix(term, "-")] = true
	}
	for _, g := range a.GroupBy {
		if !named[g.alias] {
			order = append(order, g.alias)
		}
	}
	return order
}

// --- Rows ---

// Row is one immutable result of [Store.Aggregate]: the group keys, then the
// metrics, each by alias.
type Row struct {
	attrs []AttrValue // never mutated after construction
}

// NewRow constructs an immutable [Row]. Drivers use it to return aggregates.
// Errors match [ErrInvalidArgument] for a duplicate name.
func NewRow(attrs ...AttrValue) (Row, error) {
	if _, err := attrMap(attrs); err != nil {
		return Row{}, err
	}
	return Row{attrs: slices.Clone(attrs)}, nil
}

// Get returns the [Value] of name and whether the row has it. A group key or
// metric without a value is present and null.
func (r Row) Get(name string) (Value, bool) {
	for _, a := range r.attrs {
		if a.name == name {
			return a.value, true
		}
	}
	return Value{}, false
}

// Attrs iterates over the group keys and then the metrics, in query order.
func (r Row) Attrs() iter.Seq2[string, Value] {
	return func(yield func(string, Value) bool) {
		for _, a := range r.attrs {
			if !yield(a.name, a.value) {
				return
			}
		}
	}
}

// MarshalJSON encodes r as one JSON object in the order of [Row.Attrs].
func (r Row) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, a := range r.attrs {
		if i > 0 {
			buf.WriteByte(',')
		}

		name, err := json.Marshal(a.name)
		if err != nil {
			return nil, err
		}
		val, err := marshalValueJSON(a.value)
		if err != nil {
			return nil, err
		}
		buf.Write(name)
		buf.WriteByte(':')
		buf.Write(val)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// --- Session verbs ---

// Count returns the number of records under a schema URI that match the
// [Filter] and [FilterJSON] options. Ordering, paging, and [Expand] options
// have no effect.
func (s *Store) Count(ctx context.Context, uri string, opts ...ListOption) (int64, error) {
	return s.ops().count(ctx, uri, opts)
}

// Aggregate groups the records under a schema URI and computes metrics:
//
//	rows, err := store.Aggregate(ctx, "views",
//		xdb.Gte("at", since),
//		xdb.GroupBy(xdb.Bucket("at", xdb.BucketDay), xdb.Group("props.utm_source", "source")),
//		xdb.Metrics(xdb.CountAll("views"), xdb.Avg("ms", "avg_ms")),
//		xdb.OrderBy{"-views"},
//		xdb.Limit(50),
//	)
//
// [OrderBy] names output aliases. Ties, and a query without [OrderBy], sort by
// the group keys ascending with null first. Without a [GroupBy] the result is
// one row, even when no record matches.
//
// An [AggregateDriver] runs the query. Without one, Aggregate reads every
// matching record and groups it in memory.
func (s *Store) Aggregate(ctx context.Context, uri string, opts ...AggOption) ([]Row, error) {
	return s.ops().aggregate(ctx, uri, opts)
}

// Count counts records inside the transaction. See [Store.Count].
func (t *Tx) Count(ctx context.Context, uri string, opts ...ListOption) (int64, error) {
	return t.ops().count(ctx, uri, opts)
}

// Aggregate groups records inside the transaction. See [Store.Aggregate].
func (t *Tx) Aggregate(ctx context.Context, uri string, opts ...AggOption) ([]Row, error) {
	return t.ops().aggregate(ctx, uri, opts)
}

func (o ops) count(ctx context.Context, uri string, opts []ListOption) (int64, error) {
	u, err := parseSchemaURI(uri)
	if err != nil {
		return 0, err
	}
	if err = o.inScope(u); err != nil {
		return 0, err
	}

	lo, err := resolveList(opts)
	if err != nil {
		return 0, err
	}
	lo = ListOptions{Filter: lo.Filter}

	if ad, ok := o.drv.(AggregateDriver); ok {
		return ad.CountRecords(ctx, u, lo)
	}

	lo.Limit = 1
	page, err := o.drv.ListRecords(ctx, u, lo)
	if err != nil {
		return 0, err
	}
	return int64(page.Total()), nil
}

func (o ops) aggregate(ctx context.Context, uri string, opts []AggOption) ([]Row, error) {
	u, err := parseSchemaURI(uri)
	if err != nil {
		return nil, err
	}
	if err = o.inScope(u); err != nil {
		return nil, err
	}

	ao, err := resolveAgg(opts)
	if err != nil {
		return nil, err
	}
	def, err := o.drv.GetSchema(ctx, u)
	if err != nil {
		return nil, err
	}
	if err = checkAgg(def, ao); err != nil {
		return nil, err
	}

	if ad, ok := o.drv.(AggregateDriver); ok {
		return ad.AggregateRecords(ctx, u, ao)
	}

	var filter []ListOption
	if ao.Filter != nil {
		filter = append(filter, *ao.Filter)
	}

	var scanErr error
	recs := func(yield func(Record) bool) {
		for rec, err := range o.scan(ctx, u.String(), filter) {
			if err != nil {
				scanErr = err
				return
			}
			if !yield(rec) {
				return
			}
		}
	}
	rows, err := ao.Evaluate(recs)
	if scanErr != nil {
		return nil, scanErr
	}
	return rows, err
}

func resolveAgg(opts []AggOption) (AggOptions, error) {
	var ao AggOptions
	for _, opt := range opts {
		if opt != nil {
			opt.applyAgg(&ao)
		}
	}

	filter, err := resolveFilter(ao.Filter, ao.rawFilters)
	if err != nil {
		return AggOptions{}, err
	}
	ao.Filter = filter
	ao.rawFilters = nil
	return ao, nil
}

// --- Validation ---

// checkAgg checks the groups, metrics, and order of ao against def.
func checkAgg(def SchemaDef, ao AggOptions) error {
	uri := def.URI().String()
	if len(ao.GroupBy) == 0 && len(ao.Metrics) == 0 {
		return invalidArg(ErrInvalidArgument, uri, "aggregate needs at least one group or metric")
	}

	aliases := map[string]bool{}
	claim := func(alias string) string {
		switch {
		case !validName(alias):
			return "alias " + quoted(alias) + " must be a name of [a-zA-Z0-9._-]"
		case aliases[alias]:
			return "alias " + quoted(alias) + " is used twice"
		}
		aliases[alias] = true
		return ""
	}

	for _, g := range ao.GroupBy {
		if problem := cmp.Or(checkGroup(def, g), claim(g.alias)); problem != "" {
			return invalidArg(ErrInvalidArgument, uri, "%s", problem)
		}
	}
	for _, m := range ao.Metrics {
		if problem := cmp.Or(checkMetric(def, m), claim(m.alias)); problem != "" {
			return invalidArg(ErrInvalidArgument, uri, "%s", problem)
		}
	}
	for _, term := range ao.OrderBy {
		if !aliases[strings.TrimPrefix(term, "-")] {
			return invalidArg(ErrInvalidArgument, uri, "cannot order by %q: not a group or metric alias", term)
		}
	}
	return nil
}

func quoted(s string) string {
	return "\"" + s + "\""
}

// aggField is the resolved source of a group or metric.
type aggField struct {
	kind   Kind // KindNull when the schema does not declare it
	isPath bool // a path inside a JSON field
}

// aggFieldOf resolves field in def: a system field, a declared field, a
// [Single] edge, or a path into a [JSON] field. A [ModeKV] schema accepts any
// attribute name.
func aggFieldOf(def SchemaDef, field string) (aggField, bool) {
	if kind, ok := systemField(def, field); ok {
		return aggField{kind: kind}, true
	}

	if def.Mode() == ModeKV {
		return aggField{}, validName(field)
	}
	if f, ok := def.Field(field); ok {
		return aggField{kind: f.Kind()}, true
	}
	if e, ok := def.Edge(field); ok {
		return aggField{kind: String}, e.Cardinality() == Single
	}

	attr, _, ok := SplitJSONPath(field)
	if !ok {
		return aggField{}, false
	}
	f, ok := def.Field(attr)
	isPath := ok && f.Kind() == JSON
	return aggField{kind: JSON, isPath: isPath}, isPath
}

// systemField returns the kind of a field that the store sets on every record
// of def: seq and _ts in a [ModeLog] schema, _version and _updated in any
// other, and id in both.
func systemField(def SchemaDef, field string) (Kind, bool) {
	isLog := def.Mode() == ModeLog
	switch field {
	case "id":
		return String, true
	case "_version":
		return Int, !isLog
	case "_updated":
		return Time, !isLog
	case seqField:
		return Int, isLog
	case tsField:
		return Time, isLog
	}
	return KindNull, false
}

// checkGroup returns the problem with g on def, or "".
func checkGroup(def SchemaDef, g GroupSpec) string {
	f, ok := aggFieldOf(def, g.field)
	if !ok {
		return "cannot group by unknown field " + quoted(g.field)
	}
	if g.bucket == "" {
		return ""
	}

	if !slices.Contains(timeBuckets, g.bucket) {
		return "bucket interval " + quoted(string(g.bucket)) + " must be minute, hour, day, week, or month"
	}
	canBucket := f.kind == Time || f.kind == KindNull
	if !canBucket {
		return "cannot bucket field " + quoted(g.field) + ": it is " + f.kind.String() + ", not time"
	}
	return ""
}

// metricKinds lists the field kinds that each metric reads. A JSON path reads
// the numbers at the path.
var metricKinds = map[MetricOp][]Kind{
	MetricSum: {Int, Float},
	MetricAvg: {Int, Float},
	MetricMin: {String, Int, Float, Time},
	MetricMax: {String, Int, Float, Time},
}

// checkMetric returns the problem with m on def, or "".
func checkMetric(def SchemaDef, m MetricSpec) string {
	if m.op == MetricCount {
		return ""
	}

	kinds, hasKinds := metricKinds[m.op]
	if !hasKinds && m.op != MetricCountDistinct {
		return "unknown metric " + quoted(string(m.op))
	}

	f, ok := aggFieldOf(def, m.field)
	if !ok {
		return "cannot compute " + string(m.op) + " of unknown field " + quoted(m.field)
	}

	accepts := !hasKinds || f.isPath || f.kind == KindNull || slices.Contains(kinds, f.kind)
	if !accepts {
		return "cannot compute " + string(m.op) + " of " + f.kind.String() + " field " + quoted(m.field)
	}
	return ""
}

// --- Evaluation ---

// Evaluate computes the aggregate over recs in memory. Drivers without native
// aggregation can reuse it, and [Store.Aggregate] does so for them. It applies
// a.Filter with [Filter.Match].
//
// Evaluate returns the same rows as the SQL drivers. A sum that overflows an
// int64 is an error that matches [ErrInvalidArgument].
func (a AggOptions) Evaluate(recs iter.Seq[Record]) ([]Row, error) {
	groups := map[string]*aggGroup{}
	if len(a.GroupBy) == 0 {
		groups[""] = newAggGroup(nil, len(a.Metrics))
	}

	for rec := range recs {
		if a.Filter != nil && !a.Filter.Match(rec) {
			continue
		}

		keys := make([]Value, len(a.GroupBy))
		var id strings.Builder
		for i, g := range a.GroupBy {
			keys[i] = groupKey(rec, g)
			writeAggKey(&id, keys[i])
		}

		grp, ok := groups[id.String()]
		if !ok {
			grp = newAggGroup(keys, len(a.Metrics))
			groups[id.String()] = grp
		}
		for i, m := range a.Metrics {
			if err := grp.metrics[i].add(rec, m); err != nil {
				return nil, err
			}
		}
	}

	rows := make([]Row, 0, len(groups))
	for grp := range maps.Values(groups) {
		row, err := a.row(grp)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}

	a.sort(rows)
	if a.Limit > 0 && len(rows) > a.Limit {
		rows = rows[:a.Limit]
	}
	return rows, nil
}

type aggGroup struct {
	keys    []Value
	metrics []metricState
}

func newAggGroup(keys []Value, metrics int) *aggGroup {
	return &aggGroup{
		keys:    keys,
		metrics: make([]metricState, metrics),
	}
}

func (a AggOptions) row(grp *aggGroup) (Row, error) {
	attrs := make([]AttrValue, 0, len(a.GroupBy)+len(a.Metrics))
	for i, g := range a.GroupBy {
		attrs = append(attrs, AttrValue{name: g.alias, value: grp.keys[i]})
	}
	for i, m := range a.Metrics {
		attrs = append(attrs, AttrValue{name: m.alias, value: grp.metrics[i].result(m)})
	}
	return NewRow(attrs...)
}

// aggValue reads field of rec. isPath reports that the value comes from a path
// inside a JSON attribute.
func aggValue(rec Record, field string) (v Value, isPath bool) {
	v, isAttr := lookupFilterAttr(rec, field)
	if !isAttr {
		v, _ = recordPathValue(rec, field)
		return v, true
	}
	if v.kind == JSON {
		v, _ = v.JSONPath()
	}
	return v, false
}

func groupKey(rec Record, g GroupSpec) Value {
	v, _ := aggValue(rec, g.field)
	if g.bucket == "" {
		return v
	}
	if v.kind != Time {
		return Value{}
	}
	return TimeVal(g.bucket.Truncate(rawTime(v)))
}

// writeAggKey appends an encoding of v that is equal only for equal values.
// Numbers are equal across [Int] and [Float].
func writeAggKey(b *strings.Builder, v Value) {
	v = wholeNumber(v)
	text := v.String()
	b.WriteByte(byte('0' + v.kind))
	b.WriteString(IntVal(int64(len(text))).String())
	b.WriteByte(':')
	b.WriteString(text)
}

// metricState accumulates one metric of one group.
type metricState struct {
	count    int64
	distinct map[string]bool
	ints     int64
	floats   float64
	isFloat  bool
	best     Value
}

func (s *metricState) add(rec Record, m MetricSpec) error {
	if m.op == MetricCount {
		s.count++
		return nil
	}

	v, isPath := aggValue(rec, m.field)
	if v.IsNull() {
		return nil
	}

	if m.op == MetricCountDistinct {
		if s.distinct == nil {
			s.distinct = map[string]bool{}
		}
		var key strings.Builder
		writeAggKey(&key, v)
		s.distinct[key.String()] = true
		return nil
	}

	readable := slices.Contains(metricKinds[m.op], v.kind)
	if isPath {
		readable = isNumeric(v)
	}
	if !readable {
		return nil
	}
	if isPath {
		v = FloatVal(numericFloat(v))
	}
	s.count++

	switch m.op {
	case MetricMin:
		if s.best.IsNull() || compareAggValues(v, s.best) < 0 {
			s.best = v
		}
		return nil
	case MetricMax:
		if s.best.IsNull() || compareAggValues(v, s.best) > 0 {
			s.best = v
		}
		return nil
	}

	s.floats += numericFloat(v)
	if v.kind == Float {
		s.isFloat = true
		return nil
	}

	sum := s.ints + rawInt(v)
	overflows := (sum > s.ints) != (rawInt(v) > 0) && rawInt(v) != 0
	if overflows && m.op == MetricSum {
		return invalidArg(ErrInvalidArgument, "", "sum of %q overflows a 64-bit integer", m.field)
	}
	s.ints = sum
	return nil
}

func (s *metricState) result(m MetricSpec) Value {
	switch m.op {
	case MetricCount:
		return IntVal(s.count)
	case MetricCountDistinct:
		return IntVal(int64(len(s.distinct)))
	case MetricMin, MetricMax:
		return s.best
	}

	switch {
	case s.count == 0:
		return Value{}
	case m.op == MetricAvg:
		return FloatVal(s.floats / float64(s.count))
	case s.isFloat:
		return FloatVal(s.floats)
	default:
		return IntVal(s.ints)
	}
}

// sort orders rows by [AggOptions.Order], with null first in ascending order.
func (a AggOptions) sort(rows []Row) {
	order := a.Order()
	slices.SortStableFunc(rows, func(x, y Row) int {
		for _, term := range order {
			alias, desc := strings.CutPrefix(term, "-")
			xv, _ := x.Get(alias)
			yv, _ := y.Get(alias)

			c := compareAggValues(xv, yv)
			if desc {
				c = -c
			}
			if c != 0 {
				return c
			}
		}
		return 0
	})
}

// compareAggValues orders null first. A JSON path can hold several kinds, so
// numbers sort after other values, and other mixed kinds sort by their text.
func compareAggValues(a, b Value) int {
	if a.IsNull() || b.IsNull() {
		return cmp.Compare(boolRank(!a.IsNull()), boolRank(!b.IsNull()))
	}

	c, ok := compareValues(a, b)
	if ok {
		return c
	}
	return cmp.Or(
		cmp.Compare(boolRank(isNumeric(a)), boolRank(isNumeric(b))),
		strings.Compare(a.String(), b.String()),
	)
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

var (
	_ json.Marshaler = Row{}
	_ AggOption      = Filter{}
	_ AggOption      = FilterJSON(nil)
	_ AggOption      = OrderBy(nil)
	_ AggOption      = Limit(0)
)
