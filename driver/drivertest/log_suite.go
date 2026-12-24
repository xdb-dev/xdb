package drivertest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

const eventsURI = "xdb:///events"

// eventsSchema is an append-only log with a key, a default, and indexes.
func eventsSchema(opts ...xdb.SchemaOption) xdb.SchemaDef {
	base := []xdb.SchemaOption{
		xdb.ModeLog,
		xdb.Description("Product events"),
		xdb.Field("event_id", xdb.String),
		xdb.Field("name", xdb.String, xdb.Required, xdb.Indexed),
		xdb.Field("level", xdb.String, xdb.Default(xdb.StringVal("info"))),
		xdb.Field("count", xdb.Int),
		xdb.Field("props", xdb.JSON),
		xdb.Index("name", "_ts"),
		xdb.Index("props.utm.source", "seq"),
		xdb.IdempotencyKey("event_id"),
	}
	return xdb.Schema("events", append(base, opts...)...)
}

// logVariants are the physical forms of a log. Every one behaves the same.
var logVariants = []struct {
	name string
	opts []xdb.SchemaOption
}{
	{"Plain", nil},
	{"Hour", []xdb.SchemaOption{xdb.PartitionBy("_ts", xdb.Hour)}},
	{"Day", []xdb.SchemaOption{xdb.PartitionBy("_ts", xdb.Day)}},
	{"Month", []xdb.SchemaOption{xdb.PartitionBy("_ts", xdb.Month)}},
}

// testLogs covers [xdb.ModeLog] schemas: append, read, idempotency, prune,
// watch, and migrations, with and without time partitions.
func (h *harness) testLogs(t *testing.T) {
	probe := h.open(t)
	if _, ok := probe.drv.(xdb.LogDriver); !ok {
		t.Skip("driver does not implement xdb.LogDriver")
	}

	for _, v := range logVariants {
		t.Run(v.name, func(t *testing.T) {
			def := eventsSchema(v.opts...)
			t.Run("AppendAndRead", func(t *testing.T) { h.testLogRead(t, def) })
			t.Run("LargeBatch", func(t *testing.T) { h.testLogBatch(t, def) })
			t.Run("Idempotency", func(t *testing.T) { h.testLogKey(t, def) })
			t.Run("Tx", func(t *testing.T) { h.testLogTx(t, def) })
			t.Run("Prune", func(t *testing.T) { h.testLogPrune(t, def) })
			t.Run("Watch", func(t *testing.T) { h.testLogWatch(t, def) })
			t.Run("Migrate", func(t *testing.T) { h.testLogMigrate(t, def) })
			t.Run("Concurrent", func(t *testing.T) { h.testLogConcurrent(t, def) })
			t.Run("AcrossPeriods", func(t *testing.T) { h.testLogPeriods(t, def) })
			t.Run("Pages", func(t *testing.T) { h.testLogPages(t, def) })
			t.Run("Scan", func(t *testing.T) { h.testLogScan(t, def) })
			t.Run("WatchFilter", func(t *testing.T) { h.testLogWatchFilter(t, def) })
			t.Run("Aggregate", func(t *testing.T) { h.testLogAggregate(t, def) })
			t.Run("Rollups", func(t *testing.T) { h.testLogRollups(t, v.opts) })
		})
	}
	t.Run("Recreate", h.testLogRecreate)
	t.Run("StrictIndexes", h.testStrictIndexes)
}

// --- Helpers ---

func (e *env) entry(t *testing.T, attrs ...xdb.AttrPair) xdb.Record {
	t.Helper()
	rec, err := xdb.NewEntry(attrs...)
	requireNoError(t, err, "NewEntry")
	return rec
}

// appendNames appends one event for each name in one batch.
func (e *env) appendNames(t *testing.T, names ...string) []xdb.Record {
	t.Helper()
	recs := make([]xdb.Record, len(names))
	for i, name := range names {
		recs[i] = e.entry(t, xdb.Attr("name", name))
	}
	saved, err := e.store.AppendMany(e.ctx, eventsURI, recs)
	requireNoError(t, err, "AppendMany(%q)", names)
	requireEqual(t, len(saved), len(recs), "appended records")
	return saved
}

