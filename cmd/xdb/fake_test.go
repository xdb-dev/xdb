package main

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// fakeDriver is a small in-memory [xdb.Driver] with [xdb.TxDriver] and
// [xdb.WatchDriver]. It keeps no indexes and sorts results by URI.
type fakeDriver struct {
	mu      sync.Mutex
	schemas map[string]xdb.SchemaDef
	records map[string]xdb.Record
	links   map[string]xdb.Link
	events  []xdb.Event
	watched xdb.WatchOptions // of the last Watch
	now     time.Time
}

func newFakeDriver() *fakeDriver {
	return &fakeDriver{
		schemas: map[string]xdb.SchemaDef{},
		records: map[string]xdb.Record{},
		links:   map[string]xdb.Link{},
		now:     time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC),
	}
}

func notFound(u xdb.URI) error {
	return &xdb.Error{
		Code:    xdb.CodeNotFound,
		Message: "not found",
		URI:     u.String(),
		Err:     xdb.ErrNotFound,
	}
}

func (f *fakeDriver) Close() error { return nil }

func (f *fakeDriver) ListNamespaces(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	set := map[string]bool{}
	for _, def := range f.schemas {
		set[def.URI().NS()] = true
	}
	return slices.Sorted(maps.Keys(set)), nil
}

func (f *fakeDriver) DefineSchema(_ context.Context, def xdb.SchemaDef) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.schemas[def.URI().String()] = def
	return nil
}

func (f *fakeDriver) GetSchema(_ context.Context, u xdb.URI) (xdb.SchemaDef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	def, ok := f.schemas[u.SchemaURI().String()]
	if !ok {
		return xdb.SchemaDef{}, notFound(u.SchemaURI())
	}
	return def, nil
}

func (f *fakeDriver) ListSchemas(_ context.Context, ns string) ([]xdb.SchemaDef, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []xdb.SchemaDef
	for _, key := range slices.Sorted(maps.Keys(f.schemas)) {
		def := f.schemas[key]
		if def.URI().NS() == ns {
			out = append(out, def)
		}
	}
	return out, nil
}

func (f *fakeDriver) DeleteSchema(_ context.Context, u xdb.URI) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	key := u.String()
	if _, ok := f.schemas[key]; !ok {
		return notFound(u)
	}
	delete(f.schemas, key)
	return nil
}

func (f *fakeDriver) GetRecord(_ context.Context, u xdb.URI, _ xdb.GetOptions) (xdb.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, ok := f.records[u.String()]
	if !ok {
		return xdb.Record{}, notFound(u)
	}
	return rec, nil
}

func (f *fakeDriver) GetField(_ context.Context, u xdb.URI) (xdb.Value, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, ok := f.records[u.RecordURI().String()]
	if !ok {
		return xdb.Value{}, notFound(u)
	}
	v, ok := rec.Get(u.Attr())
	if !ok {
		return xdb.Value{}, notFound(u)
	}
	return v, nil
}

func (f *fakeDriver) ListRecords(_ context.Context, u xdb.URI, opts xdb.ListOptions) (xdb.Page[xdb.Record], error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	prefix := u.SchemaURI().String() + "/"
	var matched []xdb.Record
	for _, key := range slices.Sorted(maps.Keys(f.records)) {
		rec := f.records[key]
		inSchema := strings.HasPrefix(key, prefix)
		matches := opts.Filter == nil || opts.Filter.Match(rec)
		if inSchema && matches {
			matched = append(matched, rec)
		}
	}

	rest := matched
	for opts.After != "" && len(rest) > 0 && rest[0].URI().ID() <= opts.After {
		rest = rest[1:]
	}
	page := pageOf(rest, opts)
	if page.NextOffset() == 0 {
		return xdb.NewPage(slices.Collect(page.All()), len(matched), 0), nil
	}

	recs := slices.Collect(page.All())
	last := recs[len(recs)-1].URI().ID()
	return xdb.NewPageWithCursor(recs, len(matched), page.NextOffset(), last), nil
}

