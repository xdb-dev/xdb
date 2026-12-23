package main

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// envSubprocess makes the test binary run as the xdb CLI.
const envSubprocess = "XDB_CLI_SUBPROCESS"

func TestMain(m *testing.M) {
	if os.Getenv(envSubprocess) == "1" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, nil)
		stop()
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// cli returns a command that runs the test binary as xdb with args.
func cli(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()

	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), envSubprocess+"=1")
	return cmd
}

var sqliteSchemas = map[string]string{
	"users.json": `{"name":"users","fields":{"name":{"type":"string","required":true}}}`,
	"tags.json":  `{"name":"tags","fields":{"label":{"type":"string"}}}`,
	"posts.json": `{
		"name": "posts",
		"fields": {
			"title":  {"type": "string", "required": true},
			"status": {"type": "string", "indexed": true, "default": "draft"},
			"views":  {"type": "int"},
			"posted": {"type": "time"}
		},
		"edges": {
			"author": {"target": "users", "cardinality": "single"},
			"tags":   {"target": "tags"},
			"next":   {"target": "posts"}
		}
	}`,
}

func TestSQLiteEndToEnd(t *testing.T) {
	store := filepath.Join(t.TempDir(), "data")
	dir := writeSchemas(t, sqliteSchemas)
	x := func(stdin string, args ...string) string {
		t.Helper()
		return ok(t, nil, stdin, append([]string{"--store", store}, args...)...)
	}
	fail := func(args ...string) map[string]any {
		t.Helper()
		return cliErr(t, run(t, nil, "", append([]string{"--store", store}, args...)...))
	}

	diff := decode(t, x("", "schema", "diff", "--dir", dir, "--name", "init", "--out", filepath.Join(t.TempDir(), "m")))
	assert.Len(t, diff["changes"], 3)
	body, err := os.ReadFile(diff["file"].(string))
	require.NoError(t, err)
	assert.Contains(t, string(body), "CREATE TABLE")

	x("", "schema", "apply", "--dir", dir)
	assert.Len(t, items(t, x("", "schemas", "ls")), 3)
	assert.Empty(t, decode(t, x("", "schema", "diff", "--dir", dir))["changes"])

	x("", "put", "users/u-1", "--json", `{"name":"Ravi"}`)
	put := decode(t, x("", "put", "posts/p-1", "--json", `{"title":"First","views":5,"posted":"2026-12-22T09:00:00Z","author":"u-1"}`))
	assert.Equal(t, float64(1), put["_version"])
	assert.Equal(t, "draft", put["status"])
	assert.Equal(t, "2026-12-22T09:00:00Z", put["posted"])

	patched := decode(t, x("", "patch", "posts/p-1", "--if-version", "1", "--json", `{"status":"published"}`))
	assert.Equal(t, float64(2), patched["_version"])
	assert.Equal(t, "CONFLICT", fail("patch", "posts/p-1", "--if-version", "1", "--json", `{"views":1}`)["code"])
	assert.Equal(t, "SCHEMA_VIOLATION", fail("put", "posts/p-9", "--json", `{"views":1}`)["code"])

	x("", "get", "posts/p-1", "--expand", "author")
	field := decode(t, x("", "get", "posts/p-1#status"))
	assert.Equal(t, "published", field["value"])

	x("", "put", "posts/p-2", "--json", `{"title":"Second","views":50}`)
	x("", "put", "posts/p-3", "--json", `{"title":"Third","views":500}`)
	list := decode(t, x("", "ls", "posts", "--filter", `{"views":{"gte":10}}`, "--order", "-views", "--limit", "1"))
	require.Len(t, list["items"], 1)
	assert.Equal(t, "Third", list["items"].([]any)[0].(map[string]any)["title"])
	assert.Equal(t, float64(2), list["total"])

	x("", "schemas", "create", "prefs", "--mode", "kv")
	x("", "patch", "prefs/u-1", "--json", `{"theme":"dark","editor.tab_size":2}`)
	size := decode(t, x("", "get", "prefs/u-1#editor.tab_size"))
	assert.Equal(t, "int", size["kind"])
	x("", "rm", "prefs/u-1#theme")
	assert.Equal(t, "NOT_FOUND", fail("get", "prefs/u-1#theme")["code"])

	x("", "put", "tags/go", "--json", `{"label":"Go"}`)
	x(`{"by":"ravi"}`, "link", "posts/p-1", "tags", "tags/go", "-")
	x("", "link", "posts/p-1", "next", "posts/p-2")
	x("", "link", "posts/p-2", "next", "posts/p-3")

	out := items(t, x("", "links", "posts/p-1", "tags", "--include-records"))
	require.Len(t, out, 1)
	assert.Equal(t, map[string]any{"by": "ravi"}, out[0].(map[string]any)["props"])
	assert.Len(t, items(t, x("", "links", "tags/go", "posts.tags", "--in")), 1)
	assert.Len(t, items(t, x("", "walk", "posts/p-1", "next", "--depth", "4")), 2)

	batch := strings.Join([]string{
		`{"op":"put","uri":"posts/p-4","data":{"title":"Batched"}}`,
		`{"op":"link","uri":"posts/p-4","edge":"tags","target":"tags/go"}`,
		`{"op":"unlink","uri":"posts/p-1","edge":"tags","target":"tags/go"}`,
	}, "\n")
	assert.Len(t, items(t, x(batch, "batch", "-")), 3)
	assert.Len(t, items(t, x("", "links", "tags/go", "posts.tags", "--in")), 1)

	rollback := `{"op":"put","uri":"posts/p-5","data":{"title":"Lost"}}` + "\n" + `{"op":"patch","uri":"posts/p-5","data":{"views":1},"if_version":9}`
	assert.Equal(t, "CONFLICT", cliErr(t, run(t, nil, rollback, "--store", store, "batch", "-"))["code"])
	assert.Equal(t, "NOT_FOUND", fail("get", "posts/p-5")["code"])

	x("", "rm", "posts/p-3")
	assert.Equal(t, "NOT_FOUND", fail("get", "posts/p-3")["code"])

	assert.Contains(t, items(t, x("", "ls")), "")
}

