package xdb

import (
	"iter"
	"maps"
	"slices"
	"time"
)

// AttrPair is an attribute name/value pair used to construct a [Record] or
// edge [Props].
type AttrPair struct {
	name string
	raw  any
}

// Attr creates an [AttrPair] for [NewRecord], [TypedCollection.Patch], or [Props].
// Pass nil as value to represent an explicit null (which unsets the attribute
// during [Store.Patch]).
func Attr(name string, value any) AttrPair {
	return AttrPair{
		name: name,
		raw:  value,
	}
}

// AttrValue is a validated, immutable name/[Value] pair passed to drivers
// (e.g. edge properties in [Driver.Link]).
type AttrValue struct {
	name  string
	value Value
}

// NewAttrValue returns a validated [AttrValue]. name must be a non-empty name
// of [a-zA-Z0-9._-]. Errors match [ErrInvalidArgument].
func NewAttrValue(name string, value Value) (AttrValue, error) {
	if !validName(name) {
		return AttrValue{}, invalidArg(ErrInvalidArgument, "", "invalid attribute name %q", name)
	}

	av := AttrValue{
		name:  name,
		value: value,
	}
	return av, nil
}

// Name returns the attribute name.
func (a AttrValue) Name() string { return a.name }

// Value returns the attribute [Value].
func (a AttrValue) Value() Value { return a.value }

// attrValue validates the name of p and converts its value via [ValueOf].
func (p AttrPair) attrValue() (AttrValue, error) {
	v, err := ValueOf(p.raw)
	if err != nil {
		return AttrValue{}, err
	}
	return NewAttrValue(p.name, v)
}

// attrMap stores attrs in a fresh map and rejects invalid or duplicate names.
func attrMap(attrs []AttrValue) (map[string]Value, error) {
	m := make(map[string]Value, len(attrs))

	for _, a := range attrs {
		if !validName(a.name) {
			return nil, invalidArg(ErrInvalidArgument, "", "invalid attribute name %q", a.name)
		}
		if _, dup := m[a.name]; dup {
			return nil, invalidArg(ErrInvalidArgument, "", "duplicate attribute %q", a.name)
		}
		m[a.name] = a.value
	}

	return m, nil
}

// sortedAttrs iterates over m in ascending key order.
func sortedAttrs(m map[string]Value) iter.Seq2[string, Value] {
	return func(yield func(string, Value) bool) {
		for _, name := range slices.Sorted(maps.Keys(m)) {
			if !yield(name, m[name]) {
				return
			}
		}
	}
}

// requireRecordURI checks that u names a record: depth 3 with no attribute.
func requireRecordURI(u URI) error {
	if u.Depth() != 3 || u.attr != "" {
		return invalidArg(ErrInvalidURI, u.String(), "invalid URI: want a record URI xdb://[ns]/schema/id")
	}
	return nil
}

// Record is an immutable value representing a record's identity, stamped
// metadata, and attributes. It carries no mutex and is safe to share freely
// across goroutines.
//
// Pass a [Record] directly to [Store.Put] and [Store.Patch].
type Record struct {
	uri     URI
	version int64
	updated time.Time
	attrs   map[string]Value // unexported; never mutated after construction

	// Stamped on [ModeLog] records only.
	seq int64
	ts  time.Time
}

// NewRecord constructs an immutable [Record] at uri with the supplied
// attributes, validating the URI and converting each value via [ValueOf].
//
// uri must name a record (schema and id, no attribute). Attribute names must
// be unique. A nil value stores an explicit null [Value].
// Errors match [ErrInvalidURI] or [ErrInvalidArgument].
func NewRecord(uri string, attrs ...AttrPair) (Record, error) {
	u, err := ParseURI(uri)
	if err != nil {
		return Record{}, err
	}

	values := make([]AttrValue, 0, len(attrs))
	for _, pair := range attrs {
		av, err := pair.attrValue()
		if err != nil {
			return Record{}, err
		}
		values = append(values, av)
	}

	return NewRecordWithMeta(u, 0, time.Time{}, values...)
}

