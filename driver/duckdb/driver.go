package duckdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// Options holds resolved configuration for a DuckDB [Driver].
type Options struct {
	EventTTL time.Duration // 0 keeps every event
}

// Option configures [Open].
type Option interface {
	apply(*Options)
}

// EventTTL configures lazy retention for _xdb_events: each write deletes the
// events of its namespace that are older than the TTL. Zero keeps every
// event.
type EventTTL time.Duration

func (d EventTTL) apply(o *Options) { o.EventTTL = time.Duration(d) }

// Driver is the DuckDB backend built on [sqlstore.Store].
type Driver struct {
	*sqlstore.Store
	d *dialect
}

// Open opens a DuckDB store at path:
//   - An existing directory, or a new path without a file extension (such as
//     "./data"): one <ns>.duckdb file per namespace, created on first use.
//     The directory is created when it is missing.
//   - An existing file, a new path with a file extension (such as
//     "app.duckdb"), or ":memory:": one database that serves only the default
//     namespace.
//
// The default namespace "" is also reachable as "main". A named namespace on
// a single-database store returns [xdb.ErrUnsupported].
func Open(path string, opts ...Option) (*Driver, error) {
	var o Options
	for _, opt := range opts {
		if opt != nil {
			opt.apply(&o)
		}
	}

	d, err := newDialect(path, o)
	if err != nil {
		return nil, err
	}
	return &Driver{Store: sqlstore.New(d), d: d}, nil
}

// DB returns the database of namespace ns for direct SQL, such as analytics,
// [ExportParquet], and [AttachSQLite]. It opens the database on first use.
// The driver owns the database, so do not close it.
//
// JSON columns scan as text. A transaction holds the write lock of the
// namespace until it ends. Write through the driver instead of this
// database: direct writes append no events and check no references.
func (s *Driver) DB(_ context.Context, ns string) (*sql.DB, error) {
	db, err := s.d.database(ns)
	if err != nil {
		return nil, err
	}
	return db.direct, nil
}

// mode is the database layout of a [dialect].
type mode int

const (
	modeDir    mode = iota // one <ns>.duckdb file per namespace
	modeFile               // one file, default namespace only
	modeMemory             // one in-memory database, default namespace only
)

const (
	memoryPath = ":memory:"

	// mainName is the file stem of the default namespace.
	mainName = "main"

	// dbExt is the file extension of a namespace database in directory mode.
	dbExt = ".duckdb"

	// eventsSeq is the sequence of the seq column of the event log.
	eventsSeq = sqlstore.EventsTable + "_seq"
)

// database holds two handles on one DuckDB database.
type database struct {
	store  *sql.DB // for [sqlstore.Store]: quotes names, see [quoteNames]
	direct *sql.DB // for [Driver.DB]: runs the SQL of the caller
}

func (db *database) close() error {
	return errors.Join(db.direct.Close(), db.store.Close())
}

// dialect implements [sqlstore.Dialect] for DuckDB and owns the namespace
// databases.
type dialect struct {
	mode mode
	root string // directory (modeDir) or file path (modeFile)
	opts Options

	mu     sync.Mutex
	dbs    map[string]*database // by file stem
	closed bool
	done   chan struct{} // closed by Close, stops every watch
}

func newDialect(path string, opts Options) (*dialect, error) {
	if path == "" {
		return nil, invalidArgument("duckdb: path must not be empty")
	}

	d := &dialect{
		root: path,
		opts: opts,
		dbs:  map[string]*database{},
		done: make(chan struct{}),
	}
	if path == memoryPath {
		d.mode = modeMemory
		return d, nil
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("duckdb: %w", err)
	}
	// duckdb-go reads everything after "?" as options.
	if strings.Contains(abs, "?") {
		return nil, invalidArgument("duckdb: path %q must not contain %q", abs, "?")
	}
	d.root = abs

	info, err := os.Stat(abs)
	switch {
	case err == nil && info.IsDir():
		d.mode = modeDir
	case err == nil:
		d.mode = modeFile
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("duckdb: %w", err)
	case filepath.Ext(abs) != "":
		d.mode = modeFile
	default:
		if err := os.MkdirAll(abs, 0o750); err != nil {
			return nil, fmt.Errorf("duckdb: %w", err)
		}
		d.mode = modeDir
	}
	return d, nil
}