func TestSQLiteEnvStore(t *testing.T) {
	store := filepath.Join(t.TempDir(), "env-data")
	t.Setenv(envStore, store)

	ok(t, nil, "", "schemas", "create", "notes", "--mode", "kv")
	ok(t, nil, "", "patch", "notes/n-1", "--json", `{"text":"hi"}`)

	_, err := os.Stat(store)
	assert.NoError(t, err, "XDB_STORE selects the store directory")
}

// TestSQLiteWatchMultiProcess runs xdb watch and xdb patch as separate
// processes on one SQLite store.
func TestSQLiteWatchMultiProcess(t *testing.T) {
	if testing.Short() {
		t.Skip("starts subprocesses")
	}

	store := filepath.Join(t.TempDir(), "data")
	ok(t, nil, "", "--store", store, "schemas", "create", "posts", "--json", `{"fields":{"status":{"type":"string"}}}`)
	ok(t, nil, "", "--store", store, "put", "posts/p-1", "--json", `{"status":"draft"}`)

	watch := cli(t, "--store", store, "watch", "posts")
	stdout, err := watch.StdoutPipe()
	require.NoError(t, err)
	var stderr strings.Builder
	watch.Stderr = &stderr
	require.NoError(t, watch.Start())
	t.Cleanup(func() { _ = watch.Process.Kill() })

	events := make(chan map[string]any)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			var ev map[string]any
			if json.Unmarshal(scanner.Bytes(), &ev) == nil {
				events <- ev
			}
		}
	}()

	deadline := time.After(20 * time.Second)
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()

	var patched map[string]any
	for patched == nil {
		select {
		case ev, open := <-events:
			require.True(t, open, "watch ended early: %s", stderr.String())
			isPatch := ev["op"] == "patch" && ev["uri"] == "xdb:///posts/p-1"
			if isPatch {
				patched = ev
			}
		case <-tick.C:
			out, err := cli(t, "--store", store, "patch", "posts/p-1", "--json", `{"status":"published"}`).CombinedOutput()
			require.NoError(t, err, string(out))
		case <-deadline:
			t.Fatalf("no patch event from xdb watch; stderr: %s", stderr.String())
		}
	}
	assert.NotEmpty(t, patched["cursor"])

	require.NoError(t, watch.Process.Signal(os.Interrupt))
	go func() {
		for range events {
		}
	}()
	assert.NoError(t, watch.Wait(), "watch exits 0 on interrupt; stderr: %s", stderr.String())
}
