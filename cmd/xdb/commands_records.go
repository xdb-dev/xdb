package main

import (
	"context"
	"encoding/json"
	"flag"
	"strconv"
	"strings"

	"github.com/xdb-dev/xdb"
)

// optionalInt is an int flag that records whether it was set.
type optionalInt struct {
	value int64
	set   bool
}

func (o *optionalInt) String() string {
	if o == nil || !o.set {
		return ""
	}
	return strconv.FormatInt(o.value, 10)
}

func (o *optionalInt) Set(s string) error {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	o.value = n
	o.set = true
	return nil
}

func addIfVersion(fs *flag.FlagSet) *optionalInt {
	v := &optionalInt{}
	fs.Var(v, "if-version", "write only when the stored version equals N")
	return v
}

func (o *optionalInt) writeOptions() []xdb.WriteOption {
	if !o.set {
		return nil
	}
	return []xdb.WriteOption{xdb.IfVersion(o.value)}
}

// splitList splits a comma-separated flag value and drops empty items.
func splitList(s string) []string {
	var out []string
	for item := range strings.SplitSeq(s, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}

// resolveURI picks the URI from --uri or a single positional argument,
// rejecting when both are set or (when required) when neither is set.
func resolveURI(flagVal string, args []string, required bool, usage string) (string, error) {
	if flagVal != "" && len(args) > 0 {
		return "", usageErr("pass the URI either with --uri or as a positional argument, not both")
	}
	if flagVal != "" {
		return flagVal, nil
	}
	if len(args) == 1 {
		return args[0], nil
	}
	if len(args) > 1 || required {
		return "", usageErr("usage: %s", usage)
	}
	return "", nil
}

var cmdGet = command{
	name:    "get",
	args:    "[--uri <uri>] [uri ...]",
	summary: "Print one or more records, or one attribute of a record (uri#attr)",
	maxArgs: -1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "record or attribute URI, e.g. posts/p-1 or prefs/u-1#theme")
		expand := fs.String("expand", "", "comma-separated single edges to hydrate")

		return func(ctx context.Context, a *app, args []string) error {
			if *uriFlag != "" && len(args) > 0 {
				return usageErr("pass the URI either with --uri or as positional arguments, not both")
			}

			var rawURIs []string
			if *uriFlag != "" {
				rawURIs = []string{*uriFlag}
			} else {
				rawURIs = args
			}
			if len(rawURIs) == 0 {
				return usageErr("usage: xdb get <uri>... [flags] (or --uri <uri>)")
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			var opts []xdb.GetOption
			if edges := splitList(*expand); len(edges) > 0 {
				opts = append(opts, xdb.Expand(edges))
			}

			if len(rawURIs) == 1 {
				u, err := xdb.ParseURI(rawURIs[0])
				if err != nil {
					return err
				}
				if u.Attr() != "" {
					v, err := store.GetField(ctx, u.String())
					if err != nil {
						return err
					}
					return a.emitValue(u, v)
				}
				if u.Depth() != 3 {
					return usageErr("xdb get needs a record or attribute URI; list a schema with xdb ls")
				}
				rec, err := store.Get(ctx, u.String(), opts...)
				if err != nil {
					return err
				}
				return a.emitRecord(rec)
			}

			parsed := make([]xdb.URI, len(rawURIs))
			canonical := make([]string, len(rawURIs))
			for i, raw := range rawURIs {
				u, err := xdb.ParseURI(raw)
				if err != nil {
					return err
				}
				if u.Attr() != "" || u.Depth() != 3 {
					return usageErr("xdb get with multiple URIs expects record URIs without #attr")
				}
				parsed[i] = u
				canonical[i] = u.String()
			}

			got, err := store.GetMany(ctx, canonical, opts...)
			if err != nil {
				return err
			}

			var recs []xdb.Record
			items := make([]any, 0, len(got))
			seen := make(map[string]bool, len(canonical))
			for _, key := range canonical {
				if seen[key] {
					continue
				}
				seen[key] = true
				rec, ok := got[key]
				if !ok {
					continue
				}
				obj, err := recordObject(rec)
				if err != nil {
					return err
				}
				recs = append(recs, rec)
				items = append(items, obj)
			}
			return a.emitList(items, nil, func() *table { return recordsTable(recs) })
		}
	},
}

