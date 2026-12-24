package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/xdb-dev/xdb"
)

// Output formats.
const (
	formatJSON   = "json"
	formatNDJSON = "ndjson"
	formatTable  = "table"
)

// codeInternal labels an error that carries no [xdb.ErrorCode].
const codeInternal xdb.ErrorCode = "INTERNAL"

// format returns the output format: the --output flag, or table on a
// terminal and json otherwise.
func (a *app) format() (string, error) {
	switch a.output {
	case formatJSON, formatNDJSON, formatTable:
		return a.output, nil
	case "":
	default:
		return "", usageErr("unknown output format %q: want json, ndjson, or table", a.output)
	}

	if isTerminal(a.stdout) {
		return formatTable, nil
	}
	return formatJSON, nil
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}

	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// table renders rows under a header with aligned columns.
type table struct {
	header []string
	rows   [][]string
}

func (t *table) add(cells ...string) {
	t.rows = append(t.rows, cells)
}

func (t *table) write(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if len(t.header) > 0 {
		fmt.Fprintln(tw, strings.Join(t.header, "\t"))
	}
	for _, row := range t.rows {
		fmt.Fprintln(tw, strings.Join(row, "\t"))
	}
	return tw.Flush()
}

// page carries the paging fields of a list result.
type page struct {
	total  int
	next   int
	cursor string
}

func pageMeta[T any](p xdb.Page[T]) *page {
	return &page{
		total:  p.Total(),
		next:   p.NextOffset(),
		cursor: p.NextCursor(),
	}
}

// emit writes one result: indented JSON, one NDJSON line, or the table that
// render builds.
func (a *app) emit(v any, render func() *table) error {
	format, err := a.format()
	if err != nil {
		return err
	}

	switch format {
	case formatTable:
		return render().write(a.stdout)
	case formatNDJSON:
		return writeJSON(a.stdout, v, false)
	default:
		return writeJSON(a.stdout, v, true)
	}
}

// emitList writes a list result: {"items": [...]} with the paging fields of
// meta as JSON, one item per line as NDJSON, or the table that render builds.
func (a *app) emitList(items []any, meta *page, render func() *table) error {
	format, err := a.format()
	if err != nil {
		return err
	}

	switch format {
	case formatTable:
		return render().write(a.stdout)
	case formatNDJSON:
		for _, item := range items {
			if err := writeJSON(a.stdout, item, false); err != nil {
				return err
			}
		}
		return nil
	}

	if items == nil {
		items = []any{}
	}
	out := object{{"items", items}}
	if meta != nil {
		out = append(out, field{"total", meta.total}, field{"next_offset", meta.next})
		if meta.cursor != "" {
			out = append(out, field{"next_cursor", meta.cursor})
		}
	}
	return writeJSON(a.stdout, out, true)
}

func writeJSON(w io.Writer, v any, indent bool) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	return enc.Encode(v)
}

// field is one key of an [object].
type field struct {
	key   string
	value any
}

// object is a JSON object that keeps its keys in order.
type object []field

