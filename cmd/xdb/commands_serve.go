package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/xdb-dev/xdb"
)

var cmdServe = command{
	name:    "serve",
	summary: "Serve HTTP/SSE sync endpoints (/v1/events, /v1/watch) for xdb.js and remote clients",
	maxArgs: 0,
	setup: func(fs *flag.FlagSet) runFunc {
		addr := fs.String("addr", "127.0.0.1:7777", "listen address (host:port)")
		cors := fs.String("cors", "*", "Access-Control-Allow-Origin header value (empty disables CORS)")

		return func(ctx context.Context, a *app, _ []string) error {
			store, err := a.open()
			if err != nil {
				return err
			}

			ln, err := net.Listen("tcp", *addr)
			if err != nil {
				return fmt.Errorf("listen %s: %w", *addr, err)
			}
			defer ln.Close()

			srv := &http.Server{
				Handler:           newServeHandler(store, *cors),
				ReadHeaderTimeout: 10 * time.Second,
			}

			go func() {
				<-ctx.Done()
				shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutCtx)
			}()

			fmt.Fprintf(a.stderr, "xdb serve listening on http://%s\n", ln.Addr().String())
			err = srv.Serve(ln)
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		}
	},
}

type serveEventWire struct {
	Cursor  string          `json:"cursor"`
	Op      xdb.EventOp     `json:"op"`
	URI     string          `json:"uri"`
	Version int64           `json:"version,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	TS      string          `json:"ts,omitempty"`
}

type servePushRequest struct {
	Events []serveEventWire `json:"events"`
}

type serveConflict struct {
	URI     string `json:"uri"`
	Message string `json:"message"`
}

type servePushResponse struct {
	Accepted  []string        `json:"accepted"`
	Conflicts []serveConflict `json:"conflicts,omitempty"`
}

type servePullResponse struct {
	Events []json.RawMessage `json:"events"`
	Cursor string            `json:"cursor"`
}

type serveLinkData struct {
	Edge  string          `json:"edge"`
	Dst   string          `json:"dst"`
	Props json.RawMessage `json:"props,omitempty"`
}

func newServeHandler(store *xdb.Store, corsOrigin string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeServeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		handlePullEvents(w, r, store)
	})
	mux.HandleFunc("POST /v1/events", func(w http.ResponseWriter, r *http.Request) {
		handlePushEvents(w, r, store)
	})
	mux.HandleFunc("GET /v1/watch", func(w http.ResponseWriter, r *http.Request) {
		handleWatchSSE(w, r, store)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if corsOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", corsOrigin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

// serveWatchOptions returns the watch options of the filter and include_logs
// query parameters.
func serveWatchOptions(query url.Values) ([]xdb.WatchOption, error) {
	var opts []xdb.WatchOption
	if raw := query.Get("filter"); raw != "" {
		if _, err := xdb.ParseFilter([]byte(raw)); err != nil {
			return nil, err
		}
		opts = append(opts, xdb.FilterJSON(raw))
	}

	if raw := query.Get("include_logs"); raw != "" {
		include, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, invalidArg("include_logs %q must be true or false", raw)
		}
		if include {
			opts = append(opts, xdb.IncludeLogs)
		}
	}
	return opts, nil
}

func handlePullEvents(w http.ResponseWriter, r *http.Request, store *xdb.Store) {
	scope := r.URL.Query().Get("scope")
	since := r.URL.Query().Get("since")
	if since == "" {
		since = "0"
	}
	opts, err := serveWatchOptions(r.URL.Query())
	if err != nil {
		writeServeError(w, http.StatusBadRequest, err)
		return
	}
	opts = append(opts, xdb.Since(since))

	// Drain currently committed events after `since`, stopping once the watch
	// stream goes idle briefly (SQLite watch polls every ~25ms after backlog).
	pullCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	evCh := make(chan xdb.Event, 64)
	errCh := make(chan error, 1)
	go func() {
		defer close(evCh)
		for ev, err := range store.Watch(pullCtx, scope, opts...) {
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					errCh <- err
				}
				return
			}
			select {
			case evCh <- ev:
			case <-pullCtx.Done():
				return
			}
		}
	}()

	events := make([]json.RawMessage, 0)
	lastCursor := since
	idle := time.NewTimer(60 * time.Millisecond)
	defer idle.Stop()

	for {
		select {
		case ev, ok := <-evCh:
			if !ok {
				goto done
			}
			raw, err := json.Marshal(ev)
			if err != nil {
				writeServeError(w, http.StatusInternalServerError, err)
				return
			}
			events = append(events, raw)
			lastCursor = ev.Cursor()
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(30 * time.Millisecond)
		case err := <-errCh:
			writeServeError(w, http.StatusBadRequest, err)
			return
		case <-idle.C:
			cancel()
			goto done
		case <-r.Context().Done():
			return
		}
	}

done:
	writeServeJSON(w, http.StatusOK, servePullResponse{
		Events: events,
		Cursor: lastCursor,
	})
}

func handlePushEvents(w http.ResponseWriter, r *http.Request, store *xdb.Store) {
	var req servePushRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeServeError(w, http.StatusBadRequest, fmt.Errorf("decode push body: %w", err))
		return
	}

	resp := servePushResponse{
		Accepted: make([]string, 0, len(req.Events)),
	}

	for _, ev := range req.Events {
		err := applyServeEvent(r.Context(), store, ev)
		if err != nil {
			if errors.Is(err, xdb.ErrConflict) {
				resp.Conflicts = append(resp.Conflicts, serveConflict{
					URI:     ev.URI,
					Message: err.Error(),
				})
				continue
			}
			writeServeError(w, http.StatusBadRequest, err)
			return
		}
		resp.Accepted = append(resp.Accepted, ev.Cursor)
	}

	writeServeJSON(w, http.StatusOK, resp)
}

func applyServeEvent(ctx context.Context, store *xdb.Store, ev serveEventWire) error {
	uri, err := xdb.ParseURI(ev.URI)
	if err != nil {
		return err
	}

	switch ev.Op {
	case xdb.EventPut:
		def, err := lookupSchema(ctx, store, uri)
		if err != nil {
			return err
		}
		rec, err := recordFromJSON(uri.String(), ev.Data, def)
		if err != nil {
			return err
		}
		_, err = store.Put(ctx, rec)
		return err

	case xdb.EventPatch:
		def, err := lookupSchema(ctx, store, uri)
		if err != nil {
			return err
		}
		rec, err := recordFromJSON(uri.String(), ev.Data, def)
		if err != nil {
			return err
		}
		_, err = store.Patch(ctx, rec)
		return err

	case xdb.EventAppend:
		schema := uri.SchemaURI()
		def, err := lookupSchema(ctx, store, schema)
		if err != nil {
			return err
		}
		rec, err := entryFromJSON(ev.Data, def)
		if err != nil {
			return err
		}
		_, err = store.Append(ctx, schema.String(), rec)
		return err

	case xdb.EventDelete:
		err := store.Delete(ctx, uri.String())
		if errors.Is(err, xdb.ErrNotFound) {
			return nil
		}
		return err

	case xdb.EventLink:
		var ld serveLinkData
		if err := json.Unmarshal(ev.Data, &ld); err != nil {
			return fmt.Errorf("decode link data: %w", err)
		}
		var opts []xdb.LinkOption
		if len(ld.Props) > 0 && string(ld.Props) != "null" {
			props, err := propsFromJSON(ld.Props)
			if err != nil {
				return err
			}
			opts = append(opts, props)
		}
		return store.Link(ctx, uri.String(), ld.Edge, ld.Dst, opts...)

	case xdb.EventUnlink:
		var ld serveLinkData
		if err := json.Unmarshal(ev.Data, &ld); err != nil {
			return fmt.Errorf("decode unlink data: %w", err)
		}
		return store.Unlink(ctx, uri.String(), ld.Edge, ld.Dst)

	default:
		return fmt.Errorf("unknown event op %q", ev.Op)
	}
}

func handleWatchSSE(w http.ResponseWriter, r *http.Request, store *xdb.Store) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	scope := r.URL.Query().Get("scope")
	since := r.URL.Query().Get("since")
	if since == "" {
		since = r.Header.Get("Last-Event-ID")
	}

	opts, err := serveWatchOptions(r.URL.Query())
	if err != nil {
		writeServeError(w, http.StatusBadRequest, err)
		return
	}
	if since != "" {
		opts = append(opts, xdb.Since(since))
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	for ev, err := range store.Watch(r.Context(), scope, opts...) {
		if err != nil {
			return
		}
		raw, err := json.Marshal(ev)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "id: %s\ndata: %s\n\n", ev.Cursor(), raw)
		flusher.Flush()
	}
}

func writeServeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeServeError(w http.ResponseWriter, status int, err error) {
	writeServeJSON(w, status, map[string]string{"error": err.Error()})
}
