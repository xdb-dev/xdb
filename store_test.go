package xdb

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"testing"
	"time"
)

// --- In-memory fake driver ---

// fakeDriver is a minimal in-memory [Driver] for the Store unit tests. It
// records the calls and the options that the Store passes to it.
type fakeDriver struct {
	schemas  map[URI]SchemaDef
	records  map[URI]Record
	links    []Link
	now      time.Time
	pageSize int // caps Neighbors pages when ListOptions.Limit <= 0

	noCursors bool  // ListRecords pages by offset only
	listErr   error // returned by ListRecords after the first page

	calls        []string
	closed       bool
	lastGet      GetOptions
	lastList     ListOptions
	lists        []ListOptions
	lastWrite    WriteOptions
	lastProps    []AttrValue
	lastBackDst  URI
	lastBackOwn  URI
	lastBackEdge string
}

func newFakeDriver(schemas ...SchemaDef) *fakeDriver {
	d := &fakeDriver{
		schemas: map[URI]SchemaDef{},
		records: map[URI]Record{},
		now:     time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC),
	}
	for _, s := range schemas {
		d.schemas[s.URI().SchemaURI()] = s
	}
	return d
}

func (d *fakeDriver) callf(format string, args ...any) {
	d.calls = append(d.calls, fmt.Sprintf(format, args...))
}

