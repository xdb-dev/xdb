package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// The _xdb_schemas catalog holds one row per schema of the namespace:
// (name, revision, def). def is the [xdb.SchemaDef] JSON with the bare
// schema name, because the namespace is the database.

// schemaSQL reads one catalog row by name.
const schemaSQL = "SELECT revision, def FROM " + sqlstore.SchemasTable + " WHERE name = $1"

// DefineSchema creates def, or changes the stored schema of the same name to
// def. It runs the [dialect.DDL] of every [xdb.DiffSchemas] change and
// updates the catalog in one transaction and one pipeline.
func (s *Driver) DefineSchema(ctx context.Context, def xdb.SchemaDef) error {
	if err := def.Validate(); err != nil {
		return err
	}

	ns := def.URI().NS()
	return s.migrate(ctx, ns, func(tx pgx.Tx) ([]string, error) {
		cur, rev, found, err := s.readSchema(ctx, tx, ns, def.URI().Schema())
		if err != nil {
			return nil, err
		}

		var current []xdb.SchemaDef
		if found {
			current = append(current, cur)
		}
		revs := map[string]int64{def.URI().Schema(): rev}

		_, stmts, err := s.planSQL(current, []xdb.SchemaDef{def}, revs)
		return stmts, err
	})
}

// GetSchema returns the stored schema at uri. Errors match [xdb.ErrNotFound].
func (s *Driver) GetSchema(ctx context.Context, uri xdb.URI) (xdb.SchemaDef, error) {
	q, err := s.conn(ctx, uri.NS())
	if err != nil {
		return xdb.SchemaDef{}, err
	}
	return s.schema(ctx, q, uri)
}

// ListSchemas returns every stored schema of namespace ns in name order.
func (s *Driver) ListSchemas(ctx context.Context, ns string) ([]xdb.SchemaDef, error) {
	q, err := s.conn(ctx, ns)
	if err != nil {
		return nil, err
	}

	defs, _, err := s.readSchemas(ctx, q, ns)
	return defs, err
}

// DeleteSchema drops the tables of the schema at uri and its catalog row.
// Errors match [xdb.ErrNotFound].
func (s *Driver) DeleteSchema(ctx context.Context, uri xdb.URI) error {
	return s.migrate(ctx, uri.NS(), func(tx pgx.Tx) ([]string, error) {
		cur, err := s.schema(ctx, tx, uri)
		if err != nil {
			return nil, err
		}

		_, stmts, err := s.planSQL([]xdb.SchemaDef{cur}, nil, nil)
		return stmts, err
	})
}

// PlanSchemas diffs desired against the stored schemas of namespace ns. The
// plan SQL is the [dialect.DDL] of every change in order, then one catalog
// statement per changed schema in name order, so that [Driver.ApplyPlan] and
// a saved migration file need nothing but the plan.
//
// Every desired schema must belong to ns or have an empty namespace. Errors
// match [xdb.ErrCrossNamespaceTx] or [xdb.ErrInvalidArgument].
func (s *Driver) PlanSchemas(ctx context.Context, ns string, desired []xdb.SchemaDef) (xdb.Plan, error) {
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

	changes, stmts, err := s.planSQL(current, desired, revs)
	if err != nil {
		return xdb.Plan{}, err
	}
	return xdb.NewPlan(ns, changes, stmts), nil
}

