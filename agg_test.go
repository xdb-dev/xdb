package xdb

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"
)

func viewsSchema(opts ...SchemaOption) SchemaDef {
	base := []SchemaOption{
		Field("path", String),
		Field("ms", Int),
		Field("score", Float),
		Field("ok", Bool),
		Field("at", Time),
		Field("props", JSON),
	}
	return Schema("views", append(base, opts...)...)
}

func seedViews(t *testing.T) (*Store, *fakeDriver) {
	t.Helper()

	drv := newFakeDriver(viewsSchema(), Schema("prefs", ModeKV))
	store, err := Open(drv)
	if err != nil {
		t.Fatal(err)
	}

	rows := []struct {
		id    string
		attrs []AttrPair
	}{
		{"v-1", []AttrPair{
			Attr("path", "/a"), Attr("ms", 10), Attr("score", 1.5),
			Attr("at", time.Date(2026, 12, 21, 1, 2, 3, 0, time.UTC)),
			Attr("props", json.RawMessage(`{"src":"x","n":1,"u":{"k":2.5}}`)),
		}},
		{"v-2", []AttrPair{
			Attr("path", "/a"), Attr("ms", 20),
			Attr("at", time.Date(2026, 12, 21, 23, 0, 0, 0, time.UTC)),
			Attr("props", json.RawMessage(`{"src":"y","n":"one"}`)),
		}},
		{"v-3", []AttrPair{
			Attr("path", "/b"), Attr("ms", 5), Attr("score", 2.5),
			Attr("at", time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)),
			Attr("props", json.RawMessage(`{"src":"x","n":2}`)),
		}},
		{"v-4", []AttrPair{Attr("ok", true)}},
	}
	for _, row := range rows {
		rec, err := NewRecord("xdb:///views/"+row.id, row.attrs...)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put(t.Context(), rec); err != nil {
			t.Fatal(err)
		}
	}
	return store, drv
}

func rowsJSON(t *testing.T, rows []Row) string {
	t.Helper()

	data, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestStoreCount(t *testing.T) {
	store, _ := seedViews(t)

	tests := []struct {
		name string
		opts []ListOption
		want int64
	}{
		{"all", nil, 4},
		{"filter", []ListOption{Eq("path", "/a")}, 2},
		{"json path", []ListOption{FilterJSON(`{"props.src":"x"}`)}, 2},
		{"ignores limit and offset", []ListOption{Limit(1), Offset(2)}, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := store.Count(t.Context(), "views", tt.opts...)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("Count = %d, want %d", got, tt.want)
			}
		})
	}

	type view struct {
		Path string `xdb:"path"`
	}
	n, err := Collection[view](store, "views").Count(t.Context(), Eq("path", "/b"))
	if err != nil || n != 1 {
		t.Errorf("Collection.Count = %d, %v, want 1", n, err)
	}

	if _, err := store.Count(t.Context(), "views/v-1"); !errors.Is(err, ErrInvalidURI) {
		t.Errorf("Count(record URI) error = %v, want ErrInvalidURI", err)
	}
	if _, err := store.Count(t.Context(), "views", FilterJSON(`{`)); !errors.Is(err, ErrInvalidFilter) {
		t.Errorf("Count(bad filter) error = %v, want ErrInvalidFilter", err)
	}
}

