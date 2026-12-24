package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// --- Driver record methods (dispatch to column or KV tables) ---

// GetRecord reads the record at uri. opts.Expand replaces the ID of each
// named [xdb.Single] edge with a [xdb.JSON] object of the target record:
// {"id": ..., attrs...}. The targets load in two batches, however many
// edges expand. A missing target keeps the ID.
// Errors match [xdb.ErrNotFound] or [xdb.ErrInvalidArgument].
func (s *Driver) GetRecord(ctx context.Context, uri xdb.URI, opts xdb.GetOptions) (xdb.Record, error) {
	if err := requireRecord(uri); err != nil {
		return xdb.Record{}, err
	}

	q, err := s.conn(ctx, uri.NS())
	if err != nil {
		return xdb.Record{}, err
	}

	def, err := s.schema(ctx, q, uri)
	if err != nil {
		return xdb.Record{}, err
	}
	l := newLayout(def)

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
func (s *Driver) GetField(ctx context.Context, uri xdb.URI) (xdb.Value, error) {
	if err := requireAttr(uri); err != nil {
		return xdb.Value{}, err
	}

	q, err := s.conn(ctx, uri.NS())
	if err != nil {
		return xdb.Value{}, err
	}

	def, err := s.schema(ctx, q, uri)
	if err != nil {
		return xdb.Value{}, err
	}
	l := newLayout(def)

	if l.kv {
		return s.kvField(ctx, q, l, uri)
	}
	if l.log {
		return s.logField(ctx, q, l, uri)
	}
	return s.rowField(ctx, q, l, uri)
}

// ListRecords lists the records of the schema at uri. A column table compiles
// opts.Filter and opts.OrderBy to SQL and reads the page and its total in
// one batch; a KV table filters and sorts in memory.
// Errors match [xdb.ErrInvalidFilter] or [xdb.ErrInvalidArgument].
func (s *Driver) ListRecords(ctx context.Context, uri xdb.URI, opts xdb.ListOptions) (xdb.Page[xdb.Record], error) {
	q, err := s.conn(ctx, uri.NS())
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	def, err := s.schema(ctx, q, uri.SchemaURI())
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}
	l := newLayout(def)

	if l.kv {
		return s.kvList(ctx, q, l, uri.NS(), opts)
	}
	if l.log {
		opts.OrderBy = logOrder(opts.OrderBy)
	}
	return s.rowList(ctx, q, l, uri.NS(), opts)
}

// PutRecord replaces the record of rec, with its times truncated to
// microseconds, and returns it stamped with the new version.
// opts.IfVersion makes the write conditional.
// Errors match [xdb.ErrConflict], [xdb.ErrNotFound], or [xdb.ErrSchemaViolation].
func (s *Driver) PutRecord(ctx context.Context, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	rec, err := truncateTimes(rec)
	if err != nil {
		return xdb.Record{}, err
	}

	uri := rec.URI()
	if err := requireRecord(uri); err != nil {
		return xdb.Record{}, err
	}

	var out xdb.Record
	err = s.write(ctx, uri.NS(), func(tx pgx.Tx) error {
		def, err := s.schema(ctx, tx, uri)
		if err != nil {
			return err
		}
		l := newLayout(def)

		return s.withRollups(ctx, tx, l, []string{uri.ID()}, func() error {
			if l.kv {
				out, err = s.kvPut(ctx, tx, l, rec, opts)
			} else {
				out, err = s.rowPut(ctx, tx, l, rec, opts)
			}
			return err
		})
	})
	return out, err
}

