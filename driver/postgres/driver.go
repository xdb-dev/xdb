package postgres

import (
	"context"
	"fmt"
	"iter"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/xdb-dev/xdb"
)

// defaultPollInterval is the default fallback poll of Watch.
const defaultPollInterval = 2 * time.Second

// openTimeout bounds the connection check of [Open].
const openTimeout = 10 * time.Second

// Options holds resolved configuration for a Postgres [Driver].
type Options struct {
	DefaultNamespace string        // default "main"
	DatabasePrefix   string        // server mode only: database = prefix + namespace
	EventTTL         time.Duration // 0 keeps every event
	PollInterval     time.Duration // Watch fallback poll, default 2s

	poolHook func(*pgxpool.Config) // test hook on every pool config
}

// Option configures [Open].
type Option interface {
	apply(*Options)
}

// DefaultNamespace sets the Postgres database name used when a URI omits NS
// (default "main").
type DefaultNamespace string

func (ns DefaultNamespace) apply(o *Options) { o.DefaultNamespace = string(ns) }

// DatabasePrefix sets the prefix of every namespace database in server mode,
// so that several apps or test runs can share one server. The prefix must
// match [a-z0-9_]*.
type DatabasePrefix string

func (p DatabasePrefix) apply(o *Options) { o.DatabasePrefix = string(p) }

// EventTTL configures lazy retention for _xdb_events: each write deletes the
// events older than the TTL in its batch.
type EventTTL time.Duration

func (d EventTTL) apply(o *Options) { o.EventTTL = time.Duration(d) }

// WatchPollInterval sets how often Watch reads the event log when no
// notification arrives (default 2s).
type WatchPollInterval time.Duration

func (d WatchPollInterval) apply(o *Options) { o.PollInterval = time.Duration(d) }

// poolHook changes the config of every namespace pool, after [Open] applies
// its own settings.
type poolHook func(*pgxpool.Config)

func (h poolHook) apply(o *Options) { o.poolHook = h }

// resolveOptions applies opts over the defaults.
func resolveOptions(opts []Option) Options {
	o := Options{
		DefaultNamespace: "main",
		PollInterval:     defaultPollInterval,
	}
	for _, opt := range opts {
		if opt != nil {
			opt.apply(&o)
		}
	}
	return o
}

// timePrecision is the time resolution of TIMESTAMPTZ.
const timePrecision = time.Microsecond

// Driver implements [xdb.Driver], [xdb.TxDriver], [xdb.WalkDriver],
// [xdb.MigrationDriver], [xdb.WatchDriver], and [xdb.LogDriver] over native
// pgx pools, one pool per namespace database.
//
// Every repeated query runs as a server-side prepared statement that its
// connection caches. A write runs in one transaction, and sends its
// mutation, its _xdb_events row, the prune of expired events, and
// pg_notify as one [pgx.Batch].
//
// Postgres keeps times with microsecond precision, so Driver truncates every
// time attribute and link prop to microseconds before it writes. A written
// record then equals the record that a later read returns, in typed columns
// and in JSON documents alike.
type Driver struct {
	d       *dialect
	now     func() time.Time
	ns      *namespaces
	schemas *pgSchemaCaches
	tx      *txScope // nil outside [Driver.Tx]
}

// namespaces remembers which namespace pools are initialized. All tx-scoped
// drivers share the namespaces of their root driver.
type namespaces struct {
	mu     sync.Mutex
	inited map[*pgxpool.Pool]bool
}

type pgSchemaSig struct {
	count  int64
	revSum int64
}

type pgNSSchemaCache struct {
	gen  uint64
	sig  pgSchemaSig
	defs map[string]xdb.SchemaDef
}

// pgSchemaCaches holds an in-memory cache of parsed [xdb.SchemaDef]s per
// namespace pool, validated against the _xdb_schemas signature and guarded
// by a per-pool generation against concurrent invalidations.
type pgSchemaCaches struct {
	mu     sync.RWMutex
	byPool map[*pgxpool.Pool]*pgNSSchemaCache
}

func newPGSchemaCaches() *pgSchemaCaches {
	return &pgSchemaCaches{
		byPool: map[*pgxpool.Pool]*pgNSSchemaCache{},
	}
}

