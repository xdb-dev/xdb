package sqlite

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
// at the end of the log.
//
// A schema scope matches the events of that schema only ("notes/" never
// matches "notes_log/"), and a record scope matches one record exactly.
// An event that does not match [xdb.WatchOptions.Filter] is skipped, by the
// rules of [sqlstore.MatchEvent].
// The watch stops without an error when ctx ends or the driver closes.
func (d *dialect) Watch(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	return func(yield func(xdb.Event, error) bool) {
		w, err := d.startWatch(ctx, scope, opts)
		if err != nil {
			if ctx.Err() == nil {
				yield(xdb.Event{}, err)
			}
			return
		}
		defer w.close()

		err = w.run(ctx, yield)
		if err != nil && ctx.Err() == nil {
			yield(xdb.Event{}, err)
		}
	}
}

// querier is the query handle of a watch: a dedicated *sql.Conn for a file,
// or the *sql.DB of an in-memory database, which has one connection.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type watch struct {
	d      *dialect
	ns     string
	q      querier
	conn   *sql.Conn // nil for an in-memory database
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
		return nil, d.ClassifyError(err)
	}

	w := &watch{
		d:      d,
		ns:     scope.NS(),
		q:      db,
		match:  scopeMatcher(scope),
		filter: opts.Filter,
	}

	// PRAGMA data_version changes when another connection commits, so a
	// file watch keeps one connection and skips the query while it holds.
	if d.mode != modeMemory {
		conn, err := db.Conn(ctx)
		if err != nil {
			return nil, d.ClassifyError(err)
		}
		w.conn = conn
		w.q = conn
	}

	if hasCursor {
		w.cursor = cursor
		return w, nil
	}

	var last int64
	err = w.q.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM "+sqlstore.EventsTable).Scan(&last)
	if err != nil {
		w.close()
		return nil, d.ClassifyError(err)
	}
	w.cursor = last
	return w, nil
}

func (w *watch) close() {
	if w.conn != nil {
		_ = w.conn.Close()
	}
}

// run polls the event log until ctx ends, the driver closes, or yield stops.
func (w *watch) run(ctx context.Context, yield func(xdb.Event, error) bool) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	version := int64(-1)
	for {
		changed := true
		if w.conn != nil {
			v, err := w.dataVersion(ctx)
			if err != nil {
				return err
			}
			changed = v != version
			version = v
		}

		if changed {
			more, err := w.drain(ctx, yield)
			if err != nil || !more {
				return err
			}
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

func (w *watch) dataVersion(ctx context.Context) (int64, error) {
	var v int64
	err := w.q.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v)
	return v, w.d.ClassifyError(err)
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
// returns the events in scope that match the filter and the number of rows read. It closes the
// rows before the caller yields, so a slow consumer holds no connection.
func (w *watch) fetch(ctx context.Context) ([]xdb.Event, int, error) {
	query := "SELECT seq, op, uri, version, data, ts FROM " + sqlstore.EventsTable +
		" WHERE seq > ?1 ORDER BY seq LIMIT " + strconv.Itoa(watchBatch)

	rows, err := w.q.QueryContext(ctx, query, w.cursor)
	if err != nil {
		return nil, 0, w.d.ClassifyError(err)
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
			ts      string
		)
		if err := rows.Scan(&seq, &op, &uri, &version, &data, &ts); err != nil {
			return nil, 0, w.d.ClassifyError(err)
		}
		n++
		w.cursor = seq

		if !w.match(uri) {
			continue
		}
		ev, err := w.event(seq, op, uri, version.Int64, data, ts)
		if err != nil {
			return nil, 0, err
		}
		matched, err := sqlstore.MatchEvent(w.filter, ev)
		if err != nil {
			return nil, 0, err
		}
		if matched {
			events = append(events, ev)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, w.d.ClassifyError(err)
	}
	return events, n, nil
}

func (w *watch) event(seq int64, op, uri string, version int64, data sql.NullString, ts string) (xdb.Event, error) {
	schema, id, _ := strings.Cut(uri, "/")
	u, err := xdb.NewURI(w.ns, schema, id)
	if err != nil {
		return xdb.Event{}, err
	}

	tv, err := decodeTime(ts)
	if err != nil {
		return xdb.Event{}, err
	}
	t, err := tv.AsTime()
	if err != nil {
		return xdb.Event{}, err
	}

	var payload json.RawMessage
	if data.Valid {
		payload = json.RawMessage(data.String)
	}

	cursor := strconv.FormatInt(seq, 10)
	return xdb.NewEvent(cursor, xdb.EventOp(op), u, version, payload, t), nil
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
			Message: "sqlite: invalid watch cursor " + strconv.Quote(since) + ": want an event seq",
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