func TestStoreAggregate(t *testing.T) {
	store, _ := seedViews(t)

	tests := []struct {
		name string
		opts []AggOption
		want string
	}{
		{
			name: "metrics without groups",
			opts: []AggOption{Metrics(
				CountAll("n"),
				CountDistinct("path", "paths"),
				Sum("ms", "ms"),
				Avg("ms", "avg"),
				Min("path", "lo"),
				Max("at", "hi"),
				Sum("score", "score"),
			)},
			want: `[{"n":4,"paths":2,"ms":35,"avg":11.666666666666666,"lo":"/a","hi":"2026-12-22T00:00:00Z","score":4}]`,
		},
		{
			name: "empty input keeps one row",
			opts: []AggOption{Eq("path", "none"), Metrics(CountAll("n"), Sum("ms", "ms"))},
			want: `[{"n":0,"ms":null}]`,
		},
		{
			name: "groups sort by key with null first",
			opts: []AggOption{GroupBy(Group("path")), Metrics(CountAll("n"))},
			want: `[{"path":null,"n":1},{"path":"/a","n":2},{"path":"/b","n":1}]`,
		},
		{
			name: "order and limit",
			opts: []AggOption{GroupBy(Group("path", "p")), Metrics(CountAll("n")), OrderBy{"-n", "-p"}, Limit(2)},
			want: `[{"p":"/a","n":2},{"p":"/b","n":1}]`,
		},
		{
			name: "bucket and json path",
			opts: []AggOption{
				IsNull("at", false),
				GroupBy(Bucket("at", BucketDay), Group("props.src", "src")),
				Metrics(CountAll("n")),
			},
			want: `[{"day":"2026-12-21T00:00:00Z","src":"x","n":1},` +
				`{"day":"2026-12-21T00:00:00Z","src":"y","n":1},` +
				`{"day":"2026-12-22T00:00:00Z","src":"x","n":1}]`,
		},
		{
			name: "json path metrics read numbers only",
			opts: []AggOption{Metrics(
				Sum("props.n", "sum"),
				Max("props.n", "max"),
				Avg("props.u.k", "avg"),
				CountDistinct("props.n", "distinct"),
			)},
			want: `[{"sum":3,"max":2,"avg":2.5,"distinct":3}]`,
		},
		{
			name: "groups without metrics",
			opts: []AggOption{GroupBy(Group("ok"))},
			want: `[{"ok":null},{"ok":true}]`,
		},
		{
			name: "filter options combine",
			opts: []AggOption{Eq("path", "/a"), FilterJSON(`{"ms":{"gt":10}}`), Metrics(CountAll("n"))},
			want: `[{"n":1}]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := store.Aggregate(t.Context(), "views", tt.opts...)
			if err != nil {
				t.Fatal(err)
			}
			if got := rowsJSON(t, rows); got != tt.want {
				t.Errorf("Aggregate\n got %s\nwant %s", got, tt.want)
			}
		})
	}
}

func TestStoreAggregateInvalid(t *testing.T) {
	store, _ := seedViews(t)

	tests := []struct {
		name string
		uri  string
		opts []AggOption
		want error
	}{
		{"no groups or metrics", "views", nil, ErrInvalidArgument},
		{"unknown group", "views", []AggOption{GroupBy(Group("nope"))}, ErrInvalidArgument},
		{"path into a non-json field", "views", []AggOption{GroupBy(Group("path.x"))}, ErrInvalidArgument},
		{"bad path", "views", []AggOption{GroupBy(Group("props.a'b", "x"))}, ErrInvalidArgument},
		{"empty path segment", "views", []AggOption{GroupBy(Group("props..b", "x"))}, ErrInvalidArgument},
		{"bucket on int", "views", []AggOption{GroupBy(Bucket("ms", BucketDay))}, ErrInvalidArgument},
		{"bad interval", "views", []AggOption{GroupBy(Bucket("at", "year"))}, ErrInvalidArgument},
		{"sum of string", "views", []AggOption{Metrics(Sum("path", "x"))}, ErrInvalidArgument},
		{"avg of time", "views", []AggOption{Metrics(Avg("at", "x"))}, ErrInvalidArgument},
		{"max of bool", "views", []AggOption{Metrics(Max("ok", "x"))}, ErrInvalidArgument},
		{"min of a whole document", "views", []AggOption{Metrics(Min("props", "x"))}, ErrInvalidArgument},
		{"zero metric", "views", []AggOption{Metrics(MetricSpec{})}, ErrInvalidArgument},
		{"empty alias", "views", []AggOption{Metrics(CountAll(""))}, ErrInvalidArgument},
		{"bad alias", "views", []AggOption{Metrics(CountAll(`a"b`))}, ErrInvalidArgument},
		{"duplicate alias", "views", []AggOption{GroupBy(Group("path")), Metrics(CountAll("path"))}, ErrInvalidArgument},
		{"order by unknown alias", "views", []AggOption{Metrics(CountAll("n")), OrderBy{"path"}}, ErrInvalidArgument},
		{"bad filter", "views", []AggOption{FilterJSON(`[]`), Metrics(CountAll("n"))}, ErrInvalidFilter},
		{"missing schema", "none", []AggOption{Metrics(CountAll("n"))}, ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := store.Aggregate(t.Context(), tt.uri, tt.opts...)
			if !errors.Is(err, tt.want) {
				t.Errorf("Aggregate error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestStoreAggregateKV(t *testing.T) {
	store, drv := seedViews(t)
	for id, attrs := range map[string][]AttrPair{
		"a": {Attr("ui.theme", "dark"), Attr("n", 1), Attr("doc", json.RawMessage(`{"k":"v"}`))},
		"b": {Attr("ui.theme", "dark"), Attr("n", 2.5)},
	} {
		rec, err := NewRecord("xdb:///prefs/"+id, attrs...)
		if err != nil {
			t.Fatal(err)
		}
		drv.records[rec.URI()] = rec
	}

	rows, err := store.Aggregate(t.Context(), "prefs",
		GroupBy(Group("ui.theme", "theme"), Group("doc.k", "k")),
		Metrics(Sum("n", "n")),
	)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"theme":"dark","k":null,"n":2.5},{"theme":"dark","k":"v","n":1}]`
	if got := rowsJSON(t, rows); got != want {
		t.Errorf("Aggregate = %s, want %s", got, want)
	}
}

func TestAggregateReadsEveryPage(t *testing.T) {
	store, drv := seedViews(t)
	for i := range scanChunk {
		rec, err := NewRecord("views/x-"+strconv.Itoa(i), Attr("path", "/x"))
		if err != nil {
			t.Fatal(err)
		}
		drv.records[rec.URI()] = rec
	}

	rows, err := store.Aggregate(t.Context(), "views", Metrics(CountAll("n")))
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"n":` + strconv.Itoa(scanChunk+4) + `}]`
	if got := rowsJSON(t, rows); got != want {
		t.Errorf("Aggregate = %s, want %s", got, want)
	}
}

func TestAggregateSumOverflow(t *testing.T) {
	recs := make([]Record, 2)
	for i := range recs {
		rec, err := NewRecord("views/v-"+string(rune('a'+i)), Attr("ms", int64(1<<62)))
		if err != nil {
			t.Fatal(err)
		}
		recs[i] = rec
	}
	opts := AggOptions{Metrics: []MetricSpec{Sum("ms", "ms")}}
	if _, err := opts.Evaluate(slices.Values(recs)); err == nil {
		t.Error("Evaluate(overflowing sum) returned no error")
	}
}

// aggDriver is a fake with [AggregateDriver].
type aggDriver struct {
	*fakeDriver
	count ListOptions
	agg   AggOptions
}

func (d *aggDriver) CountRecords(_ context.Context, _ URI, opts ListOptions) (int64, error) {
	d.count = opts
	return 42, nil
}

func (d *aggDriver) AggregateRecords(_ context.Context, _ URI, opts AggOptions) ([]Row, error) {
	d.agg = opts
	return nil, nil
}

func TestAggregateDriverReceivesResolvedOptions(t *testing.T) {
	drv := &aggDriver{fakeDriver: newFakeDriver(viewsSchema())}
	store, err := Open(drv)
	if err != nil {
		t.Fatal(err)
	}

	n, err := store.Count(t.Context(), "views", FilterJSON(`{"path":"/a"}`))
	if err != nil || n != 42 {
		t.Fatalf("Count = %d, %v, want 42", n, err)
	}
	if drv.count.Filter == nil || drv.count.Filter.Field() != "path" {
		t.Errorf("CountRecords filter = %v, want path", drv.count.Filter)
	}

	_, err = store.Aggregate(t.Context(), "views",
		FilterJSON(`{"path":"/a"}`),
		GroupBy(Bucket("at", BucketHour), Group("path")),
		Metrics(CountAll("n")),
		OrderBy{"-n"},
		Limit(3),
	)
	if err != nil {
		t.Fatal(err)
	}
	if drv.agg.Filter == nil || drv.agg.Limit != 3 {
		t.Errorf("AggregateRecords options = %+v", drv.agg)
	}
	if got, want := drv.agg.Order(), []string{"-n", "hour", "path"}; !slices.Equal(got, want) {
		t.Errorf("Order() = %q, want %q", got, want)
	}
	if drv.called("ListRecords") {
		t.Error("Store used the fallback with an AggregateDriver")
	}
}

func TestTimeBucket(t *testing.T) {
	at := time.Date(2026, 12, 23, 15, 4, 5, 6, time.FixedZone("IST", 19800))

	tests := []struct {
		bucket TimeBucket
		start  string
		next   string
	}{
		{BucketMinute, "2026-12-23T09:34:00Z", "2026-12-23T09:35:00Z"},
		{BucketHour, "2026-12-23T09:00:00Z", "2026-12-23T10:00:00Z"},
		{BucketDay, "2026-12-23T00:00:00Z", "2026-12-24T00:00:00Z"},
		{BucketWeek, "2026-12-21T00:00:00Z", "2026-12-28T00:00:00Z"},
		{BucketMonth, "2026-12-01T00:00:00Z", "2027-01-01T00:00:00Z"},
	}
	for _, tt := range tests {
		t.Run(string(tt.bucket), func(t *testing.T) {
			start := tt.bucket.Truncate(at)
			if got := start.Format(time.RFC3339Nano); got != tt.start {
				t.Errorf("Truncate = %s, want %s", got, tt.start)
			}
			if got := tt.bucket.Next(start).Format(time.RFC3339Nano); got != tt.next {
				t.Errorf("Next = %s, want %s", got, tt.next)
			}
		})
	}

	sunday := time.Date(2026, 12, 27, 23, 0, 0, 0, time.UTC)
	if got := BucketWeek.Truncate(sunday).Day(); got != 21 {
		t.Errorf("week of a Sunday starts on day %d, want 21", got)
	}
}

func TestRow(t *testing.T) {
	b, err := NewAttrValue("b", IntVal(1))
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewAttrValue("a", Value{})
	if err != nil {
		t.Fatal(err)
	}

	row, err := NewRow(b, a)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := row.Get("b"); !ok || !v.Equal(IntVal(1)) {
		t.Errorf("Get(b) = %v, %v", v, ok)
	}
	if v, ok := row.Get("a"); !ok || !v.IsNull() {
		t.Errorf("Get(a) = %v, %v, want a present null", v, ok)
	}
	if _, ok := row.Get("c"); ok {
		t.Error("Get(c) is present")
	}

	names := make([]string, 0, 2)
	for name := range row.Attrs() {
		names = append(names, name)
	}
	if want := []string{"b", "a"}; !slices.Equal(names, want) {
		t.Errorf("Attrs order = %q, want %q", names, want)
	}

	if _, err := NewRow(b, b); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("NewRow(duplicate) error = %v", err)
	}
}

func TestValueJSONPath(t *testing.T) {
	doc := JSONVal(json.RawMessage(
		`{"s":"x","i":3,"whole":2.0,"f":2.5,"t":true,"n":null,"o":{"k": [1, 2]},"0":"zero","a":[7]}`,
	))

	tests := []struct {
		name string
		v    Value
		path []string
		want Value
		ok   bool
	}{
		{"string", doc, []string{"s"}, StringVal("x"), true},
		{"int", doc, []string{"i"}, IntVal(3), true},
		{"whole number is an int", doc, []string{"whole"}, IntVal(2), true},
		{"float", doc, []string{"f"}, FloatVal(2.5), true},
		{"bool", doc, []string{"t"}, BoolVal(true), true},
		{"null", doc, []string{"n"}, Value{}, false},
		{"missing", doc, []string{"zz"}, Value{}, false},
		{"nested document is compact", doc, []string{"o", "k"}, JSONVal(json.RawMessage(`[1,2]`)), true},
		{"digit key", doc, []string{"0"}, StringVal("zero"), true},
		{"no array index", doc, []string{"a", "0"}, Value{}, false},
		{"through a scalar", doc, []string{"s", "x"}, Value{}, false},
		{"root scalar", JSONVal(json.RawMessage(`"q"`)), nil, StringVal("q"), true},
		{"not json", StringVal(`{"s":1}`), []string{"s"}, Value{}, false},
		{"invalid json", JSONVal(json.RawMessage(`{`)), []string{"s"}, Value{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := tt.v.JSONPath(tt.path...)
			if ok != tt.ok || !got.Equal(tt.want) {
				t.Errorf("JSONPath(%q) = %v (%s), %v, want %v, %v", tt.path, got, got.Kind(), ok, tt.want, tt.ok)
			}
		})
	}
}

func TestFilterJSONPath(t *testing.T) {
	rec, err := NewRecord("events/e-1",
		Attr("props", json.RawMessage(`{"src":"news","n":12,"ok":true,"nil":null,"u":{"in":5.5,"a-b":1}}`)),
		Attr("dot.key", "exact"),
		Attr("plain", "text"),
	)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		filter string
		want   bool
	}{
		{`{"props.src":"news"}`, true},
		{`{"props.src":{"ne":"other"}}`, true},
		{`{"props.src":{"starts_with":"ne"}}`, true},
		{`{"props.src":{"in":["a","news"]}}`, true},
		{`{"props.n":{"gte":12,"lt":12.5}}`, true},
		{`{"props.n":"12"}`, false},
		{`{"props.n":{"ne":"12"}}`, true},
		{`{"props.ok":true}`, true},
		{`{"props.ok":1}`, false},
		{`{"props.u.in":{"gt":5}}`, true},
		{`{"props.u.a-b":1}`, true},
		{`{"props.missing":{"is_null":true}}`, true},
		{`{"props.nil":{"is_null":true}}`, true},
		{`{"$not":{"props.missing":"x"}}`, false},
		{`{"dot.key":"exact"}`, true},
		{`{"plain.x":{"is_null":true}}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.filter, func(t *testing.T) {
			f, err := ParseFilter([]byte(tt.filter))
			if err != nil {
				t.Fatal(err)
			}
			if got := f.Match(rec); got != tt.want {
				t.Errorf("Match = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestListRejectsInvalidPath(t *testing.T) {
	store, _ := seedViews(t)

	filters := []Filter{
		Eq("props.a'b", 1),
		Eq("props.", 1),
		Eq("props..b", 1),
		Eq(`props.a"b`, 1),
		Eq("props.a b", 1),
		Not(Or(Eq("path", "x"), Eq("props.$[0]", 1))),
	}
	for _, f := range filters {
		if _, err := store.List(t.Context(), "views", f); !errors.Is(err, ErrInvalidFilter) {
			t.Errorf("List(%v) error = %v, want ErrInvalidFilter", f, err)
		}
	}
}