// eventNames lists the events that match opts as their names, in page order.
func (e *env) eventNames(t *testing.T, opts ...xdb.ListOption) []string {
	t.Helper()
	page := e.list(t, eventsURI, opts...)
	requireEqual(t, page.Total() >= page.Len(), true, "total covers the page")

	names := make([]string, 0, page.Len())
	for rec := range page.All() {
		v, _ := rec.Get("name")
		names = append(names, v.String())
	}
	return names
}

func (e *env) prune(t *testing.T, want int64, opts ...xdb.PruneOption) {
	t.Helper()
	n, err := e.store.Prune(e.ctx, eventsURI, opts...)
	requireNoError(t, err, "Prune")
	requireEqual(t, n, want, "pruned records")
}

// testClock is a settable clock for the drivers under test.
type testClock struct{ nanos atomic.Int64 }

func (c *testClock) set(t time.Time) { c.nanos.Store(t.UnixNano()) }
func (c *testClock) now() time.Time  { return time.Unix(0, c.nanos.Load()).UTC() }

// useClock replaces the clock of the driver of e, or skips t when the backend
// has no hook for it.
func (e *env) useClock(t *testing.T, start time.Time) *testClock {
	t.Helper()
	if e.opts.SetClock == nil {
		t.Skip("SuiteOptions.SetClock is not set")
	}
	c := &testClock{}
	c.set(start)
	e.opts.SetClock(e.drv, c.now)
	return c
}

// --- Subtests ---

func (h *harness) testLogRead(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.define(t, def)
	requireEqual(t, schemaShape(t, e.getSchema(t, eventsURI)), schemaShape(t, def), "stored schema")
	requireStrings(t, e.eventNames(t), nil, "an empty log")

	before := time.Now().Add(-time.Second)
	first, err := e.store.Append(e.ctx, eventsURI, e.entry(t,
		xdb.Attr("name", "signup"),
		xdb.Attr("count", 3),
		xdb.Attr("props", json.RawMessage(`{"utm":{"source":"ad"}}`)),
	))
	requireNoError(t, err, "Append")
	rest := e.appendNames(t, "view", "click")

	requireEqual(t, first.URI().String(), eventsURI+"/"+strconv.FormatInt(first.Seq(), 10), "record URI")
	requireEqual(t, first.Seq(), int64(1), "first seq")
	requireTrue(t, first.Timestamp().After(before), "_ts %s is not the ingestion time", first.Timestamp())
	requireEqual(t, first.Version(), int64(0), "log record version")
	requireAttr(t, first, "level", xdb.StringVal("info"))
	requireTrue(t, first.Seq() < rest[0].Seq() && rest[0].Seq() < rest[1].Seq(), "seq must increase")

	t.Run("Get", func(t *testing.T) {
		got := e.get(t, first.URI().String())
		requireEqual(t, got.Seq(), first.Seq(), "seq")
		requireTrue(t, got.Timestamp().Equal(first.Timestamp()), "_ts %s != %s", got.Timestamp(), first.Timestamp())
		requireAttr(t, got, "count", xdb.IntVal(3))
		requireAttr(t, got, "props", xdb.JSONVal(json.RawMessage(`{"utm":{"source":"ad"}}`)))

		for _, id := range []string{"0", "01", "-1", "999", "abc", "9223372036854775808"} {
			e.requireNotFound(t, eventsURI+"/"+id)
		}
	})

	t.Run("GetField", func(t *testing.T) {
		uri := first.URI().String()
		v, err := e.store.GetField(e.ctx, uri+"#name")
		requireNoError(t, err, "GetField")
		requireValue(t, v, xdb.StringVal("signup"), "name")
		v, err = e.store.GetField(e.ctx, uri+"#seq")
		requireNoError(t, err, "GetField(seq)")
		requireValue(t, v, xdb.IntVal(1), "seq")
		e.requireFieldUnset(t, uri+"#event_id")
		_, err = e.store.GetField(e.ctx, uri+"#nope")
		requireErrorIs(t, err, xdb.ErrInvalidArgument, "GetField(nope)")
	})

	t.Run("GetMany", func(t *testing.T) {
		uris := []string{first.URI().String(), rest[1].URI().String(), eventsURI + "/999", eventsURI + "/x"}
		got, err := e.store.GetMany(e.ctx, uris)
		requireNoError(t, err, "GetMany")
		requireEqual(t, len(got), 2, "found records")
		requireAttr(t, got[uris[1]], "name", xdb.StringVal("click"))
	})

	t.Run("List", func(t *testing.T) { e.requireLogLists(t, first) })
	t.Run("NoOtherWrites", func(t *testing.T) { e.requireAppendOnly(t, first) })
}

