package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"iter"
	"sync"
	"time"

	"github.com/xdb-dev/xdb"
)

var errNamespaceNotFound = errors.New("sqlstore: namespace not found")

// execer is the query handle shared by *sql.DB and *sql.Tx, and by their
// statement-caching forms [stmtDB] and [stmtTx], so that the same record,
// edge, and schema code runs inside and outside a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var (
	_ execer = (*sql.DB)(nil)
	_ execer = (*sql.Tx)(nil)
)

// Store implements [xdb.Driver], [xdb.TxDriver], [xdb.WalkDriver],
// [xdb.MigrationDriver], and [xdb.WatchDriver] over any [Dialect].
//
// Each namespace is its own database. Every write runs in one transaction
// that also appends one row to _xdb_events and calls [Dialect.AfterWriteTx].
type Store struct {
	dialect Dialect
	now     func() time.Time
	ns      *namespaces
	stmts   *stmtCaches
	schemas *schemaCaches
	tx      *txScope // nil outside [Store.Tx]
}

// namespaces remembers which namespace databases are initialized. All
// tx-scoped stores share the namespaces of their root store.
type namespaces struct {
	mu     sync.Mutex
	inited map[*sql.DB]bool
}

// txScope is the transaction of a tx-scoped [Store].
type txScope struct {
	ns    string
	db    *sql.DB
	tx    *sql.Tx
	q     *stmtTx
	mu    sync.Mutex
	wrote bool
}

// New constructs a shared SQL driver over d.
func New(d Dialect) *Store {
	return &Store{
		dialect: d,
		now:     time.Now,
		ns: &namespaces{
			inited: map[*sql.DB]bool{},
		},
		stmts:   newStmtCaches(),
		schemas: newSchemaCaches(),
	}
}

// Close closes the cached prepared statements and the dialect. Inside
// [Store.Tx] it does nothing.
func (s *Store) Close() error {
	if s.tx != nil {
		return nil
	}
	s.schemas.close()
	s.stmts.close()
	return s.dialect.Close()
}

// ListNamespaces returns the namespaces of the dialect.
func (s *Store) ListNamespaces(ctx context.Context) ([]string, error) {
	return s.dialect.ListNamespaces(ctx)
}

// Watch streams change events through [Dialect.Watch].
func (s *Store) Watch(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	return s.dialect.Watch(ctx, scope, opts)
}

// db returns the initialized database of namespace ns.
func (s *Store) db(ctx context.Context, ns string) (*sql.DB, error) {
	db, err := s.dialect.DB(ctx, ns)
	if err != nil {
		return nil, err
	}

	s.ns.mu.Lock()
	defer s.ns.mu.Unlock()

	if s.ns.inited[db] {
		return db, nil
	}
	if err := s.dialect.InitNamespace(ctx, db); err != nil {
		return nil, s.classify(err)
	}
	s.ns.inited[db] = true
	return db, nil
}

// readConn returns a query handle for a read-only operation on namespace ns.
// When the dialect implements [NamespaceChecker] and ns does not exist yet,
// it returns [errNamespaceNotFound] without creating a database file.
func (s *Store) readConn(ctx context.Context, ns string) (execer, error) {
	if s.tx == nil {
		if nc, ok := s.dialect.(NamespaceChecker); ok {
			exists, err := nc.HasNamespace(ns)
			if err != nil {
				return nil, err
			}
			if !exists {
				return nil, errNamespaceNotFound
			}
		}
	}
	return s.conn(ctx, ns)
}

// hasNamespace reports whether ns exists (always true inside a tx or when the
// dialect does not implement [NamespaceChecker]).
func (s *Store) hasNamespace(ns string) bool {
	if s.tx != nil {
		return true
	}
	if nc, ok := s.dialect.(NamespaceChecker); ok {
		exists, err := nc.HasNamespace(ns)
		if err != nil {
			return true // let the write path surface the dialect error
		}
		return exists
	}
	return true
}

// conn returns the query handle of namespace ns: the transaction inside
// [Store.Tx], or the namespace database.
func (s *Store) conn(ctx context.Context, ns string) (execer, error) {
	if s.tx == nil {
		db, err := s.db(ctx, ns)
		if err != nil {
			return nil, err
		}
		q := stmtDB{
			db:    db,
			cache: s.stmts.of(db),
		}
		return q, nil
	}
	if ns != s.tx.ns {
		return nil, crossNamespace(s.tx.ns, ns)
	}
	return s.tx.q, nil
}

