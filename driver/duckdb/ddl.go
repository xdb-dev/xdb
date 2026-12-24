package duckdb

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// DDL returns the DuckDB statements that create or drop a schema. A change
// to an existing schema returns none: [planSchemas], or [sqlstore.Store] for a
// log, adds the statements of [dialect.AlterTable], which needs both the
// current and the desired schema.
func (d *dialect) DDL(change xdb.Change, def *xdb.SchemaDef) ([]string, error) {
	if def == nil {
		return nil, invalidArgument("duckdb: DDL needs a schema")
	}

	switch change.Kind() {
	case xdb.ChangeCreateSchema:
		return d.createSchema(*def)
	case xdb.ChangeDropSchema:
		return dropSchema(def.URI().Schema()), nil
	default:
		return nil, nil
	}
}

// --- Schemas ---

func (d *dialect) createSchema(def xdb.SchemaDef) ([]string, error) {
	name := def.URI().Schema()
	if sqlstore.UsesKV(def) {
		return append([]string{kvTable(name)}, edgesTable(def)...), nil
	}

	table, err := d.columnTable(name, def)
	if err != nil {
		return nil, err
	}
	stmts := []string{table}
	for _, ix := range indexesOf(def) {
		stmts = append(stmts, ix.create())
	}
	return append(stmts, edgesTable(def)...), nil
}

func dropSchema(name string) []string {
	return []string{
		"DROP TABLE IF EXISTS " + sqlstore.EdgesTable(name),
		"DROP TABLE IF EXISTS " + name,
	}
}

// columnTable returns the statement that creates table name for the strict or
// log schema def.
func (d *dialect) columnTable(name string, def xdb.SchemaDef) (string, error) {
	isLog := def.Mode() == xdb.ModeLog
	cols := []string{"id TEXT NOT NULL PRIMARY KEY"}
	if isLog {
		cols[0] = "seq BIGINT NOT NULL PRIMARY KEY"
	}
	for field, f := range def.Fields() {
		col, err := d.fieldColumn(field, f)
		if err != nil {
			return "", err
		}
		if f.Required() {
			col += " NOT NULL"
		}
		cols = append(cols, col)
	}
	for edge, e := range def.Edges() {
		if e.Cardinality() != xdb.Single {
			continue
		}
		col := sqlstore.SingleEdgeColumn(edge) + " TEXT"
		if e.Required() {
			col += " NOT NULL"
		}
		cols = append(cols, col)
	}
	if isLog {
		cols = append(cols, "_ts TIMESTAMPTZ NOT NULL")
	} else {
		cols = append(cols,
			"_version BIGINT NOT NULL DEFAULT 1",
			"_updated TIMESTAMPTZ NOT NULL",
		)
	}
	return "CREATE TABLE " + name + " (\n  " + strings.Join(cols, ",\n  ") + "\n)", nil
}

// fieldColumn returns the name, type, and default of the column of a field.
func (d *dialect) fieldColumn(name string, f xdb.FieldDef) (string, error) {
	col := name + " " + d.SQLType(f.Kind())
	if f.Default().IsNull() {
		return col, nil
	}
	lit, err := literal(f.Default())
	if err != nil {
		return "", fmt.Errorf("field %q default: %w", name, err)
	}
	return col + " DEFAULT " + lit, nil
}

// kvTable returns the table of a KV schema: one row per attribute.
func kvTable(name string) string {
	return "CREATE TABLE " + name + " (\n" +
		"  id TEXT NOT NULL,\n" +
		"  attr TEXT NOT NULL,\n" +
		"  value JSON NOT NULL,\n" +
		"  _version BIGINT NOT NULL DEFAULT 1,\n" +
		"  _updated TIMESTAMPTZ NOT NULL,\n" +
		"  PRIMARY KEY (id, attr)\n" +
		")"
}