func (d *dialect) Name() string { return "duckdb" }

// ListNamespaces returns the sorted namespaces: the stems of the *.duckdb
// files of the directory, with main.duckdb as "". A single-database store
// returns only "".
func (d *dialect) ListNamespaces(context.Context) ([]string, error) {
	if d.mode != modeDir {
		return []string{""}, nil
	}

	d.mu.Lock()
	stems := make([]string, 0, len(d.dbs))
	for stem := range d.dbs {
		stems = append(stems, stem)
	}
	d.mu.Unlock()

	entries, err := os.ReadDir(d.root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("duckdb: %w", err)
	}
	for _, e := range entries {
		stem, isDB := strings.CutSuffix(e.Name(), dbExt)
		if isDB && e.Type().IsRegular() && validName(stem) {
			stems = append(stems, stem)
		}
	}

	namespaces := make([]string, 0, len(stems))
	for _, stem := range stems {
		ns := stem
		if stem == mainName {
			ns = ""
		}
		namespaces = append(namespaces, ns)
	}
	slices.Sort(namespaces)
	return slices.Compact(namespaces), nil
}

// HasNamespace reports whether namespace ns already exists on disk or in
// memory without creating a new database file.
func (d *dialect) HasNamespace(ns string) (bool, error) {
	stem, err := d.stem(ns)
	if err != nil {
		return false, err
	}

	d.mu.Lock()
	closed := d.closed
	_, open := d.dbs[stem]
	d.mu.Unlock()
	if closed {
		return false, errClosed
	}
	if open || d.mode != modeDir {
		return true, nil
	}

	_, err = os.Stat(filepath.Join(d.root, stem+dbExt))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("duckdb: %w", err)
	}
	return true, nil
}

// DB returns the database of namespace ns for [sqlstore.Store].
func (d *dialect) DB(_ context.Context, ns string) (*sql.DB, error) {
	db, err := d.database(ns)
	if err != nil {
		return nil, err
	}
	return db.store, nil
}

// database returns the database of namespace ns and opens it on first use.
func (d *dialect) database(ns string) (*database, error) {
	stem, err := d.stem(ns)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil, errClosed
	}
	if db, ok := d.dbs[stem]; ok {
		return db, nil
	}

	db, err := d.open(stem)
	if err != nil {
		return nil, err
	}
	d.dbs[stem] = db
	return db, nil
}

// stem returns the file stem of namespace ns.
func (d *dialect) stem(ns string) (string, error) {
	isDefault := ns == "" || ns == mainName
	if isDefault {
		return mainName, nil
	}

	if d.mode != modeDir {
		return "", unsupported("store %q serves only the default namespace, not %q", d.root, ns)
	}
	if !validName(ns) {
		return "", invalidArgument("duckdb: invalid namespace %q", ns)
	}
	return ns, nil
}

// open opens the database of stem.
func (d *dialect) open(stem string) (*database, error) {
	dsn := memoryPath
	lock := newWriteLock()
	if d.mode != modeMemory {
		dsn = d.root
		if d.mode == modeDir {
			dsn = filepath.Join(d.root, stem+dbExt)
		}
		lock = fileLock(dsn)
	}

	c, err := newConnector(dsn, lock)
	if err != nil {
		return nil, fmt.Errorf("duckdb: open %s: %w", stem, err)
	}
	quoted := *c
	quoted.quoteNames = true
	return &database{
		store:  sql.OpenDB(&quoted),
		direct: sql.OpenDB(c),
	}, nil
}

