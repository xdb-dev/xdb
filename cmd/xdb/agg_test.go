package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb/driver/sqlite"
)

const viewsSchema = `{
  "fields": {
    "path":    {"type": "string"},
    "session": {"type": "string"},
    "ms":      {"type": "int"},
    "at":      {"type": "time"},
    "props":   {"type": "json"}
  },
  "rollups": {
    "daily": {
      "groups":  [{"field": "at", "bucket": "day"}, {"field": "path"}],
      "metrics": [{"op": "count", "as": "views"}, {"op": "sum", "field": "ms", "as": "ms"}]
    }
  }
}`

func setupViews(t *testing.T) *sqlite.Driver {
	t.Helper()

	drv, err := sqlite.Open(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = drv.Close() })

	ok(t, drv, "", "schemas", "create", "views", "--json", viewsSchema)
	for id, data := range map[string]string{
		"v-1": `{"path":"/a","session":"s-1","ms":10,"at":"2026-03-01T09:00:00Z","props":{"utm_source":"hn"}}`,
		"v-2": `{"path":"/a","session":"s-1","ms":30,"at":"2026-03-01T10:00:00Z","props":{"utm_source":"x"}}`,
		"v-3": `{"path":"/b","session":"s-2","ms":20,"at":"2026-03-02T09:00:00Z","props":{"utm_source":"hn"}}`,
	} {
		ok(t, drv, "", "put", "views/"+id, "--json", data)
	}
	return drv
}

func TestCount(t *testing.T) {
	drv := setupViews(t)

	assert.JSONEq(t, `{"count":3}`, ok(t, drv, "", "count", "views"))
	assert.JSONEq(t, `{"count":2}`, ok(t, drv, "", "count", "views", "--filter", `{"props.utm_source":"hn"}`))
	assert.JSONEq(t, `{"count":3}`, ok(t, drv, "", "count", "--uri", "views"))
	assert.Equal(t, "3\n", ok(t, drv, "", "count", "views", "-o", "table"))

	assert.Equal(t, 2, run(t, drv, "", "count").code)
	assert.Equal(t, "NOT_FOUND", cliErr(t, run(t, drv, "", "count", "nope"))["code"])
}

func TestAgg(t *testing.T) {
	drv := setupViews(t)

	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "default metric",
			want: `{"count":3}`,
		},
		{
			name: "bucket, field, and path",
			args: []string{
				"--group", "day:at,path,source:props.utm_source",
				"--metric", "views:count,uniques:count_distinct(session),avg_ms:avg(ms)",
				"--order", "-day,-avg_ms",
				"--limit", "2",
			},
			want: `{"day":"2026-03-02T00:00:00Z","path":"/b","source":"hn","views":1,"uniques":1,"avg_ms":20}` + "\n" +
				`{"day":"2026-03-01T00:00:00Z","path":"/a","source":"x","views":1,"uniques":1,"avg_ms":30}`,
		},
		{
			name: "default aliases",
			args: []string{"--metric", "sum(ms),min(ms),max(at)", "--filter", `{"path":"/a"}`},
			want: `{"sum_ms":40,"min_ms":10,"max_at":"2026-03-01T10:00:00Z"}`,
		},
		{
			name: "from the rollup",
			args: []string{"--group", "path", "--metric", "n:count,ms:sum(ms)"},
			want: `{"path":"/a","n":2,"ms":40}` + "\n" + `{"path":"/b","n":1,"ms":20}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"agg", "views", "-o", "ndjson"}, tt.args...)
			assert.Equal(t, tt.want+"\n", ok(t, drv, "", args...))
		})
	}

	out := ok(t, drv, "", "agg", "views", "--group", "path", "-o", "table")
	assert.Equal(t, "path  count\n/a    2\n/b    1\n", out)
	assert.Len(t, items(t, ok(t, drv, "", "agg", "views", "--group", "path")), 2)
}

func TestAggRejects(t *testing.T) {
	drv := setupViews(t)

	usage := [][]string{
		{"agg"},
		{"agg", "views", "--group", ":path"},
		{"agg", "views", "--group", "day:"},
		{"agg", "views", "--metric", "views"},
		{"agg", "views", "--metric", "sum(ms"},
		{"agg", "views", "--metric", "sum()"},
		{"agg", "views", "--metric", "x:median(ms)"},
	}
	for _, args := range usage {
		assert.Equal(t, 2, run(t, drv, "", args...).code, "%q", args)
	}

	bad := cliErr(t, run(t, drv, "", "agg", "views", "--metric", "sum(path)"))
	assert.Equal(t, "INVALID_ARGUMENT", bad["code"])
}

func TestDescribeAnalytics(t *testing.T) {
	drv := setup(t)

	for topic, want := range map[string][]string{
		"commands":   {"count", "agg"},
		"agg":        {"--group", "--metric"},
		"aggregates": {"count_distinct(field)", "week:field"},
		"filters":    {"props.utm_source"},
		"schema":     {"rollups.<name>.groups", "on_compact"},
	} {
		out := ok(t, drv, "", "describe", topic, "-o", "table")
		for _, w := range want {
			assert.Contains(t, out, w, topic)
		}
	}

	views := setupViews(t)
	assert.Contains(t, ok(t, views, "", "describe", "--uri", "views"), `"rollups"`)
	assert.Contains(t, ok(t, views, "", "describe", "--uri", "views", "-o", "table"), "rollup on_write")
}
