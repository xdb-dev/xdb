package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// Options holds resolved configuration for a SQLite [Driver].
type Options struct {
	BusyTimeout time.Duration // default 5s
	JournalMode string        // default "WAL"; ignored for ":memory:"
	EventTTL    time.Duration // 0 keeps every event
}

// Option configures [Open].
type Option interface {
	apply(*Options)
}

// BusyTimeout sets SQLite's busy_timeout pragma.
type BusyTimeout time.Duration

func (d BusyTimeout) apply(o *Options) { o.BusyTimeout = time.Duration(d) }

// JournalMode sets SQLite's journal_mode pragma (default "WAL").
type JournalMode string

func (m JournalMode) apply(o *Options) { o.JournalMode = string(m) }

// EventTTL configures lazy retention for _xdb_events: each write deletes the
// events of its namespace that are older than the TTL. Zero keeps every
// event.
type EventTTL time.Duration

func (d EventTTL) apply(o *Options) { o.EventTTL = time.Duration(d) }

func defaultOptions() Options {
	return Options{
		BusyTimeout: 5 * time.Second,
		JournalMode: "WAL",
	}
}

// Driver is the SQLite backend built on [sqlstore.Store].
type Driver struct {
	*sqlstore.Store
}

// Open opens a SQLite store at path:
//   - An existing directory, or a new path without a file extension (such as
//     "./data"): one <ns>.db file per namespace, created on first use. The
//     directory is created when it is missing.
//   - An existing file, a new path with a file extension (such as "app.db"),
//     or ":memory:": one database that serves only the default namespace.
//
// The default namespace "" is also reachable as "main". A named namespace on
// a single-database store returns [xdb.ErrUnsupported].
func Open(path string, opts ...Option) (*Driver, error) {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt.apply(&o)
		}
	}

	d, err := newDialect(path, o)
	if err != nil {
		return nil, err
	}
	return &Driver{Store: sqlstore.New(d)}, nil
}

// mode is the database layout of a [dialect].
type mode int

const (
	modeDir    mode = iota // one <ns>.db file per namespace
	modeFile               // one file, default namespace only
	modeMemory             // one in-memory database, default namespace only
)

const (
	memoryPath = ":memory:"

	// mainName is the file stem of the default namespace.
	mainName = "main"

	// dbExt is the file extension of a namespace database in directory mode.
	dbExt = ".db"
)

// dialect implements [sqlstore.Dialect] for SQLite and owns the namespace
// databases.
type dialect struct {
	mode mode
	root string // directory (modeDir) or file path (modeFile)
	opts Options

	mu     sync.Mutex
	dbs    map[string]*sql.DB // by file stem
	closed bool
	done   chan struct{} // closed by Close, stops every watch
}

func newDialect(path string, opts Options) (*dialect, error) {
	if path == "" {
		return nil, invalidArgument("sqlite: path must not be empty")
	}
	if !isPragmaWord(opts.JournalMode) {
		return nil, invalidArgument("sqlite: invalid journal mode %q", opts.JournalMode)
	}

	d := &dialect{
		root: path,
		opts: opts,
		dbs:  map[string]*sql.DB{},
		done: make(chan struct{}),
	}

	if path == memoryPath {
		d.mode = modeMemory
		return d, nil
	}

	info, err := os.Stat(path)
	switch {
	case err == nil && info.IsDir():
		d.mode = modeDir
	case err == nil:
		d.mode = modeFile
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("sqlite: %w", err)
	case filepath.Ext(path) != "":
		d.mode = modeFile
	default:
		if err := os.MkdirAll(path, 0o755); err != nil {
			return nil, fmt.Errorf("sqlite: %w", err)
		}
		d.mode = modeDir
	}
	return d, nil
}

func (d *dialect) Name() string { return "sqlite" }

// ListNamespaces returns the sorted namespaces: the stems of the *.db files
// of the directory, with main.db as "". A single-database store returns
// only "".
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
		return nil, fmt.Errorf("sqlite: %w", err)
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
	if d.mode != modeDir {
		return true, nil
	}
	if open {
		return true, nil
	}

	_, err = os.Stat(filepath.Join(d.root, stem+dbExt))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sqlite: %w", err)
	}
	return true, nil
}

// DB returns the database of namespace ns and opens it on first use.
func (d *dialect) DB(_ context.Context, ns string) (*sql.DB, error) {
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
		return "", &xdb.Error{
			Code:    xdb.CodeUnsupported,
			Message: fmt.Sprintf("store %q serves only the default namespace, not %q", d.root, ns),
			Err:     xdb.ErrUnsupported,
		}
	}
	if !validName(ns) {
		return "", invalidArgument("sqlite: invalid namespace %q", ns)
	}
	return ns, nil
}

