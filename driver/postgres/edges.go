package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// DefaultMaxDepth is the hop limit of [Driver.Walk] when
// [xdb.WalkOptions.MaxDepth] is <= 0.
const DefaultMaxDepth = 16

// A [xdb.Single] edge is the <edge>_id column of the owner table. A
// [xdb.Many] edge is a row (src, rel, dst, props, _updated) of the owner's
// <schema>_edges table. dst holds the target ID for a typed edge. For a
// polymorphic "*" edge it holds "schema/id" in the owner namespace, or the
// full URI xdb://ns/schema/id in another namespace.

// Link creates or updates the edge from src to dst, with the times of props
// truncated to microseconds. A single edge sets the <edge>_id column and
// takes no props. The edge write, its event, and pg_notify go in one batch.
// Errors match [xdb.ErrInvalidArgument] or [xdb.ErrNotFound].
func (s *Driver) Link(ctx context.Context, src xdb.URI, edge string, dst xdb.URI, props []xdb.AttrValue) error {
	if err := requireRecord(src); err != nil {
		return err
	}
	if err := requireRecord(dst); err != nil {
		return err
	}
	props, err := truncateProps(props)
	if err != nil {
		return err
	}

	ns := src.NS()
	return s.write(ctx, ns, func(tx pgx.Tx) error {
		def, err := s.schema(ctx, tx, src)
		if err != nil {
			return err
		}
		e, err := edgeOf(def, edge)
		if err != nil {
			return err
		}
		key, err := encodeDst(ns, edge, e, dst)
		if err != nil {
			return err
		}

		if e.Cardinality() == xdb.Single {
			if len(props) > 0 {
				return invalidArgument(src.String(), "single edge %q takes no props", edge)
			}
			return s.withRollups(ctx, tx, newLayout(def), []string{src.ID()}, func() error {
				return s.setSingle(ctx, tx, src, edge, dst, key)
			})
		}

		doc, err := encodeAttrsJSON(props)
		if err != nil {
			return err
		}
		data, err := linkEventData(edge, dst, doc)
		if err != nil {
			return err
		}
		now := s.now()

		batch := &pgx.Batch{}
		batch.Queue(
			"INSERT INTO "+edgesTable(src.Schema())+" (src, rel, dst, props, _updated)"+
				" VALUES ($1, $2, $3, $4, $5)"+
				" ON CONFLICT (src, rel, dst) DO UPDATE SET props = excluded.props, _updated = excluded._updated",
			src.ID(), edge, key, jsonArg(doc), now,
		)
		eb := newBuilder(s.d)
		batch.Queue(eventValues(eb, xdb.EventLink, src, 0, data, now), eb.args...)

		return s.sendWrite(ctx, tx, batch)
	})
}

// setSingle sets the single edge column of src to key and bumps its version,
// with the event chained to the update.
func (s *Driver) setSingle(ctx context.Context, tx pgx.Tx, src xdb.URI, edge string, dst xdb.URI, key string) error {
	data, err := linkEventData(edge, dst, nil)
	if err != nil {
		return err
	}
	now := s.now()

	b := newBuilder(s.d)
	mutation := "UPDATE " + quoteIdent(src.Schema()) +
		" SET " + quoteIdent(sqlstore.SingleEdgeColumn(edge)) + " = " + b.bind(key) +
		", _version = _version + 1, _updated = " + b.bind(now) +
		" WHERE id = " + b.bind(src.ID()) +
		" RETURNING _version"
	event := eventFrom(b, xdb.EventLink, src, "w._version", data, now, "FROM w")

	written, err := s.sendChained(ctx, tx, withEvent(mutation, event, "SELECT count(*) FROM w"), b.args)
	if err != nil {
		return err
	}
	if !written {
		return notFound(src.String(), "record not found")
	}
	return nil
}