// NewRecordWithMeta constructs an immutable [Record] with stamped metadata.
// Drivers use it to return stored records. The attributes are copied into a
// fresh map, and updated is stored in UTC.
// Errors match [ErrInvalidURI] or [ErrInvalidArgument].
func NewRecordWithMeta(uri URI, version int64, updated time.Time, attrs ...AttrValue) (Record, error) {
	if err := requireRecordURI(uri); err != nil {
		return Record{}, err
	}
	if version < 0 {
		return Record{}, invalidArg(ErrInvalidArgument, uri.String(), "negative version %d", version)
	}

	m, err := attrMap(attrs)
	if err != nil {
		return Record{}, err
	}

	rec := Record{
		uri:     uri,
		version: version,
		updated: updated.UTC(),
		attrs:   m,
	}
	return rec, nil
}

// URI returns the record's [URI].
func (r Record) URI() URI { return r.uri }

// Version returns the stamped revision (0 for unsaved records).
func (r Record) Version() int64 { return r.version }

// Updated returns the timestamp of the last write (zero for unsaved records).
func (r Record) Updated() time.Time { return r.updated }

// Len returns the number of attributes on the record.
func (r Record) Len() int { return len(r.attrs) }

// Get returns the [Value] for attr and whether it is present.
func (r Record) Get(attr string) (Value, bool) {
	v, ok := r.attrs[attr]
	return v, ok
}

// Attrs iterates over the record's attributes in ascending key order.
func (r Record) Attrs() iter.Seq2[string, Value] {
	return sortedAttrs(r.attrs)
}

// With returns a new [Record] with attr set to value, leaving r unchanged.
// value is converted via [ValueOf]. Errors match [ErrInvalidArgument].
func (r Record) With(attr string, value any) (Record, error) {
	av, err := Attr(attr, value).attrValue()
	if err != nil {
		return Record{}, err
	}

	m := make(map[string]Value, len(r.attrs)+1)
	maps.Copy(m, r.attrs)
	m[av.name] = av.value

	r.attrs = m
	return r, nil
}

// WithMeta returns a new [Record] with the stamped version and update time,
// leaving r unchanged. Drivers use it to stamp a written record. updated is
// stored in UTC. Errors match [ErrInvalidArgument].
func (r Record) WithMeta(version int64, updated time.Time) (Record, error) {
	if version < 0 {
		return Record{}, invalidArg(ErrInvalidArgument, r.uri.String(), "negative version %d", version)
	}

	// The attrs map is never mutated, so the copy can share it.
	r.version = version
	r.updated = updated.UTC()
	return r, nil
}

// Link is an immutable directed edge between two records, with optional
// properties and an optionally hydrated linked [Record] (Dst for [Store.Neighbors],
// Src for [Store.Backlinks], populated when [IncludeRecords] is passed).
type Link struct {
	src     URI
	edge    string
	dst     URI
	props   map[string]Value // unexported; never mutated after construction
	updated time.Time
	record  *Record
}

// NewLink constructs an immutable [Link]. Drivers use it to return stored
// edges. src and dst must name records, and edge must be a valid name. The
// properties are copied into a fresh map, and updated is stored in UTC.
// Errors match [ErrInvalidURI] or [ErrInvalidArgument].
func NewLink(src URI, edge string, dst URI, updated time.Time, props ...AttrValue) (Link, error) {
	if err := requireRecordURI(src); err != nil {
		return Link{}, err
	}
	if err := requireRecordURI(dst); err != nil {
		return Link{}, err
	}
	if !validName(edge) {
		return Link{}, invalidArg(ErrInvalidArgument, src.String(), "invalid edge name %q", edge)
	}

	m, err := attrMap(props)
	if err != nil {
		return Link{}, err
	}

	l := Link{
		src:     src,
		edge:    edge,
		dst:     dst,
		props:   m,
		updated: updated.UTC(),
	}
	return l, nil
}