func (a *app) emitRecord(rec xdb.Record) error {
	obj, err := recordObject(rec)
	if err != nil {
		return err
	}
	return a.emit(obj, func() *table { return recordTable(rec) })
}

func (a *app) emitValue(u xdb.URI, v xdb.Value) error {
	raw, err := valueJSON(v)
	if err != nil {
		return err
	}

	result := object{
		{"uri", u.String()},
		{"kind", v.Kind().String()},
		{"value", json.RawMessage(raw)},
	}
	return a.emit(result, func() *table {
		return &table{rows: [][]string{{cell(v)}}}
	})
}

// listFlags holds the query flags of ls, scan, and links.
type listFlags struct {
	filter string
	order  string
	limit  int
	offset int
	after  string
}

func addListFlags(fs *flag.FlagSet) *listFlags {
	l := &listFlags{}
	l.addQuery(fs)
	fs.IntVar(&l.limit, "limit", 0, "maximum items per page (0 = store default)")
	fs.IntVar(&l.offset, "offset", 0, "skip the first N items")
	return l
}

func (l *listFlags) addQuery(fs *flag.FlagSet) {
	fs.StringVar(&l.filter, "filter", "", `JSON query filter, e.g. '{"status":"published","views":{"gte":100}}'`)
	fs.StringVar(&l.order, "order", "", "comma-separated sort fields; prefix - for descending, e.g. -_updated,title")
}

func (l *listFlags) addAfter(fs *flag.FlagSet) {
	fs.StringVar(&l.after, "after", "", "continue after the next_cursor of an earlier ls with the same --order")
}

// isSet reports whether any query flag has a value.
func (l *listFlags) isSet() bool {
	return l.filter != "" || l.order != "" || l.limit != 0 || l.offset != 0 || l.after != ""
}

func (l *listFlags) options() []xdb.ListOption {
	var opts []xdb.ListOption
	if l.filter != "" {
		opts = append(opts, xdb.FilterJSON(l.filter))
	}
	if order := splitList(l.order); len(order) > 0 {
		opts = append(opts, xdb.OrderBy(order))
	}
	if l.limit != 0 {
		opts = append(opts, xdb.Limit(l.limit))
	}
	if l.offset != 0 {
		opts = append(opts, xdb.Offset(l.offset))
	}
	if l.after != "" {
		opts = append(opts, xdb.After(l.after))
	}
	return opts
}

var cmdList = command{
	name:    "ls",
	args:    "[--uri <uri>]",
	summary: "List namespaces (no uri), the schemas of xdb://ns, or the records of a schema",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "namespace or schema URI, e.g. posts or xdb://billing")
		expand := fs.String("expand", "", "comma-separated single edges to hydrate")
		query := addListFlags(fs)
		query.addAfter(fs)

		return func(ctx context.Context, a *app, args []string) error {
			raw, err := resolveURI(*uriFlag, args, false, "xdb ls [--uri <uri>] [flags]")
			if err != nil {
				return err
			}
			hasQuery := query.isSet() || *expand != ""
			if raw == "" {
				if hasQuery {
					return usageErr("--filter, --order, --limit, --offset, --after, and --expand need a schema URI")
				}
				return listNamespaces(ctx, a)
			}

			u, err := xdb.ParseURI(raw)
			if err != nil {
				return err
			}

			switch {
			case u.Attr() != "" || u.Depth() == 3:
				return usageErr("xdb ls lists a schema; read a record with xdb get")
			case u.Depth() == 1:
				if hasQuery {
					return usageErr("--filter, --order, --limit, --offset, --after, and --expand need a schema URI")
				}
				return listSchemas(ctx, a, u.NS())
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			opts := query.options()
			if edges := splitList(*expand); len(edges) > 0 {
				opts = append(opts, xdb.Expand(edges))
			}
			p, err := store.List(ctx, u.String(), opts...)
			if err != nil {
				return err
			}
			return a.emitRecords(p)
		}
	},
}

