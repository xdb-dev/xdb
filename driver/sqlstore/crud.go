package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// --- Driver record methods (dispatch to column or KV tables) ---

// GetRecord reads the record at uri. opts.Expand replaces the ID of each
// named [xdb.Single] edge with a [xdb.JSON] object of the target record:
// {"id": ..., attrs...}. A missing target keeps the ID.
// Errors match [xdb.ErrNotFound] or [xdb.ErrInvalidArgument].
func (s *Store) GetRecord(ctx context.Context, uri xdb.URI, opts xdb.GetOptions) (xdb.Record, error) {
	if err := requireRecord(uri); err != nil {
		return xdb.Record{}, err
	}

	q, err := s.readConn(ctx, uri.NS())
	if errors.Is(err, errNamespaceNotFound) {
		return xdb.Record{}, notFound(uri.String(), "record not found")
	}
	if err != nil {
		return xdb.Record{}, err
	}

	l, err := s.layout(ctx, q, uri)
	if err != nil {
		return xdb.Record{}, err
	}

	rec, err := s.readRecord(ctx, q, l, uri)
	if err != nil {
		return xdb.Record{}, err
	}
	if len(opts.Expand) == 0 {
		return rec, nil
	}
	return s.expand(ctx, q, l, rec, opts.Expand)
}

// GetField reads one attribute of the record at uri, which names it with
// #attr. Errors match [xdb.ErrNotFound] or [xdb.ErrInvalidArgument].
func (s *Store) GetField(ctx context.Context, uri xdb.URI) (xdb.Value, error) {
	if err := requireAttr(uri); err != nil {
		return xdb.Value{}, err
	}

	q, err := s.readConn(ctx, uri.NS())
	if errors.Is(err, errNamespaceNotFound) {
		return xdb.Value{}, notFound(uri.String(), "record not found")
	}
	if err != nil {
		return xdb.Value{}, err
	}

	l, err := s.layout(ctx, q, uri)
	if err != nil {
		return xdb.Value{}, err
	}

	if l.log {
		return s.logField(ctx, q, l, uri)
	}
	if l.kv {
		return s.kvField(ctx, q, l, uri)
	}
	return s.rowField(ctx, q, l, uri)
}

// ListRecords lists the records of the schema at uri. A column table compiles
// opts.Filter and opts.OrderBy to SQL; a KV table filters and sorts in
// memory. Errors match [xdb.ErrInvalidFilter] or [xdb.ErrInvalidArgument].
func (s *Store) ListRecords(ctx context.Context, uri xdb.URI, opts xdb.ListOptions) (xdb.Page[xdb.Record], error) {
	q, err := s.readConn(ctx, uri.NS())
	if errors.Is(err, errNamespaceNotFound) {
		return xdb.Page[xdb.Record]{}, notFound(uri.SchemaURI().String(), "schema %q not found", uri.Schema())
	}
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	l, err := s.layout(ctx, q, uri.SchemaURI())
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	if l.log {
		return s.logList(ctx, q, l, uri.NS(), opts)
	}
	if l.kv {
		return s.kvList(ctx, q, l, uri.NS(), opts)
	}
	return s.rowList(ctx, q, l, uri.NS(), opts)
}

// PutRecord replaces the record of rec and returns it stamped with the new
// version. opts.IfVersion makes the write conditional.
// Errors match [xdb.ErrConflict], [xdb.ErrNotFound], or [xdb.ErrSchemaViolation].
func (s *Store) PutRecord(ctx context.Context, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()
	if err := requireRecord(uri); err != nil {
		return xdb.Record{}, err
	}

	var out xdb.Record
	err := s.write(ctx, uri.NS(), func(q execer) error {
		l, err := s.layout(ctx, q, uri)
		if err != nil {
			return err
		}

		return s.withRollups(ctx, q, l, []string{uri.ID()}, func() error {
			if l.kv {
				out, err = s.kvPut(ctx, q, l, rec, opts)
			} else {
				out, err = s.rowPut(ctx, q, l, rec, opts)
			}
			return err
		})
	})
	return out, err
}

