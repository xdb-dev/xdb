package sqlstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"iter"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/xdb-dev/xdb"
)

// EventsInput is the name of the _xdb_events input of a [WatchMerge], and its
// key in a merged cursor. A schema name never starts with "_".
const EventsInput = "_e"

// WatchReader reads one input of a [WatchMerge] in cursor order.
type WatchReader interface {
	// Next returns the matching events after those of the last call. When more
	// is true, the next call can return events without a wait.
	Next(ctx context.Context) (events []xdb.Event, more bool, err error)
}

// WatchInputs opens the inputs of a [WatchMerge]: [EventsInput], and one input
// for each log of a namespace, with the name of its schema.
//
// Errors of a log that no longer exists match [xdb.ErrNotFound] or
// [xdb.ErrSchemaViolation].
type WatchInputs interface {
	// Logs returns the names of the logs that exist now.
	Logs(ctx context.Context) ([]string, error)

	// End returns the cursor after the last event of the input name.
	End(ctx context.Context, name string) (string, error)

	// Open returns a reader of the events of name after cursor. An empty
	// cursor reads from the start.
	Open(name, cursor string) (WatchReader, error)
}

// WatchMerge merges _xdb_events and the logs of a namespace into one stream
// for [xdb.IncludeLogs]. It keeps the order of each input, and orders the
// events that are ready at the same time by their timestamps.
//
// The cursor of a merged event holds the position of every input. An input
// with no position starts at its beginning, because a log that a cursor does
// not name was created after it.
type WatchMerge struct {
	inputs WatchInputs
	open   []*mergeInput
}

// mergeInput is one open input. cursor is that of its last yielded event.
type mergeInput struct {
	name   string
	reader WatchReader
	cursor string
	events []xdb.Event // read, not yielded
	more   bool
}

