package sqlstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/xdb-dev/xdb"
)

const (
	selectPost = "SELECT id FROM posts WHERE id = ?"
	insertPost = "INSERT INTO posts (id) VALUES (?)"
)

// readPost runs selectPost on the connection of the default namespace.
func readPost(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()

	q, err := s.conn(ctx, "")
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	rows, err := q.QueryContext(ctx, selectPost, "p-1")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
}

// writePost runs insertPost in one write transaction of the default namespace.
func writePost(t *testing.T, ctx context.Context, s *Store) {
	t.Helper()

	err := s.write(ctx, "", func(q execer) error {
		_, err := q.ExecContext(ctx, insertPost, "p-1")
		return err
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}
}

// mainCache returns the statement cache of the default namespace database.
func mainCache(env *testEnv) *stmtCache {
	return env.store.stmts.of(env.dialect.dbs[""])
}

func TestCacheable(t *testing.T) {
	tests := []struct {
		query string
		want  bool
	}{
		{"SELECT 1", true},
		{"  select id FROM posts", true},
		{"\n\tINSERT INTO posts (id) VALUES (?)", true},
		{"UPDATE posts SET title = ?", true},
		{"DELETE FROM posts WHERE id = ?", true},
		{"WITH RECURSIVE walk(node) AS (SELECT 1) SELECT node FROM walk", true},
		{"CREATE TABLE posts (id TEXT)", false},
		{"ALTER TABLE posts ADD COLUMN title TEXT", false},
		{"DROP TABLE posts", false},
		{"PRAGMA journal_mode", false},
		{"SELECTED", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			if got := cacheable(tt.query); got != tt.want {
				t.Errorf("cacheable(%q) = %v, want %v", tt.query, got, tt.want)
			}
		})
	}
}

