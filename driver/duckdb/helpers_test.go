package duckdb_test

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb/driver/duckdb"
)

func sortedIndexNames(cols map[string]bool) []string {
	names := make([]string, 0, len(cols))
	for _, col := range slices.Sorted(maps.Keys(cols)) {
		names = append(names, "things."+col+"_idx")
	}
	slices.Sort(names)
	return names
}

// storedIndexes returns the sorted names of the indexes on table things.
func storedIndexes(t *testing.T, drv *duckdb.Driver) []string {
	t.Helper()

	db, err := drv.DB(t.Context(), "")
	require.NoError(t, err)
	rows, err := db.QueryContext(t.Context(), "SELECT index_name FROM duckdb_indexes() WHERE table_name = 'things' ORDER BY 1")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var names []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		names = append(names, name)
	}
	require.NoError(t, rows.Err())
	return names
}
