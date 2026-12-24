package sqlstore

import (
	"context"
	"errors"
	"time"

	"github.com/xdb-dev/xdb"
)

// maxInChunk bounds the number of IDs in one IN (...) query so SQLite stays
// well below SQLITE_MAX_VARIABLE_NUMBER and keeps prepared statement shapes
// compact.
const maxInChunk = 500

// GetRecords fetches multiple records in one namespace using batched IN
// queries (one query per target schema chunk). Missing records are omitted
// from the returned map.
func (s *Store) GetRecords(ctx context.Context, uris []xdb.URI, opts xdb.GetOptions) (map[xdb.URI]xdb.Record, error) {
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

	q, err := s.readConn(ctx, ns)
	if errors.Is(err, errNamespaceNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}

	out, err = s.readMany(ctx, q, ns, uris)
	if err != nil {
		return nil, err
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
		l, err := s.layout(ctx, q, schemaURI)
		if err != nil {
			return nil, err
		}
		expanded, err := s.expandMany(ctx, q, l, bySchema[name], opts.Expand)
		if err != nil {
			return nil, err
		}
		for _, rec := range expanded {
			out[rec.URI()] = rec
		}
	}
	return out, nil
}

// readMany fetches every existing record in uris (all in namespace ns) using
// one batched IN query per unique schema chunk. Missing schemas and missing
// records are omitted.
func (s *Store) readMany(ctx context.Context, q execer, ns string, uris []xdb.URI) (map[xdb.URI]xdb.Record, error) {
	out := make(map[xdb.URI]xdb.Record, len(uris))
	if len(uris) == 0 {
		return out, nil
	}

	bySchema := map[string][]string{}
	seenID := map[xdb.URI]bool{}
	var schemas []string

	for _, u := range uris {
		if u.NS() != ns || seenID[u] {
			continue
		}
		seenID[u] = true
		name := u.Schema()
		if _, ok := bySchema[name]; !ok {
			schemas = append(schemas, name)
		}
		bySchema[name] = append(bySchema[name], u.ID())
	}

	for _, name := range schemas {
		schemaURI, err := xdb.NewURI(ns, name, "")
		if err != nil {
			return nil, err
		}
		l, err := s.layout(ctx, q, schemaURI)
		if errors.Is(err, xdb.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}

		ids := bySchema[name]
		if l.kv {
			if err := s.kvReadMany(ctx, q, l, ns, ids, out); err != nil {
				return nil, err
			}
			continue
		}
		if l.log {
			if err := s.logReadMany(ctx, q, l, ns, ids, out); err != nil {
				return nil, err
			}
			continue
		}
		if err := s.rowReadMany(ctx, q, l, ns, ids, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) rowReadMany(
	ctx context.Context,
	q execer,
	l *layout,
	ns string,
	ids []string,
	out map[xdb.URI]xdb.Record,
) error {
	dest, ptrs := scanTargets(len(l.selectCols))

	for start := 0; start < len(ids); start += maxInChunk {
		end := min(start+maxInChunk, len(ids))
		chunk := ids[start:end]

		b := newBuilder(s.dialect)
		var cond string
		if len(chunk) == 1 {
			cond = "id = " + b.bind(chunk[0])
		} else {
			vals := make([]any, len(chunk))
			for i, id := range chunk {
				vals[i] = id
			}
			cond = b.in("id", vals)
		}
		query := "SELECT " + l.selectCSV + " FROM " + l.table + " WHERE " + cond

		rows, err := q.QueryContext(ctx, query, b.args...)
		if err != nil {
			return s.classify(err)
		}

		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				return s.classify(err)
			}
			rec, err := s.decodeRow(l, ns, dest)
			if err != nil {
				_ = rows.Close()
				return err
			}
			out[rec.URI()] = rec
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return s.classify(err)
		}
	}
	return nil
}

func (s *Store) kvReadMany(
	ctx context.Context,
	q execer,
	l *layout,
	ns string,
	ids []string,
	out map[xdb.URI]xdb.Record,
) error {
	for start := 0; start < len(ids); start += maxInChunk {
		end := min(start+maxInChunk, len(ids))
		chunk := ids[start:end]

		b := newBuilder(s.dialect)
		var cond string
		if len(chunk) == 1 {
			cond = "id = " + b.bind(chunk[0])
		} else {
			vals := make([]any, len(chunk))
			for i, id := range chunk {
				vals[i] = id
			}
			cond = b.in("id", vals)
		}
		query := "SELECT id, attr, value, _version, _updated FROM " + l.table +
			" WHERE " + cond +
			" ORDER BY id ASC, attr ASC"

		rows, err := q.QueryContext(ctx, query, b.args...)
		if err != nil {
			return s.classify(err)
		}

		var (
			curID   string
			hasCur  bool
			attrs   []xdb.AttrValue
			version int64
			updated time.Time
		)
		flush := func() error {
			if !hasCur || len(attrs) == 0 {
				return nil
			}
			uri, err := xdb.NewURI(ns, l.table, curID)
			if err != nil {
				return err
			}
			rec, err := xdb.NewRecordWithMeta(uri, version, updated, attrs...)
			if err != nil {
				return err
			}
			out[uri] = rec
			return nil
		}

		for rows.Next() {
			row, err := s.scanKVRow(rows, true)
			if err != nil {
				_ = rows.Close()
				return err
			}
			if hasCur && row.id != curID {
				if err := flush(); err != nil {
					_ = rows.Close()
					return err
				}
				attrs = attrs[:0]
				version = 0
				updated = time.Time{}
			}
			curID = row.id
			hasCur = true
			attrs = append(attrs, row.attr)
			version = max(version, row.version)
			if row.updated.After(updated) {
				updated = row.updated
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return s.classify(err)
		}
		if err := flush(); err != nil {
			return err
		}
	}
	return nil
}

// expandMany hydrates the named single edges across all records in recs using
// a single batched [Store.readMany] pass. Target JSON documents are encoded
// once per unique target URI.
func (s *Store) expandMany(
	ctx context.Context,
	q execer,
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

	docs := make(map[xdb.URI]xdb.Value, len(linked))
	for target, lr := range linked {
		idAttr, err := xdb.NewAttrValue("id", xdb.StringVal(target.ID()))
		if err != nil {
			return nil, err
		}
		doc, err := encodeAttrsJSON(append(recordAttrs(lr), idAttr))
		if err != nil {
			return nil, err
		}
		docs[target] = xdb.JSONVal(doc)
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
			if docVal, ok := docs[target]; ok {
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
