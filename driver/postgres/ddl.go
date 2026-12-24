package postgres

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// The DDL is plain Postgres. Every statement is idempotent (IF EXISTS, IF
// NOT EXISTS, or a DO block that checks the catalog first), so a plan runs on
// any state it was planned against.
//
// A [xdb.Single] edge column gets the comment "xdb:ref <target>" and a real
// FOREIGN KEY when its target table exists. A plan creates schemas in name
// order, so a target can come after its owner: the CREATE of the target then
// attaches every foreign key that waits for it.
//
// Changing between [xdb.ModeStrict] and [xdb.ModeKV] converts the table when
// its primary key has the other shape: (id) for a column table, (id, attr)
// for a KV table.

// refComment marks a single edge column with its target schema.
const refComment = "xdb:ref "

// doTag delimits the body of a DO block.
const doTag = "$xdb$"

// DDL returns the statements of one change. def is the desired schema, or
// the current schema for [xdb.ChangeDropSchema].
// Errors match [xdb.ErrInvalidArgument] or [xdb.ErrUnsupported].
func (d *dialect) DDL(change xdb.Change, def *xdb.SchemaDef) ([]string, error) {
	if def == nil {
		return nil, invalidArg("postgres: %s needs a schema", change.Kind())
	}

	g := newDDLGen(d, *def)
	target := change.Target()

	switch change.Kind() {
	case xdb.ChangeCreateSchema:
		return g.createSchema()
	case xdb.ChangeDropSchema:
		return g.dropSchema(), nil
	case xdb.ChangeAlterSchema:
		return g.alterSchema()
	case xdb.ChangeAddField:
		return g.addField(target)
	case xdb.ChangeDropField:
		return g.dropField(target)
	case xdb.ChangeAlterField:
		return g.alterField(target)
	case xdb.ChangeRenameField:
		return g.renameField(target)
	case xdb.ChangeAddIndex:
		return g.addIndex(target)
	case xdb.ChangeDropIndex:
		return []string{"DROP INDEX IF EXISTS " + g.index(target)}, nil
	case xdb.ChangeAddEdge:
		return g.addEdge(target)
	case xdb.ChangeDropEdge:
		return g.dropEdge(target)
	case xdb.ChangeAlterEdge:
		return g.alterEdge(target, change.Destructive())
	default:
		return nil, &xdb.Error{
			Code:    xdb.CodeUnsupported,
			Message: fmt.Sprintf("postgres: unknown change kind %q", change.Kind()),
			Err:     xdb.ErrUnsupported,
		}
	}
}

// ddlGen builds the DDL of one schema.
type ddlGen struct {
	d     *dialect
	def   xdb.SchemaDef
	name  string // bare schema name
	table string // quoted table name
	kv    bool
	log   bool
}

func newDDLGen(d *dialect, def xdb.SchemaDef) *ddlGen {
	name := def.URI().Schema()
	return &ddlGen{
		d:     d,
		def:   def,
		name:  name,
		table: quoteIdent(name),
		kv:    sqlstore.UsesKV(def),
		log:   def.Mode() == xdb.ModeLog,
	}
}

// --- Schemas ---

func (g *ddlGen) createSchema() ([]string, error) {
	if g.kv {
		stmts := []string{"CREATE TABLE " + g.table + " (\n" + g.kvColumns() + "\n)"}
		stmts = append(stmts, g.tableComment()...)
		return append(stmts, g.edgesTable()...), nil
	}
	if g.log {
		return g.createLog()
	}

	cols, err := g.columns()
	if err != nil {
		return nil, err
	}
	stmts := []string{
		"CREATE TABLE " + g.table + " (\n" +
			"  id TEXT COLLATE \"C\" PRIMARY KEY,\n" +
			cols +
			"  _version BIGINT NOT NULL DEFAULT 1,\n" +
			"  _updated TIMESTAMPTZ NOT NULL DEFAULT now()\n" +
			")",
	}

	stmts = append(stmts, g.indexes()...)
	for name, e := range g.def.Edges() {
		if e.Cardinality() == xdb.Single {
			stmts = append(stmts,
				g.refComment(name, e),
				doBlock(g.addForeignKey(name, e, false), false),
			)
		}
	}
	stmts = append(stmts, g.tableComment()...)
	for name, f := range g.def.Fields() {
		if f.Description() != "" {
			stmts = append(stmts, g.columnComment(name, f))
		}
	}
	stmts = append(stmts, doBlock(g.attachWaitingKeys(), true))
	return append(stmts, g.edgesTable()...), nil
}