func (c *pgSchemaCaches) generation(pool *pgxpool.Pool) uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.byPool == nil {
		return 0
	}
	if ns := c.byPool[pool]; ns != nil {
		return ns.gen
	}
	return 0
}

func (c *pgSchemaCaches) get(pool *pgxpool.Pool, sig pgSchemaSig, name string) (xdb.SchemaDef, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.byPool == nil {
		return xdb.SchemaDef{}, false
	}
	ns := c.byPool[pool]
	if ns == nil || ns.sig != sig {
		return xdb.SchemaDef{}, false
	}
	def, ok := ns.defs[name]
	return def, ok
}

func (c *pgSchemaCaches) put(pool *pgxpool.Pool, gen uint64, sig pgSchemaSig, name string, def xdb.SchemaDef) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.byPool == nil {
		return
	}
	ns := c.byPool[pool]
	if ns == nil {
		if gen != 0 {
			return
		}
		ns = &pgNSSchemaCache{
			sig:  sig,
			defs: map[string]xdb.SchemaDef{},
		}
		c.byPool[pool] = ns
	}
	if ns.gen != gen {
		return
	}
	if ns.sig != sig || ns.defs == nil {
		ns.sig = sig
		ns.defs = map[string]xdb.SchemaDef{}
	}
	ns.defs[name] = def
}

func (c *pgSchemaCaches) invalidate(pool *pgxpool.Pool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.byPool == nil {
		return
	}
	ns := c.byPool[pool]
	if ns == nil {
		c.byPool[pool] = &pgNSSchemaCache{gen: 1}
		return
	}
	ns.gen++
	ns.defs = nil
}

func (c *pgSchemaCaches) close() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.byPool = nil
}

// txScope is the transaction of a tx-scoped [Driver].
type txScope struct {
	ns       string
	pool     *pgxpool.Pool
	tx       pgx.Tx
	migrated bool // a schema change ran, so the pool resets on commit
}

// querier is the query handle shared by *pgxpool.Pool and pgx.Tx, so that
// the same record, edge, and schema code runs inside and outside a
// transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

var (
	_ querier = (*pgxpool.Pool)(nil)
	_ querier = (pgx.Tx)(nil)
)

// Open connects to Postgres using dsn:
//   - A server DSN without a database path (e.g. "postgres://user@host:5432"):
//     one Postgres database per namespace.
//   - A database DSN (e.g. "postgres://user@host:5432/myapp"):
//     single-namespace mode (default ns only).
//
// Open checks the connection. Errors match [xdb.ErrInvalidArgument] for a
// bad DSN or option.
func Open(dsn string, opts ...Option) (*Driver, error) {
	d, err := newDialect(dsn, resolveOptions(opts))
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), openTimeout)
	defer cancel()

	if err := d.ping(ctx); err != nil {
		_ = d.Close()
		return nil, err
	}

	drv := &Driver{
		d:   d,
		now: now,
		ns: &namespaces{
			inited: map[*pgxpool.Pool]bool{},
		},
		schemas: newPGSchemaCaches(),
	}
	return drv, nil
}

// now returns the current time in UTC at [timePrecision], so that a written
// _updated equals the one that a later read returns.
func now() time.Time {
	return time.Now().UTC().Truncate(timePrecision)
}

// Close closes every namespace pool. Inside [Driver.Tx] it does nothing.
func (s *Driver) Close() error {
	if s.tx != nil {
		return nil
	}
	s.schemas.close()
	return s.d.Close()
}

// ListNamespaces returns the namespaces that hold an xdb catalog.
func (s *Driver) ListNamespaces(ctx context.Context) ([]string, error) {
	return s.d.ListNamespaces(ctx)
}

// Watch streams the change events of scope. A scope in an [xdb.ModeLog] schema
// streams the records of the log from its own table, and [xdb.IncludeLogs]
// merges those of every log into the events of a namespace. See the package
// doc.
func (s *Driver) Watch(ctx context.Context, scope xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	if opts.IncludeLogs && scope.Schema() == "" {
		return s.watchMerged(ctx, scope, opts)
	}
	return func(yield func(xdb.Event, error) bool) {
		isLog, err := s.watchesLog(ctx, scope)
		if err != nil {
			if ctx.Err() == nil {
				yield(xdb.Event{}, err)
			}
			return
		}

		events := s.d.Watch(ctx, scope, opts)
		if isLog {
			events = s.watchLog(ctx, scope, opts)
		}
		events(yield)
	}
}

