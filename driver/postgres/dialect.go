package postgres

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/xdb-dev/xdb"
)

// notifyChannel is the LISTEN/NOTIFY channel of every namespace database.
// Postgres scopes channels to a database, so one name serves them all.
const notifyChannel = "xdb_changes"

// ClassifyError maps the integrity SQLSTATE codes to the xdb sentinels:
// 23505 to [xdb.ErrUniqueViolation], and 23503, 23502, 23514 to
// [xdb.ErrSchemaViolation]. The Postgres error stays reachable with
// [errors.As]. Other errors pass through.
func (d *dialect) ClassifyError(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}

	var (
		code     xdb.ErrorCode
		sentinel error
	)
	switch pgErr.Code {
	case "23505":
		code, sentinel = xdb.CodeUniqueViolation, xdb.ErrUniqueViolation
	case "23503", "23502", "23514":
		code, sentinel = xdb.CodeSchemaViolation, xdb.ErrSchemaViolation
	default:
		return err
	}

	msg := pgErr.Message
	if pgErr.Detail != "" {
		msg += ": " + pgErr.Detail
	}
	return &xdb.Error{
		Code:    code,
		Message: msg,
		Err:     errors.Join(sentinel, err),
	}
}

// Placeholder returns the numbered parameter $n.
func (d *dialect) Placeholder(n int) string {
	return "$" + strconv.Itoa(n)
}

// SQLType returns the Postgres column type of kind k.
func (d *dialect) SQLType(k xdb.Kind) string {
	switch k {
	case xdb.Int:
		return "BIGINT"
	case xdb.Float:
		return "DOUBLE PRECISION"
	case xdb.Bool:
		return "BOOLEAN"
	case xdb.Bytes:
		return "BYTEA"
	case xdb.Time:
		return "TIMESTAMPTZ"
	case xdb.JSON:
		return "JSONB"
	default:
		return "TEXT"
	}
}

// EncodeValue returns v as a native Go value for pgx: string, int64,
// float64, bool, []byte, time.Time (UTC), or the JSON text as a string. The
// null value encodes as nil.
func (d *dialect) EncodeValue(v xdb.Value) (any, error) {
	switch v.Kind() {
	case xdb.KindNull:
		return nil, nil
	case xdb.String:
		return v.AsString()
	case xdb.Int:
		return v.AsInt()
	case xdb.Float:
		return v.AsFloat()
	case xdb.Bool:
		return v.AsBool()
	case xdb.Bytes:
		return v.AsBytes()
	case xdb.Time:
		t, err := v.AsTime()
		if err != nil {
			return nil, err
		}
		return t.UTC(), nil
	case xdb.JSON:
		j, err := v.AsJSON()
		if err != nil {
			return nil, err
		}
		if !json.Valid(j) {
			return nil, fmt.Errorf("%w: invalid JSON value", xdb.ErrInvalidArgument)
		}
		return string(j), nil
	default:
		return nil, fmt.Errorf("%w: unknown kind %s", xdb.ErrInvalidArgument, v.Kind())
	}
}

// DecodeValue converts a value that pgx scanned into an any (or a []byte
// for JSON) into a value of kind k. NULL decodes as the null value.
func (d *dialect) DecodeValue(k xdb.Kind, raw any) (xdb.Value, error) {
	if raw == nil {
		return xdb.Value{}, nil
	}

	switch k {
	case xdb.String:
		s, ok := text(raw)
		if !ok {
			return xdb.Value{}, decodeErr(k, raw)
		}
		return xdb.StringVal(s), nil
	case xdb.Int:
		return decodeInt(raw)
	case xdb.Float:
		return decodeFloat(raw)
	case xdb.Bool:
		b, ok := raw.(bool)
		if !ok {
			return xdb.Value{}, decodeErr(k, raw)
		}
		return xdb.BoolVal(b), nil
	case xdb.Bytes:
		b, ok := raw.([]byte)
		if !ok {
			return xdb.Value{}, decodeErr(k, raw)
		}
		return xdb.BytesVal(b), nil
	case xdb.Time:
		t, ok := raw.(time.Time)
		if !ok {
			return xdb.Value{}, decodeErr(k, raw)
		}
		return xdb.TimeVal(t.UTC()), nil
	case xdb.JSON:
		s, ok := text(raw)
		if !ok {
			return xdb.Value{}, decodeErr(k, raw)
		}
		return xdb.JSONVal(json.RawMessage(s)), nil
	default:
		return xdb.Value{}, fmt.Errorf("postgres: cannot decode kind %s", k)
	}
}