// createLog creates the sequence and the table of a log, and its row in
// [logsTable]. The sequence belongs to the seq column, so it goes with the
// table.
func (g *ddlGen) createLog() ([]string, error) {
	cols, err := g.columns()
	if err != nil {
		return nil, err
	}

	seq := quoteIdent(objectName(g.name + "_seq"))
	part, partitioned := g.def.Partition()
	key, suffix := "(seq)", ""
	if partitioned {
		key = "(_ts, seq)"
		suffix = " PARTITION BY RANGE (" + quoteIdent(part.Field()) + ")"
	}

	stmts := []string{
		"CREATE SEQUENCE " + seq,
		"CREATE TABLE " + g.table + " (\n" +
			"  seq BIGINT NOT NULL DEFAULT nextval(" + quoteLiteral(seq) + "),\n" +
			cols +
			"  _ts TIMESTAMPTZ NOT NULL,\n" +
			"  PRIMARY KEY " + key + "\n" +
			")" + suffix,
		"ALTER SEQUENCE " + seq + " OWNED BY " + g.table + ".seq",
	}
	if partitioned {
		stmts = append(stmts, g.createIndex(seqIndex, []string{"seq"}, false))
	}
	stmts = append(stmts, g.indexes()...)
	stmts = append(stmts, g.tableComment()...)
	for name, f := range g.def.Fields() {
		if f.Description() != "" {
			stmts = append(stmts, g.columnComment(name, f))
		}
	}
	return append(stmts, "INSERT INTO "+logsTable+" (schema) VALUES ("+quoteLiteral(g.name)+")"), nil
}

// dropSchema drops the tables of the current schema. CASCADE drops the
// foreign keys of other tables that point to it; their columns keep the
// xdb:ref comment, so that a new table of the same name attaches them again.
func (g *ddlGen) dropSchema() []string {
	var stmts []string
	if sqlstore.HasEdgesTable(g.def) {
		stmts = append(stmts, "DROP TABLE IF EXISTS "+g.edges())
	}
	if g.log {
		stmts = append(stmts, "DELETE FROM "+logsTable+" WHERE schema = "+quoteLiteral(g.name))
	}
	return append(stmts, "DROP TABLE IF EXISTS "+g.table+" CASCADE")
}

func (g *ddlGen) alterSchema() ([]string, error) {
	if g.log {
		return []string{g.tableCommentOrNull()}, nil
	}

	stmts, err := g.conform()
	if err != nil {
		return nil, err
	}
	return append(stmts, g.tableCommentOrNull()), nil
}

// --- Fields ---

func (g *ddlGen) addField(name string) ([]string, error) {
	f, err := g.field(name)
	if err != nil {
		return nil, err
	}

	col, err := g.columnDef(name, f)
	if err != nil {
		return nil, err
	}
	stmts := []string{"ALTER TABLE " + g.table + " ADD COLUMN IF NOT EXISTS " + col}
	if f.Description() != "" {
		stmts = append(stmts, g.columnComment(name, f))
	}
	return stmts, nil
}

func (g *ddlGen) dropField(name string) ([]string, error) {
	if g.kv {
		return nil, nil
	}
	return []string{"ALTER TABLE " + g.table + " DROP COLUMN IF EXISTS " + quoteIdent(name)}, nil
}

func (g *ddlGen) renameField(name string) ([]string, error) {
	f, err := g.field(name)
	if err != nil {
		return nil, err
	}
	old := f.RenamedFrom()
	if old == "" {
		return nil, invalidArg("postgres: field %q of %s has no renamed_from", name, g.name)
	}

	return []string{
		"ALTER TABLE " + g.table + " RENAME COLUMN " + quoteIdent(old) + " TO " + quoteIdent(name),
		"ALTER INDEX IF EXISTS " + g.index(old) + " RENAME TO " + g.index(name),
	}, nil
}

