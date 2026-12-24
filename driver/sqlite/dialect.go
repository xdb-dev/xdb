package sqlite

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"

	"github.com/xdb-dev/xdb"
)

// timeLayout is RFC 3339 in UTC with exactly nine fraction digits. The fixed
// width makes text order equal time order, so that SQL compares and sorts
// time columns as text.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

// ClassifyError maps SQLite constraint errors to the xdb sentinels: UNIQUE
// and PRIMARY KEY to [xdb.ErrUniqueViolation]; FOREIGN KEY, NOT NULL, CHECK,
// and STRICT datatype failures to [xdb.ErrSchemaViolation]. The result also
// wraps err. Other errors pass through unchanged.
func (d *dialect) ClassifyError(err error) error {
	var serr *sqlite3.Error
	if !errors.As(err, &serr) {
		return err
	}

	var (
		code     xdb.ErrorCode
		sentinel error
	)
	switch serr.ExtendedCode() {
	case sqlite3.CONSTRAINT_UNIQUE, sqlite3.CONSTRAINT_PRIMARYKEY:
		code = xdb.CodeUniqueViolation
		sentinel = xdb.ErrUniqueViolation
	case sqlite3.CONSTRAINT_FOREIGNKEY:
		return &xdb.Error{
			Code:    xdb.CodeSchemaViolation,
			Message: "foreign key constraint failed: referenced target record does not exist or child records still reference this record",
			Err:     fmt.Errorf("%w: %w", xdb.ErrSchemaViolation, err),
		}
	case sqlite3.CONSTRAINT_NOTNULL,
		sqlite3.CONSTRAINT_CHECK,
		sqlite3.CONSTRAINT_DATATYPE:
		code = xdb.CodeSchemaViolation
		sentinel = xdb.ErrSchemaViolation
	default:
		return err
	}

	return &xdb.Error{
		Code:    code,
		Message: serr.Error(),
		Err:     fmt.Errorf("%w: %w", sentinel, err),
	}
}

// Placeholder returns the numbered parameter ?n, so that an expression can
// use one bound parameter more than once.
func (d *dialect) Placeholder(n int) string {
	return "?" + strconv.Itoa(n)
}

// SQLType returns the STRICT column type of kind k.
func (d *dialect) SQLType(k xdb.Kind) string {
	switch k {
	case xdb.Int, xdb.Bool:
		return "INTEGER"
	case xdb.Float:
		return "REAL"
	case xdb.Bytes:
		return "BLOB"
	default:
		return "TEXT"
	}
}

// EncodeValue returns the SQLite form of v: string, int64, float64, int64 0
// or 1 for a bool, []byte, [timeLayout] text, or JSON text. The null value is
// nil. Errors match [xdb.ErrInvalidArgument].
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
		b, err := v.AsBool()
		if err != nil {
			return nil, err
		}
		if b {
			return int64(1), nil
		}
		return int64(0), nil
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
		return encodeTime(t)
	case xdb.JSON:
		j, err := v.AsJSON()
		if err != nil {
			return nil, err
		}
		return string(j), nil
	default:
		return nil, invalidArgument("sqlite: cannot encode a %s value", v.Kind())
	}
}

// encodeTime formats t in UTC with [timeLayout]. Years outside 0000-9999
// have no fixed-width form. Errors match [xdb.ErrInvalidArgument].
func encodeTime(t time.Time) (string, error) {
	utc := t.UTC()
	if utc.Year() < 0 || utc.Year() > 9999 {
		return "", invalidArgument("sqlite: time %s is outside years 0000-9999", utc.Format(time.RFC3339Nano))
	}
	return utc.Format(timeLayout), nil
}