var cmdScan = command{
	name:    "scan",
	args:    "[--uri <uri>]",
	summary: "Stream every matching record of a schema (NDJSON unless -o is set)",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "schema URI, e.g. posts or xdb://billing/invoices")
		query := &listFlags{}
		query.addQuery(fs)
		query.addAfter(fs)
		fs.IntVar(&query.limit, "limit", 0, "maximum records in total (0 = all)")

		return func(ctx context.Context, a *app, args []string) error {
			raw, err := resolveURI(*uriFlag, args, true, "xdb scan --uri <uri> [flags]")
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}
			return a.streamRecords(store.Scan(ctx, raw, query.options()...))
		}
	},
}

func (a *app) emitRecords(p xdb.Page[xdb.Record]) error {
	var recs []xdb.Record
	items := make([]any, 0, p.Len())
	for rec := range p.All() {
		obj, err := recordObject(rec)
		if err != nil {
			return err
		}
		recs = append(recs, rec)
		items = append(items, obj)
	}
	return a.emitList(items, pageMeta(p), func() *table { return recordsTable(recs) })
}

// writeCommand builds put or patch.
func writeCommand(name, summary string, patch bool) command {
	return command{
		name:    name,
		args:    "[--uri <uri>] [-]",
		summary: summary,
		maxArgs: 2,
		setup: func(fs *flag.FlagSet) runFunc {
			uriFlag := fs.String("uri", "", "record URI, e.g. posts/p-1")
			ifVersion := addIfVersion(fs)
			body := addPayloadFlags(fs)

			return func(ctx context.Context, a *app, args []string) error {
				data, rest, err := body.read(a, args)
				if err != nil {
					return err
				}
				raw, err := resolveURI(*uriFlag, rest, true, "xdb "+name+" --uri <uri> [-] [flags]")
				if err != nil {
					return err
				}
				if data == nil {
					return usageErr("xdb %s needs a JSON payload: pass --json, --file, or -", name)
				}

				store, err := a.open()
				if err != nil {
					return err
				}

				rec, err := buildRecord(ctx, store, raw, data)
				if err != nil {
					return err
				}

				write := store.Put
				if patch {
					write = store.Patch
				}

				stored, err := write(ctx, rec, ifVersion.writeOptions()...)
				if err != nil {
					return err
				}
				return a.emitRecord(stored)
			}
		},
	}
}

// buildRecord decodes data as the record at raw with the kinds of its
// schema.
func buildRecord(ctx context.Context, store *xdb.Store, raw string, data []byte) (xdb.Record, error) {
	u, err := xdb.ParseURI(raw)
	if err != nil {
		return xdb.Record{}, err
	}

	isRecord := u.Depth() == 3 && u.Attr() == ""
	if !isRecord {
		return xdb.Record{}, invalidArg("want a record URI such as posts/p-1, got %q", raw)
	}

	def, err := lookupSchema(ctx, store, u)
	if err != nil {
		return xdb.Record{}, err
	}
	return recordFromJSON(u.String(), data, def)
}

var cmdPut = writeCommand(
	"put",
	"Create or replace a record from a JSON object",
	false,
)

var cmdPatch = writeCommand(
	"patch",
	"Update the attributes in a JSON object; null unsets an attribute",
	true,
)

var cmdRemove = command{
	name:    "rm",
	args:    "[--uri <uri>]",
	summary: "Delete a record, or one attribute of a record (uri#attr)",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "record or attribute URI, e.g. posts/p-1 or prefs/u-1#theme")
		ifVersion := addIfVersion(fs)

		return func(ctx context.Context, a *app, args []string) error {
			raw, err := resolveURI(*uriFlag, args, true, "xdb rm --uri <uri> [flags]")
			if err != nil {
				return err
			}
			u, err := xdb.ParseURI(raw)
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			remove := store.Delete
			if u.Attr() != "" {
				remove = store.DeleteField
			}

			if err := remove(ctx, u.String(), ifVersion.writeOptions()...); err != nil {
				return err
			}
			return a.emitDeleted(u.String())
		}
	},
}
