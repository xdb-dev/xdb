package duckdb

import (
	"context"
	"slices"
	"strings"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// index is one index of a column table.
type index struct {
	table  string
	col    string // names the index
	exprs  string // the indexed columns
	unique bool
}

// indexesOf returns the indexes of the indexed fields and the single edges
// of def, and those of [xdb.Index] and [xdb.IdempotencyKey]. A KV table has
// none, and neither has an [xdb.Index] with a JSON path.
func indexesOf(def xdb.SchemaDef) []index {
	if sqlstore.UsesKV(def) {
		return nil
	}

	table := def.URI().Schema()
	var out []index
	for name, f := range def.Fields() {
		if f.Indexed() {
			out = append(out, index{table: table, col: name, exprs: name, unique: f.Unique()})
		}
	}
	for name, e := range def.Edges() {
		if e.Cardinality() == xdb.Single {
			col := sqlstore.SingleEdgeColumn(name)
			out = append(out, index{table: table, col: col, exprs: col})
		}
	}
	for cols := range def.Indexes() {
		// DuckDB rejects a JSON function in an index. A filter on the path scans
		// the column instead.
		hasPath := slices.ContainsFunc(cols, func(col string) bool { return strings.Contains(col, ".") })
		if hasPath {
			continue
		}
		out = append(out, index{table: table, col: strings.Join(cols, ","), exprs: strings.Join(cols, ", ")})
	}
	if key := def.IdempotencyKey(); key != "" {
		out = append(out, index{table: table, col: xdb.IdempotencyIndex, exprs: key, unique: true})
	}
	return out
}

// name returns the quoted index name. Table names have no ".", so the name
// is unique in the database.
func (ix index) name() string {
	return `"` + ix.table + "." + ix.col + `_idx"`
}

func (ix index) create() string {
	kind := "INDEX"
	if ix.unique {
		kind = "UNIQUE INDEX"
	}
	return "CREATE " + kind + " IF NOT EXISTS " + ix.name() + " ON " + ix.table + " (" + ix.exprs + ")"
}

func (ix index) drop() string {
	return "DROP INDEX IF EXISTS " + ix.name()
}

// planSchemas returns the plan of s, adds the statements of
// [dialect.AlterTable] for each changed schema that is not a log, and quotes the names that need it. The changes run
// first, because a new rollup reads the new columns.
func planSchemas(ctx context.Context, s *sqlstore.Store, ns string, desired []xdb.SchemaDef) (xdb.Plan, error) {
	plan, err := s.PlanSchemas(ctx, ns, desired)
	if err != nil || plan.IsEmpty() {
		return plan, err
	}

	current, err := s.ListSchemas(ctx, ns)
	if err != nil {
		return xdb.Plan{}, err
	}

	d := &dialect{}
	var stmts []string
	for _, cur := range current {
		name := cur.URI().Schema()
		i := slices.IndexFunc(desired, func(def xdb.SchemaDef) bool {
			return def.URI().Schema() == name
		})
		if i < 0 {
			continue
		}

		// The plan of s has the statements of a log, which can have partitions.
		isLog := cur.Mode() == xdb.ModeLog || desired[i].Mode() == xdb.ModeLog
		if isLog {
			continue
		}

		alter, err := d.AlterTable(cur, desired[i], renames(plan, desired[i]))
		if err != nil {
			return xdb.Plan{}, err
		}
		stmts = append(stmts, alter...)
	}

	stmts = append(stmts, plan.SQL()...)
	for i, stmt := range stmts {
		stmts[i] = quoteNames(stmt)
	}
	return xdb.NewPlan(ns, slices.Collect(plan.Changes()), stmts), nil
}

// renames maps the renamed fields of def to their old names.
func renames(plan xdb.Plan, def xdb.SchemaDef) map[string]string {
	out := map[string]string{}
	for c := range plan.Changes() {
		isRename := c.Kind() == xdb.ChangeRenameField && c.Schema().Schema() == def.URI().Schema()
		if !isRename {
			continue
		}
		f, _ := def.Field(c.Target())
		out[c.Target()] = f.RenamedFrom()
	}
	return out
}

// AlterTable returns the statements that change the tables of cur to those
// of want and keep the data. renamed maps new field names to old ones. A
// mode change drops the data.
func (d *dialect) AlterTable(cur, want xdb.SchemaDef, renamed map[string]string) ([]string, error) {
	if cur.Mode() != want.Mode() {
		create, err := d.createSchema(want)
		return append(dropSchema(want.URI().Schema()), create...), err
	}

	// The order matters: links move into the edges table before the rebuild
	// drops their column, and links that move out go after it reads them.
	stmts := edgesTable(want)
	stmts = append(stmts, linksFromColumns(cur, want)...)

	if !sqlstore.UsesKV(want) {
		cols, err := d.alterColumns(cur, want, renamed)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, cols...)
	}
	return append(stmts, alterLinks(cur, want)...), nil
}

