package postgres

import (
	"context"
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

// TestPreparedStatements checks that a repeated read runs one server-side
// prepared statement that the connection caches.
func TestPreparedStatements(t *testing.T) {
	server := requireServerDSN(t)
	ctx := t.Context()

	drv := openProbed(t, server, &probe{})
	store, err := xdb.Open(drv)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.Define(ctx, xdb.Schema("notes", xdb.Field("title", xdb.String))))
	rec, err := xdb.NewRecord("xdb:///notes/n-1", xdb.Attr("title", "T"))
	require.NoError(t, err)
	_, err = store.Put(ctx, rec)
	require.NoError(t, err)

	const reads = 20
	for range reads {
		_, err := store.Get(ctx, "xdb:///notes/n-1")
		require.NoError(t, err)
	}

	pool, err := drv.d.DB(ctx, "")
	require.NoError(t, err)

	cfg := pool.Config().ConnConfig
	assert.Equal(t, pgx.QueryExecModeCacheStatement, cfg.DefaultQueryExecMode)
	assert.Equal(t, statementCacheCapacity, cfg.StatementCacheCapacity)

	// The pool has one connection, so this query sees its prepared statements.
	rows, err := pool.Query(ctx,
		"SELECT statement, generic_plans + custom_plans FROM pg_prepared_statements"+
			" WHERE statement LIKE '%FROM notes WHERE id = $1'",
	)
	require.NoError(t, err)
	type prepared struct {
		sql  string
		runs int64
	}
	stmts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (prepared, error) {
		var p prepared
		err := r.Scan(&p.sql, &p.runs)
		return p, err
	})
	require.NoError(t, err)

	require.Len(t, stmts, 1, "the record read is prepared once: %v", stmts)
	assert.GreaterOrEqual(t, stmts[0].runs, int64(reads), "the prepared read runs on every Get")
}

// TestWriteBatches checks that each write sends its mutation, its event, and
// pg_notify in one pgx.Batch.
func TestWriteBatches(t *testing.T) {
	server := requireServerDSN(t)
	ctx := t.Context()

	p := &probe{}
	store, err := xdb.Open(openProbed(t, server, p))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	seedGraph(t, store)

	cases := []struct {
		name string
		op   func() error
		// wantStmts counts the statements of the batch that start with each
		// prefix.
		wantStmts map[string]int
	}{
		{
			name: "Put",
			op: func() error {
				rec, err := xdb.NewRecord("xdb:///users/u-9", xdb.Attr("name", "Ivy"))
				if err != nil {
					return err
				}
				_, err = store.Put(ctx, rec)
				return err
			},
			wantStmts: map[string]int{
				"WITH w AS (INSERT INTO users": 1,
				"SELECT pg_notify":             1,
			},
		},
		{
			name: "Patch",
			op: func() error {
				rec, err := xdb.NewRecord("xdb:///users/u-1", xdb.Attr("age", 37))
				if err != nil {
					return err
				}
				_, err = store.Patch(ctx, rec)
				return err
			},
			wantStmts: map[string]int{
				"WITH w AS (UPDATE users": 1,
				"SELECT id, age, name":    1,
				"SELECT pg_notify":        1,
			},
		},
		{
			name: "KV/Put",
			op: func() error {
				rec, err := xdb.NewRecord("xdb:///prefs/p-2",
					xdb.Attr("theme", "dark"),
					xdb.Attr("lang", "en"),
				)
				if err != nil {
					return err
				}
				_, err = store.Put(ctx, rec)
				return err
			},
			wantStmts: map[string]int{
				"DELETE FROM prefs WHERE id": 1,
				"INSERT INTO prefs":          2,
				"INSERT INTO _xdb_events":    1,
				"SELECT pg_notify":           1,
			},
		},
		{
			name: "KV/Patch",
			op: func() error {
				rec, err := xdb.NewRecord("xdb:///prefs/p-1",
					xdb.Attr("theme", "light"),
					xdb.Attr("lang", "fr"),
					xdb.Attr("font", "mono"),
					xdb.Attr("size", nil),
				)
				if err != nil {
					return err
				}
				_, err = store.Patch(ctx, rec)
				return err
			},
			wantStmts: map[string]int{
				"DELETE FROM prefs WHERE id": 1,
				"INSERT INTO prefs":          3,
				"UPDATE prefs SET _version":  1,
				"INSERT INTO _xdb_events":    1,
				"SELECT pg_notify":           1,
				"SELECT attr, value":         1,
			},
		},
		{
			name: "Link/Many",
			op: func() error {
				return store.Link(ctx, "xdb:///users/u-1", "follows", "xdb:///users/u-3")
			},
			wantStmts: map[string]int{
				"INSERT INTO users_edges": 1,
				"INSERT INTO _xdb_events": 1,
				"SELECT pg_notify":        1,
			},
		},
		{
			name: "Unlink",
			op: func() error {
				return store.Unlink(ctx, "xdb:///users/u-1", "follows", "xdb:///users/u-3")
			},
			wantStmts: map[string]int{
				"WITH w AS (DELETE FROM users_edges": 1,
				"SELECT pg_notify":                   1,
			},
		},
		{
			name: "Delete",
			op: func() error {
				return store.Delete(ctx, "xdb:///users/u-3")
			},
			wantStmts: map[string]int{
				"WITH w AS (DELETE FROM users": 1,
				"SELECT pg_notify":             1,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p.reset()
			require.NoError(t, tc.op())

			batches := p.batchSQL()
			require.Len(t, batches, 1, "one batch per write")

			for prefix, want := range tc.wantStmts {
				got := 0
				for _, sql := range batches[0] {
					if strings.HasPrefix(sql, prefix) {
						got++
					}
				}
				assert.Equal(t, want, got, "statements %q in batch:\n%s", prefix, strings.Join(batches[0], "\n"))
			}
			assert.True(t, anyContains(batches[0], "_xdb_events"), "the batch appends the event")
		})
	}
}