// Unlink removes the edge from src to dst, with the event chained to the
// removal. Errors match [xdb.ErrNotFound] when the edge does not exist.
func (s *Driver) Unlink(ctx context.Context, src xdb.URI, edge string, dst xdb.URI) error {
	if err := requireRecord(src); err != nil {
		return err
	}
	if err := requireRecord(dst); err != nil {
		return err
	}

	ns := src.NS()
	return s.write(ctx, ns, func(tx pgx.Tx) error {
		def, err := s.schema(ctx, tx, src)
		if err != nil {
			return err
		}
		e, err := edgeOf(def, edge)
		if err != nil {
			return err
		}
		key, err := encodeDst(ns, edge, e, dst)
		if err != nil {
			return err
		}
		data, err := linkEventData(edge, dst, nil)
		if err != nil {
			return err
		}
		now := s.now()

		b := newBuilder(s.d)
		var mutation, version string
		if e.Cardinality() == xdb.Single {
			col := quoteIdent(sqlstore.SingleEdgeColumn(edge))
			mutation = "UPDATE " + quoteIdent(src.Schema()) +
				" SET " + col + " = NULL, _version = _version + 1, _updated = " + b.bind(now) +
				" WHERE id = " + b.bind(src.ID()) +
				" AND " + col + " = " + b.bind(key) +
				" RETURNING _version"
			version = "w._version"
		} else {
			mutation = "DELETE FROM " + edgesTable(src.Schema()) +
				" WHERE src = " + b.bind(src.ID()) +
				" AND rel = " + b.bind(edge) +
				" AND dst = " + b.bind(key) +
				" RETURNING src"
			version = "NULL"
		}
		event := eventFrom(b, xdb.EventUnlink, src, version, data, now, "FROM w")

		return s.withRollups(ctx, tx, newLayout(def), []string{src.ID()}, func() error {
			written, err := s.sendChained(ctx, tx, withEvent(mutation, event, "SELECT count(*) FROM w"), b.args)
			if err != nil {
				return err
			}
			if !written {
				return notFound(src.String(), "no %s edge to %s", edge, key)
			}
			return nil
		})
	})
}

// sendChained sends stmt, a [withEvent] statement that selects count(*)
// from w, as one write batch, and reports whether w matched a row.
func (s *Driver) sendChained(ctx context.Context, tx pgx.Tx, stmt string, args []any) (bool, error) {
	batch := &pgx.Batch{}
	var n int64
	batch.Queue(stmt, args...).QueryRow(func(row pgx.Row) error {
		return row.Scan(&n)
	})
	if err := s.sendWrite(ctx, tx, batch); err != nil {
		return false, err
	}
	return n > 0, nil
}

// Neighbors lists the outbound links of src along edge. With
// opts.IncludeRecords on a typed edge to a column table it joins the target
// table, and opts.Filter and opts.OrderBy apply to the target columns in SQL.
// Otherwise they apply in memory to the hydrated record or, without
// IncludeRecords, to the edge props.
func (s *Driver) Neighbors(ctx context.Context, src xdb.URI, edge string, opts xdb.ListOptions) (xdb.Page[xdb.Link], error) {
	if err := requireRecord(src); err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	ns := src.NS()
	q, err := s.conn(ctx, ns)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	def, err := s.schema(ctx, q, src)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}
	e, err := edgeOf(def, edge)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	if e.Cardinality() == xdb.Single {
		return s.singleNeighbors(ctx, q, src, edge, e, opts)
	}

	toLink := func(key string, updated time.Time, props []xdb.AttrValue) (xdb.Link, error) {
		dst, err := decodeDst(ns, e, key)
		if err != nil {
			return xdb.Link{}, err
		}
		return xdb.NewLink(src, edge, dst, updated, props...)
	}

	spec := edgeQuery{
		table:  edgesTable(src.Schema()),
		keyCol: "dst",
		where: func(b *builder, p string) string {
			return p + "src = " + b.bind(src.ID()) + " AND " + p + "rel = " + b.bind(edge)
		},
		toLink: toLink,
		other:  xdb.Link.Dst,
	}

	if opts.IncludeRecords && e.Target() != "*" {
		target, err := xdb.NewURI(ns, e.Target(), "")
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		tdef, err := s.schema(ctx, q, target)
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}

		tl := newLayout(tdef)
		if !tl.kv {
			return s.joinedLinks(ctx, q, spec, tl, ns, opts)
		}
	}
	return s.plainLinks(ctx, q, spec, ns, opts)
}