// PatchRecord sets the attributes of rec, with its times truncated to
// microseconds, unsets its null attributes, and returns the whole stored
// record. On a KV table it creates a missing record.
// Errors match [xdb.ErrConflict], [xdb.ErrNotFound], or [xdb.ErrSchemaViolation].
func (s *Driver) PatchRecord(ctx context.Context, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	rec, err := truncateTimes(rec)
	if err != nil {
		return xdb.Record{}, err
	}

	uri := rec.URI()
	if err := requireRecord(uri); err != nil {
		return xdb.Record{}, err
	}

	var out xdb.Record
	err = s.write(ctx, uri.NS(), func(tx pgx.Tx) error {
		def, err := s.schema(ctx, tx, uri)
		if err != nil {
			return err
		}
		l := newLayout(def)

		return s.withRollups(ctx, tx, l, []string{uri.ID()}, func() error {
			if l.kv {
				out, err = s.kvPatch(ctx, tx, l, rec, opts)
			} else {
				out, err = s.rowPatch(ctx, tx, l, rec, opts)
			}
			return err
		})
	})
	return out, err
}

// DeleteRecord deletes the record at uri, its outgoing many edges, and the
// many edges of the namespace that point to it, in one statement of one
// batch. Errors match [xdb.ErrNotFound] or [xdb.ErrConflict].
func (s *Driver) DeleteRecord(ctx context.Context, uri xdb.URI, opts xdb.WriteOptions) error {
	if err := requireRecord(uri); err != nil {
		return err
	}

	ns := uri.NS()
	return s.write(ctx, ns, func(tx pgx.Tx) error {
		defs, _, err := s.readSchemas(ctx, tx, ns)
		if err != nil {
			return err
		}

		var (
			def   xdb.SchemaDef
			found bool
		)
		for _, d := range defs {
			if d.URI().Schema() == uri.Schema() {
				def, found = d, true
				break
			}
		}
		if !found {
			return schemaNotFound(uri)
		}
		l := newLayout(def)

		if l.kv && opts.IfVersion != nil {
			if _, err := s.kvCheck(ctx, tx, l, uri, opts); err != nil {
				return err
			}
		}
		return s.withRollups(ctx, tx, l, []string{uri.ID()}, func() error {
			return s.deleteRow(ctx, tx, l, defs, uri, opts)
		})
	})
}

// deleteRow deletes the row or KV rows of uri with the edge cleanup and the
// event chained to the delete, so that a delete that matches nothing
// changes nothing.
func (s *Driver) deleteRow(
	ctx context.Context,
	tx pgx.Tx,
	l *layout,
	defs []xdb.SchemaDef,
	uri xdb.URI,
	opts xdb.WriteOptions,
) error {
	b := newBuilder(s.d)
	id := b.bind(uri.ID())

	mutation := "DELETE FROM " + l.table + " WHERE id = " + id
	versioned := !l.kv && opts.IfVersion != nil
	if versioned {
		mutation += " AND _version = " + b.bind(*opts.IfVersion)
	}
	mutation += " RETURNING id"

	ctes := []string{"w AS (" + mutation + ")"}
	for i, stmt := range cleanupSQL(b, id, l.def, defs, uri) {
		ctes = append(ctes, fmt.Sprintf("c%d AS (%s)", i, stmt))
	}
	event := eventFrom(b, xdb.EventDelete, uri, "NULL", nil, s.now(), "WHERE EXISTS (SELECT 1 FROM w)")
	ctes = append(ctes, "e AS ("+event+")")

	stmt := "WITH " + strings.Join(ctes, ", ") + " SELECT count(*) FROM w"

	batch := &pgx.Batch{}
	var deleted int64
	batch.Queue(stmt, b.args...).QueryRow(func(row pgx.Row) error {
		return row.Scan(&deleted)
	})
	var exists bool
	if versioned {
		queueExists(batch, l, uri.ID(), &exists)
	}
	if err := s.sendWrite(ctx, tx, batch); err != nil {
		return err
	}

	if deleted > 0 {
		return nil
	}
	if exists {
		return conflict(uri.String(), *opts.IfVersion)
	}
	return notFound(uri.String(), "record not found")
}