// alterField moves the column of name to the desired kind, default,
// required flag, and description. A kind change converts the values that
// convert cleanly and sets the others to NULL.
func (g *ddlGen) alterField(name string) ([]string, error) {
	f, err := g.field(name)
	if err != nil {
		return nil, err
	}
	col := quoteIdent(name)
	alter := "ALTER TABLE " + g.table + " ALTER COLUMN " + col

	retype := "  IF (\n" +
		"    SELECT format_type(atttypid, atttypmod) FROM pg_attribute\n" +
		"    WHERE attrelid = to_regclass(" + quoteLiteral(g.table) + ")" +
		" AND attname = " + quoteLiteral(name) + " AND NOT attisdropped\n" +
		"  ) <> " + quoteLiteral(pgTypeName(f.Kind())) + " THEN\n" +
		"    " + alter + " DROP DEFAULT;\n" +
		"    " + alter + " TYPE " + g.columnType(f.Kind()) + " USING " + castExpr(col, f.Kind()) + ";\n" +
		"  END IF;\n"
	stmts := []string{doBlock(retype, false)}

	def := f.Default()
	if def.IsNull() {
		stmts = append(stmts, alter+" DROP DEFAULT")
	} else {
		lit, err := sqlLiteral(def)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, alter+" SET DEFAULT "+lit)
		if f.Required() {
			stmts = append(stmts, "UPDATE "+g.table+" SET "+col+" = "+lit+" WHERE "+col+" IS NULL")
		}
	}

	if f.Required() {
		stmts = append(stmts, alter+" SET NOT NULL")
	} else {
		stmts = append(stmts, alter+" DROP NOT NULL")
	}
	return append(stmts, g.columnComment(name, f)), nil
}

func (g *ddlGen) addIndex(name string) ([]string, error) {
	if f, ok := g.def.Field(name); ok {
		return []string{g.indexStmt(name, f)}, nil
	}
	if name == xdb.IdempotencyIndex {
		return []string{g.keyIndex()}, nil
	}

	for cols := range g.def.Indexes() {
		if strings.Join(cols, ",") == name {
			return []string{g.compoundIndex(cols)}, nil
		}
	}
	return nil, invalidArg("postgres: schema %s has no index %q", g.name, name)
}

// --- Edges ---

func (g *ddlGen) addEdge(name string) ([]string, error) {
	e, err := g.edge(name)
	if err != nil {
		return nil, err
	}

	if e.Cardinality() != xdb.Single {
		return g.edgesTable(), nil
	}
	return []string{
		"ALTER TABLE " + g.table + " ADD COLUMN IF NOT EXISTS " + g.edgeColumnDef(name, e),
		g.refComment(name, e),
		doBlock(g.addForeignKey(name, e, false), false),
	}, nil
}

// dropEdge removes the column of a single edge, or the links of a many edge.
// The edges table goes with the last many edge.
func (g *ddlGen) dropEdge(name string) ([]string, error) {
	var stmts []string
	if !g.kv {
		stmts = append(stmts, "ALTER TABLE "+g.table+" DROP COLUMN IF EXISTS "+g.edgeColumn(name))
	}
	return append(stmts, g.dropLinks(name)...), nil
}

// alterEdge moves edge name to its desired cardinality, target, and required
// flag. A destructive change of a many edge drops its links, which point to
// the old target. A single edge keeps the IDs that exist in its new target.
func (g *ddlGen) alterEdge(name string, destructive bool) ([]string, error) {
	e, err := g.edge(name)
	if err != nil {
		return nil, err
	}

	var stmts []string

	if e.Cardinality() != xdb.Single {
		if !g.kv {
			stmts = append(stmts, "ALTER TABLE "+g.table+" DROP COLUMN IF EXISTS "+g.edgeColumn(name))
		}
		stmts = append(stmts, g.edgesTable()...)
		if destructive {
			stmts = append(stmts, g.deleteLinks(name))
		}
		return stmts, nil
	}

	alter := "ALTER TABLE " + g.table + " ALTER COLUMN " + g.edgeColumn(name)
	stmts = append(stmts,
		"ALTER TABLE "+g.table+" ADD COLUMN IF NOT EXISTS "+g.edgeColumnDef(name, e),
		"ALTER TABLE "+g.table+" DROP CONSTRAINT IF EXISTS "+g.foreignKey(name),
	)
	if !e.Required() {
		stmts = append(stmts, alter+" DROP NOT NULL")
	}
	stmts = append(stmts,
		g.refComment(name, e),
		doBlock(g.addForeignKey(name, e, true), false),
	)
	if e.Required() {
		stmts = append(stmts, alter+" SET NOT NULL")
	}
	return append(stmts, g.dropLinks(name)...), nil
}

