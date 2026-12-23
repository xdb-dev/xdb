package drivertest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// --- Assertions (stdlib only) ---

func requireNoError(t *testing.T, err error, format string, args ...any) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: unexpected error: %v", fmt.Sprintf(format, args...), err)
	}
}

func requireErrorIs(t *testing.T, err, target error, format string, args ...any) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("%s: error = %v, want errors.Is %v", fmt.Sprintf(format, args...), err, target)
	}
}

func requireError(t *testing.T, err error, format string, args ...any) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: got nil error, want an error", fmt.Sprintf(format, args...))
	}
}

func requireEqual[T comparable](t *testing.T, got, want T, format string, args ...any) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %v, want %v", fmt.Sprintf(format, args...), got, want)
	}
}

func requireTrue(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf("%s", fmt.Sprintf(format, args...))
	}
}

func requireStrings(t *testing.T, got, want []string, format string, args ...any) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %q, want %q", fmt.Sprintf(format, args...), got, want)
	}
}

// --- Values ---

// valuesEqual compares two values by kind and data. JSON values compare as
// documents, so key order and whitespace do not matter.
func valuesEqual(got, want xdb.Value) bool {
	if got.Kind() != want.Kind() {
		return false
	}
	if want.Kind() != xdb.JSON {
		return got.Equal(want)
	}

	gotDoc, gotErr := decodeJSON(got)
	wantDoc, wantErr := decodeJSON(want)
	if gotErr != nil || wantErr != nil {
		return false
	}
	return reflect.DeepEqual(gotDoc, wantDoc)
}

func decodeJSON(v xdb.Value) (any, error) {
	raw, err := v.AsJSON()
	if err != nil {
		return nil, err
	}
	var doc any
	err = json.Unmarshal(raw, &doc)
	return doc, err
}

func requireValue(t *testing.T, got, want xdb.Value, format string, args ...any) {
	t.Helper()
	if !valuesEqual(got, want) {
		t.Fatalf("%s = %s(%v), want %s(%v)",
			fmt.Sprintf(format, args...),
			got.Kind(),
			got,
			want.Kind(),
			want,
		)
	}
}

// expect adjusts want to the time precision of the backend.
func (e *env) expect(want xdb.Value) xdb.Value {
	if want.Kind() != xdb.Time || e.opts.TimePrecision <= 0 {
		return want
	}
	ts, err := want.AsTime()
	if err != nil {
		return want
	}
	return xdb.TimeVal(ts.Truncate(e.opts.TimePrecision))
}

// expectTime adjusts want to the time precision of the backend.
func (e *env) expectTime(want time.Time) time.Time {
	if e.opts.TimePrecision <= 0 {
		return want.UTC()
	}
	return want.Truncate(e.opts.TimePrecision).UTC()
}

// --- Records ---

func recordURI(schema, id string) string {
	return "xdb:///" + schema + "/" + id
}

func fieldURI(schema, id, attr string) string {
	return recordURI(schema, id) + "#" + attr
}

func schemaURI(def xdb.SchemaDef) string {
	return def.URI().String()
}

// requireAttr checks that rec holds want at name.
func requireAttr(t *testing.T, rec xdb.Record, name string, want xdb.Value) {
	t.Helper()
	got, ok := rec.Get(name)
	if !ok {
		t.Fatalf("%s: attribute %q is missing, want %s(%v)", rec.URI(), name, want.Kind(), want)
	}
	requireValue(t, got, want, "%s#%s", rec.URI(), name)
}

// requireAttrUnset checks that rec has no value at name. A backend may omit
// the attribute or return it as null.
func requireAttrUnset(t *testing.T, rec xdb.Record, name string) {
	t.Helper()
	got, ok := rec.Get(name)
	if ok && !got.IsNull() {
		t.Fatalf("%s#%s = %s(%v), want unset", rec.URI(), name, got.Kind(), got)
	}
}

// recordIDs returns the record IDs of page in page order.
func recordIDs(page xdb.Page[xdb.Record]) []string {
	var ids []string
	for rec := range page.All() {
		ids = append(ids, rec.URI().ID())
	}
	return ids
}

// sortedRecordIDs returns the record IDs of page in ascending order.
func sortedRecordIDs(page xdb.Page[xdb.Record]) []string {
	ids := recordIDs(page)
	slices.Sort(ids)
	return ids
}

