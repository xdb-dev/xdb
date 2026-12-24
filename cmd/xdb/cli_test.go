package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

type result struct {
	code   int
	stdout string
	stderr string
}

// run executes the CLI against drv with stdin and returns the exit code and
// both output streams.
func run(t *testing.T, drv xdb.Driver, stdin string, args ...string) result {
	t.Helper()

	var stdout, stderr bytes.Buffer
	code := Run(
		context.Background(),
		args,
		strings.NewReader(stdin),
		&stdout,
		&stderr,
		drv,
	)
	return result{
		code:   code,
		stdout: stdout.String(),
		stderr: stderr.String(),
	}
}

// ok runs the CLI and requires a zero exit code.
func ok(t *testing.T, drv xdb.Driver, stdin string, args ...string) string {
	t.Helper()

	res := run(t, drv, stdin, args...)
	require.Equal(t, 0, res.code, "xdb %s\nstderr: %s", strings.Join(args, " "), res.stderr)
	return res.stdout
}

// decode unmarshals out as one JSON value.
func decode(t *testing.T, out string) map[string]any {
	t.Helper()

	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &m), "output: %s", out)
	return m
}

// cliErr decodes the JSON error on stderr.
func cliErr(t *testing.T, res result) map[string]any {
	t.Helper()

	require.NotEqual(t, 0, res.code)
	return decode(t, strings.TrimSpace(res.stderr))
}

// items returns the "items" array of a JSON list output.
func items(t *testing.T, out string) []any {
	t.Helper()

	m := decode(t, out)
	list, isList := m["items"].([]any)
	require.True(t, isList, "output has no items: %s", out)
	return list
}

const postsSchema = `{
  "fields": {
    "title":  {"type": "string", "required": true},
    "status": {"type": "string", "default": "draft"},
    "views":  {"type": "int"},
    "score":  {"type": "float"},
    "draft":  {"type": "bool"},
    "body":   {"type": "bytes"},
    "posted": {"type": "time"},
    "meta":   {"type": "json"}
  },
  "edges": {
    "author": {"target": "users", "cardinality": "single"},
    "tags":   {"target": "tags"},
    "next":   {"target": "posts"}
  }
}`

// setup returns a fake driver with the posts, users, and tags schemas and a
// KV prefs schema.
func setup(t *testing.T) *fakeDriver {
	t.Helper()

	drv := newFakeDriver()
	ok(t, drv, "", "schemas", "create", "posts", "--json", postsSchema)
	ok(t, drv, "", "schemas", "create", "users", "--json", `{"fields":{"name":{"type":"string"}}}`)
	ok(t, drv, "", "schemas", "create", "tags", "--json", `{"fields":{"label":{"type":"string"}}}`)
	ok(t, drv, "", "schemas", "create", "prefs", "--mode", "kv")
	return drv
}

func TestUsage(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		{
			name:     "no args",
			args:     nil,
			wantCode: 2,
			wantErr:  "Usage: xdb",
		},
		{
			name:     "help",
			args:     []string{"help"},
			wantCode: 0,
			wantOut:  "Usage: xdb",
		},
		{
			name:     "help flag",
			args:     []string{"--help"},
			wantCode: 0,
			wantOut:  "Usage: xdb",
		},
		{
			name:     "command help",
			args:     []string{"get", "--help"},
			wantCode: 0,
			wantOut:  "-expand",
		},
		{
			name:     "unknown command",
			args:     []string{"frobnicate"},
			wantCode: 2,
			wantErr:  `"code":"INVALID_ARGUMENT"`,
		},
		{
			name:     "unknown group command",
			args:     []string{"schemas", "frob"},
			wantCode: 2,
			wantErr:  `unknown command \"schemas frob\"`,
		},
		{
			name:     "unknown flag",
			args:     []string{"get", "posts/p-1", "--nope"},
			wantCode: 2,
			wantErr:  "flag provided but not defined",
		},
		{
			name:     "missing argument",
			args:     []string{"get"},
			wantCode: 2,
			wantErr:  "usage: xdb get",
		},
		{
			name:     "extra argument",
			args:     []string{"rm", "posts/p-1", "posts/p-2"},
			wantCode: 2,
			wantErr:  "usage: xdb rm",
		},
		{
			name:     "bad output format",
			args:     []string{"-o", "yaml", "namespaces", "ls"},
			wantCode: 2,
			wantErr:  "output format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, newFakeDriver(), "", tt.args...)
			assert.Equal(t, tt.wantCode, res.code, "stderr: %s", res.stderr)
			assert.Contains(t, res.stdout, tt.wantOut)
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}
}

func TestSchemas(t *testing.T) {
	drv := setup(t)

	got := decode(t, ok(t, drv, "", "schemas", "get", "posts"))
	assert.Equal(t, "posts", got["name"])
	assert.Equal(t, "strict", got["mode"])

	prefs := decode(t, ok(t, drv, "", "schemas", "get", "xdb:///prefs"))
	assert.Equal(t, "kv", prefs["mode"])

	list := items(t, ok(t, drv, "", "schemas", "ls"))
	require.Len(t, list, 4)
	assert.Equal(t, "posts", list[0].(map[string]any)["name"])

	dup := cliErr(t, run(t, drv, "", "schemas", "create", "posts", "--mode", "kv"))
	assert.Equal(t, "ALREADY_EXISTS", dup["code"])

	ok(t, drv, "", "schemas", "create", "xdb://billing/invoices", "--json", `{"fields":{"total":{"type":"int"}}}`)
	billing := items(t, ok(t, drv, "", "schemas", "ls", "billing"))
	require.Len(t, billing, 1)
	assert.Equal(t, "billing/invoices", billing[0].(map[string]any)["name"])

	nss := items(t, ok(t, drv, "", "namespaces", "ls"))
	assert.Equal(t, []any{"", "billing"}, nss)

	removed := decode(t, ok(t, drv, "", "schemas", "rm", "tags"))
	assert.Equal(t, true, removed["deleted"])

	missing := cliErr(t, run(t, drv, "", "schemas", "get", "tags"))
	assert.Equal(t, "NOT_FOUND", missing["code"])
}

