package duckdb

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"

	"github.com/xdb-dev/xdb"
)

// ClassifyError maps DuckDB constraint errors to the xdb sentinels: a
// duplicate key to [xdb.ErrUniqueViolation], and NOT NULL and CHECK failures
// to [xdb.ErrSchemaViolation]. The result also wraps err. Other errors pass
// through unchanged.
func (d *dialect) ClassifyError(err error) error {
	var derr *duckdb.Error
	if !errors.As(err, &derr) || derr.Type != duckdb.ErrorTypeConstraint {
		return err
	}

	// The message is the only mark of the constraint kind. Stored values
	// come after the first quote, so only the text before it counts.
	head, _, _ := strings.Cut(derr.Msg, `"`)
	code := xdb.CodeSchemaViolation
	sentinel := xdb.ErrSchemaViolation
	if strings.Contains(strings.ToLower(head), "duplicate key") {
		code = xdb.CodeUniqueViolation
		sentinel = xdb.ErrUniqueViolation
	}

	return &xdb.Error{
		Code:    code,
		Message: derr.Msg,
		Err:     fmt.Errorf("%w: %w", sentinel, err),
	}
}

// Placeholder returns the numbered parameter $n.
func (d *dialect) Placeholder(n int) string {
	return "$" + strconv.Itoa(n)
}

// SQLType returns the DuckDB column type of kind k.
func (d *dialect) SQLType(k xdb.Kind) string {
	switch k {
	case xdb.Int:
		return "BIGINT"
	case xdb.Float:
		return "DOUBLE"
	case xdb.Bool:
		return "BOOLEAN"
	case xdb.Bytes:
		return "BLOB"
	case xdb.Time:
		return "TIMESTAMPTZ"
	case xdb.JSON:
		return "JSON"
	default:
		return "TEXT"
	}
}

// EncodeValue returns v as a native Go value: string, int64, float64, bool,
// []byte, [time.Time] in UTC, or JSON text. The null value is nil. Errors
// match [xdb.ErrInvalidArgument].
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
		b, err := v.AsBytes()
		if err != nil {
			return nil, err
		}
		// A nil slice binds as NULL, so an empty value binds as an empty BLOB.
		if b == nil {
			b = []byte{}
		}
		return b, nil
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
			return nil, invalidArgument("duckdb: invalid JSON value")
		}
		return string(j), nil
	default:
		return nil, invalidArgument("duckdb: cannot encode a %s value", v.Kind())
	}
}

// DecodeValue is the inverse of [dialect.EncodeValue]. An integer is also
// accepted as a smaller Go type or a *[big.Int], the types of counts and
// sums. A nil raw is the null value.
func (d *dialect) DecodeValue(k xdb.Kind, raw any) (xdb.Value, error) {
	if raw == nil {
		return xdb.Value{}, nil
	}

	switch k {
	case xdb.String:
		if s, ok := asText(raw); ok {
			return xdb.StringVal(s), nil
		}
	case xdb.Int:
		if n, ok := asInt(raw); ok {
			return xdb.IntVal(n), nil
		}
	case xdb.Float:
		if f, ok := raw.(float64); ok {
			return xdb.FloatVal(f), nil
		}
	case xdb.Bool:
		if b, ok := raw.(bool); ok {
			return xdb.BoolVal(b), nil
		}
	case xdb.Bytes:
		if b, ok := raw.([]byte); ok {
			return xdb.BytesVal(b), nil
		}
	case xdb.Time:
		if t, ok := raw.(time.Time); ok {
			return xdb.TimeVal(t.UTC()), nil
		}
	case xdb.JSON:
		if s, ok := asText(raw); ok {
			return xdb.JSONVal(json.RawMessage(s)), nil
		}
	}
	return xdb.Value{}, fmt.Errorf("duckdb: cannot decode %T as %s", raw, k)
}

func asText(raw any) (string, bool) {
	switch x := raw.(type) {
	case string:
		return x, true
	case []byte:
		return string(x), true
	default:
		return "", false
	}
}

func asInt(raw any) (int64, bool) {
	switch x := raw.(type) {
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case *big.Int:
		return x.Int64(), x.IsInt64()
	default:
		return 0, false
	}
}

// ContainsExpr matches a case-sensitive substring. The string functions
// here treat % and _ as plain characters.
func (d *dialect) ContainsExpr(col, param string) string {
	return "contains(" + col + ", " + param + "::TEXT)"
}

// IContainsExpr matches a case-insensitive substring.
func (d *dialect) IContainsExpr(col, param string) string {
	return "contains(lower(" + col + "), lower(" + param + "::TEXT))"
}