func (d *fakeDriver) called(prefix string) bool {
	for _, c := range d.calls {
		if len(c) >= len(prefix) && c[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

func fakeNotFound(u URI) error {
	return &Error{
		Code:    CodeNotFound,
		Message: "not found",
		URI:     u.String(),
		Err:     ErrNotFound,
	}
}

func fakeConflict(u URI) error {
	return &Error{
		Code:    CodeConflict,
		Message: "version conflict",
		URI:     u.String(),
		Err:     ErrConflict,
	}
}

func (d *fakeDriver) Close() error {
	d.closed = true
	return nil
}

func (d *fakeDriver) ListNamespaces(context.Context) ([]string, error) {
	set := map[string]bool{}
	for u := range d.schemas {
		set[u.NS()] = true
	}
	return slices.Sorted(maps.Keys(set)), nil
}

func (d *fakeDriver) DefineSchema(_ context.Context, def SchemaDef) error {
	d.callf("DefineSchema:%s", def.URI())
	d.schemas[def.URI().SchemaURI()] = def
	return nil
}

func (d *fakeDriver) GetSchema(_ context.Context, uri URI) (SchemaDef, error) {
	def, ok := d.schemas[uri]
	if !ok {
		return SchemaDef{}, fakeNotFound(uri)
	}
	return def, nil
}

func (d *fakeDriver) ListSchemas(_ context.Context, ns string) ([]SchemaDef, error) {
	var out []SchemaDef
	for u, def := range d.schemas {
		if u.NS() == ns {
			out = append(out, def)
		}
	}
	slices.SortFunc(out, func(a, b SchemaDef) int {
		return compareStrings(a.URI().Schema(), b.URI().Schema())
	})
	return out, nil
}

func (d *fakeDriver) DeleteSchema(_ context.Context, uri URI) error {
	d.callf("DeleteSchema:%s", uri)
	if _, ok := d.schemas[uri]; !ok {
		return fakeNotFound(uri)
	}
	delete(d.schemas, uri)
	return nil
}

func (d *fakeDriver) GetRecord(_ context.Context, uri URI, opts GetOptions) (Record, error) {
	d.lastGet = opts
	rec, ok := d.records[uri]
	if !ok {
		return Record{}, fakeNotFound(uri)
	}
	return rec, nil
}

func (d *fakeDriver) GetField(_ context.Context, uri URI) (Value, error) {
	rec, ok := d.records[uri.RecordURI()]
	if !ok {
		return Value{}, fakeNotFound(uri)
	}
	v, ok := rec.Get(uri.Attr())
	if !ok {
		return Value{}, fakeNotFound(uri)
	}
	return v, nil
}

func (d *fakeDriver) ListRecords(_ context.Context, uri URI, opts ListOptions) (Page[Record], error) {
	d.callf("ListRecords:%s", uri)
	d.lastList = opts
	d.lists = append(d.lists, opts)

	matched := make([]Record, 0, len(d.records))
	for _, u := range d.sortedRecordURIs() {
		rec := d.records[u]
		if u.SchemaURI() != uri {
			continue
		}
		if opts.Filter != nil && !opts.Filter.Match(rec) {
			continue
		}
		matched = append(matched, rec)
	}
	if d.listErr != nil && opts.After != "" {
		return Page[Record]{}, d.listErr
	}
	if d.noCursors {
		return fakePage(matched, opts.Offset, opts.Limit), nil
	}
	return fakeCursorPage(matched, opts), nil
}

// fakeCursorPage pages items in URI order. Its cursor is the URI of the last
// record of a page.
func fakeCursorPage(items []Record, opts ListOptions) Page[Record] {
	rest := items
	for opts.After != "" && len(rest) > 0 && rest[0].URI().String() <= opts.After {
		rest = rest[1:]
	}

	page := fakePage(rest, opts.Offset, opts.Limit)
	if page.NextOffset() == 0 {
		return page
	}

	last := page.items[page.Len()-1].URI().String()
	return NewPageWithCursor(page.items, len(items), page.NextOffset(), last)
}

func (d *fakeDriver) sortedRecordURIs() []URI {
	uris := slices.Collect(maps.Keys(d.records))
	slices.SortFunc(uris, func(a, b URI) int {
		return compareStrings(a.String(), b.String())
	})
	return uris
}

func fakePage[T any](items []T, offset, limit int) Page[T] {
	total := len(items)
	start := min(offset, total)
	end := total
	if limit > 0 {
		end = min(start+limit, total)
	}

	next := 0
	if end < total {
		next = end
	}
	return NewPage(items[start:end], total, next)
}

func (d *fakeDriver) checkVersion(uri URI, opts WriteOptions) error {
	if opts.IfVersion == nil {
		return nil
	}
	if d.records[uri].Version() != *opts.IfVersion {
		return fakeConflict(uri)
	}
	return nil
}

func (d *fakeDriver) PutRecord(_ context.Context, rec Record, opts WriteOptions) (Record, error) {
	d.callf("PutRecord:%s", rec.URI())
	d.lastWrite = opts

	if err := d.checkVersion(rec.URI(), opts); err != nil {
		return Record{}, err
	}

	version := d.records[rec.URI()].Version() + 1
	stored, err := rec.WithMeta(version, d.now)
	if err != nil {
		return Record{}, err
	}
	d.records[rec.URI()] = stored
	return stored, nil
}

func (d *fakeDriver) PatchRecord(_ context.Context, rec Record, opts WriteOptions) (Record, error) {
	d.callf("PatchRecord:%s", rec.URI())
	d.lastWrite = opts

	old, ok := d.records[rec.URI()]
	if !ok {
		return Record{}, fakeNotFound(rec.URI())
	}
	if err := d.checkVersion(rec.URI(), opts); err != nil {
		return Record{}, err
	}

	merged := map[string]Value{}
	for name, v := range old.Attrs() {
		merged[name] = v
	}
	for name, v := range rec.Attrs() {
		if v.IsNull() {
			delete(merged, name)
			continue
		}
		merged[name] = v
	}

	stored, err := fakeRecord(rec.URI(), old.Version()+1, d.now, merged)
	if err != nil {
		return Record{}, err
	}
	d.records[rec.URI()] = stored
	return stored, nil
}

func fakeRecord(uri URI, version int64, updated time.Time, attrs map[string]Value) (Record, error) {
	values := make([]AttrValue, 0, len(attrs))
	for name, v := range attrs {
		values = append(values, AttrValue{name: name, value: v})
	}
	return NewRecordWithMeta(uri, version, updated, values...)
}

func (d *fakeDriver) DeleteRecord(_ context.Context, uri URI, opts WriteOptions) error {
	d.callf("DeleteRecord:%s", uri)
	d.lastWrite = opts

	if _, ok := d.records[uri]; !ok {
		return fakeNotFound(uri)
	}
	if err := d.checkVersion(uri, opts); err != nil {
		return err
	}
	delete(d.records, uri)
	return nil
}

func (d *fakeDriver) DeleteField(_ context.Context, uri URI, opts WriteOptions) error {
	d.callf("DeleteField:%s", uri)
	d.lastWrite = opts

	rec, ok := d.records[uri.RecordURI()]
	if !ok {
		return fakeNotFound(uri)
	}

	attrs := map[string]Value{}
	for name, v := range rec.Attrs() {
		if name != uri.Attr() {
			attrs[name] = v
		}
	}

	stored, err := fakeRecord(rec.URI(), rec.Version()+1, d.now, attrs)
	if err != nil {
		return err
	}
	d.records[rec.URI()] = stored
	return nil
}

func (d *fakeDriver) Link(_ context.Context, src URI, edge string, dst URI, props []AttrValue) error {
	d.callf("Link:%s.%s->%s", src, edge, dst)
	d.lastProps = props

	l, err := NewLink(src, edge, dst, d.now, props...)
	if err != nil {
		return err
	}

	d.removeLink(src, edge, dst)
	d.links = append(d.links, l)
	return nil
}

func (d *fakeDriver) removeLink(src URI, edge string, dst URI) {
	d.links = slices.DeleteFunc(d.links, func(l Link) bool {
		return l.Src() == src && l.Edge() == edge && l.Dst() == dst
	})
}

func (d *fakeDriver) Unlink(_ context.Context, src URI, edge string, dst URI) error {
	d.callf("Unlink:%s.%s->%s", src, edge, dst)
	d.removeLink(src, edge, dst)
	return nil
}

func (d *fakeDriver) Neighbors(_ context.Context, src URI, edge string, opts ListOptions) (Page[Link], error) {
	d.callf("Neighbors:%s.%s", src, edge)
	d.lastList = opts

	out := make([]Link, 0, len(d.links))
	for _, l := range d.links {
		if l.Src() != src || l.Edge() != edge {
			continue
		}
		if rec, ok := d.records[l.Dst()]; ok && opts.IncludeRecords {
			l = l.WithRecord(rec)
		}
		out = append(out, l)
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = d.pageSize
	}
	return fakePage(out, opts.Offset, limit), nil
}

func (d *fakeDriver) Backlinks(_ context.Context, dst, owner URI, edge string, opts ListOptions) (Page[Link], error) {
	d.callf("Backlinks:%s<-%s.%s", dst, owner, edge)
	d.lastList = opts
	d.lastBackDst = dst
	d.lastBackOwn = owner
	d.lastBackEdge = edge

	var out []Link
	for _, l := range d.links {
		match := l.Dst() == dst && l.Edge() == edge && l.Src().SchemaURI() == owner
		if match {
			out = append(out, l)
		}
	}
	return fakePage(out, opts.Offset, opts.Limit), nil
}

func (d *fakeDriver) snapshot() *fakeDriver {
	cp := *d
	cp.schemas = maps.Clone(d.schemas)
	cp.records = maps.Clone(d.records)
	cp.links = slices.Clone(d.links)
	return &cp
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// --- Optional capability fakes ---

// txFake adds [TxDriver]: it rolls back the in-memory state when fn fails.
type txFake struct {
	*fakeDriver
}

func (d txFake) Tx(_ context.Context, ns string, fn func(tx Driver) error) error {
	d.callf("Tx:%s", ns)

	saved := d.snapshot()
	if err := fn(d.fakeDriver); err != nil {
		d.schemas = saved.schemas
		d.records = saved.records
		d.links = saved.links
		return err
	}
	return nil
}

// walkFake adds [WalkDriver].
type walkFake struct {
	*fakeDriver
	gotOpts WalkOptions
	nodes   []WalkNode
}

func (d *walkFake) Walk(_ context.Context, src URI, edge string, opts WalkOptions) ([]WalkNode, error) {
	d.callf("Walk:%s.%s", src, edge)
	d.gotOpts = opts
	return d.nodes, nil
}

// migrationFake adds [MigrationDriver].
type migrationFake struct {
	*fakeDriver
	planNS      string
	desired     []SchemaDef
	applied     []Plan
	appliedOpts ApplyOptions
}

func (d *migrationFake) PlanSchemas(ctx context.Context, ns string, desired []SchemaDef) (Plan, error) {
	d.callf("PlanSchemas:%s", ns)
	d.planNS = ns
	d.desired = desired

	current, err := d.ListSchemas(ctx, ns)
	if err != nil {
		return Plan{}, err
	}
	return NewPlan(ns, DiffSchemas(current, desired), []string{"-- ddl"}), nil
}

func (d *migrationFake) ApplyPlan(_ context.Context, plan Plan, opts ApplyOptions) error {
	d.callf("ApplyPlan:%s", plan.NS())
	d.applied = append(d.applied, plan)
	d.appliedOpts = opts
	return nil
}

// watchFake adds [WatchDriver].
type watchFake struct {
	*fakeDriver
	scope  URI
	opts   WatchOptions
	events []Event
}

func (d *watchFake) Watch(_ context.Context, scope URI, opts WatchOptions) iter.Seq2[Event, error] {
	d.callf("Watch:%s", scope)
	d.scope = scope
	d.opts = opts
	return func(yield func(Event, error) bool) {
		for _, ev := range d.events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

var (
	_ Driver          = (*fakeDriver)(nil)
	_ TxDriver        = txFake{}
	_ WalkDriver      = (*walkFake)(nil)
	_ MigrationDriver = (*migrationFake)(nil)
	_ WatchDriver     = (*watchFake)(nil)
)

// --- Fixtures and helpers ---

func usersSchema() SchemaDef {
	return Schema("users",
		Field("email", String, Required),
		Field("name", String),
	)
}

func postsSchema() SchemaDef {
	return Schema("posts",
		Field("title", String, Required),
		Field("status", String, Default(StringVal("draft"))),
		Field("views", Int),
		Field("score", Float),
		Edge("author", "users", Single, Required),
		Edge("editor", "users", Single),
		Edge("tags", "tags"),
		Edge("mentions", "*"),
	)
}

func tagsSchema() SchemaDef {
	return Schema("tags", Field("label", String))
}

func prefsSchema() SchemaDef {
	return Schema("prefs", ModeKV, Edge("links", "*", Many))
}

func tasksSchema() SchemaDef {
	return Schema("tasks",
		Field("title", String),
		Edge("blocks", "tasks"),
		Edge("refs", "*"),
	)
}

func invoicesSchema() SchemaDef {
	return Schema("billing/invoices",
		Field("total", Int),
		Edge("items", "items"),
	)
}

func testDriver() *fakeDriver {
	return newFakeDriver(
		usersSchema(),
		postsSchema(),
		tagsSchema(),
		prefsSchema(),
		tasksSchema(),
		invoicesSchema(),
	)
}

func newTestStore(t *testing.T, drv Driver) *Store {
	t.Helper()

	s, err := Open(drv)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	return s
}

func mustRecord(t *testing.T, uri string, attrs ...AttrPair) Record {
	t.Helper()

	rec, err := NewRecord(uri, attrs...)
	if err != nil {
		t.Fatalf("NewRecord(%q) error = %v", uri, err)
	}
	return rec
}

// seed stores rec in d directly, bypassing the Store checks.
func seed(t *testing.T, d *fakeDriver, uri string, attrs ...AttrPair) {
	t.Helper()

	rec := mustRecord(t, uri, attrs...)
	if _, err := d.PutRecord(t.Context(), rec, WriteOptions{}); err != nil {
		t.Fatalf("seed %q: %v", uri, err)
	}
	d.calls = nil
}

func seedLink(t *testing.T, d *fakeDriver, src, edge, dst string) {
	t.Helper()

	err := d.Link(t.Context(), mustURI(t, src), edge, mustURI(t, dst), nil)
	if err != nil {
		t.Fatalf("seed link %s.%s->%s: %v", src, edge, dst, err)
	}
	d.calls = nil
}

// assertErrIs fails unless err matches want; a nil want expects no error.
func assertErrIs(t *testing.T, err, want error) {
	t.Helper()

	if want == nil {
		if err != nil {
			t.Fatalf("error = %v, want nil", err)
		}
		return
	}
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

// assertCode fails unless err is an [*Error] with code.
func assertCode(t *testing.T, err error, code ErrorCode) {
	t.Helper()

	var xe *Error
	if !errors.As(err, &xe) {
		t.Fatalf("error = %v (%T), want *Error", err, err)
	}
	if xe.Code != code {
		t.Fatalf("error code = %s, want %s", xe.Code, code)
	}
}

func recordIDs(p Page[Record]) []string {
	ids := make([]string, 0, p.Len())
	for rec := range p.All() {
		ids = append(ids, rec.URI().ID())
	}
	return ids
}

func linkDsts(p Page[Link]) []string {
	out := make([]string, 0, p.Len())
	for l := range p.All() {
		out = append(out, l.Dst().String())
	}
	return out
}

func walkNodes(nodes []WalkNode) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, fmt.Sprintf("%s:%d", n.URI().ID(), n.Depth()))
	}
	return out
}

func validPost(t *testing.T, uri string) Record {
	t.Helper()

	return mustRecord(t, uri,
		Attr("title", "Hello"),
		Attr("author", "u-1"),
	)
}

// --- Open, Close, namespaces, and schemas ---

func TestStoreOpen(t *testing.T) {
	_, err := Open(nil)
	assertErrIs(t, err, ErrInvalidArgument)
	assertCode(t, err, CodeInvalidArgument)

	d := testDriver()
	s := newTestStore(t, d)
	if err := s.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if !d.closed {
		t.Fatal("Close() did not close the driver")
	}
}

func TestStoreSchemaOps(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t, testDriver())

	nss, err := s.ListNamespaces(ctx)
	assertErrIs(t, err, nil)
	if !slices.Equal(nss, []string{"", "billing"}) {
		t.Fatalf("ListNamespaces() = %q", nss)
	}

	def, err := s.GetSchema(ctx, "xdb:///posts")
	assertErrIs(t, err, nil)
	if def.URI().Schema() != "posts" {
		t.Fatalf("GetSchema() = %v", def.URI())
	}

	defs, err := s.ListSchemas(ctx, "billing")
	assertErrIs(t, err, nil)
	if len(defs) != 1 || defs[0].URI().Schema() != "invoices" {
		t.Fatalf("ListSchemas(billing) = %v", defs)
	}

	_, err = s.ListSchemas(ctx, "bad ns")
	assertErrIs(t, err, ErrInvalidArgument)

	_, err = s.GetSchema(ctx, "xdb:///missing")
	assertErrIs(t, err, ErrNotFound)

	assertErrIs(t, s.DeleteSchema(ctx, "xdb:///tags"), nil)
	_, err = s.GetSchema(ctx, "xdb:///tags")
	assertErrIs(t, err, ErrNotFound)
}

// --- URI validation ---

func TestStoreURIValidation(t *testing.T) {
	tests := []struct {
		name string
		call func(ctx context.Context, s *Store) error
	}{
		{"Get schema URI", func(ctx context.Context, s *Store) error {
			_, err := s.Get(ctx, "xdb:///posts")
			return err
		}},
		{"Get attr URI", func(ctx context.Context, s *Store) error {
			_, err := s.Get(ctx, "xdb:///posts/p-1#title")
			return err
		}},
		{"Get malformed URI", func(ctx context.Context, s *Store) error {
			_, err := s.Get(ctx, "http://posts/p-1")
			return err
		}},
		{"GetField without attr", func(ctx context.Context, s *Store) error {
			_, err := s.GetField(ctx, "xdb:///posts/p-1")
			return err
		}},
		{"GetField schema attr URI", func(ctx context.Context, s *Store) error {
			_, err := s.GetField(ctx, "xdb:///posts#title")
			return err
		}},
		{"List record URI", func(ctx context.Context, s *Store) error {
			_, err := s.List(ctx, "xdb:///posts/p-1")
			return err
		}},
		{"List attr URI", func(ctx context.Context, s *Store) error {
			_, err := s.List(ctx, "xdb:///posts#title")
			return err
		}},
		{"List namespace URI", func(ctx context.Context, s *Store) error {
			_, err := s.List(ctx, "xdb://billing")
			return err
		}},
		{"GetSchema record URI", func(ctx context.Context, s *Store) error {
			_, err := s.GetSchema(ctx, "xdb:///posts/p-1")
			return err
		}},
		{"DeleteSchema attr URI", func(ctx context.Context, s *Store) error {
			return s.DeleteSchema(ctx, "xdb:///posts#title")
		}},
		{"Put zero record", func(ctx context.Context, s *Store) error {
			_, err := s.Put(ctx, Record{})
			return err
		}},
		{"Patch zero record", func(ctx context.Context, s *Store) error {
			_, err := s.Patch(ctx, Record{})
			return err
		}},
		{"Delete attr URI", func(ctx context.Context, s *Store) error {
			return s.Delete(ctx, "xdb:///posts/p-1#title")
		}},
		{"Delete schema URI", func(ctx context.Context, s *Store) error {
			return s.Delete(ctx, "xdb:///posts")
		}},
		{"DeleteField without attr", func(ctx context.Context, s *Store) error {
			return s.DeleteField(ctx, "xdb:///posts/p-1")
		}},
		{"Link schema src", func(ctx context.Context, s *Store) error {
			return s.Link(ctx, "xdb:///posts", "tags", "xdb:///tags/go")
		}},
		{"Link attr dst", func(ctx context.Context, s *Store) error {
			return s.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/go#label")
		}},
		{"Unlink schema dst", func(ctx context.Context, s *Store) error {
			return s.Unlink(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags")
		}},
		{"Neighbors schema src", func(ctx context.Context, s *Store) error {
			_, err := s.Neighbors(ctx, "xdb:///posts", "tags")
			return err
		}},
		{"Backlinks schema dst", func(ctx context.Context, s *Store) error {
			_, err := s.Backlinks(ctx, "xdb:///tags", "posts.tags")
			return err
		}},
		{"Walk attr src", func(ctx context.Context, s *Store) error {
			_, err := s.Walk(ctx, "xdb:///tasks/t-1#title", "blocks")
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t, testDriver())
			err := tt.call(t.Context(), s)
			assertErrIs(t, err, ErrInvalidURI)
			assertCode(t, err, CodeInvalidArgument)
		})
	}
}

// --- Records and attributes ---

func TestStoreGet(t *testing.T) {
	ctx := t.Context()
	d := testDriver()
	seed(t, d, "xdb:///posts/p-1", Attr("title", "Hello"), Attr("author", "u-1"))
	s := newTestStore(t, d)

	rec, err := s.Get(ctx, "posts/p-1", Expand{"author"})
	assertErrIs(t, err, nil)
	assertAttr(t, rec, "title", StringVal("Hello"))
	if !slices.Equal(d.lastGet.Expand, []string{"author"}) {
		t.Fatalf("Expand = %q, want [author]", d.lastGet.Expand)
	}

	_, err = s.Get(ctx, "xdb:///posts/p-404")
	assertErrIs(t, err, ErrNotFound)

	v, err := s.GetField(ctx, "xdb:///posts/p-1#title")
	assertErrIs(t, err, nil)
	if !v.Equal(StringVal("Hello")) {
		t.Fatalf("GetField() = %v", v)
	}
}

func TestStorePut(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		attrs     []AttrPair
		wantErr   error
		wantCode  ErrorCode
		wantAttrs map[string]Value
	}{
		{
			name:  "default applied when omitted",
			uri:   "xdb:///posts/p-1",
			attrs: []AttrPair{Attr("title", "Hi"), Attr("author", "u-1")},
			wantAttrs: map[string]Value{
				"title":  StringVal("Hi"),
				"author": StringVal("u-1"),
				"status": StringVal("draft"),
			},
		},
		{
			name: "explicit value kept over default",
			uri:  "xdb:///posts/p-1",
			attrs: []AttrPair{
				Attr("title", "Hi"),
				Attr("author", "u-1"),
				Attr("status", "published"),
			},
			wantAttrs: map[string]Value{"status": StringVal("published")},
		},
		{
			name: "default applied when null",
			uri:  "xdb:///posts/p-1",
			attrs: []AttrPair{
				Attr("title", "Hi"),
				Attr("author", "u-1"),
				Attr("status", nil),
			},
			wantAttrs: map[string]Value{"status": StringVal("draft")},
		},
		{
			name: "all declared kinds",
			uri:  "xdb:///posts/p-1",
			attrs: []AttrPair{
				Attr("title", "Hi"),
				Attr("author", "u-1"),
				Attr("editor", "u-2"),
				Attr("views", 3),
				Attr("score", 1.5),
			},
			wantAttrs: map[string]Value{
				"views":  IntVal(3),
				"score":  FloatVal(1.5),
				"editor": StringVal("u-2"),
			},
		},
		{
			name:     "missing required field",
			uri:      "xdb:///posts/p-1",
			attrs:    []AttrPair{Attr("author", "u-1")},
			wantErr:  ErrSchemaViolation,
			wantCode: CodeSchemaViolation,
		},
		{
			name:     "null required field",
			uri:      "xdb:///posts/p-1",
			attrs:    []AttrPair{Attr("title", nil), Attr("author", "u-1")},
			wantErr:  ErrSchemaViolation,
			wantCode: CodeSchemaViolation,
		},
		{
			name:     "wrong field kind",
			uri:      "xdb:///posts/p-1",
			attrs:    []AttrPair{Attr("title", "Hi"), Attr("author", "u-1"), Attr("views", "many")},
			wantErr:  ErrSchemaViolation,
			wantCode: CodeSchemaViolation,
		},
		{
			name:     "undeclared attribute in strict mode",
			uri:      "xdb:///posts/p-1",
			attrs:    []AttrPair{Attr("title", "Hi"), Attr("author", "u-1"), Attr("color", "red")},
			wantErr:  ErrSchemaViolation,
			wantCode: CodeSchemaViolation,
		},
		{
			name:     "many edge set as attribute",
			uri:      "xdb:///posts/p-1",
			attrs:    []AttrPair{Attr("title", "Hi"), Attr("author", "u-1"), Attr("tags", "go")},
			wantErr:  ErrSchemaViolation,
			wantCode: CodeSchemaViolation,
		},
		{
			name:     "missing required single edge",
			uri:      "xdb:///posts/p-1",
			attrs:    []AttrPair{Attr("title", "Hi")},
			wantErr:  ErrSchemaViolation,
			wantCode: CodeSchemaViolation,
		},
		{
			name:     "single edge not a string",
			uri:      "xdb:///posts/p-1",
			attrs:    []AttrPair{Attr("title", "Hi"), Attr("author", 7)},
			wantErr:  ErrSchemaViolation,
			wantCode: CodeSchemaViolation,
		},
		{
			name:     "single edge invalid ID",
			uri:      "xdb:///posts/p-1",
			attrs:    []AttrPair{Attr("title", "Hi"), Attr("author", "u 1")},
			wantErr:  ErrSchemaViolation,
			wantCode: CodeSchemaViolation,
		},
		{
			name:      "kv schema accepts arbitrary attributes",
			uri:       "xdb:///prefs/u-1",
			attrs:     []AttrPair{Attr("theme", "dark"), Attr("editor.font_size", 14)},
			wantAttrs: map[string]Value{"theme": StringVal("dark"), "editor.font_size": IntVal(14)},
		},
		{
			name:     "kv schema rejects many edge set as attribute",
			uri:      "xdb:///prefs/u-1",
			attrs:    []AttrPair{Attr("links", "posts/p-1")},
			wantErr:  ErrSchemaViolation,
			wantCode: CodeSchemaViolation,
		},
		{
			name:     "unknown schema",
			uri:      "xdb:///ghosts/g-1",
			attrs:    []AttrPair{Attr("x", 1)},
			wantErr:  ErrNotFound,
			wantCode: CodeNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDriver()
			s := newTestStore(t, d)

			got, err := s.Put(t.Context(), mustRecord(t, tt.uri, tt.attrs...))
			if tt.wantErr != nil {
				assertErrIs(t, err, tt.wantErr)
				assertCode(t, err, tt.wantCode)
				if d.called("PutRecord") {
					t.Fatal("PutRecord called for an invalid record")
				}
				return
			}

			assertErrIs(t, err, nil)
			for name, want := range tt.wantAttrs {
				assertAttr(t, got, name, want)
			}
			if got.Version() != 1 {
				t.Fatalf("Version() = %d, want 1", got.Version())
			}
		})
	}
}

func TestStorePutOptions(t *testing.T) {
	ctx := t.Context()
	d := testDriver()
	s := newTestStore(t, d)

	stamped, err := validPost(t, "xdb:///posts/p-1").WithMeta(9, time.Now())
	assertErrIs(t, err, nil)

	got, err := s.Put(ctx, stamped)
	assertErrIs(t, err, nil)
	if got.Version() != 1 {
		t.Fatalf("Version() = %d, want 1: Put must ignore rec.Version()", got.Version())
	}
	if d.lastWrite.IfVersion != nil {
		t.Fatal("IfVersion forwarded without the option")
	}

	_, err = s.Put(ctx, validPost(t, "xdb:///posts/p-1"), IfVersion(1))
	assertErrIs(t, err, nil)
	if d.lastWrite.IfVersion == nil || *d.lastWrite.IfVersion != 1 {
		t.Fatalf("IfVersion = %v, want 1", d.lastWrite.IfVersion)
	}

	_, err = s.Put(ctx, validPost(t, "xdb:///posts/p-1"), IfVersion(1))
	assertErrIs(t, err, ErrConflict)
}

func TestStorePatch(t *testing.T) {
	tests := []struct {
		name        string
		uri         string
		attrs       []AttrPair
		wantErr     error
		wantAttrs   map[string]Value
		wantMissing []string
	}{
		{
			name:  "omitted attributes untouched and no default applied",
			uri:   "xdb:///posts/p-1",
			attrs: []AttrPair{Attr("views", 10)},
			wantAttrs: map[string]Value{
				"title": StringVal("Hello"),
				"views": IntVal(10),
			},
			wantMissing: []string{"status"},
		},
		{
			name:        "null unsets an optional field",
			uri:         "xdb:///posts/p-1",
			attrs:       []AttrPair{Attr("score", nil)},
			wantMissing: []string{"score"},
		},
		{
			name:        "null unsets an optional single edge",
			uri:         "xdb:///posts/p-1",
			attrs:       []AttrPair{Attr("editor", nil)},
			wantMissing: []string{"editor"},
		},
		{
			name:    "null on a required field",
			uri:     "xdb:///posts/p-1",
			attrs:   []AttrPair{Attr("title", nil)},
			wantErr: ErrSchemaViolation,
		},
		{
			name:    "null on a required single edge",
			uri:     "xdb:///posts/p-1",
			attrs:   []AttrPair{Attr("author", nil)},
			wantErr: ErrSchemaViolation,
		},
		{
			name:    "wrong kind",
			uri:     "xdb:///posts/p-1",
			attrs:   []AttrPair{Attr("views", true)},
			wantErr: ErrSchemaViolation,
		},
		{
			name:    "undeclared attribute in strict mode",
			uri:     "xdb:///posts/p-1",
			attrs:   []AttrPair{Attr("color", "red")},
			wantErr: ErrSchemaViolation,
		},
		{
			name:    "missing record",
			uri:     "xdb:///posts/p-404",
			attrs:   []AttrPair{Attr("views", 1)},
			wantErr: ErrNotFound,
		},
		{
			name:    "unknown schema",
			uri:     "xdb:///ghosts/g-1",
			attrs:   []AttrPair{Attr("views", 1)},
			wantErr: ErrNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDriver()
			seed(t, d, "xdb:///posts/p-1",
				Attr("title", "Hello"),
				Attr("author", "u-1"),
				Attr("editor", "u-2"),
				Attr("score", 2.5),
			)
			s := newTestStore(t, d)

			got, err := s.Patch(t.Context(), mustRecord(t, tt.uri, tt.attrs...), IfVersion(1))
			assertErrIs(t, err, tt.wantErr)
			if tt.wantErr != nil {
				return
			}

			for name, want := range tt.wantAttrs {
				assertAttr(t, got, name, want)
			}
			for _, name := range tt.wantMissing {
				if _, ok := got.Get(name); ok {
					t.Errorf("attribute %q still set", name)
				}
			}
			if d.lastWrite.IfVersion == nil || *d.lastWrite.IfVersion != 1 {
				t.Fatalf("IfVersion = %v, want 1", d.lastWrite.IfVersion)
			}
		})
	}
}