func TestSchemasCreatePayload(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode string
		wantMode string
	}{
		{
			name:     "name from URI",
			args:     []string{"schemas", "create", "notes", "--json", `{"fields":{"text":{"type":"string"}}}`},
			wantMode: "strict",
		},
		{
			name:     "mode flag overrides payload",
			args:     []string{"schemas", "create", "notes", "--mode", "kv", "--json", `{"mode":"strict"}`},
			wantMode: "kv",
		},
		{
			name:     "matching name",
			args:     []string{"schemas", "create", "notes", "--json", `{"name":"notes"}`},
			wantMode: "strict",
		},
		{
			name:     "name mismatch",
			args:     []string{"schemas", "create", "notes", "--json", `{"name":"other"}`},
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:     "bad mode",
			args:     []string{"schemas", "create", "notes", "--mode", "loose"},
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:     "kv mode rejects fields",
			args:     []string{"schemas", "create", "notes", "--mode", "kv", "--json", `{"fields":{"x":{"type":"string"}}}`},
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:     "bad field type",
			args:     []string{"schemas", "create", "notes", "--json", `{"fields":{"x":{"type":"uuid"}}}`},
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:     "record URI",
			args:     []string{"schemas", "create", "notes/n-1"},
			wantCode: "INVALID_ARGUMENT",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drv := newFakeDriver()
			res := run(t, drv, "", tt.args...)

			if tt.wantCode != "" {
				assert.Equal(t, tt.wantCode, cliErr(t, res)["code"])
				return
			}

			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, tt.wantMode, decode(t, res.stdout)["mode"])
		})
	}
}

func TestRecordLifecycle(t *testing.T) {
	drv := setup(t)

	put := decode(t, ok(t, drv, "", "put", "posts/p-1", "--json", `{
		"title": "First principles",
		"views": 10,
		"score": 4.5,
		"draft": false,
		"body": "aGVsbG8=",
		"posted": "2026-12-22T09:00:00Z",
		"meta": {"a": [1, 2]},
		"author": "u-1"
	}`))
	assert.Equal(t, "xdb:///posts/p-1", put["_uri"])
	assert.Equal(t, float64(1), put["_version"])
	assert.Equal(t, "draft", put["status"], "default applied")
	assert.Equal(t, float64(10), put["views"])
	assert.Equal(t, 4.5, put["score"])
	assert.Equal(t, false, put["draft"])
	assert.Equal(t, "aGVsbG8=", put["body"])
	assert.Equal(t, "2026-12-22T09:00:00Z", put["posted"])
	assert.Equal(t, map[string]any{"a": []any{float64(1), float64(2)}}, put["meta"])
	assert.Equal(t, "u-1", put["author"])

	got := decode(t, ok(t, drv, "", "get", "xdb:///posts/p-1"))
	assert.Equal(t, put, got)

	patched := decode(t, ok(t, drv, "", "patch", "posts/p-1", "--if-version", "1", "--json", `{"status":"published"}`))
	assert.Equal(t, float64(2), patched["_version"])
	assert.Equal(t, "published", patched["status"])
	assert.Equal(t, "First principles", patched["title"])

	conflict := cliErr(t, run(t, drv, "", "patch", "posts/p-1", "--if-version", "1", "--json", `{"status":"x"}`))
	assert.Equal(t, "CONFLICT", conflict["code"])
	assert.Equal(t, "xdb:///posts/p-1", conflict["uri"])

	field := decode(t, ok(t, drv, "", "get", "posts/p-1#status"))
	assert.Equal(t, "xdb:///posts/p-1#status", field["uri"])
	assert.Equal(t, "string", field["kind"])
	assert.Equal(t, "published", field["value"])

	ok(t, drv, "", "rm", "posts/p-1#views")
	gone := cliErr(t, run(t, drv, "", "get", "posts/p-1#views"))
	assert.Equal(t, "NOT_FOUND", gone["code"])

	removed := decode(t, ok(t, drv, "", "rm", "posts/p-1", "--if-version", "3"))
	assert.Equal(t, map[string]any{"uri": "xdb:///posts/p-1", "deleted": true}, removed)

	missing := cliErr(t, run(t, drv, "", "get", "posts/p-1"))
	assert.Equal(t, "NOT_FOUND", missing["code"])
	assert.Equal(t, "xdb:///posts/p-1", missing["uri"])
}

func TestRoundTripGetPut(t *testing.T) {
	drv := setup(t)

	ok(t, drv, "", "put", "posts/p-1", "--json", `{"title":"A","views":3}`)
	got := ok(t, drv, "", "get", "posts/p-1")

	again := decode(t, ok(t, drv, got, "put", "posts/p-1", "-"))
	assert.Equal(t, float64(2), again["_version"])
	assert.Equal(t, "A", again["title"])
	assert.Equal(t, float64(3), again["views"])
}

func TestWriteValidation(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode string
		wantMsg  string
	}{
		{
			name:     "wrong kind",
			args:     []string{"put", "posts/p-1", "--json", `{"title":"A","views":"many"}`},
			wantCode: "INVALID_ARGUMENT",
			wantMsg:  `field \"views\"`,
		},
		{
			name:     "fraction for int",
			args:     []string{"put", "posts/p-1", "--json", `{"title":"A","views":1.5}`},
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:     "bad time",
			args:     []string{"put", "posts/p-1", "--json", `{"title":"A","posted":"yesterday"}`},
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:     "missing required",
			args:     []string{"put", "posts/p-1", "--json", `{"views":1}`},
			wantCode: "SCHEMA_VIOLATION",
		},
		{
			name:     "undeclared on strict",
			args:     []string{"put", "posts/p-1", "--json", `{"title":"A","color":"red"}`},
			wantCode: "SCHEMA_VIOLATION",
		},
		{
			name:     "not an object",
			args:     []string{"put", "posts/p-1", "--json", `[1,2]`},
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:     "malformed JSON",
			args:     []string{"put", "posts/p-1", "--json", `{"title":`},
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:     "schema URI",
			args:     []string{"put", "posts", "--json", `{"title":"A"}`},
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:     "bad if-version",
			args:     []string{"put", "posts/p-1", "--if-version", "x", "--json", `{}`},
			wantCode: "INVALID_ARGUMENT",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, setup(t), "", tt.args...)
			got := cliErr(t, res)
			assert.Equal(t, tt.wantCode, got["code"], res.stderr)
			assert.Contains(t, res.stderr, tt.wantMsg)
		})
	}
}

