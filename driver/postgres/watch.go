package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// closeTimeout bounds the close of the watch connection.
const closeTimeout = 5 * time.Second

// A cursor is the position of one event: the batch of events whose
// transactions became visible between snapshots lo and hi, and the seq of the
// event in that batch. Its text is "lo/hi/seq", with each snapshot in the
// pg_snapshot text form "xmin:xmax:xip,...". A bare snapshot "hi" is also a
// cursor: it resumes after every transaction visible in hi.
//
// Resuming from (lo, hi, seq) yields the rest of the batch (seq above the
// cursor), then every transaction that became visible after hi. So the
// resume is exact even when transactions commit out of seq order.
type cursor struct {
	lo  string
	hi  string
	seq int64
}

// String returns the cursor text.
func (c cursor) String() string {
	if c.lo == "" && c.seq == 0 {
		return c.hi
	}
	return c.lo + "/" + c.hi + "/" + strconv.FormatInt(c.seq, 10)
}

// snapshotText matches the text form of a pg_snapshot.
var snapshotText = regexp.MustCompile(`^[0-9]+:[0-9]+:([0-9]+(,[0-9]+)*)?$`)

// parseCursor parses the text of a cursor. Errors match
// [xdb.ErrInvalidArgument].
func parseCursor(s string) (cursor, error) {
	bad := invalidArg("invalid watch cursor %q", s)

	parts := strings.Split(s, "/")
	switch len(parts) {
	case 1:
		if !snapshotText.MatchString(s) {
			return cursor{}, bad
		}
		return cursor{hi: s}, nil
	case 3:
		lo, hi := parts[0], parts[1]
		if !snapshotText.MatchString(lo) || !snapshotText.MatchString(hi) {
			return cursor{}, bad
		}
		seq, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || seq < 0 {
			return cursor{}, bad
		}
		return cursor{lo: lo, hi: hi, seq: seq}, nil
	default:
		return cursor{}, bad
	}
}

// Watch streams the events of scope from the _xdb_events table of its
// namespace database. It holds one dedicated connection that runs LISTEN
// xdb_changes and polls every [WatchPollInterval] as a fallback. With
// opts.Since it first replays the events after that cursor. It skips the
// events that do not match opts.Filter, by the rules of
// [sqlstore.MatchEvent]. Watch ends
// without an error when ctx ends.
func (d *dialect) Watch(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	return func(yield func(xdb.Event, error) bool) {
		err := d.watch(ctx, scope, opts, yield)
		if err != nil && ctx.Err() == nil {
			yield(xdb.Event{}, err)
		}
	}
}

func (d *dialect) watch(
	ctx context.Context,
	scope xdb.URI,
	opts xdb.WatchOptions,
	yield func(xdb.Event, error) bool,
) error {
	var since *cursor
	if opts.Since != "" {
		c, err := parseCursor(opts.Since)
		if err != nil {
			return err
		}
		since = &c
	}

	conn, err := d.listen(ctx, scope.NS())
	if err != nil {
		return err
	}
	defer closeConn(conn)

	w := &watcher{
		conn:   conn,
		scope:  scope,
		filter: opts.Filter,
		yield:  yield,
	}

	lo, err := w.snapshot(ctx)
	if err != nil {
		return err
	}
	if since != nil {
		more, err := w.resume(ctx, *since, lo)
		if err != nil || !more {
			return err
		}
	}

	for {
		if err := d.wait(ctx, conn); err != nil || ctx.Err() != nil {
			return err
		}

		hi, err := w.snapshot(ctx)
		if err != nil {
			return err
		}
		more, err := w.emit(ctx, lo, hi, 0)
		if err != nil || !more {
			return err
		}
		lo = hi
	}
}

// wait returns after a notification on conn, or after the poll interval.
func (d *dialect) wait(ctx context.Context, conn *pgx.Conn) error {
	waitCtx, cancel := context.WithTimeout(ctx, d.pollInterval())
	defer cancel()

	_, err := conn.WaitForNotification(waitCtx)
	timedOut := errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err)
	if err == nil || timedOut || ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("postgres: watch: %w", err)
}

func closeConn(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_ = conn.Close(ctx)
}

func (d *dialect) pollInterval() time.Duration {
	if d.opts.PollInterval <= 0 {
		return defaultPollInterval
	}
	return d.opts.PollInterval
}

