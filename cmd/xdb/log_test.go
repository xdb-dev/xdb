package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const hitsPayload = `{
	"fields": {
		"event_id": {"type": "string"},
		"path":     {"type": "string", "required": true},
		"props":    {"type": "json"}
	},
	"indexes": [["path", "_ts"], ["props.utm.source"]],
	"partition": {"field": "_ts", "interval": "day"},
	"idempotency_key": "event_id"
}`

// logCLI returns functions that run the CLI on a new SQLite store with the
// log hits: one requires success, and one returns the raw result.
func logCLI(t *testing.T) (func(stdin string, args ...string) string, func(args ...string) result) {
	t.Helper()
	store := filepath.Join(t.TempDir(), "data")
	x := func(stdin string, args ...string) string {
		t.Helper()
		return ok(t, nil, stdin, append([]string{"--store", store}, args...)...)
	}
	raw := func(args ...string) result {
		t.Helper()
		return run(t, nil, "", append([]string{"--store", store}, args...)...)
	}

	created := decode(t, x("", "schemas", "create", "hits", "--mode", "log", "--json", hitsPayload))
	require.Equal(t, "log", created["mode"])
	require.Equal(t, map[string]any{"field": "_ts", "interval": "day"}, created["partition"])
	return x, raw
}

func TestLogAppendAndRead(t *testing.T) {
	x, _ := logCLI(t)

	first := decode(t, x("", "append", "hits", "--json", `{"path":"/a","event_id":"k-1","props":{"utm":{"source":"ad"}}}`))
	assert.Equal(t, "xdb:///hits/1", first["_uri"])
	assert.InDelta(t, 1, first["seq"], 0)
	assert.NotEmpty(t, first["_ts"])
	assert.NotContains(t, first, "_version")
	assert.NotContains(t, first, "_updated")

	again := decode(t, x("", "append", "--uri", "hits", "--json", `{"path":"/b","event_id":"k-1"}`))
	assert.Equal(t, first, again, "a repeated key returns the stored record")

	many := items(t, x("{\"path\":\"/b\"}\n\n{\"path\":\"/c\"}\n", "append", "hits", "--stdin"))
	require.Len(t, many, 2)
	assert.Equal(t, "/c", many[1].(map[string]any)["path"])
	assert.Len(t, items(t, x(`{"path":"/d"}`, "append", "hits", "-")), 1, "a stream returns a list")

	got := x("", "get", "hits/1")
	assert.Equal(t, first, decode(t, got))
	copied := decode(t, x("", "append", "hits", "--json", strings.Replace(got, "k-1", "k-2", 1)))
	assert.Equal(t, "/a", copied["path"], "the output of get feeds append")
	assert.NotEqual(t, first["seq"], copied["seq"])

	assert.Len(t, items(t, x("", "ls", "hits", "--order", "-seq", "--limit", "2")), 2)
}

func TestLogQueries(t *testing.T) {
	x, raw := logCLI(t)
	x(`{"path":"/a","props":{"utm":{"source":"ad"}}}
{"path":"/b","props":{"utm":{"source":"hn"}}}
{"path":"/c","props":{"utm":{"source":"ad"}}}`, "append", "hits", "--stdin")

	page := decode(t, x("", "ls", "hits", "--limit", "2"))
	next := items(t, x("", "ls", "hits", "--limit", "2", "--after", page["next_cursor"].(string)))
	require.Len(t, next, 1)
	assert.Equal(t, "/c", next[0].(map[string]any)["path"])

	const filter = `{"props.utm.source":"ad","seq":{"gt":1}}`
	assert.Regexp(t, `^\{"_uri":"xdb:///hits/3",[^\n]+\n$`, x("", "scan", "hits", "--filter", filter))
	assert.InDelta(t, 1, decode(t, x("", "count", "hits", "--filter", filter))["count"], 0)

	rows := items(t, x("", "agg", "hits",
		"--group", "day:_ts,source:props.utm.source",
		"--metric", "views:count,last:max(seq)",
	))
	require.Len(t, rows, 2)
	first := rows[0].(map[string]any)
	assert.Equal(t, "ad", first["source"])
	assert.InDelta(t, 2, first["views"], 0)
	assert.InDelta(t, 3, first["last"], 0)
	assert.Regexp(t, `T00:00:00Z$`, first["day"])

	assert.NotZero(t, raw("agg", "hits", "--group", "_version", "--metric", "count").code)
}