func pageOf[T any](items []T, opts xdb.ListOptions) xdb.Page[T] {
	total := len(items)
	start := min(opts.Offset, total)
	end := total
	if opts.Limit > 0 {
		end = min(start+opts.Limit, total)
	}

	next := 0
	if end < total {
		next = end
	}
	return xdb.NewPage(items[start:end], total, next)
}

func (f *fakeDriver) checkVersion(u xdb.URI, opts xdb.WriteOptions) (xdb.Record, bool, error) {
	cur, exists := f.records[u.String()]
	if opts.IfVersion == nil {
		return cur, exists, nil
	}

	if !exists || cur.Version() != *opts.IfVersion {
		err := &xdb.Error{
			Code:    xdb.CodeConflict,
			Message: "version conflict",
			URI:     u.String(),
			Err:     xdb.ErrConflict,
		}
		return cur, exists, err
	}
	return cur, exists, nil
}

func (f *fakeDriver) stamp(u xdb.URI, version int64, attrs map[string]xdb.Value, op xdb.EventOp) (xdb.Record, error) {
	values := make([]xdb.AttrValue, 0, len(attrs))
	for _, name := range slices.Sorted(maps.Keys(attrs)) {
		av, err := xdb.NewAttrValue(name, attrs[name])
		if err != nil {
			return xdb.Record{}, err
		}
		values = append(values, av)
	}

	f.now = f.now.Add(time.Second)
	rec, err := xdb.NewRecordWithMeta(u, version, f.now, values...)
	if err != nil {
		return xdb.Record{}, err
	}

	f.records[u.String()] = rec
	f.emit(op, u, version)
	return rec, nil
}

func (f *fakeDriver) emit(op xdb.EventOp, u xdb.URI, version int64) {
	cursor := strconv.Itoa(len(f.events) + 1)
	ev := xdb.NewEvent(cursor, op, u, version, nil, f.now)
	f.events = append(f.events, ev)
}

func (f *fakeDriver) PutRecord(_ context.Context, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	cur, _, err := f.checkVersion(rec.URI(), opts)
	if err != nil {
		return xdb.Record{}, err
	}

	attrs := map[string]xdb.Value{}
	for name, v := range rec.Attrs() {
		if !v.IsNull() {
			attrs[name] = v
		}
	}
	return f.stamp(rec.URI(), cur.Version()+1, attrs, xdb.EventPut)
}

func (f *fakeDriver) PatchRecord(_ context.Context, rec xdb.Record, opts xdb.WriteOptions) (xdb.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	cur, _, err := f.checkVersion(rec.URI(), opts)
	if err != nil {
		return xdb.Record{}, err
	}

	attrs := map[string]xdb.Value{}
	for name, v := range cur.Attrs() {
		attrs[name] = v
	}
	for name, v := range rec.Attrs() {
		if v.IsNull() {
			delete(attrs, name)
			continue
		}
		attrs[name] = v
	}
	return f.stamp(rec.URI(), cur.Version()+1, attrs, xdb.EventPatch)
}

func (f *fakeDriver) DeleteRecord(_ context.Context, u xdb.URI, opts xdb.WriteOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	_, exists, err := f.checkVersion(u, opts)
	if err != nil {
		return err
	}
	if !exists {
		return notFound(u)
	}

	delete(f.records, u.String())
	f.emit(xdb.EventDelete, u, 0)
	return nil
}

func (f *fakeDriver) DeleteField(_ context.Context, u xdb.URI, opts xdb.WriteOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	recURI := u.RecordURI()
	cur, exists, err := f.checkVersion(recURI, opts)
	if err != nil {
		return err
	}
	if !exists {
		return notFound(u)
	}

	attrs := map[string]xdb.Value{}
	for name, v := range cur.Attrs() {
		if name != u.Attr() {
			attrs[name] = v
		}
	}
	_, err = f.stamp(recURI, cur.Version()+1, attrs, xdb.EventPatch)
	return err
}

