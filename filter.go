package xdb

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// FilterOp identifies a field comparison operator in a JSON query [Filter].
type FilterOp string

const (
	OpEq         FilterOp = "eq"
	OpNe         FilterOp = "ne"
	OpGt         FilterOp = "gt"
	OpGte        FilterOp = "gte"
	OpLt         FilterOp = "lt"
	OpLte        FilterOp = "lte"
	OpIn         FilterOp = "in"
	OpContains   FilterOp = "contains"
	OpIContains  FilterOp = "icontains"
	OpStartsWith FilterOp = "starts_with"
	OpEndsWith   FilterOp = "ends_with"
	OpIsNull     FilterOp = "is_null"
)

// Filter is an immutable, storage-neutral JSON query AST. It directly
// implements [ListOption] and [WatchOption], so filters can be passed straight
// to [Store.List], [Store.Scan], and [Store.Watch].
//
// All values are stored as immutable [Value]s so callers cannot mutate a
// [Filter] through aliased slices or maps. Any unsupported value passed to a
// constructor is captured in [Filter.Err] and surfaced by [Store.List] or
// [Filter.MarshalJSON].
type Filter struct {
	field string
	op    FilterOp
	val   Value
	vals  []Value // used by OpIn
	and   []Filter
	or    []Filter
	not   *Filter
	err   error
}

func (f Filter) applyList(l *ListOptions)   { l.Filter = andFilter(l.Filter, f) }
func (f Filter) applyWatch(w *WatchOptions) { w.Filter = andFilter(w.Filter, f) }

// andFilter returns f, or cur AND f when cur is set.
func andFilter(cur *Filter, f Filter) *Filter {
	if cur == nil {
		return &f
	}
	combined := And(*cur, f)
	return &combined
}

func (f Filter) Field() string { return f.field }
func (f Filter) Op() FilterOp  { return f.op }
func (f Filter) Value() Value  { return f.val }

// Err returns the first error captured while f or one of its terms was
// constructed.
func (f Filter) Err() error { return f.err }

// Values iterates over the operands of an [OpIn] filter.
func (f Filter) Values() iter.Seq[Value] {
	return func(yield func(Value) bool) {
		for _, v := range f.vals {
			if !yield(v) {
				return
			}
		}
	}
}

// AndTerms iterates over the terms of a filter built with [And].
func (f Filter) AndTerms() iter.Seq[Filter] {
	return filterTerms(f.and)
}

// OrTerms iterates over the terms of a filter built with [Or].
func (f Filter) OrTerms() iter.Seq[Filter] {
	return filterTerms(f.or)
}

func (f Filter) NotTerm() (Filter, bool) {
	if f.not == nil {
		return Filter{}, false
	}
	return *f.not, true
}

func filterTerms(terms []Filter) iter.Seq[Filter] {
	return func(yield func(Filter) bool) {
		for _, t := range terms {
			if !yield(t) {
				return
			}
		}
	}
}

// isLeaf reports whether f is a field predicate rather than a combinator.
func (f Filter) isLeaf() bool {
	return f.field != "" || f.op != ""
}

// --- Parsing ---

// ParseFilter parses a JSON query object into an immutable [Filter]:
//
//	{"status": "published"}                     // shorthand for {"eq": ...}
//	{"views": {"gte": 100, "lt": 5000}}         // operators on one field are ANDed
//	{"$or": [{"author": "u-1"}, {"title": {"contains": "SQL"}}]}
//	{"$not": {"status": "draft"}}
//
// Sibling keys are ANDed in key order, and operators on one field are ANDed
// in operator order. Numbers without a fraction or exponent become [Int]
// values, other numbers become [Float] values. A null operand is rejected:
// use {"is_null": true}. Every error wraps [ErrInvalidFilter].
func ParseFilter(data []byte) (Filter, error) {
	dec := json.NewDecoder(bytes.NewReader(data))

	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return Filter{}, invalidFilter("malformed JSON: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Filter{}, invalidFilter("unexpected data after the filter object")
	}

	return parseFilterObject(raw)
}

