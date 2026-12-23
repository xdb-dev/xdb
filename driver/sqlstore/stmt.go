package sqlstore

import (
	"container/list"
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"
)

// Prepared statements are cached per *sql.DB, so that a query shape is
// parsed and planned once per connection and run many times.
//
// Outside a transaction, [stmtDB] prepares a statement on its first use.
// Inside a transaction, [stmtTx] binds a cached statement to the
// transaction, but it never prepares one: a prepare on the *sql.DB takes a
// second connection, which deadlocks a single-connection database and cannot
// see the uncommitted tables of the transaction. stmtTx runs a miss directly
// and the store prepares the misses after the commit.
//
// Only DML is cached. DDL runs directly, and a committed schema change
// closes every cached statement of its database.

// maxCachedStmts bounds the prepared statements of one database.
const maxCachedStmts = 256

// cacheable reports whether query is DML that the cache may prepare.
func cacheable(query string) bool {
	head := strings.TrimSpace(query)
	end := strings.IndexFunc(head, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '('
	})
	if end >= 0 {
		head = head[:end]
	}

	switch strings.ToUpper(head) {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "WITH":
		return true
	}
	return false
}

// stmtCaches holds one [stmtCache] per database. Every tx-scoped [Store]
// shares the caches of its root store.
type stmtCaches struct {
	mu     sync.Mutex
	byDB   map[*sql.DB]*stmtCache
	closed bool
}

func newStmtCaches() *stmtCaches {
	return &stmtCaches{
		byDB: map[*sql.DB]*stmtCache{},
	}
}

// of returns the cache of db. After close it returns a closed cache, so
// every statement runs directly.
func (c *stmtCaches) of(db *sql.DB) *stmtCache {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		closed := newStmtCache(db, 0)
		closed.closed = true
		return closed
	}

	cache, ok := c.byDB[db]
	if !ok {
		cache = newStmtCache(db, maxCachedStmts)
		c.byDB[db] = cache
	}
	return cache
}

// close closes every cached statement of every database.
func (c *stmtCaches) close() {
	c.mu.Lock()
	caches := c.byDB
	c.byDB = nil
	c.closed = true
	c.mu.Unlock()

	for _, cache := range caches {
		cache.close()
	}
}

// stmtCache is a bounded, least-recently-used cache of the prepared
// statements of one database. It is safe for concurrent use.
type stmtCache struct {
	db  *sql.DB
	max int

	mu      sync.Mutex
	entries map[string]*list.Element // values are *cachedStmt
	order   *list.List               // most recently used first
	gen     uint64                   // incremented by invalidate
	closed  bool
}

// cachedStmt is one prepared statement. A statement that leaves the cache
// while a caller holds it closes when the last holder releases it.
type cachedStmt struct {
	query   string
	stmt    *sql.Stmt
	refs    int
	dropped bool
}

func newStmtCache(db *sql.DB, max int) *stmtCache {
	return &stmtCache{
		db:      db,
		max:     max,
		entries: map[string]*list.Element{},
		order:   list.New(),
	}
}

// len returns the number of cached statements.
func (c *stmtCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.entries)
}