func (s *Driver) singleNeighbors(
	ctx context.Context,
	q querier,
	src xdb.URI,
	edge string,
	e xdb.EdgeDef,
	opts xdb.ListOptions,
) (xdb.Page[xdb.Link], error) {
	query := "SELECT " + quoteIdent(sqlstore.SingleEdgeColumn(edge)) + ", _updated FROM " + quoteIdent(src.Schema()) +
		" WHERE id = $1"

	var (
		key     *string
		updated time.Time
	)
	err := q.QueryRow(ctx, query, src.ID()).Scan(&key, &updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return xdb.Page[xdb.Link]{}, notFound(src.String(), "record not found")
	}
	if err != nil {
		return xdb.Page[xdb.Link]{}, s.classify(err)
	}

	var links []xdb.Link
	if key != nil {
		dst, err := xdb.NewURI(src.NS(), e.Target(), *key)
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		link, err := xdb.NewLink(src, edge, dst, updated.UTC())
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		links = append(links, link)
	}

	if opts.IncludeRecords {
		links, err = s.hydrate(ctx, q, src.NS(), links, xdb.Link.Dst)
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
	}
	return filterSortPage(links, linkRecord(xdb.Link.Dst), opts)
}

// Backlinks lists the inbound links to dst along edge of the schema
// ownerSchema, in the namespace of ownerSchema. With opts.IncludeRecords on a
// column table it joins the owner table, and opts.Filter and opts.OrderBy
// apply to the owner columns in SQL.
func (s *Driver) Backlinks(
	ctx context.Context,
	dst xdb.URI,
	ownerSchema xdb.URI,
	edge string,
	opts xdb.ListOptions,
) (xdb.Page[xdb.Link], error) {
	if err := requireRecord(dst); err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	ns := ownerSchema.NS()
	q, err := s.conn(ctx, ns)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	odef, err := s.schema(ctx, q, ownerSchema.SchemaURI())
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}
	e, err := edgeOf(odef, edge)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}
	key, err := encodeDst(ns, edge, e, dst)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	ol := newLayout(odef)
	if e.Cardinality() == xdb.Single {
		return s.singleBacklinks(ctx, q, ol, ns, dst, edge, key, opts)
	}

	owner := ownerSchema.Schema()
	spec := edgeQuery{
		table:  edgesTable(owner),
		keyCol: "src",
		where: func(b *builder, p string) string {
			return p + "rel = " + b.bind(edge) + " AND " + p + "dst = " + b.bind(key)
		},
		toLink: func(id string, updated time.Time, props []xdb.AttrValue) (xdb.Link, error) {
			src, err := xdb.NewURI(ns, owner, id)
			if err != nil {
				return xdb.Link{}, err
			}
			return xdb.NewLink(src, edge, dst, updated, props...)
		},
		other: xdb.Link.Src,
	}

	if opts.IncludeRecords && !ol.kv {
		return s.joinedLinks(ctx, q, spec, ol, ns, opts)
	}
	return s.plainLinks(ctx, q, spec, ns, opts)
}

// singleBacklinks lists the owner rows whose single edge column holds key,
// with the page and its total in one batch.
func (s *Driver) singleBacklinks(
	ctx context.Context,
	q querier,
	ol *layout,
	ns string,
	dst xdb.URI,
	edge string,
	key string,
	opts xdb.ListOptions,
) (xdb.Page[xdb.Link], error) {
	resolve := ol.resolver("")
	col := quoteIdent(sqlstore.SingleEdgeColumn(edge))

	order, err := compileOrder(opts.OrderBy, resolve)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	b := newBuilder(s.d)
	where, err := whereClause(b, opts.Filter, resolve, col+" = "+b.bind(key))
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}
	query := "SELECT " + strings.Join(ol.selectList(""), ", ") + " FROM " + ol.table + where +
		" ORDER BY " + order + limitOffset(b, opts)

	cb := newBuilder(s.d)
	countWhere, err := whereClause(cb, opts.Filter, resolve, col+" = "+cb.bind(key))
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	batch := &pgx.Batch{}
	var links []xdb.Link
	batch.Queue(query, b.args...).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			dest := ol.rowDest()
			if err := rows.Scan(dest...); err != nil {
				return err
			}
			rec, err := s.decodeRow(ol, ns, dest)
			if err != nil {
				return err
			}

			link, err := xdb.NewLink(rec.URI(), edge, dst, rec.Updated())
			if err != nil {
				return err
			}
			if opts.IncludeRecords {
				link = link.WithRecord(rec)
			}
			links = append(links, link)
		}
		return rows.Err()
	})
	total := queueCount(batch, "SELECT COUNT(*) FROM "+ol.table+countWhere, cb.args)

	if err := s.sendBatch(ctx, q, batch); err != nil {
		return xdb.Page[xdb.Link]{}, err
	}
	return xdb.NewPage(links, int(*total), nextOffset(opts.Offset, len(links), int(*total))), nil
}