func parseFilterObject(raw json.RawMessage) (Filter, error) {
	if jsonStart(raw) != '{' {
		return Filter{}, invalidFilter("filter must be a JSON object, got %s", raw)
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return Filter{}, invalidFilter("malformed JSON: %v", err)
	}

	terms := make([]Filter, 0, len(obj))
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		term, err := parseFilterKey(key, obj[key])
		if err != nil {
			return Filter{}, err
		}
		terms = append(terms, term)
	}

	return joinTerms(terms), nil
}

func parseFilterKey(key string, raw json.RawMessage) (Filter, error) {
	switch {
	case key == "$and":
		terms, err := parseFilterList(key, raw)
		return Filter{and: terms}, err
	case key == "$or":
		terms, err := parseFilterList(key, raw)
		return Filter{or: terms}, err
	case key == "$not":
		if jsonStart(raw) != '{' {
			return Filter{}, invalidFilter("$not needs an object, got %s", raw)
		}
		inner, err := parseFilterObject(raw)
		if err != nil {
			return Filter{}, err
		}
		return Not(inner), nil
	case key == "":
		return Filter{}, invalidFilter("field name must not be empty")
	case strings.HasPrefix(key, "$"):
		return Filter{}, invalidFilter("unknown combinator %q: want $and, $or, or $not", key)
	default:
		return parseFieldExpr(key, raw)
	}
}

// parseFilterList parses the array of a $and or $or key. It returns a non-nil
// slice so that an empty $or matches nothing.
func parseFilterList(key string, raw json.RawMessage) ([]Filter, error) {
	if jsonStart(raw) != '[' {
		return nil, invalidFilter("%s needs an array of objects, got %s", key, raw)
	}

	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, invalidFilter("%s: %v", key, err)
	}

	terms := make([]Filter, 0, len(items))
	for _, item := range items {
		term, err := parseFilterObject(item)
		if err != nil {
			return nil, err
		}
		terms = append(terms, term)
	}
	return terms, nil
}

func parseFieldExpr(field string, raw json.RawMessage) (Filter, error) {
	switch jsonStart(raw) {
	case '{':
	case '[':
		return Filter{}, invalidFilter("field %q: an array needs the in operator", field)
	case 'n':
		return Filter{}, invalidFilter(`field %q: null is not a value, use {"is_null": true}`, field)
	default:
		v, err := parseFilterScalar(raw)
		if err != nil {
			return Filter{}, invalidFilter("field %q: %v", field, err)
		}
		return Filter{field: field, op: OpEq, val: v}, nil
	}

	var ops map[string]json.RawMessage
	if err := json.Unmarshal(raw, &ops); err != nil {
		return Filter{}, invalidFilter("field %q: %v", field, err)
	}
	if len(ops) == 0 {
		return Filter{}, invalidFilter("field %q: operator object must not be empty", field)
	}

	terms := make([]Filter, 0, len(ops))
	for _, op := range slices.Sorted(maps.Keys(ops)) {
		term, err := parseFilterOp(field, FilterOp(op), ops[op])
		if err != nil {
			return Filter{}, err
		}
		terms = append(terms, term)
	}
	return joinTerms(terms), nil
}

func parseFilterOp(field string, op FilterOp, raw json.RawMessage) (Filter, error) {
	switch op {
	case OpEq, OpNe, OpGt, OpGte, OpLt, OpLte:
		v, err := parseFilterScalar(raw)
		if err != nil {
			return Filter{}, invalidFilter("field %q %s: %v", field, op, err)
		}
		return Filter{field: field, op: op, val: v}, nil

	case OpIn:
		vals, err := parseFilterIn(raw)
		if err != nil {
			return Filter{}, invalidFilter("field %q in: %v", field, err)
		}
		return Filter{field: field, op: op, vals: vals}, nil

	case OpContains, OpIContains, OpStartsWith, OpEndsWith:
		var s string
		isString := jsonStart(raw) == '"'
		if !isString || json.Unmarshal(raw, &s) != nil {
			return Filter{}, invalidFilter("field %q %s needs a string, got %s", field, op, raw)
		}
		return Filter{field: field, op: op, val: StringVal(s)}, nil

	case OpIsNull:
		var b bool
		start := jsonStart(raw)
		isBool := start == 't' || start == 'f'
		if !isBool || json.Unmarshal(raw, &b) != nil {
			return Filter{}, invalidFilter("field %q is_null needs true or false, got %s", field, raw)
		}
		return Filter{field: field, op: op, val: BoolVal(b)}, nil

	default:
		return Filter{}, invalidFilter("field %q: unknown operator %q", field, op)
	}
}