func decodeInt(raw any) (xdb.Value, error) {
	switch x := raw.(type) {
	case int64:
		return xdb.IntVal(x), nil
	case int32:
		return xdb.IntVal(int64(x)), nil
	case int16:
		return xdb.IntVal(int64(x)), nil
	case int:
		return xdb.IntVal(int64(x)), nil
	default:
		return xdb.Value{}, decodeErr(xdb.Int, raw)
	}
}

func decodeFloat(raw any) (xdb.Value, error) {
	switch x := raw.(type) {
	case float64:
		return xdb.FloatVal(x), nil
	case float32:
		return xdb.FloatVal(float64(x)), nil
	case int64:
		return xdb.FloatVal(float64(x)), nil
	default:
		return xdb.Value{}, decodeErr(xdb.Float, raw)
	}
}

func text(raw any) (string, bool) {
	switch x := raw.(type) {
	case string:
		return x, true
	case []byte:
		return string(x), true
	default:
		return "", false
	}
}

func decodeErr(k xdb.Kind, raw any) error {
	return fmt.Errorf("postgres: cannot decode %T as %s", raw, k)
}

// ContainsExpr matches col that holds param, case-sensitively and with % and
// _ as plain characters.
func (d *dialect) ContainsExpr(col, param string) string {
	return "strpos(" + col + ", " + param + "::text) > 0"
}

// IContainsExpr matches col that holds param, case-insensitively and with %
// and _ as plain characters.
func (d *dialect) IContainsExpr(col, param string) string {
	return "strpos(lower(" + col + "), lower(" + param + "::text)) > 0"
}

// StartsWithExpr matches col that starts with param, case-sensitively and
// with % and _ as plain characters.
func (d *dialect) StartsWithExpr(col, param string) string {
	return "left(" + col + ", length(" + param + "::text)) = " + param + "::text"
}

// EndsWithExpr matches col that ends with param, case-sensitively and with %
// and _ as plain characters.
func (d *dialect) EndsWithExpr(col, param string) string {
	return "right(" + col + ", length(" + param + "::text)) = " + param + "::text"
}

// InExpr binds vals as one typed array when they share a Go type
// (col = ANY($n)), and one by one otherwise (col IN ($n, $n+1, ...)). No
// values match nothing.
func (d *dialect) InExpr(col string, startParam int, vals []any) (string, []any) {
	if len(vals) == 0 {
		return "FALSE", nil
	}

	if arr, ok := typedSlice(vals); ok {
		return col + " = ANY(" + d.Placeholder(startParam) + ")", []any{arr}
	}

	marks := make([]string, len(vals))
	for i := range vals {
		marks[i] = d.Placeholder(startParam + i)
	}
	return col + " IN (" + strings.Join(marks, ", ") + ")", vals
}

// typedSlice returns vals as a []T when every value has the Go type T and T
// is one of the types of [dialect.EncodeValue].
func typedSlice(vals []any) (any, bool) {
	first := reflect.TypeOf(vals[0])
	for _, v := range vals[1:] {
		if reflect.TypeOf(v) != first {
			return nil, false
		}
	}

	switch vals[0].(type) {
	case string:
		return collect[string](vals), true
	case int64:
		return collect[int64](vals), true
	case float64:
		return collect[float64](vals), true
	case bool:
		return collect[bool](vals), true
	case time.Time:
		return collect[time.Time](vals), true
	case []byte:
		return collect[[]byte](vals), true
	default:
		return nil, false
	}
}

func collect[T any](vals []any) []T {
	out := make([]T, len(vals))
	for i, v := range vals {
		out[i] = v.(T)
	}
	return out
}

// WalkSQL returns a WITH RECURSIVE walk that carries the path of each row as
// an array and never revisits a node on its path, so a cycle ends. It binds
// $1 (start ID) and $2 (edge name) and returns (node, depth).
func (d *dialect) WalkSQL(edgeTable string, maxDepth int) string {
	table := quoteIdent(edgeTable)
	depth := strconv.Itoa(maxDepth)

	return "WITH RECURSIVE walk (node, depth, path) AS (\n" +
		"  SELECT e.dst, 1, ARRAY[$1::text, e.dst::text]\n" +
		"  FROM " + table + " e\n" +
		"  WHERE e.src = $1::text AND e.rel = $2::text\n" +
		"  UNION ALL\n" +
		"  SELECT e.dst, w.depth + 1, w.path || e.dst::text\n" +
		"  FROM walk w\n" +
		"  JOIN " + table + " e ON e.src = w.node AND e.rel = $2::text\n" +
		"  WHERE w.depth < " + depth + " AND NOT e.dst = ANY(w.path)\n" +
		")\n" +
		"SELECT node, MIN(depth) AS depth\n" +
		"FROM walk\n" +
		"WHERE node <> $1::text\n" +
		"GROUP BY node\n" +
		"ORDER BY depth, node COLLATE \"C\""
}