// cleanupSQL returns one DELETE per edges table for the outgoing many edges
// of the deleted record at uri and every many edge of the namespace that
// targets it. Each runs only when the CTE w deleted the record. id is the
// placeholder of the record ID. Single edges keep their foreign key
// semantics, and edges from other namespaces are weak references that stay.
func cleanupSQL(b *builder, id string, def xdb.SchemaDef, defs []xdb.SchemaDef, uri xdb.URI) []string {
	var tables []string
	conds := map[string][]string{}
	add := func(table, cond string) {
		if _, ok := conds[table]; !ok {
			tables = append(tables, table)
		}
		conds[table] = append(conds[table], cond)
	}

	if sqlstore.HasEdgesTable(def) {
		add(edgesTable(uri.Schema()), "src = "+id)
	}

	var polymorphic string
	for _, owner := range defs {
		if !sqlstore.HasEdgesTable(owner) {
			continue
		}

		table := edgesTable(owner.URI().Schema())
		for name, e := range owner.Edges() {
			if e.Cardinality() == xdb.Single {
				continue
			}

			var dst string
			switch e.Target() {
			case uri.Schema():
				dst = id
			case "*":
				if polymorphic == "" {
					polymorphic = b.bind(uri.Schema() + "/" + uri.ID())
				}
				dst = polymorphic
			default:
				continue
			}
			add(table, "(rel = "+b.bind(name)+" AND dst = "+dst+")")
		}
	}

	stmts := make([]string, 0, len(tables))
	for _, table := range tables {
		stmts = append(stmts, "DELETE FROM "+table+
			" WHERE ("+strings.Join(conds[table], " OR ")+")"+
			" AND EXISTS (SELECT 1 FROM w)")
	}
	return stmts
}

