package xdb

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Mode controls how a schema stores and validates attributes.
// Mode directly implements [SchemaOption].
type Mode string

const (
	// ModeStrict stores declared fields and single edges in typed columns and
	// rejects undeclared attributes (default).
	ModeStrict Mode = "strict"

	// ModeKV stores arbitrary key-value attributes (including dotted keys) in a
	// per-schema KV table. KV schemas do not declare fields or single edges.
	ModeKV Mode = "kv"
)

func (m Mode) applySchema(d *SchemaDef) { d.mode = m }

// Cardinality controls how many targets an edge can point to from one record.
// Cardinality directly implements [EdgeOption].
type Cardinality string

const (
	// Many allows any number of target links per record (default). SQL backends
	// store these in the owning schema's <schema>_edges table.
	Many Cardinality = "many"

	// Single allows at most one target per record (1:1 / N:1). SQL backends
	// store this as a <edge>_id foreign-key column on the owning table.
	Single Cardinality = "single"
)

func (c Cardinality) applyEdge(e *EdgeDef) { e.cardinality = c }

// SchemaDef is an immutable description of a schema's fields, edges, and mode.
// Construct with [Schema].
type SchemaDef struct {
	uri         URI
	mode        Mode
	description string
	revision    int64
	fields      map[string]FieldDef // unexported; never mutated after construction
	edges       map[string]EdgeDef  // unexported; never mutated after construction
	rollups     map[string]RollupDef
	indexes     [][]string // unexported; never mutated after construction

	partition      Partition // [ModeLog] only; zero means none
	idempotencyKey string    // [ModeLog] only; empty means none
}

func (d SchemaDef) URI() URI { return d.uri }

// Mode returns d's validation mode, defaulting to [ModeStrict] on a zero value.
func (d SchemaDef) Mode() Mode {
	if d.mode == "" {
		return ModeStrict
	}
	return d.mode
}

func (d SchemaDef) Description() string                { return d.description }
func (d SchemaDef) Revision() int64                    { return d.revision }
func (d SchemaDef) Field(name string) (FieldDef, bool) { f, ok := d.fields[name]; return f, ok }
func (d SchemaDef) Edge(name string) (EdgeDef, bool)   { e, ok := d.edges[name]; return e, ok }

// Fields iterates over d's fields in name order.
func (d SchemaDef) Fields() iter.Seq2[string, FieldDef] {
	return func(yield func(string, FieldDef) bool) {
		for _, name := range slices.Sorted(maps.Keys(d.fields)) {
			if !yield(name, d.fields[name]) {
				return
			}
		}
	}
}

// Edges iterates over d's edges in name order.
func (d SchemaDef) Edges() iter.Seq2[string, EdgeDef] {
	return func(yield func(string, EdgeDef) bool) {
		for _, name := range slices.Sorted(maps.Keys(d.edges)) {
			if !yield(name, d.edges[name]) {
				return
			}
		}
	}
}

// FieldDef is an immutable description of one attribute in a [SchemaDef].
type FieldDef struct {
	kind        Kind
	description string
	required    bool
	indexed     bool
	unique      bool
	defVal      Value
	renamedFrom string
}

func (f FieldDef) Kind() Kind          { return f.kind }
func (f FieldDef) Description() string { return f.description }
func (f FieldDef) Required() bool      { return f.required }
func (f FieldDef) Indexed() bool       { return f.indexed }
func (f FieldDef) Unique() bool        { return f.unique }
func (f FieldDef) Default() Value      { return f.defVal }
func (f FieldDef) RenamedFrom() string { return f.renamedFrom }

// EdgeDef is an immutable description of one outgoing relationship declared on
// a [SchemaDef]. Target is a schema name in the same namespace (e.g. "users",
// "tags") or "*" for polymorphic links (including cross-namespace weak refs).
type EdgeDef struct {
	target      string
	cardinality Cardinality
	description string
	required    bool
}

func (e EdgeDef) Target() string           { return e.target }
func (e EdgeDef) Cardinality() Cardinality { return e.cardinality }
func (e EdgeDef) Description() string      { return e.description }
func (e EdgeDef) Required() bool           { return e.required }

// SchemaOption configures a [SchemaDef] constructed with [Schema].
type SchemaOption interface {
	applySchema(*SchemaDef)
}

// FieldOption configures a [FieldDef] constructed with [Field].
type FieldOption interface {
	applyField(*FieldDef)
}

// EdgeOption configures an [EdgeDef] constructed with [Edge].
type EdgeOption interface {
	applyEdge(*EdgeDef)
}

