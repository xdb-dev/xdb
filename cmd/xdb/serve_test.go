package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlite"
)

func TestServePullPushAndWatchSSE(t *testing.T) {
	drv, err := sqlite.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	store, err := xdb.Open(drv)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	err = store.Define(ctx, xdb.Schema("posts",
		xdb.Field("title", xdb.String, xdb.Required),
		xdb.Field("views", xdb.Int, xdb.Default(xdb.IntVal(0))),
		xdb.Edge("tags", "*"),
	))
	if err != nil {
		t.Fatalf("define schema: %v", err)
	}

	ts := httptest.NewServer(newServeHandler(store, "*"))
	t.Cleanup(ts.Close)

	// 1. Health check & CORS preflight.
	req, _ := http.NewRequest(http.MethodOptions, ts.URL+"/v1/events", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("options: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("OPTIONS status = %d, want 204", res.StatusCode)
	}
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("CORS header = %q, want *", got)
	}

	// 2. Push put + patch + link events via POST /v1/events (exact xdbDaemonAdapter format).
	pushBody := `{"events":[
		{"cursor":"c1","op":"put","uri":"xdb:///posts/p-1","data":{"title":"Hello"}},
		{"cursor":"c2","op":"patch","uri":"xdb:///posts/p-1","data":{"views":42}},
		{"cursor":"c3","op":"link","uri":"xdb:///posts/p-1","data":{"edge":"tags","dst":"xdb:///tags/go","props":{"pinned":true}}}
	]}`
	res, err = http.Post(ts.URL+"/v1/events", "application/json", strings.NewReader(pushBody))
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	var pushResp servePushResponse
	if err := json.NewDecoder(res.Body).Decode(&pushResp); err != nil {
		t.Fatalf("decode push resp: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(pushResp.Accepted) != 3 {
		t.Fatalf("push resp = status %d %+v", res.StatusCode, pushResp)
	}

	// 3. Pull backlog via GET /v1/events?scope=posts.
	res, err = http.Get(ts.URL + "/v1/events?scope=posts")
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	var pullResp servePullResponse
	if err := json.NewDecoder(res.Body).Decode(&pullResp); err != nil {
		t.Fatalf("decode pull resp: %v", err)
	}
	res.Body.Close()
	if len(pullResp.Events) < 3 || pullResp.Cursor == "" || pullResp.Cursor == "0" {
		t.Fatalf("pull resp = %d events, cursor=%q", len(pullResp.Events), pullResp.Cursor)
	}

	// 4. Stream live event via GET /v1/watch?scope=posts&since=<cursor>.
	watchCtx, watchCancel := context.WithTimeout(ctx, 5*time.Second)
	defer watchCancel()
	watchReq, _ := http.NewRequestWithContext(
		watchCtx,
		http.MethodGet,
		ts.URL+"/v1/watch?scope=posts&since="+pullResp.Cursor,
		nil,
	)
	watchRes, err := http.DefaultClient.Do(watchReq)
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	defer watchRes.Body.Close()
	if ct := watchRes.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("watch Content-Type = %q", ct)
	}

	// Write a new record and verify SSE delivers it.
	go func() {
		time.Sleep(40 * time.Millisecond)
		rec, _ := xdb.NewRecord("posts/p-2", xdb.Attr("title", "Live SSE"))
		_, _ = store.Put(ctx, rec)
	}()

	scanner := bufio.NewScanner(watchRes.Body)
	var dataLine string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			dataLine = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	if !bytes.Contains([]byte(dataLine), []byte("posts/p-2")) {
		t.Fatalf("expected SSE data line for posts/p-2, got %q", dataLine)
	}
}

// newLogServer serves a SQLite store with the log hits, which has an
// idempotency key, and the strict schema posts.
func newLogServer(t *testing.T) (*xdb.Store, string) {
	t.Helper()
	drv, err := sqlite.Open(t.TempDir())
	require.NoError(t, err)
	store, err := xdb.Open(drv)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	for _, def := range []xdb.SchemaDef{
		xdb.Schema("posts", xdb.Field("title", xdb.String)),
		xdb.Schema("hits",
			xdb.ModeLog,
			xdb.Field("event_id", xdb.String),
			xdb.Field("path", xdb.String, xdb.Required),
			xdb.IdempotencyKey("event_id"),
		),
	} {
		require.NoError(t, store.Define(t.Context(), def))
	}

	ts := httptest.NewServer(newServeHandler(store, "*"))
	t.Cleanup(ts.Close)
	return store, ts.URL
}

func request(t *testing.T, method, target string, body io.Reader) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, body)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return res
}

func pushEvents(t *testing.T, base, body string) (int, servePushResponse) {
	t.Helper()
	res := request(t, http.MethodPost, base+"/v1/events", strings.NewReader(body))
	defer res.Body.Close()

	var out servePushResponse
	require.NoError(t, json.NewDecoder(res.Body).Decode(&out))
	return res.StatusCode, out
}

