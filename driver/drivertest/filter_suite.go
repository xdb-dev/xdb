package drivertest

import (
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// testFilters covers every JSON query operator and combinator, FilterJSON,
// option combination, ordering, and pagination.
func (h *harness) testFilters(t *testing.T) {
	e := h.open(t)
	e.seedItems(t)

	t.Run("Operators", func(t *testing.T) { e.testFilterOperators(t) })
	t.Run("Combinators", func(t *testing.T) { e.testFilterCombinators(t) })
	t.Run("FilterJSON", func(t *testing.T) { e.testFilterJSON(t) })
	t.Run("CombinedOptions", func(t *testing.T) { e.testFilterCombinedOptions(t) })
	t.Run("MatchesFilterMatch", func(t *testing.T) { e.testFilterMatchesPureMatch(t) })
	t.Run("InvalidFilter", func(t *testing.T) { e.testInvalidFilter(t) })
	t.Run("OrderBy", func(t *testing.T) { e.testOrderBy(t) })
	t.Run("Pagination", func(t *testing.T) { e.testPagination(t) })
}

// seedItems writes six items. i-3 and i-5 have no tag. i-6 has % and _ in its
// name, to catch LIKE patterns that do not escape them.
func (e *env) seedItems(t *testing.T) {
	t.Helper()
	e.define(t, itemsSchema())

	day := func(month time.Month) time.Time {
		return time.Date(2024, month, 1, 0, 0, 0, 0, time.UTC)
	}
	items := []struct {
		id     string
		name   string
		qty    int
		price  float64
		active bool
		tag    any
		at     time.Time
	}{
		{"i-1", "Apple", 1, 1.5, true, "fruit", day(time.January)},
		{"i-2", "apple pie", 2, 7.25, false, "dessert", day(time.February)},
		{"i-3", "Banana", 3, 0.5, true, nil, day(time.March)},
		{"i-4", "cherry", 4, 12.0, false, "fruit", day(time.April)},
		{"i-5", "date", 5, 3.0, true, nil, day(time.May)},
		{"i-6", "50%_off", 6, 99.99, false, "promo", day(time.June)},
	}
	for _, it := range items {
		attrs := []xdb.AttrPair{
			xdb.Attr("name", it.name),
			xdb.Attr("qty", it.qty),
			xdb.Attr("price", it.price),
			xdb.Attr("active", it.active),
			xdb.Attr("created", it.at),
		}
		if it.tag != nil {
			attrs = append(attrs, xdb.Attr("tag", it.tag))
		}
		e.put(t, recordURI("items", it.id), attrs...)
	}
}

type filterCase struct {
	name   string
	filter xdb.Filter
	want   []string
}

func (e *env) runFilterCases(t *testing.T, cases []filterCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := e.list(t, "xdb:///items", tc.filter)
			requireStrings(t, sortedRecordIDs(page), tc.want, "List(%s)", tc.name)
			requireEqual(t, page.Total(), len(tc.want), "List(%s) total", tc.name)
		})
	}
}