// open opens the database of stem. Each connection sets the busy timeout,
// foreign keys, and (for a file) the journal mode. Transactions begin
// IMMEDIATE, so concurrent writers wait on busy_timeout instead of failing
// on a lock upgrade.
func (d *dialect) open(stem string) (*sql.DB, error) {
	dsn := "file::memory:?_txlock=immediate"
	if d.mode != modeMemory {
		path := d.root
		if d.mode == modeDir {
			path = filepath.Join(d.root, stem+dbExt)
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("sqlite: %w", err)
		}
		u := url.URL{
			Scheme:   "file",
			Path:     filepath.ToSlash(abs),
			RawQuery: "_txlock=immediate",
		}
		dsn = u.String()
	}

	pragmas := []string{
		"PRAGMA busy_timeout = " + strconv.FormatInt(d.opts.BusyTimeout.Milliseconds(), 10),
		"PRAGMA foreign_keys = ON",
	}
	if d.mode != modeMemory {
		pragmas = append(pragmas, "PRAGMA journal_mode = "+d.opts.JournalMode)
		if strings.EqualFold(d.opts.JournalMode, "WAL") {
			pragmas = append(pragmas, "PRAGMA synchronous = NORMAL")
		}
	}
	initConn := func(c *sqlite3.Conn) error {
		return c.Exec(strings.Join(pragmas, "; "))
	}

	db, err := driver.Open(dsn, initConn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open %s: %w", stem, err)
	}

	// An in-memory database lives as long as its one connection.
	if d.mode == modeMemory {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		db.SetConnMaxLifetime(0)
		db.SetConnMaxIdleTime(0)
	}
	return db, nil
}

// InitNamespace creates the _xdb_schemas catalog and the _xdb_events log.
func (d *dialect) InitNamespace(ctx context.Context, db *sql.DB) error {
	stmts := []string{
		"CREATE TABLE IF NOT EXISTS " + sqlstore.SchemasTable + " (\n" +
			"  name TEXT NOT NULL PRIMARY KEY,\n" +
			"  revision INTEGER NOT NULL DEFAULT 1,\n" +
			"  def TEXT NOT NULL CHECK (json_valid(def))\n" +
			") STRICT",
		"CREATE TABLE IF NOT EXISTS " + sqlstore.EventsTable + " (\n" +
			"  seq INTEGER PRIMARY KEY AUTOINCREMENT,\n" +
			"  op TEXT NOT NULL,\n" +
			"  uri TEXT NOT NULL,\n" +
			"  version INTEGER,\n" +
			"  data TEXT,\n" +
			"  ts TEXT NOT NULL\n" +
			") STRICT",
		`CREATE INDEX IF NOT EXISTS "` + sqlstore.EventsTable + `.ts_idx" ON ` + sqlstore.EventsTable + " (ts)",
	}
	for _, stmt := range stmts {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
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
		if err := db.Close(); err != nil {
			errs = append(errs, fmt.Errorf("sqlite: close %s: %w", stem, err))
		}
	}
	d.dbs = nil
	return errors.Join(errs...)
}

// AfterWriteTx applies [EventTTL]: it deletes the events of the namespace
// that are older than the TTL, inside the write transaction.
func (d *dialect) AfterWriteTx(ctx context.Context, tx *sql.Tx) error {
	if d.opts.EventTTL <= 0 {
		return nil
	}

	cutoff, err := encodeTime(time.Now().Add(-d.opts.EventTTL))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM "+sqlstore.EventsTable+" WHERE ts < ?1", cutoff)
	return err
}

var errClosed = &xdb.Error{
	Code:    xdb.CodeInvalidArgument,
	Message: "sqlite: driver is closed",
	Err:     xdb.ErrInvalidArgument,
}

func invalidArgument(format string, args ...any) error {
	return &xdb.Error{
		Code:    xdb.CodeInvalidArgument,
		Message: fmt.Sprintf(format, args...),
		Err:     xdb.ErrInvalidArgument,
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

// isPragmaWord reports whether s is a non-empty word of ASCII letters, so
// that it can be inlined in a PRAGMA statement.
func isPragmaWord(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if !isLetter {
			return false
		}
	}
	return true
}

var (
	_ sqlstore.Dialect    = (*dialect)(nil)
	_ xdb.Driver          = (*Driver)(nil)
	_ xdb.TxDriver        = (*Driver)(nil)
	_ xdb.WalkDriver      = (*Driver)(nil)
	_ xdb.MigrationDriver = (*Driver)(nil)
	_ xdb.WatchDriver     = (*Driver)(nil)
	_ xdb.LogDriver       = (*Driver)(nil)
	_ xdb.CompactDriver   = (*Driver)(nil)
)
