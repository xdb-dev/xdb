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
