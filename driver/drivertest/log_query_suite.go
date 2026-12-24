package drivertest

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// seedStart is 2 hours before a day and a month end.
var seedStart = time.Date(2026, 11, 30, 22, 0, 0, 0, time.UTC)

// seedStep is the time between two events of [env.seedEvents].
const seedStep = 5 * time.Hour

// seedEvents appends 12 events, with ties and nulls in every field. On a
// backend with a settable clock they span 3 days and 2 months, and it returns
// the clock. Otherwise it returns nil.
func (e *env) seedEvents(t *testing.T) *testClock {
	t.Helper()

	var clock *testClock
	if e.opts.SetClock != nil {
		clock = e.useClock(t, seedStart)
	}
	for i := range 12 {
		if clock != nil {
			clock.set(seedStart.Add(time.Duration(i) * seedStep))
		}
		e.appendEvent(t, i)
	}
	return clock
}

func (e *env) appendEvent(t *testing.T, i int) xdb.Record {
	t.Helper()
	rec, err := e.store.Append(e.ctx, eventsURI, e.sampleEvent(t, i))
	requireNoError(t, err, "Append(%d)", i)
	return rec
}

func (e *env) sampleEvent(t *testing.T, i int) xdb.Record {
	t.Helper()
	attrs := []xdb.AttrPair{
		xdb.Attr("event_id", fmt.Sprintf("seed-%d", i)),
		xdb.Attr("name", []string{"view", "click", "signup"}[i%3]),
	}
	if i%4 != 1 {
		attrs = append(attrs, xdb.Attr("count", i%5))
	}
	if i%5 != 2 {
		source := []string{"hn", "x"}[i%2]
		props := fmt.Sprintf(`{"utm":{"source":%q},"n":%d}`, source, i%4)
		attrs = append(attrs, xdb.Attr("props", json.RawMessage(props)))
	}
	return e.entry(t, attrs...)
}

// --- Pages ---

func (h *harness) testLogPages(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.define(t, def)
	e.seedEvents(t)

	e.checkPages(t, eventsURI, "5", []xdb.OrderBy{
		nil,
		{"seq"},
		{"-seq"},
		{"_ts"},
		{"-_ts"},
		{"-id"},
		{"name"},
		{"-name", "-seq"},
		{"count"},
		{"-count"},
		{"count", "-_ts"},
		{"-level", "count", "name"},
		{"props"},
	})

	t.Run("OffsetThenAfter", func(t *testing.T) {
		first := e.list(t, eventsURI, xdb.Limit(4), xdb.Offset(5))
		requireStrings(t, recordIDs(first), []string{"6", "7", "8", "9"}, "offset page")
		second := e.list(t, eventsURI, xdb.Limit(4), xdb.After(first.NextCursor()))
		requireStrings(t, recordIDs(second), []string{"10", "11", "12"}, "page after an offset page")
		requireEqual(t, second.NextCursor(), "", "NextCursor of the last page")
	})

	t.Run("Rejects", func(t *testing.T) {
		cursor := e.list(t, eventsURI, xdb.Limit(1)).NextCursor()
		for name, opts := range map[string][]xdb.ListOption{
			"malformed":   {xdb.After("not a cursor")},
			"other order": {xdb.OrderBy{"-seq"}, xdb.After(cursor)},
		} {
			_, err := e.store.List(e.ctx, eventsURI, opts...)
			requireErrorIs(t, err, xdb.ErrInvalidArgument, "List %s", name)
		}
	})

	t.Run("StableUnderWrites", func(t *testing.T) {
		first := e.list(t, eventsURI, xdb.Limit(4))
		e.prune(t, 6, xdb.BeforeSeq(7))
		e.appendEvent(t, 12)
		rest := e.list(t, eventsURI, xdb.After(first.NextCursor()))
		requireStrings(t, recordIDs(rest), []string{"7", "8", "9", "10", "11", "12", "13"}, "page after a prune")
	})
}

