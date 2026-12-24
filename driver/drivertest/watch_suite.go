package drivertest

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// testWatch covers direct watch: live tail, scoping, and stateless resume.
func (h *harness) testWatch(t *testing.T) {
	e := h.open(t)
	e.requireWatchDriver(t)
	e.define(t, notesSchema(), notesLogSchema())

	w := e.watch(t, "xdb:///notes")
	e.syncWatch(t, w)

	// notes_log/l-1 shares the notes prefix and must not leak into the scope.
	e.put(t, recordURI("notes", "n-2"), xdb.Attr("title", "target"))
	e.put(t, recordURI("notes_log", "l-1"), xdb.Attr("title", "other schema"))

	n1 := recordURI("notes", "n-1")
	e.put(t, n1, xdb.Attr("title", "first"))
	e.patch(t, n1, xdb.Attr("status", "done"))
	e.link(t, n1, "refs", recordURI("notes", "n-2"))
	err := e.store.Unlink(e.ctx, n1, "refs", recordURI("notes", "n-2"))
	requireNoError(t, err, "Unlink")
	err = e.store.Delete(e.ctx, n1)
	requireNoError(t, err, "Delete")

	live := w.collect(t, "notes", "n-1", 5)

	t.Run("LiveTail", func(t *testing.T) {
		requireStrings(t, eventOps(live), []string{
			string(xdb.EventPut),
			string(xdb.EventPatch),
			string(xdb.EventLink),
			string(xdb.EventUnlink),
			string(xdb.EventDelete),
		}, "event ops")

		requireEqual(t, live[0].Version(), int64(1), "put event version")
		requireEqual(t, live[1].Version(), int64(2), "patch event version")

		for _, ev := range live {
			requireEqual(t, ev.URI().RecordURI().String(), n1, "%s event URI", ev.Op())
			requireTrue(t, ev.Cursor() != "", "%s event has an empty cursor", ev.Op())
			requireTrue(t, !ev.Time().IsZero(), "%s event has a zero time", ev.Op())

			data := ev.Data()
			requireTrue(t, len(data) == 0 || json.Valid(data), "%s event data is not JSON: %s", ev.Op(), data)

			_, err := json.Marshal(ev)
			requireNoError(t, err, "marshal %s event", ev.Op())
		}
	})

	// Write while no watcher follows these records, then resume from the
	// cursor of the last live event.
	cursor := live[len(live)-1].Cursor()
	n3 := recordURI("notes", "n-3")
	e.put(t, n3, xdb.Attr("title", "after"))
	e.put(t, recordURI("notes", "n-30"), xdb.Attr("title", "prefix of n-3"))
	e.patch(t, n3, xdb.Attr("status", "resumed"))
	e.put(t, recordURI("notes_log", "l-2"), xdb.Attr("title", "other schema"))

	t.Run("SinceResumes", func(t *testing.T) {
		resumed := e.watch(t, "xdb:///notes", xdb.Since(cursor))

		var got []string
		for len(got) < 3 {
			ev := resumed.next(t)
			requireEqual(t, ev.URI().Schema(), "notes", "resumed event schema")
			if ev.URI().ID() == "probe" {
				continue
			}
			requireTrue(t, ev.URI().ID() != "n-1", "Since(%s) replays %s of n-1", cursor, ev.Op())
			got = append(got, fmt.Sprintf("%s %s", ev.Op(), ev.URI().ID()))
		}
		requireStrings(t, got, []string{
			"put n-3",
			"put n-30",
			"patch n-3",
		}, "resumed events")
	})

	t.Run("RecordScope", func(t *testing.T) {
		scoped := e.watch(t, n3, xdb.Since(cursor))

		var got []string
		for len(got) < 2 {
			ev := scoped.next(t)
			requireEqual(t, ev.URI().RecordURI().String(), n3, "record-scoped event URI")
			got = append(got, string(ev.Op()))
		}
		requireStrings(t, got, []string{"put", "patch"}, "record-scoped events")
	})

	e.testWatchFilter(t, cursor)

	t.Run("SinceIsStateless", func(t *testing.T) {
		// Two watchers from one cursor see the same events.
		first := e.watch(t, n3, xdb.Since(cursor))
		second := e.watch(t, n3, xdb.Since(cursor))

		a := first.next(t)
		b := second.next(t)
		requireEqual(t, a.Op(), b.Op(), "first event op of two resumed watchers")
		requireEqual(t, a.Version(), b.Version(), "first event version of two resumed watchers")
	})
}