// pool returns the initialized pool of namespace ns.
func (s *Driver) pool(ctx context.Context, ns string) (*pgxpool.Pool, error) {
	pool, err := s.d.DB(ctx, ns)
	if err != nil {
		return nil, err
	}

	s.ns.mu.Lock()
	defer s.ns.mu.Unlock()

	if s.ns.inited[pool] {
		return pool, nil
	}
	if err := s.d.InitNamespace(ctx, pool); err != nil {
		return nil, s.classify(err)
	}
	s.ns.inited[pool] = true
	return pool, nil
}

// conn returns the query handle of namespace ns: the transaction inside
// [Driver.Tx], or the namespace pool.
func (s *Driver) conn(ctx context.Context, ns string) (querier, error) {
	if s.tx == nil {
		return s.pool(ctx, ns)
	}
	if ns != s.tx.ns {
		return nil, crossNamespace(s.tx.ns, ns)
	}
	return s.tx.tx, nil
}

// write runs a record or edge write fn atomically on namespace ns. Outside
// [Driver.Tx] it opens a transaction and commits it. Inside it runs fn on
// the open transaction.
func (s *Driver) write(ctx context.Context, ns string, fn func(tx pgx.Tx) error) error {
	if s.tx != nil {
		if ns != s.tx.ns {
			return crossNamespace(s.tx.ns, ns)
		}
		return fn(s.tx.tx)
	}

	pool, err := s.pool(ctx, ns)
	if err != nil {
		return err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return s.classify(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if err := fn(tx); err != nil {
		return err
	}
	return s.classify(tx.Commit(ctx))
}

// migrate runs the schema change statements that plan returns, in one
// pipeline, atomically on namespace ns.
//
// DDL can change the result type of a cached prepared statement. So after a
// change, the connection that ran it drops its prepared statements, and the
// pool closes its other connections once the change commits.
func (s *Driver) migrate(ctx context.Context, ns string, plan func(tx pgx.Tx) ([]string, error)) error {
	if s.tx != nil {
		if ns != s.tx.ns {
			return crossNamespace(s.tx.ns, ns)
		}
		ran, err := s.runPlan(ctx, s.tx.tx, plan)
		if err != nil || !ran {
			return err
		}
		s.tx.migrated = true
		return s.classify(s.tx.tx.Conn().DeallocateAll(ctx))
	}

	pool, err := s.pool(ctx, ns)
	if err != nil {
		return err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return s.classify(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	ran, err := s.runPlan(ctx, tx, plan)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return s.classify(err)
	}
	if ran {
		pool.Reset()
		s.schemas.invalidate(pool)
	}
	return nil
}

// runPlan runs the statements of plan on tx and reports whether there were
// any.
func (s *Driver) runPlan(ctx context.Context, tx pgx.Tx, plan func(tx pgx.Tx) ([]string, error)) (bool, error) {
	stmts, err := plan(tx)
	if err != nil {
		return false, err
	}
	if len(stmts) == 0 {
		return false, nil
	}
	if err := execPipeline(ctx, tx, stmts); err != nil {
		return false, s.classify(err)
	}
	return true, nil
}

// Tx runs fn inside one transaction on namespace ns. The [xdb.Driver] passed
// to fn is a tx-scoped [Driver] with the same record, edge, and schema
// methods. Touching another namespace returns [xdb.ErrCrossNamespaceTx], and
// a nested Tx on the same namespace returns [xdb.ErrUnsupported].
//
// The transaction is one pgx connection, so fn must not use the driver from
// several goroutines at once.
func (s *Driver) Tx(ctx context.Context, ns string, fn func(tx xdb.Driver) error) error {
	if s.tx != nil {
		if ns != s.tx.ns {
			return crossNamespace(s.tx.ns, ns)
		}
		return newError(xdb.CodeUnsupported, xdb.ErrUnsupported, "", "nested transactions are not supported")
	}

	pool, err := s.pool(ctx, ns)
	if err != nil {
		return err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return s.classify(err)
	}

	scope := &txScope{
		ns:   ns,
		pool: pool,
		tx:   tx,
	}
	scoped := &Driver{
		d:       s.d,
		now:     s.now,
		ns:      s.ns,
		schemas: s.schemas,
		tx:      scope,
	}

	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(context.Background())
		}
	}()

	if err := fn(scoped); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return s.classify(err)
	}
	committed = true

	if scope.migrated {
		pool.Reset()
		s.schemas.invalidate(pool)
	}
	return nil
}

