package sqlstore

import (
	"fmt"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// builder collects the arguments of one parameterized statement and numbers
// its placeholders through [Exprs.Placeholder].
type builder struct {
	d    Exprs
	args []any
}

func newBuilder(d Exprs) *builder {
	return &builder{d: d}
}

// bind appends v as the next argument and returns its placeholder.
func (b *builder) bind(v any) string {
	b.args = append(b.args, v)
	return b.d.Placeholder(len(b.args))
}

// binds binds each of vals and returns the placeholders joined by ", ".
func (b *builder) binds(vals ...any) string {
	marks := make([]string, len(vals))
	for i, v := range vals {
		marks[i] = b.bind(v)
	}
	return strings.Join(marks, ", ")
}

// bindValue binds v in the encoding of the dialect.
func (b *builder) bindValue(v xdb.Value) (string, error) {
	arg, err := b.d.EncodeValue(v)
	if err != nil {
		return "", err
	}
	return b.bind(arg), nil
}

// in returns the membership test of col against vals from [Exprs.InExpr].
func (b *builder) in(col string, vals []any) string {
	expr, args := b.d.InExpr(col, len(b.args)+1, vals)
	b.args = append(b.args, args...)
	return expr
}

// --- Filter -> WHERE ---

// SQL conditions that keep SQL three-valued logic for a column of a
// different kind than the operand: NULL when the column is NULL, otherwise
// false (never) or true (always).
const (
	neverFmt  = "%s <> %s"
	alwaysFmt = "%s = %s"
)

// CompileFilter compiles f into a parameterized SQL condition, for a backend
// that does not use [Store]. It appends the operands to args and returns the
// extended list, so placeholders continue after the arguments of the caller.
// A dotted field reads a path inside a [xdb.JSON] column.
// Errors match [xdb.ErrInvalidFilter].
func CompileFilter(d Exprs, f xdb.Filter, resolve FieldResolver, args []any) (string, []any, error) {
	b := &builder{d: d, args: args}
	cond, err := compileFilter(b, f, resolve)
	return cond, b.args, err
}

// compileFilter compiles f into a parameterized SQL condition. It binds the
// operands on b, encoded by the dialect for the kind of their column.
// Errors match [xdb.ErrInvalidFilter].
func compileFilter(b *builder, f xdb.Filter, resolve FieldResolver) (string, error) {
	if err := f.Err(); err != nil {
		return "", fmt.Errorf("%w: %w", xdb.ErrInvalidFilter, err)
	}

	isLeaf := f.Field() != "" || f.Op() != ""
	if isLeaf {
		return compileLeaf(b, f, resolve)
	}

	if inner, ok := f.NotTerm(); ok {
		sql, err := compileFilter(b, inner, resolve)
		if err != nil {
			return "", err
		}
		return "NOT (" + sql + ")", nil
	}

	var ands, ors []xdb.Filter
	for t := range f.AndTerms() {
		ands = append(ands, t)
	}
	for t := range f.OrTerms() {
		ors = append(ors, t)
	}

	switch {
	case len(ands) > 0:
		return compileTerms(b, ands, " AND ", resolve)
	case len(ors) > 0:
		return compileTerms(b, ors, " OR ", resolve)
	}

	// The zero filter and And() match every record, and Or() matches none.
	if f.Match(xdb.Record{}) {
		return "1=1", nil
	}
	return "1=0", nil
}

func compileTerms(b *builder, terms []xdb.Filter, sep string, resolve FieldResolver) (string, error) {
	parts := make([]string, 0, len(terms))
	for _, t := range terms {
		sql, err := compileFilter(b, t, resolve)
		if err != nil {
			return "", err
		}
		parts = append(parts, sql)
	}
	return "(" + strings.Join(parts, sep) + ")", nil
}

var compareOps = map[xdb.FilterOp]string{
	xdb.OpEq:  "=",
	xdb.OpNe:  "<>",
	xdb.OpGt:  ">",
	xdb.OpGte: ">=",
	xdb.OpLt:  "<",
	xdb.OpLte: "<=",
}

func compileLeaf(b *builder, f xdb.Filter, resolve FieldResolver) (string, error) {
	field := f.Field()
	expr, kind, ok := resolve(field)
	if !ok {
		col, path, isPath := resolveJSONPath(field, resolve)
		if !isPath {
			return "", invalidFilter("unknown field %q", field)
		}
		leaf := jsonLeaf{
			b:    b,
			f:    f,
			col:  col,
			path: path,
		}
		return leaf.compile()
	}

	switch f.Op() {
	case xdb.OpIsNull:
		null, err := f.Value().AsBool()
		if err != nil {
			return "", invalidFilter("field %q is_null needs a bool", field)
		}
		if null {
			return expr + " IS NULL", nil
		}
		return expr + " IS NOT NULL", nil

	case xdb.OpEq, xdb.OpNe, xdb.OpGt, xdb.OpGte, xdb.OpLt, xdb.OpLte:
		return compileCompare(b, f, expr, kind)

	case xdb.OpIn:
		return compileIn(b, f, expr, kind)

	case xdb.OpContains, xdb.OpIContains, xdb.OpStartsWith, xdb.OpEndsWith:
		return compileString(b, f, expr, kind)

	default:
		return "", invalidFilter("field %q: unknown operator %q", field, f.Op())
	}
}

func compileCompare(b *builder, f xdb.Filter, expr string, kind xdb.Kind) (string, error) {
	if f.Value().IsNull() {
		return "", invalidFilter("field %q %s: null is not a value, use is_null", f.Field(), f.Op())
	}

	operand, ok := coerce(kind, f.Value())
	if !ok {
		if f.Op() == xdb.OpNe {
			return fmt.Sprintf(alwaysFmt, expr, expr), nil
		}
		return fmt.Sprintf(neverFmt, expr, expr), nil
	}

	arg, err := b.d.EncodeValue(operand)
	if err != nil {
		return "", invalidFilter("field %q: %v", f.Field(), err)
	}
	return expr + " " + compareOps[f.Op()] + " " + b.bind(arg), nil
}

func compileIn(b *builder, f xdb.Filter, expr string, kind xdb.Kind) (string, error) {
	var args []any
	for v := range f.Values() {
		if v.IsNull() {
			return "", invalidFilter("field %q in: null is not a value", f.Field())
		}

		operand, ok := coerce(kind, v)
		if !ok {
			continue
		}

		arg, err := b.d.EncodeValue(operand)
		if err != nil {
			return "", invalidFilter("field %q: %v", f.Field(), err)
		}
		args = append(args, arg)
	}

	if len(args) == 0 {
		return fmt.Sprintf(neverFmt, expr, expr), nil
	}
	return b.in(expr, args), nil
}

func compileString(b *builder, f xdb.Filter, expr string, kind xdb.Kind) (string, error) {
	s, err := f.Value().AsString()
	if err != nil {
		return "", invalidFilter("field %q %s needs a string", f.Field(), f.Op())
	}

	if kind != xdb.String {
		return fmt.Sprintf(neverFmt, expr, expr), nil
	}

	param := b.bind(s)
	switch f.Op() {
	case xdb.OpContains:
		return b.d.ContainsExpr(expr, param), nil
	case xdb.OpIContains:
		return b.d.IContainsExpr(expr, param), nil
	case xdb.OpStartsWith:
		return b.d.StartsWithExpr(expr, param), nil
	default:
		return b.d.EndsWithExpr(expr, param), nil
	}
}

// coerce converts operand v to the column kind, as [xdb.Filter.Match]
// compares them: int and float compare as numbers, and a string compares with
// a time when it parses as RFC 3339. It reports false when the kinds cannot
// be compared.
func coerce(kind xdb.Kind, v xdb.Value) (xdb.Value, bool) {
	switch {
	case v.Kind() == kind:
		return v, true
	case kind == xdb.Float && v.Kind() == xdb.Int:
		n, _ := v.AsInt()
		return xdb.FloatVal(float64(n)), true
	case kind == xdb.Int && v.Kind() == xdb.Float:
		return v, true
	case kind == xdb.Time && v.Kind() == xdb.String:
		s, _ := v.AsString()
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return xdb.Value{}, false
		}
		return xdb.TimeVal(t), true
	default:
		return xdb.Value{}, false
	}
}