// requireLogLists checks the orders, filters, and pages of the log signup,
// view, click, whose first record is first.
func (e *env) requireLogLists(t *testing.T, first xdb.Record) {
	t.Helper()
	all := []string{"signup", "view", "click"}
	reversed := []string{"click", "view", "signup"}
	ts := first.Timestamp()

	requireStrings(t, e.eventNames(t), all, "default order")
	requireStrings(t, e.eventNames(t, xdb.OrderBy{"-seq"}), reversed, "-seq")
	requireStrings(t, e.eventNames(t, xdb.OrderBy{"-_ts"}), reversed, "-_ts")
	requireStrings(t, e.eventNames(t, xdb.OrderBy{"_ts"}), all, "_ts")
	requireStrings(t, e.eventNames(t, xdb.OrderBy{"name"}), []string{"click", "signup", "view"}, "name")
	requireStrings(t, e.eventNames(t, xdb.Gt("seq", first.Seq())), all[1:], "seq filter")
	requireStrings(t, e.eventNames(t, xdb.Eq("id", "1")), all[:1], "id filter")
	requireStrings(t, e.eventNames(t, xdb.Gte("_ts", ts)), all, "_ts filter")
	requireStrings(t, e.eventNames(t, xdb.Lt("_ts", ts)), nil, "_ts before the log")
	requireStrings(t, e.eventNames(t, xdb.Or(xdb.Eq("seq", 1), xdb.Eq("name", "click"))), []string{"signup", "click"}, "or")
	requireStrings(t, e.eventNames(t, xdb.Eq("count", 3)), all[:1], "field filter")

	page := e.list(t, eventsURI, xdb.Limit(2))
	requireEqual(t, page.Total(), 3, "total")
	requireEqual(t, page.NextOffset(), 2, "next offset")
	requireStrings(t, e.eventNames(t, xdb.Limit(2), xdb.Offset(2)), all[2:], "second page")
}

// requireAppendOnly checks that no other write than an append reaches rec.
func (e *env) requireAppendOnly(t *testing.T, rec xdb.Record) {
	t.Helper()
	uri := rec.URI().String()
	_, err := e.store.Put(e.ctx, e.record(t, uri, xdb.Attr("name", "x")))
	requireErrorIs(t, err, xdb.ErrSchemaViolation, "Put")
	_, err = e.store.Patch(e.ctx, e.record(t, uri, xdb.Attr("name", "x")))
	requireErrorIs(t, err, xdb.ErrSchemaViolation, "Patch")
	requireErrorIs(t, e.store.Delete(e.ctx, uri), xdb.ErrSchemaViolation, "Delete")
	requireErrorIs(t, e.store.DeleteMany(e.ctx, []string{uri}), xdb.ErrSchemaViolation, "DeleteMany")
	requireErrorIs(t, e.store.DeleteField(e.ctx, uri+"#level"), xdb.ErrSchemaViolation, "DeleteField")
	requireAttr(t, e.get(t, uri), "name", xdb.StringVal("signup"))
}

func (h *harness) testLogBatch(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.define(t, def)

	const n = 1234
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("e-%04d", i)
	}
	saved := e.appendNames(t, names...)
	for i, rec := range saved {
		requireEqual(t, rec.Seq(), int64(i+1), "seq of record %d", i)
		requireAttr(t, rec, "name", xdb.StringVal(names[i]))
	}
	requireStrings(t, e.eventNames(t), names, "stored names")
}

