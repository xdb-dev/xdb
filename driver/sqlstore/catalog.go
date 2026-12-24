package sqlstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/xdb-dev/xdb"
)

// The _xdb_schemas catalog holds one row per schema of the namespace:
// (name, revision, def). def is the [xdb.SchemaDef] JSON with the bare
// schema name, because the namespace is the database.

// DefineSchema creates def, or changes the stored schema of the same name to
// def. It runs the [Dialect.DDL] of every [xdb.DiffSchemas] change and
// updates the catalog in one transaction.
func (s *Store) DefineSchema(ctx context.Context, def xdb.SchemaDef) error {
	if err := def.Validate(); err != nil {
		return err
	}

	ns := def.URI().NS()
	return s.migrate(ctx, ns, func(q execer) error {
		cur, rev, found, err := s.readSchema(ctx, q, ns, def.URI().Schema())
		if err != nil {
			return err
		}

		var current []xdb.SchemaDef
		if found {
			current = append(current, cur)
		}
		revs := map[string]int64{def.URI().Schema(): rev}

		parts, err := s.partitionsOf(ctx, q, current)
		if err != nil {
			return err
		}
		_, stmts, err := s.planSQL(current, []xdb.SchemaDef{def}, revs, parts)
		if err != nil {
			return err
		}
		return s.execAll(ctx, q, stmts)
	})
}

// GetSchema returns the stored schema at uri. Errors match [xdb.ErrNotFound].
func (s *Store) GetSchema(ctx context.Context, uri xdb.URI) (xdb.SchemaDef, error) {
	q, err := s.readConn(ctx, uri.NS())
	if errors.Is(err, errNamespaceNotFound) {
		return xdb.SchemaDef{}, notFound(uri.SchemaURI().String(), "schema %q not found", uri.Schema())
	}
	if err != nil {
		return xdb.SchemaDef{}, err
	}
	return s.schema(ctx, q, uri)
}