func TestStoreDelete(t *testing.T) {
	ctx := t.Context()
	d := testDriver()
	seed(t, d, "xdb:///posts/p-1", Attr("title", "Hi"), Attr("author", "u-1"), Attr("views", 1))
	s := newTestStore(t, d)

	err := s.DeleteField(ctx, "xdb:///posts/p-1#title")
	assertErrIs(t, err, ErrSchemaViolation)
	assertCode(t, err, CodeSchemaViolation)

	err = s.DeleteField(ctx, "xdb:///posts/p-1#author")
	assertErrIs(t, err, ErrSchemaViolation)

	assertErrIs(t, s.DeleteField(ctx, "xdb:///posts/p-1#views"), nil)
	_, err = s.GetField(ctx, "xdb:///posts/p-1#views")
	assertErrIs(t, err, ErrNotFound)

	assertErrIs(t, s.Delete(ctx, "xdb:///posts/p-1", IfVersion(2)), nil)
	if *d.lastWrite.IfVersion != 2 {
		t.Fatalf("IfVersion = %d, want 2", *d.lastWrite.IfVersion)
	}
	_, err = s.Get(ctx, "xdb:///posts/p-1")
	assertErrIs(t, err, ErrNotFound)
}

// --- List options ---

func TestStoreList(t *testing.T) {
	tests := []struct {
		name    string
		opts    []ListOption
		want    []string
		wantErr error
	}{
		{
			name: "no options",
			want: []string{"p-1", "p-2", "p-3"},
		},
		{
			name: "filter",
			opts: []ListOption{Eq("status", "published")},
			want: []string{"p-1", "p-3"},
		},
		{
			name: "filter JSON",
			opts: []ListOption{FilterJSON(`{"views": {"gte": 10}}`)},
			want: []string{"p-2", "p-3"},
		},
		{
			name: "two filter JSON options are ANDed",
			opts: []ListOption{
				FilterJSON(`{"status": "published"}`),
				FilterJSON(`{"views": {"gte": 10}}`),
			},
			want: []string{"p-3"},
		},
		{
			name: "filter and filter JSON are ANDed",
			opts: []ListOption{
				Gte("views", 10),
				FilterJSON(`{"status": {"ne": "draft"}}`),
			},
			want: []string{"p-3"},
		},
		{
			name: "limit and offset",
			opts: []ListOption{Offset(1), Limit(1)},
			want: []string{"p-2"},
		},
		{
			name:    "malformed filter JSON",
			opts:    []ListOption{FilterJSON(`{"status":`)},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "unknown filter operator",
			opts:    []ListOption{FilterJSON(`{"views": {"between": [1, 2]}}`)},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "filter with a construction error",
			opts:    []ListOption{Eq("status", struct{}{})},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "negative offset",
			opts:    []ListOption{Offset(-1)},
			wantErr: ErrInvalidArgument,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDriver()
			seed(t, d, "xdb:///posts/p-1", Attr("status", "published"), Attr("views", 1))
			seed(t, d, "xdb:///posts/p-2", Attr("status", "draft"), Attr("views", 10))
			seed(t, d, "xdb:///posts/p-3", Attr("status", "published"), Attr("views", 20))
			s := newTestStore(t, d)

			page, err := s.List(t.Context(), "xdb:///posts", tt.opts...)
			assertErrIs(t, err, tt.wantErr)
			if tt.wantErr != nil {
				if d.called("ListRecords") {
					t.Fatal("ListRecords called with invalid options")
				}
				return
			}

			if got := recordIDs(page); !slices.Equal(got, tt.want) {
				t.Fatalf("List() = %q, want %q", got, tt.want)
			}
			if d.lastList.rawFilters != nil {
				t.Fatal("driver received unresolved raw filters")
			}
		})
	}
}