// write runs a record or edge write fn atomically on namespace ns. Outside
// [Store.Tx] it opens a transaction, calls [Dialect.AfterWriteTx], and
// commits. Inside it runs fn on the open transaction, and [Store.Tx] calls
// AfterWriteTx once before commit.
func (s *Store) write(ctx context.Context, ns string, fn func(q execer) error) error {
	return s.atomic(ctx, ns, true, fn)
}

// migrate runs a schema change fn atomically on namespace ns. It appends no
// event, so it skips [Dialect.AfterWriteTx]. fn runs on the bare
// transaction, and the commit closes the cached statements of ns.
func (s *Store) migrate(ctx context.Context, ns string, fn func(q execer) error) error {
	return s.atomic(ctx, ns, false, fn)
}

func (s *Store) atomic(ctx context.Context, ns string, notify bool, fn func(q execer) error) error {
	if s.tx != nil {
		return s.atomicInTx(ns, notify, fn)
	}

	db, err := s.db(ctx, ns)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return s.classify(err)
	}
	cache := s.stmts.of(db)
	q := newStmtTx(tx, cache)
	defer func() {
		_ = tx.Rollback()
		q.closeUnused()
	}()

	if !notify {
		if err := fn(tx); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return s.classify(err)
		}
		cache.invalidate()
		s.schemas.invalidate(db)
		return nil
	}

	if err := fn(q); err != nil {
		return err
	}
	if err := s.dialect.AfterWriteTx(ctx, tx); err != nil {
		return s.classify(err)
	}
	if err := tx.Commit(); err != nil {
		return s.classify(err)
	}
	q.warm(ctx)
	return nil
}

// atomicInTx runs fn on the open transaction of a tx-scoped store.
func (s *Store) atomicInTx(ns string, notify bool, fn func(q execer) error) error {
	if ns != s.tx.ns {
		return crossNamespace(s.tx.ns, ns)
	}

	if !notify {
		s.tx.q.markDDL()
		return fn(s.tx.tx)
	}

	if err := fn(s.tx.q); err != nil {
		return err
	}
	s.tx.mu.Lock()
	s.tx.wrote = true
	s.tx.mu.Unlock()
	return nil
}

// Tx runs fn inside one transaction on namespace ns. The [xdb.Driver] passed
// to fn is a tx-scoped [Store] with the same record, edge, and schema
// methods. Touching another namespace returns [xdb.ErrCrossNamespaceTx], and
// a nested Tx on the same namespace returns [xdb.ErrUnsupported].
func (s *Store) Tx(ctx context.Context, ns string, fn func(tx xdb.Driver) error) (err error) {
	if s.tx != nil {
		if ns != s.tx.ns {
			return crossNamespace(s.tx.ns, ns)
		}
		return newError(xdb.CodeUnsupported, xdb.ErrUnsupported, "", "nested transactions are not supported")
	}

	db, err := s.db(ctx, ns)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return s.classify(err)
	}

	cache := s.stmts.of(db)
	scope := &txScope{
		ns: ns,
		db: db,
		tx: tx,
		q:  newStmtTx(tx, cache),
	}
	scoped := &Store{
		dialect: s.dialect,
		now:     s.now,
		ns:      s.ns,
		stmts:   s.stmts,
		schemas: s.schemas,
		tx:      scope,
	}

	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
		scope.q.closeUnused()
	}()

	if err := fn(scoped); err != nil {
		return err
	}

	if scope.wrote {
		if err := s.dialect.AfterWriteTx(ctx, tx); err != nil {
			return s.classify(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return s.classify(err)
	}
	committed = true

	if scope.q.ranDDL() {
		cache.invalidate()
		s.schemas.invalidate(db)
		return nil
	}
	scope.q.warm(ctx)
	return nil
}

var (
	_ xdb.Driver           = (*Store)(nil)
	_ xdb.TxDriver         = (*Store)(nil)
	_ xdb.WalkDriver       = (*Store)(nil)
	_ xdb.MigrationDriver  = (*Store)(nil)
	_ xdb.WatchDriver      = (*Store)(nil)
	_ xdb.BatchGetDriver   = (*Store)(nil)
	_ xdb.BatchWriteDriver = (*Store)(nil)
)