func invalidFilter(format string, args ...any) error {
	return &xdb.Error{
		Code:    xdb.CodeInvalidArgument,
		Message: fmt.Sprintf(format, args...),
		Err:     xdb.ErrInvalidFilter,
	}
}

// --- OrderBy -> ORDER BY ---

// compileOrder compiles order fields ("-" prefix for descending) into an
// ORDER BY list. It appends "id ASC" as the tiebreaker unless id is ordered.
// The tiebreaker of a log is seq.
//
// NULL sorts below every value, as in SQLite and [SortedPage]. The list says so,
// because [Keyset] depends on it and the default differs between databases.
// Errors match [xdb.ErrInvalidArgument].
func compileOrder(order []string, resolve FieldResolver) (string, error) {
	last := tiebreaker(resolve)
	idExpr, _, _ := resolve(last)

	var parts []string
	hasID := false
	for _, raw := range order {
		field, desc := strings.CutPrefix(raw, "-")

		expr, _, ok := resolve(field)
		if !ok {
			return "", invalidArgument("", "cannot order by %q", raw)
		}

		isSystem := field == "id" || strings.HasPrefix(field, "_")
		dir := " ASC"
		nulls := " NULLS FIRST"
		if desc {
			dir = " DESC"
			nulls = " NULLS LAST"
		}
		if !isSystem {
			dir += nulls
		}
		parts = append(parts, expr+dir)
		hasID = hasID || field == last
	}

	if !hasID {
		parts = append(parts, idExpr+" ASC")
	}
	return strings.Join(parts, ", "), nil
}