// MarshalJSON encodes o with its keys in order.
func (o object) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, f := range o {
		if i > 0 {
			buf.WriteByte(',')
		}

		key, err := json.Marshal(f.key)
		if err != nil {
			return nil, err
		}
		val, err := marshalNoEscape(f.value)
		if err != nil {
			return nil, err
		}

		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(val)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// --- Values, records, links ---

// valueJSON encodes v as its JSON wire form: bytes as base64, times as
// RFC 3339 with nanoseconds in UTC, and JSON as the raw document.
func valueJSON(v xdb.Value) (json.RawMessage, error) {
	switch v.Kind() {
	case xdb.String:
		s, err := v.AsString()
		if err != nil {
			return nil, err
		}
		return marshalNoEscape(s)
	case xdb.Int:
		n, err := v.AsInt()
		if err != nil {
			return nil, err
		}
		return strconv.AppendInt(nil, n, 10), nil
	case xdb.Float:
		f, err := v.AsFloat()
		if err != nil {
			return nil, err
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return marshalNoEscape(v.String())
		}
		return json.Marshal(f)
	case xdb.Bool:
		b, err := v.AsBool()
		if err != nil {
			return nil, err
		}
		return json.Marshal(b)
	case xdb.Bytes:
		b, err := v.AsBytes()
		if err != nil {
			return nil, err
		}
		return json.Marshal(base64.StdEncoding.EncodeToString(b))
	case xdb.Time:
		t, err := v.AsTime()
		if err != nil {
			return nil, err
		}
		return json.Marshal(t.UTC().Format(time.RFC3339Nano))
	case xdb.JSON:
		return v.AsJSON()
	default:
		return json.RawMessage("null"), nil
	}
}

// attrsObject encodes attrs in their iteration order.
func attrsObject(attrs func(yield func(string, xdb.Value) bool)) (object, error) {
	out := object{}
	for name, v := range attrs {
		raw, err := valueJSON(v)
		if err != nil {
			return nil, fmt.Errorf("attribute %q: %w", name, err)
		}
		out = append(out, field{name, raw})
	}
	return out, nil
}

// recordObject encodes rec as a flat object: _uri, _version, and _updated,
// then the attributes in name order. A log record has seq and _ts in place of
// _version and _updated. [recordFromJSON] and [entryFromJSON] skip these keys,
// so the output of get feeds put or append.
func recordObject(rec xdb.Record) (object, error) {
	attrs, err := attrsObject(rec.Attrs())
	if err != nil {
		return nil, err
	}

	out := object{
		{"_uri", rec.URI().String()},
		{"_version", rec.Version()},
		{"_updated", formatTime(rec.Updated())},
	}
	if isLogRecord(rec) {
		out = object{
			{"_uri", rec.URI().String()},
			{"seq", rec.Seq()},
			{"_ts", formatTime(rec.Timestamp())},
		}
	}
	return append(out, attrs...), nil
}

func isLogRecord(rec xdb.Record) bool { return rec.Seq() != 0 }

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func linkObject(l xdb.Link) (object, error) {
	props, err := attrsObject(l.Props())
	if err != nil {
		return nil, err
	}

	out := object{
		{"src", l.Src().String()},
		{"edge", l.Edge()},
		{"dst", l.Dst().String()},
		{"updated", formatTime(l.Updated())},
		{"props", props},
	}

	rec, ok := l.Record()
	if !ok {
		return out, nil
	}

	recObj, err := recordObject(rec)
	if err != nil {
		return nil, err
	}
	return append(out, field{"record", recObj}), nil
}

func planObject(plan xdb.Plan) object {
	changes := []any{}
	for c := range plan.Changes() {
		changes = append(changes, object{
			{"kind", c.Kind()},
			{"schema", c.Schema().String()},
			{"target", c.Target()},
			{"detail", c.Detail()},
			{"destructive", c.Destructive()},
		})
	}

	sql := plan.SQL()
	if sql == nil {
		sql = []string{}
	}
	return object{
		{"ns", plan.NS()},
		{"destructive", plan.HasDestructive()},
		{"changes", changes},
		{"sql", sql},
	}
}

// --- Tables ---

func cell(v xdb.Value) string {
	if v.IsNull() {
		return ""
	}
	return v.String()
}

func recordTable(rec xdb.Record) *table {
	t := &table{header: []string{"ATTR", "VALUE"}}
	t.add("_uri", rec.URI().String())
	if isLogRecord(rec) {
		t.add("seq", strconv.FormatInt(rec.Seq(), 10))
		t.add("_ts", formatTime(rec.Timestamp()))
	} else {
		t.add("_version", strconv.FormatInt(rec.Version(), 10))
		t.add("_updated", formatTime(rec.Updated()))
	}
	for name, v := range rec.Attrs() {
		t.add(name, cell(v))
	}
	return t
}

func recordsTable(recs []xdb.Record) *table {
	var names []string
	for _, rec := range recs {
		for name := range rec.Attrs() {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)

	isLog := len(recs) > 0 && isLogRecord(recs[0])
	header := []string{"ID", "VERSION", "UPDATED"}
	if isLog {
		header = []string{"SEQ", "TS"}
	}
	t := &table{header: append(header, names...)}
	for _, rec := range recs {
		row := []string{
			rec.URI().ID(),
			strconv.FormatInt(rec.Version(), 10),
			formatTime(rec.Updated()),
		}
		if isLog {
			row = []string{
				strconv.FormatInt(rec.Seq(), 10),
				formatTime(rec.Timestamp()),
			}
		}
		for _, name := range names {
			v, _ := rec.Get(name)
			row = append(row, cell(v))
		}
		t.add(row...)
	}
	return t
}

func linksTable(links []xdb.Link) *table {
	hasRec := false
	for _, l := range links {
		if _, ok := l.Record(); ok {
			hasRec = true
			break
		}
	}

	header := []string{"SRC", "EDGE", "DST", "PROPS"}
	if hasRec {
		header = append(header, "RECORD")
	}
	t := &table{header: header}
	for _, l := range links {
		var props []string
		for name, v := range l.Props() {
			props = append(props, name+"="+cell(v))
		}
		row := []string{l.Src().String(), l.Edge(), l.Dst().String(), strings.Join(props, " ")}
		if hasRec {
			var attrs []string
			if rec, ok := l.Record(); ok {
				for name, v := range rec.Attrs() {
					attrs = append(attrs, name+"="+cell(v))
				}
			}
			row = append(row, strings.Join(attrs, " "))
		}
		t.add(row...)
	}
	return t
}

func schemasTable(defs []xdb.SchemaDef) *table {
	t := &table{header: []string{"SCHEMA", "MODE", "FIELDS", "EDGES", "DESCRIPTION"}}
	for _, def := range defs {
		t.add(
			def.URI().String(),
			string(def.Mode()),
			strconv.Itoa(count(def.Fields())),
			strconv.Itoa(count(def.Edges())),
			def.Description(),
		)
	}
	return t
}

func count[K, V any](seq func(yield func(K, V) bool)) int {
	n := 0
	for range seq {
		n++
	}
	return n
}

func schemaTable(def xdb.SchemaDef) *table {
	t := &table{header: []string{"NAME", "KIND", "TYPE", "REQUIRED", "DEFAULT", "DESCRIPTION"}}
	for name, f := range def.Fields() {
		defStr := ""
		if !f.Default().IsNull() {
			defStr = cell(f.Default())
		}
		t.add(name, "field", f.Kind().String(), strconv.FormatBool(f.Required()), defStr, f.Description())
	}
	for name, e := range def.Edges() {
		kind := "edge " + string(e.Cardinality())
		t.add(name, kind, e.Target(), strconv.FormatBool(e.Required()), "", e.Description())
	}
	for name, r := range def.Rollups() {
		t.add(name, "rollup "+string(r.Mode()), rollupSummary(r), "", "", "")
	}
	for cols := range def.Indexes() {
		t.add(strings.Join(cols, ","), "index", "", "", "", "")
	}
	if part, ok := def.Partition(); ok {
		t.add(part.Field(), "partition", string(part.Interval()), "", "", "")
	}
	if key := def.IdempotencyKey(); key != "" {
		t.add(key, "idempotency key", "", "", "", "")
	}
	return t
}

// rollupSummary lists the group and metric aliases of r.
func rollupSummary(r xdb.RollupDef) string {
	groups := make([]string, 0, 4)
	metrics := make([]string, 0, 4)
	for g := range r.Groups() {
		groups = append(groups, g.Alias())
	}
	for m := range r.Metrics() {
		metrics = append(metrics, m.Alias())
	}
	return strings.Join(groups, ",") + " -> " + strings.Join(metrics, ",")
}

func planTable(plan xdb.Plan) *table {
	t := &table{header: []string{"KIND", "SCHEMA", "TARGET", "DESTRUCTIVE", "DETAIL"}}
	for c := range plan.Changes() {
		t.add(
			string(c.Kind()),
			c.Schema().String(),
			c.Target(),
			strconv.FormatBool(c.Destructive()),
			c.Detail(),
		)
	}
	return t
}

// --- Errors ---

// errSilentUsage reports a usage error that was already printed.
var errSilentUsage = errors.New("usage")

// usageError is a malformed command line. It exits with code 2.
type usageError struct {
	msg string
}

func (e *usageError) Error() string { return e.msg }

func usageErr(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}

// errorCodes maps the sentinel errors of xdb to their codes.
var errorCodes = []struct {
	err  error
	code xdb.ErrorCode
}{
	{xdb.ErrNotFound, xdb.CodeNotFound},
	{xdb.ErrAlreadyExists, xdb.CodeAlreadyExists},
	{xdb.ErrConflict, xdb.CodeConflict},
	{xdb.ErrUniqueViolation, xdb.CodeUniqueViolation},
	{xdb.ErrSchemaViolation, xdb.CodeSchemaViolation},
	{xdb.ErrCrossNamespaceTx, xdb.CodeCrossNamespaceTx},
	{xdb.ErrDestructiveMigration, xdb.CodeDestructiveMigration},
	{xdb.ErrUnsupported, xdb.CodeUnsupported},
	{xdb.ErrNotImplemented, xdb.CodeNotImplemented},
	{xdb.ErrInvalidArgument, xdb.CodeInvalidArgument},
	{xdb.ErrInvalidURI, xdb.CodeInvalidArgument},
	{xdb.ErrInvalidFilter, xdb.CodeInvalidArgument},
	{xdb.ErrTypeMismatch, xdb.CodeInvalidArgument},
}

// toError converts err into the [xdb.Error] that the CLI prints.
func toError(err error) *xdb.Error {
	if usage, ok := errors.AsType[*usageError](err); ok {
		return &xdb.Error{
			Code:    xdb.CodeInvalidArgument,
			Message: usage.msg,
			Hint:    `run "xdb help" or "xdb describe commands"`,
		}
	}

	if xe, ok := errors.AsType[*xdb.Error](err); ok {
		out := *xe
		out.Message = messageOf(err)
		return &out
	}

	code := codeInternal
	for _, ec := range errorCodes {
		if errors.Is(err, ec.err) {
			code = ec.code
			break
		}
	}
	return &xdb.Error{
		Code:    code,
		Message: err.Error(),
	}
}

// messageOf returns the message of err without the "xdb [CODE]" prefix of
// [xdb.Error]. It joins the messages of a joined error with "; ".
func messageOf(err error) string {
	if xe, ok := err.(*xdb.Error); ok {
		return xe.Message
	}

	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return err.Error()
	}

	var msgs []string
	for _, e := range joined.Unwrap() {
		msgs = append(msgs, messageOf(e))
	}
	return strings.Join(msgs, "; ")
}

// report prints err as one JSON line on stderr and returns the exit code.
func (a *app) report(err error) int {
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, errSilentUsage):
		return exitUsage
	}

	xe := toError(err)
	_ = writeJSON(a.stderr, xe, false)

	if _, isUsage := errors.AsType[*usageError](err); isUsage {
		return exitUsage
	}
	return exitError
}
