package sqlite

import (
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// DDL returns the SQLite statements for one schema change. def is the
// desired schema, or the current schema for [xdb.ChangeDropSchema].
//
// SQLite cannot alter a column in place, so a changed field or single edge
// is rebuilt column by column: rename the old column, add the new one, copy
// the values, and drop the old column.
//
// [xdb.Change] carries only the desired schema. The previous kind, target,
// and cardinality come from [xdb.Change.Detail]. Changing between
// [xdb.ModeStrict] and [xdb.ModeKV] drops and recreates the schema table.
func (d *dialect) DDL(change xdb.Change, def *xdb.SchemaDef) ([]string, error) {
	if def == nil {
		return nil, invalidArgument("sqlite: DDL needs a schema")
	}

	m := migration{
		d:      d,
		def:    *def,
		table:  def.URI().Schema(),
		change: change,
	}

	switch change.Kind() {
	case xdb.ChangeCreateSchema:
		return m.createSchema()
	case xdb.ChangeDropSchema:
		return m.dropSchema(), nil
	case xdb.ChangeAlterSchema:
		return m.alterSchema()
	case xdb.ChangeAddField:
		return m.addField()
	case xdb.ChangeDropField:
		return m.dropField()
	case xdb.ChangeRenameField:
		return m.renameField()
	case xdb.ChangeAlterField:
		return m.alterField()
	case xdb.ChangeAddIndex:
		return m.addIndex()
	case xdb.ChangeDropIndex:
		return []string{dropIndex(m.table, change.Target())}, nil
	case xdb.ChangeAddEdge:
		return m.addEdge()
	case xdb.ChangeDropEdge:
		return m.dropEdge(), nil
	case xdb.ChangeAlterEdge:
		return m.alterEdge()
	default:
		return nil, unsupported("sqlite: unknown schema change %q", change.Kind())
	}
}

// migration builds the statements of one change to the table of def.
type migration struct {
	d      *dialect
	def    xdb.SchemaDef
	table  string
	change xdb.Change
}

// --- Schemas ---

func (m migration) createSchema() ([]string, error) {
	if sqlstore.UsesKV(m.def) {
		stmts := []string{m.kvTable()}
		return append(stmts, m.edgesTable()...), nil
	}

	isLog := m.def.Mode() == xdb.ModeLog
	cols := []string{"id TEXT NOT NULL PRIMARY KEY"}
	if isLog {
		cols = []string{"seq INTEGER PRIMARY KEY"}
	}
	var indexes []string

	for name, f := range m.def.Fields() {
		col, err := m.fieldColumn(name, f, columnCreate)
		if err != nil {
			return nil, err
		}
		cols = append(cols, col)

		if f.Indexed() {
			indexes = append(indexes, createIndex(m.table, name, f.Unique()))
		}
	}

	for name, e := range m.def.Edges() {
		if e.Cardinality() != xdb.Single {
			continue
		}
		col := sqlstore.SingleEdgeColumn(name)
		cols = append(cols, singleColumn(col, e, columnCreate))
		indexes = append(indexes, createIndex(m.table, col, false))
	}

	if isLog {
		cols = append(cols, "_ts TEXT NOT NULL")
	} else {
		cols = append(cols,
			"_version INTEGER NOT NULL DEFAULT 1",
			"_updated TEXT NOT NULL",
		)
	}
	indexes = append(indexes, m.schemaIndexes()...)

	table := "CREATE TABLE " + m.table + " (\n  " +
		strings.Join(cols, ",\n  ") +
		"\n) STRICT"

	stmts := []string{table}
	stmts = append(stmts, indexes...)
	return append(stmts, m.edgesTable()...), nil
}

// kvTable returns the table of a KV schema: one row per attribute, with the
// value as JSON text.
func (m migration) kvTable() string {
	return "CREATE TABLE " + m.table + " (\n" +
		"  id TEXT NOT NULL,\n" +
		"  attr TEXT NOT NULL,\n" +
		"  value TEXT NOT NULL CHECK (json_valid(value)),\n" +
		"  _version INTEGER NOT NULL DEFAULT 1,\n" +
		"  _updated TEXT NOT NULL,\n" +
		"  PRIMARY KEY (id, attr)\n" +
		") STRICT, WITHOUT ROWID"
}

// edgesTable returns the statements that create the edges table of the many
// edges of def, or nothing when def has none.
func (m migration) edgesTable() []string {
	if !sqlstore.HasEdgesTable(m.def) {
		return nil
	}

	edges := sqlstore.EdgesTable(m.table)
	return []string{
		"CREATE TABLE IF NOT EXISTS " + edges + " (\n" +
			"  src TEXT NOT NULL,\n" +
			"  rel TEXT NOT NULL,\n" +
			"  dst TEXT NOT NULL,\n" +
			"  props TEXT CHECK (json_valid(props)),\n" +
			"  _updated TEXT NOT NULL,\n" +
			"  PRIMARY KEY (src, rel, dst)\n" +
			") STRICT, WITHOUT ROWID",
		`CREATE INDEX IF NOT EXISTS "` + edges + `.rel_dst_idx" ON ` + edges + " (rel, dst)",
	}
}

func (m migration) dropSchema() []string {
	return []string{
		"DROP TABLE IF EXISTS " + sqlstore.EdgesTable(m.table),
		"DROP TABLE IF EXISTS " + m.table,
	}
}

// alterSchema handles a mode change. A description change needs no DDL.
func (m migration) alterSchema() ([]string, error) {
	if !m.hasNote("mode ") {
		return nil, nil
	}

	stmts := []string{"DROP TABLE IF EXISTS " + m.table}
	if sqlstore.UsesKV(m.def) {
		stmts = append(stmts, m.kvTable())
	} else {
		stmts = append(stmts,
			"CREATE TABLE "+m.table+" (\n"+
				"  id TEXT NOT NULL PRIMARY KEY,\n"+
				"  _version INTEGER NOT NULL DEFAULT 1,\n"+
				"  _updated TEXT NOT NULL\n"+
				") STRICT",
		)
	}
	if sqlstore.HasEdgesTable(m.def) {
		stmts = append(stmts, m.edgesTable()...)
		stmts = append(stmts, "DELETE FROM "+sqlstore.EdgesTable(m.table))
	}
	return stmts, nil
}

// --- Fields ---

func (m migration) addField() ([]string, error) {
	name := m.change.Target()
	f, ok := m.def.Field(name)
	if !ok {
		return nil, m.missing("field")
	}

	col, err := m.fieldColumn(name, f, columnAdd)
	if err != nil {
		return nil, err
	}
	return []string{"ALTER TABLE " + m.table + " ADD COLUMN " + col}, nil
}

func (m migration) dropField() ([]string, error) {
	if sqlstore.UsesKV(m.def) {
		return nil, nil
	}

	name := m.change.Target()
	return []string{
		dropIndex(m.table, name),
		"ALTER TABLE " + m.table + " DROP COLUMN " + name,
	}, nil
}

func (m migration) renameField() ([]string, error) {
	name := m.change.Target()
	f, ok := m.def.Field(name)
	if !ok || f.RenamedFrom() == "" {
		return nil, m.missing("renamed field")
	}

	old := f.RenamedFrom()
	stmts := []string{
		dropIndex(m.table, old),
		"ALTER TABLE " + m.table + " RENAME COLUMN " + old + " TO " + name,
	}
	if f.Indexed() {
		stmts = append(stmts, createIndex(m.table, name, f.Unique()))
	}
	return stmts, nil
}

// alterField rebuilds the column of a field whose kind, Required, or default
// changed. Values convert to the new kind where SQLite can do it without
// guessing, and become NULL otherwise. A newly required field without a
// default fails when a record has no value.
func (m migration) alterField() ([]string, error) {
	name := m.change.Target()
	f, ok := m.def.Field(name)
	if !ok {
		return nil, m.missing("field")
	}
	if m.onlyDescription() {
		return nil, nil
	}

	from := f.Kind()
	if k, ok := m.previousKind(); ok {
		from = k
	}

	col, err := m.fieldColumn(name, f, columnRebuild)
	if err != nil {
		return nil, err
	}

	value := convertExpr(oldColumn(name), from, f.Kind())
	if f.Required() && !f.Default().IsNull() {
		def, err := literal(f.Default())
		if err != nil {
			return nil, err
		}
		value = "COALESCE(" + value + ", " + def + ")"
	}

	stmts := []string{dropIndex(m.table, name)}
	stmts = append(stmts, m.rebuildColumn(name, col, value)...)
	if f.Indexed() {
		stmts = append(stmts, createIndex(m.table, name, f.Unique()))
	}
	return stmts, nil
}

// rebuildColumn replaces column name with the column definition col and
// fills it with value, an expression over [oldColumn].
func (m migration) rebuildColumn(name, col, value string) []string {
	old := oldColumn(name)
	return []string{
		"ALTER TABLE " + m.table + " RENAME COLUMN " + name + " TO " + old,
		"ALTER TABLE " + m.table + " ADD COLUMN " + col,
		"UPDATE " + m.table + " SET " + name + " = " + value,
		"ALTER TABLE " + m.table + " DROP COLUMN " + old,
	}
}

func (m migration) addIndex() ([]string, error) {
	name := m.change.Target()
	if f, ok := m.def.Field(name); ok {
		return []string{createIndex(m.table, name, f.Unique())}, nil
	}
	if name == xdb.IdempotencyIndex {
		return []string{m.keyIndex()}, nil
	}

	for cols := range m.def.Indexes() {
		if strings.Join(cols, ",") == name {
			return []string{m.compoundIndex(cols)}, nil
		}
	}
	return nil, m.missing("index")
}

// compoundIndex returns the index over cols declared with [xdb.Index]. A dot
// path indexes the expression that a string filter on the path compiles to.
func (m migration) compoundIndex(cols []string) string {
	exprs := make([]string, len(cols))
	for i, col := range cols {
		exprs[i] = col
		if root, path, isPath := strings.Cut(col, "."); isPath {
			exprs[i] = m.d.JSONExtractExpr(root, strings.Split(path, "."), xdb.String)
		}
	}

	return "CREATE INDEX IF NOT EXISTS " + indexName(m.table, strings.Join(cols, ",")) +
		" ON " + m.table + " (" + strings.Join(exprs, ", ") + ")"
}

// keyIndex returns the unique index of the idempotency key.
func (m migration) keyIndex() string {
	return "CREATE UNIQUE INDEX IF NOT EXISTS " + indexName(m.table, xdb.IdempotencyIndex) +
		" ON " + m.table + " (" + m.def.IdempotencyKey() + ")"
}

// schemaIndexes returns the indexes of def that do not belong to one field:
// those of [xdb.Index] and [xdb.IdempotencyKey].
func (m migration) schemaIndexes() []string {
	stmts := make([]string, 0, 1)
	if m.def.IdempotencyKey() != "" {
		stmts = append(stmts, m.keyIndex())
	}
	for cols := range m.def.Indexes() {
		stmts = append(stmts, m.compoundIndex(cols))
	}
	return stmts
}

// --- Edges ---

func (m migration) addEdge() ([]string, error) {
	name := m.change.Target()
	e, ok := m.def.Edge(name)
	if !ok {
		return nil, m.missing("edge")
	}

	if e.Cardinality() != xdb.Single {
		return m.edgesTable(), nil
	}

	col := sqlstore.SingleEdgeColumn(name)
	return []string{
		"ALTER TABLE " + m.table + " ADD COLUMN " + singleColumn(col, e, columnAdd),
		createIndex(m.table, col, false),
	}, nil
}

// dropEdge removes the links of a dropped many edge. [xdb.Change] does not
// say whether the dropped edge was single, so the plan probes for its
// <edge>_id column: adding the column fails when a single edge still owns
// it, and the plan stops with "duplicate column name".
func (m migration) dropEdge() []string {
	name := m.change.Target()
	edges := sqlstore.EdgesTable(m.table)

	stmts := []string{"DROP TABLE IF EXISTS " + edges}
	if sqlstore.HasEdgesTable(m.def) {
		stmts = []string{"DELETE FROM " + edges + " WHERE rel = " + quoteLiteral(name)}
	}
	if sqlstore.UsesKV(m.def) {
		return stmts
	}

	col := sqlstore.SingleEdgeColumn(name)
	return append(stmts,
		"ALTER TABLE "+m.table+" ADD COLUMN "+col+" TEXT",
		"ALTER TABLE "+m.table+" DROP COLUMN "+col,
	)
}

// alterEdge moves the links of an edge whose target, cardinality, or
// Required changed. Links to a target that the edge no longer allows are
// dropped.
func (m migration) alterEdge() ([]string, error) {
	name := m.change.Target()
	e, ok := m.def.Edge(name)
	if !ok {
		return nil, m.missing("edge")
	}
	if m.onlyDescription() {
		return nil, nil
	}

	oldTarget, newTarget := e.Target(), e.Target()
	if from, to, ok := m.noteArrow("target"); ok {
		oldTarget, newTarget = from, to
	}
	oldCard, newCard := e.Cardinality(), e.Cardinality()
	if from, to, ok := m.noteArrow("cardinality"); ok {
		oldCard, newCard = xdb.Cardinality(from), xdb.Cardinality(to)
	}

	wasSingle := oldCard == xdb.Single
	isSingle := newCard == xdb.Single
	switch {
	case wasSingle && isSingle:
		return m.rebuildSingle(name, e, oldTarget == newTarget), nil
	case wasSingle:
		return m.singleToMany(name, oldTarget, newTarget)
	case isSingle:
		return m.manyToSingle(name, e, oldTarget), nil
	default:
		return m.retargetMany(name, oldTarget, newTarget), nil
	}
}

// rebuildSingle rebuilds the column of a single edge with a new target or
// Required. It keeps the IDs only when the target is the same.
func (m migration) rebuildSingle(name string, e xdb.EdgeDef, sameTarget bool) []string {
	col := sqlstore.SingleEdgeColumn(name)

	value := "NULL"
	if sameTarget {
		value = oldColumn(col)
	}

	stmts := []string{dropIndex(m.table, col)}
	stmts = append(stmts, m.rebuildColumn(col, singleColumn(col, e, columnRebuild), value)...)
	return append(stmts, createIndex(m.table, col, false))
}

// singleToMany moves the IDs of a single edge column into the edges table.
func (m migration) singleToMany(name, oldTarget, newTarget string) ([]string, error) {
	if sqlstore.UsesKV(m.def) {
		return m.edgesTable(), nil
	}

	col := sqlstore.SingleEdgeColumn(name)
	stmts := m.edgesTable()

	dst := ""
	switch newTarget {
	case oldTarget:
		dst = col
	case "*":
		dst = quoteLiteral(oldTarget+"/") + " || " + col
	}
	if dst != "" {
		stmts = append(stmts,
			"INSERT OR IGNORE INTO "+sqlstore.EdgesTable(m.table)+" (src, rel, dst, props, _updated)"+
				" SELECT id, "+quoteLiteral(name)+", "+dst+", NULL, _updated FROM "+m.table+
				" WHERE "+col+" IS NOT NULL",
		)
	}

	return append(stmts,
		dropIndex(m.table, col),
		"ALTER TABLE "+m.table+" DROP COLUMN "+col,
	), nil
}

// manyToSingle keeps the smallest target ID of each record's links in the
// new single edge column, then deletes the links.
func (m migration) manyToSingle(name string, e xdb.EdgeDef, oldTarget string) []string {
	col := sqlstore.SingleEdgeColumn(name)
	edges := sqlstore.EdgesTable(m.table)
	rel := quoteLiteral(name)

	stmts := []string{"ALTER TABLE " + m.table + " ADD COLUMN " + singleColumn(col, e, columnRebuild)}

	newTarget := e.Target()
	prefix := quoteLiteral(newTarget + "/")
	switch oldTarget {
	case newTarget:
		stmts = append(stmts,
			"UPDATE "+m.table+" SET "+col+" = (SELECT MIN(x.dst) FROM "+edges+" x"+
				" WHERE x.src = "+m.table+".id AND x.rel = "+rel+")",
		)
	case "*":
		stmts = append(stmts,
			"UPDATE "+m.table+" SET "+col+" = (SELECT MIN(substr(x.dst, length("+prefix+") + 1)) FROM "+edges+" x"+
				" WHERE x.src = "+m.table+".id AND x.rel = "+rel+
				" AND substr(x.dst, 1, length("+prefix+")) = "+prefix+")",
		)
	}

	stmts = append(stmts, "DELETE FROM "+edges+" WHERE rel = "+rel)
	if !sqlstore.HasEdgesTable(m.def) {
		stmts = append(stmts, "DROP TABLE "+edges)
	}
	return append(stmts, createIndex(m.table, col, false))
}

// retargetMany rewrites the links of a many edge whose target changed:
// typed IDs gain a schema prefix for "*", "*" links to the new target lose
// it, and every other link is dropped.
func (m migration) retargetMany(name, oldTarget, newTarget string) []string {
	if oldTarget == newTarget {
		return nil
	}

	edges := sqlstore.EdgesTable(m.table)
	rel := quoteLiteral(name)

	switch {
	case newTarget == "*":
		prefix := quoteLiteral(oldTarget + "/")
		return []string{
			"UPDATE " + edges + " SET dst = " + prefix + " || dst WHERE rel = " + rel,
		}
	case oldTarget == "*":
		prefix := quoteLiteral(newTarget + "/")
		return []string{
			"DELETE FROM " + edges + " WHERE rel = " + rel +
				" AND substr(dst, 1, length(" + prefix + ")) <> " + prefix,
			"UPDATE " + edges + " SET dst = substr(dst, length(" + prefix + ") + 1) WHERE rel = " + rel,
		}
	default:
		return []string{"DELETE FROM " + edges + " WHERE rel = " + rel}
	}
}

// --- Columns ---

// columnUse selects the constraints that a column definition can carry.
type columnUse int

const (
	// columnCreate is a column of CREATE TABLE: every constraint.
	columnCreate columnUse = iota

	// columnAdd is a new column of ALTER TABLE ADD COLUMN on a table that may
	// have rows. A required column without a default uses CHECK, which SQLite
	// tests against the existing rows, so the change fails when rows exist.
	columnAdd

	// columnRebuild is a column that [migration.rebuildColumn] fills from the
	// old column. A required column without a default gets NOT NULL with the
	// zero value of its kind as the default, so that the copy fails on a row
	// without a value.
	columnRebuild
)

// fieldColumn returns the column definition of field name.
func (m migration) fieldColumn(name string, f xdb.FieldDef, use columnUse) (string, error) {
	col := name + " " + m.d.SQLType(f.Kind())

	def := f.Default()
	hasDefault := !def.IsNull()
	required := f.Required()

	switch {
	case required && hasDefault:
		col += " NOT NULL"
	case required && use == columnCreate:
		col += " NOT NULL"
	case required && use == columnRebuild:
		col += " NOT NULL"
		def = zeroValue(f.Kind())
		hasDefault = true
	}

	if hasDefault {
		lit, err := literal(def)
		if err != nil {
			return "", fmt.Errorf("field %q default: %w", name, err)
		}
		col += " DEFAULT " + lit
	}

	if required && !hasDefault && use == columnAdd {
		col += " CHECK (" + name + " IS NOT NULL)"
	}

	switch f.Kind() {
	case xdb.Bool:
		col += " CHECK (" + name + " IN (0, 1))"
	case xdb.JSON:
		col += " CHECK (json_valid(" + name + "))"
	}
	return col, nil
}

// singleColumn returns the column definition of a single edge. SQLite adds a
// REFERENCES column only with a NULL default, so a new required edge uses
// CHECK (fails when rows exist), and a rebuilt one leaves Required to xdb.
func singleColumn(col string, e xdb.EdgeDef, use columnUse) string {
	def := col + " TEXT"
	if e.Required() && use == columnCreate {
		def += " NOT NULL"
	}
	def += " REFERENCES " + e.Target() + " (id)"
	if e.Required() && use == columnAdd {
		def += " CHECK (" + col + " IS NOT NULL)"
	}
	return def
}

// oldColumn returns the temporary name of a column during a rebuild. Field
// names cannot start with "_", so it cannot clash with a field.
func oldColumn(name string) string {
	return "_xdb_old_" + name
}

// indexName returns the quoted name of the index on table.col. Table names
// have no ".", so the name is unique in the database.
func indexName(table, col string) string {
	return `"` + table + "." + col + `_idx"`
}

func createIndex(table, col string, unique bool) string {
	kind := "INDEX"
	if unique {
		kind = "UNIQUE INDEX"
	}
	return "CREATE " + kind + " IF NOT EXISTS " + indexName(table, col) + " ON " + table + " (" + col + ")"
}

func dropIndex(table, col string) string {
	return "DROP INDEX IF EXISTS " + indexName(table, col)
}

// convertExpr converts col from kind from to kind to. A value that has no
// exact form in the new kind becomes NULL.
func convertExpr(col string, from, to xdb.Kind) string {
	if from == to {
		return col
	}

	isNull := "CASE WHEN " + col + " IS NULL THEN NULL"
	boolText := isNull + " WHEN " + col + " <> 0 THEN 'true' ELSE 'false' END"

	switch to {
	case xdb.String:
		switch from {
		case xdb.Int, xdb.Float:
			return "CAST(" + col + " AS TEXT)"
		case xdb.Bool:
			return boolText
		case xdb.Time, xdb.JSON:
			return col
		}
	case xdb.Int:
		switch from {
		case xdb.Float:
			return "CAST(" + col + " AS INTEGER)"
		case xdb.Bool:
			return col
		case xdb.String:
			return "CASE WHEN CAST(CAST(" + col + " AS INTEGER) AS TEXT) = " + col +
				" THEN CAST(" + col + " AS INTEGER) END"
		}
	case xdb.Float:
		switch from {
		case xdb.Int, xdb.Bool:
			return "CAST(" + col + " AS REAL)"
		}
	case xdb.Bool:
		switch from {
		case xdb.Int, xdb.Float:
			return isNull + " WHEN " + col + " <> 0 THEN 1 ELSE 0 END"
		}
	case xdb.JSON:
		switch from {
		case xdb.String, xdb.Time:
			return isNull + " ELSE json_quote(" + col + ") END"
		case xdb.Int, xdb.Float:
			return "CAST(" + col + " AS TEXT)"
		case xdb.Bool:
			return boolText
		}
	case xdb.Time:
		if from == xdb.String {
			return "CASE WHEN " + col + " GLOB " + quoteLiteral(timeGlob) + " THEN " + col + " END"
		}
	}
	return "NULL"
}

// timeGlob matches a string in [timeLayout].
const timeGlob = "[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T" +
	"[0-9][0-9]:[0-9][0-9]:[0-9][0-9].[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]Z"

// literal returns v as a SQL literal in its stored form.
func literal(v xdb.Value) (string, error) {
	switch v.Kind() {
	case xdb.KindNull:
		return "NULL", nil
	case xdb.String:
		s, _ := v.AsString()
		return quoteLiteral(s), nil
	case xdb.Int:
		n, _ := v.AsInt()
		return strconv.FormatInt(n, 10), nil
	case xdb.Float:
		f, _ := v.AsFloat()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", invalidArgument("sqlite: float %v has no SQL literal", f)
		}
		s := strconv.FormatFloat(f, 'g', -1, 64)
		if !strings.ContainsAny(s, ".e") {
			s += ".0"
		}
		return s, nil
	case xdb.Bool:
		b, _ := v.AsBool()
		if b {
			return "1", nil
		}
		return "0", nil
	case xdb.Bytes:
		b, _ := v.AsBytes()
		return "X'" + hex.EncodeToString(b) + "'", nil
	case xdb.Time:
		t, _ := v.AsTime()
		s, err := encodeTime(t)
		if err != nil {
			return "", err
		}
		return quoteLiteral(s), nil
	case xdb.JSON:
		j, _ := v.AsJSON()
		return quoteLiteral(string(j)), nil
	default:
		return "", invalidArgument("sqlite: no SQL literal for a %s value", v.Kind())
	}
}