// PatchRecord sets the attributes of rec, unsets its null attributes, and
// returns the whole stored record. On a KV table it creates a missing record.
// Errors match [xdb.ErrConflict], [xdb.ErrNotFound], or [xdb.ErrSchemaViolation].
func (s *Store) PatchRecord(ctx context.Context, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()
	if err := requireRecord(uri); err != nil {
		return xdb.Record{}, err
	}

	var out xdb.Record
	err := s.write(ctx, uri.NS(), func(q execer) error {
		l, err := s.layout(ctx, q, uri)
		if err != nil {
			return err
		}

		return s.withRollups(ctx, q, l, []string{uri.ID()}, func() error {
			if l.kv {
				out, err = s.kvPatch(ctx, q, l, rec, opts)
			} else {
				out, err = s.rowPatch(ctx, q, l, rec, opts)
			}
			return err
		})
	})
	return out, err
}

// DeleteRecord deletes the record at uri, its outgoing many edges, and the
// many edges of the namespace that point to it.
// Errors match [xdb.ErrNotFound] or [xdb.ErrConflict].
func (s *Store) DeleteRecord(ctx context.Context, uri xdb.URI, opts xdb.WriteOptions) error {
	if err := requireRecord(uri); err != nil {
		return err
	}
	if !s.hasNamespace(uri.NS()) {
		return notFound(uri.String(), "record not found")
	}

	return s.write(ctx, uri.NS(), func(q execer) error {
		l, err := s.layout(ctx, q, uri)
		if err != nil {
			return err
		}

		err = s.withRollups(ctx, q, l, []string{uri.ID()}, func() error {
			if l.kv {
				return s.kvDelete(ctx, q, l, uri, opts)
			}
			return s.rowDelete(ctx, q, l, uri, opts)
		})
		if err != nil {
			return err
		}

		if err := s.cleanupEdges(ctx, q, l.def, uri); err != nil {
			return err
		}
		return s.appendEvent(ctx, q, xdb.EventDelete, uri, 0, nil)
	})
}

// DeleteField unsets the attribute that uri names with #attr. It is a patch
// that sets the attribute to null.
func (s *Store) DeleteField(ctx context.Context, uri xdb.URI, opts xdb.WriteOptions) error {
	if err := requireAttr(uri); err != nil {
		return err
	}

	unset, err := xdb.NewAttrValue(uri.Attr(), xdb.Value{})
	if err != nil {
		return err
	}
	rec, err := xdb.NewRecordWithMeta(uri.RecordURI(), 0, time.Time{}, unset)
	if err != nil {
		return err
	}

	_, err = s.PatchRecord(ctx, rec, opts)
	return err
}

// --- Column tables ---

// readRecord reads the record at uri from its column, KV, or log table.
func (s *Store) readRecord(ctx context.Context, q execer, l *layout, uri xdb.URI) (xdb.Record, error) {
	if l.log {
		return s.readLogRecord(ctx, q, l, uri)
	}
	if l.kv {
		return s.kvRead(ctx, q, l, uri)
	}

	b := newBuilder(s.dialect)
	query := "SELECT " + l.selectCSV +
		" FROM " + l.table +
		" WHERE id = " + b.bind(uri.ID())

	dest, ptrs := scanTargets(len(l.selectCols))
	err := q.QueryRowContext(ctx, query, b.args...).Scan(ptrs...)
	if errors.Is(err, sql.ErrNoRows) {
		return xdb.Record{}, notFound(uri.String(), "record not found")
	}
	if err != nil {
		return xdb.Record{}, s.classify(err)
	}
	return s.decodeRow(l, uri.NS(), dest)
}

// decodeRow decodes a row read with [layout.selectList] into a record in
// namespace ns.
func (s *Store) decodeRow(l *layout, ns string, vals []any) (xdb.Record, error) {
	attrs := make([]xdb.AttrValue, 0, len(l.columns))
	i := 1
	for _, c := range l.columns {
		raw := vals[i]
		i++
		if raw == nil {
			continue
		}

		v, err := s.dialect.DecodeValue(c.kind, raw)
		if err != nil {
			return xdb.Record{}, err
		}
		av, err := xdb.NewAttrValue(c.attr, v)
		if err != nil {
			return xdb.Record{}, err
		}
		attrs = append(attrs, av)
	}

	if l.log {
		return s.decodeLogRow(l, ns, vals[0], vals[i], attrs)
	}

	idVal, err := s.dialect.DecodeValue(xdb.String, vals[0])
	if err != nil {
		return xdb.Record{}, err
	}
	id, err := idVal.AsString()
	if err != nil {
		return xdb.Record{}, err
	}
	version, err := s.decodeInt(vals[i])
	if err != nil {
		return xdb.Record{}, err
	}
	updated, err := s.decodeTime(vals[i+1])
	if err != nil {
		return xdb.Record{}, err
	}

	uri, err := xdb.NewURI(ns, l.name, id)
	if err != nil {
		return xdb.Record{}, err
	}
	return xdb.NewRecordWithMeta(uri, version, updated, attrs...)
}