func (e *env) testFilterOperators(t *testing.T) {
	march15 := time.Date(2024, time.March, 15, 0, 0, 0, 0, time.UTC)

	e.runFilterCases(t, []filterCase{
		{"eq_string", xdb.Eq("name", "Apple"), []string{"i-1"}},
		{"eq_case_sensitive", xdb.Eq("name", "apple"), []string{}},
		{"eq_int", xdb.Eq("qty", 3), []string{"i-3"}},
		{"eq_float", xdb.Eq("price", 7.25), []string{"i-2"}},
		{"eq_bool", xdb.Eq("active", true), []string{"i-1", "i-3", "i-5"}},
		{"eq_time", xdb.Eq("created", time.Date(2024, time.April, 1, 0, 0, 0, 0, time.UTC)), []string{"i-4"}},
		{"eq_id", xdb.Eq("id", "i-2"), []string{"i-2"}},
		{"ne_excludes_null", xdb.Ne("tag", "fruit"), []string{"i-2", "i-6"}},
		{"ne_bool", xdb.Ne("active", true), []string{"i-2", "i-4", "i-6"}},
		{"gt_int", xdb.Gt("qty", 4), []string{"i-5", "i-6"}},
		{"gte_int", xdb.Gte("qty", 4), []string{"i-4", "i-5", "i-6"}},
		{"lt_float", xdb.Lt("price", 1.5), []string{"i-3"}},
		{"lte_float", xdb.Lte("price", 1.5), []string{"i-1", "i-3"}},
		{"gt_float_int_operand", xdb.Gt("price", 7), []string{"i-2", "i-4", "i-6"}},
		{"gt_time", xdb.Gt("created", march15), []string{"i-4", "i-5", "i-6"}},
		{"lte_time", xdb.Lte("created", march15), []string{"i-1", "i-2", "i-3"}},
		{"in_int", xdb.In("qty", 1, 3, 5), []string{"i-1", "i-3", "i-5"}},
		{"in_string", xdb.In("tag", "fruit", "promo"), []string{"i-1", "i-4", "i-6"}},
		{"in_id", xdb.In("id", "i-2", "i-6", "i-9"), []string{"i-2", "i-6"}},
		{"in_no_match", xdb.In("tag", "none"), []string{}},
		{"contains", xdb.Contains("name", "an"), []string{"i-3"}},
		{"contains_case_sensitive", xdb.Contains("name", "APPLE"), []string{}},
		{"contains_wildcards", xdb.Contains("name", "%_"), []string{"i-6"}},
		{"contains_underscore", xdb.Contains("name", "_"), []string{"i-6"}},
		{"icontains", xdb.IContains("name", "APPLE"), []string{"i-1", "i-2"}},
		{"icontains_wildcards", xdb.IContains("name", "%_"), []string{"i-6"}},
		{"starts_with", xdb.StartsWith("name", "app"), []string{"i-2"}},
		{"starts_with_upper", xdb.StartsWith("name", "A"), []string{"i-1"}},
		{"starts_with_percent", xdb.StartsWith("name", "50%"), []string{"i-6"}},
		{"starts_with_wildcard", xdb.StartsWith("name", "%"), []string{}},
		{"ends_with", xdb.EndsWith("name", "e"), []string{"i-1", "i-2", "i-5"}},
		{"ends_with_underscore", xdb.EndsWith("name", "_off"), []string{"i-6"}},
		{"ends_with_wildcard", xdb.EndsWith("name", "_"), []string{}},
		{"is_null_true", xdb.IsNull("tag", true), []string{"i-3", "i-5"}},
		{"is_null_false", xdb.IsNull("tag", false), []string{"i-1", "i-2", "i-4", "i-6"}},
	})
}

func (e *env) testFilterCombinators(t *testing.T) {
	e.runFilterCases(t, []filterCase{
		{"and", xdb.And(xdb.Eq("active", true), xdb.Gte("qty", 3)), []string{"i-3", "i-5"}},
		{"and_empty", xdb.And(), []string{"i-1", "i-2", "i-3", "i-4", "i-5", "i-6"}},
		{"or", xdb.Or(xdb.Eq("name", "Apple"), xdb.Eq("qty", 6)), []string{"i-1", "i-6"}},
		{"or_empty", xdb.Or(), []string{}},
		{"not", xdb.Not(xdb.Eq("active", true)), []string{"i-2", "i-4", "i-6"}},
		{"not_excludes_null", xdb.Not(xdb.Eq("tag", "fruit")), []string{"i-2", "i-6"}},
		{"not_or", xdb.Not(xdb.Or(xdb.Eq("name", "Apple"), xdb.Eq("qty", 6))), []string{"i-2", "i-3", "i-4", "i-5"}},
		{"not_is_null", xdb.Not(xdb.IsNull("tag", true)), []string{"i-1", "i-2", "i-4", "i-6"}},
		{"nested", xdb.And(
			xdb.Or(xdb.Eq("tag", "fruit"), xdb.Eq("tag", "promo")),
			xdb.Not(xdb.Eq("qty", 4)),
		), []string{"i-1", "i-6"}},
		{"or_of_ands", xdb.Or(
			xdb.And(xdb.Eq("active", true), xdb.Lt("price", 1)),
			xdb.And(xdb.Eq("active", false), xdb.Gt("price", 50)),
		), []string{"i-3", "i-6"}},
	})
}

