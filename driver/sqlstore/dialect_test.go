package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xdb-dev/xdb"
)

// errFakeUnique is the raw driver error that fakeDialect classifies as
// [xdb.ErrUniqueViolation].
var errFakeUnique = errors.New("fake: UNIQUE constraint failed")

// fakeDialect is a [Dialect] for tests. Style "?" mimics SQLite and style "$"
// mimics Postgres (numbered placeholders, = ANY($n), native time values).
type fakeDialect struct {
	style string

	mu         sync.Mutex
	dbs        map[string]*sql.DB
	inits      map[*sql.DB]int
	afterWrite int
}

func newFakeDialect(style string) *fakeDialect {
	return &fakeDialect{
		style: style,
		dbs:   map[string]*sql.DB{},
		inits: map[*sql.DB]int{},
	}
}

func (d *fakeDialect) isPG() bool { return d.style == "$" }

func (d *fakeDialect) Name() string {
	if d.isPG() {
		return "fakepg"
	}
	return "fakelite"
}

func (d *fakeDialect) ListNamespaces(context.Context) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	var names []string
	for ns := range d.dbs {
		names = append(names, ns)
	}
	slices.Sort(names)
	return names, nil
}

func (d *fakeDialect) DB(_ context.Context, ns string) (*sql.DB, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	db, ok := d.dbs[ns]
	if !ok {
		return nil, fmt.Errorf("fake: no database for namespace %q", ns)
	}
	return db, nil
}

func (d *fakeDialect) InitNamespace(_ context.Context, db *sql.DB) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.inits[db]++
	return nil
}

func (d *fakeDialect) initCount(db *sql.DB) int {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.inits[db]
}

func (d *fakeDialect) Close() error { return nil }

func (d *fakeDialect) ClassifyError(err error) error {
	if errors.Is(err, errFakeUnique) {
		return fmt.Errorf("%w: %v", xdb.ErrUniqueViolation, err)
	}
	return err
}

func (d *fakeDialect) AfterWriteTx(context.Context, *sql.Tx) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.afterWrite++
	return nil
}

func (d *fakeDialect) afterWriteCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.afterWrite
}

func (d *fakeDialect) Placeholder(n int) string {
	if d.isPG() {
		return "$" + strconv.Itoa(n)
	}
	return "?"
}

func (d *fakeDialect) SQLType(k xdb.Kind) string {
	return strings.ToUpper(k.String())
}

func (d *fakeDialect) EncodeValue(v xdb.Value) (any, error) {
	switch v.Kind() {
	case xdb.KindNull:
		return nil, nil
	case xdb.String:
		return v.AsString()
	case xdb.Int:
		return v.AsInt()
	case xdb.Float:
		return v.AsFloat()
	case xdb.Bool:
		b, _ := v.AsBool()
		if d.isPG() {
			return b, nil
		}
		if b {
			return int64(1), nil
		}
		return int64(0), nil
	case xdb.Bytes:
		return v.AsBytes()
	case xdb.Time:
		t, _ := v.AsTime()
		if d.isPG() {
			return t, nil
		}
		return t.Format(time.RFC3339Nano), nil
	case xdb.JSON:
		j, _ := v.AsJSON()
		return string(j), nil
	default:
		return nil, fmt.Errorf("fake: unknown kind %s", v.Kind())
	}
}

