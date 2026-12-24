package postgres

import (
	"time"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// column is one typed column of a column table.
type column struct {
	name string   // quoted SQL column name
	attr string   // record attribute name
	kind xdb.Kind // value kind
	null bool     // whether the column can hold NULL
}

// layout maps the attributes of one schema to its physical table, with the
// names of [sqlstore]: [sqlstore.UsesKV] picks a KV table, and
// [sqlstore.SingleEdgeColumn] names the column of a single edge.
type layout struct {
	def     xdb.SchemaDef
	schema  string // bare schema name
	table   string // quoted table name
	kv      bool
	log     bool
	columns []column // declared fields in name order, then single edges
	byAttr  map[string]column
}

func newLayout(def xdb.SchemaDef) *layout {
	schema := def.URI().Schema()
	l := &layout{
		def:    def,
		schema: schema,
		table:  quoteIdent(schema),
		kv:     sqlstore.UsesKV(def),
		log:    def.Mode() == xdb.ModeLog,
		byAttr: map[string]column{},
	}
	if l.kv {
		return l
	}

	for name, f := range def.Fields() {
		l.addColumn(column{
			name: quoteIdent(name),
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
			name: quoteIdent(sqlstore.SingleEdgeColumn(name)),
			attr: name,
			kind: xdb.String,
			null: !e.Required(),
		})
	}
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
	p := prefix(alias)

	key := "id"
	if l.log {
		key = "seq"
	}

	cols := []string{p + key}
	for _, c := range l.columns {
		cols = append(cols, p+c.name)
	}
	if l.log {
		return append(cols, p+"_ts")
	}
	return append(cols, p+"_version", p+"_updated")
}

// rowDest returns the scan destinations of [layout.selectList]. A JSON
// column scans as its raw text, any other column as the Go value of pgx.
func (l *layout) rowDest() []any {
	var key any = new(string)
	if l.log {
		key = new(int64)
	}

	dest := []any{key}
	for _, c := range l.columns {
		dest = append(dest, columnDest(c.kind))
	}
	if l.log {
		return append(dest, new(time.Time))
	}
	return append(dest, new(int64), new(time.Time))
}

// columnDest returns the scan destination of a column of kind k. Read it with
// [scanned].
func columnDest(k xdb.Kind) any {
	if k == xdb.JSON {
		return new([]byte)
	}
	return new(any)
}

// fieldResolver maps a filter or order field to a SQL column expression and
// the kind of its values.
type fieldResolver func(field string) (expr string, kind xdb.Kind, ok bool)

// resolver returns the [fieldResolver] of l for columns prefixed with alias.
func (l *layout) resolver(alias string) fieldResolver {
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
		return "(" + p + "seq::text COLLATE \"C\")", xdb.String, true
	case "seq":
		return p + "seq", xdb.Int, true
	case "_ts":
		return p + "_ts", xdb.Time, true
	}

	c, ok := l.byAttr[field]
	return p + c.name, c.kind, ok
}

// edgesTable returns the quoted name of the many edges table of schema.
func edgesTable(schema string) string {
	return quoteIdent(sqlstore.EdgesTable(schema))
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
