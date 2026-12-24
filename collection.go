package xdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// Item pairs a decoded struct value T with its immutable [Record] metadata
// (URI, Version, Updated) when listing through [TypedCollection].
type Item[T any] struct {
	val T
	rec Record
}

// Value returns the decoded struct value.
func (i Item[T]) Value() T { return i.val }

// Record returns the stored [Record] that the value was decoded from.
func (i Item[T]) Record() Record { return i.rec }

// TypedCollection provides compile-time typed CRUD and queries over a single
// schema in any [Session] ([*Store] or [*Tx]), replacing separate struct codec
// packages.
//
// Struct fields map via `xdb:"name"` tags (falling back to field names).
//
// T must be a struct. Each exported field maps to one attribute, and a field
// tagged `xdb:"-"` is skipped. A field can be a string, a signed or unsigned
// integer, a float, a bool, a []byte, a [time.Time], a [json.RawMessage], or a
// pointer to one of these. A nil pointer and an empty [json.RawMessage] encode
// as a null [Value], and a missing or null attribute decodes as the zero
// value.
//
// Fields tagged `xdb:"_id"` (string), `xdb:"_version"` (integer), and
// `xdb:"_updated"` ([time.Time]) receive the record ID, version, and update
// time on reads. Writes ignore them. On a [ModeLog] schema, fields tagged
// `xdb:"seq"` (integer) and `xdb:"_ts"` ([time.Time]) receive the log position
// and the ingestion time.
type TypedCollection[T any] struct {
	session   Session
	schemaURI string
}

// Collection binds a Go struct type T to a schema URI on a [*Store] or [*Tx].
func Collection[T any](s Session, schemaURI string) *TypedCollection[T] {
	return &TypedCollection[T]{
		session:   s,
		schemaURI: schemaURI,
	}
}

// Get fetches and decodes a single record into T alongside its stamped metadata.
func (c *TypedCollection[T]) Get(ctx context.Context, id string, opts ...GetOption) (T, Record, error) {
	var zero T

	uri, err := c.recordURI(id)
	if err != nil {
		return zero, Record{}, err
	}

	codec, err := codecOf[T]()
	if err != nil {
		return zero, Record{}, err
	}

	rec, err := c.session.Get(ctx, uri.String(), opts...)
	if err != nil {
		return zero, Record{}, err
	}

	v, err := decodeAs[T](codec, rec)
	if err != nil {
		return zero, Record{}, err
	}
	return v, rec, nil
}

// GetMany fetches and decodes multiple records by ID in batched queries.
// Missing IDs are omitted from the returned map. Keys are record IDs.
func (c *TypedCollection[T]) GetMany(ctx context.Context, ids []string, opts ...GetOption) (map[string]Item[T], error) {
	out := make(map[string]Item[T], len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	codec, err := codecOf[T]()
	if err != nil {
		return nil, err
	}

	uris := make([]string, len(ids))
	for i, id := range ids {
		u, err := c.recordURI(id)
		if err != nil {
			return nil, err
		}
		uris[i] = u.String()
	}

	recs, err := c.session.GetMany(ctx, uris, opts...)
	if err != nil {
		return nil, err
	}

	for _, rec := range recs {
		v, err := decodeAs[T](codec, rec)
		if err != nil {
			return nil, err
		}
		out[rec.URI().ID()] = Item[T]{
			val: v,
			rec: rec,
		}
	}
	return out, nil
}

// Put encodes v, writes it at id, and returns the stamped [Record].
func (c *TypedCollection[T]) Put(ctx context.Context, id string, v T, opts ...WriteOption) (Record, error) {
	uri, err := c.recordURI(id)
	if err != nil {
		return Record{}, err
	}

	codec, err := codecOf[T]()
	if err != nil {
		return Record{}, err
	}

	attrs, err := codec.encode(reflect.ValueOf(v))
	if err != nil {
		return Record{}, err
	}

	rec, err := NewRecord(uri.String(), attrs...)
	if err != nil {
		return Record{}, err
	}
	return c.session.Put(ctx, rec, opts...)
}

// PutMany encodes and writes multiple records keyed by ID in a single batched
// call, returning the stamped [Record]s keyed by ID.
func (c *TypedCollection[T]) PutMany(ctx context.Context, entries map[string]T) (map[string]Record, error) {
	out := make(map[string]Record, len(entries))
	if len(entries) == 0 {
		return out, nil
	}

	codec, err := codecOf[T]()
	if err != nil {
		return nil, err
	}

	ids := slices.Sorted(maps.Keys(entries))
	recs := make([]Record, len(ids))
	for i, id := range ids {
		uri, err := c.recordURI(id)
		if err != nil {
			return nil, err
		}
		attrs, err := codec.encode(reflect.ValueOf(entries[id]))
		if err != nil {
			return nil, err
		}
		rec, err := NewRecord(uri.String(), attrs...)
		if err != nil {
			return nil, err
		}
		recs[i] = rec
	}

	saved, err := c.session.PutMany(ctx, recs)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		out[id] = saved[i]
	}
	return out, nil
}