// ListSchemas returns every stored schema of namespace ns in name order.
func (s *Store) ListSchemas(ctx context.Context, ns string) ([]xdb.SchemaDef, error) {
	q, err := s.readConn(ctx, ns)
	if errors.Is(err, errNamespaceNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	defs, _, err := s.readSchemas(ctx, q, ns)
	return defs, err
}

// DeleteSchema drops the tables of the schema at uri and its catalog row.
// Errors match [xdb.ErrNotFound].
func (s *Store) DeleteSchema(ctx context.Context, uri xdb.URI) error {
	ns := uri.NS()
	if !s.hasNamespace(ns) {
		return notFound(uri.SchemaURI().String(), "schema %q not found", uri.Schema())
	}
	return s.migrate(ctx, ns, func(q execer) error {
		cur, err := s.schema(ctx, q, uri)
		if err != nil {
			return err
		}

		current := []xdb.SchemaDef{cur}
		parts, err := s.partitionsOf(ctx, q, current)
		if err != nil {
			return err
		}
		_, stmts, err := s.planSQL(current, nil, nil, parts)
		if err != nil {
			return err
		}
		return s.execAll(ctx, q, stmts)
	})
}

// schema returns the stored schema of uri, or an [xdb.ErrNotFound] error.
func (s *Store) schema(ctx context.Context, q execer, uri xdb.URI) (xdb.SchemaDef, error) {
	l, err := s.layout(ctx, q, uri)
	if err != nil {
		return xdb.SchemaDef{}, err
	}
	return l.def, nil
}

// layout returns the cached [*layout] for uri's schema validated against the
// current _xdb_schemas signature so cross-process DDL is observed immediately.
func (s *Store) layout(ctx context.Context, q execer, uri xdb.URI) (*layout, error) {
	name := uri.Schema()
	canCache := s.tx == nil || !s.tx.q.ranDDL()

	var (
		db     *sql.DB
		gen    uint64
		sig    schemaSig
		hasSig bool
	)
	if canCache {
		if s.tx != nil {
			db = s.tx.db
		} else {
			var err error
			db, err = s.db(ctx, uri.NS())
			if err != nil {
				return nil, err
			}
		}
		gen = s.schemas.generation(db)
		if curSig, ok := s.readSchemaSig(ctx, q); ok {
			sig = curSig
			hasSig = true
			if l, ok := s.schemas.get(db, sig, name); ok {
				return l, nil
			}
		}
	}

	def, _, found, err := s.readSchema(ctx, q, uri.NS(), name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, notFound(uri.SchemaURI().String(), "schema %q not found", name)
	}

	l := newLayout(def)
	if canCache && hasSig {
		s.schemas.put(db, gen, sig, name, l)
	}
	return l, nil
}

func (s *Store) readSchemaSig(ctx context.Context, q execer) (schemaSig, bool) {
	const query = "SELECT COUNT(name), COALESCE(SUM(revision), 0) FROM " + SchemasTable
	var countRaw, sumRaw any
	if err := q.QueryRowContext(ctx, query).Scan(&countRaw, &sumRaw); err != nil {
		return schemaSig{}, false
	}
	count, err := s.decodeInt(countRaw)
	if err != nil {
		return schemaSig{}, false
	}
	revSum, err := s.decodeInt(sumRaw)
	if err != nil {
		return schemaSig{}, false
	}
	return schemaSig{count: count, revSum: revSum}, true
}

func (s *Store) readSchema(ctx context.Context, q execer, ns, name string) (xdb.SchemaDef, int64, bool, error) {
	b := newBuilder(s.dialect)
	query := "SELECT revision, def FROM " + SchemasTable + " WHERE name = " + b.bind(name)

	var (
		rev int64
		raw any
	)
	err := q.QueryRowContext(ctx, query, b.args...).Scan(&rev, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return xdb.SchemaDef{}, 0, false, nil
	}
	if err != nil {
		return xdb.SchemaDef{}, 0, false, s.classify(err)
	}

	data, _ := rawBytes(raw)
	def, err := parseCatalogDef(ns, name, rev, data)
	if err != nil {
		return xdb.SchemaDef{}, 0, false, err
	}
	return def, rev, true, nil
}

// readSchemas returns every stored schema of ns in name order and the
// revision of each by name.
func (s *Store) readSchemas(ctx context.Context, q execer, ns string) ([]xdb.SchemaDef, map[string]int64, error) {
	query := "SELECT name, revision, def FROM " + SchemasTable + " ORDER BY name"

	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, s.classify(err)
	}
	defer func() { _ = rows.Close() }()

	var defs []xdb.SchemaDef
	revs := map[string]int64{}
	for rows.Next() {
		var (
			name string
			rev  int64
			raw  any
		)
		if err := rows.Scan(&name, &rev, &raw); err != nil {
			return nil, nil, s.classify(err)
		}

		data, _ := rawBytes(raw)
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

// parseCatalogDef decodes a catalog def of schema name in namespace ns, with
// the revision of its row.
func parseCatalogDef(ns, name string, rev int64, data []byte) (xdb.SchemaDef, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return xdb.SchemaDef{}, fmt.Errorf("sqlstore: schema %q: invalid catalog def: %w", name, err)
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
		return xdb.SchemaDef{}, fmt.Errorf("sqlstore: schema %q: %w", name, err)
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

	stmt := "INSERT INTO " + SchemasTable + " (name, revision, def) VALUES (" +
		quoteLiteral(name) + ", " +
		strconv.FormatInt(rev, 10) + ", " +
		quoteLiteral(string(stored)) + ")" +
		" ON CONFLICT (name) DO UPDATE SET revision = excluded.revision, def = excluded.def"
	return stmt, nil
}

// catalogDelete returns the statement that removes the catalog row of name.
func catalogDelete(name string) string {
	return "DELETE FROM " + SchemasTable + " WHERE name = " + quoteLiteral(name)
}

// quoteLiteral returns s as a standard SQL string literal.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// execAll runs stmts in order on q.
func (s *Store) execAll(ctx context.Context, q execer, stmts []string) error {
	for _, stmt := range stmts {
		if _, err := q.ExecContext(ctx, stmt); err != nil {
			err = s.classify(err)
			return cmp.Or(guardError(stmt, err), err)
		}
	}
	return nil
}
