package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// memoryDB returns the database of a fresh ":memory:" dialect.
func memoryDB(t *testing.T) (*dialect, *sql.DB) {
	t.Helper()

	d, err := newDialect(":memory:", defaultOptions())
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	db, err := d.DB(t.Context(), "")
	require.NoError(t, err)
	require.NoError(t, d.InitNamespace(t.Context(), db))
	return d, db
}

func exec(t *testing.T, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, stmt := range stmts {
		_, err := db.ExecContext(t.Context(), stmt)
		require.NoError(t, err, stmt)
	}
}

func TestPlaceholder(t *testing.T) {
	d := &dialect{}
	assert.Equal(t, "?1", d.Placeholder(1))
	assert.Equal(t, "?12", d.Placeholder(12))
}

func TestValueRoundTrip(t *testing.T) {
	d, db := memoryDB(t)
	exec(t, db, "CREATE TABLE v (k INTEGER PRIMARY KEY, "+
		"s TEXT, i INTEGER, f REAL, b INTEGER, y BLOB, tm TEXT, j TEXT) STRICT")

	ist := time.FixedZone("IST", 5*3600+1800)
	cases := []struct {
		name  string
		col   string
		value xdb.Value
	}{
		{"string", "s", xdb.StringVal("héllo %_ 'q'")},
		{"string_empty", "s", xdb.StringVal("")},
		{"int_max", "i", xdb.IntVal(math.MaxInt64)},
		{"int_min", "i", xdb.IntVal(math.MinInt64)},
		{"float", "f", xdb.FloatVal(-0.5)},
		{"float_large", "f", xdb.FloatVal(1e300)},
		{"bool_true", "b", xdb.BoolVal(true)},
		{"bool_false", "b", xdb.BoolVal(false)},
		{"bytes", "y", xdb.BytesVal([]byte{0x00, 0xff, 0x80})},
		{"bytes_empty", "y", xdb.BytesVal([]byte{})},
		{"time_zero", "tm", xdb.TimeVal(time.Time{})},
		{"time_1066", "tm", xdb.TimeVal(time.Date(1066, 10, 14, 9, 0, 0, 0, time.UTC))},
		{"time_1969", "tm", xdb.TimeVal(time.Date(1969, 7, 20, 20, 17, 40, 500000000, time.UTC))},
		{"time_9999", "tm", xdb.TimeVal(time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC))},
		{"time_non_utc", "tm", xdb.TimeVal(time.Date(2024, 1, 2, 3, 4, 5, 6, ist))},
		{"json", "j", xdb.JSONVal(json.RawMessage(`{"a":[1,true,null]}`))},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			arg, err := d.EncodeValue(tc.value)
			require.NoError(t, err)

			_, err = db.ExecContext(t.Context(), "INSERT INTO v (k, "+tc.col+") VALUES (?1, ?2)", i, arg)
			require.NoError(t, err)

			var (
				typ string
				raw any
			)
			query := "SELECT typeof(" + tc.col + "), " + tc.col + " FROM v WHERE k = ?1"
			err = db.QueryRowContext(t.Context(), query, i).Scan(&typ, &raw)
			require.NoError(t, err)
			require.NotEqual(t, "null", typ, "stored value is NULL")

			// The driver scans an empty BLOB as a typed nil []byte, which
			// sqlstore still decodes, because the interface is not nil.
			require.True(t, raw != nil, "scanned value is an untyped nil")

			got, err := d.DecodeValue(tc.value.Kind(), raw)
			require.NoError(t, err)
			assert.True(t, tc.value.Equal(got), "got %v, want %v", got, tc.value)
		})
	}
}

func TestEncodeNull(t *testing.T) {
	d := &dialect{}
	arg, err := d.EncodeValue(xdb.Value{})
	require.NoError(t, err)
	assert.Nil(t, arg)
}

func TestEncodeTimeSortsAsText(t *testing.T) {
	d := &dialect{}
	times := []time.Time{
		time.Time{},
		time.Date(1066, 10, 14, 9, 0, 0, 0, time.UTC),
		time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2024, 1, 1, 0, 0, 0, 1, time.UTC),
		time.Date(2024, 1, 1, 0, 0, 0, 500000000, time.UTC),
		time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC),
	}

	var prev string
	for _, tm := range times {
		arg, err := d.EncodeValue(xdb.TimeVal(tm))
		require.NoError(t, err)
		s, ok := arg.(string)
		require.True(t, ok)
		assert.Less(t, prev, s)
		prev = s
	}
}