func TestStoreListForwardsOptions(t *testing.T) {
	d := testDriver()
	s := newTestStore(t, d)

	_, err := s.List(t.Context(), "xdb:///posts",
		OrderBy{"-views", "title"},
		Limit(5),
		Offset(2),
	)
	assertErrIs(t, err, nil)

	got := d.lastList
	if !slices.Equal(got.OrderBy, []string{"-views", "title"}) {
		t.Errorf("OrderBy = %q", got.OrderBy)
	}
	if got.Limit != 5 || got.Offset != 2 {
		t.Errorf("Limit, Offset = %d, %d, want 5, 2", got.Limit, got.Offset)
	}
	if got.Filter != nil {
		t.Errorf("Filter = %v, want nil", got.Filter)
	}
}

// --- Edges ---

func TestStoreLink(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		edge    string
		dst     string
		opts    []LinkOption
		wantErr error
	}{
		{
			name: "typed many edge",
			src:  "xdb:///posts/p-1",
			edge: "tags",
			dst:  "xdb:///tags/go",
		},
		{
			name: "polymorphic edge to any schema",
			src:  "xdb:///posts/p-1",
			edge: "mentions",
			dst:  "xdb:///users/u-1",
		},
		{
			name: "polymorphic edge across namespaces",
			src:  "xdb:///posts/p-1",
			edge: "mentions",
			dst:  "xdb://billing/invoices/i-1",
		},
		{
			name: "props",
			src:  "xdb:///posts/p-1",
			edge: "tags",
			dst:  "xdb:///tags/go",
			opts: []LinkOption{Props{Attr("by", "ravi"), Attr("weight", 2)}},
		},
		{
			name:    "undeclared edge",
			src:     "xdb:///posts/p-1",
			edge:    "likes",
			dst:     "xdb:///tags/go",
			wantErr: ErrSchemaViolation,
		},
		{
			name:    "single edge",
			src:     "xdb:///posts/p-1",
			edge:    "author",
			dst:     "xdb:///users/u-1",
			wantErr: ErrSchemaViolation,
		},
		{
			name:    "wrong target schema",
			src:     "xdb:///posts/p-1",
			edge:    "tags",
			dst:     "xdb:///users/u-1",
			wantErr: ErrSchemaViolation,
		},
		{
			name:    "typed edge across namespaces",
			src:     "xdb:///posts/p-1",
			edge:    "tags",
			dst:     "xdb://billing/tags/go",
			wantErr: ErrSchemaViolation,
		},
		{
			name:    "unsupported prop value",
			src:     "xdb:///posts/p-1",
			edge:    "tags",
			dst:     "xdb:///tags/go",
			opts:    []LinkOption{Props{Attr("by", struct{}{})}},
			wantErr: ErrInvalidArgument,
		},
		{
			name:    "duplicate prop",
			src:     "xdb:///posts/p-1",
			edge:    "tags",
			dst:     "xdb:///tags/go",
			opts:    []LinkOption{Props{Attr("by", "a"), Attr("by", "b")}},
			wantErr: ErrInvalidArgument,
		},
		{
			name:    "unknown source schema",
			src:     "xdb:///ghosts/g-1",
			edge:    "tags",
			dst:     "xdb:///tags/go",
			wantErr: ErrNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDriver()
			s := newTestStore(t, d)

			err := s.Link(t.Context(), tt.src, tt.edge, tt.dst, tt.opts...)
			assertErrIs(t, err, tt.wantErr)
			if tt.wantErr != nil {
				if d.called("Link") {
					t.Fatal("driver Link called for an invalid link")
				}
				return
			}

			if len(d.links) != 1 {
				t.Fatalf("links = %d, want 1", len(d.links))
			}
			var opts LinkOptions
			for _, o := range tt.opts {
				o.applyLink(&opts)
			}
			if len(d.lastProps) != len(opts.Props) {
				t.Fatalf("props = %v, want %d", d.lastProps, len(opts.Props))
			}
		})
	}
}