// Schema constructs an immutable [SchemaDef] with [ModeStrict] as default.
// name may be a bare schema name ("posts") or a namespaced path
// ("billing/invoices"). Nil options are ignored.
func Schema(name string, opts ...SchemaOption) SchemaDef {
	u := URI{schema: name}
	if ns, schema, ok := strings.Cut(name, "/"); ok {
		u = URI{ns: ns, schema: schema}
	}
	def := SchemaDef{
		uri:    u,
		mode:   ModeStrict,
		fields: make(map[string]FieldDef),
		edges:  make(map[string]EdgeDef),

		rollups: make(map[string]RollupDef),
	}
	for _, opt := range opts {
		if opt != nil {
			opt.applySchema(&def)
		}
	}
	return def
}

// --- Schema member declarations ---

type fieldDecl struct {
	name string
	def  FieldDef
}

func (o fieldDecl) applySchema(d *SchemaDef) { d.fields[o.name] = o.def }

// Field declares an attribute on a [Schema]. Nil options are ignored.
func Field(name string, kind Kind, opts ...FieldOption) SchemaOption {
	f := FieldDef{kind: kind}
	for _, opt := range opts {
		if opt != nil {
			opt.applyField(&f)
		}
	}
	return fieldDecl{name: name, def: f}
}

type edgeDecl struct {
	name string
	def  EdgeDef
}

func (o edgeDecl) applySchema(d *SchemaDef) { d.edges[o.name] = o.def }

// Edge declares a directed relationship on a [Schema]. target is another schema
// name in the same namespace ("users", "tags") or "*" for polymorphic targets.
// Cardinality defaults to [Many]. Nil options are ignored.
func Edge(name, target string, opts ...EdgeOption) SchemaOption {
	e := EdgeDef{
		target:      target,
		cardinality: Many,
	}
	for _, opt := range opts {
		if opt != nil {
			opt.applyEdge(&e)
		}
	}
	return edgeDecl{name: name, def: e}
}

// --- Typed option values ---

// Description attaches human- and agent-readable documentation to a [Schema],
// [Field], or [Edge].
type Description string

func (t Description) applySchema(d *SchemaDef) { d.description = string(t) }
func (t Description) applyField(f *FieldDef)   { f.description = string(t) }
func (t Description) applyEdge(e *EdgeDef)     { e.description = string(t) }

// RequiredFlag marks a [Field] or [Single] [Edge] as mandatory on create/put.
type RequiredFlag struct{}

func (RequiredFlag) applyField(f *FieldDef) { f.required = true }
func (RequiredFlag) applyEdge(e *EdgeDef)   { e.required = true }

// IndexedFlag requests an index on a [Field] for fast filtering and sorting.
type IndexedFlag struct{}

func (IndexedFlag) applyField(f *FieldDef) { f.indexed = true }

// UniqueFlag enforces uniqueness across all records in the schema.
type UniqueFlag struct{}

func (UniqueFlag) applyField(f *FieldDef) {
	f.unique = true
	f.indexed = true
}

// Typed option constants (passed directly without parentheses).
var (
	Required RequiredFlag
	Indexed  IndexedFlag
	Unique   UniqueFlag
)

// Default sets a [Field]'s default [Value] when omitted on create/put:
//
//	xdb.Field("status", xdb.String, xdb.Default(xdb.StringVal("draft")))
type Default Value

func (d Default) applyField(f *FieldDef) { f.defVal = Value(d) }

// RenamedFrom hints to [Store.Plan] that a [Field] was renamed from an
// existing field rather than dropped and re-added.
type RenamedFrom string

func (r RenamedFrom) applyField(f *FieldDef) { f.renamedFrom = string(r) }

// --- Validation ---

// maxSQLName is the longest identifier that Postgres keeps without truncation.
const maxSQLName = 63