// listen opens a dedicated connection to the database of namespace ns, after
// making sure that its event log exists, and runs LISTEN on it.
func (d *dialect) listen(ctx context.Context, ns string) (*pgx.Conn, error) {
	pool, err := d.DB(ctx, ns)
	if err != nil {
		return nil, err
	}
	if err := d.InitNamespace(ctx, pool); err != nil {
		return nil, err
	}

	name, err := d.database(ns)
	if err != nil {
		return nil, err
	}

	// A wait that times out sets a read deadline instead of sending a
	// cancel request, which could cancel the next query of this connection.
	cfg := d.config(name)
	cfg.BuildContextWatcherHandler = func(pgConn *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.DeadlineContextWatcherHandler{Conn: pgConn.Conn()}
	}

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: watch: connect to %s: %w", name, err)
	}
	if _, err := conn.Exec(ctx, "LISTEN "+notifyChannel); err != nil {
		_ = conn.Close(context.Background())
		return nil, fmt.Errorf("postgres: watch: %w", err)
	}
	return conn, nil
}

// watcher reads batches of events for one Watch call.
type watcher struct {
	conn   *pgx.Conn
	scope  xdb.URI
	filter *xdb.Filter
	yield  func(xdb.Event, error) bool
}

func (w *watcher) snapshot(ctx context.Context) (string, error) {
	var snap string
	err := w.conn.QueryRow(ctx, "SELECT pg_current_snapshot()::text").Scan(&snap)
	if err != nil {
		return "", fmt.Errorf("postgres: watch: %w", err)
	}
	return snap, nil
}

// resume yields the events after cursor c up to snapshot now. It reports
// false when the consumer stopped.
func (w *watcher) resume(ctx context.Context, c cursor, now string) (bool, error) {
	if c.lo != "" {
		more, err := w.emit(ctx, c.lo, c.hi, c.seq)
		if err != nil || !more {
			return more, err
		}
	}
	return w.emit(ctx, c.hi, now, 0)
}

// emit yields the matching events of scope whose transactions are visible in hi and
// not in lo, with seq above after, in seq order. It reports false when the
// consumer stopped.
func (w *watcher) emit(ctx context.Context, lo, hi string, after int64) (bool, error) {
	events, err := w.read(ctx, lo, hi, after)
	if err != nil {
		return false, err
	}
	for _, ev := range events {
		if !w.yield(ev, nil) {
			return false, nil
		}
	}
	return true, nil
}

func (w *watcher) read(ctx context.Context, lo, hi string, after int64) ([]xdb.Event, error) {
	filter, filterArgs := scopeFilter(w.scope, 4)
	query := "SELECT seq, op, uri, version, data, ts FROM " + sqlstore.EventsTable +
		" WHERE pg_visible_in_snapshot(txid, $1::text::pg_snapshot)" +
		" AND NOT pg_visible_in_snapshot(txid, $2::text::pg_snapshot)" +
		" AND seq > $3" + filter +
		" ORDER BY seq"
	args := append([]any{hi, lo, after}, filterArgs...)

	rows, err := w.conn.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("postgres: watch: %w", err)
	}
	defer rows.Close()

	var events []xdb.Event
	for rows.Next() {
		var (
			seq     int64
			op      string
			uri     string
			version *int64
			data    []byte
			ts      time.Time
		)
		if err := rows.Scan(&seq, &op, &uri, &version, &data, &ts); err != nil {
			return nil, fmt.Errorf("postgres: watch: %w", err)
		}

		u, err := eventURI(w.scope, uri)
		if err != nil {
			return nil, err
		}
		var ver int64
		if version != nil {
			ver = *version
		}
		pos := cursor{
			lo:  lo,
			hi:  hi,
			seq: seq,
		}
		ev := xdb.NewEvent(
			pos.String(),
			xdb.EventOp(op),
			u,
			ver,
			json.RawMessage(data),
			ts.UTC(),
		)
		matched, err := sqlstore.MatchEvent(w.filter, ev)
		if err != nil {
			return nil, fmt.Errorf("postgres: watch: %w", err)
		}
		if matched {
			events = append(events, ev)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: watch: %w", err)
	}
	return events, nil
}

// scopeFilter returns the condition on the uri column ("schema/id") for
// scope, with parameters from $n. A namespace scope needs none.
func scopeFilter(scope xdb.URI, n int) (string, []any) {
	param := "$" + strconv.Itoa(n) + "::text"
	switch {
	case scope.ID() != "":
		return " AND uri = " + param, []any{scope.Schema() + "/" + scope.ID()}
	case scope.Schema() != "":
		return " AND left(uri, length(" + param + ")) = " + param, []any{scope.Schema() + "/"}
	default:
		return "", nil
	}
}

// eventURI returns the record URI of the uri column raw in the namespace of
// scope.
func eventURI(scope xdb.URI, raw string) (xdb.URI, error) {
	schema, id, ok := strings.Cut(raw, "/")
	if !ok {
		return xdb.URI{}, fmt.Errorf("postgres: watch: invalid event uri %q", raw)
	}
	return xdb.NewURI(scope.NS(), schema, id)
}