// dropLinks deletes the many links of edge name, or drops the edges table
// when def has no many edge left.
func (g *ddlGen) dropLinks(name string) []string {
	if !sqlstore.HasEdgesTable(g.def) {
		return []string{"DROP TABLE IF EXISTS " + g.edges()}
	}
	return append(g.edgesTable(), g.deleteLinks(name))
}

func (g *ddlGen) deleteLinks(name string) string {
	return "DELETE FROM " + g.edges() + " WHERE rel = " + quoteLiteral(name)
}

// edgesTable creates the edges table when def has a many edge. The links of
// a column table go with their source row.
func (g *ddlGen) edgesTable() []string {
	if !sqlstore.HasEdgesTable(g.def) {
		return nil
	}

	src := "  src TEXT COLLATE \"C\" NOT NULL"
	if !g.kv {
		src += " REFERENCES " + g.table + " (id) ON DELETE CASCADE"
	}
	edges := sqlstore.EdgesTable(g.name)

	return []string{
		"CREATE TABLE IF NOT EXISTS " + g.edges() + " (\n" +
			src + ",\n" +
			"  rel TEXT COLLATE \"C\" NOT NULL,\n" +
			"  dst TEXT COLLATE \"C\" NOT NULL,\n" +
			"  props JSONB,\n" +
			"  _updated TIMESTAMPTZ NOT NULL DEFAULT now(),\n" +
			"  PRIMARY KEY (src, rel, dst)\n" +
			")",
		"CREATE INDEX IF NOT EXISTS " + quoteIdent(objectName("ix_"+edges+"_rel_dst")) +
			" ON " + g.edges() + " (rel, dst)",
	}
}

// --- Foreign keys ---

// addForeignKey returns the PL/pgSQL that adds the foreign key of single edge
// name when its target is a column table. With clean it first clears the IDs
// that the target does not hold.
func (g *ddlGen) addForeignKey(name string, e xdb.EdgeDef, clean bool) string {
	target := quoteIdent(e.Target())
	col := g.edgeColumn(name)
	fk := objectName(g.name + "_" + name + "_id_fkey")

	body := "  IF EXISTS (\n" +
		"    SELECT 1 FROM pg_constraint\n" +
		"    WHERE conrelid = to_regclass(" + quoteLiteral(target) + ") AND contype = 'p' AND cardinality(conkey) = 1\n" +
		"  ) AND NOT EXISTS (\n" +
		"    SELECT 1 FROM pg_constraint\n" +
		"    WHERE conrelid = to_regclass(" + quoteLiteral(g.table) + ") AND conname = " + quoteLiteral(fk) + "\n" +
		"  ) THEN\n"
	if clean {
		body += "    UPDATE " + g.table + " SET " + col + " = NULL\n" +
			"    WHERE " + col + " IS NOT NULL\n" +
			"    AND NOT EXISTS (SELECT 1 FROM " + target + " r WHERE r.id = " + g.table + "." + col + ");\n"
	}
	body += "    ALTER TABLE " + g.table + " ADD CONSTRAINT " + quoteIdent(fk) +
		" FOREIGN KEY (" + col + ") REFERENCES " + target + " (id);\n" +
		"  END IF;\n"
	return body
}

