package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// Each write sends one [pgx.Batch] in its transaction: the mutation, the
// _xdb_events row, the prune of expired events ([EventTTL]), and
// pg_notify, which Postgres delivers when the transaction commits. Postgres
// folds the same notification of one transaction into one, so a [Driver.Tx]
// with many writes notifies once.
//
// When the event needs the version that the mutation returns, or must exist
// only when the mutation matched a row, the mutation is a data-modifying CTE
// "w" and the event INSERT reads from it:
//
//	WITH w AS (UPDATE ... RETURNING _version, _updated),
//	e AS (INSERT INTO _xdb_events ... SELECT ... FROM w)
//	SELECT _version, _updated FROM w
//
// So a conditional write that matches no row writes no event, even inside a
// [Driver.Tx] whose caller goes on after the error.

// notifySQL queues a notification on the xdb_changes channel.
const notifySQL = "SELECT pg_notify('" + notifyChannel + "', '')"

// pruneSQL deletes the events older than $1.
const pruneSQL = "DELETE FROM " + sqlstore.EventsTable + " WHERE ts < $1"

// sendWrite queues the prune of expired events and pg_notify after the
// statements of b, sends b on tx as one batch, and runs the result callbacks
// of its statements in order.
func (s *Driver) sendWrite(ctx context.Context, tx pgx.Tx, b *pgx.Batch) error {
	if s.d.opts.EventTTL > 0 {
		cutoff := s.now().Add(-s.d.opts.EventTTL)
		b.Queue(pruneSQL, cutoff)
	}
	b.Queue(notifySQL)
	return s.sendBatch(ctx, tx, b)
}

// sendBatch sends b on q and runs the result callbacks of its statements.
func (s *Driver) sendBatch(ctx context.Context, q querier, b *pgx.Batch) error {
	return s.classify(q.SendBatch(ctx, b).Close())
}

// eventValues returns the INSERT of one event with its values bound on b.
// A zero version and nil data are NULL.
func eventValues(b *builder, op xdb.EventOp, uri xdb.URI, version int64, data json.RawMessage, ts time.Time) string {
	var ver any
	if version > 0 {
		ver = version
	}
	return "INSERT INTO " + sqlstore.EventsTable + " (op, uri, version, data, ts) VALUES (" +
		b.binds(string(op), eventKey(uri), ver, jsonArg(data), ts) + ")"
}

// eventFrom returns the INSERT of one event that reads from the CTE w:
// version is "w._version" or "NULL", and source is "FROM w" for one event
// per row of w, or "WHERE EXISTS (SELECT 1 FROM w)" for one event when w
// has rows.
func eventFrom(b *builder, op xdb.EventOp, uri xdb.URI, version string, data json.RawMessage, ts time.Time, source string) string {
	return "INSERT INTO " + sqlstore.EventsTable + " (op, uri, version, data, ts)" +
		" SELECT " + b.bind(string(op)) + "::text, " +
		b.bind(eventKey(uri)) + "::text, " +
		version + "::bigint, " +
		b.bind(jsonArg(data)) + "::jsonb, " +
		b.bind(ts) + "::timestamptz " +
		source
}

// withEvent returns the statement that runs mutation as the CTE w, appends
// event, and selects result from w.
func withEvent(mutation, event, result string) string {
	return "WITH w AS (" + mutation + "), e AS (" + event + ") " + result
}

// eventKey returns the uri column of an event: "schema/id", without the
// namespace, because each namespace has its own _xdb_events table.
func eventKey(u xdb.URI) string {
	return u.Schema() + "/" + u.ID()
}

// execPipeline runs stmts in order on tx in one round trip.
//
// Each statement runs as an unnamed statement, so Postgres parses it after
// the statements before it ran: a statement may use a table that an earlier
// one creates. A cached prepared [pgx.Batch] parses every statement first,
// and would also fill the statement cache with one-off DDL.
func execPipeline(ctx context.Context, tx pgx.Tx, stmts []string) error {
	batch := &pgconn.Batch{}
	for _, stmt := range stmts {
		batch.ExecParams(stmt, nil, nil, nil, nil)
	}

	_, err := tx.Conn().PgConn().ExecBatch(ctx, batch).ReadAll()
	return err
}

// --- Parameters ---

// builder collects the arguments of one parameterized statement and numbers
// its placeholders.
type builder struct {
	d    *dialect
	args []any
}

func newBuilder(d *dialect) *builder {
	return &builder{d: d}
}

// bind appends v as the next argument and returns its placeholder.
func (b *builder) bind(v any) string {
	b.args = append(b.args, v)
	return b.d.Placeholder(len(b.args))
}

// binds binds each of vals and returns the placeholders joined by ", ".
func (b *builder) binds(vals ...any) string {
	marks := make([]string, len(vals))
	for i, v := range vals {
		marks[i] = b.bind(v)
	}
	return strings.Join(marks, ", ")
}

// bindValue binds v in the encoding of the dialect.
func (b *builder) bindValue(v xdb.Value) (string, error) {
	arg, err := b.d.EncodeValue(v)
	if err != nil {
		return "", err
	}
	return b.bind(arg), nil
}

// in returns the membership test of col against vals from
// [dialect.InExpr].
func (b *builder) in(col string, vals []any) string {
	expr, args := b.d.InExpr(col, len(b.args)+1, vals)
	b.args = append(b.args, args...)
	return expr
}