// Validate reports every problem in d as one error. Each problem is an
// [*Error] with [CodeInvalidArgument] that wraps [ErrInvalidArgument].
//
// Schema, field, and edge names must match [a-z][a-z0-9_]*, so that each one
// is a plain SQL identifier. The _ prefix is reserved for system tables and
// columns, the field name id is reserved for the record ID column, and the
// _edges suffix is reserved for edge tables. A [ModeLog] schema also reserves
// the field name seq.
func (d SchemaDef) Validate() error {
	var errs []error
	report := func(format string, args ...any) {
		errs = append(errs, &Error{
			Code:    CodeInvalidArgument,
			Message: fmt.Sprintf(format, args...),
			URI:     d.uri.String(),
			Err:     ErrInvalidArgument,
		})
	}

	name := d.uri.schema
	switch {
	case name == "":
		report("schema name must not be empty")
	case strings.HasPrefix(name, "_"):
		report("schema name %q is reserved: the _ prefix is for system tables", name)
	case !isSQLName(name):
		report("schema name %q must match [a-z][a-z0-9_]* with at most %d bytes", name, maxSQLName)
	case strings.HasSuffix(name, "_edges"):
		report("schema name %q must not end in _edges: that suffix names edge tables", name)
	}

	mode := d.Mode()
	if mode != ModeStrict && mode != ModeKV && mode != ModeLog {
		report("mode %q must be %q, %q, or %q", mode, ModeStrict, ModeKV, ModeLog)
	}
	if mode == ModeKV && len(d.fields) > 0 {
		report("kv schema %q must not declare fields", name)
	}

	for field, f := range d.Fields() {
		validateField(field, f, report)
	}
	for edge, e := range d.Edges() {
		validateEdge(d, edge, e, report)
	}
	for rollup, r := range d.Rollups() {
		validateRollup(d, rollup, r, report)
	}
	validateIndexes(d, report)
	validateLog(d, report)

	return errors.Join(errs...)
}

func validateField(name string, f FieldDef, report func(string, ...any)) {
	switch {
	case name == "":
		report("field name must not be empty")
		return
	case strings.HasPrefix(name, "_"):
		report("field %q is reserved: the _ prefix is for system columns", name)
		return
	case name == "id":
		report("field %q is reserved: id is the record ID column", name)
		return
	case !isSQLName(name):
		report("field %q must match [a-z][a-z0-9_]* with at most %d bytes", name, maxSQLName)
		return
	}

	hasDefault := !f.defVal.IsNull()
	switch {
	case !isFieldKind(f.kind):
		report("field %q kind must be one of %s", name, fieldKindNames())
	case hasDefault && f.defVal.Kind() != f.kind:
		report("field %q default is a %s, want a %s", name, f.defVal.Kind(), f.kind)
	}

	if f.renamedFrom == "" {
		return
	}
	badRename := !isSQLName(f.renamedFrom) || f.renamedFrom == name
	if badRename {
		report("field %q renamed_from %q must name a different valid field", name, f.renamedFrom)
	}
}

func validateEdge(d SchemaDef, name string, e EdgeDef, report func(string, ...any)) {
	switch {
	case name == "":
		report("edge name must not be empty")
		return
	case strings.HasPrefix(name, "_"):
		report("edge %q is reserved: the _ prefix is for system columns", name)
		return
	case !isSQLName(name):
		report("edge %q must match [a-z][a-z0-9_]* with at most %d bytes", name, maxSQLName)
		return
	}

	if _, clash := d.fields[name]; clash {
		report("edge %q has the same name as a field", name)
	}

	switch {
	case e.target == "":
		report("edge %q target must not be empty", name)
	case e.target == "*":
	case !isSQLName(e.target):
		report("edge %q target %q must be a schema name or *", name, e.target)
	}

	if e.cardinality != Single && e.cardinality != Many {
		report("edge %q cardinality %q must be %q or %q", name, e.cardinality, Single, Many)
	}

	isSingle := e.cardinality == Single
	if d.Mode() == ModeKV && isSingle {
		report("kv schema %q edge %q must have cardinality %q, not %q", d.uri.schema, name, Many, Single)
	}
	if isSingle && e.target == "*" {
		report("edge %q is single and cannot target *: use a many edge for polymorphic links", name)
	}
	if e.required && !isSingle {
		report("edge %q is required, but only a single edge can be required", name)
	}

	if !isSingle {
		return
	}
	column := name + "_id"
	if _, clash := d.fields[column]; clash {
		report("edge %q stores its target in column %s, which is also a field", name, column)
	}
}

