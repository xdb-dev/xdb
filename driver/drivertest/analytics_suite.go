package drivertest

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// testAnalytics covers JSON path filters, Count, and Aggregate.
func (h *harness) testAnalytics(t *testing.T) {
	e := h.open(t)
	e.seedHits(t)

	t.Run("JSONPathFilters", func(t *testing.T) { e.testJSONPathFilters(t) })
	t.Run("JSONPathPages", func(t *testing.T) { e.testJSONPathPages(t) })
	t.Run("Count", func(t *testing.T) { e.testCount(t) })
	t.Run("Aggregate", func(t *testing.T) { e.testAggregate(t) })
	t.Run("MatchesEvaluate", func(t *testing.T) { e.testAggregateMatchesEvaluate(t) })
	t.Run("InvalidAggregate", func(t *testing.T) { e.testInvalidAggregate(t) })
	t.Run("Tx", func(t *testing.T) { e.testAggregateTx(t) })
	t.Run("KV", h.testAggregateKV)
}

// plainDriver hides every optional capability of a driver, so that a store
// over it computes aggregates with [xdb.AggOptions.Evaluate].
type plainDriver struct{ xdb.Driver }

// hitsSchema has a column of each kind that aggregates read.
func hitsSchema(opts ...xdb.SchemaOption) xdb.SchemaDef {
	base := []xdb.SchemaOption{
		xdb.Field("path", xdb.String),
		xdb.Field("ms", xdb.Int),
		xdb.Field("score", xdb.Float),
		xdb.Field("bot", xdb.Bool),
		xdb.Field("at", xdb.Time),
		xdb.Field("props", xdb.JSON),
		xdb.Edge("site", "sites", xdb.Single),
	}
	return xdb.Schema("hits", append(base, opts...)...)
}

func sitesSchema() xdb.SchemaDef {
	return xdb.Schema("sites", xdb.Field("name", xdb.String))
}

type hit struct {
	id    string
	path  any
	ms    any
	score any
	bot   any
	at    any
	props string
	site  any
}

func (e *env) putHit(t *testing.T, it hit) {
	t.Helper()
	e.put(t, recordURI("hits", it.id), it.attrs()...)
}

func (it hit) attrs() []xdb.AttrPair {
	vals := map[string]any{
		"path":  it.path,
		"ms":    it.ms,
		"score": it.score,
		"bot":   it.bot,
		"at":    it.at,
		"site":  it.site,
	}
	if it.props != "" {
		vals["props"] = json.RawMessage(it.props)
	}

	var attrs []xdb.AttrPair
	for name, v := range vals {
		if v != nil {
			attrs = append(attrs, xdb.Attr(name, v))
		}
	}
	return attrs
}

// hitTime returns a time in 2026. 2026-03-01 is a Sunday.
func hitTime(month time.Month, day, hour, minute int) time.Time {
	return time.Date(2026, month, day, hour, minute, 30, 0, time.UTC)
}

func sampleHits() []hit {
	return []hit{
		{"h-1", "/a", 10, 0.5, false, hitTime(3, 1, 9, 5), `{"utm":{"source":"hn"},"n":1,"ok":true,"0":"zero"}`, "s-1"},
		{"h-2", "/a", 30, 1.5, false, hitTime(3, 1, 9, 45), `{"utm":{"source":"x"},"n":1.0,"ok":false}`, "s-1"},
		{"h-3", "/b", 20, nil, true, hitTime(3, 2, 0, 0), `{"utm":{"source":"hn"},"n":2.5,"tags":["a","b"]}`, "s-2"},
		{"h-4", "/B", nil, 2.25, true, hitTime(3, 2, 10, 5), `{"utm":null,"n":"many","null":"text"}`, nil},
		{"h-5", nil, 40, 4.0, nil, hitTime(3, 31, 23, 59), `{"utm":"flat","n":-3,"n-1":{"0":7}}`, "s-2"},
		{"h-6", "/a", -5, 0.25, false, hitTime(4, 1, 0, 0), ``, nil},
		{"h-7", "", 0, 0.0, true, nil, `["not","an","object"]`, "s-1"},
	}
}

func (e *env) seedHits(t *testing.T, opts ...xdb.SchemaOption) {
	t.Helper()
	e.define(t, sitesSchema(), hitsSchema(opts...))
	for _, id := range []string{"s-1", "s-2"} {
		e.put(t, recordURI("sites", id), xdb.Attr("name", id))
	}
	for _, it := range sampleHits() {
		e.putHit(t, it)
	}
}

