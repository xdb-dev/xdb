//go:build cgo

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const duckViewsPayload = `{
	"fields": {
		"path":  {"type": "string", "required": true},
		"ms":    {"type": "int"},
		"props": {"type": "json"}
	},
	"partition": {"field": "_ts", "interval": "day"},
	"rollups": {"paths": {"mode": "on_compact", "groups": [{"field": "path"}], "metrics": [{"op": "count", "as": "n"}]}}
}`

const duckViews = `{"path":"/a","ms":10,"props":{"utm":{"source":"ad"}}}
{"path":"/b","ms":20,"props":{"utm":{"source":"hn"}}}
{"path":"/a","ms":30,"props":{"utm":{"source":"ad"}}}`

func TestDuckDBEndToEnd(t *testing.T) {
	file := filepath.Join(t.TempDir(), "test.duckdb")
	dir := filepath.Join(t.TempDir(), "analytics")

	tests := []struct {
		name   string
		store  string // the store of the first command
		next   string // the store of the other commands
		dbFile string
	}{
		{"file", file, file, file},
		{"directory", "duckdb://" + dir, dir, filepath.Join(dir, "main.duckdb")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := func(stdin string, args ...string) string {
				t.Helper()
				return ok(t, nil, stdin, append([]string{"--store", tt.next}, args...)...)
			}

			created := decode(t, ok(t, nil, "", "--store", tt.store, "schemas", "create", "views", "--mode", "log", "--json", duckViewsPayload))
			assert.Equal(t, "log", created["mode"])
			assert.FileExists(t, tt.dbFile)

			assert.Len(t, items(t, x(duckViews, "append", "views", "--stdin")), 3)
			assert.InDelta(t, 3, decode(t, x("", "count", "views"))["count"], 0)
			assert.InDelta(t, 2, decode(t, x("", "count", "views", "--filter", `{"props.utm.source":"ad"}`))["count"], 0)

			groups := items(t, x("", "agg", "views", "--group", "path", "--metric", "n:count,total:sum(ms)", "--order", "path"))
			require.Len(t, groups, 2)
			assert.Equal(t, map[string]any{"path": "/a", "n": float64(2), "total": float64(40)}, groups[0])

			scanned := decode(t, x("", "scan", "views", "--filter", `{"path":"/b"}`))
			assert.InDelta(t, 2, scanned["seq"], 0)

			cold := filepath.Join(t.TempDir(), "cold")
			res := decode(t, x("", "compact", "views", "--before", "2999-01-01T00:00:00Z", "--to-parquet", cold, "--drop-hot"))
			assert.InDelta(t, 1, res["rollups_updated"], 0)
			assert.InDelta(t, 3, res["rows_exported"], 0)
			assert.InDelta(t, 3, res["rows_dropped"], 0)
			require.NotEmpty(t, res["parquet_files"])
			for _, name := range res["parquet_files"].([]any) {
				assert.Equal(t, filepath.Join(cold, "main", "views"), filepath.Dir(name.(string)))
				data, err := os.ReadFile(name.(string))
				require.NoError(t, err)
				assert.Equal(t, "PAR1", string(data[:4]))
			}
			assert.InDelta(t, 0, decode(t, x("", "count", "views"))["count"], 0)

			x(duckViews, "append", "views", "--stdin")
			pruned := decode(t, x("", "prune", "views", "--before-seq", "6"))
			assert.InDelta(t, 2, pruned["pruned"], 0)
			assert.InDelta(t, 1, decode(t, x("", "count", "views"))["count"], 0)
		})
	}
}

func TestDuckDBNamespaces(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "analytics")
	ok(t, nil, "", "--store", "duckdb://"+dir, "schemas", "create", "xdb://billing/prefs", "--mode", "kv")
	assert.FileExists(t, filepath.Join(dir, "billing.duckdb"))

	ok(t, nil, "", "--store", dir, "put", "xdb://billing/prefs/u-1", "--json", `{"theme":"dark"}`)
	got := decode(t, ok(t, nil, "", "--store", dir, "get", "xdb://billing/prefs/u-1"))
	assert.Equal(t, "dark", got["theme"])
	assert.NoFileExists(t, filepath.Join(dir, "billing.db"))
}

func TestDuckDBMemory(t *testing.T) {
	assert.Len(t, items(t, ok(t, nil, "", "--store", "duckdb://:memory:", "namespaces", "ls")), 1)
}
