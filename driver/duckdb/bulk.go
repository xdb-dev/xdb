package duckdb

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/duckdb/duckdb-go/v2"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

const (
	// bulkMin is the smallest batch that loads through the appender. The
	// fixed cost of the staging table makes smaller ones slower.
	bulkMin = 100

	// stageTable holds the rows of one [bulkLoad]. It is a temporary table,
	// so it never reaches the database file.
	stageTable = "_xdb_stage"
)

// bulkLoad is the part of a batch that goes into one column table.
type bulkLoad struct {
	uri   xdb.URI // schema
	table string
	cols  []bulkColumn
	recs  []int // positions in the batch
}

// bulkColumn is one column of a column table.
type bulkColumn struct {
	name string
	attr string
	kind xdb.Kind
}

// bulkLoads splits recs by schema. It reports false when recs must take the
// path of [sqlstore.Store.PutRecords]: a small batch, a KV schema, a
// repeated ID, or a record that the store rejects.
func (t *txDriver) bulkLoads(ctx context.Context, recs []xdb.Record) ([]*bulkLoad, bool, error) {
	if len(recs) < bulkMin {
		return nil, false, nil
	}

	var loads []*bulkLoad
	bySchema := map[string]*bulkLoad{}
	seen := make(map[xdb.URI]bool, len(recs))
	for i, rec := range recs {
		uri := rec.URI()
		isRecord := uri.Depth() == 3 && uri.Attr() == ""
		if !isRecord || uri.NS() != t.ns || seen[uri] {
			return nil, false, nil
		}
		seen[uri] = true

		load, ok := bySchema[uri.Schema()]
		if !ok {
			def, err := t.GetSchema(ctx, uri)
			if errors.Is(err, xdb.ErrNotFound) {
				return nil, false, nil
			}
			if err != nil {
				return nil, false, err
			}
			if sqlstore.UsesKV(def) {
				return nil, false, nil
			}
			load = newBulkLoad(def)
			bySchema[uri.Schema()] = load
			loads = append(loads, load)
		}
		if !load.fits(rec) {
			return nil, false, nil
		}
		load.recs = append(load.recs, i)
	}
	return loads, true, nil
}

func newBulkLoad(def xdb.SchemaDef) *bulkLoad {
	load := &bulkLoad{
		uri:   def.URI(),
		table: def.URI().Schema(),
	}
	for name, f := range def.Fields() {
		load.cols = append(load.cols, bulkColumn{
			name: name,
			attr: name,
			kind: f.Kind(),
		})
	}
	for name, e := range def.Edges() {
		if e.Cardinality() != xdb.Single {
			continue
		}
		load.cols = append(load.cols, bulkColumn{
			name: sqlstore.SingleEdgeColumn(name),
			attr: name,
			kind: xdb.String,
		})
	}
	return load
}

// fits reports whether each attribute of rec has a column of its kind. An
// int also fits a float column.
func (l *bulkLoad) fits(rec xdb.Record) bool {
	n := 0
	for _, c := range l.cols {
		v, ok := rec.Get(c.attr)
		if !ok {
			continue
		}
		n++
		isWidened := c.kind == xdb.Float && v.Kind() == xdb.Int
		if !v.IsNull() && v.Kind() != c.kind && !isWidened {
			return false
		}
	}
	return n == rec.Len()
}

// bulkPut writes recs in the open transaction: it appends each load to a
// staging table, upserts from there, appends the put events, and updates the
// rollups.
func (t *txDriver) bulkPut(ctx context.Context, recs []xdb.Record, loads []*bulkLoad) ([]xdb.Record, error) {
	now := time.Now().UTC().Truncate(timePrecision)
	out := make([]xdb.Record, len(recs))

	for _, load := range loads {
		ids := make([]string, len(load.recs))
		for n, i := range load.recs {
			ids[n] = recs[i].URI().ID()
		}

		// The rollup statements must run outside of [conn.inTx]. They need the
		// connection, and a rollback holds it while it waits for inTx to end.
		var versions map[string]int64
		err := t.WithRollups(ctx, load.uri, ids, func() error {
			return t.conn.inTx(func(dc *duckdb.Conn) error {
				var err error
				versions, err = t.putLoad(ctx, dc, load, recs, now)
				return err
			})
		})
		if err != nil {
			return nil, t.d.ClassifyError(err)
		}

		for _, i := range load.recs {
			out[i], err = recs[i].WithMeta(versions[recs[i].URI().ID()], now)
			if err != nil {
				return nil, err
			}
		}
	}

	if t.d.opts.EventTTL <= 0 {
		return out, nil
	}
	err := t.conn.inTx(func(dc *duckdb.Conn) error {
		_, err := dc.ExecContext(ctx, pruneEvents, namedArgs(t.d.eventCutoff()))
		return err
	})
	if err != nil {
		return nil, t.d.ClassifyError(err)
	}
	return out, nil
}

