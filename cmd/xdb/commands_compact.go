package main

import (
	"context"
	"flag"
	"strconv"
	"strings"

	"github.com/xdb-dev/xdb"
)

var cmdCompact = command{
	name:    "compact",
	args:    "[--uri <schema>]",
	summary: "Refresh the on_compact rollups of a log schema, and export its records to Parquet",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "log schema URI, e.g. events or xdb://billing/events")
		before := fs.String("before", "", "export only the records with _ts before this RFC 3339 time")
		dir := fs.String("to-parquet", "", "export records to Parquet files in this directory (needs a driver with Parquet export)")
		dropHot := fs.Bool("drop-hot", false, "delete the exported records (needs --before and --to-parquet)")

		return func(ctx context.Context, a *app, args []string) error {
			raw, err := resolveURI(*uriFlag, args, true, "xdb compact --uri <schema> [flags]")
			if err != nil {
				return err
			}
			opts := []xdb.CompactOption{xdb.ToParquet(*dir)}
			if *before != "" {
				cutoff, parseErr := parseBefore(*before)
				if parseErr != nil {
					return parseErr
				}
				opts = append(opts, cutoff)
			}
			if *dropHot {
				opts = append(opts, xdb.DropHot)
			}
			u, err := schemaURI(raw)
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}
			res, err := store.Compact(ctx, u.String(), opts...)
			if err != nil {
				return err
			}
			return a.emitCompact(u, res)
		}
	},
}

func (a *app) emitCompact(u xdb.URI, res xdb.CompactResult) error {
	files := res.ParquetFiles
	if files == nil {
		files = []string{}
	}
	result := object{
		{"uri", u.String()},
		{"rollups_updated", res.RollupsUpdated},
		{"parquet_files", files},
		{"rows_exported", res.RowsExported},
		{"rows_dropped", res.RowsDropped},
	}
	return a.emit(result, func() *table {
		t := &table{}
		t.add("rollups_updated", strconv.Itoa(res.RollupsUpdated))
		t.add("parquet_files", strings.Join(files, ","))
		t.add("rows_exported", strconv.FormatInt(res.RowsExported, 10))
		t.add("rows_dropped", strconv.FormatInt(res.RowsDropped, 10))
		return t
	})
}
