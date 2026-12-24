package sqlstore

import (
	"bytes"
	"cmp"
	"slices"
	"strings"

	"github.com/xdb-dev/xdb"
)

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

	sorted, err := filterSort(items, recOf, opts.Filter, terms)
	if err != nil {
		return xdb.Page[T]{}, err
	}
	return paginate(sorted, opts), nil
}

func filterSort[T any](items []T, recOf func(T) xdb.Record, filter *xdb.Filter, terms []orderTerm) ([]T, error) {
	kept := items
	if filter != nil {
		if err := filter.Err(); err != nil {
			return nil, invalidFilter("%v", err)
		}

		kept = nil
		for _, item := range items {
			if filter.Match(recOf(item)) {
				kept = append(kept, item)
			}
		}
	}

	sorted := slices.Clone(kept)
	slices.SortStableFunc(sorted, func(a, b T) int {
		return compareRecords(recOf(a), recOf(b), terms)
	})
	return sorted, nil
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