func rowsJSON(t *testing.T, rows []xdb.Row) string {
	t.Helper()
	out := ""
	for _, r := range rows {
		raw, err := json.Marshal(r)
		requireNoError(t, err, "marshal row")
		out += string(raw) + "\n"
	}
	return out
}

func (e *env) aggregate(t *testing.T, opts ...xdb.AggOption) string {
	t.Helper()
	return e.aggregateOf(t, "xdb:///hits", opts...)
}

func (e *env) aggregateOf(t *testing.T, uri string, opts ...xdb.AggOption) string {
	t.Helper()
	rows, err := e.store.Aggregate(e.ctx, uri, opts...)
	requireNoError(t, err, "Aggregate")
	return rowsJSON(t, rows)
}

// requireEvaluated checks that Aggregate returns the same rows as the
// in-memory evaluation of the stored records.
func (e *env) requireEvaluated(t *testing.T, name string, opts ...xdb.AggOption) {
	t.Helper()
	e.requireEvaluatedOf(t, "xdb:///hits", name, opts...)
}

func (e *env) requireEvaluatedOf(t *testing.T, uri, name string, opts ...xdb.AggOption) {
	t.Helper()

	plain, err := xdb.Open(plainDriver{e.drv})
	requireNoError(t, err, "Open plain store")
	rows, err := plain.Aggregate(e.ctx, uri, opts...)
	requireNoError(t, err, "%s: evaluate", name)

	requireEqual(t, e.aggregateOf(t, uri, opts...), rowsJSON(t, rows), "%s: Aggregate", name)
}

func jsonPathFilters() []filterCase {
	return []filterCase{
		{"eq_nested", xdb.Eq("props.utm.source", "hn"), []string{"h-1", "h-3"}},
		{"ne_nested", xdb.Ne("props.utm.source", "hn"), []string{"h-2"}},
		{"eq_int", xdb.Eq("props.n", 1), []string{"h-1", "h-2"}},
		{"eq_float_whole", xdb.Eq("props.n", 1.0), []string{"h-1", "h-2"}},
		{"eq_float", xdb.Eq("props.n", 2.5), []string{"h-3"}},
		{"eq_string_not_number", xdb.Eq("props.n", "1"), []string{}},
		{"ne_other_kind", xdb.Ne("props.n", "many"), []string{"h-1", "h-2", "h-3", "h-5"}},
		{"gt", xdb.Gt("props.n", 0), []string{"h-1", "h-2", "h-3"}},
		{"lte", xdb.Lte("props.n", 1), []string{"h-1", "h-2", "h-5"}},
		{"gt_string", xdb.Gt("props.utm.source", "Z"), []string{"h-1", "h-2", "h-3"}},
		{"eq_bool", xdb.Eq("props.ok", true), []string{"h-1"}},
		{"ne_bool", xdb.Ne("props.ok", true), []string{"h-2"}},
		{"bool_is_not_a_number", xdb.Eq("props.ok", 1), []string{}},
		{"in_mixed", xdb.In("props.n", 2.5, "many", -3), []string{"h-3", "h-4", "h-5"}},
		{"in_empty", xdb.In("props.n"), []string{}},
		{"contains", xdb.Contains("props.n", "an"), []string{"h-4"}},
		{"icontains", xdb.IContains("props.utm.source", "HN"), []string{"h-1", "h-3"}},
		{"starts_with", xdb.StartsWith("props.utm.source", "h"), []string{"h-1", "h-3"}},
		{"ends_with", xdb.EndsWith("props.utm.source", "n"), []string{"h-1", "h-3"}},
		{"is_null", xdb.IsNull("props.utm.source", true), []string{"h-4", "h-5", "h-6", "h-7"}},
		{"json_null_is_null", xdb.IsNull("props.utm", true), []string{"h-4", "h-6", "h-7"}},
		{"object_is_not_null", xdb.IsNull("props.utm", false), []string{"h-1", "h-2", "h-3", "h-5"}},
		{"not_excludes_null", xdb.Not(xdb.Eq("props.utm.source", "hn")), []string{"h-2"}},
		{"not_other_kind", xdb.Not(xdb.Gt("props.n", 0)), []string{"h-4", "h-5"}},
		{"digit_key", xdb.Eq("props.0", "zero"), []string{"h-1"}},
		{"array_has_no_keys", xdb.IsNull("props.tags.0", false), []string{}},
		{"dash_and_digits", xdb.Eq("props.n-1.0", 7), []string{"h-5"}},
		{"null_key", xdb.Eq("props.null", "text"), []string{"h-4"}},
		{"with_column", xdb.And(xdb.Eq("path", "/a"), xdb.Eq("props.n", 1)), []string{"h-1", "h-2"}},
	}
}