// testWatchFilter resumes after cursor, which precedes the put and the patch
// of notes/n-3.
func (e *env) testWatchFilter(t *testing.T, cursor string) {
	n3 := recordURI("notes", "n-3")

	t.Run("Filter", func(t *testing.T) {
		filtered := e.watch(t, "xdb:///notes",
			xdb.Since(cursor),
			xdb.Eq("status", "resumed"),
			xdb.FilterJSON(`{"id":{"starts_with":"n-"}}`),
		)
		ev := filtered.next(t)
		requireEqual(t, ev.Op(), xdb.EventPatch, "first filtered event op")
		requireEqual(t, ev.URI().ID(), "n-3", "first filtered event ID")

		// The live tail skips what does not match, and a filtered cursor resumes.
		n4 := recordURI("notes", "n-4")
		e.put(t, n4, xdb.Attr("title", "live"), xdb.Attr("status", "open"))
		e.link(t, n4, "refs", n3)
		e.put(t, n4, xdb.Attr("title", "live"), xdb.Attr("status", "resumed"))

		live := filtered.next(t)
		requireEqual(t, live.URI().ID(), "n-4", "live filtered event ID")
		requireEqual(t, live.Version(), int64(2), "live filtered event version")

		again := e.watch(t, "xdb:///notes", xdb.Since(ev.Cursor()), xdb.Eq("status", "resumed"))
		requireEqual(t, again.next(t).Version(), int64(2), "resumed filtered event version")
	})

	t.Run("FilterRejects", func(t *testing.T) {
		for _, opt := range []xdb.WatchOption{xdb.Eq("nope", 1), xdb.FilterJSON(`{`)} {
			var got error
			for _, err := range e.store.Watch(e.ctx, "xdb:///notes", opt) {
				got = err
				break
			}
			requireErrorIs(t, got, xdb.ErrInvalidFilter, "Watch with a bad filter")
		}
	})
}

// auditSchema is a second log, in time partitions.
func auditSchema() xdb.SchemaDef {
	return xdb.Schema("audit",
		xdb.ModeLog,
		xdb.Field("title", xdb.String),
		xdb.PartitionBy("_ts", xdb.Day),
	)
}