func (h *harness) testLogScan(t *testing.T, def xdb.SchemaDef) {
	const n = 600

	e := h.open(t)
	var clock *testClock
	if e.opts.SetClock != nil {
		clock = e.useClock(t, seedStart)
	}
	e.define(t, def)

	ids := make([]string, n)
	recs := make([]xdb.Record, n)
	for i := range n {
		ids[i] = strconv.Itoa(i + 1)
		recs[i] = e.sampleEvent(t, i)
	}
	for i, batch := range slices.Collect(slices.Chunk(recs, 200)) {
		if clock != nil {
			clock.set(seedStart.AddDate(0, 0, i))
		}
		_, err := e.store.AppendMany(e.ctx, eventsURI, batch)
		requireNoError(t, err, "AppendMany")
	}

	reversed := slices.Clone(ids)
	slices.Reverse(reversed)
	var views []string
	for i := 0; i < n; i += 3 {
		views = append(views, ids[i])
	}
	after := e.list(t, eventsURI, xdb.Limit(100)).NextCursor()

	cases := []struct {
		name string
		opts []xdb.ListOption
		want []string
	}{
		{"all", nil, ids},
		{"limit", []xdb.ListOption{xdb.Limit(300)}, ids[:300]},
		{"offset", []xdb.ListOption{xdb.Offset(10), xdb.Limit(300)}, ids[10:310]},
		{"after", []xdb.ListOption{xdb.After(after)}, ids[100:]},
		{"reversed", []xdb.ListOption{xdb.OrderBy{"-_ts"}}, reversed},
		{"filter", []xdb.ListOption{xdb.Eq("name", "view")}, views},
		{"seq", []xdb.ListOption{xdb.Gt("seq", 40), xdb.Lte("seq", 580)}, ids[40:580]},
		{"none", []xdb.ListOption{xdb.Lt("_ts", seedStart.AddDate(-1, 0, 0))}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := scanIDs(e.store.Scan(e.ctx, eventsURI, tc.opts...))
			requireNoError(t, err, "Scan")
			requireStrings(t, got, tc.want, "Scan IDs")
		})
	}

	t.Run("append_while_scanning", func(t *testing.T) {
		count := 0
		for rec, err := range e.store.Scan(e.ctx, eventsURI) {
			requireNoError(t, err, "Scan")
			if count == 0 {
				e.appendEvent(t, n)
			}
			count++
			requireEqual(t, rec.Seq(), int64(count), "seq")
		}
		requireEqual(t, count, n+1, "records seen while appending")
	})
}

// --- Watch ---

func (h *harness) testLogWatchFilter(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.requireWatchDriver(t)
	e.define(t, def)
	clock := e.seedEvents(t)

	replayed := func(t *testing.T, want []string, opts ...xdb.WatchOption) *watcher {
		t.Helper()
		w := e.watch(t, eventsURI, append(opts, xdb.Since("0"))...)
		for _, id := range want {
			ev := w.next(t)
			requireEqual(t, ev.URI().ID(), id, "filtered event")
			requireEqual(t, ev.Cursor(), id, "cursor of a filtered event")
		}
		return w
	}

	t.Run("Field", func(t *testing.T) {
		replayed(t, []string{"2", "5", "8", "11"}, xdb.Eq("name", "click"))
	})
	t.Run("JSONPath", func(t *testing.T) {
		replayed(t, []string{"1", "5", "7"}, xdb.Eq("props.utm.source", "hn"), xdb.FilterJSON(`{"seq":{"lt":9}}`))
	})
	t.Run("ID", func(t *testing.T) {
		replayed(t, []string{"10"}, xdb.Eq("id", "10"))
	})
	t.Run("Time", func(t *testing.T) {
		if clock == nil {
			t.Skip("SuiteOptions.SetClock is not set")
		}
		replayed(t, []string{"11", "12"}, xdb.Gte("_ts", seedStart.Add(10*seedStep)))
	})

	t.Run("Live", func(t *testing.T) {
		w := replayed(t, []string{"3", "6", "9", "12"}, xdb.Eq("name", "signup"))
		skipped := make([]string, 300) // more than one read of the watch
		for i := range skipped {
			skipped[i] = "noise"
		}
		e.appendNames(t, skipped...)
		want := e.appendNames(t, "noise", "signup")[1]
		ev := w.next(t)
		requireEqual(t, ev.URI().String(), want.URI().String(), "live filtered event")

		resumed := e.watch(t, eventsURI, xdb.Since(ev.Cursor()), xdb.Eq("name", "signup"))
		want = e.appendNames(t, "noise", "signup")[1]
		requireEqual(t, resumed.next(t).URI().String(), want.URI().String(), "event after a filtered cursor")
	})

	t.Run("Rejects", func(t *testing.T) {
		for _, field := range []string{"nope", "_version", "_updated", "name.path"} {
			var got error
			for _, err := range e.store.Watch(e.ctx, eventsURI, xdb.Eq(field, 1)) {
				got = err
				break
			}
			requireErrorIs(t, got, xdb.ErrInvalidFilter, "Watch with a filter on %q", field)
		}
	})
}