// attachWaitingKeys returns the PL/pgSQL that adds a foreign key to this
// table for every column marked "xdb:ref <schema>" that has none. NOT VALID
// skips rows written before the table existed and checks every later write.
func (g *ddlGen) attachWaitingKeys() string {
	stmt := "ALTER TABLE %s ADD CONSTRAINT %I FOREIGN KEY (%I) REFERENCES " + g.table + " (id) NOT VALID"
	name := objectNameSQL("r.relname || '_' || r.attname || '_fkey'")

	return "  FOR r IN\n" +
		"    SELECT c.oid::regclass::text AS tbl, c.relname::text AS relname, a.attname::text AS attname\n" +
		"    FROM pg_description d\n" +
		"    JOIN pg_class c ON c.oid = d.objoid\n" +
		"    JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.objsubid\n" +
		"    WHERE d.classoid = 'pg_class'::regclass\n" +
		"    AND d.description = " + quoteLiteral(refComment+g.name) + "\n" +
		"    AND pg_table_is_visible(c.oid)\n" +
		"    AND NOT EXISTS (\n" +
		"      SELECT 1 FROM pg_constraint k\n" +
		"      WHERE k.conrelid = c.oid AND k.contype = 'f' AND k.conkey = ARRAY[a.attnum]\n" +
		"    )\n" +
		"  LOOP\n" +
		"    EXECUTE format(" + quoteLiteral(stmt) + ", r.tbl, " + name + ", r.attname);\n" +
		"  END LOOP;\n"
}

func (g *ddlGen) refComment(name string, e xdb.EdgeDef) string {
	return "COMMENT ON COLUMN " + g.table + "." + g.edgeColumn(name) + " IS " + quoteLiteral(refComment+e.Target())
}

func (g *ddlGen) foreignKey(name string) string {
	return quoteIdent(objectName(g.name + "_" + name + "_id_fkey"))
}

// --- Layout conversion ---

// conform converts the table to the layout of def (KV or column table).
func (g *ddlGen) conform() ([]string, error) {
	if g.kv {
		return []string{doBlock(g.toKV(), false)}, nil
	}

	body, err := g.fromKV()
	if err != nil {
		return nil, err
	}
	return []string{doBlock(body, true)}, nil
}

// pkWidth returns the PL/pgSQL condition that the table's primary key has n
// columns.
func (g *ddlGen) pkWidth(n int) string {
	return "EXISTS (\n" +
		"    SELECT 1 FROM pg_constraint\n" +
		"    WHERE conrelid = to_regclass(" + quoteLiteral(g.table) + ") AND contype = 'p' AND cardinality(conkey) = " + strconv.Itoa(n) + "\n" +
		"  )"
}

// toKV converts a column table to an empty KV table. The typed columns are
// the dropped fields of the mode change.
func (g *ddlGen) toKV() string {
	tmp, tmpPK, pk := g.swapNames()

	return "  IF " + g.pkWidth(1) + " THEN\n" +
		"    CREATE TABLE " + tmp + " (\n" + g.kvColumnsNamed(tmpPK) + "\n    );\n" +
		"    DROP TABLE " + g.table + " CASCADE;\n" +
		"    ALTER TABLE " + tmp + " RENAME TO " + g.table + ";\n" +
		"    ALTER TABLE " + g.table + " RENAME CONSTRAINT " + tmpPK + " TO " + pk + ";\n" +
		"  END IF;\n"
}