func TestEncodeTimeOutOfRange(t *testing.T) {
	d := &dialect{}
	_, err := d.EncodeValue(xdb.TimeVal(time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)))
	require.ErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestStringExprs(t *testing.T) {
	d, db := memoryDB(t)
	exec(t, db,
		"CREATE TABLE s (id TEXT PRIMARY KEY, v TEXT) STRICT",
		"INSERT INTO s VALUES ('a', 'Hello World'), ('b', '50%_off'), ('c', NULL), ('d', '')",
	)

	cases := []struct {
		name string
		expr func(col, param string) string
		arg  string
		want []string
	}{
		{"contains", d.ContainsExpr, "World", []string{"a"}},
		{"contains_case_sensitive", d.ContainsExpr, "world", nil},
		{"contains_percent_literal", d.ContainsExpr, "%_", []string{"b"}},
		{"contains_empty", d.ContainsExpr, "", []string{"a", "b", "d"}},
		{"starts_with", d.StartsWithExpr, "Hello", []string{"a"}},
		{"starts_with_case_sensitive", d.StartsWithExpr, "hello", nil},
		{"starts_with_underscore_literal", d.StartsWithExpr, "50_", nil},
		{"starts_with_percent_literal", d.StartsWithExpr, "50%", []string{"b"}},
		{"starts_with_empty", d.StartsWithExpr, "", []string{"a", "b", "d"}},
		{"ends_with", d.EndsWithExpr, "World", []string{"a"}},
		{"ends_with_case_sensitive", d.EndsWithExpr, "world", nil},
		{"ends_with_literal", d.EndsWithExpr, "_off", []string{"b"}},
		{"ends_with_longer_than_value", d.EndsWithExpr, "Say Hello World", nil},
		{"ends_with_empty", d.EndsWithExpr, "", []string{"a", "b", "d"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// ?1 is bound to a decoy, so that the expression must use its
			// own parameter number.
			query := "SELECT id FROM s WHERE ?1 IS NOT NULL AND " + tc.expr("v", "?2") + " ORDER BY id"
			assert.Equal(t, tc.want, queryIDs(t, db, query, "decoy", tc.arg))
		})
	}
}

func TestInExpr(t *testing.T) {
	d, db := memoryDB(t)
	exec(t, db,
		"CREATE TABLE s (id TEXT PRIMARY KEY, n INTEGER) STRICT",
		"INSERT INTO s VALUES ('a', 1), ('b', 2), ('c', 3)",
	)

	expr, args := d.InExpr("n", 2, []any{int64(1), int64(3)})
	assert.Equal(t, "n IN (?2, ?3)", expr)

	query := "SELECT id FROM s WHERE ?1 IS NOT NULL AND " + expr + " ORDER BY id"
	assert.Equal(t, []string{"a", "c"}, queryIDs(t, db, query, append([]any{"x"}, args...)...))
}