// --- Time precision ---

// truncateTimes returns rec with every time attribute truncated to
// [timePrecision].
func truncateTimes(rec xdb.Record) (xdb.Record, error) {
	for name, v := range rec.Attrs() {
		t, changed := truncateTime(v)
		if !changed {
			continue
		}

		var err error
		rec, err = rec.With(name, t)
		if err != nil {
			return xdb.Record{}, err
		}
	}
	return rec, nil
}

// truncateProps returns props with every time value truncated to
// [timePrecision].
func truncateProps(props []xdb.AttrValue) ([]xdb.AttrValue, error) {
	out := make([]xdb.AttrValue, 0, len(props))
	for _, p := range props {
		v, changed := truncateTime(p.Value())
		if !changed {
			out = append(out, p)
			continue
		}
		av, err := xdb.NewAttrValue(p.Name(), v)
		if err != nil {
			return nil, err
		}
		out = append(out, av)
	}
	return out, nil
}

// truncateTime truncates a time value to [timePrecision] and reports whether
// it changed.
func truncateTime(v xdb.Value) (xdb.Value, bool) {
	if v.Kind() != xdb.Time {
		return v, false
	}
	t, err := v.AsTime()
	if err != nil {
		return v, false
	}

	cut := t.Truncate(timePrecision)
	if cut.Equal(t) {
		return v, false
	}
	return xdb.TimeVal(cut), true
}

// --- Errors ---

func newError(code xdb.ErrorCode, sentinel error, uri, format string, args ...any) *xdb.Error {
	return &xdb.Error{
		Code:    code,
		Message: fmt.Sprintf(format, args...),
		URI:     uri,
		Err:     sentinel,
	}
}

func invalidArg(format string, args ...any) error {
	return invalidArgument("", format, args...)
}

func invalidArgument(uri, format string, args ...any) error {
	return newError(xdb.CodeInvalidArgument, xdb.ErrInvalidArgument, uri, format, args...)
}

func notFound(uri, format string, args ...any) error {
	return newError(xdb.CodeNotFound, xdb.ErrNotFound, uri, format, args...)
}

func conflict(uri string, want int64) error {
	return newError(xdb.CodeConflict, xdb.ErrConflict, uri, "stored version does not match %d", want)
}

func schemaViolation(uri, format string, args ...any) error {
	return newError(xdb.CodeSchemaViolation, xdb.ErrSchemaViolation, uri, format, args...)
}

func crossNamespace(txNS, ns string) error {
	return newError(
		xdb.CodeCrossNamespaceTx,
		xdb.ErrCrossNamespaceTx,
		"",
		"transaction on namespace %q cannot touch namespace %q",
		txNS,
		ns,
	)
}

// classify maps a Postgres error through [dialect.ClassifyError]. It returns
// nil for a nil err.
func (s *Driver) classify(err error) error {
	if err == nil {
		return nil
	}
	return s.d.ClassifyError(err)
}

var (
	_ xdb.Driver           = (*Driver)(nil)
	_ xdb.TxDriver         = (*Driver)(nil)
	_ xdb.WalkDriver       = (*Driver)(nil)
	_ xdb.MigrationDriver  = (*Driver)(nil)
	_ xdb.WatchDriver      = (*Driver)(nil)
	_ xdb.BatchGetDriver   = (*Driver)(nil)
	_ xdb.BatchWriteDriver = (*Driver)(nil)
	_ xdb.LogDriver        = (*Driver)(nil)
)