// fromKV converts a KV table to the column table of def. Each declared
// attribute moves to its column when its value has the column kind.
func (g *ddlGen) fromKV() (string, error) {
	tmp, tmpPK, pk := g.swapNames()

	cols, err := g.columns()
	if err != nil {
		return "", err
	}

	names := []string{"id"}
	exprs := []string{"id"}
	for name, f := range g.def.Fields() {
		v := "(array_agg(value) FILTER (WHERE attr = " + quoteLiteral(name) + "))[1]"
		expr := extractExpr(f.Kind(), v)
		if !f.Default().IsNull() {
			lit, err := sqlLiteral(f.Default())
			if err != nil {
				return "", err
			}
			expr = "COALESCE(" + expr + ", " + lit + ")"
		}
		names = append(names, quoteIdent(name))
		exprs = append(exprs, expr)
	}
	for name, e := range g.def.Edges() {
		if e.Cardinality() != xdb.Single {
			continue
		}
		v := "(array_agg(value) FILTER (WHERE attr = " + quoteLiteral(name) + "))[1]"
		names = append(names, g.edgeColumn(name))
		exprs = append(exprs, extractExpr(xdb.String, v))
	}
	names = append(names, "_version", "_updated")
	exprs = append(exprs, "max(_version)", "max(_updated)")

	body := "  IF " + g.pkWidth(2) + " THEN\n" +
		"    CREATE TABLE " + tmp + " (\n" +
		"  id TEXT COLLATE \"C\" NOT NULL,\n" +
		cols +
		"  _version BIGINT NOT NULL DEFAULT 1,\n" +
		"  _updated TIMESTAMPTZ NOT NULL DEFAULT now(),\n" +
		"  CONSTRAINT " + tmpPK + " PRIMARY KEY (id)\n" +
		"    );\n" +
		"    INSERT INTO " + tmp + " (" + strings.Join(names, ", ") + ")\n" +
		"    SELECT " + strings.Join(exprs, ",\n      ") + "\n" +
		"    FROM " + g.table + " GROUP BY id;\n" +
		"    DROP TABLE " + g.table + " CASCADE;\n" +
		"    ALTER TABLE " + tmp + " RENAME TO " + g.table + ";\n" +
		"    ALTER TABLE " + g.table + " RENAME CONSTRAINT " + tmpPK + " TO " + pk + ";\n"
	for _, stmt := range g.indexes() {
		body += "    " + stmt + ";\n"
	}
	for name, e := range g.def.Edges() {
		if e.Cardinality() == xdb.Single {
			body += "    " + g.refComment(name, e) + ";\n"
		}
	}
	body += g.attachWaitingKeys()
	return body + "  END IF;\n", nil
}

// swapNames returns the quoted names of the conversion table, its primary
// key, and the final primary key.
func (g *ddlGen) swapNames() (tmp, tmpPK, pk string) {
	tmp = quoteIdent(objectName(g.name + "__xdb_new"))
	tmpPK = quoteIdent(objectName(g.name + "__xdb_new_pkey"))
	pk = quoteIdent(objectName(g.name + "_pkey"))
	return tmp, tmpPK, pk
}

// --- Columns ---

func (g *ddlGen) kvColumns() string {
	return "  id TEXT COLLATE \"C\" NOT NULL,\n" +
		"  attr TEXT COLLATE \"C\" NOT NULL,\n" +
		"  value JSONB NOT NULL,\n" +
		"  _version BIGINT NOT NULL,\n" +
		"  _updated TIMESTAMPTZ NOT NULL,\n" +
		"  PRIMARY KEY (id, attr)"
}

func (g *ddlGen) kvColumnsNamed(pk string) string {
	return strings.Replace(g.kvColumns(), "  PRIMARY KEY", "  CONSTRAINT "+pk+" PRIMARY KEY", 1)
}

// columns returns the field and single edge column lines of a column table,
// each ending in ",\n".
func (g *ddlGen) columns() (string, error) {
	var b strings.Builder
	for name, f := range g.def.Fields() {
		col, err := g.columnDef(name, f)
		if err != nil {
			return "", err
		}
		b.WriteString("  " + col + ",\n")
	}
	for name, e := range g.def.Edges() {
		if e.Cardinality() == xdb.Single {
			b.WriteString("  " + g.edgeColumnDef(name, e) + ",\n")
		}
	}
	return b.String(), nil
}

func (g *ddlGen) columnDef(name string, f xdb.FieldDef) (string, error) {
	col := quoteIdent(name) + " " + g.columnType(f.Kind())
	if f.Required() {
		col += " NOT NULL"
	}
	if !f.Default().IsNull() {
		lit, err := sqlLiteral(f.Default())
		if err != nil {
			return "", fmt.Errorf("postgres: default of field %q: %w", name, err)
		}
		col += " DEFAULT " + lit
	}
	return col, nil
}

// columnType returns the column type of kind k. Text compares in byte
// order, as in Go.
func (g *ddlGen) columnType(k xdb.Kind) string {
	if k == xdb.String {
		return "TEXT COLLATE \"C\""
	}
	return g.d.SQLType(k)
}

func (g *ddlGen) edgeColumn(name string) string {
	return quoteIdent(sqlstore.SingleEdgeColumn(name))
}