// colValue is one column assignment of a write.
type colValue struct {
	col column
	val xdb.Value
}

// split maps the attributes of rec to column assignments in attribute order.
// Errors match [xdb.ErrSchemaViolation].
func (l *layout) split(rec xdb.Record) ([]colValue, error) {
	uri := rec.URI().String()

	var sets []colValue
	for name, v := range rec.Attrs() {
		if c, ok := l.byAttr[name]; ok {
			fitted, err := fitColumn(uri, c, v)
			if err != nil {
				return nil, err
			}
			sets = append(sets, colValue{col: c, val: fitted})
			continue
		}

		if _, isEdge := l.def.Edge(name); isEdge {
			return nil, schemaViolation(uri, "edge %q is a many edge: use Link", name)
		}
		return nil, schemaViolation(uri, "schema %q has no field %q", l.name, name)
	}
	return sets, nil
}

// fitColumn checks that v can be stored in column c. An int is stored in a
// float column as a float.
func fitColumn(uri string, c column, v xdb.Value) (xdb.Value, error) {
	switch {
	case v.IsNull(), v.Kind() == c.kind:
		return v, nil
	case c.kind == xdb.Float && v.Kind() == xdb.Int:
		n, _ := v.AsInt()
		return xdb.FloatVal(float64(n)), nil
	default:
		return xdb.Value{}, schemaViolation(uri, "attribute %q is a %s, want a %s", c.attr, v.Kind(), c.kind)
	}
}

func (s *Store) rowPut(ctx context.Context, q execer, l *layout, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()

	sets, err := l.split(rec)
	if err != nil {
		return xdb.Record{}, err
	}
	byCol := map[string]xdb.Value{}
	for _, cv := range sets {
		byCol[cv.col.name] = cv.val
	}

	b := newBuilder(s.dialect)
	cols := []string{"id"}
	vals := []string{b.bind(uri.ID())}
	var updates []string

	for _, c := range l.columns {
		arg, err := s.dialect.EncodeValue(byCol[c.name])
		if err != nil {
			return xdb.Record{}, err
		}
		cols = append(cols, c.name)
		vals = append(vals, b.bind(arg))
		updates = append(updates, c.name+" = excluded."+c.name)
	}

	now, err := s.encodeNow()
	if err != nil {
		return xdb.Record{}, err
	}
	cols = append(cols, "_version", "_updated")
	vals = append(vals, "1", b.bind(now))
	updates = append(updates,
		"_version = "+l.table+"._version + 1",
		"_updated = excluded._updated",
	)

	query := "INSERT INTO " + l.table + " (" + strings.Join(cols, ", ") + ")" +
		" VALUES (" + strings.Join(vals, ", ") + ")" +
		" ON CONFLICT (id) DO UPDATE SET " + strings.Join(updates, ", ")
	if opts.IfVersion != nil {
		query += " WHERE " + l.table + "._version = " + b.bind(*opts.IfVersion)
	}
	query += " RETURNING _version, _updated"

	// The upsert returns no row only when the row exists and its version
	// differs from IfVersion.
	version, updated, err := s.scanStamp(q.QueryRowContext(ctx, query, b.args...))
	noRow := errors.Is(err, sql.ErrNoRows)
	if noRow && opts.IfVersion != nil {
		return xdb.Record{}, conflict(uri.String(), *opts.IfVersion)
	}
	if noRow {
		return xdb.Record{}, notFound(uri.String(), "record not written")
	}
	if err != nil {
		return xdb.Record{}, err
	}

	inserted := version == 1
	if opts.IfVersion != nil && *opts.IfVersion != 0 && inserted {
		return xdb.Record{}, notFound(uri.String(), "record not found")
	}

	data, err := encodeAttrsJSON(recordAttrs(rec))
	if err != nil {
		return xdb.Record{}, err
	}
	if err := s.appendEvent(ctx, q, xdb.EventPut, uri, version, data); err != nil {
		return xdb.Record{}, err
	}
	return rec.WithMeta(version, updated)
}

