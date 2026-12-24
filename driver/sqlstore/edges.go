package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// DefaultMaxDepth is the hop limit of [Store.Walk] when
// [xdb.WalkOptions.MaxDepth] is <= 0.
const DefaultMaxDepth = 16

// A [xdb.Single] edge is the <edge>_id column of the owner table. A
// [xdb.Many] edge is a row (src, rel, dst, props, _updated) of the owner's
// <schema>_edges table. dst holds the target ID for a typed edge. For a
// polymorphic "*" edge it holds "schema/id" in the owner namespace, or the
// full URI xdb://ns/schema/id in another namespace.

// Link creates or updates the edge from src to dst. A single edge sets the
// <edge>_id column and takes no props.
// Errors match [xdb.ErrInvalidArgument] or [xdb.ErrNotFound].
func (s *Store) Link(ctx context.Context, src xdb.URI, edge string, dst xdb.URI, props []xdb.AttrValue) error {
	if err := requireRecord(src); err != nil {
		return err
	}
	if err := requireRecord(dst); err != nil {
		return err
	}

	ns := src.NS()
	return s.write(ctx, ns, func(q execer) error {
		def, err := s.schema(ctx, q, src)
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
			return s.withRollups(ctx, q, newLayout(def), []string{src.ID()}, func() error {
				return s.setSingle(ctx, q, src, edge, dst, key)
			})
		}

		doc, err := encodeAttrsJSON(props)
		if err != nil {
			return err
		}
		now, err := s.encodeNow()
		if err != nil {
			return err
		}

		b := newBuilder(s.dialect)
		query := "INSERT INTO " + EdgesTable(src.Schema()) + " (src, rel, dst, props, _updated)" +
			" VALUES (" + b.binds(src.ID(), edge, key, jsonArg(doc), now) + ")" +
			" ON CONFLICT (src, rel, dst) DO UPDATE SET props = excluded.props, _updated = excluded._updated"
		if _, err := q.ExecContext(ctx, query, b.args...); err != nil {
			return s.classify(err)
		}

		data, err := linkEventData(edge, dst, doc)
		if err != nil {
			return err
		}
		return s.appendEvent(ctx, q, xdb.EventLink, src, 0, data)
	})
}

// setSingle sets the single edge column of src to key and bumps its version.
func (s *Store) setSingle(ctx context.Context, q execer, src xdb.URI, edge string, dst xdb.URI, key string) error {
	now, err := s.encodeNow()
	if err != nil {
		return err
	}

	b := newBuilder(s.dialect)
	query := "UPDATE " + src.Schema() +
		" SET " + SingleEdgeColumn(edge) + " = " + b.bind(key) +
		", _version = _version + 1, _updated = " + b.bind(now) +
		" WHERE id = " + b.bind(src.ID()) +
		" RETURNING _version"

	version, err := s.scanVersion(q.QueryRowContext(ctx, query, b.args...))
	if errors.Is(err, sql.ErrNoRows) {
		return notFound(src.String(), "record not found")
	}
	if err != nil {
		return err
	}

	data, err := linkEventData(edge, dst, nil)
	if err != nil {
		return err
	}
	return s.appendEvent(ctx, q, xdb.EventLink, src, version, data)
}

// Unlink removes the edge from src to dst. Errors match [xdb.ErrNotFound]
// when the edge does not exist.
func (s *Store) Unlink(ctx context.Context, src xdb.URI, edge string, dst xdb.URI) error {
	if err := requireRecord(src); err != nil {
		return err
	}
	if err := requireRecord(dst); err != nil {
		return err
	}

	ns := src.NS()
	return s.write(ctx, ns, func(q execer) error {
		def, err := s.schema(ctx, q, src)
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

		var version int64
		err = s.withRollups(ctx, q, newLayout(def), []string{src.ID()}, func() error {
			version, err = s.removeEdge(ctx, q, src, edge, e, key)
			return err
		})
		if err != nil {
			return err
		}

		data, err := linkEventData(edge, dst, nil)
		if err != nil {
			return err
		}
		return s.appendEvent(ctx, q, xdb.EventUnlink, src, version, data)
	})
}

