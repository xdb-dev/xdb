package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// stdinToken is the positional argument that reads a payload from stdin.
const stdinToken = "-"

// payload holds the --json and --file flags of a command that reads a JSON
// payload.
type payload struct {
	json string
	file string
}

func addPayloadFlags(fs *flag.FlagSet) *payload {
	p := &payload{}
	fs.StringVar(&p.json, "json", "", "JSON payload")
	fs.StringVar(&p.file, "file", "", `read the JSON payload from a file ("-" for stdin)`)
	return p
}

// read returns the payload from --json, --file, or the "-" token in args,
// and the args without the token. It returns nil data when no source is
// given.
func (p *payload) read(a *app, args []string) ([]byte, []string, error) {
	rest := slices.DeleteFunc(slices.Clone(args), func(arg string) bool {
		return arg == stdinToken
	})
	fromStdin := len(rest) < len(args)

	sources := 0
	for _, set := range []bool{p.json != "", p.file != "", fromStdin} {
		if set {
			sources++
		}
	}
	if sources > 1 {
		return nil, nil, usageErr("pass only one of --json, --file, or -")
	}

	switch {
	case p.json != "":
		return []byte(p.json), rest, nil
	case p.file == stdinToken || fromStdin:
		data, err := io.ReadAll(a.stdin)
		if err != nil {
			return nil, nil, fmt.Errorf("read stdin: %w", err)
		}
		return data, rest, nil
	case p.file != "":
		data, err := os.ReadFile(p.file)
		if err != nil {
			return nil, nil, invalidArg("read payload: %v", err)
		}
		return data, rest, nil
	default:
		return nil, rest, nil
	}
}

func invalidArg(format string, args ...any) error {
	return &xdb.Error{
		Code:    xdb.CodeInvalidArgument,
		Message: fmt.Sprintf(format, args...),
		Err:     xdb.ErrInvalidArgument,
	}
}

// metaKeys are the keys of a record object that [recordObject] writes and
// [recordFromJSON] skips.
var metaKeys = []string{"_uri", "_version", "_updated"}

// logMetaKeys are the metadata keys of a log record.
var logMetaKeys = []string{"_uri", "seq", "_ts"}