// --- Columns ---

// alterColumns adds columns and indexes in place when that is enough, and
// otherwise rebuilds the table.
func (d *dialect) alterColumns(cur, want xdb.SchemaDef, renamed map[string]string) ([]string, error) {
	if needsRebuild(cur, want) {
		return d.rebuildTable(cur, want, renamed)
	}

	table := want.URI().Schema()
	had := indexesOf(cur)
	indexes := indexesOf(want)

	stmts := make([]string, 0, len(had)+len(indexes))
	for _, ix := range had {
		if !slices.Contains(indexes, ix) {
			stmts = append(stmts, ix.drop())
		}
	}
	for name, f := range want.Fields() {
		if _, ok := cur.Field(name); ok {
			continue
		}
		col, err := d.fieldColumn(name, f)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, "ALTER TABLE "+table+" ADD COLUMN "+col)
	}
	for name, e := range want.Edges() {
		_, ok := singleEdge(cur, name)
		if e.Cardinality() == xdb.Single && !ok {
			stmts = append(stmts, "ALTER TABLE "+table+" ADD COLUMN "+sqlstore.SingleEdgeColumn(name)+" TEXT")
		}
	}
	for _, ix := range indexes {
		if !slices.Contains(had, ix) {
			stmts = append(stmts, ix.create())
		}
	}
	return stmts, nil
}

// needsRebuild reports whether the change from cur to want does more than
// add optional columns. DuckDB refuses to change or drop a column next to an
// index, even when the same transaction dropped the index, and it cannot add
// a NOT NULL column.
func needsRebuild(cur, want xdb.SchemaDef) bool {
	for name, f := range cur.Fields() {
		w, ok := want.Field(name)
		isSame := ok &&
			w.Kind() == f.Kind() &&
			w.Required() == f.Required() &&
			w.Default() == f.Default()
		if !isSame {
			return true
		}
	}
	for name, f := range want.Fields() {
		if _, ok := cur.Field(name); !ok && f.Required() {
			return true
		}
	}

	for name := range cur.Edges() {
		was, ok := singleEdge(cur, name)
		if !ok {
			continue
		}
		is, ok := singleEdge(want, name)
		isSame := ok && is.Target() == was.Target() && is.Required() == was.Required()
		if !isSame {
			return true
		}
	}
	for name := range want.Edges() {
		is, ok := singleEdge(want, name)
		if !ok {
			continue
		}
		_, wasEdge := cur.Edge(name)
		_, wasSingle := singleEdge(cur, name)
		if !wasSingle && (wasEdge || is.Required()) {
			return true
		}
	}
	return false
}

// rebuildTable copies the table of cur into a new table for want and
// replaces it. A value converts to a new kind where DuckDB can do it without
// guessing, and becomes NULL otherwise. The copy fails when a required
// column has no value and no default.
func (d *dialect) rebuildTable(cur, want xdb.SchemaDef, renamed map[string]string) ([]string, error) {
	table := want.URI().Schema()
	fresh := "_xdb_new_" + table // schema names cannot start with "_"

	create, err := d.columnTable(fresh, want)
	if err != nil {
		return nil, err
	}

	key := "id"
	stamps := []string{"_version", "_updated"}
	if want.Mode() == xdb.ModeLog {
		key = "seq"
		stamps = []string{"_ts"}
	}

	cols := []string{key}
	vals := []string{"o." + key}
	for name, f := range want.Fields() {
		val, err := fieldValue(cur, name, f, renamed)
		if err != nil {
			return nil, err
		}
		cols = append(cols, name)
		vals = append(vals, val)
	}
	for name := range want.Edges() {
		if e, ok := singleEdge(want, name); ok {
			cols = append(cols, sqlstore.SingleEdgeColumn(name))
			vals = append(vals, singleValue(cur, name, e.Target()))
		}
	}
	for _, col := range stamps {
		cols = append(cols, col)
		vals = append(vals, "o."+col)
	}

	stmts := []string{
		create,
		"INSERT INTO " + fresh + " (" + strings.Join(cols, ", ") + ")" +
			" SELECT " + strings.Join(vals, ", ") + " FROM " + table + " o",
		"DROP TABLE " + table,
		"ALTER TABLE " + fresh + " RENAME TO " + table,
	}
	for _, ix := range indexesOf(want) {
		stmts = append(stmts, ix.create())
	}
	return stmts, nil
}