// TestRoundTrips counts the client round trips of warm driver calls: each
// pgx.Batch or pipeline costs one, however many statements it holds.
func TestRoundTrips(t *testing.T) {
	server := requireServerDSN(t)
	ctx := t.Context()

	p := &probe{}
	drv := openProbed(t, server, p)
	store, err := xdb.Open(drv)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	seedGraph(t, store)

	rec := func(uri string, attrs ...xdb.AttrPair) xdb.Record {
		t.Helper()
		r, err := xdb.NewRecord(uri, attrs...)
		require.NoError(t, err)
		return r
	}
	uri := func(s string) xdb.URI {
		t.Helper()
		u, err := xdb.ParseURI(s)
		require.NoError(t, err)
		return u
	}

	cases := []struct {
		name string
		op   func() error
		want int64
	}{
		{
			// BEGIN, schema, batch, COMMIT.
			name: "Put",
			op: func() error {
				r := rec("xdb:///users/u-1", xdb.Attr("name", "Ada"), xdb.Attr("age", 36))
				_, err := drv.PutRecord(ctx, r, xdb.WriteOptions{})
				return err
			},
			want: 4,
		},
		{
			// BEGIN, schema, batch with the read back, COMMIT.
			name: "Patch",
			op: func() error {
				r := rec("xdb:///users/u-1", xdb.Attr("age", 40))
				_, err := drv.PatchRecord(ctx, r, xdb.WriteOptions{})
				return err
			},
			want: 4,
		},
		{
			// BEGIN, schema, version check, batch with the read back, COMMIT.
			name: "KV/Patch",
			op: func() error {
				r := rec("xdb:///prefs/p-1",
					xdb.Attr("theme", "dark"),
					xdb.Attr("lang", "en"),
					xdb.Attr("font", "serif"),
				)
				_, err := drv.PatchRecord(ctx, r, xdb.WriteOptions{})
				return err
			},
			want: 5,
		},
		{
			// BEGIN, schema, batch, COMMIT.
			name: "Link",
			op: func() error {
				return drv.Link(ctx, uri("xdb:///users/u-1"), "follows", uri("xdb:///users/u-2"), nil)
			},
			want: 4,
		},
		{
			// BEGIN, every schema, batch with the edge cleanup, COMMIT.
			name: "Delete",
			op: func() error {
				r := rec("xdb:///users/u-9", xdb.Attr("name", "Gone"))
				if _, err := drv.PutRecord(ctx, r, xdb.WriteOptions{}); err != nil {
					return err
				}
				p.trips.Store(0)
				return drv.DeleteRecord(ctx, r.URI(), xdb.WriteOptions{})
			},
			want: 4,
		},
		{
			// Schema, record, a batch of target schemas, a batch of targets.
			name: "Get/Expand",
			op: func() error {
				opts := xdb.GetOptions{Expand: []string{"author", "editor"}}
				_, err := drv.GetRecord(ctx, uri("xdb:///posts/p-1"), opts)
				return err
			},
			want: 4,
		},
		{
			// Schema, then the page and its total in one batch.
			name: "List",
			op: func() error {
				_, err := drv.ListRecords(ctx, uri("xdb:///users"), xdb.ListOptions{Limit: 2})
				return err
			},
			want: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The first run prepares the statements.
			require.NoError(t, tc.op())

			p.trips.Store(0)
			require.NoError(t, tc.op())
			assert.Equal(t, tc.want, p.trips.Load())
		})
	}

	t.Run("ApplyPlan", func(t *testing.T) {
		tags := xdb.Schema("tags", xdb.Field("label", xdb.String, xdb.Indexed))
		plan, err := store.Plan(ctx, "", tags)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(plan.SQL()), 6, "plan SQL:\n%s", strings.Join(plan.SQL(), "\n"))

		p.reset()
		require.NoError(t, drv.ApplyPlan(ctx, plan, xdb.ApplyOptions{AllowDestructive: true}))

		// BEGIN, the DDL pipeline, COMMIT.
		assert.Equal(t, int64(3), p.trips.Load())
		for _, sql := range p.querySQL() {
			assert.NotContains(t, sql, "CREATE TABLE", "DDL runs in the pipeline, not one by one")
		}
	})
}