// InitNamespace creates the _xdb_schemas catalog and the _xdb_events log. A
// sequence numbers the events. It takes the write lock only when a table is
// missing.
//
// The seq column has no PRIMARY KEY: its index would slow down every write,
// and DuckDB already skips the row groups before a cursor.
func (d *dialect) InitNamespace(ctx context.Context, db *sql.DB) error {
	var tables int
	const query = "SELECT COUNT(*) FROM duckdb_tables()" +
		" WHERE database_name = current_database()" +
		" AND table_name IN ('" + sqlstore.SchemasTable + "', '" + sqlstore.EventsTable + "')"
	if err := db.QueryRowContext(ctx, query).Scan(&tables); err != nil {
		return err
	}
	if tables == 2 {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmts := []string{
		"CREATE TABLE IF NOT EXISTS " + sqlstore.SchemasTable + " (\n" +
			"  name TEXT NOT NULL PRIMARY KEY,\n" +
			"  revision BIGINT NOT NULL DEFAULT 1,\n" +
			"  def JSON NOT NULL\n" +
			")",
		"CREATE SEQUENCE IF NOT EXISTS " + eventsSeq,
		"CREATE TABLE IF NOT EXISTS " + sqlstore.EventsTable + " (\n" +
			"  seq BIGINT NOT NULL DEFAULT nextval('" + eventsSeq + "'),\n" +
			"  op TEXT NOT NULL,\n" +
			"  uri TEXT NOT NULL,\n" +
			"  version BIGINT,\n" +
			"  data JSON,\n" +
			"  ts TIMESTAMPTZ NOT NULL\n" +
			")",
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Close stops every watch and closes every namespace database.
func (d *dialect) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil
	}
	d.closed = true
	close(d.done)

	var errs []error
	for stem, db := range d.dbs {
		if err := db.close(); err != nil {
			errs = append(errs, fmt.Errorf("duckdb: close %s: %w", stem, err))
		}
	}
	d.dbs = nil
	return errors.Join(errs...)
}

// pruneEvents deletes the events before $1.
const pruneEvents = "DELETE FROM _xdb_events WHERE ts < $1"

// AfterWriteTx applies [EventTTL]: it deletes the events of the namespace
// that are older than the TTL, inside the write transaction.
func (d *dialect) AfterWriteTx(ctx context.Context, tx *sql.Tx) error {
	if d.opts.EventTTL <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, pruneEvents, d.eventCutoff())
	return err
}

func (d *dialect) eventCutoff() time.Time {
	return time.Now().Add(-d.opts.EventTTL).UTC()
}

// --- Errors ---

var errClosed = invalidArgument("duckdb: driver is closed")

func invalidArgument(format string, args ...any) error {
	return &xdb.Error{
		Code:    xdb.CodeInvalidArgument,
		Message: fmt.Sprintf(format, args...),
		Err:     xdb.ErrInvalidArgument,
	}
}

func unsupported(format string, args ...any) error {
	return &xdb.Error{
		Code:    xdb.CodeUnsupported,
		Message: fmt.Sprintf(format, args...),
		Err:     xdb.ErrUnsupported,
	}
}

func schemaViolation(uri, format string, args ...any) error {
	return &xdb.Error{
		Code:    xdb.CodeSchemaViolation,
		Message: fmt.Sprintf(format, args...),
		URI:     uri,
		Err:     xdb.ErrSchemaViolation,
	}
}

// validName reports whether s is a namespace name: [a-zA-Z0-9._-] other than
// "." and "..", the same rule as [xdb.URI] namespaces.
func validName(s string) bool {
	isDotPath := s == "." || s == ".."
	if s == "" || isDotPath {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		isPunct := c == '.' || c == '_' || c == '-'
		if !isLower && !isUpper && !isDigit && !isPunct {
			return false
		}
	}
	return true
}

var (
	_ sqlstore.Dialect          = (*dialect)(nil)
	_ sqlstore.NamespaceChecker = (*dialect)(nil)
	_ sqlstore.RollupMerger     = (*dialect)(nil)
	_ sqlstore.TableAlterer     = (*dialect)(nil)
	_ xdb.Driver                = (*Driver)(nil)
	_ xdb.TxDriver              = (*Driver)(nil)
	_ xdb.WalkDriver            = (*Driver)(nil)
	_ xdb.MigrationDriver       = (*Driver)(nil)
	_ xdb.WatchDriver           = (*Driver)(nil)
	_ xdb.BatchGetDriver        = (*Driver)(nil)
	_ xdb.BatchWriteDriver      = (*Driver)(nil)
	_ xdb.AggregateDriver       = (*Driver)(nil)
	_ xdb.LogDriver             = (*Driver)(nil)
	_ xdb.CompactDriver         = (*Driver)(nil)
)