// testWatchLogs covers a namespace watch with and without [xdb.IncludeLogs].
func (h *harness) testWatchLogs(t *testing.T) {
	e := h.open(t)
	e.requireWatchDriver(t)
	if _, ok := e.drv.(xdb.LogDriver); !ok {
		t.Skip("driver does not implement xdb.LogDriver")
	}
	e.define(t, notesSchema(), eventsSchema(), auditSchema())
	e.appendNames(t, "old")
	e.put(t, recordURI("notes", "old"), xdb.Attr("title", "old"))

	plain := e.watch(t, "")
	e.syncWatch(t, plain)
	merged := e.watch(t, "", xdb.IncludeLogs)
	e.syncWatch(t, merged)

	want := e.writeMixed(t, "n-1")
	live := merged.collectWritten(t, len(want))

	t.Run("Live", func(t *testing.T) {
		requireSameEvents(t, live, want)
		for _, ev := range live {
			isLog := ev.URI().Schema() != "notes"
			requireEqual(t, ev.Op() == xdb.EventAppend, isLog, "%s event of %s", ev.Op(), ev.URI())
		}
	})

	t.Run("WithoutIncludeLogs", func(t *testing.T) {
		for _, uri := range []string{recordURI("notes", "n-1"), recordURI("notes", "n-1-b")} {
			got := plain.nextWritten(t)
			requireEqual(t, got.URI().String(), uri, "event of a plain namespace watch")
		}
	})

	t.Run("ResumesFromEachCursor", func(t *testing.T) {
		later := e.writeMixed(t, "n-2")
		for i, ev := range live {
			rest := append(eventURIs(live[i+1:]), later...)
			resumed := e.watch(t, "", xdb.IncludeLogs, xdb.Since(ev.Cursor()))
			requireSameEvents(t, resumed.collectWritten(t, len(rest)), rest)
			resumed.requireQuiet(t)
		}
	})

	t.Run("Filter", func(t *testing.T) {
		since := xdb.Since(live[len(live)-1].Cursor())
		names := e.watch(t, "", xdb.IncludeLogs, since, xdb.Eq("name", "signup"))
		signup := e.appendNames(t, "noise", "signup")[1]
		requireEqual(t, names.next(t).URI().String(), signup.URI().String(), "event with a log field")

		titles := e.watch(t, "", xdb.IncludeLogs, since, xdb.Eq("title", "n-2"))
		got := titles.collectWritten(t, 2)
		schemas := sortStrings([]string{got[0].URI().Schema(), got[1].URI().Schema()})
		requireStrings(t, schemas, []string{"audit", "notes"}, "schemas of a filter that fits both")
	})

	t.Run("BadCursor", func(t *testing.T) {
		for _, since := range []string{"nope", "42", "bm9wZQ", "eyJhIjoieCIsImV2ZW50cyI6Im5vcGUifQ"} {
			var got error
			for _, err := range e.store.Watch(e.ctx, "", xdb.IncludeLogs, xdb.Since(since)) {
				got = err
				break
			}
			requireErrorIs(t, got, xdb.ErrInvalidArgument, "Watch since %q", since)
		}
	})

	t.Run("LogScope", func(t *testing.T) {
		w := e.watch(t, eventsURI, xdb.IncludeLogs, xdb.Since("0"))
		requireEqual(t, w.next(t).Cursor(), "1", "cursor of a log scope")
	})
	t.Run("ChangedLogs", h.testWatchChangedLogs)
	t.Run("Replay", h.testWatchLogsReplay)
	t.Run("Namespaces", h.testWatchLogsNamespaces)
}

// testWatchChangedLogs creates, drops, and creates logs again under a watch.
func (h *harness) testWatchChangedLogs(t *testing.T) {
	e := h.open(t)
	e.define(t, notesSchema(), auditSchema())
	w := e.watch(t, "", xdb.IncludeLogs)
	e.syncWatch(t, w)
	e.put(t, recordURI("notes", "n-1"), xdb.Attr("title", "before the log"))
	before := w.collectWritten(t, 1)[0]

	e.define(t, eventsSchema())
	want := []string{
		e.appendNames(t, "a")[0].URI().String(),
		e.appendNames(t, "b")[0].URI().String(),
	}
	requireSameEvents(t, w.collectWritten(t, 2), want)

	resumed := e.watch(t, "", xdb.IncludeLogs, xdb.Since(before.Cursor()))
	requireSameEvents(t, resumed.collectWritten(t, 2), want)

	requireNoError(t, e.store.DeleteSchema(e.ctx, eventsURI), "DeleteSchema")
	e.put(t, recordURI("notes", "n-2"), xdb.Attr("title", "after the drop"))
	last := w.collectWritten(t, 1)[0]
	requireEqual(t, last.URI().ID(), "n-2", "event after a dropped log")

	// The new log starts at seq 1 again, and the cursor of last has no
	// position in the old one.
	e.define(t, eventsSchema())
	want = []string{e.appendNames(t, "c")[0].URI().String()}
	requireSameEvents(t, w.collectWritten(t, 1), want)
	again := e.watch(t, "", xdb.IncludeLogs, xdb.Since(last.Cursor()))
	requireSameEvents(t, again.collectWritten(t, 1), want)
}