// removeEdge deletes one edge and returns the new version of src for a
// single edge, or 0 for a many edge.
func (s *Store) removeEdge(ctx context.Context, q execer, src xdb.URI, edge string, e xdb.EdgeDef, key string) (int64, error) {
	missing := notFound(src.String(), "no %s edge to %s", edge, key)

	if e.Cardinality() == xdb.Single {
		now, err := s.encodeNow()
		if err != nil {
			return 0, err
		}

		col := SingleEdgeColumn(edge)
		b := newBuilder(s.dialect)
		query := "UPDATE " + src.Schema() +
			" SET " + col + " = NULL, _version = _version + 1, _updated = " + b.bind(now) +
			" WHERE id = " + b.bind(src.ID()) +
			" AND " + col + " = " + b.bind(key) +
			" RETURNING _version"

		version, err := s.scanVersion(q.QueryRowContext(ctx, query, b.args...))
		if errors.Is(err, sql.ErrNoRows) {
			return 0, missing
		}
		return version, err
	}

	b := newBuilder(s.dialect)
	query := "DELETE FROM " + EdgesTable(src.Schema()) +
		" WHERE src = " + b.bind(src.ID()) +
		" AND rel = " + b.bind(edge) +
		" AND dst = " + b.bind(key)

	res, err := q.ExecContext(ctx, query, b.args...)
	if err != nil {
		return 0, s.classify(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, s.classify(err)
	}
	if n == 0 {
		return 0, missing
	}
	return 0, nil
}

// Neighbors lists the outbound links of src along edge. With
// opts.IncludeRecords on a typed edge to a column table it joins the target
// table, and opts.Filter and opts.OrderBy apply to the target columns in SQL.
// Otherwise they apply in memory to the hydrated record or, without
// IncludeRecords, to the edge props.
func (s *Store) Neighbors(ctx context.Context, src xdb.URI, edge string, opts xdb.ListOptions) (xdb.Page[xdb.Link], error) {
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
		table:  EdgesTable(src.Schema()),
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

func (s *Store) singleNeighbors(
	ctx context.Context,
	q execer,
	src xdb.URI,
	edge string,
	e xdb.EdgeDef,
	opts xdb.ListOptions,
) (xdb.Page[xdb.Link], error) {
	b := newBuilder(s.dialect)
	query := "SELECT " + SingleEdgeColumn(edge) + ", _updated FROM " + src.Schema() +
		" WHERE id = " + b.bind(src.ID())

	var keyRaw, updRaw any
	err := q.QueryRowContext(ctx, query, b.args...).Scan(&keyRaw, &updRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return xdb.Page[xdb.Link]{}, notFound(src.String(), "record not found")
	}
	if err != nil {
		return xdb.Page[xdb.Link]{}, s.classify(err)
	}

	var links []xdb.Link
	if key, ok := rawBytes(keyRaw); ok {
		updated, err := s.decodeTime(updRaw)
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		dst, err := xdb.NewURI(src.NS(), e.Target(), string(key))
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		link, err := xdb.NewLink(src, edge, dst, updated)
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
func (s *Store) Backlinks(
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
		table:  EdgesTable(owner),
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

// singleBacklinks lists the owner rows whose single edge column holds key.
func (s *Store) singleBacklinks(
	ctx context.Context,
	q execer,
	ol *layout,
	ns string,
	dst xdb.URI,
	edge string,
	key string,
	opts xdb.ListOptions,
) (xdb.Page[xdb.Link], error) {
	resolve := ol.resolver("")
	col := SingleEdgeColumn(edge)

	order, err := compileOrder(opts.OrderBy, resolve)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	b := newBuilder(s.dialect)
	where, err := whereClause(b, opts.Filter, resolve, col+" = "+b.bind(key))
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	cols := ol.selectList("")
	query := "SELECT " + strings.Join(cols, ", ") + " FROM " + ol.table + where +
		" ORDER BY " + order + limitOffset(b, opts)

	rows, err := q.QueryContext(ctx, query, b.args...)
	if err != nil {
		return xdb.Page[xdb.Link]{}, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var links []xdb.Link
	for rows.Next() {
		dest, ptrs := scanTargets(len(cols))
		if err := rows.Scan(ptrs...); err != nil {
			return xdb.Page[xdb.Link]{}, s.classify(err)
		}
		rec, err := s.decodeRow(ol, ns, dest)
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}

		link, err := xdb.NewLink(rec.URI(), edge, dst, rec.Updated())
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		if opts.IncludeRecords {
			link = link.WithRecord(rec)
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return xdb.Page[xdb.Link]{}, s.classify(err)
	}

	cb := newBuilder(s.dialect)
	countWhere, err := whereClause(cb, opts.Filter, resolve, col+" = "+cb.bind(key))
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}
	total, err := s.count(ctx, q, "SELECT COUNT(*) FROM "+ol.table+countWhere, cb.args)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	return xdb.NewPage(links, total, nextOffset(opts.Offset, len(links), total)), nil
}

// edgeQuery describes one side of a many edge table: the key column of the
// other end, the condition that selects the rows, and how a row becomes a
// [xdb.Link].
type edgeQuery struct {
	table  string
	keyCol string                                 // "dst" for Neighbors, "src" for Backlinks
	where  func(b *builder, prefix string) string // prefix is "" or "e."
	toLink func(key string, updated time.Time, props []xdb.AttrValue) (xdb.Link, error)
	other  func(xdb.Link) xdb.URI // the end that IncludeRecords hydrates
}

// plainLinks reads edge rows without a join. With no filter, order, or
// IncludeRecords it pages in SQL. Otherwise it reads every row and filters,
// sorts, and pages in memory.
func (s *Store) plainLinks(ctx context.Context, q execer, spec edgeQuery, ns string, opts xdb.ListOptions) (xdb.Page[xdb.Link], error) {
	inSQL := opts.Filter == nil && len(opts.OrderBy) == 0 && !opts.IncludeRecords

	b := newBuilder(s.dialect)
	cond := spec.where(b, "")
	query := "SELECT " + spec.keyCol + ", props, _updated FROM " + spec.table +
		" WHERE " + cond +
		" ORDER BY " + spec.keyCol + " ASC"
	if inSQL {
		query += limitOffset(b, opts)
	}

	rows, err := q.QueryContext(ctx, query, b.args...)
	if err != nil {
		return xdb.Page[xdb.Link]{}, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var links []xdb.Link
	for rows.Next() {
		var keyRaw, propsRaw, updRaw any
		if err := rows.Scan(&keyRaw, &propsRaw, &updRaw); err != nil {
			return xdb.Page[xdb.Link]{}, s.classify(err)
		}
		link, err := s.edgeLink(spec, keyRaw, propsRaw, updRaw)
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return xdb.Page[xdb.Link]{}, s.classify(err)
	}

	if inSQL {
		cb := newBuilder(s.dialect)
		countQuery := "SELECT COUNT(*) FROM " + spec.table + " WHERE " + spec.where(cb, "")
		total, err := s.count(ctx, q, countQuery, cb.args)
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		return xdb.NewPage(links, total, nextOffset(opts.Offset, len(links), total)), nil
	}

	if opts.IncludeRecords {
		links, err = s.hydrate(ctx, q, ns, links, spec.other)
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
	}
	return filterSortPage(links, linkRecord(spec.other), opts)
}

// joinedLinks reads edge rows joined with the record table of rl on the key
// column, so that the filter, order, and page apply in SQL.
func (s *Store) joinedLinks(
	ctx context.Context,
	q execer,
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

	b := newBuilder(s.dialect)
	where, err := whereClause(b, opts.Filter, resolve, spec.where(b, "e."))
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	recCols := rl.selectList("r")
	query := "SELECT e." + spec.keyCol + ", e.props, e._updated, " + strings.Join(recCols, ", ") +
		from + where +
		" ORDER BY " + order + limitOffset(b, opts)

	rows, err := q.QueryContext(ctx, query, b.args...)
	if err != nil {
		return xdb.Page[xdb.Link]{}, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var links []xdb.Link
	for rows.Next() {
		dest, ptrs := scanTargets(3 + len(recCols))
		if err := rows.Scan(ptrs...); err != nil {
			return xdb.Page[xdb.Link]{}, s.classify(err)
		}

		link, err := s.edgeLink(spec, dest[0], dest[1], dest[2])
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		rec, err := s.decodeRow(rl, ns, dest[3:])
		if err != nil {
			return xdb.Page[xdb.Link]{}, err
		}
		links = append(links, link.WithRecord(rec))
	}
	if err := rows.Err(); err != nil {
		return xdb.Page[xdb.Link]{}, s.classify(err)
	}

	cb := newBuilder(s.dialect)
	countWhere, err := whereClause(cb, opts.Filter, resolve, spec.where(cb, "e."))
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}
	total, err := s.count(ctx, q, "SELECT COUNT(*)"+from+countWhere, cb.args)
	if err != nil {
		return xdb.Page[xdb.Link]{}, err
	}

	return xdb.NewPage(links, total, nextOffset(opts.Offset, len(links), total)), nil
}

// edgeLink decodes one scanned edge row (key, props, _updated).
func (s *Store) edgeLink(spec edgeQuery, keyRaw, propsRaw, updRaw any) (xdb.Link, error) {
	key, _ := rawBytes(keyRaw)
	data, _ := rawBytes(propsRaw)

	props, err := decodeAttrsJSON(data)
	if err != nil {
		return xdb.Link{}, err
	}
	updated, err := s.decodeTime(updRaw)
	if err != nil {
		return xdb.Link{}, err
	}
	return spec.toLink(string(key), updated, props)
}

// hydrate attaches the record at other(link) to each link whose record is in
// namespace ns and exists, fetching all targets in one batched [Store.readMany]
// pass. Links to other namespaces are weak references and stay bare.
func (s *Store) hydrate(ctx context.Context, q execer, ns string, links []xdb.Link, other func(xdb.Link) xdb.URI) ([]xdb.Link, error) {
	targets := make([]xdb.URI, 0, len(links))
	for _, l := range links {
		target := other(l)
		if target.NS() == ns {
			targets = append(targets, target)
		}
	}

	recs, err := s.readMany(ctx, q, ns, targets)
	if err != nil {
		return nil, err
	}

	out := make([]xdb.Link, 0, len(links))
	for _, l := range links {
		target := other(l)
		if rec, ok := recs[target]; target.NS() == ns && ok {
			out = append(out, l.WithRecord(rec))
			continue
		}
		out = append(out, l)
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
// schema of src runs [Dialect.WalkSQL]. Other edges run a cycle-safe
// breadth-first search over [Store.Neighbors] that does not expand records in
// other namespaces.
func (s *Store) Walk(ctx context.Context, src xdb.URI, edge string, opts xdb.WalkOptions) ([]xdb.WalkNode, error) {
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

func (s *Store) walkSQL(ctx context.Context, q execer, src xdb.URI, edge string, depth int) ([]xdb.WalkNode, error) {
	query := s.dialect.WalkSQL(EdgesTable(src.Schema()), depth)

	rows, err := q.QueryContext(ctx, query, src.ID(), edge)
	if err != nil {
		return nil, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var nodes []xdb.WalkNode
	for rows.Next() {
		var nodeRaw, depthRaw any
		if err := rows.Scan(&nodeRaw, &depthRaw); err != nil {
			return nil, s.classify(err)
		}

		id, _ := rawBytes(nodeRaw)
		d, err := s.decodeInt(depthRaw)
		if err != nil {
			return nil, err
		}

		uri, err := xdb.NewURI(src.NS(), src.Schema(), string(id))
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

func (s *Store) walkBFS(ctx context.Context, src xdb.URI, edge string, depth int) ([]xdb.WalkNode, error) {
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

// scanVersion scans a RETURNING _version. It returns sql.ErrNoRows unchanged.
func (s *Store) scanVersion(row *sql.Row) (int64, error) {
	var raw any
	err := row.Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err != nil {
		return 0, s.classify(err)
	}
	return s.decodeInt(raw)
}