func (h *harness) testLogKey(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.define(t, def)
	keyed := func(key, name string) xdb.Record {
		return e.entry(t, xdb.Attr("event_id", key), xdb.Attr("name", name))
	}

	first, err := e.store.Append(e.ctx, eventsURI, keyed("k-1", "first"))
	requireNoError(t, err, "Append")
	again, err := e.store.Append(e.ctx, eventsURI, keyed("k-1", "retry"))
	requireNoError(t, err, "Append with a stored key")
	requireEqual(t, again.Seq(), first.Seq(), "seq of the retry")
	requireTrue(t, again.Timestamp().Equal(first.Timestamp()), "the retry has a new _ts")
	requireAttr(t, again, "name", xdb.StringVal("first"))

	saved, err := e.store.AppendMany(e.ctx, eventsURI, []xdb.Record{
		keyed("k-2", "second"),
		keyed("k-1", "retry"),
		keyed("k-2", "repeat"),
		e.entry(t, xdb.Attr("name", "no key")),
		e.entry(t, xdb.Attr("name", "no key")),
	})
	requireNoError(t, err, "AppendMany")
	requireEqual(t, saved[1].Seq(), first.Seq(), "seq of a stored key in a batch")
	requireEqual(t, saved[2].Seq(), saved[0].Seq(), "seq of a repeated key in a batch")
	requireAttr(t, saved[2], "name", xdb.StringVal("second"))
	requireStrings(t, e.eventNames(t), []string{"first", "second", "no key", "no key"}, "stored events")
}

func (h *harness) testLogTx(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.requireTxDriver(t)
	e.define(t, def)

	stop := errors.New("stop")
	rolledBack := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		rec, err := tx.Append(e.ctx, eventsURI, e.entry(t, xdb.Attr("name", "lost")))
		if err != nil {
			return err
		}
		_, err = tx.Get(e.ctx, rec.URI().String())
		if err != nil {
			return err
		}
		return stop
	})
	requireErrorIs(t, rolledBack, stop, "rolled back Tx")
	requireStrings(t, e.eventNames(t), nil, "events after a rollback")

	err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
		for _, name := range []string{"a", "b"} {
			if _, err := tx.Append(e.ctx, eventsURI, e.entry(t, xdb.Attr("name", name))); err != nil {
				return err
			}
		}
		page, err := tx.List(e.ctx, eventsURI)
		if err != nil {
			return err
		}
		if page.Len() != 2 {
			return fmt.Errorf("the transaction sees %d of its 2 events", page.Len())
		}
		return nil
	})
	requireNoError(t, err, "Tx")
	requireStrings(t, e.eventNames(t), []string{"a", "b"}, "events after a commit")
}

func (h *harness) testLogPrune(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.define(t, def)
	saved := e.appendNames(t, "a", "b", "c", "d")
	hour := time.Hour

	e.prune(t, 0, xdb.BeforeSeq(saved[0].Seq()))
	e.prune(t, 0, xdb.BeforeTime(saved[0].Timestamp()))
	e.prune(t, 0, xdb.BeforeSeq(saved[3].Seq()), xdb.BeforeTime(saved[0].Timestamp().Add(-hour)))
	e.prune(t, 2, xdb.BeforeSeq(saved[2].Seq()))
	requireStrings(t, e.eventNames(t), []string{"c", "d"}, "events after a seq prune")
	e.requireNotFound(t, saved[0].URI().String())

	// The whole log goes, with every partition, and its seq continues.
	e.prune(t, 2, xdb.BeforeTime(saved[3].Timestamp().AddDate(0, 2, 0)))
	requireStrings(t, e.eventNames(t), nil, "events after a full prune")
	next := e.appendNames(t, "e")
	requireTrue(t, next[0].Seq() > saved[3].Seq(), "seq %d was used again", next[0].Seq())
	requireStrings(t, e.eventNames(t), []string{"e"}, "events after the next append")
}