func TestKVSchemaInference(t *testing.T) {
	drv := setup(t)

	out := decode(t, ok(t, drv, "", "patch", "prefs/u-1", "--json", `{
		"theme": "dark",
		"editor.tab_size": 2,
		"editor.zoom": 1.25,
		"editor.word_wrap": true,
		"layout": {"left": ["files"]}
	}`))
	assert.Equal(t, "dark", out["theme"])
	assert.Equal(t, float64(2), out["editor.tab_size"])
	assert.Equal(t, 1.25, out["editor.zoom"])
	assert.Equal(t, true, out["editor.word_wrap"])
	assert.Equal(t, map[string]any{"left": []any{"files"}}, out["layout"])

	size := decode(t, ok(t, drv, "", "get", "prefs/u-1#editor.tab_size"))
	assert.Equal(t, "int", size["kind"])

	zoom := decode(t, ok(t, drv, "", "get", "prefs/u-1#editor.zoom"))
	assert.Equal(t, "float", zoom["kind"])

	layout := decode(t, ok(t, drv, "", "get", "prefs/u-1#layout"))
	assert.Equal(t, "json", layout["kind"])

	unset := decode(t, ok(t, drv, "", "patch", "prefs/u-1", "--json", `{"theme":null}`))
	assert.NotContains(t, unset, "theme")
}

func TestPayloadSources(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "post.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"title":"From file"}`), 0o600))

	tests := []struct {
		name      string
		stdin     string
		args      []string
		wantTitle string
		wantErr   string
	}{
		{
			name:      "json flag",
			args:      []string{"put", "posts/p-1", "--json", `{"title":"From flag"}`},
			wantTitle: "From flag",
		},
		{
			name:      "file flag",
			args:      []string{"put", "posts/p-1", "--file", file},
			wantTitle: "From file",
		},
		{
			name:      "stdin token",
			stdin:     `{"title":"From stdin"}`,
			args:      []string{"put", "posts/p-1", "-"},
			wantTitle: "From stdin",
		},
		{
			name:      "stdin token before flags",
			stdin:     `{"title":"From stdin"}`,
			args:      []string{"put", "-", "posts/p-1"},
			wantTitle: "From stdin",
		},
		{
			name:      "file dash",
			stdin:     `{"title":"From stdin"}`,
			args:      []string{"put", "posts/p-1", "--file", "-"},
			wantTitle: "From stdin",
		},
		{
			name:    "no payload",
			args:    []string{"put", "posts/p-1"},
			wantErr: "needs a JSON payload",
		},
		{
			name:    "two payloads",
			args:    []string{"put", "posts/p-1", "--json", `{}`, "-"},
			wantErr: "only one of",
		},
		{
			name:    "missing file",
			args:    []string{"put", "posts/p-1", "--file", filepath.Join(dir, "nope.json")},
			wantErr: "nope.json",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, setup(t), tt.stdin, tt.args...)
			if tt.wantErr != "" {
				assert.NotEqual(t, 0, res.code)
				assert.Contains(t, res.stderr, tt.wantErr)
				return
			}

			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, tt.wantTitle, decode(t, res.stdout)["title"])
		})
	}
}

func TestList(t *testing.T) {
	drv := setup(t)
	for _, rec := range []string{
		`{"title":"Alpha","status":"published","views":5}`,
		`{"title":"Beta","status":"draft","views":50}`,
		`{"title":"Gamma","status":"published","views":500}`,
	} {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(rec), &m))
		id := "posts/" + strings.ToLower(m["title"].(string))
		ok(t, drv, "", "put", id, "--json", rec)
	}

	tests := []struct {
		name       string
		args       []string
		wantTitles []string
		wantTotal  float64
		wantNext   float64
	}{
		{
			name:       "all",
			args:       []string{"ls", "posts"},
			wantTitles: []string{"Alpha", "Beta", "Gamma"},
			wantTotal:  3,
		},
		{
			name:       "filter",
			args:       []string{"ls", "posts", "--filter", `{"status":"published","views":{"gte":100}}`},
			wantTitles: []string{"Gamma"},
			wantTotal:  1,
		},
		{
			name:       "limit and offset",
			args:       []string{"ls", "xdb:///posts", "--limit", "1", "--offset", "1"},
			wantTitles: []string{"Beta"},
			wantTotal:  3,
			wantNext:   2,
		},
		{
			name:       "order passes through",
			args:       []string{"ls", "posts", "--order", "-views,title", "--limit", "5"},
			wantTitles: []string{"Alpha", "Beta", "Gamma"},
			wantTotal:  3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := decode(t, ok(t, drv, "", tt.args...))
			list := out["items"].([]any)

			var titles []string
			for _, item := range list {
				titles = append(titles, item.(map[string]any)["title"].(string))
			}
			assert.Equal(t, tt.wantTitles, titles)
			assert.Equal(t, tt.wantTotal, out["total"])
			assert.Equal(t, tt.wantNext, out["next_offset"])
		})
	}
}