// acquire returns the statement of query and prepares it on a miss. It
// returns nil when query is not cacheable, the prepare fails, or the cache
// is closed: the caller then runs query directly. The caller must pass a
// non-nil result to [stmtCache.release].
func (c *stmtCache) acquire(ctx context.Context, query string) *cachedStmt {
	if !cacheable(query) {
		return nil
	}
	if cs := c.lookup(query); cs != nil {
		return cs
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	gen := c.gen
	c.mu.Unlock()

	stmt, err := c.db.PrepareContext(ctx, query)
	if err != nil {
		return nil
	}
	return c.add(query, stmt, gen)
}

// add caches stmt, prepared for query at generation gen, and holds it. When
// another caller cached query first, add closes stmt and holds that one.
// When the cache is closed, add closes stmt and returns nil.
func (c *stmtCache) add(query string, stmt *sql.Stmt, gen uint64) *cachedStmt {
	c.mu.Lock()
	cs, unused := c.addLocked(query, stmt, gen)
	c.mu.Unlock()

	closeAll(unused)
	return cs
}

// addLocked is [stmtCache.add] under c.mu. It returns the statements that
// the caller must close after it unlocks c.mu.
func (c *stmtCache) addLocked(query string, stmt *sql.Stmt, gen uint64) (*cachedStmt, []*sql.Stmt) {
	if c.closed {
		return nil, []*sql.Stmt{stmt}
	}

	if elem, ok := c.entries[query]; ok {
		return c.holdLocked(elem), []*sql.Stmt{stmt}
	}

	cs := &cachedStmt{
		query: query,
		stmt:  stmt,
		refs:  1,
	}

	// An invalidate during the prepare may have changed the schema that
	// the statement was planned against: use it once, but do not cache it.
	stale := gen != c.gen
	if stale {
		cs.dropped = true
		return cs, nil
	}

	c.entries[query] = c.order.PushFront(cs)
	return cs, c.evictLocked()
}

// lookup returns the cached statement of query without preparing it, or nil
// on a miss. The caller must pass a non-nil result to [stmtCache.release].
func (c *stmtCache) lookup(query string) *cachedStmt {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.entries[query]
	if !ok {
		return nil
	}
	return c.holdLocked(elem)
}

func (c *stmtCache) holdLocked(elem *list.Element) *cachedStmt {
	c.order.MoveToFront(elem)

	cs := elem.Value.(*cachedStmt)
	cs.refs++
	return cs
}

// release returns cs to the cache, and closes it when it left the cache and
// no other caller holds it. Inside a transaction use [stmtTx.release].
func (c *stmtCache) release(cs *cachedStmt) {
	if c.unhold(cs) {
		_ = cs.stmt.Close()
	}
}

// unhold returns cs to the cache. It reports whether cs left the cache and
// no other caller holds it, so that the caller must close it.
func (c *stmtCache) unhold(cs *cachedStmt) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	cs.refs--
	return cs.dropped && cs.refs == 0
}

// warm prepares the queries that are not cached yet.
func (c *stmtCache) warm(ctx context.Context, queries []string) {
	for _, query := range queries {
		cs := c.acquire(ctx, query)
		if cs != nil {
			c.release(cs)
		}
	}
}

// evictLocked drops the least recently used statements over c.max. It
// returns the statements that the caller must close after it unlocks c.mu.
func (c *stmtCache) evictLocked() []*sql.Stmt {
	var unused []*sql.Stmt
	for len(c.entries) > c.max {
		oldest := c.order.Back()
		unused = c.dropLocked(oldest, unused)
	}
	return unused
}

// dropLocked removes elem from the cache. When no caller holds its
// statement, it appends the statement to unused for the caller to close
// after it unlocks c.mu.
func (c *stmtCache) dropLocked(elem *list.Element, unused []*sql.Stmt) []*sql.Stmt {
	cs := elem.Value.(*cachedStmt)
	c.order.Remove(elem)
	delete(c.entries, cs.query)

	cs.dropped = true
	if cs.refs == 0 {
		unused = append(unused, cs.stmt)
	}
	return unused
}

// invalidate drops every cached statement, such as after a schema change.
func (c *stmtCache) invalidate() {
	c.mu.Lock()
	c.gen++
	unused := c.dropAllLocked()
	c.mu.Unlock()

	closeAll(unused)
}

// close drops every cached statement and stops caching.
func (c *stmtCache) close() {
	c.mu.Lock()
	c.closed = true
	c.gen++
	unused := c.dropAllLocked()
	c.mu.Unlock()

	closeAll(unused)
}

func (c *stmtCache) dropAllLocked() []*sql.Stmt {
	var unused []*sql.Stmt
	for c.order.Len() > 0 {
		unused = c.dropLocked(c.order.Front(), unused)
	}
	return unused
}

// closeAll closes stmts. Call it without c.mu: database/sql closes a
// statement under the lock of each connection that prepared it, and a
// connection can hold that lock while it waits in BEGIN for a database lock
// that a transaction blocked on c.mu holds.
func closeAll(stmts []*sql.Stmt) {
	for _, stmt := range stmts {
		_ = stmt.Close()
	}
}

// stmtDB is the [execer] of a database outside a transaction. It runs
// cacheable statements through the cache of the database.
type stmtDB struct {
	db    *sql.DB
	cache *stmtCache
}

func (d stmtDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	cs := d.cache.acquire(ctx, query)
	if cs == nil {
		return d.db.ExecContext(ctx, query, args...)
	}
	defer d.cache.release(cs)

	return cs.stmt.ExecContext(ctx, args...)
}

