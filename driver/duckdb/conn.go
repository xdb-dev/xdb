package duckdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/duckdb/duckdb-go/v2"
)

// writeLock admits one write transaction at a time to one database.
type writeLock chan struct{}

func newWriteLock() writeLock { return make(writeLock, 1) }

func (l writeLock) acquire(ctx context.Context) error {
	select {
	case l <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l writeLock) release() { <-l }

// fileLocks holds the [writeLock] of each database file by absolute path,
// because drivers that open one file share one DuckDB instance.
var fileLocks sync.Map

func fileLock(path string) writeLock {
	lock, _ := fileLocks.LoadOrStore(path, newWriteLock())
	return lock.(writeLock)
}

// connector opens connections that take the [writeLock] in BEGIN.
type connector struct {
	*duckdb.Connector
	lock       writeLock
	quoteNames bool // the queries come from [sqlstore.Store], see [quoteNames]
}

func newConnector(dsn string, lock writeLock) (*connector, error) {
	initConn := func(c driver.ExecerContext) error {
		_, err := c.ExecContext(context.Background(), "SET TimeZone = 'UTC'", nil)
		return err
	}
	inner, err := duckdb.NewConnector(dsn, initConn)
	if err != nil {
		return nil, err
	}
	return &connector{Connector: inner, lock: lock}, nil
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	dc, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &conn{Conn: dc.(*duckdb.Conn), lock: c.lock, quoteNames: c.quoteNames}, nil
}

// conn is a DuckDB connection with serialized transactions and with JSON
// columns that scan as text.
type conn struct {
	*duckdb.Conn
	lock       writeLock
	quoteNames bool

	mu     sync.Mutex // guards the open transaction against [conn.inTx]
	open   bool
	locked bool  // the open transaction holds the write lock
	fail   error // makes the open transaction roll back on commit
}

// connKey is the context key of a *connRef.
type connKey struct{}

// connRef receives the connection of the transaction that begins with its
// context, so that [Driver.Tx] can run bulk writes on it.
type connRef struct {
	conn *conn
}

// BeginTx waits for the write lock, then begins a transaction. The end of
// the transaction releases the lock. A read-only transaction is a snapshot for
// [sqlstore.Store] and takes no lock. DuckDB does not enforce that it only
// reads.
func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	writes := !opts.ReadOnly
	opts.ReadOnly = false // duckdb-go rejects it
	if writes {
		if err := c.lock.acquire(ctx); err != nil {
			return nil, err
		}
	}

	tx, err := c.Conn.BeginTx(ctx, opts)
	if err != nil {
		if writes {
			c.lock.release()
		}
		return nil, err
	}

	c.mu.Lock()
	c.open = true
	c.locked = writes
	c.fail = nil
	c.mu.Unlock()

	if ref, ok := ctx.Value(connKey{}).(*connRef); ok {
		ref.conn = c
	}
	return &connTx{conn: c, tx: tx}, nil
}

// inTx runs fn on the bare connection while its transaction stays open. It
// returns [sql.ErrTxDone] when the transaction ended, such as after its
// context ended: fn would then write outside of a transaction.
func (c *conn) inTx(fn func(dc *duckdb.Conn) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.open {
		return sql.ErrTxDone
	}
	return fn(c.Conn)
}

// failTx makes the commit of the open transaction roll back and return err.
func (c *conn) failTx(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.fail = err
}

type connTx struct {
	conn *conn
	tx   driver.Tx
}

func (t *connTx) Commit() error {
	t.conn.mu.Lock()
	defer t.end()

	if err := t.conn.fail; err != nil {
		_ = t.tx.Rollback()
		return err
	}
	return t.tx.Commit()
}

func (t *connTx) Rollback() error {
	t.conn.mu.Lock()
	defer t.end()

	return t.tx.Rollback()
}

func (t *connTx) end() {
	locked := t.conn.locked
	t.conn.open = false
	t.conn.locked = false
	t.conn.mu.Unlock()
	if locked {
		t.conn.lock.release()
	}
}

// ExecContext runs a statement that returns no rows.
func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.quoteNames {
		query = quoteNames(query)
	}
	return c.Conn.ExecContext(ctx, query, args)
}

// QueryContext makes database/sql prepare the query, so that every query
// passes through [conn.PrepareContext].
func (c *conn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, driver.ErrSkip
}

// PrepareContext prepares query. It adapts a SELECT in two ways:
//
//   - A JSON column returns its text. duckdb-go parses JSON into Go maps and
//     float64 values, which loses the precision of large numbers.
//   - The final LIMIT is capped, see [capLimit].
func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.quoteNames {
		query = quoteNames(query)
	}
	query = capLimit(query)
	stmt, err := c.Conn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}

	textQuery, ok, err := jsonAsText(stmt.(*duckdb.Stmt), query)
	if err != nil {
		_ = stmt.Close()
		return nil, err
	}
	if !ok {
		return stmt, nil
	}
	if err := stmt.Close(); err != nil {
		return nil, err
	}
	return c.Conn.PrepareContext(ctx, textQuery)
}

// maxLimit is the largest LIMIT that DuckDB accepts.
const maxLimit = "4611686018427387903"

var limitClause = regexp.MustCompile(` LIMIT (\$\d+) OFFSET (\$\d+)$`)

// capLimit caps the LIMIT parameter at the end of query. [sqlstore.Store]
// binds [math.MaxInt64] for no limit, and DuckDB rejects it.
func capLimit(query string) string {
	return limitClause.ReplaceAllString(query, " LIMIT least($1, "+maxLimit+") OFFSET $2")
}

// jsonAsText returns query with its JSON columns cast to text. It reports
// false when query needs no change.
func jsonAsText(stmt *duckdb.Stmt, query string) (string, bool, error) {
	typ, err := stmt.StatementType()
	if err != nil {
		return "", false, err
	}
	query = strings.TrimRight(query, "; \t\r\n")
	isSingleSelect := typ == duckdb.STATEMENT_TYPE_SELECT && !strings.Contains(query, ";")
	if !isSingleSelect {
		return "", false, nil
	}

	n, err := stmt.ColumnCount()
	if err != nil {
		return "", false, err
	}

	// Column names can repeat, such as in a join, so the outer SELECT uses
	// positional aliases and gives each column its name again.
	aliases := make([]string, n)
	cols := make([]string, n)
	hasJSON := false
	for i := range n {
		info, err := stmt.ColumnTypeInfo(i)
		if err != nil {
			// The type is unsupported here, and the query itself reports it.
			return "", false, nil //nolint:nilerr // keep the original query
		}
		name, err := stmt.ColumnName(i)
		if err != nil {
			return "", false, err
		}

		aliases[i] = "c" + strconv.Itoa(i)
		cols[i] = aliases[i]
		if info.Alias() == "JSON" {
			cols[i] = "CAST(" + aliases[i] + " AS TEXT)"
			hasJSON = true
		}
		cols[i] += ` AS "` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
	if !hasJSON {
		return "", false, nil
	}

	text := fmt.Sprintf(
		"SELECT %s FROM (%s\n) AS q (%s)",
		strings.Join(cols, ", "),
		query,
		strings.Join(aliases, ", "),
	)
	return text, true, nil
}

var (
	_ driver.QueryerContext     = (*conn)(nil)
	_ driver.ExecerContext      = (*conn)(nil)
	_ driver.ConnPrepareContext = (*conn)(nil)
	_ driver.ConnBeginTx        = (*conn)(nil)
	_ driver.NamedValueChecker  = (*conn)(nil)
)