// DeleteField unsets the attribute that uri names with #attr. It is a patch
// that sets the attribute to null.
func (s *Driver) DeleteField(ctx context.Context, uri xdb.URI, opts xdb.WriteOptions) error {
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

// --- Reads ---

// rowSQL reads the full row of $1 from a column table.
func rowSQL(l *layout) string {
	return "SELECT " + strings.Join(l.selectList(""), ", ") + " FROM " + l.table + " WHERE id = $1"
}

// existsSQL tells whether record $1 exists, in a column or KV table.
func existsSQL(l *layout) string {
	return "SELECT EXISTS (SELECT 1 FROM " + l.table + " WHERE id = $1)"
}

// queueExists queues [existsSQL] for record id and scans its answer into
// exists.
func queueExists(b *pgx.Batch, l *layout, id string, exists *bool) {
	b.Queue(existsSQL(l), id).QueryRow(func(row pgx.Row) error {
		return row.Scan(exists)
	})
}

// readRecord reads the record at uri from its column, KV, or log table.
func (s *Driver) readRecord(ctx context.Context, q querier, l *layout, uri xdb.URI) (xdb.Record, error) {
	if l.kv {
		return s.kvRead(ctx, q, l, uri)
	}
	if l.log {
		return s.readLogRecord(ctx, q, l, uri)
	}
	dest := l.rowDest()
	err := q.QueryRow(ctx, rowSQL(l), uri.ID()).Scan(dest...)
	if errors.Is(err, pgx.ErrNoRows) {
		return xdb.Record{}, notFound(uri.String(), "record not found")
	}
	if err != nil {
		return xdb.Record{}, s.classify(err)
	}
	return s.decodeRow(l, uri.NS(), dest)
}

// GetRecords fetches multiple records in one namespace using batched
// WHERE id = ANY($1) queries (one per unique schema in a single pgx.Batch).
// Missing records are omitted from the returned map.
func (s *Driver) GetRecords(ctx context.Context, uris []xdb.URI, opts xdb.GetOptions) (map[xdb.URI]xdb.Record, error) {
	out := make(map[xdb.URI]xdb.Record, len(uris))
	if len(uris) == 0 {
		return out, nil
	}

	ns := uris[0].NS()
	for _, u := range uris {
		if err := requireRecord(u); err != nil {
			return nil, err
		}
		if u.NS() != ns {
			return nil, crossNamespace(ns, u.NS())
		}
	}

	q, err := s.conn(ctx, ns)
	if err != nil {
		return nil, err
	}

	byKey, err := s.readMany(ctx, q, ns, uris)
	if err != nil {
		return nil, err
	}
	for _, rec := range byKey {
		out[rec.URI()] = rec
	}
	if len(opts.Expand) == 0 || len(out) == 0 {
		return out, nil
	}

	bySchema := map[string][]xdb.Record{}
	var order []string
	for _, rec := range out {
		name := rec.URI().Schema()
		if _, ok := bySchema[name]; !ok {
			order = append(order, name)
		}
		bySchema[name] = append(bySchema[name], rec)
	}

	for _, name := range order {
		schemaURI, err := xdb.NewURI(ns, name, "")
		if err != nil {
			return nil, err
		}
		def, err := s.schema(ctx, q, schemaURI)
		if err != nil {
			return nil, err
		}
		expanded, err := s.expandMany(ctx, q, newLayout(def), bySchema[name], opts.Expand)
		if err != nil {
			return nil, err
		}
		for _, rec := range expanded {
			out[rec.URI()] = rec
		}
	}
	return out, nil
}

// readMany reads the records at uris, all in namespace ns, using one
// WHERE id = ANY($1) query per unique schema in a single pgx.Batch. A record
// that does not exist, or whose schema does not, has no entry. The result is
// keyed by URI text.
func (s *Driver) readMany(ctx context.Context, q querier, ns string, uris []xdb.URI) (map[string]xdb.Record, error) {
	out := make(map[string]xdb.Record, len(uris))
	if len(uris) == 0 {
		return out, nil
	}

	bySchema := map[string][]string{}
	seenURI := map[xdb.URI]bool{}
	var schemas []string
	for _, u := range uris {
		if u.NS() != ns || seenURI[u] {
			continue
		}
		seenURI[u] = true
		name := u.Schema()
		if _, ok := bySchema[name]; !ok {
			schemas = append(schemas, name)
		}
		bySchema[name] = append(bySchema[name], u.ID())
	}

	b := &pgx.Batch{}
	queued := 0

	for _, name := range schemas {
		schemaURI, err := xdb.NewURI(ns, name, "")
		if err != nil {
			return nil, err
		}
		def, err := s.schema(ctx, q, schemaURI)
		if errors.Is(err, xdb.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}

		l := newLayout(def)
		ids := bySchema[name]
		queued++

		if l.kv {
			query := "SELECT id, attr, value, _version, _updated FROM " + l.table +
				" WHERE id = ANY($1) ORDER BY id ASC, attr ASC"
			b.Queue(query, ids).Query(func(rows pgx.Rows) error {
				var (
					curID  string
					hasCur bool
					group  []kvRow
				)
				flush := func() error {
					if !hasCur || len(group) == 0 {
						return nil
					}
					rec, err := kvRecord(ns, name, curID, group)
					if err != nil {
						return err
					}
					out[rec.URI().String()] = rec
					return nil
				}
				for rows.Next() {
					row, err := scanKVRow(rows, true)
					if err != nil {
						return err
					}
					if hasCur && row.id != curID {
						if err := flush(); err != nil {
							return err
						}
						group = group[:0]
					}
					curID = row.id
					hasCur = true
					group = append(group, row)
				}
				if err := rows.Err(); err != nil {
					return err
				}
				return flush()
			})
			continue
		}

		query := "SELECT " + strings.Join(l.selectList(""), ", ") +
			" FROM " + l.table + " WHERE id = ANY($1)"
		var keys any = ids
		if l.log {
			query = l.logSelect() + " WHERE seq = ANY($1)"
			keys = parseSeqs(ids)
		}

		b.Queue(query, keys).Query(func(rows pgx.Rows) error {
			for rows.Next() {
				dest := l.rowDest()
				if err := rows.Scan(dest...); err != nil {
					return err
				}
				rec, err := s.decodeRow(l, ns, dest)
				if err != nil {
					return err
				}
				out[rec.URI().String()] = rec
			}
			return rows.Err()
		})
	}

	if queued == 0 {
		return out, nil
	}
	if err := s.sendBatch(ctx, q, b); err != nil {
		return nil, err
	}
	return out, nil
}

// decodeRow decodes a row scanned into [layout.rowDest] into a record in
// namespace ns.
func (s *Driver) decodeRow(l *layout, ns string, dest []any) (xdb.Record, error) {
	var attrs []xdb.AttrValue
	i := 1
	for _, c := range l.columns {
		raw := scanned(dest[i])
		i++
		if raw == nil {
			continue
		}

		v, err := s.d.DecodeValue(c.kind, raw)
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
		return decodeLogRow(l, ns, dest[0], dest[i], attrs)
	}

	id := *dest[0].(*string)
	version := *dest[i].(*int64)
	updated := dest[i+1].(*time.Time).UTC()

	uri, err := xdb.NewURI(ns, l.schema, id)
	if err != nil {
		return xdb.Record{}, err
	}
	return xdb.NewRecordWithMeta(uri, version, updated, attrs...)
}

// scanned returns the value behind a destination of [layout.rowDest], or
// nil for NULL.
func scanned(dest any) any {
	switch p := dest.(type) {
	case *any:
		return *p
	case *[]byte:
		if *p == nil {
			return nil
		}
		return *p
	default:
		return nil
	}
}

// --- Column tables ---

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
		return nil, schemaViolation(uri, "schema %q has no field %q", l.schema, name)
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

// rowPut writes the whole row of rec with [Driver.putSQL], and probes the
// row when a conditional put writes nothing.
func (s *Driver) rowPut(ctx context.Context, tx pgx.Tx, l *layout, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()

	stmt, args, err := s.putSQL(l, rec, opts)
	if err != nil {
		return xdb.Record{}, err
	}

	batch := &pgx.Batch{}
	var (
		version int64
		updated time.Time
		written bool
	)
	batch.Queue(stmt, args...).QueryRow(func(row pgx.Row) error {
		err := row.Scan(&version, &updated)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		written = err == nil
		return err
	})
	var exists bool
	if opts.IfVersion != nil {
		queueExists(batch, l, uri.ID(), &exists)
	}
	if err := s.sendWrite(ctx, tx, batch); err != nil {
		return xdb.Record{}, err
	}

	if !written {
		if exists {
			return xdb.Record{}, conflict(uri.String(), *opts.IfVersion)
		}
		return xdb.Record{}, notFound(uri.String(), "record not found")
	}
	return rec.WithMeta(version, updated.UTC())
}

// putSQL returns the put statement of rec and its arguments. Without
// IfVersion it upserts. With IfVersion 0 it only inserts, and with another
// IfVersion it only updates that version, so that a conditional put that
// fails writes nothing. The event reads the new version from the CTE w.
func (s *Driver) putSQL(l *layout, rec xdb.Record, opts xdb.WriteOptions) (string, []any, error) {
	uri := rec.URI()

	b := newBuilder(s.d)
	id := b.bind(uri.ID())
	pc, err := s.putColumns(b, l, rec)
	if err != nil {
		return "", nil, err
	}

	now := s.now()
	nowMark := b.bind(now)
	cols := append([]string{"id"}, pc.cols...)
	cols = append(cols, "_version", "_updated")
	vals := append([]string{id}, pc.marks...)
	vals = append(vals, "1", nowMark)

	insert := "INSERT INTO " + l.table + " (" + strings.Join(cols, ", ") + ")" +
		" VALUES (" + strings.Join(vals, ", ") + ")"
	const returning = " RETURNING _version, _updated"

	var mutation string
	switch {
	case opts.IfVersion == nil:
		pc.updates = append(pc.updates,
			"_version = "+l.table+"._version + 1",
			"_updated = excluded._updated",
		)
		mutation = insert + " ON CONFLICT (id) DO UPDATE SET " + strings.Join(pc.updates, ", ") + returning
	case *opts.IfVersion == 0:
		mutation = insert + " ON CONFLICT (id) DO NOTHING" + returning
	default:
		pc.assigns = append(pc.assigns, "_version = _version + 1", "_updated = "+nowMark)
		mutation = "UPDATE " + l.table + " SET " + strings.Join(pc.assigns, ", ") +
			" WHERE id = " + id + " AND _version = " + b.bind(*opts.IfVersion) + returning
	}

	data, err := encodeAttrsJSON(recordAttrs(rec))
	if err != nil {
		return "", nil, err
	}
	event := eventFrom(b, xdb.EventPut, uri, "w._version", data, now, "FROM w")
	return withEvent(mutation, event, "SELECT _version, _updated FROM w"), b.args, nil
}

// putColumns is the column part of a put: every column of the layout, with
// its value bound, in the forms that INSERT, ON CONFLICT, and UPDATE need.
type putColumns struct {
	cols    []string // column names
	marks   []string // placeholders, one per column
	assigns []string // "col = $n"
	updates []string // "col = excluded.col"
}

// putColumns binds the value of every column of l for rec on b. A column
// that rec does not set is NULL.
func (s *Driver) putColumns(b *builder, l *layout, rec xdb.Record) (putColumns, error) {
	sets, err := l.split(rec)
	if err != nil {
		return putColumns{}, err
	}
	byCol := map[string]xdb.Value{}
	for _, cv := range sets {
		byCol[cv.col.name] = cv.val
	}

	var pc putColumns
	add := func(col string, arg any) {
		mark := b.bind(arg)
		pc.cols = append(pc.cols, col)
		pc.marks = append(pc.marks, mark)
		pc.assigns = append(pc.assigns, col+" = "+mark)
		pc.updates = append(pc.updates, col+" = excluded."+col)
	}

	for _, c := range l.columns {
		arg, err := s.d.EncodeValue(byCol[c.name])
		if err != nil {
			return putColumns{}, err
		}
		add(c.name, arg)
	}
	return pc, nil
}

// rowPatch updates the columns of rec, then reads the row back in the same
// batch.
func (s *Driver) rowPatch(ctx context.Context, tx pgx.Tx, l *layout, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	uri := rec.URI()

	sets, err := l.split(rec)
	if err != nil {
		return xdb.Record{}, err
	}

	b := newBuilder(s.d)
	var assigns []string
	for _, cv := range sets {
		arg, err := s.d.EncodeValue(cv.val)
		if err != nil {
			return xdb.Record{}, err
		}
		assigns = append(assigns, cv.col.name+" = "+b.bind(arg))
	}

	now := s.now()
	assigns = append(assigns,
		"_version = _version + 1",
		"_updated = "+b.bind(now),
	)

	mutation := "UPDATE " + l.table + " SET " + strings.Join(assigns, ", ") +
		" WHERE id = " + b.bind(uri.ID())
	if opts.IfVersion != nil {
		mutation += " AND _version = " + b.bind(*opts.IfVersion)
	}
	mutation += " RETURNING _version"

	data, err := encodeDiffJSON(recordAttrs(rec))
	if err != nil {
		return xdb.Record{}, err
	}
	event := eventFrom(b, xdb.EventPatch, uri, "w._version", data, now, "FROM w")
	stmt := withEvent(mutation, event, "SELECT _version FROM w")

	batch := &pgx.Batch{}
	written := false
	batch.Queue(stmt, b.args...).QueryRow(func(row pgx.Row) error {
		var version int64
		err := row.Scan(&version)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		written = err == nil
		return err
	})

	dest := l.rowDest()
	found := false
	batch.Queue(rowSQL(l), uri.ID()).QueryRow(func(row pgx.Row) error {
		err := row.Scan(dest...)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})

	if err := s.sendWrite(ctx, tx, batch); err != nil {
		return xdb.Record{}, err
	}

	if !written {
		if found && opts.IfVersion != nil {
			return xdb.Record{}, conflict(uri.String(), *opts.IfVersion)
		}
		return xdb.Record{}, notFound(uri.String(), "record not found")
	}
	return s.decodeRow(l, uri.NS(), dest)
}

func (s *Driver) rowField(ctx context.Context, q querier, l *layout, uri xdb.URI) (xdb.Value, error) {
	attr := uri.Attr()

	c, isColumn := l.byAttr[attr]
	if !isColumn {
		return xdb.Value{}, invalidArgument(uri.String(), "schema %q has no field %q", l.schema, attr)
	}

	dest := columnDest(c.kind)

	query := "SELECT " + c.name + " FROM " + l.table + " WHERE id = $1"
	err := q.QueryRow(ctx, query, uri.ID()).Scan(dest)
	if errors.Is(err, pgx.ErrNoRows) {
		return xdb.Value{}, notFound(uri.String(), "record not found")
	}
	if err != nil {
		return xdb.Value{}, s.classify(err)
	}

	raw := scanned(dest)
	if raw == nil {
		return xdb.Value{}, notFound(uri.String(), "attribute %q is not set", attr)
	}
	return s.d.DecodeValue(c.kind, raw)
}

// rowList reads one page and the total of the filter in one batch.
func (s *Driver) rowList(ctx context.Context, q querier, l *layout, ns string, opts xdb.ListOptions) (xdb.Page[xdb.Record], error) {
	resolve := l.resolver("")

	order, err := compileOrder(opts.OrderBy, resolve)
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	b := newBuilder(s.d)
	where, err := pageClause(b, l, opts)
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}
	query := "SELECT " + strings.Join(l.selectList(""), ", ") + " FROM " + l.table + where +
		" ORDER BY " + order + limitOffset(b, sqlstore.Lookahead(opts))

	cb := newBuilder(s.d)
	countWhere, err := whereClause(cb, opts.Filter, resolve, "")
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	batch := &pgx.Batch{}
	var recs []xdb.Record
	batch.Queue(query, b.args...).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			dest := l.rowDest()
			if err := rows.Scan(dest...); err != nil {
				return err
			}
			rec, err := s.decodeRow(l, ns, dest)
			if err != nil {
				return err
			}
			recs = append(recs, rec)
		}
		return rows.Err()
	})
	total := new(int64)
	if !opts.SkipTotal {
		total = queueCount(batch, "SELECT COUNT(*) FROM "+l.table+countWhere, cb.args)
	}

	if err := s.sendBatch(ctx, q, batch); err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	// The cursor needs the stored values, so it comes before the expansion.
	recs, next, cursor := sqlstore.CutPage(recs, opts)
	if len(opts.Expand) > 0 {
		recs, err = s.expandMany(ctx, q, l, recs, opts.Expand)
		if err != nil {
			return xdb.Page[xdb.Record]{}, err
		}
	}
	return xdb.NewPageWithCursor(recs, int(*total), next, cursor), nil
}

