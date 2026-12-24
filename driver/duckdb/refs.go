package duckdb

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"slices"

	"github.com/duckdb/duckdb-go/v2"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// The checks here replace FOREIGN KEY constraints, see the package comment.
// They hold because one write transaction runs at a time.

// refChunk bounds the IDs in one reference query.
const refChunk = 500

// checkTargets checks that the target of each single edge that recs set is a
// stored record or a record of recs. Errors match [xdb.ErrSchemaViolation].
func (t *txDriver) checkTargets(ctx context.Context, recs []xdb.Record) error {
	written := make(map[xdb.URI]bool, len(recs))
	for _, rec := range recs {
		written[rec.URI()] = true
	}

	edges := map[string]map[string]string{} // schema -> single edge -> target
	owners := map[xdb.URI]xdb.URI{}         // target -> one record that needs it
	var targets []xdb.URI
	for _, rec := range recs {
		name := rec.URI().Schema()
		if _, ok := edges[name]; !ok {
			single, err := t.singleEdges(ctx, rec.URI())
			if err != nil {
				return err
			}
			edges[name] = single
		}

		for edge, schema := range edges[name] {
			v, ok := rec.Get(edge)
			if !ok || v.Kind() != xdb.String {
				continue // the store reports a wrong kind
			}
			id, err := v.AsString()
			if err != nil {
				return err
			}
			target, err := xdb.NewURI(rec.URI().NS(), schema, id)
			if err != nil || target.ID() == "" {
				return schemaViolation(rec.URI().String(), "edge %q has the invalid target ID %q", edge, id)
			}
			if _, seen := owners[target]; seen || written[target] {
				continue
			}
			owners[target] = rec.URI()
			targets = append(targets, target)
		}
	}
	if len(targets) == 0 {
		return nil
	}

	found, err := t.GetRecords(ctx, targets, xdb.GetOptions{})
	if err != nil {
		return err
	}
	for _, target := range targets {
		if _, ok := found[target]; !ok {
			return missingTarget(owners[target], target)
		}
	}
	return nil
}

// singleEdges returns the target schema of each single edge of the schema of
// uri. A missing schema has none: the store reports it.
func (t *txDriver) singleEdges(ctx context.Context, uri xdb.URI) (map[string]string, error) {
	def, err := t.GetSchema(ctx, uri)
	if errors.Is(err, xdb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	single := map[string]string{}
	for name, e := range def.Edges() {
		if e.Cardinality() == xdb.Single {
			single[name] = e.Target()
		}
	}
	return single, nil
}

// checkLink checks that the target of a single edge exists.
func (t *txDriver) checkLink(ctx context.Context, src xdb.URI, edge string, dst xdb.URI) error {
	single, err := t.singleEdges(ctx, src)
	if err != nil {
		return err
	}
	isTarget := dst.NS() == src.NS() && dst.Schema() == single[edge] && dst.Depth() == 3
	if !isTarget {
		return nil // a many edge, or a target that the store rejects
	}

	found, err := t.GetRecords(ctx, []xdb.URI{dst}, xdb.GetOptions{})
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return missingTarget(src, dst)
	}
	return nil
}

// checkUnreferenced checks that no single edge of a record outside uris
// points to a record of uris. Errors match [xdb.ErrSchemaViolation].
func (t *txDriver) checkUnreferenced(ctx context.Context, uris []xdb.URI) error {
	if len(uris) == 0 {
		return nil
	}
	ns := uris[0].NS()
	deleted := map[string][]any{}
	for _, u := range uris {
		if u.NS() != ns {
			return nil // the store rejects it
		}
		deleted[u.Schema()] = append(deleted[u.Schema()], u.ID())
	}

	owners, err := t.ListSchemas(ctx, ns)
	if err != nil {
		return err
	}
	for _, owner := range owners {
		for edge, e := range owner.Edges() {
			if e.Cardinality() != xdb.Single {
				continue
			}
			for ids := range slices.Chunk(deleted[e.Target()], refChunk) {
				err := t.checkEdgeUnreferenced(ctx, owner, edge, ids, deleted[owner.URI().Schema()])
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// checkEdgeUnreferenced checks that edge of the records of owner, except
// those with an ID of gone, holds no ID of ids.
func (t *txDriver) checkEdgeUnreferenced(
	ctx context.Context,
	owner xdb.SchemaDef,
	edge string,
	ids []any,
	gone []any,
) error {
	filter := xdb.In(edge, ids...)
	if len(gone) > 0 {
		filter = xdb.And(filter, xdb.Not(xdb.In("id", gone...)))
	}

	page, err := t.ListRecords(ctx, owner.URI(), xdb.ListOptions{Filter: &filter, Limit: 1})
	if err != nil {
		return err
	}
	for rec := range page.All() {
		e, _ := owner.Edge(edge)
		v, _ := rec.Get(edge)
		return schemaViolation(
			rec.URI().String(),
			"edge %q still references %s/%s",
			edge,
			e.Target(),
			v,
		)
	}
	return nil
}

// verifyTargets checks every single edge of the namespace after a schema
// change. On an error it also keeps the transaction from committing.
func (t *txDriver) verifyTargets(ctx context.Context) error {
	defs, err := t.ListSchemas(ctx, t.ns)
	if err != nil {
		return err
	}
	exists := map[string]bool{}
	for _, def := range defs {
		exists[def.URI().Schema()] = true
	}

	for _, def := range defs {
		for edge, e := range def.Edges() {
			if e.Cardinality() != xdb.Single {
				continue
			}

			col := sqlstore.SingleEdgeColumn(edge)
			query := "SELECT o.id, o." + col + " FROM " + def.URI().Schema() + " o WHERE o." + col + " IS NOT NULL"
			if exists[e.Target()] {
				query += " AND NOT EXISTS (SELECT 1 FROM " + e.Target() + " t WHERE t.id = o." + col + ")"
			}
			row, err := t.queryRow(ctx, query+" LIMIT 1")
			if err != nil {
				return t.d.ClassifyError(err)
			}
			if row == nil {
				continue
			}

			err = schemaViolation(
				def.URI().String(),
				"edge %q of record %q references %s/%s, which does not exist",
				edge,
				row[0],
				e.Target(),
				row[1],
			)
			t.conn.failTx(err)
			return err
		}
	}
	return nil
}

// queryRow returns the first row of query in the transaction, or nil.
func (t *txDriver) queryRow(ctx context.Context, query string) ([]driver.Value, error) {
	var row []driver.Value
	err := t.conn.inTx(func(dc *duckdb.Conn) error {
		rows, err := dc.QueryContext(ctx, quoteNames(query), nil)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()

		dest := make([]driver.Value, len(rows.Columns()))
		err = rows.Next(dest)
		if errors.Is(err, io.EOF) {
			return nil
		}
		row = dest
		return err
	})
	return row, err
}

func missingTarget(src, target xdb.URI) error {
	return schemaViolation(src.String(), "target %s does not exist", target)
}