func TestStoreUnlinkAndNeighbors(t *testing.T) {
	ctx := t.Context()
	d := testDriver()
	seed(t, d, "xdb:///tags/go", Attr("label", "Go"))
	s := newTestStore(t, d)

	assertErrIs(t, s.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/go"), nil)
	assertErrIs(t, s.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/sql"), nil)

	page, err := s.Neighbors(ctx, "xdb:///posts/p-1", "tags",
		IncludeRecords,
		FilterJSON(`{"label": "Go"}`),
	)
	assertErrIs(t, err, nil)
	if !d.lastList.IncludeRecords {
		t.Fatal("IncludeRecords not forwarded")
	}
	if d.lastList.Filter == nil || d.lastList.rawFilters != nil {
		t.Fatal("Neighbors filter not resolved")
	}
	if page.Len() != 2 {
		t.Fatalf("Neighbors() len = %d, want 2", page.Len())
	}

	_, err = s.Neighbors(ctx, "xdb:///posts/p-1", "tags", FilterJSON(`[`))
	assertErrIs(t, err, ErrInvalidFilter)

	_, err = s.Neighbors(ctx, "xdb:///posts/p-1", "bad edge")
	assertErrIs(t, err, ErrInvalidArgument)

	assertErrIs(t, s.Unlink(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/sql"), nil)
	page, err = s.Neighbors(ctx, "xdb:///posts/p-1", "tags")
	assertErrIs(t, err, nil)
	if got := linkDsts(page); !slices.Equal(got, []string{"xdb:///tags/go"}) {
		t.Fatalf("Neighbors() after Unlink = %q", got)
	}

	err = s.Unlink(ctx, "xdb:///posts/p-1", "author", "xdb:///users/u-1")
	assertErrIs(t, err, ErrSchemaViolation)
}

func TestStoreBacklinks(t *testing.T) {
	tests := []struct {
		name       string
		dst        string
		schemaEdge string
		wantOwner  string
		wantEdge   string
		wantErr    error
	}{
		{
			name:       "same namespace",
			dst:        "xdb:///tags/go",
			schemaEdge: "posts.tags",
			wantOwner:  "xdb:///posts",
			wantEdge:   "tags",
		},
		{
			name:       "same named namespace",
			dst:        "xdb://billing/items/i-1",
			schemaEdge: "invoices.items",
			wantOwner:  "xdb://billing/invoices",
			wantEdge:   "items",
		},
		{
			name:       "namespace qualified",
			dst:        "xdb://billing/invoices/i-1",
			schemaEdge: "main/posts.mentions",
			wantOwner:  "xdb://main/posts",
			wantEdge:   "mentions",
		},
		{
			name:       "default namespace qualified",
			dst:        "xdb://billing/invoices/i-1",
			schemaEdge: "/posts.mentions",
			wantOwner:  "xdb:///posts",
			wantEdge:   "mentions",
		},
		{name: "no edge", dst: "xdb:///tags/go", schemaEdge: "posts", wantErr: ErrInvalidArgument},
		{name: "empty edge", dst: "xdb:///tags/go", schemaEdge: "posts.", wantErr: ErrInvalidArgument},
		{name: "empty schema", dst: "xdb:///tags/go", schemaEdge: ".tags", wantErr: ErrInvalidArgument},
		{name: "empty", dst: "xdb:///tags/go", schemaEdge: "", wantErr: ErrInvalidArgument},
		{name: "two slashes", dst: "xdb:///tags/go", schemaEdge: "a/b/posts.tags", wantErr: ErrInvalidArgument},
		{name: "bad edge", dst: "xdb:///tags/go", schemaEdge: "posts.ta gs", wantErr: ErrInvalidArgument},
		{name: "bad schema", dst: "xdb:///tags/go", schemaEdge: "po!sts.tags", wantErr: ErrInvalidArgument},
		{name: "dotted edge", dst: "xdb:///tags/go", schemaEdge: "posts.tags.x", wantErr: ErrInvalidArgument},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDriver()
			s := newTestStore(t, d)

			_, err := s.Backlinks(t.Context(), tt.dst, tt.schemaEdge, IncludeRecords)
			assertErrIs(t, err, tt.wantErr)
			if tt.wantErr != nil {
				return
			}

			if d.lastBackOwn.String() != tt.wantOwner {
				t.Errorf("owner = %q, want %q", d.lastBackOwn, tt.wantOwner)
			}
			if d.lastBackEdge != tt.wantEdge {
				t.Errorf("edge = %q, want %q", d.lastBackEdge, tt.wantEdge)
			}
			if d.lastBackDst.String() != tt.dst {
				t.Errorf("dst = %q, want %q", d.lastBackDst, tt.dst)
			}
			if !d.lastList.IncludeRecords {
				t.Error("IncludeRecords not forwarded")
			}
		})
	}
}

// --- Walk ---

func TestStoreWalkFallback(t *testing.T) {
	tests := []struct {
		name     string
		pageSize int
		opts     []WalkOption
		want     []string
	}{
		{
			name: "default depth with a cycle",
			want: []string{"t-2:1", "t-3:1", "t-4:2", "p-1:3"},
		},
		{
			name:     "paged neighbors",
			pageSize: 1,
			want:     []string{"t-2:1", "t-3:1", "t-4:2", "p-1:3"},
		},
		{
			name: "max depth 1",
			opts: []WalkOption{MaxDepth(1)},
			want: []string{"t-2:1", "t-3:1"},
		},
		{
			name: "max depth 2",
			opts: []WalkOption{MaxDepth(2)},
			want: []string{"t-2:1", "t-3:1", "t-4:2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDriver()
			d.pageSize = tt.pageSize
			// t-1 -> t-2 -> t-3 -> t-1 is a cycle; t-1 -> t-3 is a shortcut.
			seedLink(t, d, "xdb:///tasks/t-1", "blocks", "xdb:///tasks/t-2")
			seedLink(t, d, "xdb:///tasks/t-1", "blocks", "xdb:///tasks/t-3")
			seedLink(t, d, "xdb:///tasks/t-2", "blocks", "xdb:///tasks/t-3")
			seedLink(t, d, "xdb:///tasks/t-3", "blocks", "xdb:///tasks/t-1")
			seedLink(t, d, "xdb:///tasks/t-3", "blocks", "xdb:///tasks/t-4")
			// A node of another schema is a leaf.
			seedLink(t, d, "xdb:///tasks/t-4", "blocks", "xdb:///posts/p-1")
			seedLink(t, d, "xdb:///posts/p-1", "blocks", "xdb:///tasks/t-9")
			s := newTestStore(t, d)

			nodes, err := s.Walk(t.Context(), "xdb:///tasks/t-1", "blocks", tt.opts...)
			assertErrIs(t, err, nil)
			if got := walkNodes(nodes); !slices.Equal(got, tt.want) {
				t.Fatalf("Walk() = %q, want %q", got, tt.want)
			}
			if d.called("Neighbors:xdb:///posts/p-1") {
				t.Fatal("Walk expanded a node of another schema")
			}
		})
	}
}

func TestStoreWalkDefaultDepth(t *testing.T) {
	d := testDriver()
	for i := range 20 {
		src := fmt.Sprintf("xdb:///tasks/t-%02d", i)
		dst := fmt.Sprintf("xdb:///tasks/t-%02d", i+1)
		seedLink(t, d, src, "blocks", dst)
	}
	s := newTestStore(t, d)

	nodes, err := s.Walk(t.Context(), "xdb:///tasks/t-00", "blocks", MaxDepth(0))
	assertErrIs(t, err, nil)
	if len(nodes) != 16 {
		t.Fatalf("Walk() len = %d, want 16", len(nodes))
	}
	if last := nodes[len(nodes)-1]; last.Depth() != 16 {
		t.Fatalf("last depth = %d, want 16", last.Depth())
	}
}

func TestStoreWalkDriver(t *testing.T) {
	tests := []struct {
		name string
		opts []WalkOption
		want int
	}{
		{name: "default depth", want: 16},
		{name: "negative depth", opts: []WalkOption{MaxDepth(-3)}, want: 16},
		{name: "explicit depth", opts: []WalkOption{MaxDepth(4)}, want: 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node, err := NewWalkNode(mustURI(t, "xdb:///tasks/t-2"), 1)
			assertErrIs(t, err, nil)
			d := &walkFake{fakeDriver: testDriver(), nodes: []WalkNode{node}}
			s := newTestStore(t, d)

			nodes, err := s.Walk(t.Context(), "xdb:///tasks/t-1", "blocks", tt.opts...)
			assertErrIs(t, err, nil)
			if len(nodes) != 1 {
				t.Fatalf("Walk() = %v, want the driver nodes", nodes)
			}
			if d.gotOpts.MaxDepth != tt.want {
				t.Fatalf("MaxDepth = %d, want %d", d.gotOpts.MaxDepth, tt.want)
			}
			if d.called("Neighbors") {
				t.Fatal("Walk ran the BFS fallback with a WalkDriver")
			}
		})
	}

	s := newTestStore(t, testDriver())
	_, err := s.Walk(t.Context(), "xdb:///tasks/t-1", "")
	assertErrIs(t, err, ErrInvalidArgument)
}

// --- Transactions ---

func TestStoreTx(t *testing.T) {
	ctx := t.Context()

	t.Run("unsupported driver", func(t *testing.T) {
		s := newTestStore(t, testDriver())
		err := s.Tx(ctx, "", func(*Tx) error { return nil })
		assertErrIs(t, err, ErrUnsupported)
		assertCode(t, err, CodeUnsupported)
	})

	t.Run("invalid namespace", func(t *testing.T) {
		s := newTestStore(t, txFake{testDriver()})
		err := s.Tx(ctx, "bad ns", func(*Tx) error { return nil })
		assertErrIs(t, err, ErrInvalidArgument)
	})

	t.Run("nil fn", func(t *testing.T) {
		s := newTestStore(t, txFake{testDriver()})
		assertErrIs(t, s.Tx(ctx, "", nil), ErrInvalidArgument)
	})

	t.Run("commit", func(t *testing.T) {
		d := testDriver()
		s := newTestStore(t, txFake{d})

		err := s.Tx(ctx, "", func(tx *Tx) error {
			if _, err := tx.Put(ctx, validPost(t, "xdb:///posts/p-1")); err != nil {
				return err
			}
			return tx.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/go")
		})
		assertErrIs(t, err, nil)

		_, err = s.Get(ctx, "xdb:///posts/p-1")
		assertErrIs(t, err, nil)
		if len(d.links) != 1 {
			t.Fatalf("links = %d, want 1", len(d.links))
		}
		if d.calls[0] != "Tx:" {
			t.Fatalf("first call = %q, want Tx:", d.calls[0])
		}
	})

	t.Run("rollback", func(t *testing.T) {
		d := testDriver()
		s := newTestStore(t, txFake{d})
		boom := errors.New("boom")

		err := s.Tx(ctx, "", func(tx *Tx) error {
			if _, err := tx.Put(ctx, validPost(t, "xdb:///posts/p-1")); err != nil {
				return err
			}
			return boom
		})
		assertErrIs(t, err, boom)

		_, err = s.Get(ctx, "xdb:///posts/p-1")
		assertErrIs(t, err, ErrNotFound)
	})

	t.Run("named namespace", func(t *testing.T) {
		d := testDriver()
		s := newTestStore(t, txFake{d})

		err := s.Tx(ctx, "billing", func(tx *Tx) error {
			rec := mustRecord(t, "xdb://billing/invoices/i-1", Attr("total", 5))
			_, err := tx.Put(ctx, rec)
			return err
		})
		assertErrIs(t, err, nil)
		if !d.called("Tx:billing") {
			t.Fatalf("calls = %q, want Tx:billing", d.calls)
		}
	})
}

func TestTxSessionOps(t *testing.T) {
	ctx := t.Context()
	d := testDriver()
	seed(t, d, "xdb:///posts/p-1", Attr("title", "Hi"), Attr("author", "u-1"), Attr("views", 1))
	seed(t, d, "xdb:///tags/go", Attr("label", "Go"))
	seedLink(t, d, "xdb:///tasks/t-1", "blocks", "xdb:///tasks/t-2")
	s := newTestStore(t, txFake{d})

	err := s.Tx(ctx, "", func(tx *Tx) error {
		var _ Session = tx

		if _, err := tx.Get(ctx, "xdb:///posts/p-1"); err != nil {
			return err
		}
		if _, err := tx.GetField(ctx, "xdb:///posts/p-1#title"); err != nil {
			return err
		}
		if _, err := tx.List(ctx, "xdb:///posts", FilterJSON(`{"views": 1}`)); err != nil {
			return err
		}
		patch := mustRecord(t, "xdb:///posts/p-1", Attr("views", 2))
		if _, err := tx.Patch(ctx, patch); err != nil {
			return err
		}
		if err := tx.DeleteField(ctx, "xdb:///posts/p-1#views"); err != nil {
			return err
		}
		if err := tx.Link(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/go"); err != nil {
			return err
		}
		if _, err := tx.Neighbors(ctx, "xdb:///posts/p-1", "tags"); err != nil {
			return err
		}
		if _, err := tx.Backlinks(ctx, "xdb:///tags/go", "posts.tags"); err != nil {
			return err
		}
		if err := tx.Unlink(ctx, "xdb:///posts/p-1", "tags", "xdb:///tags/go"); err != nil {
			return err
		}
		nodes, err := tx.Walk(ctx, "xdb:///tasks/t-1", "blocks")
		if err != nil {
			return err
		}
		if len(nodes) != 1 {
			return fmt.Errorf("Walk() = %v, want 1 node", nodes)
		}
		return tx.Delete(ctx, "xdb:///posts/p-1")
	})
	assertErrIs(t, err, nil)

	_, err = s.Get(ctx, "xdb:///posts/p-1")
	assertErrIs(t, err, ErrNotFound)
}

func TestTxCrossNamespace(t *testing.T) {
	const other = "xdb://billing/invoices/i-1"

	tests := []struct {
		name string
		call func(ctx context.Context, t *testing.T, tx *Tx) error
	}{
		{"Get", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			_, err := tx.Get(ctx, other)
			return err
		}},
		{"GetField", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			_, err := tx.GetField(ctx, other+"#total")
			return err
		}},
		{"List", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			_, err := tx.List(ctx, "xdb://billing/invoices")
			return err
		}},
		{"Put", func(ctx context.Context, t *testing.T, tx *Tx) error {
			_, err := tx.Put(ctx, mustRecord(t, other, Attr("total", 1)))
			return err
		}},
		{"Patch", func(ctx context.Context, t *testing.T, tx *Tx) error {
			_, err := tx.Patch(ctx, mustRecord(t, other, Attr("total", 1)))
			return err
		}},
		{"Delete", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			return tx.Delete(ctx, other)
		}},
		{"DeleteField", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			return tx.DeleteField(ctx, other+"#total")
		}},
		{"Link", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			return tx.Link(ctx, other, "items", "xdb://billing/items/x")
		}},
		{"Unlink", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			return tx.Unlink(ctx, other, "items", "xdb://billing/items/x")
		}},
		{"Neighbors", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			_, err := tx.Neighbors(ctx, other, "items")
			return err
		}},
		{"Backlinks owner", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			_, err := tx.Backlinks(ctx, "xdb:///tags/go", "billing/invoices.items")
			return err
		}},
		{"Walk", func(ctx context.Context, _ *testing.T, tx *Tx) error {
			_, err := tx.Walk(ctx, other, "items")
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDriver()
			s := newTestStore(t, txFake{d})
			d.calls = nil

			err := s.Tx(t.Context(), "", func(tx *Tx) error {
				return tt.call(t.Context(), t, tx)
			})
			assertErrIs(t, err, ErrCrossNamespaceTx)
			assertCode(t, err, CodeCrossNamespaceTx)
			if len(d.calls) != 1 {
				t.Fatalf("driver calls = %q, want only Tx", d.calls)
			}
		})
	}
}