// edgesTable returns the statements that create the edges table of the many
// edges of def, or nothing when def has none.
func edgesTable(def xdb.SchemaDef) []string {
	if !sqlstore.HasEdgesTable(def) {
		return nil
	}

	edges := sqlstore.EdgesTable(def.URI().Schema())
	return []string{
		"CREATE TABLE IF NOT EXISTS " + edges + " (\n" +
			"  src TEXT NOT NULL,\n" +
			"  rel TEXT NOT NULL,\n" +
			"  dst TEXT NOT NULL,\n" +
			"  props JSON,\n" +
			"  _updated TIMESTAMPTZ NOT NULL,\n" +
			"  PRIMARY KEY (src, rel, dst)\n" +
			")",
		`CREATE INDEX IF NOT EXISTS "` + edges + `.rel_dst_idx" ON ` + edges + " (rel, dst)",
	}
}

// --- Values ---

// timeFormat is the strftime form of RFC 3339 in UTC with microseconds.
const timeFormat = "%Y-%m-%dT%H:%M:%S.%fZ"

// timePattern matches an RFC 3339 time.
const timePattern = `\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`

// convertExpr converts col from kind from to kind to. A value that has no
// exact form in the new kind becomes NULL. A float becomes the integer
// toward zero.
func convertExpr(col string, from, to xdb.Kind) string {
	if from == to {
		return col
	}

	isNumber := from == xdb.Int || from == xdb.Float
	timeText := "strftime(" + col + " AT TIME ZONE 'UTC', " + quoteLiteral(timeFormat) + ")"

	switch to {
	case xdb.String:
		switch {
		case isNumber, from == xdb.Bool, from == xdb.JSON:
			return "CAST(" + col + " AS TEXT)"
		case from == xdb.Time:
			return timeText
		}
	case xdb.Int:
		switch from {
		case xdb.Float:
			return "TRY_CAST(trunc(" + col + ") AS BIGINT)"
		case xdb.Bool:
			return "CAST(" + col + " AS BIGINT)"
		case xdb.String:
			n := "TRY_CAST(" + col + " AS BIGINT)"
			return "CASE WHEN CAST(" + n + " AS TEXT) = " + col + " THEN " + n + " END"
		}
	case xdb.Float:
		switch from {
		case xdb.Int:
			return "CAST(" + col + " AS DOUBLE)"
		case xdb.Bool:
			return "CAST(CAST(" + col + " AS BIGINT) AS DOUBLE)"
		}
	case xdb.Bool:
		if isNumber {
			return col + " <> 0"
		}
	case xdb.JSON:
		switch {
		case isNumber, from == xdb.Bool, from == xdb.String:
			return "to_json(" + col + ")"
		case from == xdb.Time:
			return "to_json(" + timeText + ")"
		}
	case xdb.Time:
		if from == xdb.String {
			return "CASE WHEN regexp_full_match(" + col + ", " + quoteLiteral(timePattern) + ")" +
				" THEN TRY_CAST(" + col + " AS TIMESTAMPTZ) END"
		}
	}
	return "NULL"
}

// literal returns v as a SQL literal for a column of its kind.
func literal(v xdb.Value) (string, error) {
	switch v.Kind() {
	case xdb.String:
		s, _ := v.AsString()
		return quoteLiteral(s), nil
	case xdb.Int:
		n, _ := v.AsInt()
		return strconv.FormatInt(n, 10), nil
	case xdb.Float:
		f, _ := v.AsFloat()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", invalidArgument("duckdb: float %v has no SQL literal", f)
		}
		// The exponent makes it a DOUBLE and not a DECIMAL.
		return strconv.FormatFloat(f, 'e', -1, 64), nil
	case xdb.Bool:
		b, _ := v.AsBool()
		return strings.ToUpper(strconv.FormatBool(b)), nil
	case xdb.Bytes:
		b, _ := v.AsBytes()
		var s strings.Builder
		for _, c := range b {
			fmt.Fprintf(&s, `\x%02X`, c)
		}
		return "'" + s.String() + "'::BLOB", nil
	case xdb.Time:
		t, _ := v.AsTime()
		return "TIMESTAMPTZ " + quoteLiteral(t.UTC().Truncate(timePrecision).Format(time.RFC3339Nano)), nil
	case xdb.JSON:
		j, _ := v.AsJSON()
		return quoteLiteral(string(j)), nil
	default:
		return "", invalidArgument("duckdb: no SQL literal for a %s value", v.Kind())
	}
}
