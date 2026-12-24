package postgres

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

func TestPlaceholder(t *testing.T) {
	d := &dialect{}

	assert.Equal(t, "$1", d.Placeholder(1))
	assert.Equal(t, "$12", d.Placeholder(12))
}

func TestSQLType(t *testing.T) {
	d := &dialect{}

	cases := []struct {
		kind xdb.Kind
		want string
	}{
		{xdb.String, "TEXT"},
		{xdb.Int, "BIGINT"},
		{xdb.Float, "DOUBLE PRECISION"},
		{xdb.Bool, "BOOLEAN"},
		{xdb.Bytes, "BYTEA"},
		{xdb.Time, "TIMESTAMPTZ"},
		{xdb.JSON, "JSONB"},
	}
	for _, tc := range cases {
		t.Run(tc.kind.String(), func(t *testing.T) {
			assert.Equal(t, tc.want, d.SQLType(tc.kind))
		})
	}
}

func TestStringExprs(t *testing.T) {
	d := &dialect{}

	assert.Equal(t,
		"strpos(name, $3::text) > 0",
		d.ContainsExpr("name", "$3"),
	)
	assert.Equal(t,
		"left(name, length($3::text)) = $3::text",
		d.StartsWithExpr("name", "$3"),
	)
	assert.Equal(t,
		"right(name, length($3::text)) = $3::text",
		d.EndsWithExpr("name", "$3"),
	)
}

func TestInExpr(t *testing.T) {
	d := &dialect{}
	at := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name     string
		start    int
		vals     []any
		wantExpr string
		wantArgs []any
	}{
		{
			name:     "strings",
			start:    2,
			vals:     []any{"a", "b"},
			wantExpr: "attr = ANY($2)",
			wantArgs: []any{[]string{"a", "b"}},
		},
		{
			name:     "ints",
			start:    1,
			vals:     []any{int64(1), int64(3)},
			wantExpr: "attr = ANY($1)",
			wantArgs: []any{[]int64{1, 3}},
		},
		{
			name:     "floats",
			start:    1,
			vals:     []any{1.5, 2.0},
			wantExpr: "attr = ANY($1)",
			wantArgs: []any{[]float64{1.5, 2.0}},
		},
		{
			name:     "bools",
			start:    1,
			vals:     []any{true},
			wantExpr: "attr = ANY($1)",
			wantArgs: []any{[]bool{true}},
		},
		{
			name:     "times",
			start:    1,
			vals:     []any{at},
			wantExpr: "attr = ANY($1)",
			wantArgs: []any{[]time.Time{at}},
		},
		{
			name:     "bytes",
			start:    1,
			vals:     []any{[]byte("x")},
			wantExpr: "attr = ANY($1)",
			wantArgs: []any{[][]byte{[]byte("x")}},
		},
		{
			name:     "mixed_kinds_bind_one_by_one",
			start:    4,
			vals:     []any{"a", int64(1)},
			wantExpr: "attr IN ($4, $5)",
			wantArgs: []any{"a", int64(1)},
		},
		{
			name:     "empty_matches_nothing",
			start:    1,
			vals:     nil,
			wantExpr: "FALSE",
			wantArgs: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expr, args := d.InExpr("attr", tc.start, tc.vals)
			assert.Equal(t, tc.wantExpr, expr)
			assert.Equal(t, tc.wantArgs, args)
		})
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	d := &dialect{}
	at := time.Date(2024, time.March, 1, 12, 30, 0, 123456000, time.UTC)

	cases := []struct {
		name string
		val  xdb.Value
		raw  any
	}{
		{"string", xdb.StringVal("hi"), "hi"},
		{"int", xdb.IntVal(-7), int64(-7)},
		{"float", xdb.FloatVal(1.25), 1.25},
		{"bool", xdb.BoolVal(true), true},
		{"bytes", xdb.BytesVal([]byte{0, 1, 2}), []byte{0, 1, 2}},
		{"time", xdb.TimeVal(at), at},
		{"json", xdb.JSONVal(json.RawMessage(`{"a":1}`)), `{"a":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := d.EncodeValue(tc.val)
			require.NoError(t, err)
			assert.Equal(t, tc.raw, raw)

			back, err := d.DecodeValue(tc.val.Kind(), raw)
			require.NoError(t, err)
			assert.True(t, tc.val.Equal(back), "decoded %v, want %v", back, tc.val)
		})
	}
}

func TestEncodeNull(t *testing.T) {
	d := &dialect{}

	raw, err := d.EncodeValue(xdb.Value{})
	require.NoError(t, err)
	assert.Nil(t, raw)

	v, err := d.DecodeValue(xdb.String, nil)
	require.NoError(t, err)
	assert.True(t, v.IsNull())
}

func TestDecodeScannedTypes(t *testing.T) {
	d := &dialect{}

	cases := []struct {
		name string
		kind xdb.Kind
		raw  any
		want xdb.Value
	}{
		{"text_as_bytes", xdb.String, []byte("x"), xdb.StringVal("x")},
		{"jsonb_as_bytes", xdb.JSON, []byte(`[1]`), xdb.JSONVal(json.RawMessage(`[1]`))},
		{"int_from_int32", xdb.Int, int32(5), xdb.IntVal(5)},
		{"float_from_int", xdb.Float, int64(2), xdb.FloatVal(2)},
		{"float_from_float32", xdb.Float, float32(0.5), xdb.FloatVal(0.5)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.DecodeValue(tc.kind, tc.raw)
			require.NoError(t, err)
			assert.True(t, tc.want.Equal(got), "decoded %v, want %v", got, tc.want)
		})
	}

	_, err := d.DecodeValue(xdb.Bool, "yes")
	require.Error(t, err)
}

func TestClassifyError(t *testing.T) {
	d := &dialect{}

	cases := []struct {
		code string
		want error
	}{
		{"23505", xdb.ErrUniqueViolation},
		{"23503", xdb.ErrSchemaViolation},
		{"23502", xdb.ErrSchemaViolation},
		{"23514", xdb.ErrSchemaViolation},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			pgErr := &pgconn.PgError{
				Code:    tc.code,
				Message: "constraint failed",
			}
			wrapped := fmt.Errorf("exec: %w", pgErr)

			got := d.ClassifyError(wrapped)
			require.ErrorIs(t, got, tc.want)

			var xe *xdb.Error
			require.ErrorAs(t, got, &xe)

			var back *pgconn.PgError
			require.ErrorAs(t, got, &back, "the driver error stays reachable")
			assert.Equal(t, tc.code, back.Code)
		})
	}

	t.Run("other_codes_pass_through", func(t *testing.T) {
		pgErr := &pgconn.PgError{Code: "42P01"}
		assert.Same(t, pgErr, d.ClassifyError(pgErr))
	})

	t.Run("plain_errors_pass_through", func(t *testing.T) {
		plain := errors.New("boom")
		assert.Same(t, plain, d.ClassifyError(plain))
	})
}

func TestWalkSQL(t *testing.T) {
	d := &dialect{}

	got := d.WalkSQL("tasks_edges", 3)
	want := `WITH RECURSIVE walk (node, depth, path) AS (
  SELECT e.dst, 1, ARRAY[$1::text, e.dst::text]
  FROM tasks_edges e
  WHERE e.src = $1::text AND e.rel = $2::text
  UNION ALL
  SELECT e.dst, w.depth + 1, w.path || e.dst::text
  FROM walk w
  JOIN tasks_edges e ON e.src = w.node AND e.rel = $2::text
  WHERE w.depth < 3 AND NOT e.dst = ANY(w.path)
)
SELECT node, MIN(depth) AS depth
FROM walk
WHERE node <> $1::text
GROUP BY node
ORDER BY depth, node COLLATE "C"`
	assert.Equal(t, want, got)

	quoted := d.WalkSQL("order_edges", 1)
	assert.Contains(t, quoted, "FROM order_edges e")
}

func TestQuoteIdent(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"tags", "tags"},
		{"user", `"user"`},
		{"order", `"order"`},
		{"table", `"table"`},
		{"my-app", `"my-app"`},
		{"Main", `"Main"`},
		{`a"b`, `"a""b"`},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			assert.Equal(t, tc.want, quoteIdent(tc.in))
		})
	}
}