// DeleteMany removes multiple records by ID in a single batched call. Missing
// IDs are ignored.
func (c *TypedCollection[T]) DeleteMany(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	uris := make([]string, len(ids))
	for i, id := range ids {
		u, err := c.recordURI(id)
		if err != nil {
			return err
		}
		uris[i] = u.String()
	}
	return c.session.DeleteMany(ctx, uris)
}

// Patch updates only the supplied attributes of id and returns the stamped [Record].
func (c *TypedCollection[T]) Patch(ctx context.Context, id string, attrs []AttrPair, opts ...WriteOption) (Record, error) {
	uri, err := c.recordURI(id)
	if err != nil {
		return Record{}, err
	}

	rec, err := NewRecord(uri.String(), attrs...)
	if err != nil {
		return Record{}, err
	}
	return c.session.Patch(ctx, rec, opts...)
}

// List queries records matching opts and returns each decoded T paired with
// its [Record] metadata (URI, Version, Updated).
func (c *TypedCollection[T]) List(ctx context.Context, opts ...ListOption) (Page[Item[T]], error) {
	schema, err := parseSchemaURI(c.schemaURI)
	if err != nil {
		return Page[Item[T]]{}, err
	}

	codec, err := codecOf[T]()
	if err != nil {
		return Page[Item[T]]{}, err
	}

	page, err := c.session.List(ctx, schema.String(), opts...)
	if err != nil {
		return Page[Item[T]]{}, err
	}

	items := make([]Item[T], 0, page.Len())
	for rec := range page.All() {
		v, err := decodeAs[T](codec, rec)
		if err != nil {
			return Page[Item[T]]{}, err
		}

		item := Item[T]{
			val: v,
			rec: rec,
		}
		items = append(items, item)
	}

	return NewPageWithCursor(items, page.Total(), page.NextOffset(), page.NextCursor()), nil
}

// Count returns the number of records that match opts. See [Store.Count].
func (c *TypedCollection[T]) Count(ctx context.Context, opts ...ListOption) (int64, error) {
	return c.session.Count(ctx, c.schemaURI, opts...)
}

// Delete removes the record at id.
func (c *TypedCollection[T]) Delete(ctx context.Context, id string, opts ...WriteOption) error {
	uri, err := c.recordURI(id)
	if err != nil {
		return err
	}
	return c.session.Delete(ctx, uri.String(), opts...)
}

// recordURI returns the URI of record id in the schema of c.
func (c *TypedCollection[T]) recordURI(id string) (URI, error) {
	schema, err := parseSchemaURI(c.schemaURI)
	if err != nil {
		return URI{}, err
	}

	uri, err := NewURI(schema.NS(), schema.Schema(), id)
	if err != nil {
		return URI{}, err
	}
	if err := requireRecordURI(uri); err != nil {
		return URI{}, err
	}
	return uri, nil
}

// --- Struct codec ---

// structCodec maps the fields of one struct type to record attributes.
type structCodec struct {
	fields []codecField

	// Field indexes of the system attributes, or -1 when absent.
	id      int
	version int
	updated int
	ts      int
}

// codecField maps one struct field to one attribute.
type codecField struct {
	name  string
	index int
	kind  Kind
	ptr   bool
}

// codecs caches a *structCodec per reflect.Type.
var codecs sync.Map

var (
	timeType    = reflect.TypeFor[time.Time]()
	rawJSONType = reflect.TypeFor[json.RawMessage]()
)

// metaKinds gives the [Kind] of each system attribute a struct can read.
var metaKinds = map[string]Kind{
	"_id":      String,
	"_version": Int,
	"_updated": Time,
	tsField:    Time,
}

func codecOf[T any]() (*structCodec, error) {
	return codecFor(reflect.TypeFor[T]())
}

// codecFor returns the cached codec of struct type t. Errors match
// [ErrInvalidArgument].
func codecFor(t reflect.Type) (*structCodec, error) {
	if c, ok := codecs.Load(t); ok {
		return c.(*structCodec), nil
	}

	c, err := buildCodec(t)
	if err != nil {
		return nil, err
	}

	codecs.Store(t, c)
	return c, nil
}