func (h *harness) testLogWatch(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.requireWatchDriver(t)
	e.define(t, def, notesSchema())
	old := e.appendNames(t, "old")

	live := e.watch(t, eventsURI)
	// Append until the watch has started, then follow it.
	var got xdb.Event
	deadline := time.Now().Add(e.opts.WatchTimeout)
	for {
		requireTrue(t, time.Now().Before(deadline), "the watch sees no append")
		e.appendNames(t, "probe")
		ev, ok := live.tryNext(t, 100*time.Millisecond)
		if ok {
			got = ev
			break
		}
	}
	requireEqual(t, got.Op(), xdb.EventAppend, "event op")
	requireTrue(t, got.URI().ID() != old[0].URI().ID(), "a live watch replays old records")

	t.Run("SinceReplays", func(t *testing.T) {
		first, err := e.store.Append(e.ctx, eventsURI, e.entry(t, xdb.Attr("name", "x"), xdb.Attr("count", 5)))
		requireNoError(t, err, "Append")
		second := e.appendNames(t, "y")[0]
		since := xdb.Since(strconv.FormatInt(first.Seq()-1, 10))

		w := e.watch(t, eventsURI, since)
		a, b := w.next(t), w.next(t)
		requireEqual(t, a.URI().String(), first.URI().String(), "first replayed event")
		requireEqual(t, b.URI().String(), second.URI().String(), "second replayed event")
		requireEqual(t, a.Cursor(), strconv.FormatInt(first.Seq(), 10), "the cursor is the seq")
		requireTrue(t, a.Time().Equal(first.Timestamp()), "event time %s != _ts %s", a.Time(), first.Timestamp())

		var data map[string]any
		requireNoError(t, json.Unmarshal(a.Data(), &data), "event data %s", a.Data())
		requireEqual(t, data["name"], any("x"), "event name")
		requireEqual(t, data["count"], any(5.0), "event count")
		_, hasNull := data["event_id"]
		requireTrue(t, !hasNull, "event data has an unset attribute: %s", a.Data())

		one := e.watch(t, second.URI().String(), since)
		requireEqual(t, one.next(t).URI().String(), second.URI().String(), "record-scoped event")
	})

	t.Run("BadCursor", func(t *testing.T) {
		for _, err := range e.store.Watch(e.ctx, eventsURI, xdb.Since("nope")) {
			requireErrorIs(t, err, xdb.ErrInvalidArgument, "Watch")
			return
		}
		t.Fatal("the watch ended without an error")
	})

	t.Run("NotInTheEventLog", func(t *testing.T) {
		ns := e.watch(t, "")
		e.syncWatch(t, ns)
		e.appendNames(t, "hidden")
		e.put(t, recordURI("notes", "after"), xdb.Attr("title", "after"))
		for {
			ev := ns.next(t)
			requireEqual(t, ev.URI().Schema(), "notes", "schema of a namespace event")
			if ev.URI().ID() == "after" {
				return
			}
		}
	})
}

func (h *harness) testLogMigrate(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.define(t, def)
	e.appendNames(t, "a", "b")

	part, partitioned := def.Partition()
	opts := []xdb.SchemaOption{
		xdb.ModeLog,
		xdb.Field("name", xdb.String, xdb.Required),
		xdb.Field("severity", xdb.String, xdb.RenamedFrom("level"), xdb.Indexed),
		xdb.Field("count", xdb.Float),
		xdb.Field("props", xdb.JSON),
		xdb.Field("region", xdb.String, xdb.Required, xdb.Default(xdb.StringVal("eu"))),
		xdb.Index("name", "count"),
		xdb.Index("region", "_ts"),
		xdb.Index("props.utm.source", "seq"),
	}
	if partitioned {
		opts = append(opts, part)
	}
	changed := xdb.Schema("events", opts...)

	plan, err := e.store.Plan(e.ctx, "", changed)
	requireNoError(t, err, "Plan")
	requireNoError(t, e.store.Apply(e.ctx, plan, xdb.AllowDestructive), "Apply:\n%v", plan.SQL())
	requireStrings(t, e.eventNames(t), []string{"a", "b"}, "events after the change")

	got := e.get(t, eventsURI+"/1")
	requireAttr(t, got, "severity", xdb.StringVal("info"))
	requireAttr(t, got, "region", xdb.StringVal("eu"))

	rec, err := e.store.Append(e.ctx, eventsURI, e.entry(t, xdb.Attr("name", "c"), xdb.Attr("count", 1.5)))
	requireNoError(t, err, "Append after the change")
	requireAttr(t, rec, "count", xdb.FloatVal(1.5))
	requireStrings(t, e.eventNames(t, xdb.Eq("region", "eu")), []string{"a", "b", "c"}, "events by a new field")

	plan, err = e.store.Plan(e.ctx, "", changed)
	requireNoError(t, err, "second Plan")
	requireTrue(t, plan.IsEmpty(), "the schema changed again: %v", plan.SQL())
}