// edgeQuery describes one side of a many edge table: the key column of the
// other end, the condition that selects the rows, and how a row becomes a
// [xdb.Link].
type edgeQuery struct {
	table  string                                 // quoted edges table
	keyCol string                                 // "dst" for Neighbors, "src" for Backlinks
	where  func(b *builder, prefix string) string // prefix is "" or "e."
	toLink func(key string, updated time.Time, props []xdb.AttrValue) (xdb.Link, error)
	other  func(xdb.Link) xdb.URI // the end that IncludeRecords hydrates
}

// plainLinks reads edge rows without a join. With no filter, order, or
// IncludeRecords it pages in SQL, with the page and its total in one batch.
// Otherwise it reads every row and filters, sorts, and pages in memory.
func (s *Driver) plainLinks(ctx context.Context, q querier, spec edgeQuery, ns string, opts xdb.ListOptions) (xdb.Page[xdb.Link], error) {
	inSQL := opts.Filter == nil && len(opts.OrderBy) == 0 && !opts.IncludeRecords

	b := newBuilder(s.d)
	cond := spec.where(b, "")
	query := "SELECT " + spec.keyCol + ", props, _updated FROM " + spec.table +
		" WHERE " + cond +
		" ORDER BY " + spec.keyCol + " ASC"
	if inSQL {
		query += limitOffset(b, opts)
	}

	batch := &pgx.Batch{}
	var links []xdb.Link
	batch.Queue(query, b.args...).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var (
				key     string
				props   []byte
				updated time.Time
			)
			if err := rows.Scan(&key, &props, &updated); err != nil {
				return err
			}
			link, err := edgeLink(spec, key, props, updated)
			if err != nil {
				return err
			}
			links = append(links, link)
		}
		return rows.Err()
	})

	var total *int64
	if inSQL {
		cb := newBuilder(s.d)
		countQuery := "SELECT COUNT(*) FROM " + spec.table + " WHERE " + spec.where(cb, "")
		total = queueCount(batch, countQuery, cb.args)
	}

	if err := s.sendBatch(ctx, q, batch); err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	if inSQL {
		return xdb.NewPage(links, int(*total), nextOffset(opts.Offset, len(links), int(*total))), nil
	}

	if opts.IncludeRecords {
		var err error
		links, err = s.hydrate(ctx, q, ns, links, spec.other)
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
	}
	return filterSortPage(links, linkRecord(spec.other), opts)
}