func buildCodec(t reflect.Type) (*structCodec, error) {
	if t.Kind() != reflect.Struct {
		return nil, codecError(t, "type is not a struct")
	}

	c := &structCodec{
		id:      -1,
		version: -1,
		updated: -1,
		ts:      -1,
	}

	seen := map[string]bool{}
	for i := range t.NumField() {
		sf := t.Field(i)
		name, skip := fieldName(sf)
		if skip {
			continue
		}

		if seen[name] {
			return nil, codecError(t, "field %s: attribute %q is mapped twice", sf.Name, name)
		}
		seen[name] = true

		if err := c.addField(t, sf, i, name); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// fieldName returns the attribute name of sf and whether the codec skips sf.
func fieldName(sf reflect.StructField) (string, bool) {
	if !sf.IsExported() {
		return "", true
	}

	tag := sf.Tag.Get("xdb")
	if tag == "-" {
		return "", true
	}

	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		name = sf.Name
	}
	return name, false
}

func (c *structCodec) addField(t reflect.Type, sf reflect.StructField, index int, name string) error {
	kind, ptr, ok := fieldKind(sf.Type)

	if strings.HasPrefix(name, "_") {
		return c.addMeta(t, sf, index, name, kind, ok && !ptr)
	}

	if !validName(name) {
		return codecError(t, "field %s: invalid attribute name %q", sf.Name, name)
	}
	if !ok {
		return codecError(t, "field %s: unsupported type %s", sf.Name, sf.Type)
	}

	f := codecField{
		name:  name,
		index: index,
		kind:  kind,
		ptr:   ptr,
	}
	c.fields = append(c.fields, f)
	return nil
}

func (c *structCodec) addMeta(
	t reflect.Type,
	sf reflect.StructField,
	index int,
	name string,
	kind Kind,
	supported bool,
) error {
	want, ok := metaKinds[name]
	if !ok {
		return codecError(t, "field %s: unknown system attribute %q: want _id, _version, _updated, or _ts", sf.Name, name)
	}
	if !supported || kind != want {
		return codecError(t, "field %s: %s needs a %s field, not %s", sf.Name, name, want, sf.Type)
	}

	switch name {
	case "_id":
		c.id = index
	case "_version":
		c.version = index
	case tsField:
		c.ts = index
	default:
		c.updated = index
	}
	return nil
}

// fieldKind returns the [Kind] of a field of type t and whether t is a
// pointer to a supported type.
func fieldKind(t reflect.Type) (Kind, bool, bool) {
	if t.Kind() == reflect.Pointer {
		kind, ok := valueKind(t.Elem())
		return kind, true, ok
	}

	kind, ok := valueKind(t)
	return kind, false, ok
}

func valueKind(t reflect.Type) (Kind, bool) {
	switch t {
	case timeType:
		return Time, true
	case rawJSONType:
		return JSON, true
	}

	switch t.Kind() {
	case reflect.String:
		return String, true
	case reflect.Bool:
		return Bool, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return Int, true
	case reflect.Float32, reflect.Float64:
		return Float, true
	case reflect.Slice:
		isBytes := t.Elem().Kind() == reflect.Uint8
		return Bytes, isBytes
	default:
		return KindNull, false
	}
}

func codecError(t reflect.Type, format string, args ...any) error {
	return invalidArg(ErrInvalidArgument, "", "xdb codec %s: "+format, append([]any{t}, args...)...)
}

// fieldError prefixes the message of err with the attribute name.
func fieldError(name string, err error) error {
	var xe *Error
	if !errors.As(err, &xe) {
		return err
	}

	cp := *xe
	cp.Message = fmt.Sprintf("attribute %q: %s", name, xe.Message)
	return &cp
}

// --- Encode ---

// encode returns one [AttrPair] per mapped field of the struct v.
func (c *structCodec) encode(v reflect.Value) ([]AttrPair, error) {
	pairs := make([]AttrPair, 0, len(c.fields))
	for _, f := range c.fields {
		val, err := encodeField(f, v.Field(f.index))
		if err != nil {
			return nil, fieldError(f.name, err)
		}
		pairs = append(pairs, Attr(f.name, val))
	}
	return pairs, nil
}

// encodeEntry encodes v as an entry of a [ModeLog] schema, without the stamped
// seq.
func encodeEntry[T any](v T) (Record, error) {
	codec, err := codecOf[T]()
	if err != nil {
		return Record{}, err
	}

	attrs, err := codec.encode(reflect.ValueOf(v))
	if err != nil {
		return Record{}, err
	}
	attrs = slices.DeleteFunc(attrs, func(a AttrPair) bool { return a.name == seqField })
	return NewEntry(attrs...)
}

func encodeField(f codecField, fv reflect.Value) (Value, error) {
	if f.ptr {
		if fv.IsNil() {
			return Value{}, nil
		}
		fv = fv.Elem()
	}
	return encodeValue(f.kind, fv)
}

func encodeValue(kind Kind, fv reflect.Value) (Value, error) {
	switch kind {
	case String:
		return StringVal(fv.String()), nil
	case Bool:
		return BoolVal(fv.Bool()), nil
	case Int:
		return encodeInt(fv)
	case Float:
		return FloatVal(fv.Float()), nil
	case Bytes:
		return BytesVal(fv.Bytes()), nil
	case Time:
		t, _ := fv.Interface().(time.Time)
		return TimeVal(t), nil
	case JSON:
		return encodeJSON(fv.Bytes())
	default:
		return Value{}, invalidArg(errUnsupported, "", "unsupported kind %s", kind)
	}
}

func encodeInt(fv reflect.Value) (Value, error) {
	if fv.CanInt() {
		return IntVal(fv.Int()), nil
	}

	u := fv.Uint()
	if u > math.MaxInt64 {
		return Value{}, invalidArg(errUnsupported, "", "unsigned integer %d overflows int64", u)
	}
	return IntVal(int64(u)), nil
}

// encodeJSON encodes an empty document as null.
func encodeJSON(raw []byte) (Value, error) {
	if len(raw) == 0 {
		return Value{}, nil
	}
	if !json.Valid(raw) {
		return Value{}, invalidArg(errUnsupported, "", "invalid JSON")
	}
	return JSONVal(raw), nil
}

// --- Decode ---

func decodeAs[T any](c *structCodec, rec Record) (T, error) {
	var out T
	if err := c.decode(rec, reflect.ValueOf(&out).Elem()); err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}

// decode sets the fields of the settable struct dst from rec.
func (c *structCodec) decode(rec Record, dst reflect.Value) error {
	for _, f := range c.fields {
		v, ok := rec.Get(f.name)
		if !ok && f.name == seqField {
			v, _ = logField(rec, seqField)
		}
		if err := decodeField(f, v, dst.Field(f.index)); err != nil {
			return fieldError(f.name, err)
		}
	}

	meta := []struct {
		index int
		kind  Kind
		value Value
	}{
		{c.id, String, StringVal(rec.URI().ID())},
		{c.version, Int, IntVal(rec.Version())},
		{c.updated, Time, TimeVal(rec.Updated())},
		{c.ts, Time, TimeVal(rec.Timestamp())},
	}
	for _, m := range meta {
		if m.index < 0 {
			continue
		}
		if err := decodeValue(m.kind, m.value, dst.Field(m.index)); err != nil {
			return err
		}
	}
	return nil
}

// decodeField sets fv from v. A null v sets the zero value.
func decodeField(f codecField, v Value, fv reflect.Value) error {
	if v.IsNull() {
		fv.SetZero()
		return nil
	}
	if !f.ptr {
		return decodeValue(f.kind, v, fv)
	}

	elem := reflect.New(fv.Type().Elem())
	if err := decodeValue(f.kind, v, elem.Elem()); err != nil {
		return err
	}
	fv.Set(elem)
	return nil
}

func decodeValue(kind Kind, v Value, fv reflect.Value) error {
	switch kind {
	case String:
		s, err := v.AsString()
		if err != nil {
			return err
		}
		fv.SetString(s)
	case Bool:
		b, err := v.AsBool()
		if err != nil {
			return err
		}
		fv.SetBool(b)
	case Int:
		return decodeInt(v, fv)
	case Float:
		return decodeFloat(v, fv)
	case Bytes:
		b, err := v.AsBytes()
		if err != nil {
			return err
		}
		fv.SetBytes(b)
	case JSON:
		raw, err := v.AsJSON()
		if err != nil {
			return err
		}
		fv.SetBytes(raw)
	case Time:
		t, err := v.AsTime()
		if err != nil {
			return err
		}
		fv.Set(reflect.ValueOf(t))
	}
	return nil
}

func decodeInt(v Value, fv reflect.Value) error {
	n, err := v.AsInt()
	if err != nil {
		return err
	}

	if fv.CanInt() {
		if fv.OverflowInt(n) {
			return overflowError(v, fv)
		}
		fv.SetInt(n)
		return nil
	}

	if n < 0 || fv.OverflowUint(uint64(n)) {
		return overflowError(v, fv)
	}
	fv.SetUint(uint64(n))
	return nil
}

func decodeFloat(v Value, fv reflect.Value) error {
	f, err := v.AsFloat()
	if err != nil {
		return err
	}
	if fv.OverflowFloat(f) {
		return overflowError(v, fv)
	}
	fv.SetFloat(f)
	return nil
}

func overflowError(v Value, fv reflect.Value) error {
	return invalidArg(ErrTypeMismatch, "", "value %s does not fit in %s", v, fv.Type())
}