// testWatchLogsReplay replays more events than one read of the watch.
func (h *harness) testWatchLogsReplay(t *testing.T) {
	e := h.open(t)
	e.define(t, notesSchema(), eventsSchema())

	const rounds, size = 3, 200
	want := make([]string, 0, rounds*(size+1))
	for i := range rounds {
		names := make([]string, size)
		for j := range names {
			names[j] = "bulk"
		}
		for _, rec := range e.appendNames(t, names...) {
			want = append(want, rec.URI().String())
		}
		uri := recordURI("notes", fmt.Sprintf("n-%d", i))
		e.put(t, uri, xdb.Attr("title", "bulk"))
		want = append(want, uri)
	}

	all := e.watch(t, "", xdb.IncludeLogs, xdb.Since("0")).collectWritten(t, len(want))
	requireSameEvents(t, all, want)
	for i := 1; i < len(all); i++ {
		requireTrue(t, !all[i].Time().Before(all[i-1].Time()), "event %d is older than the one before it", i)
	}

	const mid = 400
	resumed := e.watch(t, "", xdb.IncludeLogs, xdb.Since(all[mid].Cursor()))
	requireSameEvents(t, resumed.collectWritten(t, len(want)-mid-1), eventURIs(all[mid+1:]))
	resumed.requireQuiet(t)
}

func (h *harness) testWatchLogsNamespaces(t *testing.T) {
	e := h.open(t)
	e.requireMultiNamespace(t)
	hits := xdb.Schema("billing/hits", xdb.ModeLog, xdb.Field("title", xdb.String))
	e.define(t, eventsSchema(), hits)
	e.appendNames(t, "default")
	saved, err := e.store.Append(e.ctx, "xdb://billing/hits", e.entry(t, xdb.Attr("title", "a")))
	requireNoError(t, err, "Append")

	w := e.watch(t, "xdb://billing", xdb.IncludeLogs, xdb.Since("0"))
	requireSameEvents(t, w.collectWritten(t, 1), []string{saved.URI().String()})
	w.requireQuiet(t)
}

// writeMixed writes two notes and three log records, and returns their URIs.
func (e *env) writeMixed(t *testing.T, id string) []string {
	t.Helper()
	e.put(t, recordURI("notes", id), xdb.Attr("title", id))
	first := e.appendNames(t, id)[0]
	audit, err := e.store.Append(e.ctx, "audit", e.entry(t, xdb.Attr("title", id)))
	requireNoError(t, err, "Append")
	e.put(t, recordURI("notes", id+"-b"), xdb.Attr("title", "b"))
	second := e.appendNames(t, id)[0]

	return []string{
		recordURI("notes", id),
		first.URI().String(),
		audit.URI().String(),
		recordURI("notes", id+"-b"),
		second.URI().String(),
	}
}

// requireSameEvents checks that got has the URIs of want in any order of the
// schemas, and in the order of want within each schema.
func requireSameEvents(t *testing.T, got []xdb.Event, want []string) {
	t.Helper()
	bySchema := func(uris []string) map[string][]string {
		out := map[string][]string{}
		for _, uri := range uris {
			u, err := xdb.ParseURI(uri)
			requireNoError(t, err, "ParseURI")
			out[u.Schema()] = append(out[u.Schema()], uri)
		}
		return out
	}

	gotURIs, wantURIs := bySchema(eventURIs(got)), bySchema(want)
	requireEqual(t, len(gotURIs), len(wantURIs), "schemas of the events %v", eventURIs(got))
	for schema, uris := range wantURIs {
		requireStrings(t, gotURIs[schema], uris, "events of %s", schema)
	}
}