func (e *env) testJSONPathFilters(t *testing.T) {
	for _, tc := range jsonPathFilters() {
		t.Run(tc.name, func(t *testing.T) {
			page := e.list(t, "xdb:///hits", tc.filter)
			requireStrings(t, sortedRecordIDs(page), tc.want, "List(%s)", tc.name)

			var matched []string
			for rec := range e.list(t, "xdb:///hits").All() {
				if tc.filter.Match(rec) {
					matched = append(matched, rec.URI().ID())
				}
			}
			requireStrings(t, sortStrings(matched), sortStrings(tc.want), "Match(%s)", tc.name)
		})
	}

	for _, field := range []string{"props.", "props..a", "props.a b", "props.a'b", "path.a", "nope.a"} {
		_, err := e.store.List(e.ctx, "xdb:///hits", xdb.Eq(field, 1))
		requireErrorIs(t, err, xdb.ErrInvalidFilter, "List(%q)", field)
	}
}

// testJSONPathPages covers a JSON path filter with cursors, in List and Scan.
func (e *env) testJSONPathPages(t *testing.T) {
	filter := xdb.Gte("props.n", -3)
	order := xdb.OrderBy{"-ms"}
	want := []string{"h-5", "h-2", "h-3", "h-1"}

	var paged []string
	cursor := ""
	for {
		page := e.list(t, "xdb:///hits", filter, order, xdb.Limit(1), xdb.After(cursor))
		for rec := range page.All() {
			paged = append(paged, rec.URI().ID())
		}
		cursor = page.NextCursor()
		if cursor == "" || len(paged) > len(want) {
			break
		}
	}
	requireStrings(t, paged, want, "List pages")

	scanned := make([]string, 0, len(want))
	for rec, err := range e.store.Scan(e.ctx, "xdb:///hits", filter, order) {
		requireNoError(t, err, "Scan")
		scanned = append(scanned, rec.URI().ID())
	}
	requireStrings(t, scanned, want, "Scan")
}

func (e *env) testCount(t *testing.T) {
	count := func(want int64, opts ...xdb.ListOption) {
		t.Helper()
		got, err := e.store.Count(e.ctx, "xdb:///hits", opts...)
		requireNoError(t, err, "Count")
		requireEqual(t, got, want, "Count")
	}

	count(7)
	count(3, xdb.Eq("path", "/a"))
	count(2, xdb.Eq("props.utm.source", "hn"), xdb.Limit(1), xdb.Offset(5))
	count(0, xdb.Eq("path", "/none"))

	_, err := e.store.Count(e.ctx, "xdb:///nope")
	requireErrorIs(t, err, xdb.ErrNotFound, "Count(unknown schema)")
	_, err = e.store.Count(e.ctx, "xdb:///hits", xdb.Eq("nope", 1))
	requireErrorIs(t, err, xdb.ErrInvalidFilter, "Count(unknown field)")
}

func (e *env) testAggregate(t *testing.T) {
	got := e.aggregate(t,
		xdb.GroupBy(xdb.Bucket("at", xdb.BucketDay), xdb.Group("props.utm.source", "source")),
		xdb.Metrics(xdb.CountAll("views"), xdb.Sum("ms", "ms"), xdb.Avg("ms", "avg_ms")),
		xdb.IsNull("at", false),
		xdb.OrderBy{"-views", "day"},
		xdb.Limit(4),
	)
	want := `{"day":"2026-03-01T00:00:00Z","source":"hn","views":1,"ms":10,"avg_ms":10}
{"day":"2026-03-01T00:00:00Z","source":"x","views":1,"ms":30,"avg_ms":30}
{"day":"2026-03-02T00:00:00Z","source":null,"views":1,"ms":null,"avg_ms":null}
{"day":"2026-03-02T00:00:00Z","source":"hn","views":1,"ms":20,"avg_ms":20}
`
	requireEqual(t, got, want, "Aggregate")

	got = e.aggregate(t,
		xdb.Eq("path", "/none"),
		xdb.Metrics(xdb.CountAll("n"), xdb.CountDistinct("path", "paths"), xdb.Sum("ms", "ms"), xdb.Max("at", "last")),
	)
	requireEqual(t, got, `{"n":0,"paths":0,"ms":null,"last":null}`+"\n", "Aggregate of no records")
}