func TestTxPolymorphicLinkAcrossNamespaces(t *testing.T) {
	d := testDriver()
	s := newTestStore(t, txFake{d})

	err := s.Tx(t.Context(), "", func(tx *Tx) error {
		return tx.Link(t.Context(), "xdb:///posts/p-1", "mentions", "xdb://billing/invoices/i-1")
	})
	assertErrIs(t, err, nil)
}

// --- Plan, Apply, and Define ---

func TestStorePlan(t *testing.T) {
	tests := []struct {
		name    string
		ns      string
		schemas []SchemaDef
		want    []wantChange
		wantNS  string
		wantErr error
	}{
		{
			name:    "create and keep",
			schemas: []SchemaDef{usersSchema(), postsSchema(), tagsSchema(), prefsSchema(), tasksSchema(), Schema("notes")},
			want:    []wantChange{{kind: ChangeCreateSchema, schema: "notes"}},
		},
		{
			name:    "omitted schema is dropped",
			schemas: []SchemaDef{usersSchema(), postsSchema(), tagsSchema(), prefsSchema()},
			want:    []wantChange{{kind: ChangeDropSchema, schema: "tasks", destructive: true}},
		},
		{
			name:    "bare schema normalized to the namespace",
			ns:      "billing",
			schemas: []SchemaDef{Schema("invoices", Field("total", Int), Edge("items", "items")), Schema("refunds")},
			want:    []wantChange{{kind: ChangeCreateSchema, schema: "refunds"}},
			wantNS:  "billing",
		},
		{
			name:    "matching namespace",
			ns:      "billing",
			schemas: []SchemaDef{invoicesSchema()},
			wantNS:  "billing",
		},
		{
			name:    "other namespace",
			ns:      "",
			schemas: []SchemaDef{invoicesSchema()},
			wantErr: ErrInvalidArgument,
		},
		{
			name:    "invalid schema",
			schemas: []SchemaDef{Schema("Bad-Name")},
			wantErr: ErrInvalidArgument,
		},
		{
			name:    "duplicate schema",
			schemas: []SchemaDef{tagsSchema(), tagsSchema()},
			wantErr: ErrInvalidArgument,
		},
		{
			name:    "invalid namespace",
			ns:      "bad ns",
			wantErr: ErrInvalidArgument,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t, testDriver())

			plan, err := s.Plan(t.Context(), tt.ns, tt.schemas...)
			assertErrIs(t, err, tt.wantErr)
			if tt.wantErr != nil {
				return
			}

			assertChanges(t, slices.Collect(plan.Changes()), tt.want)
			if plan.NS() != tt.wantNS {
				t.Fatalf("NS() = %q, want %q", plan.NS(), tt.wantNS)
			}
			for c := range plan.Changes() {
				if c.Schema().NS() != tt.wantNS {
					t.Errorf("change %v namespace = %q, want %q", c.Kind(), c.Schema().NS(), tt.wantNS)
				}
			}
			if len(plan.SQL()) != 0 {
				t.Fatalf("SQL() = %q, want none without a MigrationDriver", plan.SQL())
			}
		})
	}
}