// isSQLName reports whether s matches [a-z][a-z0-9_]* with at most
// maxSQLName bytes.
func isSQLName(s string) bool {
	if s == "" || len(s) > maxSQLName {
		return false
	}
	if s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

// fieldKinds lists the kinds a [FieldDef] can have, in declaration order.
var fieldKinds = []Kind{String, Int, Float, Bool, Bytes, Time, JSON}

func isFieldKind(k Kind) bool {
	return slices.Contains(fieldKinds, k)
}

func fieldKindNames() string {
	names := make([]string, 0, len(fieldKinds))
	for _, k := range fieldKinds {
		names = append(names, k.String())
	}
	return strings.Join(names, ", ")
}

func fieldKindByName(name string) (Kind, bool) {
	for _, k := range fieldKinds {
		if k.String() == name {
			return k, true
		}
	}
	return KindNull, false
}

// --- JSON ---

// schemaJSON is the JSON form of a [SchemaDef], used for the _xdb_schemas
// catalog and for declarative schemas/*.json files.
type schemaJSON struct {
	Name        string               `json:"name"`
	Mode        Mode                 `json:"mode,omitempty"`
	Description string               `json:"description,omitempty"`
	Revision    int64                `json:"revision,omitempty"`
	Fields      map[string]fieldJSON `json:"fields,omitempty"`
	Edges       map[string]edgeJSON  `json:"edges,omitempty"`

	Rollups   map[string]rollupJSON `json:"rollups,omitempty"`
	Indexes   [][]string            `json:"indexes,omitempty"`
	Partition *partitionJSON        `json:"partition,omitempty"`

	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

type partitionJSON struct {
	Field    string            `json:"field"`
	Interval PartitionInterval `json:"interval"`
}

type fieldJSON struct {
	Type        string          `json:"type"`
	Description string          `json:"description,omitempty"`
	Required    bool            `json:"required,omitempty"`
	Indexed     bool            `json:"indexed,omitempty"`
	Unique      bool            `json:"unique,omitempty"`
	Default     json.RawMessage `json:"default,omitempty"`
	RenamedFrom string          `json:"renamed_from,omitempty"`
}

type edgeJSON struct {
	Target      string      `json:"target"`
	Cardinality Cardinality `json:"cardinality,omitempty"`
	Description string      `json:"description,omitempty"`
	Required    bool        `json:"required,omitempty"`
}

// MarshalJSON encodes d as a JSON object. The name is "schema" or "ns/schema",
// as passed to [Schema]. Each field default is encoded by its kind: bytes as
// base64 and time as RFC 3339 with nanoseconds.
func (d SchemaDef) MarshalJSON() ([]byte, error) {
	out := schemaJSON{
		Name:        schemaPath(d.uri),
		Mode:        d.Mode(),
		Description: d.description,
		Revision:    d.revision,
		Indexes:     d.indexes,

		IdempotencyKey: d.idempotencyKey,
	}
	if p, ok := d.Partition(); ok {
		out.Partition = &partitionJSON{
			Field:    p.field,
			Interval: p.interval,
		}
	}

	if len(d.fields) > 0 {
		out.Fields = make(map[string]fieldJSON, len(d.fields))
	}
	for name, f := range d.fields {
		def, err := marshalValueJSON(f.defVal)
		if err != nil {
			return nil, fmt.Errorf("xdb: field %q default: %w", name, err)
		}
		if f.defVal.IsNull() {
			def = nil
		}
		out.Fields[name] = fieldJSON{
			Type:        f.kind.String(),
			Description: f.description,
			Required:    f.required,
			Indexed:     f.indexed,
			Unique:      f.unique,
			Default:     def,
			RenamedFrom: f.renamedFrom,
		}
	}

	if len(d.edges) > 0 {
		out.Edges = make(map[string]edgeJSON, len(d.edges))
	}
	for name, e := range d.edges {
		out.Edges[name] = edgeJSON{
			Target:      e.target,
			Cardinality: e.cardinality,
			Description: e.description,
			Required:    e.required,
		}
	}

	if len(d.rollups) > 0 {
		out.Rollups = make(map[string]rollupJSON, len(d.rollups))
	}
	for name, r := range d.rollups {
		out.Rollups[name] = r.toJSON()
	}

	return json.Marshal(out)
}

// UnmarshalJSON replaces d with the schema decoded from data. It rejects
// unknown keys, unknown types, and defaults that do not match their type, but
// it does not call [SchemaDef.Validate]. Use [ParseSchemaJSON] to decode and
// validate in one step.
func (d *SchemaDef) UnmarshalJSON(data []byte) error {
	def, err := decodeSchemaJSON(data)
	if err != nil {
		return err
	}
	*d = def
	return nil
}

// ParseSchemaJSON decodes one JSON schema document, such as a declarative
// schemas/*.json file or a row of the _xdb_schemas catalog, and validates it
// with [SchemaDef.Validate]. A missing mode is [ModeStrict], and a missing
// edge cardinality is [Many]:
//
//	{
//	  "name": "posts",
//	  "fields": {
//	    "title":  {"type": "string", "required": true},
//	    "status": {"type": "string", "indexed": true, "default": "draft"}
//	  },
//	  "edges": {
//	    "author": {"target": "users", "cardinality": "single", "required": true}
//	  }
//	}
func ParseSchemaJSON(data []byte) (SchemaDef, error) {
	def, err := decodeSchemaJSON(data)
	if err != nil {
		return SchemaDef{}, err
	}
	if err := def.Validate(); err != nil {
		return SchemaDef{}, err
	}
	return def, nil
}

func decodeSchemaJSON(data []byte) (SchemaDef, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	var in schemaJSON
	if err := dec.Decode(&in); err != nil {
		return SchemaDef{}, invalidSchemaJSON("decode schema: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return SchemaDef{}, invalidSchemaJSON("decode schema: unexpected data after the schema object")
	}

	def := Schema(in.Name)
	def.description = in.Description
	def.revision = in.Revision
	def.indexes = in.Indexes
	def.idempotencyKey = in.IdempotencyKey
	if in.Partition != nil {
		def.partition = PartitionBy(in.Partition.Field, in.Partition.Interval)
	}
	if in.Mode != "" {
		def.mode = in.Mode
	}

	for name, fj := range in.Fields {
		f, err := fj.fieldDef()
		if err != nil {
			return SchemaDef{}, invalidSchemaJSON("field %q: %v", name, err)
		}
		def.fields[name] = f
	}

	for name, ej := range in.Edges {
		e := EdgeDef{
			target:      ej.Target,
			cardinality: ej.Cardinality,
			description: ej.Description,
			required:    ej.Required,
		}
		if e.cardinality == "" {
			e.cardinality = Many
		}
		def.edges[name] = e
	}

	for name, rj := range in.Rollups {
		def.rollups[name] = rj.rollupDef()
	}

	return def, nil
}

func (fj fieldJSON) fieldDef() (FieldDef, error) {
	kind, ok := fieldKindByName(fj.Type)
	if !ok {
		return FieldDef{}, fmt.Errorf("type %q must be one of %s", fj.Type, fieldKindNames())
	}

	def, err := unmarshalKindJSON(fj.Default, kind)
	if err != nil {
		return FieldDef{}, err
	}

	return FieldDef{
		kind:        kind,
		description: fj.Description,
		required:    fj.Required,
		indexed:     fj.Indexed || fj.Unique,
		unique:      fj.Unique,
		defVal:      def,
		renamedFrom: fj.RenamedFrom,
	}, nil
}

// unmarshalKindJSON decodes raw as a [Value] of kind. An empty or null raw
// gives the null [Value].
func unmarshalKindJSON(raw json.RawMessage, kind Kind) (Value, error) {
	raw = bytes.TrimSpace(raw)
	isNull := len(raw) == 0 || string(raw) == "null"
	if isNull {
		return Value{}, nil
	}

	v, err := decodeKindJSON(raw, kind)
	if err != nil {
		return Value{}, fmt.Errorf("default %s is not a valid %s", raw, kind)
	}
	return v, nil
}

func decodeKindJSON(raw json.RawMessage, kind Kind) (Value, error) {
	switch kind {
	case Int:
		n, err := strconv.ParseInt(string(raw), 10, 64)
		return IntVal(n), err
	case Float:
		f, err := strconv.ParseFloat(string(raw), 64)
		return FloatVal(f), err
	case Bool:
		var b bool
		err := json.Unmarshal(raw, &b)
		return BoolVal(b), err
	case JSON:
		var buf bytes.Buffer
		err := json.Compact(&buf, raw)
		return JSONVal(buf.Bytes()), err
	}

	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return Value{}, err
	}

	switch kind {
	case String:
		return StringVal(s), nil
	case Bytes:
		b, err := base64.StdEncoding.DecodeString(s)
		return BytesVal(b), err
	case Time:
		t, err := time.Parse(time.RFC3339Nano, s)
		return TimeVal(t), err
	default:
		return Value{}, ErrTypeMismatch
	}
}

// schemaPath formats u as the name accepted by [Schema]: "schema" or
// "ns/schema".
func schemaPath(u URI) string {
	if u.ns == "" {
		return u.schema
	}
	return u.ns + "/" + u.schema
}

func invalidSchemaJSON(format string, args ...any) error {
	return &Error{
		Code:    CodeInvalidArgument,
		Message: fmt.Sprintf(format, args...),
		Err:     ErrInvalidArgument,
	}
}

var (
	_ json.Marshaler   = SchemaDef{}
	_ json.Unmarshaler = (*SchemaDef)(nil)
)
