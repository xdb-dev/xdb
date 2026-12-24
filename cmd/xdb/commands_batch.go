package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/xdb-dev/xdb"
)

// Batch operations.
const (
	opPut    = "put"
	opPatch  = "patch"
	opAppend = "append"
	opDelete = "delete"
	opLink   = "link"
	opUnlink = "unlink"
)

// batchLine is one NDJSON line of xdb batch.
// For link/unlink ops, src/dst (matching --src/--dst) and uri/target are both accepted.
type batchLine struct {
	Op        string          `json:"op"`
	URI       string          `json:"uri,omitempty"`
	Src       string          `json:"src,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Edge      string          `json:"edge,omitempty"`
	Dst       string          `json:"dst,omitempty"`
	Target    string          `json:"target,omitempty"`
	Props     json.RawMessage `json:"props,omitempty"`
	IfVersion *int64          `json:"if_version,omitempty"`
}

// batchOp is a checked batch line, ready to run inside the transaction.
type batchOp struct {
	batchLine
	uri    xdb.URI
	record xdb.Record
	props  xdb.Props
}

var cmdBatch = command{
	name:    "batch",
	args:    "[-]",
	summary: "Run NDJSON ops (put, patch, append, delete, link, unlink) in one transaction",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		file := fs.String("file", "", `read the NDJSON ops from a file (default stdin)`)

		return func(ctx context.Context, a *app, args []string) error {
			if len(args) == 1 && args[0] != stdinToken {
				return usageErr("usage: xdb batch [- | --file <path>]")
			}
			if len(args) == 1 && *file != "" {
				return usageErr("pass only one of --file or -")
			}

			input := a.stdin
			if *file != "" && *file != stdinToken {
				f, err := os.Open(*file)
				if err != nil {
					return invalidArg("open batch file: %v", err)
				}
				defer f.Close()
				input = f
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			ops, err := readBatch(ctx, store, input)
			if err != nil {
				return err
			}

			results, err := runBatch(ctx, store, ops)
			if err != nil {
				return err
			}

			render := &table{header: []string{"OP", "URI", "VERSION/SEQ"}}
			for _, r := range results {
				obj := r.(object)
				position := ""
				hasPosition := len(obj) > 2 && (obj[2].key == "version" || obj[2].key == "seq")
				if hasPosition {
					position = strconv.FormatInt(obj[2].value.(int64), 10)
				}
				render.add(obj[0].value.(string), obj[1].value.(string), position)
			}
			return a.emitList(results, nil, func() *table { return render })
		}
	},
}

// readBatch reads and checks every op of r before any write. It skips blank
// lines.
func readBatch(ctx context.Context, store *xdb.Store, r io.Reader) ([]batchOp, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	schemas := map[string]*xdb.SchemaDef{}
	var ops []batchOp
	for n := 1; scanner.Scan(); n++ {
		text := bytes.TrimSpace(scanner.Bytes())
		if len(text) == 0 {
			continue
		}

		op, err := parseBatchLine(ctx, store, schemas, text)
		if err != nil {
			return nil, annotate(err, "line %d", n)
		}
		ops = append(ops, op)
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read batch: %w", err)
	}
	return ops, nil
}

func parseBatchLine(
	ctx context.Context,
	store *xdb.Store,
	schemas map[string]*xdb.SchemaDef,
	text []byte,
) (batchOp, error) {
	dec := json.NewDecoder(bytes.NewReader(text))
	dec.DisallowUnknownFields()

	var op batchOp
	if err := dec.Decode(&op.batchLine); err != nil {
		return batchOp{}, invalidArg("malformed op: %v", err)
	}

	if op.Op == opLink || op.Op == opUnlink {
		if op.Src != "" && op.URI != "" {
			return batchOp{}, invalidArg("%s: pass src or uri, not both", op.Op)
		}
		if op.Src != "" {
			op.URI = op.Src
		}
		if op.Dst != "" && op.Target != "" {
			return batchOp{}, invalidArg("%s: pass dst or target, not both", op.Op)
		}
		if op.Dst != "" {
			op.Target = op.Dst
		}
	} else if op.Src != "" || op.Dst != "" {
		return batchOp{}, invalidArg("%s does not accept src or dst; use uri", op.Op)
	}

	u, err := xdb.ParseURI(op.URI)
	if err != nil {
		return batchOp{}, err
	}
	op.uri = u

	switch op.Op {
	case opPut, opPatch:
		if op.Data == nil {
			return batchOp{}, invalidArg("%s needs data", op.Op)
		}

		def, err := cachedSchema(ctx, store, schemas, u)
		if err != nil {
			return batchOp{}, err
		}

		op.record, err = recordFromJSON(u.String(), op.Data, def)
		return op, err
	case opAppend:
		return parseAppend(ctx, store, schemas, op)
	case opDelete:
		return op, nil
	case opLink, opUnlink:
		if op.Edge == "" || op.Target == "" {
			return batchOp{}, invalidArg("%s needs edge and dst (or target)", op.Op)
		}
		if op.Props == nil || op.Op == opUnlink {
			return op, nil
		}

		op.props, err = propsFromJSON(op.Props)
		return op, err
	default:
		return batchOp{}, invalidArg("unknown op %q: want put, patch, append, delete, link, or unlink", op.Op)
	}
}

// parseAppend checks an append op and decodes its log entry. The store reports
// a missing schema.
func parseAppend(
	ctx context.Context,
	store *xdb.Store,
	schemas map[string]*xdb.SchemaDef,
	op batchOp,
) (batchOp, error) {
	if op.IfVersion != nil {
		return batchOp{}, invalidArg("append does not accept if_version: a log record has no version")
	}
	if op.Data == nil {
		return batchOp{}, invalidArg("append needs data")
	}
	u, err := schemaURI(op.URI)
	if err != nil {
		return batchOp{}, err
	}
	def, err := cachedSchema(ctx, store, schemas, u)
	if err != nil {
		return batchOp{}, err
	}
	if def != nil && def.Mode() != xdb.ModeLog {
		return batchOp{}, &xdb.Error{
			Code:    xdb.CodeSchemaViolation,
			URI:     u.String(),
			Message: fmt.Sprintf("schema %q is a %s schema, not a log", u.Schema(), def.Mode()),
			Err:     xdb.ErrSchemaViolation,
		}
	}

	op.record, err = entryFromJSON(op.Data, def)
	return op, err
}

func cachedSchema(
	ctx context.Context,
	store *xdb.Store,
	schemas map[string]*xdb.SchemaDef,
	u xdb.URI,
) (*xdb.SchemaDef, error) {
	key := u.SchemaURI().String()
	if def, ok := schemas[key]; ok {
		return def, nil
	}

	def, err := lookupSchema(ctx, store, u)
	if err != nil {
		return nil, err
	}
	schemas[key] = def
	return def, nil
}

// runBatch runs ops in one transaction on the namespace of the first op and
// returns one result per op.
func runBatch(ctx context.Context, store *xdb.Store, ops []batchOp) ([]any, error) {
	if len(ops) == 0 {
		return nil, nil
	}

	var results []any
	err := store.Tx(ctx, ops[0].uri.NS(), func(tx *xdb.Tx) error {
		results = results[:0]
		for i, op := range ops {
			result, err := runOp(ctx, tx, op)
			if err != nil {
				return annotate(err, "op %d (%s)", i+1, op.Op)
			}
			results = append(results, result)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

func runOp(ctx context.Context, tx *xdb.Tx, op batchOp) (object, error) {
	var opts []xdb.WriteOption
	if op.IfVersion != nil {
		opts = append(opts, xdb.IfVersion(*op.IfVersion))
	}

	uri := op.uri.String()
	switch op.Op {
	case opPut, opPatch:
		write := tx.Put
		if op.Op == opPatch {
			write = tx.Patch
		}

		rec, err := write(ctx, op.record, opts...)
		if err != nil {
			return nil, err
		}
		return object{{"op", op.Op}, {"uri", uri}, {"version", rec.Version()}}, nil
	case opAppend:
		rec, err := tx.Append(ctx, uri, op.record)
		if err != nil {
			return nil, err
		}
		return object{
			{"op", op.Op},
			{"uri", rec.URI().String()},
			{"seq", rec.Seq()},
			{"ts", rec.Timestamp().UTC().Format(time.RFC3339Nano)},
		}, nil
	case opDelete:
		remove := tx.Delete
		if op.uri.Attr() != "" {
			remove = tx.DeleteField
		}

		if err := remove(ctx, uri, opts...); err != nil {
			return nil, err
		}
		return object{{"op", op.Op}, {"uri", uri}}, nil
	}

	var err error
	if op.Op == opLink {
		var linkOpts []xdb.LinkOption
		if op.props != nil {
			linkOpts = append(linkOpts, op.props)
		}
		err = tx.Link(ctx, uri, op.Edge, op.Target, linkOpts...)
	} else {
		err = tx.Unlink(ctx, uri, op.Edge, op.Target)
	}
	if err != nil {
		return nil, err
	}

	return object{
		{"op", op.Op},
		{"uri", uri},
		{"edge", op.Edge},
		{"target", fullURI(op.Target)},
	}, nil
}

// annotate prefixes the message of err with a location such as "line 3".
func annotate(err error, format string, args ...any) error {
	where := fmt.Sprintf(format, args...)

	xe, ok := errors.AsType[*xdb.Error](err)
	if !ok {
		return fmt.Errorf("%s: %w", where, err)
	}

	out := *xe
	out.Message = where + ": " + messageOf(err)
	out.Err = err
	return &out
}