func (s *Store) rowPatch(ctx context.Context, q execer, l *layout, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()

	sets, err := l.split(rec)
	if err != nil {
		return xdb.Record{}, err
	}

	b := newBuilder(s.dialect)
	var assigns []string
	for _, cv := range sets {
		arg, err := s.dialect.EncodeValue(cv.val)
		if err != nil {
			return xdb.Record{}, err
		}
		assigns = append(assigns, cv.col.name+" = "+b.bind(arg))
	}

	now, err := s.encodeNow()
	if err != nil {
		return xdb.Record{}, err
	}
	assigns = append(assigns,
		"_version = _version + 1",
		"_updated = "+b.bind(now),
	)

	query := "UPDATE " + l.table + " SET " + strings.Join(assigns, ", ") +
		" WHERE id = " + b.bind(uri.ID())
	if opts.IfVersion != nil {
		query += " AND _version = " + b.bind(*opts.IfVersion)
	}
	query += " RETURNING _version, _updated"

	version, _, err := s.scanStamp(q.QueryRowContext(ctx, query, b.args...))
	if errors.Is(err, sql.ErrNoRows) {
		return xdb.Record{}, s.missingOrConflict(ctx, q, l, uri, opts)
	}
	if err != nil {
		return xdb.Record{}, err
	}

	data, err := encodeDiffJSON(recordAttrs(rec))
	if err != nil {
		return xdb.Record{}, err
	}
	if err := s.appendEvent(ctx, q, xdb.EventPatch, uri, version, data); err != nil {
		return xdb.Record{}, err
	}
	return s.readRecord(ctx, q, l, uri)
}

func (s *Store) rowField(ctx context.Context, q execer, l *layout, uri xdb.URI) (xdb.Value, error) {
	attr := uri.Attr()

	c, isColumn := l.byAttr[attr]
	if !isColumn {
		return xdb.Value{}, invalidArgument(uri.String(), "schema %q has no field %q", l.table, attr)
	}

	b := newBuilder(s.dialect)
	query := "SELECT " + c.name + " FROM " + l.table + " WHERE id = " + b.bind(uri.ID())

	var raw any
	err := q.QueryRowContext(ctx, query, b.args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return xdb.Value{}, notFound(uri.String(), "record not found")
	}
	if err != nil {
		return xdb.Value{}, s.classify(err)
	}
	if raw == nil {
		return xdb.Value{}, notFound(uri.String(), "attribute %q is not set", attr)
	}
	return s.dialect.DecodeValue(c.kind, raw)
}

func (s *Store) rowDelete(ctx context.Context, q execer, l *layout, uri xdb.URI, opts xdb.WriteOptions) error {
	b := newBuilder(s.dialect)
	query := "DELETE FROM " + l.table + " WHERE id = " + b.bind(uri.ID())
	if opts.IfVersion != nil {
		query += " AND _version = " + b.bind(*opts.IfVersion)
	}

	res, err := q.ExecContext(ctx, query, b.args...)
	if err != nil {
		return s.classify(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return s.classify(err)
	}
	if n == 0 {
		return s.missingOrConflict(ctx, q, l, uri, opts)
	}
	return nil
}

func (s *Store) rowList(ctx context.Context, q execer, l *layout, ns string, opts xdb.ListOptions) (xdb.Page[xdb.Record], error) {
	resolve := l.resolver("")

	order, err := compileOrder(opts.OrderBy, resolve)
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	b := newBuilder(s.dialect)
	where, err := pageClause(b, l, opts)
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	query := "SELECT " + l.selectCSV + " FROM " + l.table + where +
		" ORDER BY " + order + limitOffset(b, Lookahead(opts))

	rows, err := q.QueryContext(ctx, query, b.args...)
	if err != nil {
		return xdb.Page[xdb.Record]{}, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var recs []xdb.Record
	if opts.Limit > 0 {
		recs = make([]xdb.Record, 0, opts.Limit)
	}
	dest, ptrs := scanTargets(len(l.selectCols))
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return xdb.Page[xdb.Record]{}, s.classify(err)
		}
		rec, err := s.decodeRow(l, ns, dest)
		if err != nil {
			return xdb.Page[xdb.Record]{}, err
		}
		recs = append(recs, rec)
	}
	if err := rows.Err(); err != nil {
		return xdb.Page[xdb.Record]{}, s.classify(err)
	}

	// The cursor needs the stored values, so it comes before the expansion.
	recs, next, cursor := CutPage(recs, opts)
	if len(opts.Expand) > 0 {
		recs, err = s.expandMany(ctx, q, l, recs, opts.Expand)
		if err != nil {
			return xdb.Page[xdb.Record]{}, err
		}
	}
	if opts.SkipTotal {
		return xdb.NewPageWithCursor(recs, 0, next, cursor), nil
	}

	total, err := s.rowCount(ctx, q, l, opts.Filter)
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}
	return xdb.NewPageWithCursor(recs, total, next, cursor), nil
}

