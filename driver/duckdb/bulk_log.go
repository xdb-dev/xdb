package duckdb

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"

	"github.com/duckdb/duckdb-go/v2"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// bulkAppends reports whether recs load into the log at schema through the
// appender. A batch of a log with an idempotency key takes the path of
// [sqlstore.Store.AppendRecords], and so does a batch for a missing schema,
// which that path rejects.
func (t *txDriver) bulkAppends(ctx context.Context, schema xdb.URI, recs []xdb.Record) (bool, error) {
	if len(recs) < bulkMin || schema.NS() != t.ns {
		return false, nil
	}

	def, err := t.GetSchema(ctx, schema)
	if errors.Is(err, xdb.ErrNotFound) {
		return false, nil
	}
	return err == nil && def.IdempotencyKey() == "", err
}

// insertRows loads the rows of a log append in the open transaction. It appends
// them to a staging table and inserts from there, because an appender on the log
// table loses the kind of a constraint error.
func (t *txDriver) insertRows(ctx context.Context, rows sqlstore.LogRows) error {
	// The appender encodes a string for a JSON column as a JSON string, so
	// the staging table holds JSON as text.
	stage := make([]string, len(rows.Columns))
	values := make([]string, len(rows.Columns))
	for i, name := range rows.Columns {
		typ := t.d.SQLType(rows.Kinds[i])
		if rows.Kinds[i] == xdb.JSON {
			typ = "TEXT"
		}
		values[i] = stageColumn(name)
		stage[i] = values[i] + " " + typ
	}
	create := "CREATE OR REPLACE TEMP TABLE " + stageTable + " (" + strings.Join(stage, ", ") + ")"
	insert := "INSERT INTO " + rows.Table + " (" + strings.Join(rows.Columns, ", ") + ")" +
		" SELECT " + strings.Join(values, ", ") + " FROM temp." + stageTable

	return t.conn.inTx(func(dc *duckdb.Conn) error {
		if _, err := dc.ExecContext(ctx, create, nil); err != nil {
			return err
		}
		if err := stageRows(dc, rows); err != nil {
			return err
		}
		if _, err := dc.ExecContext(ctx, quoteNames(insert), nil); err != nil {
			return err
		}
		_, err := dc.ExecContext(ctx, "DROP TABLE temp."+stageTable, nil)
		return err
	})
}

// stageRows appends rows to the staging table.
func stageRows(dc *duckdb.Conn, rows sqlstore.LogRows) (err error) {
	app, err := duckdb.NewAppender(dc, "temp", "main", stageTable)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, app.Close()) }()

	args := make([]driver.Value, len(rows.Columns))
	for n := range rows.Len {
		row, err := rows.Row(n)
		if err != nil {
			return err
		}
		for i, v := range row {
			args[i] = v
		}
		if err := app.AppendRow(args...); err != nil {
			return err
		}
	}
	return nil
}