func (g *ddlGen) edgeColumnDef(name string, e xdb.EdgeDef) string {
	col := g.edgeColumn(name) + " TEXT COLLATE \"C\""
	if e.Required() {
		col += " NOT NULL"
	}
	return col
}

func (g *ddlGen) edges() string {
	return quoteIdent(sqlstore.EdgesTable(g.name))
}

func (g *ddlGen) index(field string) string {
	return quoteIdent(objectName("ix_" + g.name + "_" + field))
}

func (g *ddlGen) indexes() []string {
	var stmts []string
	for name, f := range g.def.Fields() {
		if f.Indexed() || f.Unique() {
			stmts = append(stmts, g.indexStmt(name, f))
		}
	}
	for cols := range g.def.Indexes() {
		stmts = append(stmts, g.compoundIndex(cols))
	}
	if g.def.IdempotencyKey() != "" {
		stmts = append(stmts, g.keyIndex())
	}
	return stmts
}
func (g *ddlGen) indexStmt(name string, f xdb.FieldDef) string {
	return g.createIndex(name, []string{quoteIdent(name)}, f.Unique())
}

// compoundIndex returns the index over cols declared with [xdb.Index]. A dot
// path indexes the text of its value, with the expression that a string filter
// on the path compiles to.
func (g *ddlGen) compoundIndex(cols []string) string {
	exprs := make([]string, len(cols))
	for i, col := range cols {
		exprs[i] = quoteIdent(col)
		if root, path, isPath := strings.Cut(col, "."); isPath {
			exprs[i] = g.d.JSONExtractExpr(quoteIdent(root), strings.Split(path, "."), xdb.String)
		}
	}
	return g.createIndex(strings.Join(cols, ","), exprs, false)
}

// keyIndex returns the unique index of the idempotency key. A unique index of
// a partitioned table must include the partition field, so an append also
// looks for the key in every partition.
func (g *ddlGen) keyIndex() string {
	exprs := []string{quoteIdent(g.def.IdempotencyKey())}
	if part, partitioned := g.def.Partition(); partitioned {
		exprs = append(exprs, quoteIdent(part.Field()))
	}
	return g.createIndex(xdb.IdempotencyIndex, exprs, true)
}

func (g *ddlGen) createIndex(name string, exprs []string, unique bool) string {
	create := "CREATE INDEX"
	if unique {
		create = "CREATE UNIQUE INDEX"
	}
	return create + " IF NOT EXISTS " + g.index(name) + " ON " + g.table + " (" + strings.Join(exprs, ", ") + ")"
}

func (g *ddlGen) tableComment() []string {
	if g.def.Description() == "" {
		return nil
	}
	return []string{g.tableCommentOrNull()}
}

func (g *ddlGen) tableCommentOrNull() string {
	return "COMMENT ON TABLE " + g.table + " IS " + literalOrNull(g.def.Description())
}

func (g *ddlGen) columnComment(name string, f xdb.FieldDef) string {
	return "COMMENT ON COLUMN " + g.table + "." + quoteIdent(name) + " IS " + literalOrNull(f.Description())
}

func (g *ddlGen) field(name string) (xdb.FieldDef, error) {
	f, ok := g.def.Field(name)
	if !ok {
		return xdb.FieldDef{}, invalidArg("postgres: schema %s has no field %q", g.name, name)
	}
	return f, nil
}

func (g *ddlGen) edge(name string) (xdb.EdgeDef, error) {
	e, ok := g.def.Edge(name)
	if !ok {
		return xdb.EdgeDef{}, invalidArg("postgres: schema %s has no edge %q", g.name, name)
	}
	return e, nil
}

// --- SQL helpers ---

// doBlock wraps PL/pgSQL body in a DO statement. withRecord declares the
// loop variable r.
func doBlock(body string, withRecord bool) string {
	head := "DO " + doTag + "\n"
	if withRecord {
		head += "DECLARE\n  r record;\n"
	}
	return head + "BEGIN\n" + body + "END\n" + doTag
}

func literalOrNull(s string) string {
	if s == "" {
		return "NULL"
	}
	return quoteLiteral(s)
}

