package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// A KV table holds one row per attribute: (id, attr, value, _version,
// _updated). A record exists while it has at least one attribute row. Every
// write stamps all rows of the record with the new version, so the record
// version is the version of any of its rows.

func (s *Store) kvRead(ctx context.Context, q execer, l *layout, uri xdb.URI) (xdb.Record, error) {
	b := newBuilder(s.dialect)
	query := "SELECT attr, value, _version, _updated FROM " + l.table +
		" WHERE id = " + b.bind(uri.ID()) +
		" ORDER BY attr ASC"

	rows, err := q.QueryContext(ctx, query, b.args...)
	if err != nil {
		return xdb.Record{}, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var (
		attrs   []xdb.AttrValue
		version int64
		updated time.Time
	)
	for rows.Next() {
		row, err := s.scanKVRow(rows, false)
		if err != nil {
			return xdb.Record{}, err
		}
		attrs = append(attrs, row.attr)
		version = max(version, row.version)
		if row.updated.After(updated) {
			updated = row.updated
		}
	}
	if err := rows.Err(); err != nil {
		return xdb.Record{}, s.classify(err)
	}

	if len(attrs) == 0 {
		return xdb.Record{}, notFound(uri.String(), "record not found")
	}
	return xdb.NewRecordWithMeta(uri.RecordURI(), version, updated, attrs...)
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
func (s *Store) scanKVRow(rows *sql.Rows, withID bool) (kvRow, error) {
	var idRaw, attrRaw, valRaw, verRaw, updRaw any

	dest := []any{&attrRaw, &valRaw, &verRaw, &updRaw}
	if withID {
		dest = append([]any{&idRaw}, dest...)
	}
	if err := rows.Scan(dest...); err != nil {
		return kvRow{}, s.classify(err)
	}

	id, _ := rawBytes(idRaw)
	name, _ := rawBytes(attrRaw)
	data, _ := rawBytes(valRaw)

	v, err := decodeJSONValue(data)
	if err != nil {
		return kvRow{}, err
	}
	av, err := xdb.NewAttrValue(string(name), v)
	if err != nil {
		return kvRow{}, err
	}
	version, err := s.decodeInt(verRaw)
	if err != nil {
		return kvRow{}, err
	}
	updated, err := s.decodeTime(updRaw)
	if err != nil {
		return kvRow{}, err
	}

	row := kvRow{
		id:      string(id),
		attr:    av,
		version: version,
		updated: updated,
	}
	return row, nil
}

func (s *Store) kvField(ctx context.Context, q execer, l *layout, uri xdb.URI) (xdb.Value, error) {
	b := newBuilder(s.dialect)
	query := "SELECT value FROM " + l.table +
		" WHERE id = " + b.bind(uri.ID()) +
		" AND attr = " + b.bind(uri.Attr())

	var raw any
	err := q.QueryRowContext(ctx, query, b.args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return xdb.Value{}, notFound(uri.String(), "attribute %q is not set", uri.Attr())
	}
	if err != nil {
		return xdb.Value{}, s.classify(err)
	}

	data, _ := rawBytes(raw)
	return decodeJSONValue(data)
}

// kvVersion returns the version of record id and whether it exists.
func (s *Store) kvVersion(ctx context.Context, q execer, l *layout, id string) (int64, bool, error) {
	b := newBuilder(s.dialect)
	query := "SELECT MAX(_version) FROM " + l.table + " WHERE id = " + b.bind(id)

	var raw any
	err := q.QueryRowContext(ctx, query, b.args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && raw == nil) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, s.classify(err)
	}

	version, err := s.decodeInt(raw)
	return version, true, err
}

// kvCheck returns the current version of the record at uri after checking
// opts.IfVersion: a missing record matches only IfVersion 0.
func (s *Store) kvCheck(ctx context.Context, q execer, l *layout, uri xdb.URI, opts xdb.WriteOptions) (int64, error) {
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

func (s *Store) kvPut(ctx context.Context, q execer, l *layout, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()

	current, err := s.kvCheck(ctx, q, l, uri, opts)
	if err != nil {
		return xdb.Record{}, err
	}
	next := current + 1

	b := newBuilder(s.dialect)
	clear := "DELETE FROM " + l.table + " WHERE id = " + b.bind(uri.ID())
	if _, err := q.ExecContext(ctx, clear, b.args...); err != nil {
		return xdb.Record{}, s.classify(err)
	}

	attrs := recordAttrs(rec)
	if err := s.kvInsert(ctx, q, l, uri.ID(), attrs, next, false); err != nil {
		return xdb.Record{}, err
	}

	data, err := encodeAttrsJSON(attrs)
	if err != nil {
		return xdb.Record{}, err
	}
	if err := s.appendEvent(ctx, q, xdb.EventPut, uri, next, data); err != nil {
		return xdb.Record{}, err
	}
	return rec.WithMeta(next, s.now())
}

func (s *Store) kvPatch(ctx context.Context, q execer, l *layout, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()

	current, err := s.kvCheck(ctx, q, l, uri, opts)
	if err != nil {
		return xdb.Record{}, err
	}
	next := current + 1

	attrs := recordAttrs(rec)
	var unset []any
	for _, av := range attrs {
		if av.Value().IsNull() {
			unset = append(unset, av.Name())
		}
	}

	if len(unset) > 0 {
		b := newBuilder(s.dialect)
		query := "DELETE FROM " + l.table +
			" WHERE id = " + b.bind(uri.ID()) +
			" AND " + b.in("attr", unset)
		if _, err := q.ExecContext(ctx, query, b.args...); err != nil {
			return xdb.Record{}, s.classify(err)
		}
	}

	if err := s.kvInsert(ctx, q, l, uri.ID(), attrs, next, true); err != nil {
		return xdb.Record{}, err
	}

	now, err := s.encodeNow()
	if err != nil {
		return xdb.Record{}, err
	}
	b := newBuilder(s.dialect)
	stamp := "UPDATE " + l.table +
		" SET _version = " + b.bind(next) +
		", _updated = " + b.bind(now) +
		" WHERE id = " + b.bind(uri.ID())
	if _, err := q.ExecContext(ctx, stamp, b.args...); err != nil {
		return xdb.Record{}, s.classify(err)
	}

	data, err := encodeDiffJSON(attrs)
	if err != nil {
		return xdb.Record{}, err
	}
	if err := s.appendEvent(ctx, q, xdb.EventPatch, uri, next, data); err != nil {
		return xdb.Record{}, err
	}

	out, err := s.kvRead(ctx, q, l, uri)
	if errors.Is(err, xdb.ErrNotFound) {
		return xdb.NewRecordWithMeta(uri, next, s.now())
	}
	return out, err
}

// kvInsert writes the non-null attrs of record id with version next in one
// multi-row INSERT. With upsert it replaces existing attribute rows.
func (s *Store) kvInsert(
	ctx context.Context,
	q execer,
	l *layout,
	id string,
	attrs []xdb.AttrValue,
	next int64,
	upsert bool,
) error {
	now, err := s.encodeNow()
	if err != nil {
		return err
	}

	b := newBuilder(s.dialect)
	var tuples []string
	for _, av := range attrs {
		if av.Value().IsNull() {
			continue
		}

		doc, err := encodeJSONValue(av.Value())
		if err != nil {
			return err
		}
		tuples = append(tuples, "("+b.binds(id, av.Name(), string(doc), next, now)+")")
	}
	if len(tuples) == 0 {
		return nil
	}

	query := "INSERT INTO " + l.table + " (id, attr, value, _version, _updated) VALUES " +
		strings.Join(tuples, ", ")
	if upsert {
		query += " ON CONFLICT (id, attr) DO UPDATE SET value = excluded.value," +
			" _version = excluded._version, _updated = excluded._updated"
	}

	_, err = q.ExecContext(ctx, query, b.args...)
	return s.classify(err)
}

func (s *Store) kvDelete(ctx context.Context, q execer, l *layout, uri xdb.URI, opts xdb.WriteOptions) error {
	if opts.IfVersion != nil {
		if _, err := s.kvCheck(ctx, q, l, uri, opts); err != nil {
			return err
		}
	}

	b := newBuilder(s.dialect)
	query := "DELETE FROM " + l.table + " WHERE id = " + b.bind(uri.ID())

	res, err := q.ExecContext(ctx, query, b.args...)
	if err != nil {
		return s.classify(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return s.classify(err)
	}
	if n == 0 {
		return notFound(uri.String(), "record not found")
	}
	return nil
}

// kvList filters, sorts, and paginates the records of a KV table in memory. It
// reads the whole table, except for a scan in ID order, which reads windows.
func (s *Store) kvList(ctx context.Context, q execer, l *layout, ns string, opts xdb.ListOptions) (xdb.Page[xdb.Record], error) {
	if opts.Filter != nil && opts.Filter.Err() != nil {
		return xdb.Page[xdb.Record]{}, invalidFilter("%v", opts.Filter.Err())
	}
	if len(opts.Expand) > 0 {
		return xdb.Page[xdb.Record]{}, invalidArgument(l.def.URI().String(), "cannot expand %q: kv schema has no single edges", opts.Expand[0])
	}

	if UseWindows(opts) {
		return ScanWindows(opts, func(after string, n int) ([]xdb.Record, error) {
			b := newBuilder(s.dialect)
			where := " WHERE id IN (SELECT DISTINCT id FROM " + l.table +
				" WHERE id > " + b.bind(after) +
				" ORDER BY id ASC LIMIT " + b.bind(int64(n)) + ")"
			return s.kvRecords(ctx, q, l, ns, where, b.args)
		})
	}

	recs, err := s.kvRecords(ctx, q, l, ns, "", nil)
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}
	return SortedPage(recs, opts)
}

// kvRecords reads the rows that where selects and groups them by id.
func (s *Store) kvRecords(ctx context.Context, q execer, l *layout, ns, where string, args []any) ([]xdb.Record, error) {
	query := "SELECT id, attr, value, _version, _updated FROM " + l.table + where + " ORDER BY id ASC, attr ASC"
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var (
		recs    []xdb.Record
		group   []kvRow
		groupID string
	)
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		rec, err := s.kvRecord(ns, l.table, groupID, group)
		if err != nil {
			return err
		}
		recs = append(recs, rec)
		group = nil
		return nil
	}

	for rows.Next() {
		row, err := s.scanKVRow(rows, true)
		if err != nil {
			return nil, err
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

func (s *Store) kvRecord(ns, schema, id string, group []kvRow) (xdb.Record, error) {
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
