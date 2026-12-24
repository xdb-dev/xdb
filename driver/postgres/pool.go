package postgres

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// maintenanceDB is the database that server mode connects to when it lists
// and creates namespace databases.
const maintenanceDB = "postgres"

// statementCacheCapacity is the number of prepared statements that each
// connection keeps. A DSN with statement_cache_capacity overrides it.
const statementCacheCapacity = 512

// dialect owns the namespace databases: one pgxpool per database, created
// on first use. It also holds the Postgres types, expressions, and DDL.
type dialect struct {
	base   *pgxpool.Config
	single string // the database of single-namespace mode, "" in server mode
	opts   Options

	mu     sync.Mutex
	pools  map[string]*pgxpool.Pool // by database name
	closed bool
}

// newDialect parses dsn without connecting. Every pool caches its prepared
// statements: the default query exec mode is
// [pgx.QueryExecModeCacheStatement] unless the DSN sets
// default_query_exec_mode.
func newDialect(dsn string, o Options) (*dialect, error) {
	single, err := dsnDatabase(dsn)
	if err != nil {
		return nil, err
	}

	if !validPrefix(o.DatabasePrefix) {
		return nil, invalidArg("database prefix %q must match [a-z0-9_]*", o.DatabasePrefix)
	}
	if o.DefaultNamespace == "" {
		return nil, invalidArg("default namespace must not be empty")
	}

	base, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, invalidArg("invalid DSN: %v", err)
	}

	if !strings.Contains(dsn, "default_query_exec_mode") {
		base.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	}
	if !strings.Contains(dsn, "statement_cache_capacity") {
		base.ConnConfig.StatementCacheCapacity = statementCacheCapacity
	}
	if o.poolHook != nil {
		o.poolHook(base)
	}

	d := &dialect{
		base:   base,
		single: single,
		opts:   o,
		pools:  map[string]*pgxpool.Pool{},
	}
	return d, nil
}

// dsnDatabase returns the database that dsn names, or "" for a server DSN.
// dsn is a postgres:// URL or a keyword/value string.
func dsnDatabase(dsn string) (string, error) {
	isURL := strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
	if isURL {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", invalidArg("invalid DSN: %v", err)
		}
		return strings.TrimPrefix(u.Path, "/"), nil
	}

	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return "", invalidArg("invalid DSN: %v", err)
	}
	if !strings.Contains(dsn, "dbname") {
		return "", nil
	}
	return cfg.Database, nil
}