// DecodeValue is the inverse of [dialect.EncodeValue]. raw is a scanned
// int64, float64, string, []byte, or nil. A nil raw is the null value.
func (d *dialect) DecodeValue(k xdb.Kind, raw any) (xdb.Value, error) {
	if raw == nil {
		return xdb.Value{}, nil
	}

	switch k {
	case xdb.String:
		s, err := asText(raw)
		return xdb.StringVal(s), err
	case xdb.Int:
		n, err := asInt(raw)
		return xdb.IntVal(n), err
	case xdb.Float:
		f, err := asFloat(raw)
		return xdb.FloatVal(f), err
	case xdb.Bool:
		n, err := asInt(raw)
		return xdb.BoolVal(n != 0), err
	case xdb.Bytes:
		b, err := asBytes(raw)
		return xdb.BytesVal(b), err
	case xdb.Time:
		return decodeTime(raw)
	case xdb.JSON:
		b, err := asBytes(raw)
		if err != nil {
			return xdb.Value{}, err
		}
		if !json.Valid(b) {
			return xdb.Value{}, fmt.Errorf("sqlite: stored JSON is invalid: %q", b)
		}
		return xdb.JSONVal(json.RawMessage(b)), nil
	case xdb.KindNull:
		return decodeAny(raw)
	default:
		return xdb.Value{}, fmt.Errorf("sqlite: cannot decode a %s value", k)
	}
}

func decodeTime(raw any) (xdb.Value, error) {
	if t, ok := raw.(time.Time); ok {
		return xdb.TimeVal(t), nil
	}

	s, err := asText(raw)
	if err != nil {
		return xdb.Value{}, err
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return xdb.Value{}, fmt.Errorf("sqlite: stored time %q: %w", s, err)
	}
	return xdb.TimeVal(t), nil
}

// decodeAny decodes a value of unknown kind by its SQLite storage class.
func decodeAny(raw any) (xdb.Value, error) {
	switch x := raw.(type) {
	case int64:
		return xdb.IntVal(x), nil
	case float64:
		return xdb.FloatVal(x), nil
	case string:
		return xdb.StringVal(x), nil
	case []byte:
		return xdb.BytesVal(x), nil
	case time.Time:
		return xdb.TimeVal(x), nil
	default:
		return xdb.Value{}, fmt.Errorf("sqlite: cannot decode %T", raw)
	}
}