// QueryContext returns the rows of query. The caller closes them.
func (d stmtDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	cs := d.cache.acquire(ctx, query)
	if cs == nil {
		return d.db.QueryContext(ctx, query, args...) //nolint:sqlclosecheck // the caller closes the rows
	}
	defer d.cache.release(cs)

	return cs.stmt.QueryContext(ctx, args...) //nolint:sqlclosecheck // the caller closes the rows
}

func (d stmtDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	cs := d.cache.acquire(ctx, query)
	if cs == nil {
		return d.db.QueryRowContext(ctx, query, args...)
	}
	defer d.cache.release(cs)

	return cs.stmt.QueryRowContext(ctx, args...)
}

// maxTxMisses bounds the queries that one transaction prepares after commit.
const maxTxMisses = 32

// stmtTx is the [execer] of a transaction. It binds cached statements to
// the transaction and records the cacheable misses for [stmtTx.warm].
type stmtTx struct {
	tx    *sql.Tx
	cache *stmtCache

	mu     sync.Mutex
	ddl    bool // a schema change ran; bypass the cache until the end
	misses []string
	unused []*sql.Stmt // released statements to close after the end
}

func newStmtTx(tx *sql.Tx, cache *stmtCache) *stmtTx {
	return &stmtTx{
		tx:    tx,
		cache: cache,
	}
}

// markDDL makes the rest of the transaction bypass the cache, because the
// cached statements may be planned against the old schema.
func (t *stmtTx) markDDL() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.ddl = true
}

// ranDDL reports whether a schema change ran in the transaction.
func (t *stmtTx) ranDDL() bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.ddl
}

// warm prepares the misses of the transaction. Call it after the commit,
// when the connection of the transaction is free.
func (t *stmtTx) warm(ctx context.Context) {
	t.mu.Lock()
	misses := t.misses
	t.misses = nil
	t.mu.Unlock()

	t.cache.warm(ctx, misses)
}

// release returns cs to the cache. When cs left the cache, release keeps it
// open until [stmtTx.closeUnused]: database/sql closes a statement under the
// lock of each connection that prepared it, and such a connection can wait
// in BEGIN for the write lock of this transaction.
func (t *stmtTx) release(cs *cachedStmt) {
	if !t.cache.unhold(cs) {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.unused = append(t.unused, cs.stmt)
}

// closeUnused closes the statements that the transaction released after
// they left the cache. Call it after the commit or the rollback.
func (t *stmtTx) closeUnused() {
	t.mu.Lock()
	unused := t.unused
	t.unused = nil
	t.mu.Unlock()

	closeAll(unused)
}

// lookup returns the cached statement of query, or nil when query runs
// directly on the transaction.
func (t *stmtTx) lookup(query string) *cachedStmt {
	if !cacheable(query) {
		return nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.ddl {
		return nil
	}

	cs := t.cache.lookup(query)
	if cs != nil {
		return cs
	}

	canRecord := len(t.misses) < maxTxMisses && !slices.Contains(t.misses, query)
	if canRecord {
		t.misses = append(t.misses, query)
	}
	return nil
}

// The bound statements of stmtTx come from tx.StmtContext. Each method
// closes its bound statement, which leaves the cached statement open, and
// then releases the cached statement.

func (t *stmtTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	cs := t.lookup(query)
	if cs == nil {
		return t.tx.ExecContext(ctx, query, args...)
	}
	defer t.release(cs)

	bound := t.tx.StmtContext(ctx, cs.stmt)
	defer func() { _ = bound.Close() }()

	return bound.ExecContext(ctx, args...)
}

// QueryContext returns the rows of query. The caller closes them.
func (t *stmtTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	cs := t.lookup(query)
	if cs == nil {
		return t.tx.QueryContext(ctx, query, args...) //nolint:sqlclosecheck // the caller closes the rows
	}
	defer t.release(cs)

	bound := t.tx.StmtContext(ctx, cs.stmt)
	defer func() { _ = bound.Close() }()

	return bound.QueryContext(ctx, args...) //nolint:sqlclosecheck // the caller closes the rows
}

func (t *stmtTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	cs := t.lookup(query)
	if cs == nil {
		return t.tx.QueryRowContext(ctx, query, args...)
	}
	defer t.release(cs)

	bound := t.tx.StmtContext(ctx, cs.stmt)
	defer func() { _ = bound.Close() }()

	return bound.QueryRowContext(ctx, args...)
}

var (
	_ execer = stmtDB{}
	_ execer = (*stmtTx)(nil)
)