// sortStrings returns a sorted copy of s.
func sortStrings(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

// linkDsts returns the target URIs of page in ascending order.
func linkDsts(page xdb.Page[xdb.Link]) []string {
	var out []string
	for l := range page.All() {
		out = append(out, l.Dst().String())
	}
	slices.Sort(out)
	return out
}

// linkSrcs returns the source URIs of page in ascending order.
func linkSrcs(page xdb.Page[xdb.Link]) []string {
	var out []string
	for l := range page.All() {
		out = append(out, l.Src().String())
	}
	slices.Sort(out)
	return out
}

// walkResult formats nodes as "id@depth", sorted by depth and then ID.
func walkResult(nodes []xdb.WalkNode) []string {
	sorted := slices.Clone(nodes)
	slices.SortFunc(sorted, func(a, b xdb.WalkNode) int {
		if a.Depth() != b.Depth() {
			return a.Depth() - b.Depth()
		}
		return strings.Compare(a.URI().ID(), b.URI().ID())
	})

	out := make([]string, 0, len(sorted))
	for _, n := range sorted {
		out = append(out, fmt.Sprintf("%s@%d", n.URI().ID(), n.Depth()))
	}
	return out
}

// schemaShape encodes def as JSON without its revision, so a stored schema
// compares equal to the declared one.
func schemaShape(t *testing.T, def xdb.SchemaDef) string {
	t.Helper()

	raw, err := json.Marshal(def)
	requireNoError(t, err, "marshal schema %s", def.URI())

	var doc map[string]any
	err = json.Unmarshal(raw, &doc)
	requireNoError(t, err, "unmarshal schema %s", def.URI())
	delete(doc, "revision")

	out, err := json.Marshal(doc)
	requireNoError(t, err, "re-marshal schema %s", def.URI())
	return string(out)
}

func schemaNames(defs []xdb.SchemaDef) []string {
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.URI().Schema())
	}
	slices.Sort(names)
	return names
}

// --- Store shortcuts that fail the test on error ---

func (e *env) define(t *testing.T, defs ...xdb.SchemaDef) {
	t.Helper()
	for _, def := range defs {
		err := e.store.Define(e.ctx, def)
		requireNoError(t, err, "Define(%s)", def.URI())
	}
}

func (e *env) record(t *testing.T, uri string, attrs ...xdb.AttrPair) xdb.Record {
	t.Helper()
	rec, err := xdb.NewRecord(uri, attrs...)
	requireNoError(t, err, "NewRecord(%s)", uri)
	return rec
}

func (e *env) put(t *testing.T, uri string, attrs ...xdb.AttrPair) xdb.Record {
	t.Helper()
	got, err := e.store.Put(e.ctx, e.record(t, uri, attrs...))
	requireNoError(t, err, "Put(%s)", uri)
	return got
}

func (e *env) patch(t *testing.T, uri string, attrs ...xdb.AttrPair) xdb.Record {
	t.Helper()
	got, err := e.store.Patch(e.ctx, e.record(t, uri, attrs...))
	requireNoError(t, err, "Patch(%s)", uri)
	return got
}

func (e *env) get(t *testing.T, uri string, opts ...xdb.GetOption) xdb.Record {
	t.Helper()
	got, err := e.store.Get(e.ctx, uri, opts...)
	requireNoError(t, err, "Get(%s)", uri)
	return got
}

func (e *env) list(t *testing.T, uri string, opts ...xdb.ListOption) xdb.Page[xdb.Record] {
	t.Helper()
	page, err := e.store.List(e.ctx, uri, opts...)
	requireNoError(t, err, "List(%s)", uri)
	return page
}

func (e *env) link(t *testing.T, src, edge, dst string, opts ...xdb.LinkOption) {
	t.Helper()
	err := e.store.Link(e.ctx, src, edge, dst, opts...)
	requireNoError(t, err, "Link(%s %s %s)", src, edge, dst)
}

func (e *env) neighbors(t *testing.T, src, edge string, opts ...xdb.ListOption) xdb.Page[xdb.Link] {
	t.Helper()
	page, err := e.store.Neighbors(e.ctx, src, edge, opts...)
	requireNoError(t, err, "Neighbors(%s %s)", src, edge)
	return page
}

func (e *env) backlinks(t *testing.T, dst, schemaEdge string, opts ...xdb.ListOption) xdb.Page[xdb.Link] {
	t.Helper()
	page, err := e.store.Backlinks(e.ctx, dst, schemaEdge, opts...)
	requireNoError(t, err, "Backlinks(%s %s)", dst, schemaEdge)
	return page
}

func (e *env) walk(t *testing.T, src, edge string, opts ...xdb.WalkOption) []string {
	t.Helper()
	nodes, err := e.store.Walk(e.ctx, src, edge, opts...)
	requireNoError(t, err, "Walk(%s %s)", src, edge)
	return walkResult(nodes)
}

func (e *env) getSchema(t *testing.T, uri string) xdb.SchemaDef {
	t.Helper()
	def, err := e.store.GetSchema(e.ctx, uri)
	requireNoError(t, err, "GetSchema(%s)", uri)
	return def
}

// requireNotFound checks that the record at uri does not exist.
func (e *env) requireNotFound(t *testing.T, uri string) {
	t.Helper()
	_, err := e.store.Get(e.ctx, uri)
	requireErrorIs(t, err, xdb.ErrNotFound, "Get(%s)", uri)
}

// requireFieldUnset checks that GetField(uri) reports no value: either
// [xdb.ErrNotFound] or a null value.
func (e *env) requireFieldUnset(t *testing.T, uri string) {
	t.Helper()
	v, err := e.store.GetField(e.ctx, uri)
	if err != nil {
		requireErrorIs(t, err, xdb.ErrNotFound, "GetField(%s)", uri)
		return
	}
	requireTrue(t, v.IsNull(), "GetField(%s) = %s(%v), want unset", uri, v.Kind(), v)
}
