package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// A KV table holds one row per attribute: (id, attr, value, _version,
// _updated). A record exists while it has at least one attribute row. Every
// write stamps all rows of the record with the new version, so the record
// version is the version of any of its rows. A write checks the version
// first, then sends one batch with one statement per attribute.

// kvSQL reads the attribute rows of record $1 in name order.
func kvSQL(l *layout) string {
	return "SELECT attr, value, _version, _updated FROM " + l.table + " WHERE id = $1 ORDER BY attr ASC"
}

// kvInsertSQL inserts one attribute row.
func kvInsertSQL(l *layout) string {
	return "INSERT INTO " + l.table + " (id, attr, value, _version, _updated) VALUES ($1, $2, $3, $4, $5)"
}

// kvUpsertSQL inserts or replaces one attribute row.
func kvUpsertSQL(l *layout) string {
	return kvInsertSQL(l) + " ON CONFLICT (id, attr) DO UPDATE SET value = excluded.value," +
		" _version = excluded._version, _updated = excluded._updated"
}

func (s *Driver) kvRead(ctx context.Context, q querier, l *layout, uri xdb.URI) (xdb.Record, error) {
	rows, err := q.Query(ctx, kvSQL(l), uri.ID())
	if err != nil {
		return xdb.Record{}, s.classify(err)
	}

	rec, found, err := s.collectKV(rows, uri)
	if err != nil {
		return xdb.Record{}, s.classify(err)
	}
	if !found {
		return xdb.Record{}, notFound(uri.String(), "record not found")
	}
	return rec, nil
}

// collectKV reads the rows of [kvSQL] into the record at uri, and reports
// whether it has any attribute. It closes rows.
func (s *Driver) collectKV(rows pgx.Rows, uri xdb.URI) (xdb.Record, bool, error) {
	defer rows.Close()

	var group []kvRow
	for rows.Next() {
		row, err := scanKVRow(rows, false)
		if err != nil {
			return xdb.Record{}, false, err
		}
		group = append(group, row)
	}
	if err := rows.Err(); err != nil {
		return xdb.Record{}, false, err
	}
	if len(group) == 0 {
		return xdb.Record{}, false, nil
	}

	rec, err := kvRecord(uri.NS(), uri.Schema(), uri.ID(), group)
	return rec, err == nil, err
}

// kvRow is one scanned row of a KV table.
type kvRow struct {
	id      string
	attr    xdb.AttrValue
	version int64
	updated time.Time
}

// scanKVRow scans (attr, value, _version, _updated), or (id, attr, value,
// _version, _updated) when withID is set.
func scanKVRow(rows pgx.Rows, withID bool) (kvRow, error) {
	var (
		id      string
		name    string
		data    []byte
		version int64
		updated time.Time
	)
	dest := []any{&name, &data, &version, &updated}
	if withID {
		dest = append([]any{&id}, dest...)
	}
	if err := rows.Scan(dest...); err != nil {
		return kvRow{}, err
	}

	v, err := decodeJSONValue(data)
	if err != nil {
		return kvRow{}, err
	}
	av, err := xdb.NewAttrValue(name, v)
	if err != nil {
		return kvRow{}, err
	}

	row := kvRow{
		id:      id,
		attr:    av,
		version: version,
		updated: updated.UTC(),
	}
	return row, nil
}

func kvRecord(ns, schema, id string, group []kvRow) (xdb.Record, error) {
	uri, err := xdb.NewURI(ns, schema, id)
	if err != nil {
		return xdb.Record{}, err
	}

	var (
		attrs   []xdb.AttrValue
		version int64
		updated time.Time
	)
	for _, row := range group {
		attrs = append(attrs, row.attr)
		version = max(version, row.version)
		if row.updated.After(updated) {
			updated = row.updated
		}
	}
	return xdb.NewRecordWithMeta(uri, version, updated, attrs...)
}

func (s *Driver) kvField(ctx context.Context, q querier, l *layout, uri xdb.URI) (xdb.Value, error) {
	query := "SELECT value FROM " + l.table + " WHERE id = $1 AND attr = $2"

	var data []byte
	err := q.QueryRow(ctx, query, uri.ID(), uri.Attr()).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return xdb.Value{}, notFound(uri.String(), "attribute %q is not set", uri.Attr())
	}
	if err != nil {
		return xdb.Value{}, s.classify(err)
	}
	return decodeJSONValue(data)
}

// kvVersion returns the version of record id and whether it exists.
func (s *Driver) kvVersion(ctx context.Context, q querier, l *layout, id string) (int64, bool, error) {
	query := "SELECT MAX(_version) FROM " + l.table + " WHERE id = $1"

	var version *int64
	if err := q.QueryRow(ctx, query, id).Scan(&version); err != nil {
		return 0, false, s.classify(err)
	}
	if version == nil {
		return 0, false, nil
	}
	return *version, true, nil
}

// kvCheck returns the current version of the record at uri after checking
// opts.IfVersion: a missing record matches only IfVersion 0.
func (s *Driver) kvCheck(ctx context.Context, q querier, l *layout, uri xdb.URI, opts xdb.WriteOptions) (int64, error) {
	current, exists, err := s.kvVersion(ctx, q, l, uri.ID())
	if err != nil {
		return 0, err
	}
	if opts.IfVersion == nil {
		return current, nil
	}

	want := *opts.IfVersion
	if !exists && want != 0 {
		return 0, notFound(uri.String(), "record not found")
	}
	if exists && current != want {
		return 0, conflict(uri.String(), want)
	}
	return current, nil
}