func TestStmtCacheReusesStatements(t *testing.T) {
	ctx := context.Background()

	t.Run("read", func(t *testing.T) {
		env := newTestEnv(t, "?")
		for range 3 {
			readPost(t, ctx, env.store)
		}

		if n := env.db.prepareCount(selectPost); n != 1 {
			t.Errorf("prepares = %d, want 1", n)
		}
		if n := env.db.count(selectPost); n != 3 {
			t.Errorf("runs = %d, want 3", n)
		}
	})

	t.Run("write", func(t *testing.T) {
		env := newTestEnv(t, "?")
		for range 3 {
			writePost(t, ctx, env.store)
		}

		if n := env.db.prepareCount(insertPost); n != 1 {
			t.Errorf("prepares = %d, want 1", n)
		}
		if n := env.db.count(insertPost); n != 3 {
			t.Errorf("runs = %d, want 3", n)
		}
	})

	t.Run("tx", func(t *testing.T) {
		env := newTestEnv(t, "?")
		writePost(t, ctx, env.store)

		err := env.store.Tx(ctx, "", func(tx xdb.Driver) error {
			for range 2 {
				writePost(t, ctx, tx.(*Store))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Tx: %v", err)
		}

		if n := env.db.prepareCount(insertPost); n != 1 {
			t.Errorf("prepares = %d, want 1", n)
		}
		if n := env.db.count(insertPost); n != 3 {
			t.Errorf("runs = %d, want 3", n)
		}
	})
}

func TestStmtCacheSkipsDDL(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	const ddl = "CREATE TABLE posts (id TEXT)"

	q, err := env.store.conn(ctx, "")
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	if _, err := q.ExecContext(ctx, ddl); err != nil {
		t.Fatalf("exec: %v", err)
	}
	err = env.store.write(ctx, "", func(q execer) error {
		_, err := q.ExecContext(ctx, ddl)
		return err
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	if n := env.db.prepareCount(ddl); n != 0 {
		t.Errorf("prepares = %d, want 0", n)
	}
	if n := env.db.count(ddl); n != 2 {
		t.Errorf("runs = %d, want 2", n)
	}
	if n := mainCache(env).len(); n != 0 {
		t.Errorf("cached = %d, want 0", n)
	}
}

func TestStmtCacheEvictsLeastRecentlyUsed(t *testing.T) {
	ctx := context.Background()
	fake := newFakeDB()
	db := fake.open()
	t.Cleanup(func() { _ = db.Close() })

	c := newStmtCache(db, 2)
	use := func(query string) {
		cs := c.acquire(ctx, query)
		if cs == nil {
			t.Fatalf("acquire(%q) = nil", query)
		}
		c.release(cs)
	}

	use("SELECT 1")
	use("SELECT 2")
	use("SELECT 1")
	use("SELECT 3")

	if n := c.len(); n != 2 {
		t.Errorf("cached = %d, want 2", n)
	}
	if n := fake.openStmtCount(); n != 2 {
		t.Errorf("open statements = %d, want 2", n)
	}

	use("SELECT 1")
	use("SELECT 2")
	if n := fake.prepareCount("SELECT 1"); n != 1 {
		t.Errorf("SELECT 1 prepares = %d, want 1 (kept)", n)
	}
	if n := fake.prepareCount("SELECT 2"); n != 2 {
		t.Errorf("SELECT 2 prepares = %d, want 2 (evicted)", n)
	}
}

func TestStmtCacheClosesInUseStatementOnRelease(t *testing.T) {
	ctx := context.Background()
	fake := newFakeDB()
	db := fake.open()
	t.Cleanup(func() { _ = db.Close() })

	c := newStmtCache(db, 1)
	held := c.acquire(ctx, "SELECT 1")
	if held == nil {
		t.Fatal("acquire = nil")
	}

	c.invalidate()
	if n := fake.openStmtCount(); n != 1 {
		t.Fatalf("open statements = %d, want 1 while in use", n)
	}

	if _, err := held.stmt.ExecContext(ctx); err != nil {
		t.Fatalf("exec on invalidated statement: %v", err)
	}

	c.release(held)
	if n := fake.openStmtCount(); n != 0 {
		t.Errorf("open statements = %d, want 0 after release", n)
	}
}

func TestStmtCacheDropsStatementPreparedDuringInvalidate(t *testing.T) {
	ctx := context.Background()
	fake := newFakeDB()
	db := fake.open()
	t.Cleanup(func() { _ = db.Close() })

	c := newStmtCache(db, 4)
	fake.onPrepare = func(string) { c.invalidate() }

	cs := c.acquire(ctx, "SELECT 1")
	if cs == nil {
		t.Fatal("acquire = nil")
	}
	if n := c.len(); n != 0 {
		t.Errorf("cached = %d, want 0", n)
	}

	c.release(cs)
	if n := fake.openStmtCount(); n != 0 {
		t.Errorf("open statements = %d, want 0", n)
	}
}

// TestStmtCacheClosesOutsideLock checks that no statement closes while the
// cache mutex is held. database/sql closes a statement under the lock of
// its connection, and a connection can hold that lock while it waits for a
// database lock that a transaction in the cache mutex holds.
func TestStmtCacheClosesOutsideLock(t *testing.T) {
	ctx := context.Background()
	fake := newFakeDB()
	db := fake.open()
	t.Cleanup(func() { _ = db.Close() })

	c := newStmtCache(db, 1)
	closes := 0
	fake.onClose = func(query string) {
		closes++
		if !c.mu.TryLock() {
			t.Errorf("statement %q closed while the cache mutex was held", query)
			return
		}
		c.mu.Unlock()
	}

	// A racing caller caches the query during the prepare, so the
	// duplicate closes.
	raced := false
	fake.onPrepare = func(query string) {
		if raced {
			return
		}
		raced = true
		c.release(c.acquire(ctx, query))
	}
	c.release(c.acquire(ctx, "SELECT 1"))
	fake.onPrepare = nil

	c.release(c.acquire(ctx, "SELECT 2")) // evicts SELECT 1
	c.invalidate()                        // closes SELECT 2
	c.release(c.acquire(ctx, "SELECT 3"))
	c.close() // closes SELECT 3

	if closes != 4 {
		t.Errorf("closes = %d, want 4", closes)
	}
}

// TestStmtTxClosesAfterTx checks that a statement that leaves the cache
// while a transaction holds it closes after the transaction ends. Closing it
// inside the transaction waits for the lock of each connection that
// prepared it, and such a connection can wait in BEGIN for the write lock of
// this transaction.
func TestStmtTxClosesAfterTx(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail=%v", fail), func(t *testing.T) {
			ctx := context.Background()
			env := newTestEnv(t, "?")
			writePost(t, ctx, env.store)

			closes := 0
			env.db.onClose = func(query string) {
				closes++
				if n := env.db.openTxCount(); n > 0 {
					t.Errorf("statement %q closed with %d open transactions", query, n)
				}
			}

			errFail := errors.New("fail")
			err := env.store.write(ctx, "", func(q execer) error {
				tx := q.(*stmtTx)
				cs := tx.lookup(insertPost)
				if cs == nil {
					t.Fatal("lookup = nil, want the cached statement")
				}
				mainCache(env).invalidate()
				tx.release(cs)

				if n := env.db.openStmtCount(); n != 1 {
					t.Errorf("open statements in tx = %d, want 1", n)
				}
				if fail {
					return errFail
				}
				return nil
			})
			if fail != errors.Is(err, errFail) {
				t.Fatalf("write: %v", err)
			}

			if closes != 1 {
				t.Errorf("closes = %d, want 1", closes)
			}
			if n := env.db.openStmtCount(); n != 0 {
				t.Errorf("open statements after tx = %d, want 0", n)
			}
		})
	}
}

func TestStmtCacheInvalidatedByDDL(t *testing.T) {
	ctx := context.Background()
	tags := xdb.Schema("tags", xdb.Field("label", xdb.String))
	plan := xdb.NewPlan("", []xdb.Change{
		xdb.NewChange(xdb.ChangeCreateSchema, mustURI(t, "users"), "", "create", false),
	}, []string{"CREATE TABLE users (...)"})

	tests := []struct {
		name string
		run  func(env *testEnv) error
		want int // cached statements after run
	}{
		{
			name: "DefineSchema",
			run: func(env *testEnv) error {
				return env.store.DefineSchema(ctx, tags)
			},
		},
		{
			name: "DeleteSchema",
			run: func(env *testEnv) error {
				env.db.define(t, tags)
				return env.store.DeleteSchema(ctx, mustURI(t, "tags"))
			},
		},
		{
			name: "ApplyPlan",
			run: func(env *testEnv) error {
				return env.store.ApplyPlan(ctx, plan, xdb.ApplyOptions{})
			},
		},
		{
			name: "ApplyPlan dry run",
			run: func(env *testEnv) error {
				return env.store.ApplyPlan(ctx, plan, xdb.ApplyOptions{DryRun: true})
			},
			want: 1,
		},
		{
			name: "DefineSchema in Tx",
			run: func(env *testEnv) error {
				return env.store.Tx(ctx, "", func(tx xdb.Driver) error {
					return tx.(*Store).DefineSchema(ctx, tags)
				})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t, "?")
			readPost(t, ctx, env.store)

			if err := tt.run(env); err != nil {
				t.Fatalf("run: %v", err)
			}

			if n := mainCache(env).len(); n != tt.want {
				t.Errorf("cached = %d, want %d", n, tt.want)
			}
			if n := env.db.openStmtCount(); n != tt.want {
				t.Errorf("open statements = %d, want %d", n, tt.want)
			}

			readPost(t, ctx, env.store)
			wantPrepares := 2 - tt.want
			if n := env.db.prepareCount(selectPost); n != wantPrepares {
				t.Errorf("prepares = %d, want %d", n, wantPrepares)
			}
		})
	}
}

