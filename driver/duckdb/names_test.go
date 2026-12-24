package duckdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuoteNames(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"SELECT id, at FROM order", `SELECT id, "at" FROM "order"`},
		{"at = excluded.at, order_id = $1", `"at" = excluded."at", order_id = $1`},
		{"SELECT 'at', 'it''s at', \"at\", \"a at\"", "SELECT 'at', 'it''s at', \"at\", \"a at\""},
		{"SELECT c AT TIME ZONE 'UTC'", "SELECT c AT TIME ZONE 'UTC'"},
		{"SELECT 'é at' || at || 'open at", `SELECT 'é at' || "at" || 'open at`},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, quoteNames(tc.in))
		assert.Equal(t, tc.want, quoteNames(tc.want), "quoting twice")
	}
}

func TestKeywordsMatchDuckDB(t *testing.T) {
	db, err := testDialect(t).DB(t.Context(), "")
	require.NoError(t, err)
	rows, err := db.QueryContext(t.Context(), "SELECT DISTINCT keyword_name FROM duckdb_keywords() WHERE keyword_category <> 'unreserved'")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	got := map[string]bool{}
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		got[name] = true
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, got, keywords)
}