// joinedLinks reads edge rows joined with the record table of rl on the key
// column, so that the filter, order, and page apply in SQL. The page and its
// total go in one batch.
func (s *Driver) joinedLinks(
	ctx context.Context,
	q querier,
	spec edgeQuery,
	rl *layout,
	ns string,
	opts xdb.ListOptions,
) (xdb.Page[xdb.Link], error) {
	resolve := rl.resolver("r")

	order, err := compileOrder(opts.OrderBy, resolve)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	from := " FROM " + spec.table + " e JOIN " + rl.table + " r ON r.id = e." + spec.keyCol

	b := newBuilder(s.d)
	where, err := whereClause(b, opts.Filter, resolve, spec.where(b, "e."))
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}
	query := "SELECT e." + spec.keyCol + ", e.props, e._updated, " + strings.Join(rl.selectList("r"), ", ") +
		from + where +
		" ORDER BY " + order + limitOffset(b, opts)

	cb := newBuilder(s.d)
	countWhere, err := whereClause(cb, opts.Filter, resolve, spec.where(cb, "e."))
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	batch := &pgx.Batch{}
	var links []xdb.Link
	batch.Queue(query, b.args...).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var (
				key     string
				props   []byte
				updated time.Time
			)
			recDest := rl.rowDest()
			dest := append([]any{&key, &props, &updated}, recDest...)
			if err := rows.Scan(dest...); err != nil {
				return err
			}

			link, err := edgeLink(spec, key, props, updated)
			if err != nil {
				return err
			}
			rec, err := s.decodeRow(rl, ns, recDest)
			if err != nil {
				return err
			}
			links = append(links, link.WithRecord(rec))
		}
		return rows.Err()
	})
	total := queueCount(batch, "SELECT COUNT(*)"+from+countWhere, cb.args)

	if err := s.sendBatch(ctx, q, batch); err != nil {
		return xdb.Page[xdb.Link]{}, err
	}
	return xdb.NewPage(links, int(*total), nextOffset(opts.Offset, len(links), int(*total))), nil
}

// edgeLink decodes one scanned edge row (key, props, _updated).
func edgeLink(spec edgeQuery, key string, props []byte, updated time.Time) (xdb.Link, error) {
	attrs, err := decodeAttrsJSON(props)
	if err != nil {
		return xdb.Link{}, err
	}
	return spec.toLink(key, updated.UTC(), attrs)
}

// hydrate attaches the record at other(link) to each link whose record is in
// namespace ns and exists. It reads the records with [Driver.readMany].
// Links to other namespaces are weak references and stay bare.
func (s *Driver) hydrate(ctx context.Context, q querier, ns string, links []xdb.Link, other func(xdb.Link) xdb.URI) ([]xdb.Link, error) {
	var uris []xdb.URI
	for _, l := range links {
		target := other(l)
		if target.NS() == ns {
			uris = append(uris, target)
		}
	}

	recs, err := s.readMany(ctx, q, ns, uris)
	if err != nil {
		return nil, err
	}

	out := make([]xdb.Link, 0, len(links))
	for _, l := range links {
		target := other(l)
		rec, ok := recs[target.String()]
		if target.NS() != ns || !ok {
			out = append(out, l)
			continue
		}
		out = append(out, l.WithRecord(rec))
	}
	return out, nil
}

// linkRecord returns the record that an in-memory filter and order see for a
// link: the hydrated record, or the edge props at the URI of the other end.
func linkRecord(other func(xdb.Link) xdb.URI) func(xdb.Link) xdb.Record {
	return func(l xdb.Link) xdb.Record {
		if rec, ok := l.Record(); ok {
			return rec
		}

		var props []xdb.AttrValue
		for name, v := range l.Props() {
			av, err := xdb.NewAttrValue(name, v)
			if err == nil {
				props = append(props, av)
			}
		}
		rec, _ := xdb.NewRecordWithMeta(other(l), 0, l.Updated(), props...)
		return rec
	}
}

// Walk returns the records reachable from src along edge within
// opts.MaxDepth hops ([DefaultMaxDepth] when <= 0), each once with its
// minimum depth, ordered by depth and URI. A many edge whose target is the
// schema of src runs [dialect.WalkSQL]. Other edges run a cycle-safe
// breadth-first search over [Driver.Neighbors] that does not expand records
// in other namespaces.
func (s *Driver) Walk(ctx context.Context, src xdb.URI, edge string, opts xdb.WalkOptions) ([]xdb.WalkNode, error) {
	if err := requireRecord(src); err != nil {
		return nil, err
	}

	depth := opts.MaxDepth
	if depth <= 0 {
		depth = DefaultMaxDepth
	}

	q, err := s.conn(ctx, src.NS())
	if err != nil {
		return nil, err
	}
	def, err := s.schema(ctx, q, src)
	if err != nil {
		return nil, err
	}
	e, err := edgeOf(def, edge)
	if err != nil {
		return nil, err
	}

	selfMany := e.Cardinality() == xdb.Many && e.Target() == src.Schema()
	if selfMany {
		return s.walkSQL(ctx, q, src, edge, depth)
	}
	return s.walkBFS(ctx, src, edge, depth)
}