func TestListAfter(t *testing.T) {
	drv := setup(t)
	for _, id := range []string{"a", "b", "c"} {
		ok(t, drv, "", "put", "posts/"+id, "--json", `{"title":"T"}`)
	}

	first := decode(t, ok(t, drv, "", "ls", "posts", "--limit", "2"))
	require.Equal(t, "b", first["next_cursor"])

	last := decode(t, ok(t, drv, "", "ls", "posts", "--limit", "2", "--after", "b"))
	assert.Len(t, last["items"], 1)
	assert.NotContains(t, last, "next_cursor")

	both := cliErr(t, run(t, drv, "", "ls", "posts", "--after", "b", "--offset", "1"))
	assert.Equal(t, "INVALID_ARGUMENT", both["code"])

	noSchema := run(t, drv, "", "ls", "--after", "b")
	assert.Equal(t, 2, noSchema.code)
	assert.Contains(t, noSchema.stderr, "need a schema URI")
}

func TestScan(t *testing.T) {
	const n = 300

	drv := setup(t)
	var batch strings.Builder
	for i := range n {
		fmt.Fprintf(&batch, `{"op":"put","uri":"posts/p-%03d","data":{"title":"T <b>","views":%d}}`+"\n", i, i)
	}
	ok(t, drv, batch.String(), "batch", "-")

	lines := func(out string) []string {
		return strings.Split(strings.TrimSpace(out), "\n")
	}

	t.Run("ndjson by default", func(t *testing.T) {
		got := lines(ok(t, drv, "", "scan", "posts"))
		require.Len(t, got, n)
		assert.Equal(t, "xdb:///posts/p-299", decode(t, got[n-1])["_uri"])
	})

	t.Run("filter, after, and limit", func(t *testing.T) {
		got := lines(ok(t, drv, "", "scan", "--uri", "posts",
			"--filter", `{"views":{"gte":5}}`, "--after", "p-010", "--limit", "2", "-o", "ndjson"))
		require.Len(t, got, 2)
		assert.Equal(t, "xdb:///posts/p-011", decode(t, got[0])["_uri"])
	})

	t.Run("json", func(t *testing.T) {
		out := ok(t, drv, "", "scan", "posts", "-o", "json")
		assert.Len(t, items(t, out), n)

		// A short scan prints the same items as ls.
		scan := ok(t, drv, "", "scan", "posts", "--limit", "2", "-o", "json")
		list := ok(t, drv, "", "ls", "posts", "--limit", "2", "-o", "json")
		assert.Equal(t, items(t, list), items(t, scan))
		assert.True(t, strings.HasPrefix(list, strings.TrimSuffix(scan, "\n}\n")), "layout differs from ls:\n%s", scan)
	})

	t.Run("empty", func(t *testing.T) {
		assert.Empty(t, ok(t, drv, "", "scan", "users"))
		assert.JSONEq(t, `{"items":[]}`, ok(t, drv, "", "scan", "users", "-o", "json"))
	})

	t.Run("table", func(t *testing.T) {
		got := lines(ok(t, drv, "", "scan", "posts", "-o", "table"))
		assert.Contains(t, got[0], "ID")
		assert.Contains(t, got[len(got)-1], "p-299")
	})

	t.Run("errors", func(t *testing.T) {
		missing := run(t, drv, "", "scan")
		assert.Equal(t, 2, missing.code)

		for _, format := range []string{"json", "ndjson", "table"} {
			bad := run(t, drv, "", "scan", "posts", "--filter", `{`, "-o", format)
			assert.Equal(t, "INVALID_ARGUMENT", cliErr(t, bad)["code"])
			assert.Empty(t, bad.stdout)
		}
	})
}

func TestListDispatch(t *testing.T) {
	drv := setup(t)
	ok(t, drv, "", "schemas", "create", "xdb://billing/invoices", "--mode", "kv")

	nss := items(t, ok(t, drv, "", "ls"))
	assert.Equal(t, []any{"", "billing"}, nss)

	schemas := items(t, ok(t, drv, "", "ls", "xdb://billing"))
	require.Len(t, schemas, 1)
	assert.Equal(t, "billing/invoices", schemas[0].(map[string]any)["name"])

	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "record URI",
			args:    []string{"ls", "posts/p-1"},
			wantErr: "xdb get",
		},
		{
			name:    "filter on namespaces",
			args:    []string{"ls", "--filter", `{"a":1}`},
			wantErr: "need a schema URI",
		},
		{
			name:    "bad filter",
			args:    []string{"ls", "posts", "--filter", `{"views":{"near":1}}`},
			wantErr: "INVALID_ARGUMENT",
		},
		{
			name:    "negative offset",
			args:    []string{"ls", "posts", "--offset", "-1"},
			wantErr: "negative",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, drv, "", tt.args...)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}
}

func TestOutputFormats(t *testing.T) {
	drv := setup(t)
	ok(t, drv, "", "put", "posts/p-1", "--json", `{"title":"Alpha","views":5}`)
	ok(t, drv, "", "put", "posts/p-2", "--json", `{"title":"Beta"}`)

	ndjson := ok(t, drv, "", "ls", "posts", "-o", "ndjson")
	lines := strings.Split(strings.TrimSpace(ndjson), "\n")
	require.Len(t, lines, 2)
	assert.Equal(t, "Alpha", decode(t, lines[0])["title"])
	assert.Equal(t, "Beta", decode(t, lines[1])["title"])

	table := ok(t, drv, "", "--output", "table", "ls", "posts")
	assert.Contains(t, table, "ID")
	assert.Contains(t, table, "VERSION")
	assert.Contains(t, table, "title")
	assert.Contains(t, table, "p-1")
	assert.Contains(t, table, "Alpha")

	single := ok(t, drv, "", "get", "posts/p-1", "-o", "table")
	assert.Contains(t, single, "ATTR")
	assert.Contains(t, single, "views")

	compact := ok(t, drv, "", "get", "posts/p-1", "-o", "ndjson")
	assert.Equal(t, 1, strings.Count(compact, "\n"))

	value := ok(t, drv, "", "get", "posts/p-1#title", "-o", "table")
	assert.Equal(t, "Alpha\n", value)

	schemas := ok(t, drv, "", "schemas", "ls", "-o", "table")
	assert.Contains(t, schemas, "MODE")
	assert.Contains(t, schemas, "prefs")

	nss := ok(t, drv, "", "namespaces", "ls", "-o", "table")
	assert.Contains(t, nss, "(default)")
}

