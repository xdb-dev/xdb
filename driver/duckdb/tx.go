package duckdb

import (
	"context"
	"slices"
	"time"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// timePrecision is the resolution of TIMESTAMPTZ.
const timePrecision = time.Microsecond

// Tx runs fn inside one transaction on namespace ns. It waits until no other
// write transaction is open on the namespace, so fn must not write to ns
// through s itself. The [xdb.Driver] passed to fn has the same methods as s.
// Touching another namespace returns [xdb.ErrCrossNamespaceTx].
func (s *Driver) Tx(ctx context.Context, ns string, fn func(tx xdb.Driver) error) error {
	return s.tx(ctx, ns, func(tx *txDriver) error { return fn(tx) })
}

func (s *Driver) tx(ctx context.Context, ns string, fn func(tx *txDriver) error) error {
	ref := &connRef{}
	ctx = context.WithValue(ctx, connKey{}, ref)

	return s.Store.Tx(ctx, ns, func(tx xdb.Driver) error {
		return fn(&txDriver{
			Store: tx.(*sqlstore.Store),
			d:     s.d,
			ns:    ns,
			conn:  ref.conn,
		})
	})
}

// --- Writes: each runs the [txDriver] method in its own transaction ---

// PutRecord replaces the record of rec and returns it stamped with the new
// version. Times are truncated to microseconds.
// Errors match [xdb.ErrConflict], [xdb.ErrNotFound], or [xdb.ErrSchemaViolation].
func (s *Driver) PutRecord(ctx context.Context, rec xdb.Record, opts xdb.WriteOptions) (out xdb.Record, err error) {
	err = s.tx(ctx, rec.URI().NS(), func(tx *txDriver) error {
		out, err = tx.PutRecord(ctx, rec, opts)
		return err
	})
	return out, err
}

// PatchRecord sets the attributes of rec, unsets its null attributes, and
// returns the whole stored record. Times are truncated to microseconds.
// Errors match [xdb.ErrConflict], [xdb.ErrNotFound], or [xdb.ErrSchemaViolation].
func (s *Driver) PatchRecord(ctx context.Context, rec xdb.Record, opts xdb.WriteOptions) (out xdb.Record, err error) {
	err = s.tx(ctx, rec.URI().NS(), func(tx *txDriver) error {
		out, err = tx.PatchRecord(ctx, rec, opts)
		return err
	})
	return out, err
}

// PutRecords replaces records of one namespace in one transaction. A large
// batch loads through the DuckDB appender.
func (s *Driver) PutRecords(ctx context.Context, recs []xdb.Record) (out []xdb.Record, err error) {
	if len(recs) == 0 {
		return nil, nil
	}
	err = s.tx(ctx, recs[0].URI().NS(), func(tx *txDriver) error {
		out, err = tx.PutRecords(ctx, recs)
		return err
	})
	return out, err
}

// AppendRecords appends records to the log at schema in one transaction. Times
// are truncated to microseconds. A large batch loads through the DuckDB
// appender when the log has no idempotency key. Errors match [xdb.ErrNotFound]
// or [xdb.ErrSchemaViolation].
func (s *Driver) AppendRecords(ctx context.Context, schema xdb.URI, recs []xdb.Record) (out []xdb.Record, err error) {
	if len(recs) == 0 {
		return nil, nil
	}
	err = s.tx(ctx, schema.NS(), func(tx *txDriver) error {
		out, err = tx.AppendRecords(ctx, schema, recs)
		return err
	})
	return out, err
}

// PruneRecords removes the old records of the log at schema and returns their
// number. Errors match [xdb.ErrNotFound] or [xdb.ErrSchemaViolation].
func (s *Driver) PruneRecords(ctx context.Context, schema xdb.URI, opts xdb.PruneOptions) (int64, error) {
	return s.Store.PruneRecords(ctx, schema, roundCutoff(opts))
}

// DeleteRecord deletes the record at uri and the many edges from and to it.
// Errors match [xdb.ErrNotFound], [xdb.ErrConflict], or
// [xdb.ErrSchemaViolation] when a single edge still references the record.
func (s *Driver) DeleteRecord(ctx context.Context, uri xdb.URI, opts xdb.WriteOptions) error {
	if s.missingNamespace(uri.NS()) {
		return s.Store.DeleteRecord(ctx, uri, opts)
	}
	return s.tx(ctx, uri.NS(), func(tx *txDriver) error {
		return tx.DeleteRecord(ctx, uri, opts)
	})
}

// DeleteRecords deletes records of one namespace in one transaction and
// ignores missing ones. Errors match [xdb.ErrSchemaViolation] when a single
// edge of another record still references one of them.
func (s *Driver) DeleteRecords(ctx context.Context, uris []xdb.URI) error {
	if len(uris) == 0 || s.missingNamespace(uris[0].NS()) {
		return s.Store.DeleteRecords(ctx, uris)
	}
	return s.tx(ctx, uris[0].NS(), func(tx *txDriver) error {
		return tx.DeleteRecords(ctx, uris)
	})
}

// Link creates or updates the edge from src to dst. The target of a single
// edge must exist.
// Errors match [xdb.ErrInvalidArgument], [xdb.ErrNotFound], or [xdb.ErrSchemaViolation].
func (s *Driver) Link(ctx context.Context, src xdb.URI, edge string, dst xdb.URI, props []xdb.AttrValue) error {
	return s.tx(ctx, src.NS(), func(tx *txDriver) error {
		return tx.Link(ctx, src, edge, dst, props)
	})
}

// DefineSchema creates def, or changes the stored schema of the same name to
// def, in one transaction.
func (s *Driver) DefineSchema(ctx context.Context, def xdb.SchemaDef) error {
	if err := def.Validate(); err != nil {
		return err
	}
	return s.tx(ctx, def.URI().NS(), func(tx *txDriver) error {
		return tx.DefineSchema(ctx, def)
	})
}

// DeleteSchema drops the tables of the schema at uri and its catalog row.
// Errors match [xdb.ErrNotFound], or [xdb.ErrSchemaViolation] when a record
// of another schema references one of its records.
func (s *Driver) DeleteSchema(ctx context.Context, uri xdb.URI) error {
	if s.missingNamespace(uri.NS()) {
		return s.Store.DeleteSchema(ctx, uri)
	}
	return s.tx(ctx, uri.NS(), func(tx *txDriver) error {
		return tx.DeleteSchema(ctx, uri)
	})
}

// PlanSchemas diffs desired against the stored schemas of namespace ns. The
// plan SQL is a complete migration script.
func (s *Driver) PlanSchemas(ctx context.Context, ns string, desired []xdb.SchemaDef) (xdb.Plan, error) {
	return planSchemas(ctx, s.Store, ns, desired)
}

// ApplyPlan runs the SQL of plan in one transaction. A plan with destructive
// changes returns [xdb.ErrDestructiveMigration] unless opts.AllowDestructive
// is set. A plan that leaves a single edge without its target returns
// [xdb.ErrSchemaViolation]. opts.DryRun runs the SQL and rolls back.
func (s *Driver) ApplyPlan(ctx context.Context, plan xdb.Plan, opts xdb.ApplyOptions) error {
	if opts.DryRun || plan.IsEmpty() {
		return s.Store.ApplyPlan(ctx, plan, opts)
	}
	return s.tx(ctx, plan.NS(), func(tx *txDriver) error {
		return tx.ApplyPlan(ctx, plan, opts)
	})
}

// missingNamespace reports whether ns has no database, so that a delete does
// not create one.
func (s *Driver) missingNamespace(ns string) bool {
	exists, err := s.d.HasNamespace(ns)
	return err == nil && !exists
}

// txDriver is the [xdb.Driver] inside a transaction. It adds the reference
// checks, bulk writes, and index statements to the tx-scoped
// [sqlstore.Store].
type txDriver struct {
	*sqlstore.Store
	d    *dialect
	ns   string
	conn *conn
}

func (t *txDriver) PutRecord(ctx context.Context, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	rec, err := truncateTimes(rec)
	if err != nil {
		return xdb.Record{}, err
	}
	if err := t.checkTargets(ctx, []xdb.Record{rec}); err != nil {
		return xdb.Record{}, err
	}

	return t.Store.PutRecord(ctx, rec, opts)
}

func (t *txDriver) PatchRecord(ctx context.Context, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	rec, err := truncateTimes(rec)
	if err != nil {
		return xdb.Record{}, err
	}
	if err := t.checkTargets(ctx, []xdb.Record{rec}); err != nil {
		return xdb.Record{}, err
	}

	return t.Store.PatchRecord(ctx, rec, opts)
}

func (t *txDriver) PutRecords(ctx context.Context, recs []xdb.Record) ([]xdb.Record, error) {
	cut, err := truncateAll(recs)
	if err != nil {
		return nil, err
	}
	if err := t.checkTargets(ctx, cut); err != nil {
		return nil, err
	}

	loads, ok, err := t.bulkLoads(ctx, cut)
	if err != nil {
		return nil, err
	}
	if ok {
		return t.bulkPut(ctx, cut, loads)
	}

	return t.Store.PutRecords(ctx, cut)
}

func (t *txDriver) AppendRecords(ctx context.Context, schema xdb.URI, recs []xdb.Record) ([]xdb.Record, error) {
	cut, err := truncateAll(recs)
	if err != nil {
		return nil, err
	}

	ok, err := t.bulkAppends(ctx, schema, cut)
	if err != nil {
		return nil, err
	}
	if ok {
		return t.AppendRecordsWith(ctx, schema, cut, t.insertRows)
	}
	return t.Store.AppendRecords(ctx, schema, cut)
}

func (t *txDriver) PruneRecords(ctx context.Context, schema xdb.URI, opts xdb.PruneOptions) (int64, error) {
	return t.Store.PruneRecords(ctx, schema, roundCutoff(opts))
}

func (t *txDriver) DeleteRecord(ctx context.Context, uri xdb.URI, opts xdb.WriteOptions) error {
	if err := t.checkUnreferenced(ctx, []xdb.URI{uri}); err != nil {
		return err
	}
	return t.Store.DeleteRecord(ctx, uri, opts)
}

func (t *txDriver) DeleteRecords(ctx context.Context, uris []xdb.URI) error {
	if err := t.checkUnreferenced(ctx, uris); err != nil {
		return err
	}
	return t.Store.DeleteRecords(ctx, uris)
}

func (t *txDriver) Link(ctx context.Context, src xdb.URI, edge string, dst xdb.URI, props []xdb.AttrValue) error {
	if err := t.checkLink(ctx, src, edge, dst); err != nil {
		return err
	}
	return t.Store.Link(ctx, src, edge, dst, props)
}

func (t *txDriver) DefineSchema(ctx context.Context, def xdb.SchemaDef) error {
	current, err := t.ListSchemas(ctx, def.URI().NS())
	if err != nil {
		return err
	}

	desired := slices.DeleteFunc(current, func(cur xdb.SchemaDef) bool {
		return cur.URI().Schema() == def.URI().Schema()
	})
	plan, err := t.PlanSchemas(ctx, def.URI().NS(), append(desired, def))
	if err != nil {
		return err
	}
	return t.ApplyPlan(ctx, plan, xdb.ApplyOptions{AllowDestructive: true})
}

func (t *txDriver) DeleteSchema(ctx context.Context, uri xdb.URI) error {
	if err := t.Store.DeleteSchema(ctx, uri); err != nil {
		return err
	}
	return t.verifyTargets(ctx)
}

func (t *txDriver) PlanSchemas(ctx context.Context, ns string, desired []xdb.SchemaDef) (xdb.Plan, error) {
	return planSchemas(ctx, t.Store, ns, desired)
}

func (t *txDriver) ApplyPlan(ctx context.Context, plan xdb.Plan, opts xdb.ApplyOptions) error {
	if err := t.Store.ApplyPlan(ctx, plan, opts); err != nil {
		return err
	}
	if opts.DryRun || plan.IsEmpty() {
		return nil
	}
	return t.verifyTargets(ctx)
}

// --- Times ---

func truncateAll(recs []xdb.Record) ([]xdb.Record, error) {
	cut := make([]xdb.Record, len(recs))
	for i, rec := range recs {
		var err error
		if cut[i], err = truncateTimes(rec); err != nil {
			return nil, err
		}
	}
	return cut, nil
}

// roundCutoff rounds the time cutoff of opts up to [timePrecision], so that a
// stored _ts just before it still matches.
func roundCutoff(opts xdb.PruneOptions) xdb.PruneOptions {
	if !opts.BeforeTime.IsZero() {
		opts.BeforeTime = opts.BeforeTime.Add(timePrecision - 1).Truncate(timePrecision)
	}
	return opts
}

// truncateTimes returns rec with its times cut to [timePrecision], so that a
// returned record equals the stored one.
func truncateTimes(rec xdb.Record) (xdb.Record, error) {
	attrs := make([]xdb.AttrValue, 0, rec.Len())
	changed := false
	for name, v := range rec.Attrs() {
		if v.Kind() == xdb.Time {
			at, err := v.AsTime()
			if err != nil {
				return xdb.Record{}, err
			}
			cut := at.Truncate(timePrecision)
			changed = changed || !cut.Equal(at)
			v = xdb.TimeVal(cut)
		}
		av, err := xdb.NewAttrValue(name, v)
		if err != nil {
			return xdb.Record{}, err
		}
		attrs = append(attrs, av)
	}
	if !changed {
		return rec, nil
	}
	return xdb.NewRecordWithMeta(rec.URI(), rec.Version(), rec.Updated(), attrs...)
}

var (
	_ xdb.Driver           = (*txDriver)(nil)
	_ xdb.TxDriver         = (*txDriver)(nil)
	_ xdb.WalkDriver       = (*txDriver)(nil)
	_ xdb.MigrationDriver  = (*txDriver)(nil)
	_ xdb.BatchGetDriver   = (*txDriver)(nil)
	_ xdb.BatchWriteDriver = (*txDriver)(nil)
	_ xdb.AggregateDriver  = (*txDriver)(nil)
	_ xdb.LogDriver        = (*txDriver)(nil)
	_ xdb.CompactDriver    = (*txDriver)(nil)
)
