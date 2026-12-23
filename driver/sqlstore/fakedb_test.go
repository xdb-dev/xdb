package sqlstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// fakeDB is a recording database/sql driver. It logs every statement,
// answers schema catalog reads from an in-memory catalog, and answers other
// statements from scripted rules. An unmatched exec affects one row and an
// unmatched query returns no rows.
type fakeDB struct {
	mu      sync.Mutex
	calls   []fakeCall
	rules   []*fakeRule
	catalog map[string]fakeSchema

	prepares  map[string]int     // driver prepares by query
	openStmts int                // prepared and not yet closed
	openTxs   int                // begun and not yet committed or rolled back
	onPrepare func(query string) // called after each prepare, without mu
	onClose   func(query string) // called before each statement close, without mu
}

type fakeCall struct {
	query string
	args  []any
}

type fakeSchema struct {
	revision int64
	def      string
}

// fakeResult is the scripted answer to one statement.
type fakeResult struct {
	cols     []string
	rows     [][]any
	affected int64
	err      error
}

type fakeRule struct {
	match string
	once  bool
	used  bool
	res   fakeResult
}

func newFakeDB() *fakeDB {
	return &fakeDB{
		catalog:  map[string]fakeSchema{},
		prepares: map[string]int{},
	}
}

// open returns a *sql.DB backed by f.
func (f *fakeDB) open() *sql.DB {
	return sql.OpenDB(&fakeConnector{db: f})
}

// on answers every statement that contains match with res.
func (f *fakeDB) on(match string, res fakeResult) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.rules = append(f.rules, &fakeRule{match: match, res: res})
}

// once answers the next statement that contains match with res.
func (f *fakeDB) once(match string, res fakeResult) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.rules = append(f.rules, &fakeRule{match: match, once: true, res: res})
}

// define stores def in the catalog with revision 1.
func (f *fakeDB) define(t *testing.T, def xdb.SchemaDef) {
	t.Helper()

	raw, err := json.Marshal(def)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.catalog[def.URI().Schema()] = fakeSchema{revision: 1, def: string(raw)}
}

// log returns every recorded statement in order.
func (f *fakeDB) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.query
	}
	return out
}

// writes returns the recorded statements other than catalog reads.
func (f *fakeDB) writes() []string {
	var out []string
	for _, q := range f.log() {
		isCatalogRead := strings.HasPrefix(q, "SELECT") && strings.Contains(q, "FROM "+SchemasTable)
		if isCatalogRead {
			continue
		}
		out = append(out, q)
	}
	return out
}

// find returns the first recorded call whose query contains match.
func (f *fakeDB) find(t *testing.T, match string) fakeCall {
	t.Helper()

	f.mu.Lock()
	defer f.mu.Unlock()

	for _, c := range f.calls {
		if strings.Contains(c.query, match) {
			return c
		}
	}
	t.Fatalf("no statement contains %q; log:\n%s", match, strings.Join(f.queriesLocked(), "\n"))
	return fakeCall{}
}

func (f *fakeDB) queriesLocked() []string {
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.query
	}
	return out
}

// prepareCount returns how many times query was prepared on a connection.
func (f *fakeDB) prepareCount(query string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.prepares[query]
}

// openTxCount returns the transactions that are not committed or rolled
// back.
func (f *fakeDB) openTxCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.openTxs
}

// endTx records the end of a transaction as query.
func (f *fakeDB) endTx(query string) {
	f.mu.Lock()
	f.openTxs--
	f.mu.Unlock()

	f.record(query, nil)
}

// openStmtCount returns the prepared statements that are not closed.
func (f *fakeDB) openStmtCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.openStmts
}

// count returns how many recorded statements equal query.
func (f *fakeDB) count(query string) int {
	n := 0
	for _, q := range f.log() {
		if q == query {
			n++
		}
	}
	return n
}

func (f *fakeDB) record(query string, args []driver.NamedValue) {
	vals := make([]any, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, fakeCall{query: query, args: vals})
}

func (f *fakeDB) answer(query string, args []driver.NamedValue) fakeResult {
	f.mu.Lock()
	defer f.mu.Unlock()

	if res, ok := f.catalogAnswer(query, args); ok {
		return res
	}

	for _, r := range f.rules {
		if r.used || !strings.Contains(query, r.match) {
			continue
		}
		if r.once {
			r.used = true
		}
		return r.res
	}
	return fakeResult{affected: 1}
}

func (f *fakeDB) catalogAnswer(query string, args []driver.NamedValue) (fakeResult, bool) {
	switch {
	case strings.HasPrefix(query, "SELECT revision, def FROM "+SchemasTable+" WHERE name = "):
		res := fakeResult{cols: []string{"revision", "def"}}
		name, _ := args[0].Value.(string)
		if s, ok := f.catalog[name]; ok {
			res.rows = [][]any{{s.revision, s.def}}
		}
		return res, true

	case strings.HasPrefix(query, "SELECT name, revision, def FROM "+SchemasTable):
		res := fakeResult{cols: []string{"name", "revision", "def"}}
		names := make([]string, 0, len(f.catalog))
		for name := range f.catalog {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			s := f.catalog[name]
			res.rows = append(res.rows, []any{name, s.revision, s.def})
		}
		return res, true
	}
	return fakeResult{}, false
}

// --- database/sql/driver plumbing ---

type fakeConnector struct{ db *fakeDB }

func (c *fakeConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeConn{db: c.db}, nil
}