func TestEdges(t *testing.T) {
	drv := setup(t)
	ok(t, drv, "", "put", "posts/p-1", "--json", `{"title":"A"}`)
	ok(t, drv, "", "put", "posts/p-2", "--json", `{"title":"B"}`)
	ok(t, drv, "", "put", "posts/p-3", "--json", `{"title":"C"}`)
	ok(t, drv, "", "put", "tags/go", "--json", `{"label":"Go"}`)

	linked := decode(t, ok(t, drv, "", "link", "posts/p-1", "tags", "tags/go", "--json", `{"by":"ravi","weight":2}`))
	assert.Equal(t, "xdb:///posts/p-1", linked["src"])
	assert.Equal(t, true, linked["linked"])

	ok(t, drv, `{"by":"bot"}`, "link", "posts/p-2", "tags", "tags/go", "-")
	ok(t, drv, "", "link", "posts/p-1", "next", "posts/p-2")
	ok(t, drv, "", "link", "posts/p-2", "next", "posts/p-3")

	out := items(t, ok(t, drv, "", "links", "posts/p-1", "tags"))
	require.Len(t, out, 1)
	l := out[0].(map[string]any)
	assert.Equal(t, "xdb:///tags/go", l["dst"])
	assert.Equal(t, map[string]any{"by": "ravi", "weight": float64(2)}, l["props"])
	assert.NotContains(t, l, "record")

	hydrated := items(t, ok(t, drv, "", "links", "posts/p-1", "tags", "--include-records"))
	rec := hydrated[0].(map[string]any)["record"].(map[string]any)
	assert.Equal(t, "Go", rec["label"])

	in := items(t, ok(t, drv, "", "links", "tags/go", "posts.tags", "--in"))
	require.Len(t, in, 2)
	assert.Equal(t, "xdb:///posts/p-1", in[0].(map[string]any)["src"])

	filtered := items(t, ok(t, drv, "", "links", "tags/go", "posts.tags", "--in", "--filter", `{"title":"B"}`))
	require.Len(t, filtered, 1)

	limited := decode(t, ok(t, drv, "", "links", "tags/go", "posts.tags", "--in", "--limit", "1"))
	assert.Equal(t, float64(2), limited["total"])

	walk := items(t, ok(t, drv, "", "walk", "posts/p-1", "next", "--depth", "4"))
	assert.Equal(t, []any{
		map[string]any{"uri": "xdb:///posts/p-2", "depth": float64(1)},
		map[string]any{"uri": "xdb:///posts/p-3", "depth": float64(2)},
	}, walk)

	shallow := items(t, ok(t, drv, "", "walk", "posts/p-1", "next", "--depth", "1"))
	assert.Len(t, shallow, 1)

	ok(t, drv, "", "unlink", "posts/p-1", "tags", "tags/go")
	assert.Empty(t, items(t, ok(t, drv, "", "links", "posts/p-1", "tags")))

	badIn := run(t, drv, "", "links", "tags/go", "tags", "--in")
	assert.Equal(t, 2, badIn.code)
	assert.Contains(t, badIn.stderr, "schema.edge")

	badTarget := cliErr(t, run(t, drv, "", "link", "posts/p-1", "tags", "users/u-1"))
	assert.Equal(t, "SCHEMA_VIOLATION", badTarget["code"])

	table := ok(t, drv, "", "links", "tags/go", "posts.tags", "--in", "-o", "table")
	assert.Contains(t, table, "SRC")
	assert.Contains(t, table, "by=bot")
}

func TestBatch(t *testing.T) {
	drv := setup(t)
	ok(t, drv, "", "put", "tags/go", "--json", `{"label":"Go"}`)

	stdin := strings.Join([]string{
		`{"op":"put","uri":"xdb:///posts/p-2","data":{"title":"Hi","author":"u-1"}}`,
		``,
		`{"op":"link","uri":"xdb:///posts/p-2","edge":"tags","target":"xdb:///tags/go","props":{"by":"batch"}}`,
		`{"op":"patch","uri":"posts/p-2","data":{"views":7},"if_version":1}`,
		`{"op":"patch","uri":"xdb:///prefs/global","data":{"last_post":"p-2"}}`,
		`{"op":"delete","uri":"xdb:///prefs/global#last_post"}`,
	}, "\n")

	out := items(t, ok(t, drv, stdin, "batch", "-"))
	require.Len(t, out, 5)
	assert.Equal(t, map[string]any{"op": "put", "uri": "xdb:///posts/p-2", "version": float64(1)}, out[0])
	assert.Equal(t, "link", out[1].(map[string]any)["op"])
	assert.Equal(t, float64(2), out[2].(map[string]any)["version"])

	got := decode(t, ok(t, drv, "", "get", "posts/p-2"))
	assert.Equal(t, float64(7), got["views"])

	links := items(t, ok(t, drv, "", "links", "posts/p-2", "tags"))
	assert.Len(t, links, 1)

	file := filepath.Join(t.TempDir(), "ops.ndjson")
	require.NoError(t, os.WriteFile(file, []byte(`{"op":"unlink","uri":"posts/p-2","edge":"tags","target":"tags/go"}`), 0o600))
	ok(t, drv, "", "batch", "--file", file)
	assert.Empty(t, items(t, ok(t, drv, "", "links", "posts/p-2", "tags")))
}