// tiebreaker returns the unique field that completes every order: seq in a
// log, the only schema with a _ts column, and id in any other.
func tiebreaker(resolve FieldResolver) string {
	if _, kind, ok := resolve("_ts"); ok && kind == xdb.Time {
		return "seq"
	}
	return "id"
}

// orderTerm is one parsed order field.
type orderTerm struct {
	field string
	desc  bool
}

func parseOrder(order []string) ([]orderTerm, error) {
	terms := make([]orderTerm, 0, len(order))
	for _, raw := range order {
		field, desc := strings.CutPrefix(raw, "-")
		if !safeKey(field) {
			return nil, invalidArgument("", "cannot order by %q", raw)
		}
		terms = append(terms, orderTerm{
			field: field,
			desc:  desc,
		})
	}
	return terms, nil
}

// --- Pagination ---

// noLimit is the LIMIT bound when [xdb.ListOptions.Limit] is <= 0, so that an
// OFFSET is valid on every dialect.
const noLimit = int64(1<<63 - 1)

// limitOffset returns the LIMIT and OFFSET clause of opts.
func limitOffset(b *builder, opts xdb.ListOptions) string {
	limit := int64(opts.Limit)
	if limit <= 0 {
		limit = noLimit
	}
	offset := max(int64(opts.Offset), 0)
	return " LIMIT " + b.bind(limit) + " OFFSET " + b.bind(offset)
}

// nextOffset returns the offset of the page after one of n items at offset,
// or 0 when no items remain.
func nextOffset(offset, n, total int) int {
	next := max(offset, 0) + n
	if n == 0 || next >= total {
		return 0
	}
	return next
}

// paginate returns the window of items selected by opts.
func paginate[T any](items []T, opts xdb.ListOptions) xdb.Page[T] {
	total := len(items)
	start := min(max(opts.Offset, 0), total)
	end := total
	if opts.Limit > 0 {
		end = min(start+opts.Limit, total)
	}

	window := items[start:end]
	return xdb.NewPage(window, total, nextOffset(start, len(window), total))
}