func (e *env) testFilterJSON(t *testing.T) {
	cases := []struct {
		name string
		json string
		want []string
	}{
		{"shorthand_eq", `{"tag":"fruit"}`, []string{"i-1", "i-4"}},
		{"implicit_and", `{"tag":"fruit","active":true}`, []string{"i-1"}},
		{"range", `{"qty":{"gte":2,"lt":5}}`, []string{"i-2", "i-3", "i-4"}},
		{"ne", `{"name":{"ne":"date"}}`, []string{"i-1", "i-2", "i-3", "i-4", "i-6"}},
		{"gt_float", `{"price":{"gt":10.5}}`, []string{"i-4", "i-6"}},
		{"lte_int_on_float", `{"price":{"lte":3}}`, []string{"i-1", "i-3", "i-5"}},
		{"in", `{"tag":{"in":["dessert","promo"]}}`, []string{"i-2", "i-6"}},
		{"contains", `{"name":{"contains":"err"}}`, []string{"i-4"}},
		{"icontains", `{"name":{"icontains":"APPLE"}}`, []string{"i-1", "i-2"}},
		{"starts_with", `{"name":{"starts_with":"Ba"}}`, []string{"i-3"}},
		{"ends_with", `{"name":{"ends_with":"y"}}`, []string{"i-4"}},
		{"is_null", `{"tag":{"is_null":true}}`, []string{"i-3", "i-5"}},
		{"time_string", `{"created":{"lt":"2024-02-15T00:00:00Z"}}`, []string{"i-1", "i-2"}},
		{"bool", `{"active":false}`, []string{"i-2", "i-4", "i-6"}},
		{"and", `{"$and":[{"active":true},{"price":{"gt":1}}]}`, []string{"i-1", "i-5"}},
		{"or", `{"$or":[{"name":"Apple"},{"name":{"ends_with":"y"}}]}`, []string{"i-1", "i-4"}},
		{"not", `{"$not":{"tag":"fruit"}}`, []string{"i-2", "i-6"}},
		{"nested", `{
			"$or": [
				{"tag": {"in": ["fruit", "promo"]}, "qty": {"gt": 3}},
				{"$not": {"active": false}, "price": {"lt": 1}}
			]
		}`, []string{"i-3", "i-4", "i-6"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := e.list(t, "xdb:///items", xdb.FilterJSON(tc.json))
			requireStrings(t, sortedRecordIDs(page), tc.want, "List(FilterJSON %s)", tc.name)
			requireEqual(t, page.Total(), len(tc.want), "List(FilterJSON %s) total", tc.name)
		})
	}
}

func (e *env) testFilterCombinedOptions(t *testing.T) {
	cases := []struct {
		name string
		opts []xdb.ListOption
		want []string
	}{
		{"two_filters", []xdb.ListOption{
			xdb.Gt("qty", 1),
			xdb.Lt("qty", 4),
		}, []string{"i-2", "i-3"}},
		{"two_json", []xdb.ListOption{
			xdb.FilterJSON(`{"active":true}`),
			xdb.FilterJSON(`{"qty":{"gt":1}}`),
		}, []string{"i-3", "i-5"}},
		{"filter_and_json", []xdb.ListOption{
			xdb.Eq("active", true),
			xdb.FilterJSON(`{"qty":{"gt":1}}`),
			xdb.FilterJSON(`{"name":{"ne":"date"}}`),
		}, []string{"i-3"}},
		{"json_or_and_filter", []xdb.ListOption{
			xdb.FilterJSON(`{"$or":[{"tag":"fruit"},{"tag":"promo"}]}`),
			xdb.Ne("qty", 4),
		}, []string{"i-1", "i-6"}},
		{"disjoint", []xdb.ListOption{
			xdb.Eq("active", true),
			xdb.FilterJSON(`{"active":false}`),
		}, []string{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := e.list(t, "xdb:///items", tc.opts...)
			requireStrings(t, sortedRecordIDs(page), tc.want, "List(%s)", tc.name)
			requireEqual(t, page.Total(), len(tc.want), "List(%s) total", tc.name)
		})
	}
}

// testFilterMatchesPureMatch checks that the backend and [xdb.Filter.Match]
// agree on every record for a set of filters.
func (e *env) testFilterMatchesPureMatch(t *testing.T) {
	all := e.list(t, "xdb:///items")
	requireEqual(t, all.Len(), 6, "List(items) count")

	filters := []xdb.Filter{
		xdb.Ne("tag", "fruit"),
		xdb.Not(xdb.Eq("tag", "fruit")),
		xdb.Not(xdb.Ne("tag", "fruit")),
		xdb.Or(xdb.IsNull("tag", true), xdb.Gt("price", 10)),
		xdb.In("tag", "fruit", "dessert"),
		xdb.Contains("name", "%"),
		xdb.Gte("created", time.Date(2024, time.May, 1, 0, 0, 0, 0, time.UTC)),
	}
	for i, f := range filters {
		var want []string
		for rec := range all.All() {
			if f.Match(rec) {
				want = append(want, rec.URI().ID())
			}
		}

		page := e.list(t, "xdb:///items", f)
		got := sortedRecordIDs(page)
		if want == nil {
			want = []string{}
		}
		requireStrings(t, got, sortStrings(want), "List(filter %d) vs Filter.Match", i)
	}
}

