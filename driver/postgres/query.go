package postgres

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// The filter, order, and page compilers are the ones of [sqlstore], so that
// both SQL drivers return the same records in the same order.

// --- Filter -> WHERE ---

// compileFilter compiles f with [sqlstore.CompileFilter] and binds the
// operands on b.
func compileFilter(b *builder, f xdb.Filter, resolve fieldResolver) (string, error) {
	cond, args, err := sqlstore.CompileFilter(b.d, f, sqlstore.FieldResolver(resolve), b.args)
	if err != nil {
		return "", err
	}
	b.args = args
	return cond, nil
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
// NULL sorts above every value, the Postgres default that plain indexes use.
// Errors match [xdb.ErrInvalidArgument].
func compileOrder(order []string, resolve fieldResolver) (string, error) {
	tiebreaker := "id"
	if _, _, isLog := resolve("_ts"); isLog {
		tiebreaker = "seq"
	}
	idExpr, _, _ := resolve(tiebreaker)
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
		hasID = hasID || field == tiebreaker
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
// _version, _updated, seq, or _ts when rec has no attribute of that name.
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
	case "seq":
		return xdb.IntVal(rec.Seq()), rec.Seq() != 0
	case "_ts":
		return xdb.TimeVal(rec.Timestamp()), rec.Seq() != 0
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