func TestWalkSQL(t *testing.T) {
	d, db := memoryDB(t)
	exec(t, db,
		"CREATE TABLE tasks_edges (src TEXT, rel TEXT, dst TEXT, props TEXT, _updated TEXT)",
		// a -> b -> c -> a (cycle), a -> c (shortcut), c -> d, d -> e,
		// and an edge of another relation.
		"INSERT INTO tasks_edges (src, rel, dst) VALUES "+
			"('a', 'blocks', 'b'), ('b', 'blocks', 'c'), ('c', 'blocks', 'a'), "+
			"('a', 'blocks', 'c'), ('c', 'blocks', 'd'), ('d', 'blocks', 'e'), "+
			"('a', 'other', 'z')",
	)

	cases := []struct {
		name  string
		depth int
		want  []string
	}{
		{"depth_1", 1, []string{"b:1", "c:1"}},
		{"depth_2", 2, []string{"b:1", "c:1", "d:2"}},
		{"depth_16", 16, []string{"b:1", "c:1", "d:2", "e:3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := db.QueryContext(t.Context(), d.WalkSQL("tasks_edges", tc.depth), "a", "blocks")
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()

			var got []string
			for rows.Next() {
				var node string
				var depth int
				require.NoError(t, rows.Scan(&node, &depth))
				got = append(got, node+":"+string(rune('0'+depth)))
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClassifyError(t *testing.T) {
	d, db := memoryDB(t)
	exec(t, db,
		"CREATE TABLE p (id TEXT PRIMARY KEY) STRICT",
		"CREATE TABLE c (id TEXT PRIMARY KEY, u TEXT UNIQUE, n TEXT NOT NULL, "+
			"k INTEGER CHECK (k > 0), p_id TEXT REFERENCES p (id)) STRICT",
		"INSERT INTO c (id, u, n) VALUES ('1', 'x', 'n')",
	)

	cases := []struct {
		name string
		stmt string
		want error
	}{
		{"unique", "INSERT INTO c (id, u, n) VALUES ('2', 'x', 'n')", xdb.ErrUniqueViolation},
		{"primary_key", "INSERT INTO c (id, n) VALUES ('1', 'n')", xdb.ErrUniqueViolation},
		{"not_null", "INSERT INTO c (id) VALUES ('3')", xdb.ErrSchemaViolation},
		{"check", "INSERT INTO c (id, n, k) VALUES ('4', 'n', 0)", xdb.ErrSchemaViolation},
		{"foreign_key", "INSERT INTO c (id, n, p_id) VALUES ('5', 'n', 'missing')", xdb.ErrSchemaViolation},
		{"datatype", "INSERT INTO c (id, n, k) VALUES ('6', 'n', 'text')", xdb.ErrSchemaViolation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.ExecContext(t.Context(), tc.stmt)
			require.Error(t, err)
			assert.ErrorIs(t, d.ClassifyError(err), tc.want)
		})
	}

	plain := context.Canceled
	assert.Equal(t, plain, d.ClassifyError(plain))
}

func queryIDs(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()

	rows, err := db.QueryContext(t.Context(), query, args...)
	require.NoError(t, err, query)
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

func TestJSONExtractExpr(t *testing.T) {
	d, db := memoryDB(t)
	exec(t, db,
		"CREATE TABLE s (id TEXT PRIMARY KEY, v TEXT) STRICT",
		`INSERT INTO s VALUES ('a', '{"x":{"y-1":"hn"},"n":1.0}'), ('b', '{"x":{"y-1":null},"n":true}'), ('c', '[1]'), ('d', NULL)`,
	)

	assert.Equal(t, "json_extract(v, '$.x.y-1')", d.JSONExtractExpr("v", []string{"x", "y-1"}, xdb.String))
	assert.Equal(t, []string{"a"}, queryIDs(t, db, "SELECT id FROM s WHERE "+d.JSONExtractExpr("v", []string{"x", "y-1"}, xdb.String)+" = ?1", "hn"))
	assert.Equal(t, []string{"a"}, queryIDs(t, db, "SELECT id FROM s WHERE "+d.JSONKindExpr("v", []string{"n"}, xdb.Int)))
	assert.Equal(t, []string{"b"}, queryIDs(t, db, "SELECT id FROM s WHERE "+d.JSONKindExpr("v", []string{"n"}, xdb.Bool)))

	// A normalized document prints a whole number without a fraction, and a
	// bool as a bool.
	doc := d.JSONExtractExpr("v", []string{"n"}, xdb.JSON)
	assert.Equal(t, []string{"a"}, queryIDs(t, db, "SELECT id FROM s WHERE "+doc+" = '1'"))
	assert.Equal(t, []string{"b"}, queryIDs(t, db, "SELECT id FROM s WHERE "+doc+" = 'true'"))
	assert.Equal(t, []string{"c", "d"}, queryIDs(t, db, "SELECT id FROM s WHERE "+doc+" IS NULL ORDER BY id"))
}

func TestJSONPathFilterUsesIndex(t *testing.T) {
	d, db := memoryDB(t)
	path := []string{"utm", "source"}
	exec(t, db,
		"CREATE TABLE s (id TEXT PRIMARY KEY, props TEXT) STRICT",
		"CREATE INDEX s_source ON s ("+d.JSONExtractExpr("props", path, xdb.String)+")",
	)

	resolve := func(field string) (string, xdb.Kind, bool) { return field, xdb.JSON, field == "props" }
	cond, args, err := sqlstore.CompileFilter(d, xdb.Eq("props.utm.source", "hn"), resolve, nil)
	require.NoError(t, err)

	var id, parent, unused int
	var detail string
	err = db.QueryRowContext(t.Context(), "EXPLAIN QUERY PLAN SELECT id FROM s WHERE "+cond, args...).Scan(&id, &parent, &unused, &detail)
	require.NoError(t, err)
	assert.Contains(t, detail, "USING INDEX s_source")
}

func TestTimeBucketExpr(t *testing.T) {
	d, db := memoryDB(t)

	times := []time.Time{
		time.Date(2026, 3, 1, 9, 5, 30, 123, time.UTC), // Sunday
		time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC),    // Monday
		time.Date(2025, 12, 31, 23, 59, 59, 999999999, time.UTC),
		time.Date(2024, 2, 29, 12, 0, 0, 0, time.UTC),
	}
	for _, b := range []xdb.TimeBucket{
		xdb.BucketMinute, xdb.BucketHour, xdb.BucketDay, xdb.BucketWeek, xdb.BucketMonth,
	} {
		for _, at := range times {
			arg, err := d.EncodeValue(xdb.TimeVal(at))
			require.NoError(t, err)

			var got string
			require.NoError(t, db.QueryRowContext(t.Context(), "SELECT "+d.TimeBucketExpr("?1", b), arg).Scan(&got))
			want, err := d.EncodeValue(xdb.TimeVal(b.Truncate(at)))
			require.NoError(t, err)
			assert.Equal(t, want, got, "%s of %s", b, at)
		}
	}
}