// WithRecord returns a new [Link] hydrated with rec, leaving l unchanged.
func (l Link) WithRecord(rec Record) Link {
	l.record = &rec
	return l
}

// Src returns the source record [URI].
func (l Link) Src() URI { return l.src }

// Edge returns the edge name declared on the source schema.
func (l Link) Edge() string { return l.edge }

// Dst returns the target record [URI].
func (l Link) Dst() URI { return l.dst }

// Updated returns the time the edge was last written.
func (l Link) Updated() time.Time { return l.updated }

// Prop returns the edge property name and whether it is present.
func (l Link) Prop(name string) (Value, bool) {
	v, ok := l.props[name]
	return v, ok
}

// Props iterates over the edge properties in ascending key order.
func (l Link) Props() iter.Seq2[string, Value] {
	return sortedAttrs(l.props)
}

// Record returns the hydrated linked record when [IncludeRecords] was requested
// (the Dst record for [Store.Neighbors], or the Src record for [Store.Backlinks]).
func (l Link) Record() (Record, bool) {
	if l.record == nil {
		return Record{}, false
	}
	return *l.record, true
}

// WalkNode is an immutable record reached during [Store.Walk], with its
// minimum hop depth from the starting record.
type WalkNode struct {
	uri   URI
	depth int
}

// NewWalkNode constructs an immutable [WalkNode]. uri must name a record and
// depth must not be negative. Errors match [ErrInvalidURI] or
// [ErrInvalidArgument].
func NewWalkNode(uri URI, depth int) (WalkNode, error) {
	if err := requireRecordURI(uri); err != nil {
		return WalkNode{}, err
	}
	if depth < 0 {
		return WalkNode{}, invalidArg(ErrInvalidArgument, uri.String(), "negative walk depth %d", depth)
	}

	n := WalkNode{
		uri:   uri,
		depth: depth,
	}
	return n, nil
}

// URI returns the [URI] of the reached record.
func (n WalkNode) URI() URI { return n.uri }

// Depth returns the minimum hop count from the starting record.
func (n WalkNode) Depth() int { return n.depth }

// Page holds one immutable paginated slice of results.
type Page[T any] struct {
	items      []T
	total      int
	nextOffset int
	nextCursor string
}

// NewPage constructs an immutable [Page] from a copy of items. total is the
// count of all matching items, and nextOffset is the offset of the next page.
func NewPage[T any](items []T, total, nextOffset int) Page[T] {
	return Page[T]{
		items:      slices.Clone(items),
		total:      total,
		nextOffset: nextOffset,
	}
}

// NewPageWithCursor constructs a [Page] like [NewPage] and sets the cursor of
// the next page. nextCursor is empty on the last page.
func NewPageWithCursor[T any](items []T, total, nextOffset int, nextCursor string) Page[T] {
	page := NewPage(items, total, nextOffset)
	page.nextCursor = nextCursor
	return page
}

// Len returns the number of items on this page.
func (p Page[T]) Len() int { return len(p.items) }

// Total returns the count of all matching items across pages.
func (p Page[T]) Total() int { return p.total }

// NextOffset returns the offset of the next page. It is 0 on the last page and
// on every page read with [After].
func (p Page[T]) NextOffset() int { return p.nextOffset }

// NextCursor returns the opaque, URL-safe cursor of the next page, to pass as
// [After] with the same [OrderBy] and filters. It is empty on the last page
// and on pages of links.
func (p Page[T]) NextCursor() string { return p.nextCursor }

// HasMore reports whether more items follow this page.
func (p Page[T]) HasMore() bool { return p.nextCursor != "" || p.nextOffset != 0 }

// All iterates over the items on this page in order.
func (p Page[T]) All() iter.Seq[T] {
	return slices.Values(p.items)
}