// kvPut replaces the attribute rows of rec in one batch: the delete of the
// old rows, one insert per attribute, and the event.
func (s *Driver) kvPut(ctx context.Context, tx pgx.Tx, l *layout, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()

	current, err := s.kvCheck(ctx, tx, l, uri, opts)
	if err != nil {
		return xdb.Record{}, err
	}
	next := current + 1
	now := s.now()

	batch := &pgx.Batch{}
	batch.Queue("DELETE FROM "+l.table+" WHERE id = $1", uri.ID())

	attrs := recordAttrs(rec)
	if err := queueKVRows(batch, kvInsertSQL(l), uri.ID(), attrs, next, now); err != nil {
		return xdb.Record{}, err
	}

	data, err := encodeAttrsJSON(attrs)
	if err != nil {
		return xdb.Record{}, err
	}
	eb := newBuilder(s.d)
	batch.Queue(eventValues(eb, xdb.EventPut, uri, next, data, now), eb.args...)

	if err := s.sendWrite(ctx, tx, batch); err != nil {
		return xdb.Record{}, err
	}
	return rec.WithMeta(next, now)
}

// kvPatch applies rec in one batch: the delete of its null attributes, one
// upsert per other attribute, the version stamp, the event, and the read
// back of the record.
func (s *Driver) kvPatch(ctx context.Context, tx pgx.Tx, l *layout, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()

	current, err := s.kvCheck(ctx, tx, l, uri, opts)
	if err != nil {
		return xdb.Record{}, err
	}
	next := current + 1
	now := s.now()

	attrs := recordAttrs(rec)
	var unset []string
	for _, av := range attrs {
		if av.Value().IsNull() {
			unset = append(unset, av.Name())
		}
	}

	batch := &pgx.Batch{}
	if len(unset) > 0 {
		batch.Queue("DELETE FROM "+l.table+" WHERE id = $1 AND attr = ANY($2)", uri.ID(), unset)
	}
	if err := queueKVRows(batch, kvUpsertSQL(l), uri.ID(), attrs, next, now); err != nil {
		return xdb.Record{}, err
	}
	batch.Queue("UPDATE "+l.table+" SET _version = $1, _updated = $2 WHERE id = $3", next, now, uri.ID())

	data, err := encodeDiffJSON(attrs)
	if err != nil {
		return xdb.Record{}, err
	}
	eb := newBuilder(s.d)
	batch.Queue(eventValues(eb, xdb.EventPatch, uri, next, data, now), eb.args...)

	var (
		out   xdb.Record
		found bool
	)
	batch.Queue(kvSQL(l), uri.ID()).Query(func(rows pgx.Rows) error {
		rec, ok, err := s.collectKV(rows, uri)
		out, found = rec, ok
		return err
	})

	if err := s.sendWrite(ctx, tx, batch); err != nil {
		return xdb.Record{}, err
	}
	if !found {
		return xdb.NewRecordWithMeta(uri, next, now)
	}
	return out, nil
}

// queueKVRows queues query, an insert or upsert of one attribute row, for
// each non-null attribute of attrs.
func queueKVRows(b *pgx.Batch, query, id string, attrs []xdb.AttrValue, next int64, now time.Time) error {
	for _, av := range attrs {
		if av.Value().IsNull() {
			continue
		}

		doc, err := encodeJSONValue(av.Value())
		if err != nil {
			return err
		}
		b.Queue(query, id, av.Name(), string(doc), next, now)
	}
	return nil
}

// kvList filters, sorts, and paginates the records of a KV table in memory. It
// reads the whole table, except for a scan in ID order, which reads windows.
func (s *Driver) kvList(ctx context.Context, q querier, l *layout, ns string, opts xdb.ListOptions) (xdb.Page[xdb.Record], error) {
	if opts.Filter != nil && opts.Filter.Err() != nil {
		return xdb.Page[xdb.Record]{}, invalidFilter("%v", opts.Filter.Err())
	}

	if sqlstore.UseWindows(opts) {
		return sqlstore.ScanWindows(opts, func(after string, n int) ([]xdb.Record, error) {
			where := " WHERE id IN (SELECT DISTINCT id FROM " + l.table +
				" WHERE id > $1 ORDER BY id ASC LIMIT $2)"
			return s.kvRecords(ctx, q, l, ns, where, after, n)
		})
	}

	recs, err := s.kvRecords(ctx, q, l, ns, "")
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}
	return sqlstore.SortedPage(recs, opts)
}

// kvRecords reads the rows that where selects and groups them by id.
func (s *Driver) kvRecords(ctx context.Context, q querier, l *layout, ns, where string, args ...any) ([]xdb.Record, error) {
	query := "SELECT id, attr, value, _version, _updated FROM " + l.table + where + " ORDER BY id ASC, attr ASC"
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, s.classify(err)
	}
	defer rows.Close()

	var (
		recs    []xdb.Record
		group   []kvRow
		groupID string
	)
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		rec, err := kvRecord(ns, l.schema, groupID, group)
		if err != nil {
			return err
		}
		recs = append(recs, rec)
		group = nil
		return nil
	}

	for rows.Next() {
		row, err := scanKVRow(rows, true)
		if err != nil {
			return nil, s.classify(err)
		}
		if row.id != groupID {
			if err := flush(); err != nil {
				return nil, err
			}
			groupID = row.id
		}
		group = append(group, row)
	}
	if err := rows.Err(); err != nil {
		return nil, s.classify(err)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return recs, nil
}