func TestObjectName(t *testing.T) {
	short := "ix_tags_label"
	assert.Equal(t, short, objectName(short))

	long := "ix_" + strings.Repeat("a", 40) + "_" + strings.Repeat("b", 40)
	got := objectName(long)
	assert.Len(t, got, maxIdentLen)
	assert.Equal(t, got, objectName(long), "objectName is deterministic")
	assert.NotEqual(t, got, objectName(long+"c"), "objectName keeps long names distinct")
}

func TestJSONExtractExpr(t *testing.T) {
	d := &dialect{}

	cases := []struct {
		name string
		path []string
		kind xdb.Kind
		want string
	}{
		{"text", []string{"a", "b"}, xdb.String, `((props#>>'{a,b}') COLLATE "C")`},
		{"number", []string{"a"}, xdb.Int, "(CASE WHEN jsonb_typeof(props#>'{a}') = 'number' THEN (props#>>'{a}')::numeric END)"},
		{"bool", []string{"a"}, xdb.Bool, "(CASE WHEN jsonb_typeof(props#>'{a}') = 'boolean' THEN (props#>>'{a}')::boolean END)"},
		{"document", []string{"a"}, xdb.JSON, "NULLIF(props#>'{a}', 'null'::jsonb)"},
		{"whole column", nil, xdb.JSON, "NULLIF(props#>'{}', 'null'::jsonb)"},
		{"digits are a key", []string{"a", "0"}, xdb.String, `((props->'a'->>'0') COLLATE "C")`},
		{"null is a key", []string{"NULL"}, xdb.JSON, "NULLIF(props->'NULL', 'null'::jsonb)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, d.JSONExtractExpr("props", tc.path, tc.kind))
		})
	}
}

func TestTimeBucketExpr(t *testing.T) {
	d := &dialect{}

	assert.Equal(t, "date_trunc('week', at, 'UTC')", d.TimeBucketExpr("at", xdb.BucketWeek))
}
