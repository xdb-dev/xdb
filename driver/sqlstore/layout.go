package sqlstore

import (
	"strings"

	"github.com/xdb-dev/xdb"
)

// Physical names shared by [Store] and every [Dialect]. A dialect's DDL must
// produce tables with these names and columns.
const (
	// SchemasTable is the per-namespace schema catalog (name, revision, def).
	SchemasTable = "_xdb_schemas"

	// EventsTable is the per-namespace append-only event log
	// (seq, op, uri, version, data, ts).
	EventsTable = "_xdb_events"
)

// EdgesTable returns the name of the table that holds every [xdb.Many] edge
// of schema: "<schema>_edges" with columns (src, rel, dst, props, _updated).
func EdgesTable(schema string) string {
	return schema + "_edges"
}

// SingleEdgeColumn returns the name of the column that stores the target ID
// of a [xdb.Single] edge: "<edge>_id".
func SingleEdgeColumn(edge string) string {
	return edge + "_id"
}

// UsesKV reports whether def is stored in a per-schema KV table
// (id, attr, value, _version, _updated) instead of a column table.
func UsesKV(def xdb.SchemaDef) bool {
	return def.Mode() == xdb.ModeKV
}

// HasEdgesTable reports whether def declares any [xdb.Many] edge, so that its
// "<schema>_edges" table exists.
func HasEdgesTable(def xdb.SchemaDef) bool {
	for _, e := range def.Edges() {
		if e.Cardinality() != xdb.Single {
			return true
		}
	}
	return false
}

// column is one typed column of a column table.
type column struct {
	name string   // SQL column name
	attr string   // record attribute name
	kind xdb.Kind // value kind
	null bool     // whether the column can hold NULL
}

// layout maps the attributes of one schema to its physical table.
type layout struct {
	def        xdb.SchemaDef
	name       string // schema name
	table      string // table name, or a subquery over the partitions of a log
	kv         bool
	log        bool
	columns    []column // declared fields in name order, then single edges
	byAttr     map[string]column
	selectCols []string // cached selectList("")
	selectCSV  string   // cached strings.Join(selectCols, ", ")
}

func newLayout(def xdb.SchemaDef) *layout {
	l := &layout{
		def:    def,
		name:   def.URI().Schema(),
		table:  def.URI().Schema(),
		kv:     UsesKV(def),
		log:    def.Mode() == xdb.ModeLog,
		byAttr: map[string]column{},
	}
	if l.kv {
		return l
	}

	for name, f := range def.Fields() {
		l.addColumn(column{
			name: name,
			attr: name,
			kind: f.Kind(),
			null: !f.Required(),
		})
	}
	for name, e := range def.Edges() {
		if e.Cardinality() != xdb.Single {
			continue
		}
		l.addColumn(column{
			name: SingleEdgeColumn(name),
			attr: name,
			kind: xdb.String,
			null: !e.Required(),
		})
	}
	l.selectCols = l.buildSelectList("")
	l.selectCSV = strings.Join(l.selectCols, ", ")
	return l
}

func (l *layout) addColumn(c column) {
	l.columns = append(l.columns, c)
	l.byAttr[c.attr] = c
}

// selectList returns the column list of a full row read:
// id, columns..., _version, _updated, each prefixed with alias. The list of a
// log is seq, columns..., _ts.
func (l *layout) selectList(alias string) []string {
	if alias == "" && len(l.selectCols) > 0 {
		return l.selectCols
	}
	return l.buildSelectList(alias)
}

func (l *layout) buildSelectList(alias string) []string {
	p := prefix(alias)

	cols := make([]string, 0, len(l.columns)+3)
	if l.log {
		cols = append(cols, p+"seq")
	} else {
		cols = append(cols, p+"id")
	}
	for _, c := range l.columns {
		cols = append(cols, p+c.name)
	}
	if l.log {
		return append(cols, p+"_ts")
	}
	return append(cols, p+"_version", p+"_updated")
}

// FieldResolver maps a filter or order field to a SQL column expression and
// the kind of its values.
type FieldResolver func(field string) (expr string, kind xdb.Kind, ok bool)

// partitioned reports whether l is a log with time partitions.
func (l *layout) partitioned() bool {
	_, ok := l.def.Partition()
	return ok
}

// resolver returns the [FieldResolver] of l for columns prefixed with alias.
func (l *layout) resolver(alias string) FieldResolver {
	p := prefix(alias)

	return func(field string) (string, xdb.Kind, bool) {
		if l.log {
			return l.resolveLog(p, field)
		}

		switch field {
		case "id":
			return p + "id", xdb.String, true
		case "_version":
			return p + "_version", xdb.Int, true
		case "_updated":
			return p + "_updated", xdb.Time, true
		}

		if c, ok := l.byAttr[field]; ok {
			return p + c.name, c.kind, true
		}
		return "", xdb.KindNull, false
	}
}

// nullable reports whether the column of an order field can hold NULL.
func (l *layout) nullable(field string) bool {
	return l.byAttr[field].null
}

// resolveLog resolves a field of a log. The record ID is the text of seq.
func (l *layout) resolveLog(p, field string) (string, xdb.Kind, bool) {
	switch field {
	case "id":
		return "CAST(" + p + "seq AS TEXT)", xdb.String, true
	case "seq":
		return p + "seq", xdb.Int, true
	case "_ts":
		return p + "_ts", xdb.Time, true
	}

	c, ok := l.byAttr[field]
	return p + c.name, c.kind, ok
}

func prefix(alias string) string {
	if alias == "" {
		return ""
	}
	return alias + "."
}

// safeKey reports whether s is a non-empty attribute name of [a-zA-Z0-9._-].
func safeKey(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		isPunct := c == '.' || c == '_' || c == '-'
		if !isLower && !isUpper && !isDigit && !isPunct {
			return false
		}
	}
	return true
}