func TestStmtCacheBypassedAfterDDLInTx(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	writePost(t, ctx, env.store)

	err := env.store.Tx(ctx, "", func(tx xdb.Driver) error {
		scoped := tx.(*Store)
		if err := scoped.DefineSchema(ctx, xdb.Schema("tags")); err != nil {
			return err
		}
		writePost(t, ctx, scoped)
		return nil
	})
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}

	if n := env.db.prepareCount(insertPost); n != 1 {
		t.Errorf("prepares = %d, want 1", n)
	}
	if n := env.db.count(insertPost); n != 2 {
		t.Errorf("runs = %d, want 2", n)
	}
	if n := mainCache(env).len(); n != 0 {
		t.Errorf("cached = %d, want 0 after DDL commit", n)
	}
}

func TestStoreCloseClosesStatements(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	readPost(t, ctx, env.store)
	writePost(t, ctx, env.store)

	if n := env.db.openStmtCount(); n != 2 {
		t.Fatalf("open statements = %d, want 2", n)
	}
	if err := env.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := env.db.openStmtCount(); n != 0 {
		t.Errorf("open statements = %d, want 0", n)
	}

	readPost(t, ctx, env.store)
	if n := env.db.prepareCount(selectPost); n != 1 {
		t.Errorf("prepares after Close = %d, want 1", n)
	}
}

func TestStmtCacheConcurrentUse(t *testing.T) {
	ctx := context.Background()
	fake := newFakeDB()
	db := fake.open()
	t.Cleanup(func() { _ = db.Close() })

	c := newStmtCache(db, 3)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 50 {
				if i%17 == 0 {
					c.invalidate()
				}

				query := fmt.Sprintf("SELECT %d", (g+i)%5)
				cs := c.acquire(ctx, query)
				if cs == nil {
					t.Errorf("acquire(%q) = nil", query)
					return
				}
				if _, err := cs.stmt.ExecContext(ctx); err != nil {
					t.Errorf("exec: %v", err)
				}
				c.release(cs)
			}
		})
	}
	wg.Wait()

	if n := c.len(); n > 3 {
		t.Errorf("cached = %d, want at most 3", n)
	}
	c.close()
	if n := fake.openStmtCount(); n != 0 {
		t.Errorf("open statements = %d, want 0", n)
	}
	if cs := c.acquire(ctx, "SELECT 1"); cs != nil {
		t.Error("acquire after close returned a statement")
	}
}