// rowCount returns the number of rows that match filter.
func (s *Store) rowCount(ctx context.Context, q execer, l *layout, filter *xdb.Filter) (int, error) {
	b := newBuilder(s.dialect)
	where, err := whereClause(b, filter, l.resolver(""), "")
	if err != nil {
		return 0, err
	}
	return s.count(ctx, q, "SELECT COUNT(*) FROM "+l.table+where, b.args)
}

// pageClause returns the WHERE clause of a page: opts.Filter and, with
// opts.After, the rows after the cursor.
func pageClause(b *builder, l *layout, opts xdb.ListOptions) (string, error) {
	resolve := l.resolver("")
	if opts.After == "" {
		return whereClause(b, opts.Filter, resolve, "")
	}

	c, err := ParseCursor(opts.After, opts.OrderBy)
	if err != nil {
		return "", err
	}
	k := Keyset{
		Cursor:   c,
		Resolve:  resolve,
		Nullable: l.nullable,
		NullsLow: true,
		Bind:     b.bindValue,
	}
	after, err := k.SQL()
	if err != nil {
		return "", err
	}
	return whereClause(b, opts.Filter, resolve, after)
}

// whereClause returns " WHERE <cond>" for base and filter, joined by AND, or
// "" when both are empty.
func whereClause(b *builder, filter *xdb.Filter, resolve FieldResolver, base string) (string, error) {
	conds := base
	if filter != nil {
		cond, err := compileFilter(b, *filter, resolve)
		if err != nil {
			return "", err
		}
		if conds != "" {
			conds += " AND "
		}
		conds += cond
	}

	if conds == "" {
		return "", nil
	}
	return " WHERE " + conds, nil
}

// missingOrConflict tells why a conditional write matched no row: the
// record is missing, or its version differs from opts.IfVersion.
func (s *Store) missingOrConflict(ctx context.Context, q execer, l *layout, uri xdb.URI, opts xdb.WriteOptions) error {
	var exists bool
	if l.kv {
		_, found, err := s.kvVersion(ctx, q, l, uri.ID())
		if err != nil {
			return err
		}
		exists = found
	} else {
		b := newBuilder(s.dialect)
		query := "SELECT _version FROM " + l.table + " WHERE id = " + b.bind(uri.ID())

		var raw any
		err := q.QueryRowContext(ctx, query, b.args...).Scan(&raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return s.classify(err)
		}
		exists = err == nil
	}

	if !exists || opts.IfVersion == nil {
		return notFound(uri.String(), "record not found")
	}
	return conflict(uri.String(), *opts.IfVersion)
}

// expand replaces the ID of each named single edge of rec with a JSON object
// of its target record using a batched [Store.readMany] pass.
func (s *Store) expand(ctx context.Context, q execer, l *layout, rec xdb.Record, names []string) (xdb.Record, error) {
	expanded, err := s.expandMany(ctx, q, l, []xdb.Record{rec}, names)
	if err != nil {
		return xdb.Record{}, err
	}
	return expanded[0], nil
}