func TestBatchErrors(t *testing.T) {
	tests := []struct {
		name     string
		stdin    string
		wantCode string
		wantMsg  string
	}{
		{
			name:     "rolls back on failure",
			stdin:    `{"op":"put","uri":"posts/p-9","data":{"title":"Kept?"}}` + "\n" + `{"op":"patch","uri":"posts/p-9","data":{"views":1},"if_version":7}`,
			wantCode: "CONFLICT",
			wantMsg:  "op 2 (patch)",
		},
		{
			name:     "unknown op",
			stdin:    `{"op":"upsert","uri":"posts/p-9"}`,
			wantCode: "INVALID_ARGUMENT",
			wantMsg:  "line 1",
		},
		{
			name:     "malformed line",
			stdin:    `{"op":"put","uri":"posts/p-9","data":{"title":"A"}}` + "\n" + `{"op":`,
			wantCode: "INVALID_ARGUMENT",
			wantMsg:  "line 2",
		},
		{
			name:     "put without data",
			stdin:    `{"op":"put","uri":"posts/p-9"}`,
			wantCode: "INVALID_ARGUMENT",
			wantMsg:  "data",
		},
		{
			name:     "link without target",
			stdin:    `{"op":"link","uri":"posts/p-9","edge":"tags"}`,
			wantCode: "INVALID_ARGUMENT",
			wantMsg:  "target",
		},
		{
			name:     "cross namespace",
			stdin:    `{"op":"put","uri":"posts/p-9","data":{"title":"A"}}` + "\n" + `{"op":"patch","uri":"xdb://billing/invoices/i-1","data":{"total":1}}`,
			wantCode: "CROSS_NAMESPACE_TX",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drv := setup(t)
			res := run(t, drv, tt.stdin, "batch", "-")
			got := cliErr(t, res)
			assert.Equal(t, tt.wantCode, got["code"], res.stderr)
			assert.Contains(t, res.stderr, tt.wantMsg)

			missing := cliErr(t, run(t, drv, "", "get", "posts/p-9"))
			assert.Equal(t, "NOT_FOUND", missing["code"], "batch must not leave writes behind")
		})
	}
}

func TestWatch(t *testing.T) {
	drv := setup(t)
	ok(t, drv, "", "put", "posts/p-1", "--json", `{"title":"A"}`)
	ok(t, drv, "", "patch", "posts/p-1", "--json", `{"status":"published"}`)

	out := ok(t, drv, "", "watch", "posts")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2)

	first := decode(t, lines[0])
	assert.Equal(t, "1", first["cursor"])
	assert.Equal(t, "put", first["op"])
	assert.Equal(t, "xdb:///posts/p-1", first["uri"])

	since := ok(t, drv, "", "watch", "posts", "--since", "1", "-o", "table")
	lines = strings.Split(strings.TrimSpace(since), "\n")
	require.Len(t, lines, 1)
	assert.Equal(t, "patch", decode(t, lines[0])["op"])

	ok(t, drv, "", "put", "posts/p-2", "--json", `{"title":"B"}`)
	filtered := ok(t, drv, "", "watch", "posts", "--filter", `{"id":"p-2"}`)
	lines = strings.Split(strings.TrimSpace(filtered), "\n")
	require.Len(t, lines, 1)
	assert.Equal(t, "xdb:///posts/p-2", decode(t, lines[0])["uri"])

	assert.False(t, drv.watched.IncludeLogs)
	ok(t, drv, "", "watch", "--include-logs")
	assert.True(t, drv.watched.IncludeLogs)

	unknown := cliErr(t, run(t, drv, "", "watch", "posts", "--filter", `{"nope":1}`))
	assert.Equal(t, "INVALID_ARGUMENT", unknown["code"])

	bad := cliErr(t, run(t, drv, "", "watch", "posts/p-1#title"))
	assert.Equal(t, "INVALID_ARGUMENT", bad["code"])
}

func TestDescribe(t *testing.T) {
	drv := setup(t)

	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "overview",
			args: []string{"describe"},
			want: []string{"commands", "types", "filters", "errors"},
		},
		{
			name: "commands",
			args: []string{"describe", "commands"},
			want: []string{"schema diff", "schemas create", "links", "batch", "scan"},
		},
		{
			name: "scan",
			args: []string{"describe", "scan"},
			want: []string{"--after", "--filter", "--limit", "--order"},
		},
		{
			name: "watch",
			args: []string{"describe", "watch"},
			want: []string{"--filter", "--since"},
		},
		{
			name: "filter commands",
			args: []string{"describe"},
			want: []string{"--filter in ls, scan, count, agg, links, and watch"},
		},
		{
			name: "one command",
			args: []string{"describe", "links"},
			want: []string{"include-records", "--in"},
		},
		{
			name: "group command",
			args: []string{"describe", "schema", "apply"},
			want: []string{"allow-destructive", "dry-run"},
		},
		{
			name: "types",
			args: []string{"describe", "types"},
			want: []string{"string", "TEXT (RFC3339Nano)", "json"},
		},
		{
			name: "filters",
			args: []string{"describe", "filters"},
			want: []string{"starts_with", "$or", "is_null"},
		},
		{
			name: "errors",
			args: []string{"describe", "errors"},
			want: []string{"NOT_FOUND", "DESTRUCTIVE_MIGRATION", "exit"},
		},
		{
			name: "live schema",
			args: []string{"describe", "--uri", "posts"},
			want: []string{`"title"`, `"required": true`},
		},
		{
			name: "table",
			args: []string{"describe", "commands", "-o", "table"},
			want: []string{"COMMAND", "walk"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := ok(t, drv, "", tt.args...)
			for _, want := range tt.want {
				assert.Contains(t, out, want)
			}
		})
	}

	unknown := run(t, drv, "", "describe", "nothing")
	assert.Equal(t, 2, unknown.code)
	assert.Contains(t, unknown.stderr, "unknown topic")
}

func writeSchemas(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	return dir
}

