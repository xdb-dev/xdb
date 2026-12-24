package duckdb

import (
	"database/sql"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

func testDialect(t *testing.T) *dialect {
	t.Helper()

	d, err := newDialect(memoryPath, Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestSQLType(t *testing.T) {
	want := map[xdb.Kind]string{
		xdb.String: "TEXT",
		xdb.Int:    "BIGINT",
		xdb.Float:  "DOUBLE",
		xdb.Bool:   "BOOLEAN",
		xdb.Bytes:  "BLOB",
		xdb.Time:   "TIMESTAMPTZ",
		xdb.JSON:   "JSON",
	}
	for kind, typ := range want {
		assert.Equal(t, typ, testDialect(t).SQLType(kind))
	}
}

// valueCases holds values that a column, a default literal, and a parameter
// must keep.
func valueCases() []xdb.Value {
	return []xdb.Value{
		xdb.StringVal(""),
		xdb.StringVal(`it's "x" \ é`),
		xdb.IntVal(math.MinInt64),
		xdb.IntVal(math.MaxInt64),
		xdb.FloatVal(0.1),
		xdb.FloatVal(-1e300),
		xdb.FloatVal(12345678901234567),
		xdb.BoolVal(true),
		xdb.BoolVal(false),
		xdb.BytesVal([]byte{}),
		xdb.BytesVal([]byte{0, 'a', '\'', '\\', 255}),
		xdb.TimeVal(time.Time{}),
		xdb.TimeVal(time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)),
		xdb.JSONVal([]byte(`{"a":"it's","n":12345678901234567890}`)),
	}
}

func TestValuesRoundTrip(t *testing.T) {
	ctx := t.Context()
	d := testDialect(t)
	db, err := d.DB(ctx, "")
	require.NoError(t, err)

	for _, v := range valueCases() {
		t.Run(v.Kind().String()+"/"+v.String(), func(t *testing.T) {
			arg, err := d.EncodeValue(v)
			require.NoError(t, err)
			lit, err := literal(v)
			require.NoError(t, err)

			_, err = db.ExecContext(ctx, "CREATE OR REPLACE TABLE x (p "+d.SQLType(v.Kind())+", l "+d.SQLType(v.Kind())+" DEFAULT "+lit+")")
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "INSERT INTO x (p) VALUES ($1)", arg)
			require.NoError(t, err)

			var param, def any
			require.NoError(t, db.QueryRowContext(ctx, "SELECT p, l FROM x").Scan(&param, &def))
			for _, raw := range []any{param, def} {
				got, err := d.DecodeValue(v.Kind(), raw)
				require.NoError(t, err)
				assert.Equal(t, v, got)
			}
		})
	}
}

func TestDecodeValueRejectsOtherTypes(t *testing.T) {
	d := testDialect(t)

	v, err := d.DecodeValue(xdb.Int, big.NewInt(7))
	require.NoError(t, err)
	assert.Equal(t, xdb.IntVal(7), v)

	v, err = d.DecodeValue(xdb.String, nil)
	require.NoError(t, err)
	assert.True(t, v.IsNull())

	tooBig := new(big.Int).Lsh(big.NewInt(1), 80)
	cases := []struct {
		kind xdb.Kind
		raw  any
	}{
		{xdb.Int, tooBig},
		{xdb.Int, "1"},
		{xdb.Float, "1"},
		{xdb.Bool, int64(1)},
		{xdb.Time, "2026"},
		{xdb.Bytes, 1.5},
		{xdb.JSON, map[string]any{}},
	}
	for _, tc := range cases {
		_, err := d.DecodeValue(tc.kind, tc.raw)
		assert.Error(t, err, "%s from %T", tc.kind, tc.raw)
	}
}

func TestStringExpressions(t *testing.T) {
	d := testDialect(t)
	db, err := d.DB(t.Context(), "")
	require.NoError(t, err)

	cases := []struct {
		name  string
		expr  func(col, param string) string
		value string
		arg   string
		want  bool
	}{
		{"contains", d.ContainsExpr, "50% off", "% o", true},
		{"contains case", d.ContainsExpr, "Hello", "hell", false},
		{"icontains", d.IContainsExpr, "Hello", "ELL", true},
		{"icontains wildcard", d.IContainsExpr, "Hello", "h_l", false},
		{"starts", d.StartsWithExpr, "a_b", "a_", true},
		{"starts wildcard", d.StartsWithExpr, "axb", "a_", false},
		{"ends", d.EndsWithExpr, "x é", "é", true},
		{"ends wildcard", d.EndsWithExpr, "abc", "%c", false},
		{"ends longer", d.EndsWithExpr, "c", "abc", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got bool
			query := "SELECT " + tc.expr("s", "$2") + " FROM (SELECT $1::TEXT AS s)"
			require.NoError(t, db.QueryRowContext(t.Context(), query, tc.value, tc.arg).Scan(&got))
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestJSONExpressions checks the expressions on documents that sqlstore reads
// with [xdb.Value.JSONPath] in memory.
func TestJSONExpressions(t *testing.T) {
	d := testDialect(t)
	db, err := d.DB(t.Context(), "")
	require.NoError(t, err)

	const doc = `{"s":"it's \"x\"","i":1,"w":1.0,"f":2.50,"e":1e3,"neg":-3,"big":9007199254740993,` +
		`"huge":1e300,"t":true,"z":null,"o":{"b":1,"0":"zero","a-b_c":2},"l":["a"],"num":"12"}`
	cases := []struct {
		path []string
		kind xdb.Kind // the kind of [dialect.JSONKindExpr] that holds
		text any
		num  any
		norm any
	}{
		{[]string{"s"}, xdb.String, `it's "x"`, nil, `"it's \"x\""`},
		{[]string{"num"}, xdb.String, "12", 12.0, `"12"`},
		{[]string{"i"}, xdb.Int, "1", 1.0, "1"},
		{[]string{"w"}, xdb.Int, "1.0", 1.0, "1"},
		{[]string{"f"}, xdb.Float, "2.5", 2.5, "2.5"},
		{[]string{"e"}, xdb.Float, "1000.0", 1000.0, "1000"},
		{[]string{"neg"}, xdb.Int, "-3", -3.0, "-3"},
		{[]string{"big"}, xdb.Int, "9007199254740993", 9007199254740992.0, "9007199254740993"},
		{[]string{"huge"}, xdb.Float, "1e300", 1e300, "1e300"},
		{[]string{"t"}, xdb.Bool, "true", nil, "true"},
		{[]string{"z"}, xdb.KindNull, nil, nil, nil},
		{[]string{"none"}, xdb.KindNull, nil, nil, nil},
		{[]string{"s", "x"}, xdb.KindNull, nil, nil, nil},
		{[]string{"l", "0"}, xdb.KindNull, nil, nil, nil},
		{[]string{"l"}, xdb.JSON, `["a"]`, nil, `["a"]`},
		{[]string{"o", "0"}, xdb.String, "zero", nil, `"zero"`},
		{[]string{"o", "a-b_c"}, xdb.Int, "2", 2.0, "2"},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.path, "."), func(t *testing.T) {
			query := "SELECT " + strings.Join([]string{
				d.JSONExtractExpr("p", tc.path, xdb.String),
				d.JSONExtractExpr("p", tc.path, xdb.Float),
				d.JSONExtractExpr("p", tc.path, xdb.JSON),
				d.JSONKindExpr("p", tc.path, xdb.String),
				d.JSONKindExpr("p", tc.path, xdb.Int),
				d.JSONKindExpr("p", tc.path, xdb.Bool),
			}, ", ") + " FROM (SELECT CAST($1 AS JSON) AS p)"

			var text, num, norm any
			var isString, isNumber, isBool sql.NullBool
			row := db.QueryRowContext(t.Context(), query, doc)
			require.NoError(t, row.Scan(&text, &num, &norm, &isString, &isNumber, &isBool))

			assert.Equal(t, tc.text, text)
			assert.Equal(t, tc.num, num)
			assert.Equal(t, tc.norm, norm)
			assert.Equal(t, tc.kind == xdb.String, isString.Bool, "string")
			assert.Equal(t, tc.kind == xdb.Int || tc.kind == xdb.Float, isNumber.Bool, "number")
			assert.Equal(t, tc.kind == xdb.Bool, isBool.Bool, "bool")
		})
	}
}

// TestTimeBucketExpr checks every bucket against [xdb.TimeBucket.Truncate],
// also when the session has another time zone.
func TestTimeBucketExpr(t *testing.T) {
	d := testDialect(t)
	db, err := d.DB(t.Context(), "")
	require.NoError(t, err)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	times := []time.Time{
		time.Date(2026, 3, 1, 23, 45, 6, 7000, time.UTC), // a Sunday
		time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC),
		time.Date(2024, 12, 31, 20, 0, 0, 0, time.UTC),
		time.Date(1969, 12, 31, 23, 59, 59, 0, time.UTC),
	}
	for _, zone := range []string{"UTC", "Asia/Kolkata"} {
		_, err := conn.ExecContext(t.Context(), "SET TimeZone = '"+zone+"'")
		require.NoError(t, err)

		for _, b := range []xdb.TimeBucket{
			xdb.BucketMinute, xdb.BucketHour, xdb.BucketDay, xdb.BucketWeek, xdb.BucketMonth,
		} {
			for _, at := range times {
				var got time.Time
				query := "SELECT " + d.TimeBucketExpr("c", b) + " FROM (SELECT CAST($1 AS TIMESTAMPTZ) AS c)"
				require.NoError(t, conn.QueryRowContext(t.Context(), query, at).Scan(&got))
				assert.True(t, b.Truncate(at).Equal(got), "%s of %s in %s = %s", b, at, zone, got)
			}
		}
	}
}

func TestInExpr(t *testing.T) {
	d := testDialect(t)

	expr, args := d.InExpr("id", 3, []any{"a", "b"})
	assert.Equal(t, "id IN ($3, $4)", expr)
	assert.Equal(t, []any{"a", "b"}, args)

	expr, args = d.InExpr("id", 1, nil)
	assert.Equal(t, "FALSE", expr)
	assert.Empty(t, args)
}

func TestClassifyError(t *testing.T) {
	ctx := t.Context()
	d := testDialect(t)
	db, err := d.DB(ctx, "")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE x (id TEXT PRIMARY KEY, u TEXT UNIQUE, n BIGINT NOT NULL CHECK (n > 0))")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO x VALUES ('a', 'duplicate key', 1)")
	require.NoError(t, err)

	cases := []struct {
		name string
		stmt string
		want error
	}{
		{"primary key", "INSERT INTO x VALUES ('a', 'v', 1)", xdb.ErrUniqueViolation},
		{"unique", "INSERT INTO x VALUES ('b', 'duplicate key', 1)", xdb.ErrUniqueViolation},
		{"not null", "INSERT INTO x VALUES ('b', 'duplicate key 2', NULL)", xdb.ErrSchemaViolation},
		{"check", "INSERT INTO x VALUES ('b', 'v', -1)", xdb.ErrSchemaViolation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, tc.stmt)
			require.Error(t, err)
			require.ErrorIs(t, d.ClassifyError(err), tc.want)
		})
	}

	_, err = db.ExecContext(ctx, "SELECT nope")
	assert.Equal(t, err, d.ClassifyError(err))
	assert.NoError(t, d.ClassifyError(nil))
}