// ApplyPlan runs the SQL of plan in one transaction and one pipeline on
// namespace plan.NS(). A plan with destructive changes returns
// [xdb.ErrDestructiveMigration] unless opts.AllowDestructive is set. With
// opts.DryRun it runs the SQL and rolls back; inside [Driver.Tx] a dry run
// only checks the plan.
func (s *Driver) ApplyPlan(ctx context.Context, plan xdb.Plan, opts xdb.ApplyOptions) error {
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
		return s.migrate(ctx, plan.NS(), func(pgx.Tx) ([]string, error) {
			return stmts, nil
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
func (s *Driver) dryRun(ctx context.Context, ns string, stmts []string) error {
	pool, err := s.pool(ctx, ns)
	if err != nil {
		return err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return s.classify(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	return s.classify(execPipeline(ctx, tx, stmts))
}

// planSQL returns the changes from current to desired and their SQL. revs
// holds the stored revision of each current schema by name.
func (s *Driver) planSQL(
	current []xdb.SchemaDef,
	desired []xdb.SchemaDef,
	revs map[string]int64,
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
	for _, c := range changes {
		name := c.Schema().Schema()

		def, ok := want[name]
		if !ok || c.Kind() == xdb.ChangeDropSchema {
			def = cur[name]
		}

		ddl, err := s.changeDDL(c, def)
		if err != nil {
			return nil, nil, err
		}
		stmts = append(stmts, ddl...)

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

// schema returns the stored schema of uri, or an [xdb.ErrNotFound] error.
func (s *Driver) schema(ctx context.Context, q querier, uri xdb.URI) (xdb.SchemaDef, error) {
	name := uri.Schema()
	canCache := s.tx == nil || !s.tx.migrated

	var (
		pool   *pgxpool.Pool
		gen    uint64
		sig    pgSchemaSig
		hasSig bool
	)
	if canCache && s.schemas != nil {
		if s.tx != nil {
			pool = s.tx.pool
		} else if p, ok := q.(*pgxpool.Pool); ok {
			pool = p
		} else if p, err := s.pool(ctx, uri.NS()); err == nil {
			pool = p
		}
		if pool != nil {
			gen = s.schemas.generation(pool)
			if curSig, ok := s.readSchemaSig(ctx, q); ok {
				sig = curSig
				hasSig = true
				if def, ok := s.schemas.get(pool, sig, name); ok {
					return def, nil
				}
			}
		}
	}

	def, _, found, err := s.readSchema(ctx, q, uri.NS(), name)
	if err != nil {
		return xdb.SchemaDef{}, err
	}
	if !found {
		return xdb.SchemaDef{}, schemaNotFound(uri)
	}
	if canCache && pool != nil && hasSig {
		s.schemas.put(pool, gen, sig, name, def)
	}
	return def, nil
}

func (s *Driver) readSchemaSig(ctx context.Context, q querier) (pgSchemaSig, bool) {
	const query = "SELECT COUNT(*), COALESCE(SUM(revision), 0) FROM " + sqlstore.SchemasTable
	var count, revSum int64
	if err := q.QueryRow(ctx, query).Scan(&count, &revSum); err != nil {
		return pgSchemaSig{}, false
	}
	return pgSchemaSig{count: count, revSum: revSum}, true
}

func schemaNotFound(uri xdb.URI) error {
	return notFound(uri.SchemaURI().String(), "schema %q not found", uri.Schema())
}

func (s *Driver) readSchema(ctx context.Context, q querier, ns, name string) (xdb.SchemaDef, int64, bool, error) {
	var (
		rev  int64
		data []byte
	)
	err := q.QueryRow(ctx, schemaSQL, name).Scan(&rev, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return xdb.SchemaDef{}, 0, false, nil
	}
	if err != nil {
		return xdb.SchemaDef{}, 0, false, s.classify(err)
	}

	def, err := parseCatalogDef(ns, name, rev, data)
	if err != nil {
		return xdb.SchemaDef{}, 0, false, err
	}
	return def, rev, true, nil
}

// readSchemas returns every stored schema of ns in name order and the
// revision of each by name.
func (s *Driver) readSchemas(ctx context.Context, q querier, ns string) ([]xdb.SchemaDef, map[string]int64, error) {
	query := "SELECT name, revision, def FROM " + sqlstore.SchemasTable + " ORDER BY name"

	rows, err := q.Query(ctx, query)
	if err != nil {
		return nil, nil, s.classify(err)
	}
	defer rows.Close()

	var defs []xdb.SchemaDef
	revs := map[string]int64{}
	for rows.Next() {
		var (
			name string
			rev  int64
			data []byte
		)
		if err := rows.Scan(&name, &rev, &data); err != nil {
			return nil, nil, s.classify(err)
		}

		def, err := parseCatalogDef(ns, name, rev, data)
		if err != nil {
			return nil, nil, err
		}
		defs = append(defs, def)
		revs[name] = rev
	}
	if err := rows.Err(); err != nil {
		return nil, nil, s.classify(err)
	}
	return defs, revs, nil
}

// readSchemaSet reads the schemas of names in one batch, by name. A missing
// schema has no entry.
func (s *Driver) readSchemaSet(ctx context.Context, q querier, ns string, names []string) (map[string]xdb.SchemaDef, error) {
	defs := map[string]xdb.SchemaDef{}
	if len(names) == 0 {
		return defs, nil
	}

	b := &pgx.Batch{}
	for _, name := range names {
		b.Queue(schemaSQL, name).QueryRow(func(row pgx.Row) error {
			var (
				rev  int64
				data []byte
			)
			err := row.Scan(&rev, &data)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}

			def, err := parseCatalogDef(ns, name, rev, data)
			if err != nil {
				return err
			}
			defs[name] = def
			return nil
		})
	}

	if err := s.sendBatch(ctx, q, b); err != nil {
		return nil, err
	}
	return defs, nil
}

// parseCatalogDef decodes a catalog def of schema name in namespace ns, with
// the revision of its row.
func parseCatalogDef(ns, name string, rev int64, data []byte) (xdb.SchemaDef, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return xdb.SchemaDef{}, fmt.Errorf("postgres: schema %q: invalid catalog def: %w", name, err)
	}

	path := name
	if ns != "" {
		path = ns + "/" + name
	}
	obj["name"], _ = json.Marshal(path)
	obj["revision"] = json.RawMessage(strconv.FormatInt(rev, 10))

	fixed, err := json.Marshal(obj)
	if err != nil {
		return xdb.SchemaDef{}, err
	}

	def, err := xdb.ParseSchemaJSON(fixed)
	if err != nil {
		return xdb.SchemaDef{}, fmt.Errorf("postgres: schema %q: %w", name, err)
	}
	return def, nil
}

// catalogUpsert returns the statement that stores def at revision rev. It
// inlines the values as SQL literals, so that a [xdb.Plan] is a complete
// migration script.
func catalogUpsert(def xdb.SchemaDef, rev int64) (string, error) {
	raw, err := json.Marshal(def)
	if err != nil {
		return "", err
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", err
	}

	name := def.URI().Schema()
	obj["name"], _ = json.Marshal(name)
	obj["revision"] = json.RawMessage(strconv.FormatInt(rev, 10))

	stored, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}

	stmt := "INSERT INTO " + sqlstore.SchemasTable + " (name, revision, def) VALUES (" +
		quoteLiteral(name) + ", " +
		strconv.FormatInt(rev, 10) + ", " +
		quoteLiteral(string(stored)) + ")" +
		" ON CONFLICT (name) DO UPDATE SET revision = excluded.revision, def = excluded.def"
	return stmt, nil
}

// catalogDelete returns the statement that removes the catalog row of name.
func catalogDelete(name string) string {
	return "DELETE FROM " + sqlstore.SchemasTable + " WHERE name = " + quoteLiteral(name)
}
