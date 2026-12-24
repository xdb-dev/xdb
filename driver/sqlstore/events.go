package sqlstore

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/xdb-dev/xdb"
)

// eventURI returns the uri column of an event: "schema/id", without the
// namespace, because each namespace has its own _xdb_events table.
func eventURI(u xdb.URI) string {
	return u.Schema() + "/" + u.ID()
}

// parseEventURI returns the record URI of the uri column raw of an event in
// namespace ns.
func parseEventURI(ns, raw string) (xdb.URI, error) {
	schema, id, _ := strings.Cut(raw, "/")
	return xdb.NewURI(ns, schema, id)
}

// appendEvent appends one row to _xdb_events on q. A zero version and nil
// data are stored as NULL.
func (s *Store) appendEvent(
	ctx context.Context,
	q execer,
	op xdb.EventOp,
	uri xdb.URI,
	version int64,
	data json.RawMessage,
) error {
	ts, err := s.dialect.EncodeValue(xdb.TimeVal(s.now()))
	if err != nil {
		return err
	}

	var ver any
	if version > 0 {
		ver = version
	}

	b := newBuilder(s.dialect)
	query := "INSERT INTO " + EventsTable + " (op, uri, version, data, ts) VALUES (" +
		b.binds(string(op), eventURI(uri), ver, jsonArg(data), ts) + ")"

	_, err = q.ExecContext(ctx, query, b.args...)
	return s.classify(err)
}