func TestSchemaDiffApply(t *testing.T) {
	drv := newFakeDriver()
	dir := writeSchemas(t, map[string]string{
		"users.json": `{"name":"users","fields":{"name":{"type":"string"}}}`,
		"posts.json": `{"name":"posts","fields":{"title":{"type":"string"}},"edges":{"author":{"target":"users","cardinality":"single"}}}`,
		"notes.txt":  `ignored`,
	})

	diff := decode(t, ok(t, drv, "", "schema", "diff", "--dir", dir))
	changes := diff["changes"].([]any)
	require.Len(t, changes, 2)
	assert.Equal(t, "create_schema", changes[0].(map[string]any)["kind"])
	assert.Equal(t, false, diff["destructive"])

	out := filepath.Join(t.TempDir(), "migrations")
	named := decode(t, ok(t, drv, "", "schema", "diff", "--dir", dir, "--name", "init", "--out", out))
	file, _ := named["file"].(string)
	require.NotEmpty(t, file)
	assert.True(t, strings.HasSuffix(file, "_init.sql"), file)
	body, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Contains(t, string(body), "create_schema")

	badName := run(t, drv, "", "schema", "diff", "--dir", dir, "--name", "Bad Name!")
	assert.Equal(t, 2, badName.code)

	dry := decode(t, ok(t, drv, "", "schema", "apply", "--dir", dir, "--dry-run"))
	assert.Equal(t, false, dry["applied"])
	assert.Empty(t, items(t, ok(t, drv, "", "schemas", "ls")))

	applied := decode(t, ok(t, drv, "", "schema", "apply", "--dir", dir))
	assert.Equal(t, true, applied["applied"])
	assert.Len(t, items(t, ok(t, drv, "", "schemas", "ls")), 2)

	again := decode(t, ok(t, drv, "", "schema", "diff", "--dir", dir))
	assert.Empty(t, again["changes"])

	dropped := writeSchemas(t, map[string]string{
		"users.json": `{"name":"users","fields":{"name":{"type":"string"}}}`,
	})
	refused := cliErr(t, run(t, drv, "", "schema", "apply", "--dir", dropped))
	assert.Equal(t, "DESTRUCTIVE_MIGRATION", refused["code"])
	assert.Contains(t, refused["hint"], "--allow-destructive")

	ok(t, drv, "", "schema", "apply", "--dir", dropped, "--allow-destructive")
	assert.Len(t, items(t, ok(t, drv, "", "schemas", "ls")), 1)

	table := ok(t, drv, "", "schema", "diff", "--dir", dir, "-o", "table")
	assert.Contains(t, table, "KIND")
	assert.Contains(t, table, "create_schema")
}

func TestSchemaDirNamespace(t *testing.T) {
	drv := newFakeDriver()
	dir := writeSchemas(t, map[string]string{
		"invoices.json": `{"name":"billing/invoices","fields":{"total":{"type":"int"}}}`,
	})

	ok(t, drv, "", "schema", "apply", "--dir", dir)
	assert.Len(t, items(t, ok(t, drv, "", "schemas", "ls", "billing")), 1)

	plain := writeSchemas(t, map[string]string{
		"invoices.json": `{"name":"invoices","fields":{"total":{"type":"int"}}}`,
		"refunds.json":  `{"name":"refunds","fields":{"total":{"type":"int"}}}`,
	})
	ok(t, drv, "", "schema", "apply", "--dir", plain, "--ns", "billing")
	assert.Len(t, items(t, ok(t, drv, "", "schemas", "ls", "billing")), 2)

	empty := run(t, drv, "", "schema", "diff", "--dir", t.TempDir())
	assert.Equal(t, 2, empty.code)
	assert.Contains(t, empty.stderr, "no schema files")

	broken := writeSchemas(t, map[string]string{"x.json": `{"name":`})
	res := run(t, drv, "", "schema", "diff", "--dir", broken)
	assert.Contains(t, res.stderr, "x.json")
}

func TestStoreTarget(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	tests := []struct {
		name     string
		flag     string
		env      string
		wantKind string
		wantPath string
	}{
		{
			name:     "default",
			wantKind: "sqlite",
			wantPath: filepath.Join(home, ".xdb", "data"),
		},
		{
			name:     "env",
			env:      "/tmp/x.db",
			wantKind: "sqlite",
			wantPath: "/tmp/x.db",
		},
		{
			name:     "flag wins",
			flag:     "./data",
			env:      "/tmp/x.db",
			wantKind: "sqlite",
			wantPath: "./data",
		},
		{
			name:     "postgres",
			flag:     "postgres://u@localhost:5432",
			wantKind: "postgres",
			wantPath: "postgres://u@localhost:5432",
		},
		{
			name:     "postgresql",
			env:      "postgresql://u@localhost/app",
			wantKind: "postgres",
			wantPath: "postgresql://u@localhost/app",
		},
		{
			name:     "remote",
			flag:     "http://localhost:8080",
			wantKind: "remote",
			wantPath: "http://localhost:8080",
		},
		{
			name:     "home tilde",
			flag:     "~/stores/a",
			wantKind: "sqlite",
			wantPath: filepath.Join(home, "stores", "a"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDB_STORE", tt.env)

			kind, path, err := storeTarget(tt.flag)
			require.NoError(t, err)
			assert.Equal(t, tt.wantKind, kind)
			assert.Equal(t, tt.wantPath, path)
		})
	}
}

func TestRemoteStoreUnsupported(t *testing.T) {
	res := run(t, nil, "", "--store", "http://localhost:8080", "namespaces", "ls")
	got := cliErr(t, res)
	assert.Equal(t, "UNSUPPORTED", got["code"])
}

func TestErrorShape(t *testing.T) {
	res := run(t, setup(t), "", "get", "posts/missing")
	require.Equal(t, 1, res.code)
	assert.Empty(t, res.stdout)

	lines := strings.Split(strings.TrimSpace(res.stderr), "\n")
	require.Len(t, lines, 1, "one JSON line on stderr")

	got := decode(t, lines[0])
	assert.Equal(t, "NOT_FOUND", got["code"])
	assert.NotEmpty(t, got["message"])
	assert.Equal(t, "xdb:///posts/missing", got["uri"])

	for key := range got {
		assert.Contains(t, []string{"code", "message", "uri", "hint"}, key)
	}
}