func TestLogTables(t *testing.T) {
	x, _ := logCLI(t)
	x("", "append", "hits", "--json", `{"path":"/a"}`)

	list := x("", "ls", "hits", "-o", "table")
	assert.Regexp(t, `^SEQ\s+TS\s+path\n1\s+\S+Z\s+/a\n$`, list)
	record := x("", "get", "hits/1", "-o", "table")
	assert.Regexp(t, `(?m)^seq\s+1$`, record)
	assert.NotContains(t, record, "_version")

	schema := x("", "schemas", "get", "hits", "-o", "table")
	assert.Regexp(t, `(?m)^path,_ts\s+index\b`, schema)
	assert.Regexp(t, `(?m)^_ts\s+partition\s+day\b`, schema)
	assert.Regexp(t, `(?m)^event_id\s+idempotency key\b`, schema)
}

func TestLogPrune(t *testing.T) {
	x, _ := logCLI(t)
	x("{\"path\":\"/a\"}\n{\"path\":\"/b\"}\n{\"path\":\"/c\"}", "append", "hits", "--stdin")

	pruned := decode(t, x("", "prune", "hits", "--before-seq", "3"))
	assert.Equal(t, map[string]any{"uri": "xdb:///hits", "pruned": float64(2)}, pruned)
	assert.InDelta(t, 0, decode(t, x("", "prune", "hits", "--before", "2001-01-01T00:00:00Z"))["pruned"], 0)
	assert.InDelta(t, 1, decode(t, x("", "prune", "--uri", "hits", "--before", "2999-01-01T00:00:00Z"))["pruned"], 0)
}