// JSONExtractExpr reads path with the #>> operator as text in byte order, and
// casts a number to NUMERIC. A value of another kind is NULL, because the cast
// would fail.
func (d *dialect) JSONExtractExpr(col string, path []string, kind xdb.Kind) string {
	text := "(" + jsonStep(col, path, "#>>", "->>") + ")"

	switch kind {
	case xdb.Int, xdb.Float:
		return "(CASE WHEN " + d.JSONKindExpr(col, path, kind) + " THEN " + text + "::numeric END)"
	case xdb.Bool:
		return "(CASE WHEN " + d.JSONKindExpr(col, path, kind) + " THEN " + text + "::boolean END)"
	case xdb.JSON:
		return "NULLIF(" + jsonStep(col, path, "#>", "->") + ", 'null'::jsonb)"
	default:
		return "(" + text + " COLLATE \"C\")"
	}
}

// JSONKindExpr tests the jsonb_typeof of the value at path.
func (d *dialect) JSONKindExpr(col string, path []string, kind xdb.Kind) string {
	name := "string"
	switch kind {
	case xdb.Bool:
		name = "boolean"
	case xdb.Int, xdb.Float:
		name = "number"
	}
	return "jsonb_typeof(" + jsonStep(col, path, "#>", "->") + ") = '" + name + "'"
}

// jsonStep reads path of col with pathOp, such as col#>>'{utm,source}'. That
// operator reads a segment of digits as an array index and an unquoted null as
// NULL, so a path with such a segment steps by key, with stepOp for the last.
func jsonStep(col string, path []string, pathOp, stepOp string) string {
	isPlain := true
	for _, seg := range path {
		isIndex := strings.Trim(seg, "0123456789-") == ""
		if isIndex || strings.EqualFold(seg, "null") {
			isPlain = false
		}
	}
	if isPlain {
		return col + pathOp + "'{" + strings.Join(path, ",") + "}'"
	}

	last := len(path) - 1
	expr := col
	for _, seg := range path[:last] {
		expr += "->" + quoteLiteral(seg)
	}
	return expr + stepOp + quoteLiteral(path[last])
}

// TimeBucketExpr truncates col in UTC. A Postgres week starts on Monday.
func (d *dialect) TimeBucketExpr(col string, bucket xdb.TimeBucket) string {
	return "date_trunc('" + string(bucket) + "', " + col + ", 'UTC')"
}

// --- Identifiers and literals ---

// maxIdentLen is the longest identifier that Postgres keeps (NAMEDATALEN-1).
const maxIdentLen = 63

// reserved holds the Postgres keywords that cannot name a table or column
// without quotes.
var reserved = map[string]bool{}

func init() {
	words := "all analyse analyze and any array as asc asymmetric authorization binary both case cast check " +
		"collate collation column concurrently constraint create cross current_catalog current_date " +
		"current_role current_schema current_time current_timestamp current_user default deferrable desc " +
		"distinct do else end except false fetch for foreign freeze from full grant group having ilike in " +
		"initially inner intersect into is isnull join lateral leading left like limit localtime " +
		"localtimestamp natural not notnull null offset on only or order outer overlaps placing primary " +
		"references returning right select session_user similar some symmetric system_user table " +
		"tablesample then to trailing true union unique user using variadic verbose when where window with"
	for _, w := range strings.Fields(words) {
		reserved[w] = true
	}
}

// quoteIdent returns name as a SQL identifier. It quotes only a name that is
// not a plain lowercase identifier or that is a reserved keyword, so that the
// DDL stays readable.
func quoteIdent(name string) string {
	if isPlainIdent(name) && !reserved[name] {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func isPlainIdent(s string) bool {
	if s == "" {
		return false
	}
	isLetter := s[0] >= 'a' && s[0] <= 'z'
	if !isLetter && s[0] != '_' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

// quoteLiteral returns s as a standard SQL string literal.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// objectName returns name, or a name that fits [maxIdentLen] when it is
// longer: its first 54 bytes, "_", and 8 hex digits of its MD5. The SQL of
// [objectNameSQL] computes the same name.
func objectName(name string) string {
	if len(name) <= maxIdentLen {
		return name
	}
	sum := md5.Sum([]byte(name))
	return name[:54] + "_" + hex.EncodeToString(sum[:])[:8]
}

// objectNameSQL is the SQL form of [objectName] for the text expression expr.
func objectNameSQL(expr string) string {
	return "CASE WHEN length(" + expr + ") <= 63 THEN " + expr +
		" ELSE left(" + expr + ", 54) || '_' || left(md5(" + expr + "), 8) END"
}