func TestStorePlanMigrationDriver(t *testing.T) {
	d := &migrationFake{fakeDriver: testDriver()}
	s := newTestStore(t, d)

	plan, err := s.Plan(t.Context(), "billing", Schema("invoices"), Schema("billing/refunds"))
	assertErrIs(t, err, nil)

	if d.planNS != "billing" {
		t.Fatalf("PlanSchemas ns = %q", d.planNS)
	}
	for _, def := range d.desired {
		if def.URI().NS() != "billing" {
			t.Errorf("desired %s not normalized to billing", def.URI())
		}
	}
	if !slices.Equal(plan.SQL(), []string{"-- ddl"}) {
		t.Fatalf("SQL() = %q, want the driver plan", plan.SQL())
	}
}

func TestStoreApply(t *testing.T) {
	ctx := t.Context()
	all := []SchemaDef{usersSchema(), postsSchema(), tagsSchema(), prefsSchema(), tasksSchema()}

	t.Run("additive", func(t *testing.T) {
		d := testDriver()
		s := newTestStore(t, d)

		plan, err := s.Plan(ctx, "", append(all, Schema("notes", Field("body", String)))...)
		assertErrIs(t, err, nil)
		assertErrIs(t, s.Apply(ctx, plan), nil)

		def, err := s.GetSchema(ctx, "xdb:///notes")
		assertErrIs(t, err, nil)
		if _, ok := def.Field("body"); !ok {
			t.Fatal("applied schema lacks field body")
		}
	})

	t.Run("dry run", func(t *testing.T) {
		d := testDriver()
		s := newTestStore(t, d)

		plan, err := s.Plan(ctx, "", append(all, Schema("notes"))...)
		assertErrIs(t, err, nil)
		assertErrIs(t, s.Apply(ctx, plan, DryRun), nil)

		_, err = s.GetSchema(ctx, "xdb:///notes")
		assertErrIs(t, err, ErrNotFound)
	})

	t.Run("destructive refused", func(t *testing.T) {
		d := testDriver()
		s := newTestStore(t, d)

		plan, err := s.Plan(ctx, "", all[:4]...)
		assertErrIs(t, err, nil)

		err = s.Apply(ctx, plan)
		assertErrIs(t, err, ErrDestructiveMigration)
		assertCode(t, err, CodeDestructiveMigration)

		err = s.Apply(ctx, plan, DryRun)
		assertErrIs(t, err, ErrDestructiveMigration)

		_, err = s.GetSchema(ctx, "xdb:///tasks")
		assertErrIs(t, err, nil)
	})

	t.Run("destructive allowed", func(t *testing.T) {
		d := testDriver()
		s := newTestStore(t, d)

		plan, err := s.Plan(ctx, "", all[:4]...)
		assertErrIs(t, err, nil)
		assertErrIs(t, s.Apply(ctx, plan, AllowDestructive), nil)

		_, err = s.GetSchema(ctx, "xdb:///tasks")
		assertErrIs(t, err, ErrNotFound)
	})

	t.Run("empty plan", func(t *testing.T) {
		s := newTestStore(t, testDriver())
		assertErrIs(t, s.Apply(ctx, NewPlan("", nil, nil)), nil)
	})

	t.Run("foreign plan", func(t *testing.T) {
		s := newTestStore(t, testDriver())
		change := NewChange(ChangeCreateSchema, URI{schema: "notes"}, "", "create schema notes", false)
		plan := NewPlan("", []Change{change}, nil)
		assertErrIs(t, s.Apply(ctx, plan), ErrInvalidArgument)
	})

	t.Run("invalid namespace", func(t *testing.T) {
		s := newTestStore(t, testDriver())
		assertErrIs(t, s.Apply(ctx, NewPlan("bad ns", nil, nil)), ErrInvalidArgument)
	})
}

func TestStoreApplyMigrationDriver(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name      string
		opts      []ApplyOption
		desired   []SchemaDef
		wantErr   error
		wantApply bool
	}{
		{
			name:      "safe",
			desired:   []SchemaDef{usersSchema(), postsSchema(), tagsSchema(), prefsSchema(), tasksSchema(), Schema("notes")},
			wantApply: true,
		},
		{
			name:    "dry run",
			opts:    []ApplyOption{DryRun},
			desired: []SchemaDef{usersSchema(), postsSchema(), tagsSchema(), prefsSchema(), tasksSchema(), Schema("notes")},
		},
		{
			name:    "destructive refused",
			desired: []SchemaDef{usersSchema()},
			wantErr: ErrDestructiveMigration,
		},
		{
			name:      "destructive allowed",
			opts:      []ApplyOption{AllowDestructive},
			desired:   []SchemaDef{usersSchema()},
			wantApply: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &migrationFake{fakeDriver: testDriver()}
			s := newTestStore(t, d)

			plan, err := s.Plan(ctx, "", tt.desired...)
			assertErrIs(t, err, nil)

			err = s.Apply(ctx, plan, tt.opts...)
			assertErrIs(t, err, tt.wantErr)

			applied := len(d.applied) == 1
			if applied != tt.wantApply {
				t.Fatalf("ApplyPlan called = %v, want %v", applied, tt.wantApply)
			}
			if applied && d.appliedOpts.AllowDestructive != plan.HasDestructive() {
				t.Fatalf("AllowDestructive = %v", d.appliedOpts.AllowDestructive)
			}
			if d.called("DefineSchema") || d.called("DeleteSchema") {
				t.Fatal("metadata fallback ran with a MigrationDriver")
			}
		})
	}
}