func parseFilterIn(raw json.RawMessage) ([]Value, error) {
	if jsonStart(raw) != '[' {
		return nil, fmt.Errorf("needs an array, got %s", raw)
	}

	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}

	vals := make([]Value, 0, len(items))
	for _, item := range items {
		v, err := parseFilterScalar(item)
		if err != nil {
			return nil, err
		}
		vals = append(vals, v)
	}
	return vals, nil
}

// parseFilterScalar decodes a JSON string, number, or bool operand.
func parseFilterScalar(raw json.RawMessage) (Value, error) {
	raw = bytes.TrimSpace(raw)

	switch jsonStart(raw) {
	case '"':
		var s string
		err := json.Unmarshal(raw, &s)
		return StringVal(s), err
	case 't', 'f':
		var b bool
		err := json.Unmarshal(raw, &b)
		return BoolVal(b), err
	case 'n', '{', '[', 0:
		return Value{}, fmt.Errorf("operand must be a string, number, or bool, got %s", raw)
	}

	if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil {
		return IntVal(n), nil
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		return Value{}, fmt.Errorf("number %s is out of range", raw)
	}
	return FloatVal(f), nil
}

// joinTerms returns the zero filter for no terms, the term itself for one
// term, and an AND of the terms otherwise.
func joinTerms(terms []Filter) Filter {
	switch len(terms) {
	case 0:
		return Filter{}
	case 1:
		return terms[0]
	default:
		return Filter{and: terms}
	}
}

// jsonStart returns the first non-space byte of raw, or 0 for empty input.
func jsonStart(raw []byte) byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0
	}
	return trimmed[0]
}

func invalidFilter(format string, args ...any) error {
	return &Error{
		Code:    CodeInvalidArgument,
		Message: "invalid filter: " + fmt.Sprintf(format, args...),
		Err:     ErrInvalidFilter,
	}
}

// --- Encoding ---