// pullEvents returns the URIs and the cursor of GET /v1/events.
func pullEvents(t *testing.T, base string, query url.Values) ([]string, string) {
	t.Helper()
	res := request(t, http.MethodGet, base+"/v1/events?"+query.Encode(), http.NoBody)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)

	var out servePullResponse
	require.NoError(t, json.NewDecoder(res.Body).Decode(&out))
	uris := []string{}
	for _, raw := range out.Events {
		var ev serveEventWire
		require.NoError(t, json.Unmarshal(raw, &ev))
		uris = append(uris, ev.URI)
	}
	return uris, out.Cursor
}

const pushLogBody = `{"events":[
	{"cursor":"c1","op":"append","uri":"xdb:///hits","data":{"event_id":"k-1","path":"/a"}},
	{"cursor":"c2","op":"put","uri":"xdb:///posts/p-1","data":{"title":"Hello"}},
	{"cursor":"c3","op":"append","uri":"xdb:///hits/77","data":{"event_id":"k-2","path":"/b"}}
]}`

func TestServeAppend(t *testing.T) {
	store, base := newLogServer(t)

	for range 2 { // the second push is a retry
		status, resp := pushEvents(t, base, pushLogBody)
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, []string{"c1", "c2", "c3"}, resp.Accepted)
		assert.Empty(t, resp.Conflicts)
	}
	n, err := store.Count(t.Context(), "hits")
	require.NoError(t, err)
	assert.Equal(t, int64(2), n)

	for name, event := range map[string]string{
		"strict schema":  `{"op":"append","uri":"posts","data":{"title":"a"}}`,
		"missing schema": `{"op":"append","uri":"nope","data":{"path":"/a"}}`,
		"missing field":  `{"op":"append","uri":"hits","data":{}}`,
		"missing data":   `{"op":"append","uri":"hits"}`,
	} {
		t.Run(name, func(t *testing.T) {
			status, _ := pushEvents(t, base, `{"events":[`+event+`]}`)
			assert.Equal(t, http.StatusBadRequest, status)
		})
	}
}

func TestServePullLogs(t *testing.T) {
	_, base := newLogServer(t)
	pushEvents(t, base, pushLogBody)

	uris, cursor := pullEvents(t, base, url.Values{"scope": {"hits"}, "filter": {`{"path":"/b"}`}})
	assert.Equal(t, []string{"xdb:///hits/2"}, uris)
	assert.Equal(t, "2", cursor)

	uris, _ = pullEvents(t, base, url.Values{})
	assert.Equal(t, []string{"xdb:///posts/p-1"}, uris, "a namespace pull skips logs")

	all := []string{"xdb:///hits/1", "xdb:///posts/p-1", "xdb:///hits/2"}
	uris, cursor = pullEvents(t, base, url.Values{"include_logs": {"true"}})
	assert.ElementsMatch(t, all, uris)

	pushEvents(t, base, `{"events":[{"cursor":"c4","op":"append","uri":"hits","data":{"path":"/c"}}]}`)
	next := url.Values{"include_logs": {"1"}, "since": {cursor}}
	uris, cursor = pullEvents(t, base, next)
	assert.Equal(t, []string{"xdb:///hits/3"}, uris)

	next.Set("since", cursor)
	uris, idle := pullEvents(t, base, next)
	assert.Empty(t, uris)
	assert.Equal(t, cursor, idle, "an empty pull keeps the cursor")
}

func TestServeRejectsBadQuery(t *testing.T) {
	_, base := newLogServer(t)
	for _, path := range []string{"/v1/events", "/v1/watch"} {
		for _, query := range []string{"filter=%7B", "include_logs=maybe"} {
			res := request(t, http.MethodGet, base+path+"?"+query, http.NoBody)
			res.Body.Close()
			assert.Equal(t, http.StatusBadRequest, res.StatusCode, "%s?%s", path, query)
		}
	}
}

func TestServeWatchLogs(t *testing.T) {
	_, base := newLogServer(t)
	pushEvents(t, base, pushLogBody)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	read := func(query url.Values, n int) (uris []string, id string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/watch?"+query.Encode(), nil)
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()

		scanner := bufio.NewScanner(res.Body)
		for len(uris) < n && scanner.Scan() {
			if v, ok := strings.CutPrefix(scanner.Text(), "id: "); ok {
				id = v
			}
			if v, ok := strings.CutPrefix(scanner.Text(), "data: "); ok {
				var ev serveEventWire
				require.NoError(t, json.Unmarshal([]byte(v), &ev))
				uris = append(uris, ev.URI)
			}
		}
		require.Len(t, uris, n)
		return uris, id
	}

	uris, id := read(url.Values{"include_logs": {"1"}, "since": {"0"}}, 3)
	assert.ElementsMatch(t, []string{"xdb:///hits/1", "xdb:///posts/p-1", "xdb:///hits/2"}, uris)

	pushEvents(t, base, `{"events":[
		{"cursor":"c4","op":"append","uri":"hits","data":{"path":"/c"}},
		{"cursor":"c5","op":"append","uri":"hits","data":{"path":"/d"}}
	]}`)
	uris, _ = read(url.Values{"include_logs": {"1"}, "since": {id}, "filter": {`{"path":"/d"}`}}, 1)
	assert.Equal(t, []string{"xdb:///hits/4"}, uris)
}