// NewWatchMerge opens the inputs at the positions of the merged cursor since,
// or at their ends when since is empty. The cursor "0" replays every input.
// A malformed cursor returns an error that matches [xdb.ErrInvalidArgument].
func NewWatchMerge(ctx context.Context, inputs WatchInputs, since string) (*WatchMerge, error) {
	positions, err := parseMergedCursor(since)
	if err != nil {
		return nil, err
	}
	logs, err := inputs.Logs(ctx)
	if err != nil {
		return nil, err
	}

	m := &WatchMerge{inputs: inputs}
	for _, name := range append([]string{EventsInput}, logs...) {
		cursor := positions[name]
		if since == "" {
			cursor, err = inputs.End(ctx, name)
			if name != EventsInput && isLogGone(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		if err := m.add(name, cursor); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *WatchMerge) add(name, cursor string) error {
	reader, err := m.inputs.Open(name, cursor)
	if err != nil {
		return err
	}
	in := &mergeInput{
		name:   name,
		reader: reader,
		cursor: cursor,
	}
	m.open = append(m.open, in)
	return nil
}

// Drain yields every event that is ready. It reports false when yield stops
// the watch.
func (m *WatchMerge) Drain(ctx context.Context, yield func(xdb.Event, error) bool) (bool, error) {
	if err := m.syncLogs(ctx); err != nil {
		return false, err
	}
	for _, in := range m.open {
		in.more = true
	}

	for {
		if err := m.fill(ctx); err != nil {
			return false, err
		}
		in := m.oldest()
		if in == nil {
			return true, nil
		}

		ev := in.events[0]
		in.events = in.events[1:]
		in.cursor = ev.Cursor()
		cursor, err := m.cursor()
		if err != nil {
			return false, err
		}
		merged := xdb.NewEvent(cursor, ev.Op(), ev.URI(), ev.Version(), ev.Data(), ev.Time())
		if !yield(merged, nil) {
			return false, nil
		}
	}
}

// syncLogs closes the inputs of dropped logs, and opens new logs at their
// start.
func (m *WatchMerge) syncLogs(ctx context.Context) error {
	logs, err := m.inputs.Logs(ctx)
	if err != nil {
		return err
	}
	m.open = slices.DeleteFunc(m.open, func(in *mergeInput) bool {
		return in.name != EventsInput && !slices.Contains(logs, in.name)
	})

	for _, name := range logs {
		isOpen := slices.ContainsFunc(m.open, func(in *mergeInput) bool { return in.name == name })
		if isOpen {
			continue
		}
		if err := m.add(name, ""); err != nil {
			return err
		}
	}
	return nil
}

// fill reads until each input has an event or no more to read. It closes the
// input of a log that was dropped in the meantime.
func (m *WatchMerge) fill(ctx context.Context) error {
	gone := map[string]bool{}
	for _, in := range m.open {
		for len(in.events) == 0 && in.more {
			var err error
			in.events, in.more, err = in.reader.Next(ctx)
			if in.name != EventsInput && isLogGone(err) {
				gone[in.name] = true
				break
			}
			if err != nil {
				return err
			}
		}
	}
	m.open = slices.DeleteFunc(m.open, func(in *mergeInput) bool { return gone[in.name] })
	return nil
}

// oldest returns the input with the oldest next event, or nil for none.
func (m *WatchMerge) oldest() *mergeInput {
	var first *mergeInput
	for _, in := range m.open {
		if len(in.events) == 0 {
			continue
		}
		if first == nil || in.events[0].Time().Before(first.events[0].Time()) {
			first = in
		}
	}
	return first
}

// cursor returns the merged cursor of the last yielded event.
func (m *WatchMerge) cursor() (string, error) {
	positions := map[string]string{}
	for _, in := range m.open {
		if in.cursor != "" {
			positions[in.name] = in.cursor
		}
	}
	raw, err := json.Marshal(positions)
	return base64.RawURLEncoding.EncodeToString(raw), err
}

// parseMergedCursor returns the position of each input in cursor s.
func parseMergedCursor(s string) (map[string]string, error) {
	if s == "" || s == "0" {
		return nil, nil
	}

	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, invalidArgument("", "invalid watch cursor %q: want a cursor of a watch with logs", s)
	}
	var positions map[string]string
	if err := json.Unmarshal(raw, &positions); err != nil || len(positions) == 0 {
		return nil, invalidArgument("", "invalid watch cursor %q: want a cursor of a watch with logs", s)
	}
	return positions, nil
}

func isLogGone(err error) bool {
	return errors.Is(err, xdb.ErrNotFound) || errors.Is(err, xdb.ErrSchemaViolation)
}

// watchMerged streams the events and the log records of namespace ns.
func (s *Store) watchMerged(ctx context.Context, ns, since string, filter *xdb.Filter) iter.Seq2[xdb.Event, error] {
	return s.watchSeq(ctx, func(yield func(xdb.Event, error) bool) error {
		inputs := &watchInputs{
			s:      s,
			ns:     ns,
			filter: filter,
		}
		m, err := NewWatchMerge(ctx, inputs, since)
		if err != nil {
			return err
		}
		return s.poll(ctx, func() (bool, error) { return m.Drain(ctx, yield) })
	})
}

// watchSeq returns the events of run, and its error unless ctx ended or s
// closed.
func (s *Store) watchSeq(ctx context.Context, run func(yield func(xdb.Event, error) bool) error) iter.Seq2[xdb.Event, error] {
	return func(yield func(xdb.Event, error) bool) {
		err := run(yield)
		stopped := ctx.Err() != nil || s.isClosed()
		if err != nil && !stopped {
			yield(xdb.Event{}, err)
		}
	}
}

// poll calls drain at each [logPollInterval] until it reports false, ctx ends,
// or s closes.
func (s *Store) poll(ctx context.Context, drain func() (bool, error)) error {
	ticker := time.NewTicker(logPollInterval)
	defer ticker.Stop()
	for {
		more, err := drain()
		if err != nil || !more {
			return err
		}

		select {
		case <-ctx.Done():
			return nil
		case <-s.closed.done:
			return nil
		case <-ticker.C:
		}
	}
}

// watchInputs is the [WatchInputs] of namespace ns.
type watchInputs struct {
	s      *Store
	ns     string
	filter *xdb.Filter
	sig    schemaSig // of the schemas that logs comes from
	logs   map[string]xdb.URI
}

// Logs reads the catalog only when its signature changed.
func (w *watchInputs) Logs(ctx context.Context) ([]string, error) {
	q, err := w.s.conn(ctx, w.ns)
	if err != nil {
		return nil, err
	}

	sig, ok := w.s.readSchemaSig(ctx, q)
	isCurrent := ok && w.logs != nil && sig == w.sig
	if !isCurrent {
		defs, _, err := w.s.readSchemas(ctx, q, w.ns)
		if err != nil {
			return nil, err
		}
		w.sig = sig
		w.logs = map[string]xdb.URI{}
		for _, def := range defs {
			if def.Mode() == xdb.ModeLog {
				w.logs[def.URI().Schema()] = def.URI()
			}
		}
	}
	return slices.Sorted(maps.Keys(w.logs)), nil
}

func (w *watchInputs) End(ctx context.Context, name string) (string, error) {
	q, err := w.s.conn(ctx, w.ns)
	if err != nil {
		return "", err
	}

	if name != EventsInput {
		next, seqErr := w.s.nextSeq(ctx, q, name)
		return strconv.FormatInt(next-1, 10), seqErr
	}
	var raw any
	err = q.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM "+EventsTable).Scan(&raw)
	if err != nil {
		return "", w.s.classify(err)
	}
	last, err := w.s.decodeInt(raw)
	return strconv.FormatInt(last, 10), err
}

func (w *watchInputs) Open(name, cursor string) (WatchReader, error) {
	seq, err := parseSeqCursor(cursor)
	if err != nil {
		return nil, err
	}
	if name == EventsInput {
		return &eventReader{
			s:      w.s,
			ns:     w.ns,
			filter: w.filter,
			cursor: seq,
		}, nil
	}
	return &logWatch{
		s:      w.s,
		scope:  w.logs[name],
		bounds: allRecords(),
		filter: w.filter,
		cursor: seq,
	}, nil
}

func parseSeqCursor(cursor string) (int64, error) {
	if cursor == "" {
		return 0, nil
	}
	seq, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil || seq < 0 {
		return 0, invalidArgument("", "invalid watch cursor %q: want a seq", cursor)
	}
	return seq, nil
}

// eventReader reads _xdb_events of namespace ns in seq order.
type eventReader struct {
	s      *Store
	ns     string
	filter *xdb.Filter
	cursor int64
}

// Next closes its rows before it returns, so a slow consumer holds no
// connection.
func (r *eventReader) Next(ctx context.Context) ([]xdb.Event, bool, error) {
	q, err := r.s.conn(ctx, r.ns)
	if err != nil {
		return nil, false, err
	}
	b := newBuilder(r.s.dialect)
	query := "SELECT seq, op, uri, version, data, ts FROM " + EventsTable +
		" WHERE seq > " + b.bind(r.cursor) + " ORDER BY seq LIMIT " + strconv.Itoa(logWatchBatch)

	rows, err := q.QueryContext(ctx, query, b.args...)
	if err != nil {
		return nil, false, r.s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var events []xdb.Event
	n := 0
	for rows.Next() {
		n++
		ev, err := r.scan(rows)
		if err != nil {
			return nil, false, err
		}
		matched, err := MatchEvent(r.filter, ev)
		if err != nil {
			return nil, false, err
		}
		if matched {
			events = append(events, ev)
		}
	}
	return events, n == logWatchBatch, r.s.classify(rows.Err())
}

func (r *eventReader) scan(rows *sql.Rows) (xdb.Event, error) {
	var (
		op, uri string
		version sql.NullInt64
		data    sql.NullString
		ts      any
	)
	if err := rows.Scan(&r.cursor, &op, &uri, &version, &data, &ts); err != nil {
		return xdb.Event{}, r.s.classify(err)
	}

	u, err := parseEventURI(r.ns, uri)
	if err != nil {
		return xdb.Event{}, err
	}
	at, err := r.s.decodeTime(ts)
	if err != nil {
		return xdb.Event{}, err
	}
	var payload json.RawMessage
	if data.Valid {
		payload = json.RawMessage(data.String)
	}
	cursor := strconv.FormatInt(r.cursor, 10)
	return xdb.NewEvent(cursor, xdb.EventOp(op), u, version.Int64, payload, at), nil
}
