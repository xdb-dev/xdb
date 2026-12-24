package postgres

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// The filter, order, and page compilers are the ones of [sqlstore], so that
// both SQL drivers return the same records in the same order.

// --- Filter -> WHERE ---

// SQL conditions that keep SQL three-valued logic for a column of a
// different kind than the operand: NULL when the column is NULL, otherwise
// false (never) or true (always).
const (
	neverFmt  = "%s <> %s"
	alwaysFmt = "%s = %s"
)

// compileFilter compiles f into a parameterized SQL condition. It binds the
// operands on b, encoded by the dialect for the kind of their column.
// Errors match [xdb.ErrInvalidFilter].
func compileFilter(b *builder, f xdb.Filter, resolve fieldResolver) (string, error) {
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

func compileTerms(b *builder, terms []xdb.Filter, sep string, resolve fieldResolver) (string, error) {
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

func compileLeaf(b *builder, f xdb.Filter, resolve fieldResolver) (string, error) {
	field := f.Field()
	expr, kind, ok := resolve(field)
	if !ok {
		return "", invalidFilter("unknown field %q", field)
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
// NULL sorts above every value, the Postgres default that plain indexes use.
// Errors match [xdb.ErrInvalidArgument].
func compileOrder(order []string, resolve fieldResolver) (string, error) {
	idExpr, _, _ := resolve("id")

	var parts []string
	hasID := false
	for _, raw := range order {
		field, desc := strings.CutPrefix(raw, "-")

		expr, _, ok := resolve(field)
		if !ok {
			return "", invalidArgument("", "cannot order by %q", raw)
		}

		dir := " ASC"
		if desc {
			dir = " DESC"
		}
		parts = append(parts, expr+dir)
		hasID = hasID || field == "id"
	}

	if !hasID {
		parts = append(parts, idExpr+" ASC")
	}
	return strings.Join(parts, ", "), nil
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

// --- In-memory lists ---

// KV lists and link lists that SQL cannot filter (KV rows, edge props,
// polymorphic targets) are filtered with [xdb.Filter.Match], sorted, and
// paginated in memory.

// filterSortPage keeps the items whose record matches opts.Filter, sorts them
// by opts.OrderBy, and returns the page that opts selects. Ties keep URI
// order. Errors match [xdb.ErrInvalidFilter] or [xdb.ErrInvalidArgument].
func filterSortPage[T any](items []T, recOf func(T) xdb.Record, opts xdb.ListOptions) (xdb.Page[T], error) {
	terms, err := parseOrder(opts.OrderBy)
	if err != nil {
		return xdb.Page[T]{}, err
	}

	kept := items
	if opts.Filter != nil {
		if err := opts.Filter.Err(); err != nil {
			return xdb.Page[T]{}, invalidFilter("%v", err)
		}

		kept = nil
		for _, item := range items {
			if opts.Filter.Match(recOf(item)) {
				kept = append(kept, item)
			}
		}
	}

	sorted := slices.Clone(kept)
	slices.SortStableFunc(sorted, func(a, b T) int {
		return compareRecords(recOf(a), recOf(b), terms)
	})
	return paginate(sorted, opts), nil
}

func compareRecords(a, b xdb.Record, terms []orderTerm) int {
	for _, t := range terms {
		av, aok := recordField(a, t.field)
		bv, bok := recordField(b, t.field)

		c := compareSortValues(av, aok, bv, bok)
		if t.desc {
			c = -c
		}
		if c != 0 {
			return c
		}
	}
	return strings.Compare(a.URI().String(), b.URI().String())
}

// recordField returns the attribute field of rec, or the system field id,
// _version, or _updated when rec has no attribute of that name.
func recordField(rec xdb.Record, field string) (xdb.Value, bool) {
	if v, ok := rec.Get(field); ok && !v.IsNull() {
		return v, true
	}

	switch field {
	case "id":
		return xdb.StringVal(rec.URI().ID()), true
	case "_version":
		return xdb.IntVal(rec.Version()), true
	case "_updated":
		return xdb.TimeVal(rec.Updated()), true
	}
	return xdb.Value{}, false
}

// compareSortValues orders a missing value first, then compares values.
func compareSortValues(a xdb.Value, aok bool, b xdb.Value, bok bool) int {
	switch {
	case !aok && !bok:
		return 0
	case !aok:
		return -1
	case !bok:
		return 1
	}
	return compareValues(a, b)
}

// compareValues orders two values: numbers by value, other values of one kind
// by their natural order, and values of different kinds by kind.
func compareValues(a, b xdb.Value) int {
	if isNumber(a) && isNumber(b) {
		return cmp.Compare(number(a), number(b))
	}
	if a.Kind() != b.Kind() {
		return cmp.Compare(a.Kind(), b.Kind())
	}

	switch a.Kind() {
	case xdb.Bool:
		x, _ := a.AsBool()
		y, _ := b.AsBool()
		return cmp.Compare(boolRank(x), boolRank(y))
	case xdb.Time:
		x, _ := a.AsTime()
		y, _ := b.AsTime()
		return x.Compare(y)
	case xdb.Bytes:
		x, _ := a.AsBytes()
		y, _ := b.AsBytes()
		return bytes.Compare(x, y)
	default:
		return strings.Compare(a.String(), b.String())
	}
}

func isNumber(v xdb.Value) bool {
	return v.Kind() == xdb.Int || v.Kind() == xdb.Float
}

func number(v xdb.Value) float64 {
	if n, err := v.AsInt(); err == nil {
		return float64(n)
	}
	f, _ := v.AsFloat()
	return f
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