func (c *fakeConnector) Driver() driver.Driver { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("fake: use fakeDB.open")
}

type fakeConn struct{ db *fakeDB }

func (c *fakeConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

// PrepareContext returns a statement that records each run like a direct
// statement, so the log does not show whether a statement was prepared.
func (c *fakeConn) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	c.db.mu.Lock()
	c.db.prepares[query]++
	c.db.openStmts++
	hook := c.db.onPrepare
	c.db.mu.Unlock()

	if hook != nil {
		hook(query)
	}
	return &fakeStmt{conn: c, query: query}, nil
}

func (c *fakeConn) Close() error { return nil }

func (c *fakeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.db.mu.Lock()
	c.db.openTxs++
	c.db.mu.Unlock()

	c.db.record("BEGIN", nil)
	return &fakeTx{db: c.db}, nil
}

// CheckNamedValue accepts every argument type, such as the []any of an
// = ANY($n) operand and time.Time.
func (c *fakeConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c *fakeConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.db.record(query, args)

	res := c.db.answer(query, args)
	if res.err != nil {
		return nil, res.err
	}
	return driver.RowsAffected(res.affected), nil
}

func (c *fakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.db.record(query, args)

	res := c.db.answer(query, args)
	if res.err != nil {
		return nil, res.err
	}
	return &fakeRows{cols: res.cols, rows: res.rows}, nil
}

type fakeStmt struct {
	conn  *fakeConn
	query string
}

func (s *fakeStmt) Close() error {
	s.conn.db.mu.Lock()
	hook := s.conn.db.onClose
	s.conn.db.mu.Unlock()

	if hook != nil {
		hook(s.query)
	}

	s.conn.db.mu.Lock()
	defer s.conn.db.mu.Unlock()

	s.conn.db.openStmts--
	return nil
}

func (s *fakeStmt) NumInput() int { return -1 }

func (s *fakeStmt) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.New("fake: use ExecContext")
}

func (s *fakeStmt) Query([]driver.Value) (driver.Rows, error) {
	return nil, errors.New("fake: use QueryContext")
}

func (s *fakeStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.conn.ExecContext(ctx, s.query, args)
}

func (s *fakeStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.conn.QueryContext(ctx, s.query, args)
}

type fakeTx struct{ db *fakeDB }

func (t *fakeTx) Commit() error {
	t.db.endTx("COMMIT")
	return nil
}

func (t *fakeTx) Rollback() error {
	t.db.endTx("ROLLBACK")
	return nil
}

type fakeRows struct {
	cols []string
	rows [][]any
	pos  int
}

func (r *fakeRows) Columns() []string {
	if r.cols == nil && len(r.rows) > 0 {
		return make([]string, len(r.rows[0]))
	}
	return r.cols
}

func (r *fakeRows) Close() error { return nil }

func (r *fakeRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.pos]
	r.pos++
	for i := range dest {
		dest[i] = row[i]
	}
	return nil
}

var (
	_ driver.Connector          = (*fakeConnector)(nil)
	_ driver.ConnBeginTx        = (*fakeConn)(nil)
	_ driver.ConnPrepareContext = (*fakeConn)(nil)
	_ driver.StmtExecContext    = (*fakeStmt)(nil)
	_ driver.StmtQueryContext   = (*fakeStmt)(nil)
	_ driver.ExecerContext      = (*fakeConn)(nil)
	_ driver.QueryerContext     = (*fakeConn)(nil)
	_ driver.NamedValueChecker  = (*fakeConn)(nil)
	_ driver.Rows               = (*fakeRows)(nil)
)

// --- shared test fixtures ---

// fixedNow is the clock of every test store.
var fixedNow = time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)

// testEnv is a [Store] over a fake dialect with one fake database per
// namespace ("" and "billing").
type testEnv struct {
	store   *Store
	dialect *fakeDialect
	db      *fakeDB
	billing *fakeDB
}

func newTestEnv(t *testing.T, style string) *testEnv {
	t.Helper()

	d := newFakeDialect(style)
	main := newFakeDB()
	billing := newFakeDB()

	mainDB := main.open()
	billingDB := billing.open()
	t.Cleanup(func() {
		_ = mainDB.Close()
		_ = billingDB.Close()
	})

	d.dbs[""] = mainDB
	d.dbs["billing"] = billingDB

	s := New(d)
	s.now = func() time.Time { return fixedNow }

	return &testEnv{
		store:   s,
		dialect: d,
		db:      main,
		billing: billing,
	}
}

func mustURI(t *testing.T, raw string) xdb.URI {
	t.Helper()

	u, err := xdb.ParseURI(raw)
	if err != nil {
		t.Fatalf("ParseURI(%q): %v", raw, err)
	}
	return u
}

func mustRecord(t *testing.T, uri string, attrs ...xdb.AttrPair) xdb.Record {
	t.Helper()

	rec, err := xdb.NewRecord(uri, attrs...)
	if err != nil {
		t.Fatalf("NewRecord: %v", err)
	}
	return rec
}

func assertLog(t *testing.T, got, want []string) {
	t.Helper()

	if slices.Equal(got, want) {
		return
	}
	t.Errorf("statements:\n  got:\n    %s\n  want:\n    %s",
		strings.Join(got, "\n    "),
		strings.Join(want, "\n    "),
	)
}

func assertErrorIs(t *testing.T, err, want error) {
	t.Helper()

	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}