// MarshalJSON encodes f in canonical JSON query form: a leaf is always
// {"field": {"op": operand}}, and combinators are always explicit $and, $or,
// and $not keys. The zero [Filter] encodes as {}. It returns [Filter.Err] when
// f or one of its terms holds an error.
func (f Filter) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	if err := f.appendJSON(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (f Filter) appendJSON(buf *bytes.Buffer) error {
	if f.err != nil {
		return f.err
	}

	switch {
	case f.isLeaf():
		return f.appendLeafJSON(buf)
	case f.not != nil:
		buf.WriteString(`{"$not":`)
		if err := f.not.appendJSON(buf); err != nil {
			return err
		}
		buf.WriteByte('}')
		return nil
	case f.and != nil:
		return appendTermsJSON(buf, "$and", f.and)
	case f.or != nil:
		return appendTermsJSON(buf, "$or", f.or)
	default:
		buf.WriteString("{}")
		return nil
	}
}

func appendTermsJSON(buf *bytes.Buffer, key string, terms []Filter) error {
	buf.WriteString(`{"` + key + `":[`)
	for i, t := range terms {
		if i > 0 {
			buf.WriteByte(',')
		}
		if err := t.appendJSON(buf); err != nil {
			return err
		}
	}
	buf.WriteString("]}")
	return nil
}

func (f Filter) appendLeafJSON(buf *bytes.Buffer) error {
	if f.field == "" {
		return invalidFilter("%s filter has no field", f.op)
	}

	operand, err := f.operandJSON()
	if err != nil {
		return err
	}

	field, err := json.Marshal(f.field)
	if err != nil {
		return err
	}

	buf.WriteByte('{')
	buf.Write(field)
	buf.WriteString(`:{"` + string(f.op) + `":`)
	buf.Write(operand)
	buf.WriteString("}}")
	return nil
}

func (f Filter) operandJSON() ([]byte, error) {
	switch f.op {
	case OpEq, OpNe, OpGt, OpGte, OpLt, OpLte:
		if f.val.IsNull() {
			return nil, invalidFilter(`field %q %s: null is not a value, use is_null`, f.field, f.op)
		}
		return marshalValueJSON(f.val)

	case OpIn:
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, v := range f.vals {
			if v.IsNull() {
				return nil, invalidFilter("field %q in: null is not a value", f.field)
			}
			item, err := marshalValueJSON(v)
			if err != nil {
				return nil, err
			}
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(item)
		}
		buf.WriteByte(']')
		return buf.Bytes(), nil

	case OpContains, OpIContains, OpStartsWith, OpEndsWith:
		if f.val.Kind() != String {
			return nil, invalidFilter("field %q %s needs a string", f.field, f.op)
		}
		return marshalValueJSON(f.val)

	case OpIsNull:
		if f.val.Kind() != Bool {
			return nil, invalidFilter("field %q is_null needs a bool", f.field)
		}
		return marshalValueJSON(f.val)

	default:
		return nil, invalidFilter("field %q: unknown operator %q", f.field, f.op)
	}
}

// marshalValueJSON encodes v as JSON: bytes as base64 and time as RFC 3339
// with nanoseconds in UTC. The null [Value] encodes as null.
func marshalValueJSON(v Value) (json.RawMessage, error) {
	switch v.kind {
	case KindNull:
		return json.RawMessage("null"), nil
	case String:
		return json.Marshal(v.str)
	case Int:
		return strconv.AppendInt(nil, rawInt(v), 10), nil
	case Float:
		return json.Marshal(rawFloat(v))
	case Bool:
		return strconv.AppendBool(nil, rawBool(v)), nil
	case Bytes:
		return json.Marshal(base64.StdEncoding.EncodeToString([]byte(v.str)))
	case Time:
		return json.Marshal(rawTime(v).Format(time.RFC3339Nano))
	case JSON:
		if !json.Valid([]byte(v.str)) {
			return nil, fmt.Errorf("%w: invalid JSON value", ErrInvalidArgument)
		}
		return json.RawMessage(v.str), nil
	default:
		return nil, fmt.Errorf("%w: unknown kind %d", ErrInvalidArgument, v.kind)
	}
}

// --- Evaluation ---

// truth is a SQL three-valued logic result: a comparison with a missing or
// null attribute is unknown, NOT unknown stays unknown, and only true matches.
type truth uint8

const (
	truthFalse truth = iota
	truthTrue
	truthUnknown
)

func truthOf(b bool) truth {
	if b {
		return truthTrue
	}
	return truthFalse
}

// Match evaluates f against rec in memory. Non-SQL drivers without native
// filter pushdown can reuse Match directly.
//
// Match follows SQL NULL semantics so that it agrees with SQL drivers: a
// comparison with a missing or null attribute is unknown, $not of unknown is
// unknown, and only a true result matches. Only is_null tests for a missing
// attribute. The system fields id, _version, and _updated resolve to the
// record ID, version, and update time when rec has no attribute of that name,
// and seq and _ts resolve to the stamped values of a [ModeLog] record.
// Any other dotted field, such as "props.utm_source", reads the value at that
// path inside a [JSON] attribute, as [Value.JSONPath] does.
// A string operand compared with a time attribute is parsed as RFC 3339, and
// int and float values compare as numbers. A filter with an error never
// matches.
func (f Filter) Match(rec Record) bool {
	if f.err != nil {
		return false
	}
	return f.eval(rec) == truthTrue
}

func (f Filter) eval(rec Record) truth {
	switch {
	case f.err != nil:
		return truthUnknown
	case f.isLeaf():
		return f.evalLeaf(rec)
	case f.not != nil:
		return notTruth(f.not.eval(rec))
	case f.and != nil:
		return evalAnd(rec, f.and)
	case f.or != nil:
		return evalOr(rec, f.or)
	default:
		return truthTrue
	}
}

func notTruth(t truth) truth {
	switch t {
	case truthTrue:
		return truthFalse
	case truthFalse:
		return truthTrue
	default:
		return truthUnknown
	}
}

func evalAnd(rec Record, terms []Filter) truth {
	result := truthTrue
	for _, t := range terms {
		switch t.eval(rec) {
		case truthFalse:
			return truthFalse
		case truthUnknown:
			result = truthUnknown
		}
	}
	return result
}

func evalOr(rec Record, terms []Filter) truth {
	result := truthFalse
	for _, t := range terms {
		switch t.eval(rec) {
		case truthTrue:
			return truthTrue
		case truthUnknown:
			result = truthUnknown
		}
	}
	return result
}

func (f Filter) evalLeaf(rec Record) truth {
	v, ok := lookupFilterField(rec, f.field)
	missing := !ok || v.IsNull()

	if f.op == OpIsNull {
		if f.val.Kind() != Bool {
			return truthUnknown
		}
		return truthOf(missing == rawBool(f.val))
	}

	if missing {
		return truthUnknown
	}

	switch f.op {
	case OpEq, OpNe, OpGt, OpGte, OpLt, OpLte:
		if f.val.IsNull() {
			return truthUnknown
		}
		return compareTruth(f.op, v, f.val)

	case OpIn:
		for _, want := range f.vals {
			c, ok := compareValues(v, want)
			if ok && c == 0 {
				return truthTrue
			}
		}
		return truthFalse

	case OpContains, OpIContains, OpStartsWith, OpEndsWith:
		if f.val.Kind() != String {
			return truthUnknown
		}
		if v.Kind() != String {
			return truthFalse
		}
		return truthOf(matchString(f.op, v.str, f.val.str))

	default:
		return truthUnknown
	}
}

func compareTruth(op FilterOp, v, operand Value) truth {
	c, ok := compareValues(v, operand)
	if !ok {
		return truthOf(op == OpNe)
	}

	switch op {
	case OpEq:
		return truthOf(c == 0)
	case OpNe:
		return truthOf(c != 0)
	case OpGt:
		return truthOf(c > 0)
	case OpGte:
		return truthOf(c >= 0)
	case OpLt:
		return truthOf(c < 0)
	default:
		return truthOf(c <= 0)
	}
}

func matchString(op FilterOp, s, operand string) bool {
	switch op {
	case OpContains:
		return strings.Contains(s, operand)
	case OpIContains:
		return strings.Contains(strings.ToLower(s), strings.ToLower(operand))
	case OpStartsWith:
		return strings.HasPrefix(s, operand)
	default:
		return strings.HasSuffix(s, operand)
	}
}

// lookupFilterField returns the attribute field of rec, the system field of
// that name, or the value at the JSON path field, in that order.
func lookupFilterField(rec Record, field string) (Value, bool) {
	if v, ok := lookupFilterAttr(rec, field); ok {
		return v, true
	}
	return recordPathValue(rec, field)
}

// lookupFilterAttr is [lookupFilterField] without JSON paths.
func lookupFilterAttr(rec Record, field string) (Value, bool) {
	if v, ok := rec.Get(field); ok {
		return v, true
	}

	switch field {
	case "id":
		if id := rec.URI().ID(); id != "" {
			return StringVal(id), true
		}
	case "_version":
		if rec.Version() != 0 {
			return IntVal(rec.Version()), true
		}
	case "_updated":
		if !rec.Updated().IsZero() {
			return TimeVal(rec.Updated()), true
		}
	}
	return logField(rec, field)
}

// compareValues orders a against b. It reports false when the kinds cannot be
// compared. Int and Float compare as numbers, and a String compares with a
// Time when it parses as RFC 3339.
func compareValues(a, b Value) (int, bool) {
	if a.kind == b.kind {
		switch a.kind {
		case String, Bytes, JSON:
			return strings.Compare(a.str, b.str), true
		case Int:
			return cmp.Compare(rawInt(a), rawInt(b)), true
		case Float:
			return cmp.Compare(rawFloat(a), rawFloat(b)), true
		case Bool:
			return cmp.Compare(a.num, b.num), true
		case Time:
			return rawTime(a).Compare(rawTime(b)), true
		default:
			return 0, false
		}
	}

	if isNumeric(a) && isNumeric(b) {
		return cmp.Compare(numericFloat(a), numericFloat(b)), true
	}

	if a.kind == Time && b.kind == String {
		t, err := time.Parse(time.RFC3339Nano, b.str)
		if err != nil {
			return 0, false
		}
		return rawTime(a).Compare(t), true
	}

	if a.kind == String && b.kind == Time {
		c, ok := compareValues(b, a)
		return -c, ok
	}

	return 0, false
}

func isNumeric(v Value) bool {
	return v.kind == Int || v.kind == Float
}

func numericFloat(v Value) float64 {
	if v.kind == Int {
		return float64(rawInt(v))
	}
	return rawFloat(v)
}

// The raw* helpers read a [Value]'s inline fields without the error checks of
// the As* accessors, so filter evaluation does not allocate. Callers check the
// kind first.

func rawInt(v Value) int64     { return int64(v.num) }
func rawFloat(v Value) float64 { return math.Float64frombits(v.num) }
func rawBool(v Value) bool     { return v.num != 0 }

func rawTime(v Value) time.Time {
	return time.Unix(int64(v.num), int64(v.nsec)).UTC()
}

// --- Constructors ---

// FilterJSON is a [ListOption] and [WatchOption] carrying a raw JSON query
// object. [Store.List] parses and AND-combines all FilterJSON and [Filter] options into
// a single [Filter] before invoking [Driver.ListRecords].
type FilterJSON json.RawMessage

func (raw FilterJSON) applyList(l *ListOptions) {
	l.rawFilters = append(l.rawFilters, json.RawMessage(slices.Clone(raw)))
}

func (raw FilterJSON) applyWatch(w *WatchOptions) {
	w.rawFilters = append(w.rawFilters, json.RawMessage(slices.Clone(raw)))
}

func scalarFilter(field string, op FilterOp, raw any) Filter {
	v, err := ValueOf(raw)
	return Filter{field: field, op: op, val: v, err: err}
}

// Field predicate constructors.
func Eq(field string, val any) Filter  { return scalarFilter(field, OpEq, val) }
func Ne(field string, val any) Filter  { return scalarFilter(field, OpNe, val) }
func Gt(field string, val any) Filter  { return scalarFilter(field, OpGt, val) }
func Gte(field string, val any) Filter { return scalarFilter(field, OpGte, val) }
func Lt(field string, val any) Filter  { return scalarFilter(field, OpLt, val) }
func Lte(field string, val any) Filter { return scalarFilter(field, OpLte, val) }
func Contains(field, substr string) Filter {
	return Filter{field: field, op: OpContains, val: StringVal(substr)}
}

func IContains(field, substr string) Filter {
	return Filter{field: field, op: OpIContains, val: StringVal(substr)}
}

func StartsWith(field, prefix string) Filter {
	return Filter{field: field, op: OpStartsWith, val: StringVal(prefix)}
}

func EndsWith(field, suffix string) Filter {
	return Filter{field: field, op: OpEndsWith, val: StringVal(suffix)}
}

func IsNull(field string, null bool) Filter {
	return Filter{field: field, op: OpIsNull, val: BoolVal(null)}
}

// In matches when field equals any value in vals.
func In(field string, vals ...any) Filter {
	converted := make([]Value, 0, len(vals))
	for _, raw := range vals {
		v, err := ValueOf(raw)
		if err != nil {
			return Filter{field: field, op: OpIn, err: err}
		}
		converted = append(converted, v)
	}
	return Filter{field: field, op: OpIn, vals: converted}
}

// And matches when every filter matches. And with no filters matches every
// record. It copies filters and carries the first term error.
func And(filters ...Filter) Filter {
	return Filter{
		and: copyTerms(filters),
		err: firstTermErr(filters),
	}
}

// Or matches when any filter matches. Or with no filters matches no record.
// It copies filters and carries the first term error.
func Or(filters ...Filter) Filter {
	return Filter{
		or:  copyTerms(filters),
		err: firstTermErr(filters),
	}
}

// Not matches when f does not match. It carries the error of f.
func Not(f Filter) Filter {
	cp := f
	return Filter{
		not: &cp,
		err: f.err,
	}
}

// copyTerms returns a non-nil copy of terms, so that And() and Or() differ from
// the zero filter.
func copyTerms(terms []Filter) []Filter {
	out := make([]Filter, len(terms))
	copy(out, terms)
	return out
}

func firstTermErr(terms []Filter) error {
	for _, t := range terms {
		if t.err != nil {
			return t.err
		}
	}
	return nil
}

var (
	_ json.Marshaler = Filter{}
	_ ListOption     = Filter{}
	_ ListOption     = FilterJSON(nil)
	_ WatchOption    = Filter{}
	_ WatchOption    = FilterJSON(nil)
)