// --- Aggregates ---

func (h *harness) testLogAggregate(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.define(t, def)

	day := xdb.Bucket("_ts", xdb.BucketDay)
	source := xdb.Group("props.utm.source", "source")
	n := xdb.Metrics(xdb.CountAll("n"))

	requireEqual(t, e.aggregateOf(t, eventsURI, n), "{\"n\":0}\n", "aggregate of an empty log")
	requireEqual(t, e.aggregateOf(t, eventsURI, n, xdb.GroupBy(day, source)), "", "groups of an empty log")

	clock := e.seedEvents(t)

	t.Run("Count", func(t *testing.T) {
		count := func(want int64, opts ...xdb.ListOption) {
			t.Helper()
			got, err := e.store.Count(e.ctx, eventsURI, opts...)
			requireNoError(t, err, "Count")
			requireEqual(t, got, want, "Count")
		}
		count(12)
		count(4, xdb.Eq("name", "view"))
		count(3, xdb.Gt("seq", 9))
		count(5, xdb.Eq("props.utm.source", "hn"))
		count(12, xdb.Gte("_ts", seedStart))
		count(0, xdb.Lt("_ts", seedStart))

		_, err := e.store.Count(e.ctx, eventsURI, xdb.Eq("_version", 1))
		requireErrorIs(t, err, xdb.ErrInvalidFilter, "Count by _version")
	})

	t.Run("DayAndPath", func(t *testing.T) {
		if clock == nil {
			t.Skip("SuiteOptions.SetClock is not set")
		}
		got := e.aggregateOf(t, eventsURI,
			xdb.GroupBy(day, source),
			xdb.Metrics(xdb.CountAll("n"), xdb.Sum("count", "total"), xdb.Max("seq", "last")),
			xdb.Lt("_ts", time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)),
		)
		want := `{"day":"2026-11-30T00:00:00Z","source":"hn","n":1,"total":0,"last":1}
{"day":"2026-12-01T00:00:00Z","source":null,"n":1,"total":2,"last":3}
{"day":"2026-12-01T00:00:00Z","source":"hn","n":1,"total":4,"last":5}
{"day":"2026-12-01T00:00:00Z","source":"x","n":3,"total":3,"last":6}
`
		requireEqual(t, got, want, "Aggregate by day and source")
	})

	t.Run("MatchesEvaluate", func(t *testing.T) {
		for name, opts := range logAggregateCases() {
			t.Run(name, func(t *testing.T) { e.requireEvaluatedOf(t, eventsURI, name, opts...) })
		}
	})

	t.Run("Invalid", func(t *testing.T) {
		for name, opts := range map[string][]xdb.AggOption{
			"group by _version": {n, xdb.GroupBy(xdb.Group("_version"))},
			"max of _updated":   {xdb.Metrics(xdb.Max("_updated", "x"))},
			"sum of _ts":        {xdb.Metrics(xdb.Sum("_ts", "x"))},
			"bucket of seq":     {n, xdb.GroupBy(xdb.Bucket("seq", xdb.BucketDay))},
		} {
			_, err := e.store.Aggregate(e.ctx, eventsURI, opts...)
			requireErrorIs(t, err, xdb.ErrInvalidArgument, "Aggregate: %s", name)
		}
	})

	t.Run("Tx", e.testLogAggregateTx)
}

