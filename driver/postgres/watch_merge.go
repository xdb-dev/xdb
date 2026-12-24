package postgres

import (
	"context"
	"iter"
	"maps"
	"math"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// emptySnapshot is a pg_snapshot that sees no transaction.
const emptySnapshot = "1:1:"

// watchMerged streams the events and the log records of the namespace of
// scope over one connection, which waits as in [dialect.Watch].
func (s *Driver) watchMerged(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	return func(yield func(xdb.Event, error) bool) {
		err := s.runMergedWatch(ctx, scope, opts, yield)
		if err != nil && ctx.Err() == nil {
			yield(xdb.Event{}, err)
		}
	}
}

func (s *Driver) runMergedWatch(
	ctx context.Context,
	scope xdb.URI,
	opts xdb.WatchOptions,
	yield func(xdb.Event, error) bool,
) error {
	conn, err := s.d.listen(ctx, scope.NS())
	if err != nil {
		return err
	}
	defer closeConn(conn)

	inputs := &watchInputs{
		s:      s,
		conn:   conn,
		scope:  scope,
		filter: opts.Filter,
	}
	m, err := sqlstore.NewWatchMerge(ctx, inputs, opts.Since)
	if err != nil {
		return err
	}
	for {
		more, err := m.Drain(ctx, yield)
		if err != nil || !more {
			return err
		}
		if err := s.d.wait(ctx, conn); err != nil || ctx.Err() != nil {
			return err
		}
	}
}

// watchInputs is the [sqlstore.WatchInputs] of the namespace scope.
type watchInputs struct {
	s      *Driver
	conn   *pgx.Conn
	scope  xdb.URI
	filter *xdb.Filter
	sig    pgSchemaSig // of the schemas that logs comes from
	logs   map[string]xdb.URI
}

// Logs reads the catalog only when its signature changed.
func (w *watchInputs) Logs(ctx context.Context) ([]string, error) {
	sig, ok := w.s.readSchemaSig(ctx, w.conn)
	isCurrent := ok && w.logs != nil && sig == w.sig
	if !isCurrent {
		defs, _, err := w.s.readSchemas(ctx, w.conn, w.scope.NS())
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
	if name == sqlstore.EventsInput {
		return w.events().snapshot(ctx)
	}
	last, err := w.log(name).last(ctx)
	return strconv.FormatInt(last, 10), err
}

func (w *watchInputs) Open(name, cursor string) (sqlstore.WatchReader, error) {
	if name == sqlstore.EventsInput {
		return w.openEvents(cursor)
	}

	r := w.log(name)
	if cursor == "" {
		return r, nil
	}
	seq, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil || seq < 0 {
		return nil, invalidArgument(r.scope.String(), "invalid watch cursor %q: want a log seq", cursor)
	}
	r.cursor = seq
	return r, nil
}

func (w *watchInputs) openEvents(since string) (*eventReader, error) {
	r := &eventReader{
		w:  w.events(),
		lo: emptySnapshot,
	}
	if since == "" {
		return r, nil
	}
	c, err := parseCursor(since)
	if err != nil {
		return nil, err
	}
	r.lo = c.hi
	if c.lo != "" {
		r.rest = &c
	}
	return r, nil
}

func (w *watchInputs) events() *watcher {
	return &watcher{
		conn:   w.conn,
		scope:  w.scope,
		filter: w.filter,
	}
}

func (w *watchInputs) log(name string) *logWatch {
	return &logWatch{
		s:      w.s,
		conn:   w.conn,
		scope:  w.logs[name],
		filter: w.filter,
		maxSeq: math.MaxInt64,
	}
}

// eventReader reads the events that became visible after snapshot lo.
type eventReader struct {
	w    *watcher
	rest *cursor // the batch that the watch resumes in, or nil
	lo   string
}

// Next returns one batch of events, as a [cursor] defines it.
func (r *eventReader) Next(ctx context.Context) ([]xdb.Event, bool, error) {
	if r.rest != nil {
		c := *r.rest
		r.rest = nil
		events, err := r.w.read(ctx, c.lo, c.hi, c.seq)
		return events, true, err
	}

	hi, err := r.w.snapshot(ctx)
	if err != nil {
		return nil, false, err
	}
	events, err := r.w.read(ctx, r.lo, hi, 0)
	r.lo = hi
	return events, false, err
}