func asText(raw any) (string, error) {
	switch x := raw.(type) {
	case string:
		return x, nil
	case []byte:
		return string(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	default:
		return "", fmt.Errorf("sqlite: cannot decode %T as text", raw)
	}
}

func asInt(raw any) (int64, error) {
	switch x := raw.(type) {
	case int64:
		return x, nil
	case float64:
		isWhole := x == math.Trunc(x) && math.Abs(x) < math.MaxInt64
		if !isWhole {
			return 0, fmt.Errorf("sqlite: stored number %v is not an integer", x)
		}
		return int64(x), nil
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case string, []byte:
		s, _ := asText(x)
		return strconv.ParseInt(s, 10, 64)
	default:
		return 0, fmt.Errorf("sqlite: cannot decode %T as an integer", raw)
	}
}

func asFloat(raw any) (float64, error) {
	switch x := raw.(type) {
	case float64:
		return x, nil
	case int64:
		return float64(x), nil
	case string, []byte:
		s, _ := asText(x)
		return strconv.ParseFloat(s, 64)
	default:
		return 0, fmt.Errorf("sqlite: cannot decode %T as a float", raw)
	}
}

func asBytes(raw any) ([]byte, error) {
	switch x := raw.(type) {
	case []byte:
		return append([]byte{}, x...), nil
	case string:
		return []byte(x), nil
	default:
		return nil, fmt.Errorf("sqlite: cannot decode %T as bytes", raw)
	}
}

// ContainsExpr matches a case-sensitive substring. instr treats % and _ as
// plain characters.
func (d *dialect) ContainsExpr(col, param string) string {
	return "instr(" + col + ", " + param + ") > 0"
}

// IContainsExpr matches a case-insensitive substring. instr treats % and _
// as plain characters.
func (d *dialect) IContainsExpr(col, param string) string {
	return "instr(lower(" + col + "), lower(" + param + ")) > 0"
}

// StartsWithExpr matches a case-sensitive prefix without LIKE, so % and _
// are plain characters.
func (d *dialect) StartsWithExpr(col, param string) string {
	return "substr(" + col + ", 1, length(" + param + ")) = " + param
}

// EndsWithExpr matches a case-sensitive suffix without LIKE, so % and _ are
// plain characters.
func (d *dialect) EndsWithExpr(col, param string) string {
	return "(length(" + col + ") >= length(" + param + ")" +
		" AND substr(" + col + ", length(" + col + ") - length(" + param + ") + 1) = " + param + ")"
}

// InExpr returns col IN (?start, ?start+1, ...) and vals as its arguments.
func (d *dialect) InExpr(col string, startParam int, vals []any) (string, []any) {
	marks := make([]string, len(vals))
	for i := range vals {
		marks[i] = d.Placeholder(startParam + i)
	}
	return col + " IN (" + strings.Join(marks, ", ") + ")", vals
}

// WalkSQL returns the recursive walk over edgeTable from ?1 along edge ?2.
// UNION (not UNION ALL) keeps each (node, depth) pair once, so a cycle adds
// no rows beyond maxDepth and the work stays bounded by nodes × depth.
func (d *dialect) WalkSQL(edgeTable string, maxDepth int) string {
	depth := strconv.Itoa(maxDepth)
	return "WITH RECURSIVE walk (node, depth) AS (\n" +
		"  SELECT dst, 1 FROM " + edgeTable + " WHERE src = ?1 AND rel = ?2\n" +
		"  UNION\n" +
		"  SELECT e.dst, w.depth + 1\n" +
		"  FROM walk w\n" +
		"  JOIN " + edgeTable + " e ON e.src = w.node AND e.rel = ?2\n" +
		"  WHERE w.depth < " + depth + "\n" +
		")\n" +
		"SELECT node, MIN(depth) AS depth FROM walk\n" +
		"WHERE node <> ?1\n" +
		"GROUP BY node\n" +
		"ORDER BY depth, node"
}

// quoteLiteral returns s as a SQL string literal.
func quoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// JSONExtractExpr reads path with json_extract, which returns an SQL number
// for a JSON number, 1 or 0 for a bool, and NULL for a JSON null.
func (d *dialect) JSONExtractExpr(col string, path []string, kind xdb.Kind) string {
	at := jsonPath(path)
	extract := "json_extract(" + col + ", " + at + ")"
	if kind != xdb.JSON {
		return extract
	}

	// json_quote turns the SQL value back into JSON. json_extract loses the
	// type of a bool, and a whole REAL prints as 1.0.
	jsonType := "json_type(" + col + ", " + at + ")"
	isWhole := jsonType + " = 'real' AND abs(" + extract + ") <= 9007199254740992" +
		" AND " + extract + " = CAST(" + extract + " AS INTEGER)"
	return "CASE WHEN " + extract + " IS NULL THEN NULL" +
		" WHEN " + jsonType + " IN ('true', 'false') THEN " + jsonType +
		" WHEN " + isWhole + " THEN json_quote(CAST(" + extract + " AS INTEGER))" +
		" ELSE json_quote(" + extract + ") END"
}

// JSONKindExpr tests the json_type of the value at path.
func (d *dialect) JSONKindExpr(col string, path []string, kind xdb.Kind) string {
	jsonType := "json_type(" + col + ", " + jsonPath(path) + ")"
	switch kind {
	case xdb.Bool:
		return jsonType + " IN ('true', 'false')"
	case xdb.Int, xdb.Float:
		return jsonType + " IN ('integer', 'real')"
	default:
		return jsonType + " = 'text'"
	}
}

// jsonPath returns path as a JSON path literal, such as '$.utm.source'.
func jsonPath(path []string) string {
	return quoteLiteral(strings.Join(append([]string{"$"}, path...), "."))
}

// TimeBucketExpr cuts the fixed-width text of [timeLayout] at the bucket and
// completes it with zeros.
func (d *dialect) TimeBucketExpr(col string, bucket xdb.TimeBucket) string {
	const midnight = "T00:00:00.000000000Z"

	switch bucket {
	case xdb.BucketMinute:
		return "(substr(" + col + ", 1, 16) || ':00.000000000Z')"
	case xdb.BucketHour:
		return "(substr(" + col + ", 1, 13) || ':00:00.000000000Z')"
	case xdb.BucketWeek:
		// The next Sunday, or the day itself on a Sunday, less six days.
		return "(date(substr(" + col + ", 1, 10), 'weekday 0', '-6 days') || '" + midnight + "')"
	case xdb.BucketMonth:
		return "(substr(" + col + ", 1, 7) || '-01" + midnight + "')"
	default:
		return "(substr(" + col + ", 1, 10) || '" + midnight + "')"
	}
}