// zeroValue returns the zero value of kind k.
func zeroValue(k xdb.Kind) xdb.Value {
	switch k {
	case xdb.Int:
		return xdb.IntVal(0)
	case xdb.Float:
		return xdb.FloatVal(0)
	case xdb.Bool:
		return xdb.BoolVal(false)
	case xdb.Bytes:
		return xdb.BytesVal([]byte{})
	case xdb.Time:
		return xdb.TimeVal(time.Time{})
	case xdb.JSON:
		return xdb.JSONVal([]byte("null"))
	default:
		return xdb.StringVal("")
	}
}

// --- Change details ---

// notes returns the comma-separated notes after ": " in the change detail,
// such as ["kind string -> int", "required"].
func (m migration) notes() []string {
	_, after, ok := strings.Cut(m.change.Detail(), ": ")
	if !ok {
		return nil
	}
	return strings.Split(after, ", ")
}

func (m migration) hasNote(prefix string) bool {
	for _, n := range m.notes() {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return false
}

func (m migration) onlyDescription() bool {
	notes := m.notes()
	for _, n := range notes {
		if n != "description" {
			return false
		}
	}
	return len(notes) > 0
}

var arrowNote = regexp.MustCompile(`^(\w+) (\S+) -> (\S+)$`)

// noteArrow returns the two sides of the note "<name> <from> -> <to>".
func (m migration) noteArrow(name string) (string, string, bool) {
	for _, n := range m.notes() {
		match := arrowNote.FindStringSubmatch(n)
		if match != nil && match[1] == name {
			return match[2], match[3], true
		}
	}
	return "", "", false
}

// previousKind returns the kind before an alter_field change.
func (m migration) previousKind() (xdb.Kind, bool) {
	from, _, ok := m.noteArrow("kind")
	if !ok {
		return xdb.KindNull, false
	}
	for _, k := range fieldKinds {
		if k.String() == from {
			return k, true
		}
	}
	return xdb.KindNull, false
}

var fieldKinds = []xdb.Kind{
	xdb.String,
	xdb.Int,
	xdb.Float,
	xdb.Bool,
	xdb.Bytes,
	xdb.Time,
	xdb.JSON,
}

func (m migration) missing(what string) error {
	return invalidArgument("sqlite: schema %q has no %s %q for %s", m.table, what, m.change.Target(), m.change.Kind())
}

func unsupported(format string, args ...any) error {
	return &xdb.Error{
		Code:    xdb.CodeUnsupported,
		Message: fmt.Sprintf(format, args...),
		Err:     xdb.ErrUnsupported,
	}
}