func (e *env) testLogAggregateTx(t *testing.T) {
	n := xdb.Metrics(xdb.CountAll("n"))
	e.requireTxDriver(t)
	err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		if _, err := tx.Append(e.ctx, eventsURI, e.entry(t, xdb.Attr("name", "tx"))); err != nil {
			return err
		}
		got, err := tx.Count(e.ctx, eventsURI)
		requireNoError(t, err, "Tx.Count")
		requireEqual(t, got, int64(13), "Tx.Count")
		rows, err := tx.Aggregate(e.ctx, eventsURI, n, xdb.Eq("name", "tx"))
		requireNoError(t, err, "Tx.Aggregate")
		requireEqual(t, rowsJSON(t, rows), "{\"n\":1}\n", "Tx.Aggregate")
		return errRollback
	})
	requireErrorIs(t, err, errRollback, "Tx")
}

// logAggregateCases covers the groups and metrics that only a log has, next to
// its fields and JSON paths.
func logAggregateCases() map[string][]xdb.AggOption {
	all := xdb.Metrics(
		xdb.CountAll("n"),
		xdb.CountDistinct("id", "ids"),
		xdb.CountDistinct("seq", "seqs"),
		xdb.CountDistinct("props.utm.source", "sources"),
		xdb.Sum("count", "sum_count"),
		xdb.Sum("seq", "sum_seq"),
		xdb.Avg("count", "avg_count"),
		xdb.Avg("props.n", "avg_n"),
		xdb.Min("seq", "first_seq"),
		xdb.Max("seq", "last_seq"),
		xdb.Min("_ts", "first"),
		xdb.Max("_ts", "last"),
		xdb.Max("name", "max_name"),
		xdb.Max("id", "max_id"),
	)

	cases := map[string][]xdb.AggOption{
		"all":        {all},
		"time_range": {all, xdb.Gte("_ts", seedStart.Add(3*seedStep)), xdb.Lt("_ts", seedStart.Add(9*seedStep))},
		"seq_range":  {all, xdb.Gt("seq", 2), xdb.Lte("seq", 10), xdb.GroupBy(xdb.Group("name"))},
		"path":       {all, xdb.Eq("props.utm.source", "hn"), xdb.GroupBy(xdb.Bucket("_ts", xdb.BucketDay))},
		"no_match":   {all, xdb.Gt("seq", 1000)},
		"top": {
			all,
			xdb.GroupBy(xdb.Bucket("_ts", xdb.BucketDay), xdb.Group("name")),
			xdb.OrderBy{"-n", "-day"},
			xdb.Limit(3),
		},
	}
	for _, field := range []string{"name", "count", "id", "seq", "_ts", "props.n", "props.utm", "props.utm.source"} {
		cases["group_"+field] = []xdb.AggOption{all, xdb.GroupBy(xdb.Group(field, "k"))}
	}
	for _, b := range []xdb.TimeBucket{
		xdb.BucketMinute, xdb.BucketHour, xdb.BucketDay, xdb.BucketWeek, xdb.BucketMonth,
	} {
		cases["bucket_"+string(b)] = []xdb.AggOption{all, xdb.GroupBy(xdb.Bucket("_ts", b))}
	}
	return cases
}

// --- Rollups ---

func eventMetrics() xdb.MetricSpecs {
	return xdb.Metrics(
		xdb.CountAll("n"),
		xdb.Sum("count", "sum_count"),
		xdb.Min("count", "min_count"),
		xdb.Max("count", "max_count"),
		xdb.Min("seq", "first_seq"),
		xdb.Max("seq", "last_seq"),
		xdb.Max("_ts", "last"),
		xdb.Sum("props.n", "sum_n"),
	)
}

func eventRollups() []xdb.SchemaOption {
	return []xdb.SchemaOption{
		xdb.Rollup("daily", xdb.Bucket("_ts", xdb.BucketDay), xdb.Group("name"), eventMetrics()),
		xdb.Rollup("source", xdb.Group("props.utm.source", "source"), eventMetrics()),
	}
}