func TestConvertExpr(t *testing.T) {
	d := testDialect(t)
	db, err := d.DB(t.Context(), "")
	require.NoError(t, err)

	at := xdb.TimeVal(time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC))
	null := xdb.Value{}
	cases := []struct {
		from xdb.Value
		to   xdb.Kind
		want xdb.Value
	}{
		{xdb.IntVal(5), xdb.String, xdb.StringVal("5")},
		{xdb.BoolVal(true), xdb.String, xdb.StringVal("true")},
		{at, xdb.String, xdb.StringVal("2026-01-02T03:04:05.123456Z")},
		{xdb.BytesVal([]byte("x")), xdb.String, null},
		{xdb.StringVal("42"), xdb.Int, xdb.IntVal(42)},
		{xdb.StringVal("042"), xdb.Int, null},
		{xdb.StringVal("x"), xdb.Int, null},
		{xdb.FloatVal(2.9), xdb.Int, xdb.IntVal(2)},
		{xdb.FloatVal(1e300), xdb.Int, null},
		{xdb.BoolVal(true), xdb.Int, xdb.IntVal(1)},
		{xdb.IntVal(2), xdb.Float, xdb.FloatVal(2)},
		{xdb.BoolVal(true), xdb.Float, xdb.FloatVal(1)},
		{xdb.IntVal(0), xdb.Bool, xdb.BoolVal(false)},
		{xdb.StringVal("true"), xdb.Bool, null},
		{xdb.StringVal("a\"b"), xdb.JSON, xdb.JSONVal([]byte(`"a\"b"`))},
		{at, xdb.JSON, xdb.JSONVal([]byte(`"2026-01-02T03:04:05.123456Z"`))},
		{xdb.StringVal("2026-01-02T03:04:05.123456Z"), xdb.Time, at},
		{xdb.StringVal("2026-01-02"), xdb.Time, null},
		{xdb.StringVal("2026-13-02T03:04:05Z"), xdb.Time, null},
	}
	for _, tc := range cases {
		t.Run(tc.from.Kind().String()+" to "+tc.to.String(), func(t *testing.T) {
			lit, err := literal(tc.from)
			require.NoError(t, err)
			query := "SELECT CAST(" + convertExpr("c", tc.from.Kind(), tc.to) + " AS " + d.SQLType(tc.to) + ")" +
				" FROM (SELECT CAST(" + lit + " AS " + d.SQLType(tc.from.Kind()) + ") AS c)"

			var raw any
			require.NoError(t, db.QueryRowContext(t.Context(), query).Scan(&raw), query)
			got, err := d.DecodeValue(tc.to, raw)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
