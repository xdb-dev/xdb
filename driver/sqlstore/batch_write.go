package sqlstore

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

type eventRow struct {
	op      xdb.EventOp
	uri     xdb.URI
	version int64
	data    json.RawMessage
}

// PutRecords upserts multiple records in one namespace inside a single
// transaction, using chunked multi-row INSERT ... ON CONFLICT ... RETURNING
// for strict tables and batched event inserts.
func (s *Store) PutRecords(ctx context.Context, recs []xdb.Record) ([]xdb.Record, error) {
	if len(recs) == 0 {
		return nil, nil
	}

	ns := recs[0].URI().NS()
	for _, rec := range recs {
		u := rec.URI()
		if err := requireRecord(u); err != nil {
			return nil, err
		}
		if u.NS() != ns {
			return nil, crossNamespace(ns, u.NS())
		}
	}

	out := make([]xdb.Record, len(recs))
	err := s.write(ctx, ns, func(q execer) error {
		type item struct {
			idx int
			rec xdb.Record
		}
		bySchema := map[string][]item{}
		var schemas []string
		for i, rec := range recs {
			name := rec.URI().Schema()
			if _, ok := bySchema[name]; !ok {
				schemas = append(schemas, name)
			}
			bySchema[name] = append(bySchema[name], item{idx: i, rec: rec})
		}

		layouts := make(map[string]*layout, len(schemas))
		for _, name := range schemas {
			su, err := xdb.NewURI(ns, name, "")
			if err != nil {
				return err
			}
			l, err := s.layout(ctx, q, su)
			if err != nil {
				return err
			}
			layouts[name] = l
		}

		// Order schemas parent-first across declared Single edges so
		// PutMany([child, parent]) satisfies immediate foreign keys.
		orderedSchemas := orderSchemasParentFirst(schemas, layouts)

		var events []eventRow
		for _, name := range orderedSchemas {
			l := layouts[name]

			group := bySchema[name]
			if l.kv {
				for _, it := range group {
					saved, err := s.kvPut(ctx, q, l, it.rec, xdb.WriteOptions{})
					if err != nil {
						return err
					}
					out[it.idx] = saved
				}
				continue
			}

			groupRecs := make([]xdb.Record, len(group))
			ids := make([]string, len(group))
			for i, it := range group {
				groupRecs[i] = it.rec
				ids[i] = it.rec.URI().ID()
			}

			var saved []xdb.Record
			var evs []eventRow
			err := s.withRollups(ctx, q, l, ids, func() error {
				var err error
				saved, evs, err = s.rowPutMany(ctx, q, l, groupRecs)
				return err
			})
			if err != nil {
				return err
			}
			for i, it := range group {
				out[it.idx] = saved[i]
			}
			events = append(events, evs...)
		}

		return s.appendEvents(ctx, q, events)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) rowPutMany(
	ctx context.Context,
	q execer,
	l *layout,
	recs []xdb.Record,
) ([]xdb.Record, []eventRow, error) {
	paramsPerRow := len(l.columns) + 2 // id + columns + _updated
	maxRows := max(1, maxInChunk/paramsPerRow)

	nowVal, err := s.encodeNow()
	if err != nil {
		return nil, nil, err
	}

	cols := make([]string, 0, len(l.columns)+3)
	cols = append(cols, "id")
	updates := make([]string, 0, len(l.columns)+2)
	for _, c := range l.columns {
		cols = append(cols, c.name)
		updates = append(updates, c.name+" = excluded."+c.name)
	}
	cols = append(cols, "_version", "_updated")
	updates = append(updates,
		"_version = "+l.table+"._version + 1",
		"_updated = excluded._updated",
	)
	prefixSQL := "INSERT INTO " + l.table + " (" + strings.Join(cols, ", ") + ") VALUES "
	suffixSQL := " ON CONFLICT (id) DO UPDATE SET " + strings.Join(updates, ", ") +
		" RETURNING id, _version, _updated"

	out := make([]xdb.Record, len(recs))
	events := make([]eventRow, 0, len(recs))

	start := 0
	for start < len(recs) {
		end := start
		seenID := map[string]bool{}
		for end < len(recs) && end-start < maxRows {
			id := recs[end].URI().ID()
			if seenID[id] {
				break
			}
			seenID[id] = true
			end++
		}
		chunk := recs[start:end]

		b := newBuilder(s.dialect)
		tuples := make([]string, len(chunk))
		for i, rec := range chunk {
			sets, err := l.split(rec)
			if err != nil {
				return nil, nil, err
			}
			byCol := make(map[string]xdb.Value, len(sets))
			for _, cv := range sets {
				byCol[cv.col.name] = cv.val
			}

			vals := make([]string, 0, len(l.columns)+3)
			vals = append(vals, b.bind(rec.URI().ID()))
			for _, c := range l.columns {
				arg, err := s.dialect.EncodeValue(byCol[c.name])
				if err != nil {
					return nil, nil, err
				}
				vals = append(vals, b.bind(arg))
			}
			vals = append(vals, "1", b.bind(nowVal))
			tuples[i] = "(" + strings.Join(vals, ", ") + ")"
		}

		query := prefixSQL + strings.Join(tuples, ", ") + suffixSQL
		rows, err := q.QueryContext(ctx, query, b.args...)
		if err != nil {
			return nil, nil, s.classify(err)
		}

		type stamp struct {
			version int64
			updated time.Time
		}
		stamps := make(map[string]stamp, len(chunk))
		for rows.Next() {
			var idRaw, verRaw, updRaw any
			if err := rows.Scan(&idRaw, &verRaw, &updRaw); err != nil {
				_ = rows.Close()
				return nil, nil, s.classify(err)
			}
			idBytes, _ := rawBytes(idRaw)
			ver, err := s.decodeInt(verRaw)
			if err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			upd, err := s.decodeTime(updRaw)
			if err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			stamps[string(idBytes)] = stamp{version: ver, updated: upd}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, nil, s.classify(err)
		}

		for i, rec := range chunk {
			st := stamps[rec.URI().ID()]
			stamped, err := rec.WithMeta(st.version, st.updated)
			if err != nil {
				return nil, nil, err
			}
			out[start+i] = stamped

			data, err := encodeAttrsJSON(recordAttrs(rec))
			if err != nil {
				return nil, nil, err
			}
			events = append(events, eventRow{
				op:      xdb.EventPut,
				uri:     rec.URI(),
				version: st.version,
				data:    data,
			})
		}

		start = end
	}
	return out, events, nil
}

// DeleteRecords deletes multiple records in one namespace inside a single
// transaction, cleaning up outgoing and incoming many edges and appending
// delete events only for records that existed. Missing records are ignored.
func (s *Store) DeleteRecords(ctx context.Context, uris []xdb.URI) error {
	if len(uris) == 0 {
		return nil
	}

	ns := uris[0].NS()
	bySchema := map[string][]string{}
	seen := map[xdb.URI]bool{}
	var schemas []string

	for _, u := range uris {
		if err := requireRecord(u); err != nil {
			return err
		}
		if u.NS() != ns {
			return crossNamespace(ns, u.NS())
		}
		if seen[u] {
			continue
		}
		seen[u] = true
		name := u.Schema()
		if _, ok := bySchema[name]; !ok {
			schemas = append(schemas, name)
		}
		bySchema[name] = append(bySchema[name], u.ID())
	}

	if !s.hasNamespace(ns) {
		return nil
	}

	return s.write(ctx, ns, func(q execer) error {
		deletedBySchema := map[string][]string{}
		var deletedSchemas []string
		var events []eventRow

		layouts := make(map[string]*layout, len(schemas))
		presentSchemas := make([]string, 0, len(schemas))
		for _, name := range schemas {
			su, err := xdb.NewURI(ns, name, "")
			if err != nil {
				return err
			}
			l, err := s.layout(ctx, q, su)
			if errors.Is(err, xdb.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			layouts[name] = l
			presentSchemas = append(presentSchemas, name)
		}

		// Order schemas child-first (reverse of parent-first) so
		// DeleteMany([parent, child]) satisfies immediate foreign keys.
		parentFirst := orderSchemasParentFirst(presentSchemas, layouts)
		for i, j := 0, len(parentFirst)-1; i < j; i, j = i+1, j-1 {
			parentFirst[i], parentFirst[j] = parentFirst[j], parentFirst[i]
		}

		for _, name := range parentFirst {
			l := layouts[name]

			var deletedIDs []string
			err := s.withRollups(ctx, q, l, bySchema[name], func() error {
				var err error
				deletedIDs, err = s.deleteTableIDs(ctx, q, l, bySchema[name])
				return err
			})
			if err != nil {
				return err
			}
			if len(deletedIDs) == 0 {
				continue
			}

			deletedBySchema[name] = deletedIDs
			deletedSchemas = append(deletedSchemas, name)

			if HasEdgesTable(l.def) {
				if err := s.deleteEdgesByCol(ctx, q, EdgesTable(name), "src", "", deletedIDs); err != nil {
					return err
				}
			}

			for _, id := range deletedIDs {
				u, err := xdb.NewURI(ns, name, id)
				if err != nil {
					return err
				}
				events = append(events, eventRow{
					op:  xdb.EventDelete,
					uri: u,
				})
			}
		}

		if len(deletedSchemas) == 0 {
			return nil
		}

		// Clean incoming many edges across all schemas of the namespace in one pass.
		defs, _, err := s.readSchemas(ctx, q, ns)
		if err != nil {
			return err
		}
		for _, owner := range defs {
			if !HasEdgesTable(owner) {
				continue
			}
			edgeTable := EdgesTable(owner.URI().Schema())
			for relName, e := range owner.Edges() {
				if e.Cardinality() == xdb.Single {
					continue
				}
				if e.Target() == "*" {
					var polyDsts []string
					for _, name := range deletedSchemas {
						for _, id := range deletedBySchema[name] {
							polyDsts = append(polyDsts, name+"/"+id)
						}
					}
					if err := s.deleteEdgesByCol(ctx, q, edgeTable, "dst", relName, polyDsts); err != nil {
						return err
					}
					continue
				}
				if ids, ok := deletedBySchema[e.Target()]; ok {
					if err := s.deleteEdgesByCol(ctx, q, edgeTable, "dst", relName, ids); err != nil {
						return err
					}
				}
			}
		}

		return s.appendEvents(ctx, q, events)
	})
}

func (s *Store) deleteTableIDs(ctx context.Context, q execer, l *layout, ids []string) ([]string, error) {
	seen := make(map[string]bool, len(ids))
	var deleted []string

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

		query := "DELETE FROM " + l.table + " WHERE " + cond + " RETURNING id"
		rows, err := q.QueryContext(ctx, query, b.args...)
		if err != nil {
			return nil, s.classify(err)
		}
		for rows.Next() {
			var raw any
			if err := rows.Scan(&raw); err != nil {
				_ = rows.Close()
				return nil, s.classify(err)
			}
			idBytes, _ := rawBytes(raw)
			id := string(idBytes)
			if !seen[id] {
				seen[id] = true
				deleted = append(deleted, id)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, s.classify(err)
		}
	}
	return deleted, nil
}

func (s *Store) deleteEdgesByCol(ctx context.Context, q execer, edgeTable, col, rel string, keys []string) error {
	for start := 0; start < len(keys); start += maxInChunk {
		end := min(start+maxInChunk, len(keys))
		chunk := keys[start:end]

		b := newBuilder(s.dialect)
		var cond string
		if len(chunk) == 1 {
			cond = col + " = " + b.bind(chunk[0])
		} else {
			vals := make([]any, len(chunk))
			for i, k := range chunk {
				vals[i] = k
			}
			cond = b.in(col, vals)
		}
		if rel != "" {
			cond = "rel = " + b.bind(rel) + " AND " + cond
		}

		query := "DELETE FROM " + edgeTable + " WHERE " + cond
		if _, err := q.ExecContext(ctx, query, b.args...); err != nil {
			return s.classify(err)
		}
	}
	return nil
}

func (s *Store) appendEvents(ctx context.Context, q execer, events []eventRow) error {
	if len(events) == 0 {
		return nil
	}

	ts, err := s.dialect.EncodeValue(xdb.TimeVal(s.now()))
	if err != nil {
		return err
	}

	const maxEventsPerInsert = maxInChunk / 5
	for start := 0; start < len(events); start += maxEventsPerInsert {
		end := min(start+maxEventsPerInsert, len(events))
		chunk := events[start:end]

		b := newBuilder(s.dialect)
		tuples := make([]string, len(chunk))
		for i, ev := range chunk {
			var ver any
			if ev.version > 0 {
				ver = ev.version
			}
			tuples[i] = "(" + b.binds(string(ev.op), eventURI(ev.uri), ver, jsonArg(ev.data), ts) + ")"
		}

		query := "INSERT INTO " + EventsTable + " (op, uri, version, data, ts) VALUES " + strings.Join(tuples, ", ")
		if _, err := q.ExecContext(ctx, query, b.args...); err != nil {
			return s.classify(err)
		}
	}
	return nil
}

// orderSchemasParentFirst orders names so targets of non-self Single edges
// appear before the schemas that reference them.
func orderSchemasParentFirst(names []string, layouts map[string]*layout) []string {
	visited := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))

	var visit func(name string)
	visit = func(name string) {
		if visited[name] {
			return
		}
		visited[name] = true
		if l := layouts[name]; l != nil {
			for _, e := range l.def.Edges() {
				if e.Cardinality() == xdb.Single && e.Target() != name && e.Target() != "*" {
					if _, ok := layouts[e.Target()]; ok {
						visit(e.Target())
					}
				}
			}
		}
		out = append(out, name)
	}

	for _, name := range names {
		visit(name)
	}
	return out
}