// decodeObject decodes data as one JSON object.
func decodeObject(data []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, invalidArg("payload must be a JSON object")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil {
		return nil, invalidArg("malformed JSON payload: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalidArg("unexpected data after the JSON payload")
	}
	return obj, nil
}

// lookupSchema returns the schema of the record at uri, or nil when the
// schema does not exist. The store then reports the missing schema.
func lookupSchema(ctx context.Context, store *xdb.Store, uri xdb.URI) (*xdb.SchemaDef, error) {
	def, err := store.GetSchema(ctx, uri.SchemaURI().String())
	if errors.Is(err, xdb.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &def, nil
}

// recordFromJSON builds the record at uri from the JSON object data. A key
// declared on def decodes as its field kind, and a single edge as a record
// ID string. Keys on a KV schema infer their kind from the JSON value.
func recordFromJSON(uri string, data []byte, def *xdb.SchemaDef) (xdb.Record, error) {
	attrs, err := attrsFromJSON(data, def, metaKeys)
	if err != nil {
		return xdb.Record{}, err
	}
	return xdb.NewRecord(uri, attrs...)
}

// entryFromJSON builds a record to append to the log def. It decodes data as
// [recordFromJSON] does.
func entryFromJSON(data []byte, def *xdb.SchemaDef) (xdb.Record, error) {
	attrs, err := attrsFromJSON(data, def, logMetaKeys)
	if err != nil {
		return xdb.Record{}, err
	}
	return xdb.NewEntry(attrs...)
}

// attrsFromJSON decodes the keys of the JSON object data, except those in
// skip.
func attrsFromJSON(data []byte, def *xdb.SchemaDef, skip []string) ([]xdb.AttrPair, error) {
	obj, err := decodeObject(data)
	if err != nil {
		return nil, err
	}

	attrs := make([]xdb.AttrPair, 0, len(obj))
	for name, raw := range obj {
		if slices.Contains(skip, name) {
			continue
		}
		v, err := attrValue(def, name, raw)
		if err != nil {
			return nil, err
		}
		attrs = append(attrs, xdb.Attr(name, v))
	}
	return attrs, nil
}

// propsFromJSON decodes the edge properties in data. Each value infers its
// kind.
func propsFromJSON(data []byte) (xdb.Props, error) {
	obj, err := decodeObject(data)
	if err != nil {
		return nil, err
	}

	props := make(xdb.Props, 0, len(obj))
	for name, raw := range obj {
		v, err := inferValue(raw)
		if err != nil {
			return nil, invalidArg("prop %q: %v", name, err)
		}
		props = append(props, xdb.Attr(name, v))
	}
	return props, nil
}

func attrValue(def *xdb.SchemaDef, name string, raw json.RawMessage) (xdb.Value, error) {
	if def != nil {
		if f, ok := def.Field(name); ok {
			v, err := kindValue(raw, f.Kind())
			if err != nil {
				return xdb.Value{}, invalidArg("field %q: want %s, got %s", name, f.Kind(), raw)
			}
			return v, nil
		}

		e, isEdge := def.Edge(name)
		isSingle := isEdge && e.Cardinality() == xdb.Single
		if isSingle {
			v, err := kindValue(raw, xdb.String)
			if err != nil {
				return xdb.Value{}, invalidArg("edge %q: want a record ID string, got %s", name, raw)
			}
			return v, nil
		}
	}

	v, err := inferValue(raw)
	if err != nil {
		return xdb.Value{}, invalidArg("attribute %q: %v", name, err)
	}
	return v, nil
}

// kindValue decodes raw as a value of kind. JSON null gives the null value.
func kindValue(raw json.RawMessage, kind xdb.Kind) (xdb.Value, error) {
	raw = bytes.TrimSpace(raw)
	if string(raw) == "null" {
		return xdb.Value{}, nil
	}

	switch kind {
	case xdb.Int:
		n, err := strconv.ParseInt(string(raw), 10, 64)
		return xdb.IntVal(n), err
	case xdb.Float:
		if !isJSONNumber(raw) {
			return xdb.Value{}, errNotNumber
		}
		f, err := strconv.ParseFloat(string(raw), 64)
		return xdb.FloatVal(f), err
	case xdb.Bool:
		var b bool
		err := json.Unmarshal(raw, &b)
		return xdb.BoolVal(b), err
	case xdb.JSON:
		var buf bytes.Buffer
		err := json.Compact(&buf, raw)
		return xdb.JSONVal(buf.Bytes()), err
	}

	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return xdb.Value{}, err
	}

	switch kind {
	case xdb.Bytes:
		b, err := base64.StdEncoding.DecodeString(s)
		return xdb.BytesVal(b), err
	case xdb.Time:
		t, err := time.Parse(time.RFC3339Nano, s)
		return xdb.TimeVal(t), err
	default:
		return xdb.StringVal(s), nil
	}
}

var errNotNumber = errors.New("not a number")

func isJSONNumber(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}
	c := raw[0]
	return c == '-' || (c >= '0' && c <= '9')
}

// inferValue decodes raw by its JSON type: a string, an int for a number
// without a fraction or an exponent, a float for other numbers, a bool, null,
// or a JSON document for an object or an array.
func inferValue(raw json.RawMessage) (xdb.Value, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return xdb.Value{}, errors.New("empty value")
	}

	switch raw[0] {
	case '"':
		return kindValue(raw, xdb.String)
	case 't', 'f':
		return kindValue(raw, xdb.Bool)
	case 'n':
		return xdb.Value{}, nil
	case '{', '[':
		return kindValue(raw, xdb.JSON)
	}

	isInteger := !strings.ContainsAny(string(raw), ".eE")
	if isInteger {
		if v, err := kindValue(raw, xdb.Int); err == nil {
			return v, nil
		}
	}
	return kindValue(raw, xdb.Float)
}