func validPrefix(p string) bool {
	for i := range len(p) {
		c := p[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func (d *dialect) Name() string { return "postgres" }

// database returns the database name of namespace ns.
// Errors match [xdb.ErrUnsupported] for a named namespace in
// single-namespace mode, or [xdb.ErrInvalidArgument] for a name longer than
// Postgres keeps.
func (d *dialect) database(ns string) (string, error) {
	if ns == "" {
		ns = d.opts.DefaultNamespace
	}

	if d.single != "" {
		if ns != d.opts.DefaultNamespace {
			return "", &xdb.Error{
				Code:    xdb.CodeUnsupported,
				Message: fmt.Sprintf("database %q serves only the default namespace, not %q", d.single, ns),
				Err:     xdb.ErrUnsupported,
			}
		}
		return d.single, nil
	}

	name := d.opts.DatabasePrefix + ns
	if len(name) > maxIdentLen {
		return "", invalidArg("database name %q is longer than %d bytes", name, maxIdentLen)
	}
	return name, nil
}

// config returns the config of one connection to database name.
func (d *dialect) config(name string) *pgx.ConnConfig {
	cfg := d.base.ConnConfig.Copy()
	cfg.Database = name
	return cfg
}

// poolConfig returns the pool config of database name.
func (d *dialect) poolConfig(name string) *pgxpool.Config {
	cfg := d.base.Copy()
	cfg.ConnConfig.Database = name
	return cfg
}

// ping checks that the server, or the single database, answers.
func (d *dialect) ping(ctx context.Context) error {
	name := d.single
	if name == "" {
		name = maintenanceDB
	}

	conn, err := pgx.ConnectConfig(ctx, d.config(name))
	if err != nil {
		return fmt.Errorf("postgres: connect to %s: %w", name, err)
	}
	return conn.Close(ctx)
}

// DB returns the pool of the database of namespace ns. In server mode it
// creates the database when it does not exist.
func (d *dialect) DB(ctx context.Context, ns string) (*pgxpool.Pool, error) {
	name, err := d.database(ns)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil, errors.New("postgres: driver is closed")
	}
	if pool, ok := d.pools[name]; ok {
		return pool, nil
	}

	if d.single == "" {
		if err := d.createDatabase(ctx, name); err != nil {
			return nil, err
		}
	}

	pool, err := pgxpool.NewWithConfig(ctx, d.poolConfig(name))
	if err != nil {
		return nil, fmt.Errorf("postgres: pool for %s: %w", name, err)
	}
	d.pools[name] = pool
	return pool, nil
}

// SQLSTATE codes that createDatabase tolerates.
const (
	codeDuplicateDatabase = "42P04"
	codeObjectInUse       = "55006" // template1 is busy with another CREATE DATABASE
)

// createDatabase creates database name unless it exists. A concurrent
// creation by another process is not an error.
func (d *dialect) createDatabase(ctx context.Context, name string) error {
	conn, err := pgx.ConnectConfig(ctx, d.config(maintenanceDB))
	if err != nil {
		return fmt.Errorf("postgres: connect to %s: %w", maintenanceDB, err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	var exists bool
	err = conn.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)",
		name,
	).Scan(&exists)
	if err != nil {
		return fmt.Errorf("postgres: look up database %s: %w", name, err)
	}
	if exists {
		return nil
	}

	const attempts = 5
	for i := range attempts {
		_, err = conn.Exec(ctx, "CREATE DATABASE "+quoteIdent(name))
		switch pgCode(err) {
		case "", codeDuplicateDatabase:
			return nil
		case codeObjectInUse:
			time.Sleep(time.Duration(i+1) * 50 * time.Millisecond)
			continue
		}
		break
	}
	return fmt.Errorf("postgres: create database %s: %w", name, err)
}

// pgCode returns the SQLSTATE of err, or "" for nil or a non-Postgres error.
func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	if err != nil {
		return "?"
	}
	return ""
}

// ListNamespaces returns the default namespace in single-namespace mode. In
// server mode it returns the databases with the prefix that hold an xdb
// catalog, without the prefix.
func (d *dialect) ListNamespaces(ctx context.Context) ([]string, error) {
	if d.single != "" {
		return []string{d.opts.DefaultNamespace}, nil
	}

	conn, err := pgx.ConnectConfig(ctx, d.config(maintenanceDB))
	if err != nil {
		return nil, fmt.Errorf("postgres: connect to %s: %w", maintenanceDB, err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	rows, err := conn.Query(ctx,
		"SELECT datname FROM pg_database"+
			" WHERE NOT datistemplate AND datallowconn"+
			" AND left(datname, length($1::text)) = $1::text"+
			" ORDER BY datname",
		d.opts.DatabasePrefix,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: list databases: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("postgres: list databases: %w", err)
	}

	var out []string
	for _, name := range names {
		ns := strings.TrimPrefix(name, d.opts.DatabasePrefix)
		if ns == "" || !d.hasCatalog(ctx, name) {
			continue
		}
		out = append(out, ns)
	}
	slices.Sort(out)
	return out, nil
}

// hasCatalog reports whether database name has an _xdb_schemas table. A
// database that refuses the connection has none.
func (d *dialect) hasCatalog(ctx context.Context, name string) bool {
	conn, err := pgx.ConnectConfig(ctx, d.config(name))
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close(context.Background()) }()

	var found bool
	err = conn.QueryRow(ctx, "SELECT to_regclass('"+sqlstore.SchemasTable+"') IS NOT NULL").Scan(&found)
	return err == nil && found
}

// initLockKey is the advisory lock that serializes InitNamespace across
// processes, so that concurrent CREATE ... IF NOT EXISTS cannot collide.
const initLockKey = 0x78646200 // "xdb\0"

// InitNamespace creates the _xdb_schemas and _xdb_logs catalogs and the
// _xdb_events log in one transaction and one pipeline.
func (d *dialect) InitNamespace(ctx context.Context, pool *pgxpool.Pool) error {
	stmts := []string{
		"SELECT pg_advisory_xact_lock(" + fmt.Sprint(initLockKey) + ")",
		"CREATE TABLE IF NOT EXISTS " + sqlstore.SchemasTable + " (\n" +
			"  name TEXT PRIMARY KEY,\n" +
			"  revision BIGINT NOT NULL DEFAULT 1,\n" +
			"  def JSONB NOT NULL\n" +
			")",
		"CREATE TABLE IF NOT EXISTS " + sqlstore.EventsTable + " (\n" +
			"  seq BIGSERIAL PRIMARY KEY,\n" +
			"  txid XID8 NOT NULL DEFAULT pg_current_xact_id(),\n" +
			"  op TEXT NOT NULL,\n" +
			"  uri TEXT NOT NULL,\n" +
			"  version BIGINT,\n" +
			"  data JSONB,\n" +
			"  ts TIMESTAMPTZ NOT NULL DEFAULT now()\n" +
			")",
		"CREATE TABLE IF NOT EXISTS " + logsTable + " (\n" +
			"  schema TEXT PRIMARY KEY,\n" +
			"  last_ts TIMESTAMPTZ\n" +
			")",
		"CREATE INDEX IF NOT EXISTS ix_xdb_events_txid ON " + sqlstore.EventsTable + " (txid)",
		"CREATE INDEX IF NOT EXISTS ix_xdb_events_ts ON " + sqlstore.EventsTable + " (ts)",
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if err := execPipeline(ctx, tx, stmts); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Close closes every namespace pool.
func (d *dialect) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil
	}
	d.closed = true

	for _, pool := range d.pools {
		pool.Close()
	}
	d.pools = nil
	return nil
}
