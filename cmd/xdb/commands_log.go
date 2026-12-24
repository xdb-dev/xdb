package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"strconv"
	"time"

	"github.com/xdb-dev/xdb"
)

var cmdAppend = command{
	name:    "append",
	args:    "[--uri <schema>] [-]",
	summary: "Append records to a log schema from one JSON object, or from an NDJSON stream",
	maxArgs: 2,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "log schema URI, e.g. events or xdb://billing/events")
		stdin := fs.Bool("stdin", false, "read one JSON object per record from stdin, and append all of them or none")
		body := addPayloadFlags(fs)

		return func(ctx context.Context, a *app, args []string) error {
			if *stdin {
				args = append(args, stdinToken)
			}
			data, rest, err := body.read(a, args)
			if err != nil {
				return err
			}
			raw, err := resolveURI(*uriFlag, rest, true, "xdb append --uri <schema> [-] [flags]")
			if err != nil {
				return err
			}
			if data == nil {
				return usageErr("xdb append needs a JSON payload: pass --json, --file, or --stdin")
			}
			u, err := schemaURI(raw)
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}
			def, err := lookupSchema(ctx, store, u)
			if err != nil {
				return err
			}

			if body.json != "" {
				return a.appendOne(ctx, store, u, data, def)
			}
			return a.appendStream(ctx, store, u, data, def)
		}
	},
}

func (a *app) appendOne(ctx context.Context, store *xdb.Store, u xdb.URI, data []byte, def *xdb.SchemaDef) error {
	entry, err := entryFromJSON(data, def)
	if err != nil {
		return err
	}
	rec, err := store.Append(ctx, u.String(), entry)
	if err != nil {
		return err
	}
	return a.emitRecord(rec)
}

// appendStream appends every JSON object of data in one transaction.
func (a *app) appendStream(ctx context.Context, store *xdb.Store, u xdb.URI, data []byte, def *xdb.SchemaDef) error {
	var entries []xdb.Record
	dec := json.NewDecoder(bytes.NewReader(data))
	for n := 1; ; n++ {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return invalidArg("record %d: malformed JSON: %v", n, err)
		}
		entry, err := entryFromJSON(raw, def)
		if err != nil {
			return annotate(err, "record %d", n)
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return invalidArg("the payload has no JSON objects")
	}

	recs, err := store.AppendMany(ctx, u.String(), entries)
	if err != nil {
		return err
	}
	items := make([]any, 0, len(recs))
	for _, rec := range recs {
		obj, err := recordObject(rec)
		if err != nil {
			return err
		}
		items = append(items, obj)
	}
	return a.emitList(items, nil, func() *table { return recordsTable(recs) })
}

var cmdPrune = command{
	name:    "prune",
	args:    "[--uri <schema>]",
	summary: "Delete the oldest records of a log schema",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "log schema URI, e.g. events or xdb://billing/events")
		before := fs.String("before", "", "delete the records with _ts before this RFC 3339 time")
		beforeSeq := &optionalInt{}
		fs.Var(beforeSeq, "before-seq", "delete the records with seq below N")

		return func(ctx context.Context, a *app, args []string) error {
			raw, err := resolveURI(*uriFlag, args, true, "xdb prune --uri <schema> [flags]")
			if err != nil {
				return err
			}
			opts, err := pruneOptions(*before, beforeSeq)
			if err != nil {
				return err
			}
			u, err := schemaURI(raw)
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}
			n, err := store.Prune(ctx, u.String(), opts...)
			if err != nil {
				return err
			}
			result := object{
				{"uri", u.String()},
				{"pruned", n},
			}
			return a.emit(result, func() *table {
				return &table{rows: [][]string{{"pruned " + strconv.FormatInt(n, 10) + " from " + u.String()}}}
			})
		}
	},
}

// pruneOptions returns the cutoffs of prune. With both, a record must be
// before each of them.
func pruneOptions(before string, beforeSeq *optionalInt) ([]xdb.PruneOption, error) {
	if before == "" && !beforeSeq.set {
		return nil, usageErr("xdb prune needs a cutoff: pass --before, --before-seq, or both")
	}

	var opts []xdb.PruneOption
	if before != "" {
		cutoff, err := parseBefore(before)
		if err != nil {
			return nil, err
		}
		opts = append(opts, cutoff)
	}
	if beforeSeq.set {
		if beforeSeq.value < 1 {
			return nil, usageErr("--before-seq must be above 0")
		}
		opts = append(opts, xdb.BeforeSeq(beforeSeq.value))
	}
	return opts, nil
}

// parseBefore parses the value of --before.
func parseBefore(raw string) (xdb.BeforeTime, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return xdb.BeforeTime{}, usageErr("--before %q must be an RFC 3339 time such as 2026-12-23T00:00:00Z", raw)
	}
	return xdb.BeforeTime(t), nil
}