// cleanupEdges deletes the outgoing many edges of the deleted record at uri
// and every many edge of the namespace that targets it. Single edges keep
// their foreign key semantics. Edges from other namespaces are weak
// references and stay.
func (s *Store) cleanupEdges(ctx context.Context, q execer, def xdb.SchemaDef, uri xdb.URI) error {
	if HasEdgesTable(def) {
		b := newBuilder(s.dialect)
		query := "DELETE FROM " + EdgesTable(def.URI().Schema()) + " WHERE src = " + b.bind(uri.ID())
		if _, err := q.ExecContext(ctx, query, b.args...); err != nil {
			return s.classify(err)
		}
	}

	defs, _, err := s.readSchemas(ctx, q, uri.NS())
	if err != nil {
		return err
	}

	for _, owner := range defs {
		if !HasEdgesTable(owner) {
			continue
		}

		table := EdgesTable(owner.URI().Schema())
		for name, e := range owner.Edges() {
			if e.Cardinality() == xdb.Single {
				continue
			}

			var dst string
			switch e.Target() {
			case uri.Schema():
				dst = uri.ID()
			case "*":
				dst = uri.Schema() + "/" + uri.ID()
			default:
				continue
			}

			b := newBuilder(s.dialect)
			query := "DELETE FROM " + table + " WHERE rel = " + b.bind(name) + " AND dst = " + b.bind(dst)
			if _, err := q.ExecContext(ctx, query, b.args...); err != nil {
				return s.classify(err)
			}
		}
	}
	return nil
}

// --- Scanning helpers ---

// scanTargets returns n scan destinations and pointers to them.
func scanTargets(n int) ([]any, []any) {
	dest := make([]any, n)
	ptrs := make([]any, n)
	for i := range dest {
		ptrs[i] = &dest[i]
	}
	return dest, ptrs
}

// scanStamp scans the RETURNING _version, _updated of a write. It returns
// sql.ErrNoRows unchanged.
func (s *Store) scanStamp(row *sql.Row) (int64, time.Time, error) {
	var verRaw, updRaw any
	err := row.Scan(&verRaw, &updRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, err
	}
	if err != nil {
		return 0, time.Time{}, s.classify(err)
	}

	version, err := s.decodeInt(verRaw)
	if err != nil {
		return 0, time.Time{}, err
	}
	updated, err := s.decodeTime(updRaw)
	if err != nil {
		return 0, time.Time{}, err
	}
	return version, updated, nil
}

// count runs a COUNT(*) query. No row counts as 0.
func (s *Store) count(ctx context.Context, q execer, query string, args []any) (int, error) {
	var raw any
	err := q.QueryRowContext(ctx, query, args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, s.classify(err)
	}

	n, err := s.decodeInt(raw)
	return int(n), err
}

func (s *Store) decodeInt(raw any) (int64, error) {
	if raw == nil {
		return 0, nil
	}
	v, err := s.dialect.DecodeValue(xdb.Int, raw)
	if err != nil {
		return 0, err
	}
	return v.AsInt()
}

func (s *Store) decodeTime(raw any) (time.Time, error) {
	if raw == nil {
		return time.Time{}, nil
	}
	v, err := s.dialect.DecodeValue(xdb.Time, raw)
	if err != nil {
		return time.Time{}, err
	}
	return v.AsTime()
}

// encodeNow returns the current time encoded for a _updated or ts column.
func (s *Store) encodeNow() (any, error) {
	return s.dialect.EncodeValue(xdb.TimeVal(s.now()))
}

// recordAttrs returns the attributes of rec in name order.
func recordAttrs(rec xdb.Record) []xdb.AttrValue {
	attrs := make([]xdb.AttrValue, 0, rec.Len())
	for name, v := range rec.Attrs() {
		av, err := xdb.NewAttrValue(name, v)
		if err != nil {
			continue
		}
		attrs = append(attrs, av)
	}
	return attrs
}

// --- URI checks ---

// errInvalidURI matches both [xdb.ErrInvalidURI] and [xdb.ErrInvalidArgument].
var errInvalidURI = errors.Join(xdb.ErrInvalidURI, xdb.ErrInvalidArgument)

func requireRecord(u xdb.URI) error {
	if u.Depth() != 3 || u.Attr() != "" {
		return newError(xdb.CodeInvalidArgument, errInvalidURI, u.String(), "want a record URI xdb://[ns]/schema/id")
	}
	return nil
}

func requireAttr(u xdb.URI) error {
	if u.Depth() != 3 || u.Attr() == "" {
		return newError(xdb.CodeInvalidArgument, errInvalidURI, u.String(), "want an attribute URI xdb://[ns]/schema/id#attr")
	}
	return nil
}