// requireEventRollups checks queries that the rollups of [eventRollups] can
// answer.
func (e *env) requireEventRollups(t *testing.T, step string) {
	t.Helper()

	all := eventMetrics()
	day := xdb.Bucket("_ts", xdb.BucketDay)
	for name, opts := range map[string][]xdb.AggOption{
		"daily":    {all, xdb.GroupBy(day, xdb.Group("name"))},
		"by_day":   {all, xdb.GroupBy(day)},
		"total":    {all},
		"one_name": {all, xdb.GroupBy(day), xdb.Eq("name", "view")},
		"since":    {all, xdb.GroupBy(day), xdb.Gte("_ts", seedStart.Add(2*time.Hour))},
		"source":   {all, xdb.GroupBy(xdb.Group("props.utm.source", "s"))},
	} {
		e.requireEvaluatedOf(t, eventsURI, step+"/"+name, opts...)
	}
}

// testLogRollups covers that a rollup of a log agrees with its records after
// appends, retries, prunes, and migrations.
func (h *harness) testLogRollups(t *testing.T, variant []xdb.SchemaOption) {
	plain := eventsSchema(variant...)
	rolled := eventsSchema(append(eventRollups(), variant...)...)

	t.Run("Writes", func(t *testing.T) {
		e := h.open(t)
		e.define(t, rolled)
		e.requireEventRollups(t, "empty")
		clock := e.seedEvents(t)
		e.requireEventRollups(t, "append")

		e.appendNames(t, "view", "click", "view", "new")
		e.requireEventRollups(t, "batch")

		// A retry adds no record, so it must not count again.
		_, err := e.store.AppendMany(e.ctx, eventsURI, []xdb.Record{
			e.sampleEvent(t, 3),
			e.sampleEvent(t, 20),
			e.sampleEvent(t, 20),
		})
		requireNoError(t, err, "AppendMany with stored keys")
		e.appendEvent(t, 0)
		e.requireEventRollups(t, "retry")
		requireEqual(t, e.aggregateOf(t, eventsURI, xdb.Metrics(xdb.CountAll("n"))), "{\"n\":17}\n", "count after a retry")

		e.prune(t, 4, xdb.BeforeSeq(5))
		e.requireEventRollups(t, "partial_prune")
		if clock != nil {
			e.prune(t, 6, xdb.BeforeTime(time.Date(2026, 12, 2, 23, 0, 0, 0, time.UTC)))
			e.requireEventRollups(t, "time_prune")
		}
		_, err = e.store.Prune(e.ctx, eventsURI, xdb.BeforeSeq(1_000_000))
		requireNoError(t, err, "Prune of the whole log")
		e.requireEventRollups(t, "full_prune")
		e.appendNames(t, "view")
		e.requireEventRollups(t, "append_after_prune")
	})

	t.Run("Tx", func(t *testing.T) {
		e := h.open(t)
		e.requireTxDriver(t)
		e.define(t, rolled)
		e.appendEvent(t, 0)

		write := func(tx *xdb.Tx) error {
			_, first := tx.Append(e.ctx, eventsURI, e.sampleEvent(t, 1))
			_, second := tx.AppendMany(e.ctx, eventsURI, []xdb.Record{e.sampleEvent(t, 2), e.sampleEvent(t, 3)})
			return errors.Join(first, second)
		}
		err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error { return errors.Join(write(tx), errRollback) })
		requireErrorIs(t, err, errRollback, "Tx")
		e.requireEventRollups(t, "rollback")
		requireNoError(t, e.store.Tx(e.ctx, "", write), "Tx")
		e.requireEventRollups(t, "commit")
	})

	t.Run("Prune", func(t *testing.T) { h.testLogRollupPrune(t, variant) })

	t.Run("Migrate", func(t *testing.T) { h.testLogRollupMigrate(t, plain, rolled) })

	t.Run("Concurrent", func(t *testing.T) { h.testLogRollupConcurrent(t, rolled) })
}