// pgTypeName returns the format_type() name of the column type of kind k.
func pgTypeName(k xdb.Kind) string {
	switch k {
	case xdb.Int:
		return "bigint"
	case xdb.Float:
		return "double precision"
	case xdb.Bool:
		return "boolean"
	case xdb.Bytes:
		return "bytea"
	case xdb.Time:
		return "timestamp with time zone"
	case xdb.JSON:
		return "jsonb"
	default:
		return "text"
	}
}

// castExpr converts column col of any type to kind k through its text form.
// A value that does not convert cleanly becomes NULL.
func castExpr(col string, k xdb.Kind) string {
	txt := col + "::text"
	switch k {
	case xdb.Int:
		return "CASE WHEN " + txt + " ~ '^-?[0-9]+$' THEN " + txt + "::bigint END"
	case xdb.Float:
		return "CASE WHEN " + txt + " ~ '^-?[0-9]+(\\.[0-9]+)?([eE][-+]?[0-9]+)?$' THEN " + txt + "::double precision END"
	case xdb.Bool:
		return "CASE WHEN " + txt + " IN ('true', 'false') THEN " + txt + "::boolean END"
	case xdb.Bytes:
		return "convert_to(" + txt + ", 'UTF8')"
	case xdb.Time:
		return "NULL::timestamptz"
	case xdb.JSON:
		return "to_jsonb(" + col + ")"
	default:
		return txt
	}
}

// extractExpr converts the KV JSON document v to a column value of kind k,
// following the sqlstore JSON codec. A value of another kind becomes NULL.
func extractExpr(k xdb.Kind, v string) string {
	isType := func(t string) string { return "jsonb_typeof(" + v + ") = '" + t + "'" }
	scalar := v + " #>> '{}'"

	switch k {
	case xdb.Int:
		return "CASE WHEN " + isType("number") + " AND " + scalar + " ~ '^-?[0-9]+$' THEN (" + scalar + ")::bigint END"
	case xdb.Float:
		return "CASE WHEN " + isType("number") + " THEN (" + scalar + ")::double precision END"
	case xdb.Bool:
		return "CASE WHEN " + isType("boolean") + " THEN (" + scalar + ")::boolean END"
	case xdb.Bytes:
		return "decode(" + v + " ->> '$bytes', 'base64')"
	case xdb.Time:
		return "(" + v + " ->> '$time')::timestamptz"
	case xdb.JSON:
		return v
	default:
		return "CASE WHEN " + isType("string") + " THEN " + scalar + " END"
	}
}

// sqlLiteral returns v as a SQL literal of its column type.
func sqlLiteral(v xdb.Value) (string, error) {
	switch v.Kind() {
	case xdb.String:
		s, err := v.AsString()
		return quoteLiteral(s), err
	case xdb.Int:
		n, err := v.AsInt()
		return strconv.FormatInt(n, 10), err
	case xdb.Float:
		f, err := v.AsFloat()
		if err != nil {
			return "", err
		}
		special := math.IsNaN(f) || math.IsInf(f, 0)
		if special {
			return quoteLiteral(strconv.FormatFloat(f, 'g', -1, 64)) + "::double precision", nil
		}
		return strconv.FormatFloat(f, 'g', -1, 64), nil
	case xdb.Bool:
		b, err := v.AsBool()
		if b {
			return "TRUE", err
		}
		return "FALSE", err
	case xdb.Bytes:
		b, err := v.AsBytes()
		return quoteLiteral(`\x`+hex.EncodeToString(b)) + "::bytea", err
	case xdb.Time:
		t, err := v.AsTime()
		return quoteLiteral(t.UTC().Format(time.RFC3339Nano)) + "::timestamptz", err
	case xdb.JSON:
		j, err := v.AsJSON()
		if err != nil {
			return "", err
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, j); err != nil {
			return "", fmt.Errorf("%w: invalid JSON default: %w", xdb.ErrInvalidArgument, err)
		}
		return quoteLiteral(buf.String()) + "::jsonb", nil
	default:
		return "", fmt.Errorf("%w: no literal for kind %s", xdb.ErrInvalidArgument, v.Kind())
	}
}