// pageClause returns the WHERE clause of a page: opts.Filter and, with
// opts.After, the rows after the cursor.
func pageClause(b *builder, l *layout, opts xdb.ListOptions) (string, error) {
	resolve := l.resolver("")
	if opts.After == "" {
		return whereClause(b, opts.Filter, resolve, "")
	}

	c, err := sqlstore.ParseCursor(opts.After, opts.OrderBy)
	if err != nil {
		return "", err
	}
	k := sqlstore.Keyset{
		Cursor:   c,
		Resolve:  resolve,
		Nullable: l.nullable,
		NullsLow: false,
		Bind:     b.bindValue,
	}
	after, err := k.SQL()
	if err != nil {
		return "", err
	}
	return whereClause(b, opts.Filter, resolve, after)
}

// queueCount queues a COUNT(*) query on b and returns where its result
// lands.
func queueCount(b *pgx.Batch, query string, args []any) *int64 {
	n := new(int64)
	b.Queue(query, args...).QueryRow(func(row pgx.Row) error {
		return row.Scan(n)
	})
	return n
}

// whereClause returns " WHERE <cond>" for base and filter, joined by AND, or
// "" when both are empty.
func whereClause(b *builder, filter *xdb.Filter, resolve fieldResolver, base string) (string, error) {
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

// expand replaces the ID of each named single edge of rec with a JSON object
// of its target record. It reads every target with [Driver.readMany].
func (s *Driver) expand(ctx context.Context, q querier, l *layout, rec xdb.Record, names []string) (xdb.Record, error) {
	expanded, err := s.expandMany(ctx, q, l, []xdb.Record{rec}, names)
	if err != nil {
		return xdb.Record{}, err
	}
	return expanded[0], nil
}

// expandMany hydrates the named single edges across all records in recs using
// one batched [Driver.readMany] pass.
func (s *Driver) expandMany(
	ctx context.Context,
	q querier,
	l *layout,
	recs []xdb.Record,
	names []string,
) ([]xdb.Record, error) {
	edges := make([]xdb.EdgeDef, len(names))
	for i, name := range names {
		e, ok := l.def.Edge(name)
		if !ok || e.Cardinality() != xdb.Single {
			uri := l.def.URI().String()
			if len(recs) > 0 {
				uri = recs[0].URI().String()
			}
			return nil, invalidArgument(uri, "cannot expand %q: not a single edge", name)
		}
		edges[i] = e
	}
	if len(recs) == 0 {
		return recs, nil
	}

	ns := recs[0].URI().NS()
	var targets []xdb.URI
	seen := map[xdb.URI]bool{}
	for _, rec := range recs {
		for i, name := range names {
			idVal, ok := rec.Get(name)
			if !ok {
				continue
			}
			id, err := idVal.AsString()
			if err != nil || id == "" {
				continue
			}
			target, err := xdb.NewURI(ns, edges[i].Target(), id)
			if err != nil {
				return nil, err
			}
			if !seen[target] {
				seen[target] = true
				targets = append(targets, target)
			}
		}
	}
	if len(targets) == 0 {
		return recs, nil
	}

	linked, err := s.readMany(ctx, q, ns, targets)
	if err != nil {
		return nil, err
	}
	if len(linked) == 0 {
		return recs, nil
	}

	docs := make(map[string]xdb.Value, len(linked))
	for key, lr := range linked {
		idAttr, err := xdb.NewAttrValue("id", xdb.StringVal(lr.URI().ID()))
		if err != nil {
			return nil, err
		}
		doc, err := encodeAttrsJSON(append(recordAttrs(lr), idAttr))
		if err != nil {
			return nil, err
		}
		docs[key] = xdb.JSONVal(doc)
	}

	out := make([]xdb.Record, len(recs))
	for rIdx, rec := range recs {
		attrs := make(map[string]xdb.Value, rec.Len())
		for name, v := range rec.Attrs() {
			attrs[name] = v
		}
		changed := false
		for i, name := range names {
			idVal, ok := attrs[name]
			if !ok {
				continue
			}
			id, err := idVal.AsString()
			if err != nil || id == "" {
				continue
			}
			target, err := xdb.NewURI(ns, edges[i].Target(), id)
			if err != nil {
				return nil, err
			}
			if docVal, ok := docs[target.String()]; ok {
				attrs[name] = docVal
				changed = true
			}
		}
		if !changed {
			out[rIdx] = rec
			continue
		}
		list := make([]xdb.AttrValue, 0, len(attrs))
		for name, v := range attrs {
			av, err := xdb.NewAttrValue(name, v)
			if err != nil {
				return nil, err
			}
			list = append(list, av)
		}
		expanded, err := xdb.NewRecordWithMeta(rec.URI(), rec.Version(), rec.Updated(), list...)
		if err != nil {
			return nil, err
		}
		out[rIdx] = expanded
	}
	return out, nil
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