// TestApplyPlanRunsInOrder checks that a plan statement can use a table that
// an earlier statement of the same plan creates.
func TestApplyPlanRunsInOrder(t *testing.T) {
	server := requireServerDSN(t)
	ctx := t.Context()

	store, err := xdb.Open(openServer(t, server))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	users := xdb.Schema("users", xdb.Field("name", xdb.String))
	single := xdb.Schema("posts",
		xdb.Field("title", xdb.String),
		xdb.Edge("reviewer", "users", xdb.Single),
	)
	require.NoError(t, store.Define(ctx, users))
	require.NoError(t, store.Define(ctx, single))

	for uri, title := range map[string]string{"xdb:///users/u-1": "", "xdb:///posts/p-1": "Hi"} {
		attr := xdb.Attr("name", "Ada")
		if title != "" {
			attr = xdb.Attr("title", title)
		}
		rec, err := xdb.NewRecord(uri, attr)
		require.NoError(t, err)
		_, err = store.Put(ctx, rec)
		require.NoError(t, err)
	}

	many := xdb.Schema("posts",
		xdb.Field("title", xdb.String),
		xdb.Edge("reviewer", "users"),
	)
	plan, err := store.Plan(ctx, "", users, many)
	require.NoError(t, err)

	sql := strings.Join(plan.SQL(), "\n")
	require.Contains(t, sql, "CREATE TABLE IF NOT EXISTS posts_edges")
	require.Contains(t, sql, "DELETE FROM posts_edges")

	require.NoError(t, store.Apply(ctx, plan, xdb.AllowDestructive))
	require.NoError(t, store.Link(ctx, "xdb:///posts/p-1", "reviewer", "xdb:///users/u-1"),
		"the edges table exists after the plan",
	)
}

// TestAlterFieldKindKeepsReads checks that a read prepared before a field
// changes kind still works after the change.
func TestAlterFieldKindKeepsReads(t *testing.T) {
	server := requireServerDSN(t)
	ctx := t.Context()

	store, err := xdb.Open(openProbed(t, server, &probe{}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	require.NoError(t, store.Define(ctx, xdb.Schema("notes", xdb.Field("score", xdb.String))))
	rec, err := xdb.NewRecord("xdb:///notes/n-1", xdb.Attr("score", "42"))
	require.NoError(t, err)
	_, err = store.Put(ctx, rec)
	require.NoError(t, err)

	_, err = store.Get(ctx, "xdb:///notes/n-1")
	require.NoError(t, err)

	plan, err := store.Plan(ctx, "", xdb.Schema("notes", xdb.Field("score", xdb.Int)))
	require.NoError(t, err)
	require.NoError(t, store.Apply(ctx, plan, xdb.AllowDestructive))

	got, err := store.Get(ctx, "xdb:///notes/n-1")
	require.NoError(t, err)
	assert.True(t, xdb.IntVal(42).Equal(attrValue(t, got, "score")))
}

// --- Probes ---

// probe records the pgx queries and batches of a driver, and counts its
// round trips on the wire.
type probe struct {
	mu      sync.Mutex
	queries []string
	batches [][]string
	trips   atomic.Int64
}

func (p *probe) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries = nil
	p.batches = nil
	p.trips.Store(0)
}

func (p *probe) querySQL() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.queries...)
}

func (p *probe) batchSQL() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]string(nil), p.batches...)
}

