package main

import (
	"context"
	"flag"
	"slices"
	"strings"

	"github.com/xdb-dev/xdb"
)

var timeBuckets = []xdb.TimeBucket{
	xdb.BucketMinute,
	xdb.BucketHour,
	xdb.BucketDay,
	xdb.BucketWeek,
	xdb.BucketMonth,
}

// aggMetrics maps the function name of a --metric item to its constructor.
var aggMetrics = map[xdb.MetricOp]func(field, alias string) xdb.MetricSpec{
	xdb.MetricCountDistinct: xdb.CountDistinct,
	xdb.MetricSum:           xdb.Sum,
	xdb.MetricAvg:           xdb.Avg,
	xdb.MetricMin:           xdb.Min,
	xdb.MetricMax:           xdb.Max,
}

var cmdCount = command{
	name:    "count",
	args:    "[--uri <uri>] <schema>",
	summary: "Count the records of a schema that match a filter",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "schema URI, e.g. posts or billing/invoices")
		filter := addFilterFlag(fs)

		return func(ctx context.Context, a *app, args []string) error {
			uri, err := resolveURI(*uriFlag, args, true, "xdb count <schema> [flags]")
			if err != nil {
				return err
			}
			store, err := a.open()
			if err != nil {
				return err
			}

			var opts []xdb.ListOption
			if *filter != "" {
				opts = append(opts, xdb.FilterJSON(*filter))
			}
			n, err := store.Count(ctx, uri, opts...)
			if err != nil {
				return err
			}

			total := xdb.IntVal(n)
			return a.emit(object{{"count", n}}, func() *table {
				return &table{rows: [][]string{{cell(total)}}}
			})
		}
	},
}

var cmdAgg = command{
	name:    "agg",
	args:    "[--uri <uri>] <schema>",
	summary: "Group the records of a schema and compute metrics",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "schema URI, e.g. views or billing/invoices")
		filter := addFilterFlag(fs)
		group := fs.String("group", "", "comma-separated keys: field, alias:field, or minute|hour|day|week|month:field, e.g. day:at,source:props.utm_source")
		metric := fs.String("metric", "count", "comma-separated metrics: [alias:]count or [alias:]op(field) with op count_distinct, sum, avg, min, or max")
		order := fs.String("order", "", "comma-separated group and metric aliases; prefix - for descending, e.g. -views,day")
		limit := fs.Int("limit", 0, "maximum rows (0 = all)")

		return func(ctx context.Context, a *app, args []string) error {
			uri, err := resolveURI(*uriFlag, args, true, "xdb agg <schema> [flags]")
			if err != nil {
				return err
			}

			groups, err := parseGroups(*group)
			if err != nil {
				return err
			}
			metrics, err := parseMetrics(*metric)
			if err != nil {
				return err
			}
			opts := []xdb.AggOption{
				xdb.GroupBy(groups...),
				xdb.Metrics(metrics...),
				xdb.OrderBy(splitList(*order)),
				xdb.Limit(*limit),
			}
			if *filter != "" {
				opts = append(opts, xdb.FilterJSON(*filter))
			}

			store, err := a.open()
			if err != nil {
				return err
			}
			rows, err := store.Aggregate(ctx, uri, opts...)
			if err != nil {
				return err
			}
			return a.emitRows(rows, groups, metrics)
		}
	},
}

func addFilterFlag(fs *flag.FlagSet) *string {
	return fs.String("filter", "", `JSON query filter, e.g. '{"path":"/","props.utm_source":"hn"}'`)
}

// parseGroups parses --group: field, alias:field, or interval:field.
func parseGroups(s string) ([]xdb.GroupSpec, error) {
	var out []xdb.GroupSpec
	for _, item := range splitList(s) {
		alias, field, hasAlias := strings.Cut(item, ":")
		isBad := hasAlias && (alias == "" || field == "")

		switch {
		case isBad:
			return nil, usageErr("bad --group item %q: want field, alias:field, or day:field", item)
		case !hasAlias:
			out = append(out, xdb.Group(item))
		case slices.Contains(timeBuckets, xdb.TimeBucket(alias)):
			out = append(out, xdb.Bucket(field, xdb.TimeBucket(alias)))
		default:
			out = append(out, xdb.Group(field, alias))
		}
	}
	return out, nil
}

// parseMetrics parses --metric: count or op(field), after an optional alias.
// The default alias is count or op_field.
func parseMetrics(s string) ([]xdb.MetricSpec, error) {
	items := splitList(s)
	out := make([]xdb.MetricSpec, 0, len(items))
	for _, item := range items {
		alias, call, hasAlias := strings.Cut(item, ":")
		if !hasAlias {
			alias, call = "", item
		}

		if call == string(xdb.MetricCount) {
			if alias == "" {
				alias = call
			}
			out = append(out, xdb.CountAll(alias))
			continue
		}

		op, rest, isCall := strings.Cut(call, "(")
		field, isClosed := strings.CutSuffix(rest, ")")
		construct, isMetric := aggMetrics[xdb.MetricOp(op)]
		isValid := isCall && isClosed && isMetric && field != ""
		if !isValid {
			return nil, usageErr("bad --metric item %q: want count or op(field) with op count_distinct, sum, avg, min, or max", item)
		}
		if alias == "" {
			alias = op + "_" + field
		}
		out = append(out, construct(field, alias))
	}
	return out, nil
}

func (a *app) emitRows(rows []xdb.Row, groups []xdb.GroupSpec, metrics []xdb.MetricSpec) error {
	render := &table{}
	for _, g := range groups {
		render.header = append(render.header, g.Alias())
	}
	for _, m := range metrics {
		render.header = append(render.header, m.Alias())
	}

	items := make([]any, 0, len(rows))
	for _, r := range rows {
		obj, err := attrsObject(r.Attrs())
		if err != nil {
			return err
		}
		items = append(items, obj)

		var cells []string
		for _, v := range r.Attrs() {
			cells = append(cells, cell(v))
		}
		render.add(cells...)
	}
	return a.emitList(items, nil, func() *table { return render })
}