// StartsWithExpr matches a case-sensitive prefix.
func (d *dialect) StartsWithExpr(col, param string) string {
	return "starts_with(" + col + ", " + param + "::TEXT)"
}

// EndsWithExpr matches a case-sensitive suffix.
func (d *dialect) EndsWithExpr(col, param string) string {
	return "ends_with(" + col + ", " + param + "::TEXT)"
}

// InExpr returns col IN ($start, $start+1, ...) and vals as its arguments.
// No values match nothing.
func (d *dialect) InExpr(col string, startParam int, vals []any) (string, []any) {
	if len(vals) == 0 {
		return "FALSE", nil
	}

	marks := make([]string, len(vals))
	for i := range vals {
		marks[i] = d.Placeholder(startParam + i)
	}
	return col + " IN (" + strings.Join(marks, ", ") + ")", vals
}

// JSONExtractExpr reads path with json_extract_string, which returns NULL for a
// missing key and for a JSON null. A number reads as DOUBLE, so an integer
// beyond 2^53 compares as the nearest DOUBLE.
func (d *dialect) JSONExtractExpr(col string, path []string, kind xdb.Kind) string {
	at := jsonPath(path)
	text := "json_extract_string(" + col + ", " + at + ")"
	number := "TRY_CAST(" + text + " AS DOUBLE)"

	switch kind {
	case xdb.Int, xdb.Float:
		return number
	case xdb.Bool:
		return "TRY_CAST(" + text + " AS BOOLEAN)"
	case xdb.JSON:
	default:
		return text
	}

	// 1.0 becomes 1. Other values keep the text of json_extract.
	jsonType := "json_type(" + col + ", " + at + ")"
	isWhole := "abs(" + number + ") <= 9007199254740992 AND " + number + " = trunc(" + number + ")"
	return "CASE WHEN " + text + " IS NULL THEN NULL" +
		" WHEN " + jsonType + " <> 'DOUBLE' THEN json_extract(" + col + ", " + at + ")" +
		" WHEN " + isWhole + " THEN to_json(CAST(" + number + " AS BIGINT))" +
		" ELSE to_json(" + number + ") END"
}

// JSONKindExpr tests the json_type of the value at path.
func (d *dialect) JSONKindExpr(col string, path []string, kind xdb.Kind) string {
	jsonType := "json_type(" + col + ", " + jsonPath(path) + ")"
	switch kind {
	case xdb.Bool:
		return jsonType + " = 'BOOLEAN'"
	case xdb.Int, xdb.Float:
		return jsonType + " IN ('BIGINT', 'UBIGINT', 'DOUBLE')"
	default:
		return jsonType + " = 'VARCHAR'"
	}
}

// jsonPath returns path as a JSON path literal, such as '$."utm"."source"'.
// The quotes make every segment an object key.
func jsonPath(path []string) string {
	var out strings.Builder
	out.WriteString("$")
	for _, key := range path {
		out.WriteString(`."` + key + `"`)
	}
	return quoteLiteral(out.String())
}

// TimeBucketExpr truncates the UTC time, so the time zone of the session does
// not matter. A week starts on Monday.
func (d *dialect) TimeBucketExpr(col string, bucket xdb.TimeBucket) string {
	return "(date_trunc(" + quoteLiteral(string(bucket)) + ", " + col + " AT TIME ZONE 'UTC') AT TIME ZONE 'UTC')"
}

// MergeRollups reports true: ON CONFLICT accepts only columns, and an index
// cannot use a time expression.
func (d *dialect) MergeRollups() bool { return true }

// WalkSQL returns the recursive walk over edgeTable from $1 along edge $2.
// UNION (not UNION ALL) keeps each (node, depth) pair once, so a cycle adds
// no rows beyond maxDepth and the work stays bounded by nodes × depth.
func (d *dialect) WalkSQL(edgeTable string, maxDepth int) string {
	depth := strconv.Itoa(maxDepth)
	return "WITH RECURSIVE walk (node, depth) AS (\n" +
		"  SELECT dst, 1 FROM " + edgeTable + " WHERE src = $1 AND rel = $2\n" +
		"  UNION\n" +
		"  SELECT e.dst, w.depth + 1\n" +
		"  FROM walk w\n" +
		"  JOIN " + edgeTable + " e ON e.src = w.node AND e.rel = $2\n" +
		"  WHERE w.depth < " + depth + "\n" +
		")\n" +
		"SELECT node, MIN(depth) AS depth FROM walk\n" +
		"WHERE node <> $1\n" +
		"GROUP BY node\n" +
		"ORDER BY depth, node"
}

// quoteLiteral returns s as a SQL string literal.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