func (d *fakeDialect) DecodeValue(k xdb.Kind, raw any) (xdb.Value, error) {
	if raw == nil {
		return xdb.Value{}, nil
	}

	switch k {
	case xdb.String:
		return xdb.StringVal(fmt.Sprint(textOf(raw))), nil
	case xdb.Int:
		n, ok := raw.(int64)
		if !ok {
			return xdb.Value{}, fmt.Errorf("fake: int from %T", raw)
		}
		return xdb.IntVal(n), nil
	case xdb.Float:
		switch x := raw.(type) {
		case float64:
			return xdb.FloatVal(x), nil
		case int64:
			return xdb.FloatVal(float64(x)), nil
		}
		return xdb.Value{}, fmt.Errorf("fake: float from %T", raw)
	case xdb.Bool:
		switch x := raw.(type) {
		case bool:
			return xdb.BoolVal(x), nil
		case int64:
			return xdb.BoolVal(x != 0), nil
		}
		return xdb.Value{}, fmt.Errorf("fake: bool from %T", raw)
	case xdb.Bytes:
		b, ok := raw.([]byte)
		if !ok {
			return xdb.Value{}, fmt.Errorf("fake: bytes from %T", raw)
		}
		return xdb.BytesVal(b), nil
	case xdb.Time:
		if t, ok := raw.(time.Time); ok {
			return xdb.TimeVal(t), nil
		}
		t, err := time.Parse(time.RFC3339Nano, textOf(raw))
		if err != nil {
			return xdb.Value{}, err
		}
		return xdb.TimeVal(t), nil
	case xdb.JSON:
		return xdb.JSONVal(json.RawMessage(textOf(raw))), nil
	default:
		return xdb.Value{}, fmt.Errorf("fake: decode kind %s", k)
	}
}

func textOf(raw any) string {
	switch x := raw.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func (d *fakeDialect) ContainsExpr(col, param string) string {
	if d.isPG() {
		return "strpos(" + col + ", " + param + ") > 0"
	}
	return "instr(" + col + ", " + param + ") > 0"
}

func (d *fakeDialect) IContainsExpr(col, param string) string {
	if d.isPG() {
		return "strpos(lower(" + col + "), lower(" + param + "::text)) > 0"
	}
	return "instr(lower(" + col + "), lower(" + param + ")) > 0"
}

func (d *fakeDialect) StartsWithExpr(col, param string) string {
	return "starts_with(" + col + ", " + param + ")"
}

func (d *fakeDialect) EndsWithExpr(col, param string) string {
	return "ends_with(" + col + ", " + param + ")"
}

func (d *fakeDialect) InExpr(col string, startParam int, vals []any) (string, []any) {
	if d.isPG() {
		return col + " = ANY(" + d.Placeholder(startParam) + ")", []any{vals}
	}

	marks := make([]string, len(vals))
	for i := range vals {
		marks[i] = "?"
	}
	return col + " IN (" + strings.Join(marks, ", ") + ")", vals
}

func (d *fakeDialect) JSONExtractExpr(col string, path []string, kind xdb.Kind) string {
	return fmt.Sprintf("%s(%s:%s)", kind, col, strings.Join(path, "."))
}

func (d *fakeDialect) JSONKindExpr(col string, path []string, kind xdb.Kind) string {
	return fmt.Sprintf("is_%s(%s:%s)", kind, col, strings.Join(path, "."))
}

func (d *fakeDialect) TimeBucketExpr(col string, bucket xdb.TimeBucket) string {
	return fmt.Sprintf("bucket_%s(%s)", bucket, col)
}

// DDL returns one marker statement per change, plus an edge table statement
// when a created schema declares a many edge.
func (d *fakeDialect) DDL(change xdb.Change, def *xdb.SchemaDef) ([]string, error) {
	name := change.Schema().Schema()
	stmt := fmt.Sprintf("-- %s %s %s", change.Kind(), name, change.Target())

	switch change.Kind() {
	case xdb.ChangeCreateSchema:
		stmts := []string{"CREATE TABLE " + name + " (...)"}
		if HasEdgesTable(*def) {
			stmts = append(stmts, "CREATE TABLE "+EdgesTable(name)+" (...)")
		}
		return stmts, nil
	case xdb.ChangeDropSchema:
		return []string{"DROP TABLE " + name}, nil
	default:
		return []string{strings.TrimSpace(stmt)}, nil
	}
}

func (d *fakeDialect) WalkSQL(edgeTable string, maxDepth int) string {
	return fmt.Sprintf("WITH RECURSIVE walk FROM %s WHERE src = %s AND rel = %s DEPTH %d",
		edgeTable,
		d.Placeholder(1),
		d.Placeholder(2),
		maxDepth,
	)
}

func (d *fakeDialect) Watch(context.Context, xdb.URI, xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	return func(yield func(xdb.Event, error) bool) {
		yield(xdb.Event{}, xdb.ErrNotImplemented)
	}
}

var _ Dialect = (*fakeDialect)(nil)