func (p *probe) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries = append(p.queries, data.SQL)
	return ctx
}

func (p *probe) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (p *probe) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	sqls := make([]string, 0, len(data.Batch.QueuedQueries))
	for _, q := range data.Batch.QueuedQueries {
		sqls = append(sqls, q.SQL)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.batches = append(p.batches, sqls)
	return ctx
}

func (p *probe) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (p *probe) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// configure attaches p to a pool of one connection that never pings, so
// that the counts are exact.
func (p *probe) configure(cfg *pgxpool.Config) {
	cfg.MaxConns = 1
	cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	cfg.ConnConfig.Tracer = p
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &tripConn{Conn: conn, trips: &p.trips}, nil
	}
}

// tripConn counts the frontend messages that wait for ReadyForQuery: Sync
// ('S') and simple Query ('Q'). It watches the socket, because a pgconn
// pipeline writes there without the frontend.
type tripConn struct {
	net.Conn
	trips   *atomic.Int64
	started bool // the untyped SSLRequest and startup messages are behind
	buf     []byte
}

// sslRequestCode starts an SSLRequest or GSSENCRequest message.
const sslRequestCode = 80877103

func (tc *tripConn) Write(b []byte) (int, error) {
	tc.buf = append(tc.buf, b...)
	for {
		if !tc.started {
			if len(tc.buf) < 8 {
				break
			}
			n := int(binary.BigEndian.Uint32(tc.buf))
			if len(tc.buf) < n {
				break
			}
			code := binary.BigEndian.Uint32(tc.buf[4:])
			isRequest := code == sslRequestCode || code == sslRequestCode+1
			tc.started = !isRequest
			tc.buf = tc.buf[n:]
			continue
		}

		if len(tc.buf) < 5 {
			break
		}
		n := 1 + int(binary.BigEndian.Uint32(tc.buf[1:]))
		if len(tc.buf) < n {
			break
		}
		if tc.buf[0] == 'S' || tc.buf[0] == 'Q' {
			tc.trips.Add(1)
		}
		tc.buf = tc.buf[n:]
	}
	return tc.Conn.Write(b)
}

// openProbed opens a server-mode driver with p attached.
func openProbed(t *testing.T, server string, p *probe) *Driver {
	t.Helper()
	prefix := testPrefix(t)

	drv, err := Open(server, DatabasePrefix(prefix), poolHook(p.configure))
	require.NoError(t, err)
	t.Cleanup(func() { dropDatabases(t, server, prefix) })
	return drv
}

// seedGraph defines users (column table with a many and a single edge),
// posts (two single edges to users), and prefs (KV), and writes a few
// records.
func seedGraph(t *testing.T, store *xdb.Store) {
	t.Helper()
	ctx := t.Context()

	defs := []xdb.SchemaDef{
		xdb.Schema("users",
			xdb.Field("name", xdb.String),
			xdb.Field("age", xdb.Int),
			xdb.Edge("follows", "users"),
			xdb.Edge("mentor", "users", xdb.Single),
		),
		xdb.Schema("posts",
			xdb.Field("title", xdb.String),
			xdb.Edge("author", "users", xdb.Single),
			xdb.Edge("editor", "users", xdb.Single),
		),
		xdb.Schema("prefs", xdb.ModeKV),
	}
	plan, err := store.Plan(ctx, "", defs...)
	require.NoError(t, err)
	require.NoError(t, store.Apply(ctx, plan))

	put := func(uri string, attrs ...xdb.AttrPair) {
		t.Helper()
		rec, err := xdb.NewRecord(uri, attrs...)
		require.NoError(t, err)
		_, err = store.Put(ctx, rec)
		require.NoError(t, err)
	}
	put("xdb:///users/u-1", xdb.Attr("name", "Ada"), xdb.Attr("age", 36))
	put("xdb:///users/u-2", xdb.Attr("name", "Bob"), xdb.Attr("age", 41))
	put("xdb:///users/u-3", xdb.Attr("name", "Cy"), xdb.Attr("age", 29))
	put("xdb:///posts/p-1", xdb.Attr("title", "Hi"), xdb.Attr("author", "u-1"), xdb.Attr("editor", "u-2"))
	put("xdb:///prefs/p-1", xdb.Attr("theme", "dark"), xdb.Attr("size", 12))
	require.NoError(t, store.Link(ctx, "xdb:///users/u-1", "follows", "xdb:///users/u-3"))
}

func anyContains(sqls []string, sub string) bool {
	for _, s := range sqls {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
