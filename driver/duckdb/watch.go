package duckdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"strconv"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

const (
	// pollInterval is the wait between two checks of the event log.
	pollInterval = 25 * time.Millisecond

	// watchBatch is the most events read by one query.
	watchBatch = 256
)

// Watch streams the events of the namespace of scope from _xdb_events. The
// cursor of an event is its seq. [xdb.WatchOptions.Since] resumes after a
// cursor and replays the events written since; without it the watch starts
// at the end of the log. Writers run one at a time, so seq order is commit
// order and a cursor skips no event.
//
// A schema scope matches the events of that schema only ("notes/" never
// matches "notes_log/"), and a record scope matches one record exactly.
// An event that does not match [xdb.WatchOptions.Filter] is skipped, by the
// rules of [sqlstore.MatchEvent].
// The watch stops without an error when ctx ends or the driver closes.
func (d *dialect) Watch(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	return func(yield func(xdb.Event, error) bool) {
		w, err := d.startWatch(ctx, scope, opts)
		if err == nil {
			err = w.run(ctx, yield)
		}
		if err != nil && ctx.Err() == nil {
			yield(xdb.Event{}, d.ClassifyError(err))
		}
	}
}

type watch struct {
	d      *dialect
	ns     string
	db     *sql.DB
	match  func(uri string) bool
	filter *xdb.Filter
	cursor int64
}

func (d *dialect) startWatch(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) (*watch, error) {
	cursor, hasCursor, err := parseCursor(opts.Since)
	if err != nil {
		return nil, err
	}

	db, err := d.DB(ctx, scope.NS())
	if err != nil {
		return nil, err
	}
	if err := d.InitNamespace(ctx, db); err != nil {
		return nil, err
	}

	if !hasCursor {
		const query = "SELECT COALESCE(MAX(seq), 0) FROM " + sqlstore.EventsTable
		if err := db.QueryRowContext(ctx, query).Scan(&cursor); err != nil {
			return nil, err
		}
	}
	return &watch{
		d:      d,
		ns:     scope.NS(),
		db:     db,
		match:  scopeMatcher(scope),
		filter: opts.Filter,
		cursor: cursor,
	}, nil
}

// run polls the event log until ctx ends, the driver closes, or yield stops.
func (w *watch) run(ctx context.Context, yield func(xdb.Event, error) bool) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		more, err := w.drain(ctx, yield)
		if err != nil {
			select {
			case <-w.d.done:
				return nil
			default:
				return err
			}
		}
		if !more {
			return nil
		}

		select {
		case <-ctx.Done():
			return nil
		case <-w.d.done:
			return nil
		case <-ticker.C:
		}
	}
}

// drain yields every event after the cursor. It reports false when yield
// stops the watch.
func (w *watch) drain(ctx context.Context, yield func(xdb.Event, error) bool) (bool, error) {
	for {
		events, n, err := w.fetch(ctx)
		if err != nil {
			return false, err
		}
		for _, ev := range events {
			if !yield(ev, nil) {
				return false, nil
			}
		}
		if n < watchBatch {
			return true, nil
		}
	}
}

// fetch reads the next batch of the log, advances the cursor past it, and
// returns the events in scope that match the filter and the number of rows
// read. It closes the rows before the caller yields, so a slow consumer holds
// no connection.
func (w *watch) fetch(ctx context.Context) ([]xdb.Event, int, error) {
	const query = "SELECT seq, op, uri, version, data, ts FROM _xdb_events" +
		" WHERE seq > $1 ORDER BY seq LIMIT $2"

	rows, err := w.db.QueryContext(ctx, query, w.cursor, watchBatch)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var events []xdb.Event
	n := 0
	for rows.Next() {
		var (
			seq     int64
			op      string
			uri     string
			version sql.NullInt64
			data    sql.NullString
			ts      time.Time
		)
		if err := rows.Scan(&seq, &op, &uri, &version, &data, &ts); err != nil {
			return nil, 0, err
		}
		n++
		w.cursor = seq

		if !w.match(uri) {
			continue
		}
		schema, id, _ := strings.Cut(uri, "/")
		u, err := xdb.NewURI(w.ns, schema, id)
		if err != nil {
			return nil, 0, err
		}
		var payload json.RawMessage
		if data.Valid {
			payload = json.RawMessage(data.String)
		}
		cursor := strconv.FormatInt(seq, 10)
		ev := xdb.NewEvent(cursor, xdb.EventOp(op), u, version.Int64, payload, ts.UTC())
		matched, err := sqlstore.MatchEvent(w.filter, ev)
		if err != nil {
			return nil, 0, err
		}
		if matched {
			events = append(events, ev)
		}
	}
	return events, n, rows.Err()
}

// parseCursor parses an [xdb.Since] cursor. An empty cursor means none.
func parseCursor(since string) (int64, bool, error) {
	if since == "" {
		return 0, false, nil
	}

	seq, err := strconv.ParseInt(since, 10, 64)
	if err != nil || seq < 0 {
		return 0, false, &xdb.Error{
			Code:    xdb.CodeInvalidArgument,
			Message: "duckdb: invalid watch cursor " + strconv.Quote(since) + ": want an event seq",
			Err:     errors.Join(xdb.ErrInvalidArgument, err),
		}
	}
	return seq, true, nil
}

// scopeMatcher returns the test of the uri column ("schema/id") against
// scope. A namespace scope matches every event.
func scopeMatcher(scope xdb.URI) func(uri string) bool {
	switch scope.Depth() {
	case 3:
		want := scope.Schema() + "/" + scope.ID()
		return func(uri string) bool { return uri == want }
	case 2:
		prefix := scope.Schema() + "/"
		return func(uri string) bool { return strings.HasPrefix(uri, prefix) }
	default:
		return func(string) bool { return true }
	}
}
