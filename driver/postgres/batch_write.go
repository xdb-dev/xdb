package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

type pgEventRow struct {
	op      xdb.EventOp
	uri     xdb.URI
	version int64
	data    json.RawMessage
}

// PutRecords upserts multiple records in one namespace inside a single
// transaction using multi-row INSERT ... ON CONFLICT ... RETURNING and
// batched event inserts.
func (s *Driver) PutRecords(ctx context.Context, recs []xdb.Record) ([]xdb.Record, error) {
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
	err := s.write(ctx, ns, func(tx pgx.Tx) error {
		type item struct {
			idx int
			rec xdb.Record
		}
		bySchema := map[string][]item{}
		var schemas []string
		for i, rec := range recs {
			tr, err := truncateTimes(rec)
			if err != nil {
				return err
			}
			name := tr.URI().Schema()
			if _, ok := bySchema[name]; !ok {
				schemas = append(schemas, name)
			}
			bySchema[name] = append(bySchema[name], item{idx: i, rec: tr})
		}

		var events []pgEventRow
		for _, name := range schemas {
			su, err := xdb.NewURI(ns, name, "")
			if err != nil {
				return err
			}
			def, err := s.schema(ctx, tx, su)
			if err != nil {
				return err
			}
			l := newLayout(def)

			group := bySchema[name]
			if l.kv {
				for _, it := range group {
					saved, err := s.kvPut(ctx, tx, l, it.rec, xdb.WriteOptions{})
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
			var evs []pgEventRow
			err = s.withRollups(ctx, tx, l, ids, func() error {
				var putErr error
				saved, evs, putErr = s.rowPutMany(ctx, tx, l, groupRecs)
				return putErr
			})
			if err != nil {
				return err
			}
			for i, it := range group {
				out[it.idx] = saved[i]
			}
			events = append(events, evs...)
		}

		if len(events) == 0 {
			return nil
		}
		batch := &pgx.Batch{}
		s.queueEvents(batch, events)
		return s.sendWrite(ctx, tx, batch)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Driver) rowPutMany(
	ctx context.Context,
	tx pgx.Tx,
	l *layout,
	recs []xdb.Record,
) ([]xdb.Record, []pgEventRow, error) {
	nowVal := s.now()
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
	events := make([]pgEventRow, 0, len(recs))

	const maxPGParams = 60000
	paramsPerRow := len(l.columns) + 2 // id + columns + _updated
	maxRows := max(1, maxPGParams/paramsPerRow)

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

		b := newBuilder(s.d)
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
				arg, err := s.d.EncodeValue(byCol[c.name])
				if err != nil {
					return nil, nil, err
				}
				vals = append(vals, b.bind(arg))
			}
			vals = append(vals, "1", b.bind(nowVal))
			tuples[i] = "(" + strings.Join(vals, ", ") + ")"
		}

		query := prefixSQL + strings.Join(tuples, ", ") + suffixSQL
		rows, err := tx.Query(ctx, query, b.args...)
		if err != nil {
			return nil, nil, s.classify(err)
		}

		type stamp struct {
			version int64
			updated time.Time
		}
		stamps := make(map[string]stamp, len(chunk))
		for rows.Next() {
			var (
				id  string
				ver int64
				upd time.Time
			)
			if err := rows.Scan(&id, &ver, &upd); err != nil {
				rows.Close()
				return nil, nil, s.classify(err)
			}
			stamps[id] = stamp{version: ver, updated: upd.UTC()}
		}
		err = rows.Err()
		rows.Close()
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
			events = append(events, pgEventRow{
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
// transaction using WHERE id = ANY($1) RETURNING id, cleaning up edges and
// appending delete events only for records that existed.
func (s *Driver) DeleteRecords(ctx context.Context, uris []xdb.URI) error {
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

	return s.write(ctx, ns, func(tx pgx.Tx) error {
		deletedBySchema := map[string][]string{}
		var deletedSchemas []string
		var events []pgEventRow

		for _, name := range schemas {
			su, err := xdb.NewURI(ns, name, "")
			if err != nil {
				return err
			}
			def, err := s.schema(ctx, tx, su)
			if errors.Is(err, xdb.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			l := newLayout(def)

			var deletedIDs []string
			err = s.withRollups(ctx, tx, l, bySchema[name], func() error {
				var delErr error
				deletedIDs, delErr = s.deleteTableIDs(ctx, tx, l, bySchema[name])
				return delErr
			})
			if err != nil {
				return err
			}
			if len(deletedIDs) == 0 {
				continue
			}

			deletedBySchema[name] = deletedIDs
			deletedSchemas = append(deletedSchemas, name)
			for _, id := range deletedIDs {
				u, err := xdb.NewURI(ns, name, id)
				if err != nil {
					return err
				}
				events = append(events, pgEventRow{
					op:  xdb.EventDelete,
					uri: u,
				})
			}
		}

		if len(deletedSchemas) == 0 {
			return nil
		}

		defs, _, err := s.readSchemas(ctx, tx, ns)
		if err != nil {
			return err
		}

		batch := &pgx.Batch{}
		for _, name := range deletedSchemas {
			for _, d := range defs {
				if d.URI().Schema() == name && sqlstore.HasEdgesTable(d) {
					batch.Queue("DELETE FROM "+edgesTable(name)+" WHERE src = ANY($1)", deletedBySchema[name])
					break
				}
			}
		}

		for _, owner := range defs {
			if !sqlstore.HasEdgesTable(owner) {
				continue
			}
			edgeTable := edgesTable(owner.URI().Schema())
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
					batch.Queue("DELETE FROM "+edgeTable+" WHERE rel = $1 AND dst = ANY($2)", relName, polyDsts)
					continue
				}
				if ids, ok := deletedBySchema[e.Target()]; ok {
					batch.Queue("DELETE FROM "+edgeTable+" WHERE rel = $1 AND dst = ANY($2)", relName, ids)
				}
			}
		}

		s.queueEvents(batch, events)
		return s.sendWrite(ctx, tx, batch)
	})
}

// deleteTableIDs deletes the records ids of l and returns the IDs that existed.
func (s *Driver) deleteTableIDs(ctx context.Context, tx pgx.Tx, l *layout, ids []string) ([]string, error) {
	rows, err := tx.Query(ctx, "DELETE FROM "+l.table+" WHERE id = ANY($1) RETURNING id", ids)
	if err != nil {
		return nil, s.classify(err)
	}
	defer rows.Close()

	seen := map[string]bool{}
	var deleted []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, s.classify(err)
		}
		if !seen[id] {
			seen[id] = true
			deleted = append(deleted, id)
		}
	}
	return deleted, s.classify(rows.Err())
}

func (s *Driver) queueEvents(batch *pgx.Batch, events []pgEventRow) {
	ts := s.now()
	const maxEventsPerInsert = 10000 // 50,000 params, well under Postgres 65,535 limit
	for start := 0; start < len(events); start += maxEventsPerInsert {
		end := min(start+maxEventsPerInsert, len(events))
		chunk := events[start:end]

		b := newBuilder(s.d)
		tuples := make([]string, len(chunk))
		for i, ev := range chunk {
			var ver any
			if ev.version > 0 {
				ver = ev.version
			}
			var data any
			if len(ev.data) > 0 {
				data = string(ev.data)
			}
			tuples[i] = "(" + b.bind(string(ev.op)) + ", " +
				b.bind(ev.uri.Schema()+"/"+ev.uri.ID()) + ", " +
				b.bind(ver) + ", " +
				b.bind(data) + ", " +
				b.bind(ts) + ")"
		}
		query := "INSERT INTO " + sqlstore.EventsTable + " (op, uri, version, data, ts) VALUES " + strings.Join(tuples, ", ")
		batch.Queue(query, b.args...)
	}
}