// aggregateCases covers every group and metric of every kind.
func aggregateCases() map[string][]xdb.AggOption {
	all := xdb.Metrics(
		xdb.CountAll("n"),
		xdb.CountDistinct("props.n", "distinct_n"),
		xdb.CountDistinct("path", "paths"),
		xdb.CountDistinct("site", "sites"),
		xdb.Sum("ms", "sum_ms"),
		xdb.Sum("score", "sum_score"),
		xdb.Sum("props.n", "sum_n"),
		xdb.Avg("ms", "avg_ms"),
		xdb.Avg("score", "avg_score"),
		xdb.Avg("props.n", "avg_n"),
		xdb.Min("path", "min_path"),
		xdb.Max("path", "max_path"),
		xdb.Min("ms", "min_ms"),
		xdb.Max("score", "max_score"),
		xdb.Min("at", "first"),
		xdb.Max("at", "last"),
		xdb.Min("props.n", "min_n"),
		xdb.Max("props.n", "max_n"),
		xdb.Max("_version", "version"),
	)

	cases := map[string][]xdb.AggOption{
		"all":         {all},
		"filtered":    {all, xdb.Gte("ms", 10), xdb.FilterJSON(`{"props.utm.source":"hn"}`)},
		"groups_only": {xdb.GroupBy(xdb.Group("path"))},
		"order_desc":  {all, xdb.GroupBy(xdb.Group("path")), xdb.OrderBy{"-path"}},
		"order_json":  {all, xdb.GroupBy(xdb.Group("props.n", "k")), xdb.OrderBy{"-k"}},
		"order_null":  {all, xdb.GroupBy(xdb.Group("path")), xdb.OrderBy{"-sum_ms"}},
		"limit":       {all, xdb.GroupBy(xdb.Group("path")), xdb.OrderBy{"n"}, xdb.Limit(2)},
		"two_groups":  {all, xdb.GroupBy(xdb.Group("site"), xdb.Group("bot"))},
	}
	for _, field := range []string{
		"path", "ms", "score", "bot", "at", "site", "id", "_version",
		"props.n", "props.ok", "props.utm", "props.utm.source", "props.tags", "props.none",
	} {
		cases["group_"+field] = []xdb.AggOption{all, xdb.GroupBy(xdb.Group(field, "k"))}
	}
	for _, b := range []xdb.TimeBucket{
		xdb.BucketMinute, xdb.BucketHour, xdb.BucketDay, xdb.BucketWeek, xdb.BucketMonth,
	} {
		cases["bucket_"+string(b)] = []xdb.AggOption{all, xdb.GroupBy(xdb.Bucket("at", b))}
	}
	return cases
}

func (e *env) testAggregateMatchesEvaluate(t *testing.T) {
	for name, opts := range aggregateCases() {
		t.Run(name, func(t *testing.T) { e.requireEvaluated(t, name, opts...) })
	}
}

func (e *env) testInvalidAggregate(t *testing.T) {
	n := xdb.Metrics(xdb.CountAll("n"))
	cases := map[string][]xdb.AggOption{
		"nothing":        nil,
		"unknown field":  {n, xdb.GroupBy(xdb.Group("nope"))},
		"bucket string":  {n, xdb.GroupBy(xdb.Bucket("path", xdb.BucketDay))},
		"sum string":     {xdb.Metrics(xdb.Sum("path", "x"))},
		"unknown order":  {n, xdb.OrderBy{"nope"}},
		"repeated alias": {n, xdb.GroupBy(xdb.Group("path", "n"))},
	}
	for name, opts := range cases {
		_, err := e.store.Aggregate(e.ctx, "xdb:///hits", opts...)
		requireErrorIs(t, err, xdb.ErrInvalidArgument, "Aggregate(%s)", name)
	}

	_, err := e.store.Aggregate(e.ctx, "xdb:///nope", n)
	requireErrorIs(t, err, xdb.ErrNotFound, "Aggregate(unknown schema)")
	_, err = e.store.Aggregate(e.ctx, "xdb:///hits", n, xdb.Eq("nope", 1))
	requireErrorIs(t, err, xdb.ErrInvalidFilter, "Aggregate(unknown filter field)")
}

