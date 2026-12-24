package xdb

import (
	"encoding/json"
	"time"
)

// EventOp identifies the mutation that produced a watch [Event].
type EventOp string

const (
	EventPut    EventOp = "put"
	EventPatch  EventOp = "patch"
	EventDelete EventOp = "delete"
	EventLink   EventOp = "link"
	EventUnlink EventOp = "unlink"
	EventAppend EventOp = "append" // a new [ModeLog] record
)

// Event is an immutable change emitted by [Store.Watch].
// Cursor is an opaque, stateless resume token (monotonic seq on SQLite,
// pg_snapshot on Postgres) that can be passed via [Since].
type Event struct {
	cursor  string
	op      EventOp
	uri     URI
	version int64
	data    string // immutable copy of JSON payload
	ts      time.Time
}

func (e Event) Cursor() string        { return e.cursor }
func (e Event) Op() EventOp           { return e.op }
func (e Event) URI() URI              { return e.uri }
func (e Event) Version() int64        { return e.version }
func (e Event) Data() json.RawMessage { return json.RawMessage(e.data) }
func (e Event) Time() time.Time       { return e.ts }

// NewEvent constructs an immutable [Event]. Drivers call it when they read the
// event log. NewEvent copies data, so later changes to the caller's slice do
// not change the event.
func NewEvent(
	cursor string,
	op EventOp,
	uri URI,
	version int64,
	data json.RawMessage,
	ts time.Time,
) Event {
	return Event{
		cursor:  cursor,
		op:      op,
		uri:     uri,
		version: version,
		data:    string(data),
		ts:      ts,
	}
}

// eventJSON is the NDJSON wire form of an [Event].
type eventJSON struct {
	Cursor  string          `json:"cursor"`
	Op      EventOp         `json:"op"`
	URI     string          `json:"uri"`
	Version int64           `json:"version,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	TS      string          `json:"ts"`
}

// MarshalJSON encodes e for NDJSON CLI streaming. It omits a zero version and
// empty data, and writes the timestamp in UTC as RFC 3339 with nanoseconds.
func (e Event) MarshalJSON() ([]byte, error) {
	out := eventJSON{
		Cursor:  e.cursor,
		Op:      e.op,
		URI:     e.uri.String(),
		Version: e.version,
		Data:    json.RawMessage(e.data),
		TS:      e.ts.UTC().Format(time.RFC3339Nano),
	}
	return json.Marshal(out)
}

// WatchOptions holds resolved options for [Store.Watch].
//
// Drivers receive only the resolved Filter, and yield only the events that
// match it. See [Store.Watch] for how a filter reads an event.
type WatchOptions struct {
	Since  string
	Filter *Filter

	// IncludeLogs adds the records of every [ModeLog] schema of the namespace.
	// [Store] sets it only for a namespace scope.
	IncludeLogs bool

	rawFilters []json.RawMessage
}

// WatchOption configures [Store.Watch].
type WatchOption interface {
	applyWatch(*WatchOptions)
}

// Since is a [WatchOption] that resumes watching after an opaque [Event.Cursor]
// without requiring server-side consumer state.
type Since string

func (s Since) applyWatch(w *WatchOptions) { w.Since = string(s) }

// IncludeLogsFlag adds the logs of a namespace to [Store.Watch].
type IncludeLogsFlag struct{}

func (IncludeLogsFlag) applyWatch(w *WatchOptions) { w.IncludeLogs = true }

// IncludeLogs is a [WatchOption] that adds the records of every [ModeLog]
// schema to the watch of a namespace. It has no effect on a schema or record
// scope.
//
// The cursors of such a watch hold one position for the event log and one for
// each log, so they resume only a watch with IncludeLogs. The cursor "0"
// replays everything from the start.
var IncludeLogs IncludeLogsFlag

var (
	_ json.Marshaler = Event{}
	_ WatchOption    = Since("")
	_ WatchOption    = IncludeLogs
)