func eventURIs(events []xdb.Event) []string {
	uris := make([]string, 0, len(events))
	for _, ev := range events {
		uris = append(uris, ev.URI().String())
	}
	return uris
}

// nextWritten returns the next event that is not a probe of [env.syncWatch].
func (w *watcher) nextWritten(t *testing.T) xdb.Event {
	t.Helper()
	for {
		ev := w.next(t)
		if ev.URI().ID() != "probe" {
			return ev
		}
	}
}

// collectWritten returns the next n events that are not probes.
func (w *watcher) collectWritten(t *testing.T, n int) []xdb.Event {
	t.Helper()
	out := make([]xdb.Event, 0, n)
	for len(out) < n {
		out = append(out, w.nextWritten(t))
	}
	return out
}

// requireQuiet fails the test when another event arrives soon.
func (w *watcher) requireQuiet(t *testing.T) {
	t.Helper()
	ev, ok := w.tryNext(t, 100*time.Millisecond)
	if ok {
		t.Fatalf("unexpected %s event of %s", ev.Op(), ev.URI())
	}
}

// watcher collects the events of one [xdb.Store.Watch] call on a goroutine.
type watcher struct {
	events  chan xdb.Event
	errs    chan error
	timeout time.Duration
}

// watch starts Watch(scope) and stops it when t ends.
func (e *env) watch(t *testing.T, scope string, opts ...xdb.WatchOption) *watcher {
	t.Helper()

	ctx, cancel := context.WithCancel(e.ctx)
	w := &watcher{
		events:  make(chan xdb.Event, 1024),
		errs:    make(chan error, 1),
		timeout: e.opts.WatchTimeout,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev, err := range e.store.Watch(ctx, scope, opts...) {
			if err != nil {
				if ctx.Err() == nil {
					w.errs <- err
				}
				return
			}
			select {
			case w.events <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()

	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(w.timeout):
			t.Errorf("Watch(%s) did not return within %v of its context being canceled", scope, w.timeout)
		}
	})
	return w
}

// next returns the next event, or fails the test on an error or timeout.
func (w *watcher) next(t *testing.T) xdb.Event {
	t.Helper()
	ev, ok := w.tryNext(t, w.timeout)
	if !ok {
		t.Fatalf("Watch: no event within %v", w.timeout)
	}
	return ev
}

// tryNext waits up to d for the next event.
func (w *watcher) tryNext(t *testing.T, d time.Duration) (xdb.Event, bool) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case ev := <-w.events:
		return ev, true
	case err := <-w.errs:
		t.Fatalf("Watch: %v", err)
	case <-timer.C:
	}
	return xdb.Event{}, false
}

// collect returns the next n events of record schema/id. It fails the test on
// any event outside schema.
func (w *watcher) collect(t *testing.T, schema, id string, n int) []xdb.Event {
	t.Helper()
	var out []xdb.Event
	for len(out) < n {
		ev := w.next(t)
		requireEqual(t, ev.URI().Schema(), schema, "%s event schema (URI %s)", ev.Op(), ev.URI())
		if ev.URI().ID() != id {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// syncWatch writes notes/probe until w sees an event, so later writes cannot
// race the start of the watch.
func (e *env) syncWatch(t *testing.T, w *watcher) {
	t.Helper()
	deadline := time.Now().Add(w.timeout)
	for i := 0; ; i++ {
		e.put(t, recordURI("notes", "probe"), xdb.Attr("title", fmt.Sprintf("probe %d", i)))

		ev, ok := w.tryNext(t, 100*time.Millisecond)
		if ok {
			requireEqual(t, ev.URI().ID(), "probe", "first watch event ID")
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Watch: no event for notes/probe within %v", w.timeout)
		}
	}
}

func eventOps(events []xdb.Event) []string {
	ops := make([]string, 0, len(events))
	for _, ev := range events {
		ops = append(ops, string(ev.Op()))
	}
	return ops
}