func (e *env) testAggregateTx(t *testing.T) {
	e.requireTxDriver(t)

	err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		if _, err := tx.Put(e.ctx, e.record(t, recordURI("hits", "tx-1"), xdb.Attr("path", "/tx"))); err != nil {
			return err
		}

		n, err := tx.Count(e.ctx, "xdb:///hits", xdb.Eq("path", "/tx"))
		requireNoError(t, err, "Tx.Count")
		requireEqual(t, n, int64(1), "Tx.Count")

		rows, err := tx.Aggregate(e.ctx, "xdb:///hits", xdb.Eq("path", "/tx"), xdb.Metrics(xdb.CountAll("n")))
		requireNoError(t, err, "Tx.Aggregate")
		requireEqual(t, rowsJSON(t, rows), "{\"n\":1}\n", "Tx.Aggregate")
		return errRollback
	})
	requireErrorIs(t, err, errRollback, "Tx")
}

func (h *harness) testAggregateKV(t *testing.T) {
	e := h.open(t)
	e.define(t, xdb.Schema("hits", xdb.ModeKV))
	for _, it := range sampleHits() {
		e.putHit(t, it)
	}

	n, err := e.store.Count(e.ctx, "xdb:///hits", xdb.Eq("props.utm.source", "hn"))
	requireNoError(t, err, "Count")
	requireEqual(t, n, int64(2), "Count")

	e.requireEvaluated(t, "kv",
		xdb.GroupBy(xdb.Bucket("at", xdb.BucketDay), xdb.Group("props.utm.source", "source")),
		xdb.Metrics(xdb.CountAll("n"), xdb.Sum("ms", "ms")),
	)
}

// --- Rollups ---

// testRollups covers that a rollup agrees with the records after every kind
// of write.
func (h *harness) testRollups(t *testing.T) {
	t.Run("Writes", h.testRollupWrites)
	t.Run("Batches", h.testRollupBatches)
	t.Run("SingleEdge", h.testRollupSingleEdge)
	t.Run("Tx", h.testRollupTx)
	t.Run("Migrate", h.testRollupMigrate)
	t.Run("OnCompact", h.testRollupOnCompact)
	t.Run("Concurrent", h.testRollupConcurrent)
}

func rollupMetrics() xdb.MetricSpecs {
	return xdb.Metrics(
		xdb.CountAll("n"),
		xdb.Sum("ms", "sum_ms"),
		xdb.Sum("score", "sum_score"),
		xdb.Sum("props.n", "sum_n"),
		xdb.Min("ms", "min_ms"),
		xdb.Max("ms", "max_ms"),
		xdb.Min("path", "min_path"),
		xdb.Max("path", "max_path"),
		xdb.Max("at", "last"),
		xdb.Max("props.n", "max_n"),
	)
}

// hitRollups has a rollup for each kind of group key.
func hitRollups() []xdb.SchemaOption {
	return []xdb.SchemaOption{
		xdb.Rollup("daily", xdb.Bucket("at", xdb.BucketDay), xdb.Group("path"), rollupMetrics()),
		xdb.Rollup("source", xdb.Group("props.utm.source", "source"), rollupMetrics()),
		xdb.Rollup("num", xdb.Group("props.n", "num"), rollupMetrics()),
		xdb.Rollup("site", xdb.Group("site"), xdb.Group("bot"), rollupMetrics()),
		xdb.Rollup("ms", xdb.Group("ms", "ms_key"), xdb.Group("score", "score_key"), rollupMetrics()),
	}
}