func (s *Driver) walkSQL(ctx context.Context, q querier, src xdb.URI, edge string, depth int) ([]xdb.WalkNode, error) {
	query := s.d.WalkSQL(sqlstore.EdgesTable(src.Schema()), depth)

	rows, err := q.Query(ctx, query, src.ID(), edge)
	if err != nil {
		return nil, s.classify(err)
	}
	defer rows.Close()

	var nodes []xdb.WalkNode
	for rows.Next() {
		var (
			id string
			d  int64
		)
		if err := rows.Scan(&id, &d); err != nil {
			return nil, s.classify(err)
		}

		uri, err := xdb.NewURI(src.NS(), src.Schema(), id)
		if err != nil {
			return nil, err
		}
		node, err := xdb.NewWalkNode(uri, int(d))
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return nil, s.classify(err)
	}
	return nodes, nil
}

func (s *Driver) walkBFS(ctx context.Context, src xdb.URI, edge string, depth int) ([]xdb.WalkNode, error) {
	visited := map[string]bool{src.String(): true}
	frontier := []xdb.URI{src}

	var nodes []xdb.WalkNode
	for d := 1; d <= depth && len(frontier) > 0; d++ {
		var next []xdb.URI
		for _, node := range frontier {
			if node.NS() != src.NS() {
				continue
			}

			page, err := s.Neighbors(ctx, node, edge, xdb.ListOptions{})
			skip := errors.Is(err, xdb.ErrNotFound) || errors.Is(err, xdb.ErrInvalidArgument)
			if skip {
				continue
			}
			if err != nil {
				return nil, err
			}

			for l := range page.All() {
				dst := l.Dst()
				if visited[dst.String()] {
					continue
				}
				visited[dst.String()] = true

				n, err := xdb.NewWalkNode(dst, d)
				if err != nil {
					return nil, err
				}
				nodes = append(nodes, n)
				next = append(next, dst)
			}
		}
		frontier = next
	}

	slices.SortStableFunc(nodes, func(a, b xdb.WalkNode) int {
		if a.Depth() != b.Depth() {
			return a.Depth() - b.Depth()
		}
		return strings.Compare(a.URI().String(), b.URI().String())
	})
	return nodes, nil
}

// --- Edge helpers ---

func edgeOf(def xdb.SchemaDef, edge string) (xdb.EdgeDef, error) {
	e, ok := def.Edge(edge)
	if !ok {
		return xdb.EdgeDef{}, invalidArgument(def.URI().String(), "schema %q has no edge %q", def.URI().Schema(), edge)
	}
	return e, nil
}

// encodeDst returns the stored key of dst for edge e of a schema in
// namespace ns. A typed edge must target a record of its target schema in
// ns. Errors match [xdb.ErrInvalidArgument].
func encodeDst(ns, edge string, e xdb.EdgeDef, dst xdb.URI) (string, error) {
	if e.Target() == "*" {
		if dst.NS() == ns {
			return dst.Schema() + "/" + dst.ID(), nil
		}
		return dst.String(), nil
	}

	wrongTarget := dst.NS() != ns || dst.Schema() != e.Target()
	if wrongTarget {
		return "", invalidArgument(dst.String(), "edge %q targets %s records in the same namespace", edge, e.Target())
	}
	return dst.ID(), nil
}

// decodeDst is the inverse of [encodeDst].
func decodeDst(ns string, e xdb.EdgeDef, key string) (xdb.URI, error) {
	if e.Target() != "*" {
		return xdb.NewURI(ns, e.Target(), key)
	}
	if strings.HasPrefix(key, "xdb://") {
		return xdb.ParseURI(key)
	}

	schema, id, _ := strings.Cut(key, "/")
	return xdb.NewURI(ns, schema, id)
}

// linkEventData returns the data of a link or unlink event.
func linkEventData(edge string, dst xdb.URI, props json.RawMessage) (json.RawMessage, error) {
	return json.Marshal(struct {
		Edge  string          `json:"edge"`
		Dst   string          `json:"dst"`
		Props json.RawMessage `json:"props,omitempty"`
	}{
		Edge:  edge,
		Dst:   dst.String(),
		Props: props,
	})
}
