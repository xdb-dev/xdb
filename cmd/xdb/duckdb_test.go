package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// touch creates a directory with the empty files names.
func touch(t *testing.T, names ...string) string {
	t.Helper()

	dir := t.TempDir()
	for _, name := range names {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}
	return dir
}

func TestStoreTargetDuckDB(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	duckDir := touch(t, "main.duckdb", "main.duckdb.wal", "notes.txt")
	mixedDir := touch(t, "main.duckdb", "main.db")
	sqliteDir := touch(t, "main.db")
	walDir := touch(t, "main.duckdb.wal")
	emptyDir := t.TempDir()
	newDir := filepath.Join(emptyDir, "new")
	nestedDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(nestedDir, "old.duckdb"), 0o750))

	tests := []struct {
		name     string
		flag     string
		wantKind string
		wantPath string
	}{
		{"scheme directory", "duckdb://./analytics", kindDuckDB, "./analytics"},
		{"scheme absolute", "duckdb:///var/analytics", kindDuckDB, "/var/analytics"},
		{"scheme home", "duckdb://~/analytics", kindDuckDB, filepath.Join(home, "analytics")},
		{"scheme memory", "duckdb://:memory:", kindDuckDB, ":memory:"},
		{"scheme file", "duckdb://events.duckdb", kindDuckDB, "events.duckdb"},
		{"scheme beats directory content", "duckdb://" + sqliteDir, kindDuckDB, sqliteDir},
		{"file", "./data.duckdb", kindDuckDB, "./data.duckdb"},
		{"file uppercase", "./DATA.DuckDB", kindDuckDB, "./DATA.DuckDB"},
		{"file home", "~/data.duckdb", kindDuckDB, filepath.Join(home, "data.duckdb")},
		{"directory of duckdb files", duckDir, kindDuckDB, duckDir},
		{"directory of both", mixedDir, kindSQLite, mixedDir},
		{"directory of sqlite files", sqliteDir, kindSQLite, sqliteDir},
		{"directory of other files", walDir, kindSQLite, walDir},
		{"directory of directories", nestedDir, kindSQLite, nestedDir},
		{"empty directory", emptyDir, kindSQLite, emptyDir},
		{"new directory", newDir, kindSQLite, newDir},
		{"sqlite file", "./data.db", kindSQLite, "./data.db"},
		{"sqlite memory", ":memory:", kindSQLite, ":memory:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fromFlag := func() (string, string, error) { return storeTarget(tt.flag) }
			fromEnv := func() (string, string, error) {
				t.Setenv(envStore, tt.flag)
				return storeTarget("")
			}
			for _, resolve := range []func() (string, string, error){fromFlag, fromEnv} {
				kind, path, err := resolve()
				require.NoError(t, err)
				assert.Equal(t, tt.wantKind, kind)
				assert.Equal(t, tt.wantPath, path)
			}
		})
	}
}

func TestStoreHelpNamesDuckDB(t *testing.T) {
	assert.Contains(t, ok(t, nil, "", "compact", "--help"), "duckdb://")

	remote := cliErr(t, run(t, nil, "", "--store", "http://localhost:8080", "namespaces", "ls"))
	assert.Contains(t, remote["hint"], "duckdb://")
}