// requireRollups checks queries that the rollups of [hitRollups] can answer.
func (e *env) requireRollups(t *testing.T, step string) {
	t.Helper()

	all := rollupMetrics()
	day := xdb.Bucket("at", xdb.BucketDay)
	queries := map[string][]xdb.AggOption{
		"daily":     {all, xdb.GroupBy(day, xdb.Group("path"))},
		"by_day":    {all, xdb.GroupBy(day)},
		"by_path":   {all, xdb.GroupBy(xdb.Group("path"))},
		"total":     {all},
		"one_path":  {all, xdb.GroupBy(day), xdb.Eq("path", "/a")},
		"no_match":  {all, xdb.Eq("path", "/none")},
		"since":     {all, xdb.GroupBy(day), xdb.Gte("at", hitTime(3, 2, 0, 0).Truncate(24*time.Hour))},
		"since_mid": {all, xdb.GroupBy(day), xdb.Gte("at", hitTime(3, 1, 9, 30))},
		"source":    {all, xdb.GroupBy(xdb.Group("props.utm.source", "s"))},
		"num":       {all, xdb.GroupBy(xdb.Group("props.n", "k"))},
		"site":      {all, xdb.GroupBy(xdb.Group("site"), xdb.Group("bot"))},
		"ms":        {all, xdb.GroupBy(xdb.Group("ms", "a"), xdb.Group("score", "b"))},
	}
	for name, opts := range queries {
		e.requireEvaluated(t, step+"/"+name, opts...)
	}
}

func (h *harness) testRollupWrites(t *testing.T) {
	e := h.open(t)
	e.seedHits(t, hitRollups()...)
	e.requireRollups(t, "insert")

	moved := sampleHits()[0]
	moved.path = "/b"
	moved.at = hitTime(3, 2, 1, 0)
	moved.props = `{"utm":{"source":"x"},"n":9}`
	e.putHit(t, moved)
	e.requireRollups(t, "replace")

	e.patch(t, recordURI("hits", "h-2"), xdb.Attr("ms", 1))
	e.requireRollups(t, "patch_metric")

	e.patch(t, recordURI("hits", "h-2"), xdb.Attr("path", nil))
	e.requireRollups(t, "patch_group_to_null")

	err := e.store.DeleteField(e.ctx, fieldURI("hits", "h-3", "at"))
	requireNoError(t, err, "DeleteField")
	e.requireRollups(t, "delete_field")

	err = e.store.Delete(e.ctx, recordURI("hits", "h-5"))
	requireNoError(t, err, "Delete")
	e.requireRollups(t, "delete_max")

	// The last day that a four-digit year can hold has no next bucket.
	e.putHit(t, hit{id: "h-8", path: "/a", at: time.Date(9999, 12, 31, 5, 0, 0, 0, time.UTC)})
	e.patch(t, recordURI("hits", "h-8"), xdb.Attr("ms", 5))
	e.requireRollups(t, "last_day")

	_, err = e.store.Put(e.ctx, e.record(t, recordURI("hits", "h-6"), xdb.Attr("ms", 99)), xdb.IfVersion(42))
	requireErrorIs(t, err, xdb.ErrConflict, "Put with a stale version")
	e.requireRollups(t, "conflict")
}

func (h *harness) testRollupBatches(t *testing.T) {
	e := h.open(t)
	e.seedHits(t, hitRollups()...)

	recs := make([]xdb.Record, 0, 1300)
	for i := range 1200 {
		it := sampleHits()[i%7]
		it.id = fmt.Sprintf("b-%d", i)
		recs = append(recs, e.record(t, recordURI("hits", it.id), it.attrs()...))
	}
	for i := range 100 {
		it := sampleHits()[(i+1)%7]
		it.id = fmt.Sprintf("b-%d", i)
		recs = append(recs, e.record(t, recordURI("hits", it.id), it.attrs()...))
	}
	_, err := e.store.PutMany(e.ctx, recs)
	requireNoError(t, err, "PutMany")
	e.requireRollups(t, "put_many")

	uris := make([]string, 0, 700)
	for i := range 700 {
		uris = append(uris, recordURI("hits", fmt.Sprintf("b-%d", i)))
	}
	err = e.store.DeleteMany(e.ctx, uris)
	requireNoError(t, err, "DeleteMany")
	e.requireRollups(t, "delete_many")
}