func TestStoreDefine(t *testing.T) {
	tests := []struct {
		name    string
		def     SchemaDef
		wantErr error
	}{
		{
			name: "new schema",
			def:  Schema("notes", Field("body", String)),
		},
		{
			name: "additive change",
			def:  Schema("tags", Field("label", String), Field("color", String)),
		},
		{
			name: "named namespace",
			def:  Schema("billing/refunds", Field("amount", Int)),
		},
		{
			name: "unchanged schema",
			def:  tagsSchema(),
		},
		{
			name:    "kind change is destructive",
			def:     Schema("tags", Field("label", Int)),
			wantErr: ErrDestructiveMigration,
		},
		{
			name:    "invalid schema",
			def:     Schema("_system"),
			wantErr: ErrInvalidArgument,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			d := testDriver()
			s := newTestStore(t, d)

			err := s.Define(ctx, tt.def)
			assertErrIs(t, err, tt.wantErr)
			if tt.wantErr != nil {
				return
			}

			got, err := s.GetSchema(ctx, tt.def.URI().String())
			assertErrIs(t, err, nil)
			if len(DiffSchemas([]SchemaDef{got}, []SchemaDef{tt.def})) != 0 {
				t.Fatalf("stored schema differs from the defined schema")
			}
			for _, sibling := range []string{"xdb:///users", "xdb:///posts", "xdb://billing/invoices"} {
				if _, err := s.GetSchema(ctx, sibling); err != nil {
					t.Fatalf("Define dropped sibling %s: %v", sibling, err)
				}
			}
			if d.called("DeleteSchema") {
				t.Fatal("Define deleted a schema")
			}
		})
	}
}

func TestStoreDefineMigrationDriver(t *testing.T) {
	d := &migrationFake{fakeDriver: testDriver()}
	s := newTestStore(t, d)

	err := s.Define(t.Context(), Schema("notes", Field("body", String)))
	assertErrIs(t, err, nil)

	names := make([]string, 0, len(d.desired))
	for _, def := range d.desired {
		names = append(names, def.URI().Schema())
	}
	slices.Sort(names)
	want := []string{"notes", "posts", "prefs", "tags", "tasks", "users"}
	if !slices.Equal(names, want) {
		t.Fatalf("desired = %q, want %q", names, want)
	}
	if len(d.applied) != 1 || d.appliedOpts.AllowDestructive {
		t.Fatalf("applied = %d with %+v", len(d.applied), d.appliedOpts)
	}
}

// --- Watch ---

func TestStoreWatch(t *testing.T) {
	ev := NewEvent("1", EventPut, URI{schema: "posts", id: "p-1"}, 1, nil, time.Now())

	tests := []struct {
		name      string
		scope     string
		opts      []WatchOption
		wantScope string
		wantSince string
		wantErr   error
	}{
		{name: "default namespace", scope: "", wantScope: ""},
		{name: "namespace", scope: "xdb://billing", wantScope: "xdb://billing"},
		{name: "schema", scope: "xdb:///posts", wantScope: "xdb:///posts"},
		{name: "record", scope: "posts/p-1", wantScope: "xdb:///posts/p-1"},
		{name: "since", scope: "xdb:///posts", opts: []WatchOption{Since("42")}, wantScope: "xdb:///posts", wantSince: "42"},
		{name: "attr scope", scope: "xdb:///posts/p-1#title", wantErr: ErrInvalidURI},
		{name: "malformed scope", scope: "xdb://bad ns", wantErr: ErrInvalidURI},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &watchFake{fakeDriver: testDriver(), events: []Event{ev}}
			s := newTestStore(t, d)

			var got []Event
			var gotErr error
			for e, err := range s.Watch(t.Context(), tt.scope, tt.opts...) {
				if err != nil {
					gotErr = err
					break
				}
				got = append(got, e)
			}

			assertErrIs(t, gotErr, tt.wantErr)
			if tt.wantErr != nil {
				return
			}
			if len(got) != 1 || got[0].Cursor() != "1" {
				t.Fatalf("events = %v, want the driver events", got)
			}
			if d.scope.String() != tt.wantScope {
				t.Fatalf("scope = %q, want %q", d.scope, tt.wantScope)
			}
			if d.opts.Since != tt.wantSince {
				t.Fatalf("Since = %q, want %q", d.opts.Since, tt.wantSince)
			}
		})
	}
}

func TestStoreWatchIncludeLogs(t *testing.T) {
	tests := []struct {
		name  string
		scope string
		opts  []WatchOption
		want  bool
	}{
		{name: "off by default", scope: "", want: false},
		{name: "default namespace", scope: "", opts: []WatchOption{IncludeLogs}, want: true},
		{name: "namespace", scope: "xdb://billing", opts: []WatchOption{IncludeLogs}, want: true},
		{name: "with a filter", scope: "", opts: []WatchOption{IncludeLogs, Eq("title", "a")}, want: true},
		{name: "schema scope ignores it", scope: "posts", opts: []WatchOption{IncludeLogs}, want: false},
		{name: "record scope ignores it", scope: "posts/p-1", opts: []WatchOption{IncludeLogs}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &watchFake{fakeDriver: testDriver()}
			s := newTestStore(t, d)

			for _, err := range s.Watch(t.Context(), tt.scope, tt.opts...) {
				assertErrIs(t, err, nil)
			}
			if !d.called("Watch:") {
				t.Fatal("the driver did not watch")
			}
			if d.opts.IncludeLogs != tt.want {
				t.Fatalf("IncludeLogs = %v, want %v", d.opts.IncludeLogs, tt.want)
			}
		})
	}
}

func docsSchema() SchemaDef {
	return Schema("docs", Field("meta", JSON))
}

func TestCheckFilterFieldsOfLog(t *testing.T) {
	log := Schema("events", ModeLog, Field("name", String), Field("props", JSON))
	strict := Schema("posts", Field("title", String))

	tests := []struct {
		def   SchemaDef
		field string
		want  bool
	}{
		{log, "id", true},
		{log, "seq", true},
		{log, "_ts", true},
		{log, "props.utm.source", true},
		{log, "_version", false},
		{log, "_updated", false},
		{strict, "_version", true},
		{strict, "_updated", true},
		{strict, "seq", false},
		{strict, "_ts", false},
	}
	for _, tt := range tests {
		err := checkFilterFields(tt.def, And(Eq(tt.field, 1)))
		if got := err == nil; got != tt.want {
			t.Errorf("filter of %s on %q: %v, want ok = %v", tt.def.URI(), tt.field, err, tt.want)
		}
	}
}

func TestStoreWatchFilter(t *testing.T) {
	tests := []struct {
		name    string
		scope   string
		opts    []WatchOption
		want    string // filter that the driver receives
		wantErr error
	}{
		{
			name:  "none",
			scope: "posts",
		},
		{
			name:  "filter",
			scope: "posts",
			opts:  []WatchOption{Eq("title", "a")},
			want:  `{"title":{"eq":"a"}}`,
		},
		{
			name:  "combined",
			scope: "posts/p-1",
			opts:  []WatchOption{Eq("title", "a"), Since("1"), FilterJSON(`{"author":"u-1"}`)},
			want:  `{"$and":[{"title":{"eq":"a"}},{"author":{"eq":"u-1"}}]}`,
		},
		{
			name:  "system fields",
			scope: "posts",
			opts:  []WatchOption{FilterJSON(`{"$not":{"$or":[{"id":"p-1"},{"_version":1}]}}`)},
			want:  `{"$not":{"$or":[{"id":{"eq":"p-1"}},{"_version":{"eq":1}}]}}`,
		},
		{
			name:  "kv attribute",
			scope: "prefs",
			opts:  []WatchOption{Eq("editor.size", 2)},
			want:  `{"editor.size":{"eq":2}}`,
		},
		{
			name:  "namespace scope has no schema",
			scope: "",
			opts:  []WatchOption{Eq("anything", 2)},
			want:  `{"anything":{"eq":2}}`,
		},
		{
			name:  "JSON path",
			scope: "docs",
			opts:  []WatchOption{Eq("meta.src", "x")},
			want:  `{"meta.src":{"eq":"x"}}`,
		},
		{
			name:    "path into a string field",
			scope:   "posts",
			opts:    []WatchOption{Eq("title.src", "x")},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "malformed JSON path",
			scope:   "",
			opts:    []WatchOption{Eq("meta..src", "x")},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "malformed JSON",
			scope:   "posts",
			opts:    []WatchOption{FilterJSON(`{`)},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "unsupported operand",
			scope:   "posts",
			opts:    []WatchOption{Eq("title", struct{}{})},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "null operand",
			scope:   "",
			opts:    []WatchOption{Eq("title", nil)},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "unknown field",
			scope:   "posts",
			opts:    []WatchOption{Or(Eq("title", "a"), Not(Eq("nope", 1)))},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "many edge",
			scope:   "posts/p-1",
			opts:    []WatchOption{Eq("tags", "go")},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "missing schema",
			scope:   "nope",
			opts:    []WatchOption{Eq("title", "a")},
			wantErr: ErrNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &watchFake{fakeDriver: testDriver()}
			d.schemas[docsSchema().URI()] = docsSchema()
			s := newTestStore(t, d)

			var gotErr error
			for _, err := range s.Watch(t.Context(), tt.scope, tt.opts...) {
				gotErr = err
			}
			assertErrIs(t, gotErr, tt.wantErr)
			if tt.wantErr != nil {
				if d.called("Watch:") {
					t.Fatal("the driver watched with an invalid filter")
				}
				return
			}

			got := ""
			if d.opts.Filter != nil {
				raw, err := d.opts.Filter.MarshalJSON()
				assertErrIs(t, err, nil)
				got = string(raw)
			}
			if got != tt.want {
				t.Fatalf("Filter = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestStoreWatchUnsupported(t *testing.T) {
	s := newTestStore(t, testDriver())

	count := 0
	for _, err := range s.Watch(t.Context(), "xdb:///posts") {
		count++
		assertErrIs(t, err, ErrUnsupported)
		assertCode(t, err, CodeUnsupported)
	}
	if count != 1 {
		t.Fatalf("yields = %d, want 1", count)
	}
}
