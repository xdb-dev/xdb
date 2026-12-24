package sqlstore

import (
	"context"
	"slices"

	"github.com/xdb-dev/xdb"
)

// PlanSchemas diffs desired against the stored schemas of namespace ns. The
// plan SQL is the [Dialect.DDL] of every change in order, then one catalog
// statement per changed schema in name order, so that [Store.ApplyPlan] and
// a saved migration file need nothing but the plan.
//
// Every desired schema must belong to ns or have an empty namespace. Errors
// match [xdb.ErrCrossNamespaceTx] or [xdb.ErrInvalidArgument].
func (s *Store) PlanSchemas(ctx context.Context, ns string, desired []xdb.SchemaDef) (xdb.Plan, error) {
	seen := map[string]bool{}
	for _, def := range desired {
		defNS := def.URI().NS()
		if defNS != "" && defNS != ns {
			return xdb.Plan{}, crossNamespace(ns, defNS)
		}
		if err := def.Validate(); err != nil {
			return xdb.Plan{}, err
		}

		name := def.URI().Schema()
		if seen[name] {
			return xdb.Plan{}, invalidArgument(def.URI().String(), "schema %q is declared twice", name)
		}
		seen[name] = true
	}

	q, err := s.conn(ctx, ns)
	if err != nil {
		return xdb.Plan{}, err
	}

	current, revs, err := s.readSchemas(ctx, q, ns)
	if err != nil {
		return xdb.Plan{}, err
	}

	parts, err := s.partitionsOf(ctx, q, current)
	if err != nil {
		return xdb.Plan{}, err
	}

	changes, stmts, err := s.planSQL(current, desired, revs, parts)
	if err != nil {
		return xdb.Plan{}, err
	}
	return xdb.NewPlan(ns, changes, stmts), nil
}

// ApplyPlan runs the SQL of plan in one transaction on namespace plan.NS().
// A plan with destructive changes returns [xdb.ErrDestructiveMigration]
// unless opts.AllowDestructive is set. With opts.DryRun it runs the SQL and
// rolls back; inside [Store.Tx] a dry run only checks the plan.
func (s *Store) ApplyPlan(ctx context.Context, plan xdb.Plan, opts xdb.ApplyOptions) error {
	blocked := plan.HasDestructive() && !opts.AllowDestructive
	if blocked {
		return newError(
			xdb.CodeDestructiveMigration,
			xdb.ErrDestructiveMigration,
			"",
			"plan has destructive changes",
		)
	}
	if plan.IsEmpty() {
		return nil
	}

	stmts := plan.SQL()
	if !opts.DryRun {
		return s.migrate(ctx, plan.NS(), func(q execer) error {
			return s.execAll(ctx, q, stmts)
		})
	}

	if s.tx != nil {
		if plan.NS() != s.tx.ns {
			return crossNamespace(s.tx.ns, plan.NS())
		}
		return nil
	}
	return s.dryRun(ctx, plan.NS(), stmts)
}

// dryRun runs stmts in a transaction on namespace ns and rolls it back.
func (s *Store) dryRun(ctx context.Context, ns string, stmts []string) error {
	db, err := s.db(ctx, ns)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return s.classify(err)
	}
	defer func() { _ = tx.Rollback() }()

	return s.execAll(ctx, tx, stmts)
}

// planSQL returns the changes from current to desired and their SQL. revs
// holds the stored revision, and parts the partitions, of each current schema
// by name.
func (s *Store) planSQL(
	current []xdb.SchemaDef,
	desired []xdb.SchemaDef,
	revs map[string]int64,
	parts map[string][]partition,
) ([]xdb.Change, []string, error) {
	cur := map[string]xdb.SchemaDef{}
	for _, d := range current {
		cur[d.URI().Schema()] = d
	}
	want := map[string]xdb.SchemaDef{}
	for _, d := range desired {
		want[d.URI().Schema()] = d
	}

	changes := xdb.DiffSchemas(current, desired)

	var stmts []string
	var touched []string
	for i, c := range changes {
		name := c.Schema().Schema()

		def := want[name]
		if c.Kind() == xdb.ChangeDropSchema {
			def = cur[name]
		}

		// The view of a partitioned log blocks changes to its columns, so it
		// goes before the first change and comes back after the last one.
		altersTables := c.Kind() != xdb.ChangeCreateSchema && c.Kind() != xdb.ChangeDropSchema
		_, partitioned := def.Partition()
		replacesView := partitioned && altersTables
		isFirst := i == 0 || changes[i-1].Schema().Schema() != name
		isLast := i == len(changes)-1 || changes[i+1].Schema().Schema() != name
		if replacesView && isFirst {
			stmts = append(stmts, partitionGuard(name, parts[name]), dropView(name))
		}
		if altersTables && isFirst {
			alter, err := s.alterLog(cur[name], def, changes, parts[name])
			if err != nil {
				return nil, nil, err
			}
			stmts = append(stmts, alter...)
		}

		ddl, err := s.changeSQL(c, def, parts[name])
		if err != nil {
			return nil, nil, err
		}
		stmts = append(stmts, ddl...)
		if replacesView && isLast {
			stmts = append(stmts, newLayout(def).createView(s.dialect, parts[name]))
		}

		if !slices.Contains(touched, name) {
			touched = append(touched, name)
		}
	}

	slices.Sort(touched)
	for _, name := range touched {
		def, ok := want[name]
		if !ok {
			stmts = append(stmts, catalogDelete(name))
			continue
		}

		stmt, err := catalogUpsert(def, revs[name]+1)
		if err != nil {
			return nil, nil, err
		}
		stmts = append(stmts, stmt)
	}

	return changes, stmts, nil
}
