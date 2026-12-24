package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

// compactFake is a [fakeDriver] with [xdb.CompactDriver].
type compactFake struct {
	*fakeDriver
	opts xdb.CompactOptions
}

func (f *compactFake) CompactLog(_ context.Context, _ xdb.URI, opts xdb.CompactOptions) (xdb.CompactResult, error) {
	f.opts = opts
	return xdb.CompactResult{
		RollupsUpdated: 1,
		ParquetFiles:   []string{"cold/main/hits/all.parquet"},
		RowsExported:   3,
		RowsDropped:    2,
	}, nil
}

func TestCompactFlags(t *testing.T) {
	drv := &compactFake{fakeDriver: newFakeDriver()}
	require.NoError(t, drv.DefineSchema(t.Context(), xdb.Schema("hits", xdb.ModeLog)))
	args := []string{"compact", "hits", "--before", "2026-12-01T00:00:00Z", "--to-parquet", "cold", "--drop-hot"}

	got := decode(t, ok(t, drv, "", args...))
	assert.Equal(t, map[string]any{
		"uri":             "xdb:///hits",
		"rollups_updated": float64(1),
		"parquet_files":   []any{"cold/main/hits/all.parquet"},
		"rows_exported":   float64(3),
		"rows_dropped":    float64(2),
	}, got)
	assert.Equal(t, xdb.CompactOptions{
		BeforeTime: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		ToParquet:  "cold",
		DropHot:    true,
	}, drv.opts)

	table := ok(t, drv, "", append(args, "-o", "table")...)
	assert.Regexp(t, `(?m)^rows_exported\s+3$`, table)
	assert.Regexp(t, `(?m)^parquet_files\s+cold/main/hits/all.parquet$`, table)
}

func TestCompactSQLite(t *testing.T) {
	x, raw := logCLI(t)
	x("", "schemas", "create", "views", "--mode", "log", "--json", `{
		"fields": {"path": {"type": "string"}},
		"rollups": {"paths": {"mode": "on_compact", "groups": [{"field": "path"}], "metrics": [{"op": "count", "as": "n"}]}}
	}`)
	got := decode(t, x("", "compact", "--uri", "views"))
	assert.InDelta(t, 1, got["rollups_updated"], 0)
	assert.Equal(t, []any{}, got["parquet_files"])

	cases := []struct {
		name string
		args []string
		exit int
		code string
		want string
	}{
		{"no schema", []string{"compact"}, exitUsage, "INVALID_ARGUMENT", "xdb compact"},
		{"bad time", []string{"compact", "hits", "--before", "yesterday"}, exitUsage, "INVALID_ARGUMENT", "RFC 3339"},
		{"drop without parquet", []string{"compact", "hits", "--drop-hot"}, exitError, "INVALID_ARGUMENT", "ToParquet"},
		{"parquet on sqlite", []string{"compact", "hits", "--to-parquet", "cold"}, exitError, "UNSUPPORTED", "cannot export Parquet files"},
		{"missing schema", []string{"compact", "nope"}, exitError, "NOT_FOUND", "nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := raw(tc.args...)
			got := cliErr(t, res)
			assert.Equal(t, tc.exit, res.code)
			assert.Equal(t, tc.code, got["code"])
			assert.Contains(t, got["message"], tc.want)
		})
	}

	assert.Contains(t, ok(t, nil, "", "describe", "compact"), "--to-parquet")
}
