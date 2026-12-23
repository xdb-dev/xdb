package xdb

import "strings"

// scheme prefixes the full form of a [URI].
const scheme = "xdb://"

// URI is an immutable, comparable value identifying a namespace, schema,
// record, or attribute: xdb://[NS]/SCHEMA[/ID][#ATTR].
//
// An empty NS selects the store's default namespace ("main" in both SQLite and
// Postgres). Construct with [ParseURI] or [NewURI].
type URI struct {
	ns     string
	schema string
	id     string
	attr   string
}

// ParseURI parses a full URI (xdb://ns/schema/id#attr) or shorthand path
// (schema/id#attr) into an immutable [URI].
//
// The full form with an empty host (xdb:///posts/p-1) and the shorthand form
// (posts/p-1) both select the default namespace "". NS, Schema, and Attr allow
// only [a-zA-Z0-9._-]. ID also allows "/" between segments for hierarchical
// IDs (files/a/b). A component that is present must not be empty, ".", or
// "..". An attribute needs a schema. Errors match [ErrInvalidURI].
func ParseURI(raw string) (URI, error) {
	rest, attr, hasAttr := strings.Cut(raw, "#")

	ns := ""
	path := rest
	isFull := strings.HasPrefix(rest, scheme)

	if isFull {
		host, after, hasPath := strings.Cut(rest[len(scheme):], "/")
		if !hasPath && host == "" {
			return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: missing namespace and schema")
		}

		ns = host
		path = after

		if !hasPath {
			path = ""
		} else if path == "" {
			return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: empty schema")
		}
	} else if strings.Contains(rest, "://") {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: scheme must be %q", scheme)
	}

	schema, id, _ := strings.Cut(path, "/")
	hasID := strings.Contains(path, "/")

	if hasID && id == "" {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: empty id")
	}
	if !isFull && schema == "" {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: empty schema")
	}

	u, err := newURI(raw, ns, schema, id)
	if err != nil {
		return URI{}, err
	}

	if !hasAttr {
		return u, nil
	}

	return u.withAttr(raw, attr)
}

// NewURI constructs a validated [URI] from components.
// Trailing empty components are allowed (e.g. schema-only URI).
// Errors match [ErrInvalidURI].
func NewURI(ns, schema, id string) (URI, error) {
	return newURI("", ns, schema, id)
}

// newURI validates the components of a [URI]. raw labels the errors.
func newURI(raw, ns, schema, id string) (URI, error) {
	if raw == "" {
		raw = formatURI(ns, schema, id, "")
	}

	isEmpty := ns == "" && schema == ""
	if isEmpty {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: missing namespace and schema")
	}

	idWithoutSchema := id != "" && schema == ""
	if idWithoutSchema {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: id needs a schema")
	}

	if ns != "" && !validName(ns) {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: bad namespace %q", ns)
	}
	if schema != "" && !validName(schema) {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: bad schema %q", schema)
	}
	if id != "" && !validID(id) {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: bad id %q", id)
	}

	u := URI{
		ns:     ns,
		schema: schema,
		id:     id,
	}
	return u, nil
}

// NS returns the namespace component, or "" for the default namespace.
func (u URI) NS() string { return u.ns }

// Schema returns the schema component, or "" if absent.
func (u URI) Schema() string { return u.schema }

// ID returns the record ID component, or "" if absent.
func (u URI) ID() string { return u.id }

// Attr returns the attribute fragment, or "" if absent.
func (u URI) Attr() string { return u.attr }

// Depth returns 1 for namespace-only, 2 for schema, and 3 for record.
// Attr is orthogonal to depth.
func (u URI) Depth() int {
	switch {
	case u.id != "":
		return 3
	case u.schema != "":
		return 2
	case u.ns != "":
		return 1
	default:
		return 0
	}
}

// SchemaURI returns a new [URI] with ID and Attr cleared.
func (u URI) SchemaURI() URI {
	return URI{
		ns:     u.ns,
		schema: u.schema,
	}
}

// RecordURI returns a new [URI] with Attr cleared.
func (u URI) RecordURI() URI {
	return URI{
		ns:     u.ns,
		schema: u.schema,
		id:     u.id,
	}
}

// WithAttr returns a new [URI] with its attribute fragment set to attr.
// attr must be a valid name, and u must have a schema.
// Errors match [ErrInvalidURI].
func (u URI) WithAttr(attr string) (URI, error) {
	return u.withAttr(u.String(), attr)
}

// withAttr validates attr and sets it on a copy of u. raw labels the errors.
func (u URI) withAttr(raw, attr string) (URI, error) {
	if u.schema == "" {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: attribute needs a schema")
	}
	if !validName(attr) {
		return URI{}, invalidArg(ErrInvalidURI, raw, "invalid URI: bad attribute %q", attr)
	}

	u.attr = attr
	return u, nil
}

// String formats u as an xdb:// URI: xdb:///posts/p-1 in the default
// namespace and xdb://billing/invoices/i-1 in a named namespace.
// The zero [URI] formats as "".
func (u URI) String() string {
	return formatURI(u.ns, u.schema, u.id, u.attr)
}

func formatURI(ns, schema, id, attr string) string {
	if ns == "" && schema == "" {
		return ""
	}

	n := len(scheme) + len(ns)
	if schema != "" {
		n += 1 + len(schema)
	}
	if id != "" {
		n += 1 + len(id)
	}
	if attr != "" {
		n += 1 + len(attr)
	}

	var b strings.Builder
	b.Grow(n)
	b.WriteString(scheme)
	b.WriteString(ns)

	if schema != "" {
		b.WriteByte('/')
		b.WriteString(schema)
	}
	if id != "" {
		b.WriteByte('/')
		b.WriteString(id)
	}
	if attr != "" {
		b.WriteByte('#')
		b.WriteString(attr)
	}

	return b.String()
}

// validName reports whether s is a non-empty name of [a-zA-Z0-9._-] other
// than "." and "..". Namespaces, schemas, attributes, and edges are names.
func validName(s string) bool {
	isDotPath := s == "." || s == ".."
	if s == "" || isDotPath {
		return false
	}

	for i := range len(s) {
		if !nameChar(s[i]) {
			return false
		}
	}
	return true
}

// validID reports whether s is one or more valid names joined by "/".
func validID(s string) bool {
	for seg := range strings.SplitSeq(s, "/") {
		if !validName(seg) {
			return false
		}
	}
	return true
}

func nameChar(c byte) bool {
	isLower := c >= 'a' && c <= 'z'
	isUpper := c >= 'A' && c <= 'Z'
	isDigit := c >= '0' && c <= '9'
	isPunct := c == '.' || c == '_' || c == '-'

	return isLower || isUpper || isDigit || isPunct
}