func (h *harness) testRollupSingleEdge(t *testing.T) {
	e := h.open(t)
	e.seedHits(t, hitRollups()...)

	e.patch(t, recordURI("hits", "h-3"), xdb.Attr("site", "s-1"))
	e.requireRollups(t, "patch")

	// The store sets a single edge with Put or Patch, but a driver also
	// accepts it as a link.
	uri := func(schema, id string) xdb.URI {
		u, err := xdb.ParseURI(recordURI(schema, id))
		requireNoError(t, err, "ParseURI")
		return u
	}
	err := e.drv.Link(e.ctx, uri("hits", "h-1"), "site", uri("sites", "s-2"), nil)
	requireNoError(t, err, "Driver.Link")
	e.requireRollups(t, "link")

	err = e.drv.Unlink(e.ctx, uri("hits", "h-2"), "site", uri("sites", "s-1"))
	requireNoError(t, err, "Driver.Unlink")
	e.requireRollups(t, "unlink")
}

func (h *harness) testRollupTx(t *testing.T) {
	e := h.open(t)
	e.requireTxDriver(t)
	e.seedHits(t, hitRollups()...)

	write := func(tx *xdb.Tx) error {
		if _, err := tx.Put(e.ctx, e.record(t, recordURI("hits", "tx-1"), xdb.Attr("path", "/a"), xdb.Attr("ms", 7))); err != nil {
			return err
		}
		return tx.Delete(e.ctx, recordURI("hits", "h-1"))
	}

	err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		return errors.Join(write(tx), errRollback)
	})
	requireErrorIs(t, err, errRollback, "Tx")
	e.requireRollups(t, "rollback")

	err = e.store.Tx(e.ctx, "", write)
	requireNoError(t, err, "Tx")
	e.requireRollups(t, "commit")
}

func (h *harness) testRollupMigrate(t *testing.T) {
	e := h.open(t)
	e.seedHits(t)

	// Adding a rollup fills it from the stored records.
	p := e.plan(t, sitesSchema(), hitsSchema(hitRollups()...))
	_, ok := findChange(p, xdb.ChangeAddRollup, "daily")
	requireTrue(t, ok, "plan has no add_rollup daily: %q", changeKinds(p))
	requireTrue(t, !p.HasDestructive(), "adding a rollup is destructive")
	err := e.store.Apply(e.ctx, p)
	requireNoError(t, err, "Apply")
	e.requireRollups(t, "add")

	got := e.getSchema(t, "xdb:///hits")
	requireEqual(t, schemaShape(t, got), schemaShape(t, hitsSchema(hitRollups()...)), "stored schema")
	requireTrue(t, e.plan(t, sitesSchema(), hitsSchema(hitRollups()...)).IsEmpty(), "second plan is not empty")

	// A changed rollup is built again.
	hourly := xdb.Rollup("daily", xdb.Bucket("at", xdb.BucketHour), xdb.Group("path"), rollupMetrics())
	e.define(t, hitsSchema(hourly))
	e.requireRollups(t, "change")
	e.requireEvaluated(t, "hourly", rollupMetrics(), xdb.GroupBy(xdb.Bucket("at", xdb.BucketHour)))

	// Dropping the rollup, and then the schema, leaves nothing behind.
	e.define(t, hitsSchema())
	e.requireRollups(t, "drop")
	e.define(t, hitsSchema(hourly))
	err = e.store.DeleteSchema(e.ctx, "xdb:///hits")
	requireNoError(t, err, "DeleteSchema")
	e.define(t, hitsSchema(hourly))
	e.putHit(t, hit{id: "h-1", path: "/a", at: hitTime(3, 1, 9, 5)})
	e.requireRollups(t, "recreate")
}

func (h *harness) testRollupOnCompact(t *testing.T) {
	e := h.open(t)
	e.seedHits(t, xdb.Rollup("daily", xdb.RollupOnCompact, xdb.Bucket("at", xdb.BucketDay), xdb.Group("path"), rollupMetrics()))
	e.requireRollups(t, "on_compact")
}

func (h *harness) testRollupConcurrent(t *testing.T) {
	e := h.open(t)
	e.seedHits(t, hitRollups()...)

	const writers, writes = 4, 10
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range writes {
				rec, err := xdb.NewRecord(
					recordURI("hits", fmt.Sprintf("c-%d", (w*writes+i)%15)),
					xdb.Attr("path", fmt.Sprintf("/%d", i%2)),
					xdb.Attr("ms", w*100+i),
				)
				if err == nil {
					_, err = e.store.Put(e.ctx, rec)
				}
				errs[w] = errors.Join(errs[w], err)
			}
		})
	}
	wg.Wait()
	requireNoError(t, errors.Join(errs...), "concurrent Put")
	e.requireRollups(t, "concurrent")
}