func TestLogErrors(t *testing.T) {
	x, raw := logCLI(t)
	x("", "schemas", "create", "notes", "--json", `{"fields":{"title":{"type":"string"}}}`)
	x("", "append", "hits", "--json", `{"path":"/a"}`)

	cases := []struct {
		name string
		args []string
		exit int
		code string
		want string
	}{
		{"append without a payload", []string{"append", "hits"}, exitUsage, "INVALID_ARGUMENT", "--stdin"},
		{"append with two sources", []string{"append", "hits", "--stdin", "--json", "{}"}, exitUsage, "INVALID_ARGUMENT", "only one"},
		{"append to a record", []string{"append", "hits/1", "--json", "{}"}, exitError, "INVALID_ARGUMENT", "schema URI"},
		{"append an empty stream", []string{"append", "hits", "--stdin"}, exitError, "INVALID_ARGUMENT", "no JSON objects"},
		{"append a bad kind", []string{"append", "hits", "--json", `{"path":1}`}, exitError, "INVALID_ARGUMENT", "path"},
		{"append a missing field", []string{"append", "hits", "--json", `{}`}, exitError, "SCHEMA_VIOLATION", "path"},
		{"append to a strict schema", []string{"append", "notes", "--json", `{"title":"a"}`}, exitError, "SCHEMA_VIOLATION", "log"},
		{"append to a missing schema", []string{"append", "nope", "--json", `{}`}, exitError, "NOT_FOUND", "nope"},
		{"put on a log", []string{"put", "hits/1", "--json", `{"path":"/b"}`}, exitError, "SCHEMA_VIOLATION", "append-only"},
		{"rm on a log", []string{"rm", "hits/1"}, exitError, "SCHEMA_VIOLATION", "append-only"},
		{"prune without a cutoff", []string{"prune", "hits"}, exitUsage, "INVALID_ARGUMENT", "--before"},
		{"prune with a bad time", []string{"prune", "hits", "--before", "yesterday"}, exitUsage, "INVALID_ARGUMENT", "RFC 3339"},
		{"prune with a bad seq", []string{"prune", "hits", "--before-seq", "0"}, exitUsage, "INVALID_ARGUMENT", "above 0"},
		{"unknown mode", []string{"schemas", "create", "x", "--mode", "queue"}, exitError, "INVALID_ARGUMENT", "strict, kv, or log"},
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
}

func TestLogBatch(t *testing.T) {
	x, _ := logCLI(t)
	x("", "schemas", "create", "notes", "--json", `{"fields":{"title":{"type":"string"}}}`)

	out := items(t, x(`{"op":"put","uri":"notes/n-1","data":{"title":"a"}}
{"op":"append","uri":"hits","data":{"path":"/a","event_id":"k-1"}}
{"op":"append","uri":"xdb:///hits","data":{"path":"/b","seq":9,"_ts":"2001-01-01T00:00:00Z"}}
{"op":"append","uri":"hits","data":{"path":"/c","event_id":"k-1"}}`, "batch", "-"))
	require.Len(t, out, 4)

	first := out[1].(map[string]any)
	saved := decode(t, x("", "get", "hits/1"))
	assert.Equal(t, map[string]any{
		"op":  "append",
		"uri": "xdb:///hits/1",
		"seq": float64(1),
		"ts":  saved["_ts"],
	}, first)
	assert.Equal(t, "xdb:///hits/2", out[2].(map[string]any)["uri"], "the store stamps seq and _ts")
	assert.Equal(t, first, out[3], "a repeated key returns the stored record")

	table := x(`{"op":"append","uri":"hits","data":{"path":"/d"}}
{"op":"put","uri":"notes/n-1","data":{"title":"b"}}
{"op":"delete","uri":"notes/n-1"}`, "batch", "-", "-o", "table")
	assert.Regexp(t, `^OP\s+URI\s+VERSION/SEQ\n`, table)
	assert.Regexp(t, `(?m)^append\s+xdb:///hits/3\s+3$`, table)
	assert.Regexp(t, `(?m)^put\s+xdb:///notes/n-1\s+2$`, table)
	assert.Regexp(t, `(?m)^delete\s+xdb:///notes/n-1\s*$`, table)
}

func TestLogBatchErrors(t *testing.T) {
	x, raw := logCLI(t)
	x("", "schemas", "create", "notes", "--json", `{"fields":{"title":{"type":"string"}}}`)
	file := filepath.Join(t.TempDir(), "ops.ndjson")

	const good = `{"op":"append","uri":"hits","data":{"path":"/a"}}` + "\n"
	cases := []struct {
		name string
		line string
		code string
		want string
	}{
		{"without data", `{"op":"append","uri":"hits"}`, "INVALID_ARGUMENT", "needs data"},
		{"with src", `{"op":"append","src":"hits","data":{"path":"/a"}}`, "INVALID_ARGUMENT", "src"},
		{"with dst", `{"op":"append","uri":"hits","dst":"x","data":{"path":"/a"}}`, "INVALID_ARGUMENT", "dst"},
		{"with if_version", `{"op":"append","uri":"hits","if_version":1,"data":{"path":"/a"}}`, "INVALID_ARGUMENT", "if_version"},
		{"to a record", `{"op":"append","uri":"hits/1","data":{"path":"/a"}}`, "INVALID_ARGUMENT", "schema URI"},
		{"to a strict schema", `{"op":"append","uri":"notes","data":{"title":"a"}}`, "SCHEMA_VIOLATION", "line 2"},
		{"to a missing schema", `{"op":"append","uri":"nope","data":{"path":"/a"}}`, "NOT_FOUND", "nope"},
		{"a bad kind", `{"op":"append","uri":"hits","data":{"path":1}}`, "INVALID_ARGUMENT", "path"},
		{"a missing field", `{"op":"append","uri":"hits","data":{}}`, "SCHEMA_VIOLATION", "op 2 (append)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(file, []byte(good+tc.line), 0o600))
			got := cliErr(t, raw("batch", "--file", file))
			assert.Equal(t, tc.code, got["code"])
			assert.Contains(t, got["message"], tc.want)
			assert.Empty(t, items(t, x("", "ls", "hits")), "a failed batch leaves no records")
		})
	}
}

func TestLogDescribe(t *testing.T) {
	keys := ok(t, nil, "", "describe", "schema")
	for _, want := range []string{"indexes", "partition.interval", "idempotency_key", `\"log\"`} {
		assert.Contains(t, keys, want)
	}
	assert.Contains(t, ok(t, nil, "", "describe", "append"), "--stdin")
	assert.Contains(t, ok(t, nil, "", "describe", "prune"), "--before-seq")
	assert.Contains(t, ok(t, nil, "", "describe", "watch"), "--include-logs")
	assert.Contains(t, ok(t, nil, "", "describe", "batch", "-o", "table"), `{"op":"append","uri":"events"`)
}