func linkKey(src xdb.URI, edge string, dst xdb.URI) string {
	return src.String() + " " + edge + " " + dst.String()
}

func (f *fakeDriver) Link(_ context.Context, src xdb.URI, edge string, dst xdb.URI, props []xdb.AttrValue) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.now = f.now.Add(time.Second)
	l, err := xdb.NewLink(src, edge, dst, f.now, props...)
	if err != nil {
		return err
	}

	f.links[linkKey(src, edge, dst)] = l
	f.emit(xdb.EventLink, src, 0)
	return nil
}

func (f *fakeDriver) Unlink(_ context.Context, src xdb.URI, edge string, dst xdb.URI) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	key := linkKey(src, edge, dst)
	if _, ok := f.links[key]; !ok {
		return notFound(src)
	}

	delete(f.links, key)
	f.emit(xdb.EventUnlink, src, 0)
	return nil
}

func (f *fakeDriver) Neighbors(_ context.Context, src xdb.URI, edge string, opts xdb.ListOptions) (xdb.Page[xdb.Link], error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	keep := func(l xdb.Link) bool {
		return l.Src() == src && l.Edge() == edge
	}
	return f.linkPage(keep, func(l xdb.Link) xdb.URI { return l.Dst() }, opts), nil
}

func (f *fakeDriver) Backlinks(_ context.Context, dst, owner xdb.URI, edge string, opts xdb.ListOptions) (xdb.Page[xdb.Link], error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	keep := func(l xdb.Link) bool {
		sameOwner := l.Src().SchemaURI() == owner
		return l.Dst() == dst && l.Edge() == edge && sameOwner
	}
	return f.linkPage(keep, func(l xdb.Link) xdb.URI { return l.Src() }, opts), nil
}

func (f *fakeDriver) linkPage(keep func(xdb.Link) bool, other func(xdb.Link) xdb.URI, opts xdb.ListOptions) xdb.Page[xdb.Link] {
	var out []xdb.Link
	for _, key := range slices.Sorted(maps.Keys(f.links)) {
		l := f.links[key]
		if !keep(l) {
			continue
		}

		rec, hasRec := f.records[other(l).String()]
		if opts.IncludeRecords && hasRec {
			l = l.WithRecord(rec)
		}
		if opts.Filter != nil && hasRec && !opts.Filter.Match(rec) {
			continue
		}
		out = append(out, l)
	}
	return pageOf(out, opts)
}

// Tx runs fn against f and restores the previous state when fn fails.
func (f *fakeDriver) Tx(_ context.Context, _ string, fn func(tx xdb.Driver) error) error {
	f.mu.Lock()
	records := maps.Clone(f.records)
	links := maps.Clone(f.links)
	events := slices.Clone(f.events)
	f.mu.Unlock()

	if err := fn(f); err != nil {
		f.mu.Lock()
		f.records = records
		f.links = links
		f.events = events
		f.mu.Unlock()
		return err
	}
	return nil
}

// Watch yields the recorded events after opts.Since and then ends.
func (f *fakeDriver) Watch(_ context.Context, _ xdb.URI, opts xdb.WatchOptions) iter.Seq2[xdb.Event, error] {
	f.mu.Lock()
	events := slices.Clone(f.events)
	f.watched = opts
	f.mu.Unlock()

	return func(yield func(xdb.Event, error) bool) {
		after := 0
		if opts.Since != "" {
			n, err := strconv.Atoi(opts.Since)
			if err != nil {
				yield(xdb.Event{}, fmt.Errorf("bad cursor %q", opts.Since))
				return
			}
			after = n
		}

		for _, ev := range events[min(after, len(events)):] {
			if ok, err := sqlstore.MatchEvent(opts.Filter, ev); err != nil || !ok {
				continue
			}
			if !yield(ev, nil) {
				return
			}
		}
	}
}

var (
	_ xdb.Driver      = (*fakeDriver)(nil)
	_ xdb.TxDriver    = (*fakeDriver)(nil)
	_ xdb.WatchDriver = (*fakeDriver)(nil)
)