// testLogRollupPrune covers that every bucket of a rollup agrees with the
// records after a prune at a bucket start, within a bucket, and by seq.
func (h *harness) testLogRollupPrune(t *testing.T, variant []xdb.SchemaOption) {
	buckets := []xdb.TimeBucket{xdb.BucketMinute, xdb.BucketHour, xdb.BucketDay, xdb.BucketWeek, xdb.BucketMonth}
	opts := append(eventRollups(), variant...)
	for _, b := range buckets {
		opts = append(opts, xdb.Rollup("by_"+string(b), xdb.Bucket("_ts", b), eventMetrics()))
	}

	e := h.open(t)
	e.define(t, eventsSchema(opts...))
	if e.seedEvents(t) == nil {
		t.Skip("SuiteOptions.SetClock is not set")
	}

	dec := func(day, hour, minute int) time.Time {
		return time.Date(2026, 12, day, hour, minute, 0, 0, time.UTC)
	}
	zone := time.FixedZone("", 19800)
	steps := []struct {
		name string
		want int64
		opts []xdb.PruneOption
	}{
		{"month_start", 1, []xdb.PruneOption{xdb.BeforeTime(dec(1, 0, 0))}},
		{"within_hour", 1, []xdb.PruneOption{xdb.BeforeTime(dec(1, 3, 30))}},
		{"day_start", 4, []xdb.PruneOption{xdb.BeforeTime(dec(2, 0, 0))}},
		{"hour_start", 1, []xdb.PruneOption{xdb.BeforeTime(dec(2, 5, 0))}},
		{"seq_and_day_start", 1, []xdb.PruneOption{xdb.BeforeSeq(9), xdb.BeforeTime(dec(3, 0, 0))}},
		{"day_start_in_zone", 2, []xdb.PruneOption{xdb.BeforeTime(dec(3, 0, 0).In(zone))}},
		{"week_start", 2, []xdb.PruneOption{xdb.BeforeTime(dec(7, 0, 0))}},
	}
	for _, step := range steps {
		e.prune(t, step.want, step.opts...)
		e.requireEventRollups(t, step.name)
		for _, b := range buckets {
			group := xdb.GroupBy(xdb.Bucket("_ts", b))
			e.requireEvaluatedOf(t, eventsURI, step.name+"/"+string(b), eventMetrics(), group)
		}
	}
}

func (h *harness) testLogRollupMigrate(t *testing.T, plain, rolled xdb.SchemaDef) {
	e := h.open(t)
	e.define(t, plain)
	e.seedEvents(t)

	p := e.plan(t, rolled)
	requireTrue(t, !p.HasDestructive(), "adding a rollup is destructive")
	requireNoError(t, e.store.Apply(e.ctx, p), "Apply:\n%v", p.SQL())
	e.requireEventRollups(t, "add")
	requireStrings(t, e.eventNames(t, xdb.Limit(3)), []string{"view", "click", "signup"}, "events after the change")
	requireTrue(t, e.plan(t, rolled).IsEmpty(), "second plan is not empty")
	e.appendEvent(t, 12)
	e.requireEventRollups(t, "append")

	e.define(t, plain)
	e.requireEventRollups(t, "drop")
	e.define(t, rolled)
	requireNoError(t, e.store.DeleteSchema(e.ctx, eventsURI), "DeleteSchema")
	e.define(t, rolled)
	e.appendEvent(t, 0)
	e.requireEventRollups(t, "recreate")
}

func (h *harness) testLogRollupConcurrent(t *testing.T, rolled xdb.SchemaDef) {
	e := h.open(t)
	e.define(t, rolled)

	const writers, writes = 4, 10
	errs := make(chan error, writers)
	for w := range writers {
		go func() {
			var err error
			for i := range writes {
				rec, entryErr := xdb.NewEntry(xdb.Attr("name", fmt.Sprintf("n-%d", i%2)), xdb.Attr("count", w))
				_, appendErr := e.store.Append(e.ctx, eventsURI, rec)
				err = errors.Join(err, entryErr, appendErr)
			}
			errs <- err
		}()
	}
	_, err := e.store.Prune(e.ctx, eventsURI, xdb.BeforeSeq(5))
	requireNoError(t, err, "Prune during appends")
	for range writers {
		requireNoError(t, <-errs, "concurrent Append")
	}
	e.requireEventRollups(t, "concurrent")
}
