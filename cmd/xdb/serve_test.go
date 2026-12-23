package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