func TestFlagDisambiguation(t *testing.T) {
	drv := newFakeDriver()

	// Schemas with --uri and --ns.
	ok(t, drv, "", "schemas", "create", "--uri", "users", "--json", `{"fields":{"name":{"type":"string","required":true}}}`)
	ok(t, drv, "", "schemas", "create", "--uri", "tags", "--json", `{"fields":{"label":{"type":"string","required":true}}}`)
	ok(t, drv, "", "schemas", "create", "--uri", "posts", "--json", `{"fields":{"title":{"type":"string","required":true},"status":{"type":"string","default":"draft"}},"edges":{"author":{"target":"users","cardinality":"single","required":true},"tags":{"target":"tags"}}}`)
	ok(t, drv, "", "schemas", "create", "--uri", "tasks", "--json", `{"fields":{"title":{"type":"string","required":true}},"edges":{"blocks":{"target":"tasks"}}}`)
	ok(t, drv, "", "schemas", "create", "--uri", "xdb://billing/invoices", "--json", `{"fields":{"total":{"type":"int"}}}`)

	gotSchema := decode(t, ok(t, drv, "", "schemas", "get", "--uri", "posts"))
	assert.Equal(t, "posts", gotSchema["name"])
	assert.Len(t, items(t, ok(t, drv, "", "schemas", "ls", "--ns", "billing")), 1)

	// Records with --uri.
	ok(t, drv, "", "put", "--uri", "users/u-1", "--json", `{"name":"Ravi"}`)
	ok(t, drv, "", "put", "--uri", "tags/go", "--json", `{"label":"Go"}`)
	ok(t, drv, "", "put", "--uri", "posts/p-1", "--json", `{"title":"Hello","author":"u-1"}`)
	ok(t, drv, "", "patch", "--uri", "posts/p-1", "--if-version", "1", "--json", `{"status":"published"}`)

	got := decode(t, ok(t, drv, "", "get", "--uri", "posts/p-1"))
	assert.Equal(t, "published", got["status"])
	assert.Len(t, items(t, ok(t, drv, "", "ls", "--uri", "posts", "--filter", `{"status":"published"}`)), 1)

	// Edges with --src / --edge / --dst and links / walk with --uri / --edge.
	ok(t, drv, "", "link", "--src", "posts/p-1", "--edge", "tags", "--dst", "tags/go", "--json", `{"by":"ravi"}`)
	assert.Len(t, items(t, ok(t, drv, "", "links", "--uri", "posts/p-1", "--edge", "tags")), 1)
	assert.Len(t, items(t, ok(t, drv, "", "links", "--uri", "tags/go", "--edge", "posts.tags", "--in", "--include-records")), 1)
	ok(t, drv, "", "unlink", "--src", "posts/p-1", "--edge", "tags", "--dst", "tags/go")
	assert.Empty(t, items(t, ok(t, drv, "", "links", "--uri", "posts/p-1", "--edge", "tags")))

	ok(t, drv, "", "put", "--uri", "tasks/t-1", "--json", `{"title":"A"}`)
	ok(t, drv, "", "put", "--uri", "tasks/t-2", "--json", `{"title":"B"}`)
	ok(t, drv, "", "link", "--src", "tasks/t-1", "--edge", "blocks", "--dst", "tasks/t-2")
	assert.Len(t, items(t, ok(t, drv, "", "walk", "--uri", "tasks/t-1", "--edge", "blocks", "--depth", "3")), 1)

	ok(t, drv, "", "rm", "--uri", "posts/p-1")
	ok(t, drv, "", "schemas", "rm", "--uri", "xdb://billing/invoices")

	// Mixing flags and positional arguments fails with exit code 2.
	mixed := [][]string{
		{"get", "--uri", "users/u-1", "users/u-1"},
		{"ls", "--uri", "users", "users"},
		{"put", "--uri", "users/u-1", "users/u-1", "--json", `{"name":"X"}`},
		{"rm", "--uri", "users/u-1", "users/u-1"},
		{"schemas", "get", "--uri", "users", "users"},
		{"schemas", "ls", "--ns", "billing", "billing"},
		{"link", "--src", "posts/p-1", "tags", "tags/go"},
		{"unlink", "--src", "posts/p-1", "--edge", "tags"},
		{"links", "--uri", "posts/p-1", "tags"},
		{"walk", "--uri", "tasks/t-1", "blocks"},
	}
	for _, args := range mixed {
		res := run(t, drv, "", args...)
		assert.Equal(t, 2, res.code, "args=%v stderr=%s", args, res.stderr)
	}
}

func TestCLIAgentPolish(t *testing.T) {
	drv := setup(t)

	// 1. describe schema & describe batch topics.
	schemaDoc := ok(t, drv, "", "describe", "schema")
	assert.Contains(t, schemaDoc, "fields.<name>.type")
	assert.Contains(t, schemaDoc, "edges.<name>.cardinality")
	assert.Contains(t, schemaDoc, "renamed_from")

	batchDoc := ok(t, drv, "", "describe", "batch", "-o", "table")
	assert.Contains(t, batchDoc, `"src":"posts/p-1"`)
	assert.Contains(t, batchDoc, `"dst":"tags/go"`)

	// 2. batch link/unlink accepting src/dst (matching --src/--dst).
	ndjson := strings.Join([]string{
		`{"op":"put","uri":"users/u-1","data":{"name":"Ravi"}}`,
		`{"op":"put","uri":"tags/go","data":{"label":"Go"}}`,
		`{"op":"put","uri":"posts/p-1","data":{"title":"Hi","author":"u-1"}}`,
		`{"op":"link","src":"posts/p-1","edge":"tags","dst":"tags/go","props":{"by":"ravi"}}`,
	}, "\n")
	ok(t, drv, ndjson, "batch", "-")

	// 3. links --include-records in table output includes RECORD column.
	tbl := ok(t, drv, "", "links", "--uri", "tags/go", "--edge", "posts.tags", "--in", "--include-records", "-o", "table")
	assert.Contains(t, tbl, "RECORD")
	assert.Contains(t, tbl, "title=Hi")

	// 4. schemas get table output includes DEFAULT column.
	schemaTbl := ok(t, drv, "", "schemas", "get", "--uri", "posts", "-o", "table")
	assert.Contains(t, schemaTbl, "DEFAULT")
	assert.Contains(t, schemaTbl, "draft")
}