// fieldValue returns the value of field name over the row o of cur.
func fieldValue(cur xdb.SchemaDef, name string, f xdb.FieldDef, renamed map[string]string) (string, error) {
	def := "NULL"
	if !f.Default().IsNull() {
		lit, err := literal(f.Default())
		if err != nil {
			return "", err
		}
		def = lit
	}

	old := name
	if from, ok := renamed[name]; ok {
		old = from
	}
	was, ok := cur.Field(old)
	if !ok {
		return def, nil
	}

	val := convertExpr("o."+old, was.Kind(), f.Kind())
	fillsMissing := f.Required() && def != "NULL"
	if fillsMissing {
		val = "COALESCE(" + val + ", " + def + ")"
	}
	return val, nil
}

// singleValue returns the target ID of the single edge name over the row o
// of cur. A many edge gives the smallest ID of its links. An edge with
// another target gives NULL.
func singleValue(cur xdb.SchemaDef, name, target string) string {
	was, ok := cur.Edge(name)
	if !ok {
		return "NULL"
	}
	if was.Cardinality() == xdb.Single {
		if was.Target() == target {
			return "o." + sqlstore.SingleEdgeColumn(name)
		}
		return "NULL"
	}

	links := " FROM " + sqlstore.EdgesTable(cur.URI().Schema()) + " x" +
		" WHERE x.src = o.id AND x.rel = " + quoteLiteral(name)
	prefix := quoteLiteral(target + "/")
	switch was.Target() {
	case target:
		return "(SELECT MIN(x.dst)" + links + ")"
	case "*":
		return "(SELECT MIN(substr(x.dst, length(" + prefix + ") + 1))" + links +
			" AND starts_with(x.dst, " + prefix + "))"
	default:
		return "NULL"
	}
}

func singleEdge(def xdb.SchemaDef, name string) (xdb.EdgeDef, bool) {
	e, ok := def.Edge(name)
	return e, ok && e.Cardinality() == xdb.Single
}

// --- Links ---

// linksFromColumns moves the IDs of each single edge of cur that is a many
// edge of want into the edges table.
func linksFromColumns(cur, want xdb.SchemaDef) []string {
	table := want.URI().Schema()

	stmts := []string{}
	for name, e := range want.Edges() {
		was, ok := singleEdge(cur, name)
		if !ok || e.Cardinality() == xdb.Single {
			continue
		}

		col := sqlstore.SingleEdgeColumn(name)
		dst := col
		switch e.Target() {
		case was.Target():
		case "*":
			dst = quoteLiteral(was.Target()+"/") + " || " + col
		default:
			continue
		}
		stmts = append(stmts,
			"INSERT INTO "+sqlstore.EdgesTable(table)+" (src, rel, dst, props, _updated)"+
				" SELECT id, "+quoteLiteral(name)+", "+dst+", NULL, _updated FROM "+table+
				" WHERE "+col+" IS NOT NULL",
		)
	}
	return stmts
}

// alterLinks deletes the links of each many edge of cur that is not a many
// edge of want, and rewrites the links of an edge with a new target: IDs
// gain a schema prefix for "*", "*" links to the new target lose it, and
// every other link is deleted.
func alterLinks(cur, want xdb.SchemaDef) []string {
	if !sqlstore.HasEdgesTable(cur) {
		return nil
	}
	table := sqlstore.EdgesTable(want.URI().Schema())
	if !sqlstore.HasEdgesTable(want) {
		return []string{"DROP TABLE " + table}
	}

	var stmts []string
	for name, was := range cur.Edges() {
		if was.Cardinality() == xdb.Single {
			continue
		}

		where := " WHERE rel = " + quoteLiteral(name)
		is, ok := want.Edge(name)
		stays := ok && is.Cardinality() != xdb.Single
		switch {
		case stays && is.Target() == was.Target():
		case stays && is.Target() == "*":
			prefix := quoteLiteral(was.Target() + "/")
			stmts = append(stmts, "UPDATE "+table+" SET dst = "+prefix+" || dst"+where)
		case stays && was.Target() == "*":
			prefix := quoteLiteral(is.Target() + "/")
			stmts = append(stmts,
				"DELETE FROM "+table+where+" AND NOT starts_with(dst, "+prefix+")",
				"UPDATE "+table+" SET dst = substr(dst, length("+prefix+") + 1)"+where,
			)
		default:
			stmts = append(stmts, "DELETE FROM "+table+where)
		}
	}
	return stmts
}