// putLoad writes one load and returns the new version of each record by ID.
func (t *txDriver) putLoad(
	ctx context.Context,
	dc *duckdb.Conn,
	load *bulkLoad,
	recs []xdb.Record,
	now time.Time,
) (map[string]int64, error) {
	// The appender encodes a string for a JSON column as a JSON string, so
	// the staging table holds JSON as text.
	stage := []string{"pos BIGINT", "id TEXT", "event TEXT"}
	cols := make([]string, 0, len(load.cols))
	updates := make([]string, 0, len(load.cols)+2)
	for _, c := range load.cols {
		typ := t.d.SQLType(c.kind)
		if c.kind == xdb.JSON {
			typ = "TEXT"
		}
		stage = append(stage, stageColumn(c.name)+" "+typ)
		cols = append(cols, c.name)
		updates = append(updates, c.name+" = excluded."+c.name)
	}
	updates = append(updates,
		"_version = "+load.table+"._version + 1",
		"_updated = excluded._updated",
	)

	create := "CREATE TEMP TABLE " + stageTable + " (" + strings.Join(stage, ", ") + ")"
	if _, err := dc.ExecContext(ctx, create, nil); err != nil {
		return nil, err
	}
	if err := t.appendStage(dc, load, recs); err != nil {
		return nil, err
	}

	names := append([]string{"id"}, cols...)
	names = append(names, "_version", "_updated")
	values := []string{"id"}
	for _, col := range cols {
		values = append(values, stageColumn(col))
	}
	values = append(values, "1", "$1")
	upsert := "INSERT INTO " + load.table + " (" + strings.Join(names, ", ") + ")" +
		" SELECT " + strings.Join(values, ", ") + " FROM temp." + stageTable + " ORDER BY pos" +
		" ON CONFLICT (id) DO UPDATE SET " + strings.Join(updates, ", ") +
		" RETURNING id, _version"
	versions, err := queryVersions(ctx, dc, quoteNames(upsert), namedArgs(now))
	if err != nil {
		return nil, err
	}

	events := "INSERT INTO " + sqlstore.EventsTable + " (op, uri, version, data, ts)" +
		" SELECT " + quoteLiteral(string(xdb.EventPut)) +
		", " + quoteLiteral(load.table+"/") + " || s.id, r._version, s.event, $1" +
		" FROM temp." + stageTable + " s JOIN " + load.table + " r ON r.id = s.id ORDER BY s.pos"
	if _, err = dc.ExecContext(ctx, quoteNames(events), namedArgs(now)); err != nil {
		return nil, err
	}

	_, err = dc.ExecContext(ctx, "DROP TABLE temp."+stageTable, nil)
	return versions, err
}

// stageColumn returns the staging column of a table column. The prefix keeps
// it apart from the staging columns of every load.
func stageColumn(name string) string {
	return "v_" + name
}

// appendStage appends the rows of load to the staging table.
func (t *txDriver) appendStage(dc *duckdb.Conn, load *bulkLoad, recs []xdb.Record) (err error) {
	app, err := duckdb.NewAppender(dc, "temp", "main", stageTable)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, app.Close()) }()

	row := make([]driver.Value, 3+len(load.cols))
	for pos, i := range load.recs {
		rec := recs[i]
		event, err := eventData(rec)
		if err != nil {
			return err
		}
		row[0] = int64(pos)
		row[1] = rec.URI().ID()
		row[2] = event

		for j, c := range load.cols {
			v, _ := rec.Get(c.attr)
			if c.kind == xdb.Float && v.Kind() == xdb.Int {
				n, _ := v.AsInt()
				v = xdb.FloatVal(float64(n))
			}
			arg, err := t.d.EncodeValue(v)
			if err != nil {
				return fmt.Errorf("attribute %q: %w", c.attr, err)
			}
			row[3+j] = arg
		}
		if err := app.AppendRow(row...); err != nil {
			return err
		}
	}
	return nil
}

// queryVersions runs a statement that returns (id, _version) rows.
func queryVersions(ctx context.Context, dc *duckdb.Conn, query string, args []driver.NamedValue) (map[string]int64, error) {
	rows, err := dc.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	versions := map[string]int64{}
	row := make([]driver.Value, 2)
	for {
		err := rows.Next(row)
		if errors.Is(err, io.EOF) {
			return versions, nil
		}
		if err != nil {
			return nil, err
		}

		id, isText := row[0].(string)
		version, isInt := row[1].(int64)
		if !isText || !isInt {
			return nil, fmt.Errorf("duckdb: unexpected row (%T, %T)", row[0], row[1])
		}
		versions[id] = version
	}
}

func namedArgs(vals ...any) []driver.NamedValue {
	args := make([]driver.NamedValue, len(vals))
	for i, v := range vals {
		args[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return args
}