func (h *harness) testLogConcurrent(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	e.requireWatchDriver(t)
	e.define(t, def)
	w := e.watch(t, eventsURI, xdb.Since("0"))

	const (
		writers = 6
		batches = 8
		size    = 3
	)
	errs := make(chan error, writers+1)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			for b := range batches {
				recs := make([]xdb.Record, size)
				for j := range recs {
					// Every writer sends the same keys, so one copy of each is stored.
					key := fmt.Sprintf("shared-%d-%d", b, j)
					if j > 0 {
						key = fmt.Sprintf("w%d-%d-%d", i, b, j)
					}
					rec, err := xdb.NewEntry(xdb.Attr("event_id", key), xdb.Attr("name", key))
					if err != nil {
						errs <- err
						return
					}
					recs[j] = rec
				}
				if _, err := e.store.AppendMany(e.ctx, eventsURI, recs); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	readCtx, stopReads := context.WithCancel(e.ctx)
	var reads sync.WaitGroup
	reads.Go(func() {
		for readCtx.Err() == nil {
			if _, err := e.store.List(e.ctx, eventsURI, xdb.Limit(5)); err != nil {
				errs <- err
				return
			}
		}
	})
	wg.Wait()
	stopReads()
	reads.Wait()
	close(errs)
	for err := range errs {
		requireNoError(t, err, "concurrent use")
	}

	want := batches + writers*batches*(size-1)
	requireEqual(t, e.list(t, eventsURI, xdb.Limit(1)).Total(), want, "stored events")

	// The watch sees every record once, in seq order, because no record
	// commits behind a higher seq.
	last := int64(0)
	for range want {
		seq, err := strconv.ParseInt(w.next(t).URI().ID(), 10, 64)
		requireNoError(t, err, "event ID")
		requireTrue(t, seq > last, "seq %d after %d", seq, last)
		last = seq
	}
}

// testLogPeriods moves the clock across periods, so a partitioned log has
// several partitions.
func (h *harness) testLogPeriods(t *testing.T, def xdb.SchemaDef) {
	e := h.open(t)
	start := time.Date(2026, 11, 29, 23, 30, 0, 0, time.UTC)
	clock := e.useClock(t, start)
	e.define(t, def)

	steps := []struct {
		name string
		at   time.Time
	}{
		{"p1", start},
		{"p2", start.Add(time.Hour)},
		{"p3", start.AddDate(0, 0, 2)},
		{"p4", start.AddDate(0, 1, 2)},
	}
	saved := make([]xdb.Record, 0, len(steps))
	for _, s := range steps {
		clock.set(s.at)
		rec, err := e.store.Append(e.ctx, eventsURI, e.entry(t,
			xdb.Attr("name", s.name),
			xdb.Attr("event_id", "key-"+s.name),
		))
		requireNoError(t, err, "Append(%s)", s.name)
		requireTrue(t, rec.Timestamp().Equal(s.at), "_ts = %s, want %s", rec.Timestamp(), s.at)
		saved = append(saved, rec)
	}
	all := []string{"p1", "p2", "p3", "p4"}

	t.Run("Read", func(t *testing.T) {
		requireStrings(t, e.eventNames(t), all, "events")
		requireStrings(t, e.eventNames(t, xdb.OrderBy{"-seq"}, xdb.Limit(2)), []string{"p4", "p3"}, "newest events")
		requireStrings(t, e.eventNames(t, xdb.Gte("_ts", steps[1].at), xdb.Lt("_ts", steps[3].at)), all[1:3], "_ts range")
		requireStrings(t, e.eventNames(t, xdb.Gte("_ts", steps[2].at.Format(time.RFC3339))), all[2:], "_ts text bound")
		requireStrings(t, e.eventNames(t, xdb.Gt("seq", 1), xdb.Lte("seq", 3)), all[1:3], "seq range")
		requireStrings(t, e.eventNames(t, xdb.In("seq", 1, 4)), []string{"p1", "p4"}, "seq set")
		requireStrings(t, e.eventNames(t, xdb.Not(xdb.Eq("seq", 1))), all[1:], "negated seq")
		requireStrings(t, e.eventNames(t, xdb.Gt("seq", 2.5)), all[2:], "fractional seq")
		requireStrings(t, e.eventNames(t, xdb.Gt("seq", 4)), nil, "seq after the log")
		requireAttr(t, e.get(t, saved[1].URI().String()), "name", xdb.StringVal("p2"))
	})

	t.Run("KeyInAnOldPeriod", func(t *testing.T) {
		rec, err := e.store.Append(e.ctx, eventsURI, e.entry(t,
			xdb.Attr("name", "retry"),
			xdb.Attr("event_id", "key-p1"),
		))
		requireNoError(t, err, "Append")
		requireEqual(t, rec.Seq(), saved[0].Seq(), "seq of the retry")
	})

	t.Run("ClockStepsBack", func(t *testing.T) {
		clock.set(start)
		rec := e.appendNames(t, "back")[0]
		requireTrue(t, rec.Timestamp().Equal(steps[3].at), "_ts %s went back", rec.Timestamp())
		requireStrings(t, e.eventNames(t, xdb.Gte("_ts", steps[3].at)), []string{"p4", "back"}, "newest period")
	})

	t.Run("Watch", func(t *testing.T) {
		e.requireWatchDriver(t)
		w := e.watch(t, eventsURI, xdb.Since("1"))
		for _, want := range saved[1:] {
			requireEqual(t, w.next(t).URI().String(), want.URI().String(), "event")
		}
	})

	t.Run("Prune", func(t *testing.T) {
		// The cutoffs split the periods: whole ones go, and the last is partial.
		e.prune(t, 1, xdb.BeforeTime(steps[1].at.Add(-time.Minute)))
		requireStrings(t, e.eventNames(t), []string{"p2", "p3", "p4", "back"}, "events after a time prune")
		e.prune(t, 2, xdb.BeforeSeq(saved[3].Seq()))
		requireStrings(t, e.eventNames(t), []string{"p4", "back"}, "events after a seq prune")
		e.prune(t, 0, xdb.BeforeSeq(saved[3].Seq()))
	})
}

func (h *harness) testLogRecreate(t *testing.T) {
	e := h.open(t)
	e.define(t, eventsSchema())
	e.appendNames(t, "a", "b")

	daily := eventsSchema(xdb.PartitionBy("_ts", xdb.Day))
	strict := xdb.Schema("events", xdb.Field("name", xdb.String, xdb.Required))
	for _, def := range []xdb.SchemaDef{daily, strict, daily, eventsSchema()} {
		err := e.store.Define(e.ctx, def)
		requireErrorIs(t, err, xdb.ErrDestructiveMigration, "Define")

		plan, err := e.store.Plan(e.ctx, "", def)
		requireNoError(t, err, "Plan")
		requireNoError(t, e.store.Apply(e.ctx, plan, xdb.AllowDestructive), "Apply:\n%v", plan.SQL())
		requireStrings(t, e.eventNames(t), nil, "events of the new schema")

		if def.Mode() == xdb.ModeLog {
			requireEqual(t, e.appendNames(t, "x")[0].Seq(), int64(1), "first seq of the new log")
			continue
		}
		e.put(t, eventsURI+"/e-1", xdb.Attr("name", "strict"))
	}

	requireNoError(t, e.store.DeleteSchema(e.ctx, eventsURI), "DeleteSchema")
	_, err := e.store.List(e.ctx, eventsURI)
	requireErrorIs(t, err, xdb.ErrNotFound, "List of a deleted log")
	e.define(t, daily)
	e.appendNames(t, "x")
	requireNoError(t, e.store.DeleteSchema(e.ctx, eventsURI), "DeleteSchema with partitions")
}

func (h *harness) testStrictIndexes(t *testing.T) {
	e := h.open(t)
	base := []xdb.SchemaOption{
		xdb.Field("status", xdb.String),
		xdb.Field("rank", xdb.Int),
		xdb.Field("props", xdb.JSON),
	}
	with := func(opts ...xdb.SchemaOption) xdb.SchemaDef {
		return xdb.Schema("tickets", append(opts, base...)...)
	}

	def := with(xdb.Index("status", "rank"), xdb.Index("props.owner.team"))
	e.define(t, def)
	uri := recordURI("tickets", "t-1")
	e.put(t, uri,
		xdb.Attr("status", "open"),
		xdb.Attr("rank", 1),
		xdb.Attr("props", json.RawMessage(`{"owner":{"team":"core"}}`)),
	)
	requireEqual(t, schemaShape(t, e.getSchema(t, schemaURI(def))), schemaShape(t, def), "stored schema")

	// Adding and dropping a plain index is additive, on a table with records.
	e.define(t, with(xdb.Index("rank", "status"), xdb.Index("status", "rank")))
	e.define(t, with())
	e.define(t, def)
	requireAttr(t, e.get(t, uri), "status", xdb.StringVal("open"))
}