func (e *env) testInvalidFilter(t *testing.T) {
	cases := []struct {
		name string
		json string
	}{
		{"malformed", `{"name":`},
		{"not_object", `["name"]`},
		{"unknown_combinator", `{"$xor":[]}`},
		{"unknown_operator", `{"qty":{"between":[1,2]}}`},
		{"null_operand", `{"tag":null}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.store.List(e.ctx, "xdb:///items", xdb.FilterJSON(tc.json))
			requireErrorIs(t, err, xdb.ErrInvalidFilter, "List(FilterJSON %s)", tc.name)
		})
	}

	t.Run("bad_value", func(t *testing.T) {
		_, err := e.store.List(e.ctx, "xdb:///items", xdb.Eq("qty", struct{}{}))
		requireErrorIs(t, err, xdb.ErrInvalidArgument, "List(Eq with unsupported value)")
	})
}

func (e *env) testOrderBy(t *testing.T) {
	cases := []struct {
		name    string
		orderBy xdb.OrderBy
		want    []string
	}{
		{"int_asc", xdb.OrderBy{"qty"}, []string{"i-1", "i-2", "i-3", "i-4", "i-5", "i-6"}},
		{"int_desc", xdb.OrderBy{"-qty"}, []string{"i-6", "i-5", "i-4", "i-3", "i-2", "i-1"}},
		{"float_desc", xdb.OrderBy{"-price"}, []string{"i-6", "i-4", "i-2", "i-5", "i-1", "i-3"}},
		{"time_asc", xdb.OrderBy{"created"}, []string{"i-1", "i-2", "i-3", "i-4", "i-5", "i-6"}},
		{"id_desc", xdb.OrderBy{"-id"}, []string{"i-6", "i-5", "i-4", "i-3", "i-2", "i-1"}},
		{"multi_key", xdb.OrderBy{"active", "-qty"}, []string{"i-6", "i-4", "i-2", "i-5", "i-3", "i-1"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := e.list(t, "xdb:///items", tc.orderBy)
			requireStrings(t, recordIDs(page), tc.want, "List(OrderBy %v)", tc.orderBy)
		})
	}

	t.Run("with_filter", func(t *testing.T) {
		page := e.list(t, "xdb:///items", xdb.Eq("active", true), xdb.OrderBy{"-price"})
		requireStrings(t, recordIDs(page), []string{"i-5", "i-1", "i-3"}, "List(active, -price)")
	})

	t.Run("version_and_updated", func(t *testing.T) {
		e.patch(t, recordURI("items", "i-3"), xdb.Attr("qty", 3))

		page := e.list(t, "xdb:///items", xdb.OrderBy{"-_version", "id"}, xdb.Limit(1))
		requireStrings(t, recordIDs(page), []string{"i-3"}, "List(OrderBy -_version)")

		latest := e.list(t, "xdb:///items", xdb.OrderBy{"-_updated", "-id"}, xdb.Limit(1))
		requireStrings(t, recordIDs(latest), []string{"i-3"}, "List(OrderBy -_updated)")
	})
}

func (e *env) testPagination(t *testing.T) {
	order := xdb.OrderBy{"qty"}
	cases := []struct {
		name  string
		opts  []xdb.ListOption
		want  []string
		total int
		next  int
	}{
		{"first_page", []xdb.ListOption{order, xdb.Limit(2)}, []string{"i-1", "i-2"}, 6, 2},
		{"middle_page", []xdb.ListOption{order, xdb.Limit(2), xdb.Offset(2)}, []string{"i-3", "i-4"}, 6, 4},
		{"last_page", []xdb.ListOption{order, xdb.Limit(2), xdb.Offset(4)}, []string{"i-5", "i-6"}, 6, 0},
		{"short_last_page", []xdb.ListOption{order, xdb.Limit(4), xdb.Offset(4)}, []string{"i-5", "i-6"}, 6, 0},
		{"past_the_end", []xdb.ListOption{order, xdb.Limit(2), xdb.Offset(10)}, []string{}, 6, 0},
		{"no_limit", []xdb.ListOption{order}, []string{"i-1", "i-2", "i-3", "i-4", "i-5", "i-6"}, 6, 0},
		{"filtered", []xdb.ListOption{order, xdb.Gte("qty", 2), xdb.Limit(2), xdb.Offset(2)}, []string{"i-4", "i-5"}, 5, 4},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page := e.list(t, "xdb:///items", tc.opts...)
			requireStrings(t, recordIDs(page), tc.want, "List(%s) IDs", tc.name)
			requireEqual(t, page.Len(), len(tc.want), "List(%s) Len", tc.name)
			requireEqual(t, page.Total(), tc.total, "List(%s) Total", tc.name)
			requireEqual(t, page.NextOffset(), tc.next, "List(%s) NextOffset", tc.name)
		})
	}

	t.Run("walk_all_pages", func(t *testing.T) {
		var seen []string
		offset := 0
		for range 10 {
			page := e.list(t, "xdb:///items", order, xdb.Limit(4), xdb.Offset(offset))
			seen = append(seen, recordIDs(page)...)
			if page.NextOffset() == 0 {
				break
			}
			offset = page.NextOffset()
		}
		requireStrings(t, seen, []string{"i-1", "i-2", "i-3", "i-4", "i-5", "i-6"}, "IDs across pages")
	})
}
