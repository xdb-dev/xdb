package xdb

import (
	"errors"
	"testing"
)

func TestURIParse(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		ns     string
		schema string
		id     string
		attr   string
		depth  int
		str    string
	}{
		{
			name:   "full default namespace record",
			raw:    "xdb:///posts/p-1",
			schema: "posts",
			id:     "p-1",
			depth:  3,
			str:    "xdb:///posts/p-1",
		},
		{
			name:   "full named namespace record",
			raw:    "xdb://billing/invoices/i-1",
			ns:     "billing",
			schema: "invoices",
			id:     "i-1",
			depth:  3,
			str:    "xdb://billing/invoices/i-1",
		},
		{
			name:   "full record with attr",
			raw:    "xdb://billing/invoices/i-1#total",
			ns:     "billing",
			schema: "invoices",
			id:     "i-1",
			attr:   "total",
			depth:  3,
			str:    "xdb://billing/invoices/i-1#total",
		},
		{
			name:   "full schema only",
			raw:    "xdb:///posts",
			schema: "posts",
			depth:  2,
			str:    "xdb:///posts",
		},
		{
			name:  "full namespace only",
			raw:   "xdb://billing",
			ns:    "billing",
			depth: 1,
			str:   "xdb://billing",
		},
		{
			name:   "full hierarchical id",
			raw:    "xdb:///files/a/b/c.txt",
			schema: "files",
			id:     "a/b/c.txt",
			depth:  3,
			str:    "xdb:///files/a/b/c.txt",
		},
		{
			name:   "shorthand record",
			raw:    "posts/p-1",
			schema: "posts",
			id:     "p-1",
			depth:  3,
			str:    "xdb:///posts/p-1",
		},
		{
			name:   "shorthand record with attr",
			raw:    "posts/p-1#title",
			schema: "posts",
			id:     "p-1",
			attr:   "title",
			depth:  3,
			str:    "xdb:///posts/p-1#title",
		},
		{
			name:   "shorthand schema",
			raw:    "posts",
			schema: "posts",
			depth:  2,
			str:    "xdb:///posts",
		},
		{
			name:   "shorthand schema with attr",
			raw:    "posts#title",
			schema: "posts",
			attr:   "title",
			depth:  2,
			str:    "xdb:///posts#title",
		},
		{
			name:   "shorthand hierarchical id",
			raw:    "files/2026/12/report",
			schema: "files",
			id:     "2026/12/report",
			depth:  3,
			str:    "xdb:///files/2026/12/report",
		},
		{
			name:   "dotted attr and allowed characters",
			raw:    "prefs/u_1.A-z#editor.tab_size",
			schema: "prefs",
			id:     "u_1.A-z",
			attr:   "editor.tab_size",
			depth:  3,
			str:    "xdb:///prefs/u_1.A-z#editor.tab_size",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := ParseURI(tt.raw)
			if err != nil {
				t.Fatalf("ParseURI(%q) error = %v", tt.raw, err)
			}

			assertURI(t, u, tt.ns, tt.schema, tt.id, tt.attr)

			if got := u.Depth(); got != tt.depth {
				t.Errorf("Depth() = %d, want %d", got, tt.depth)
			}
			if got := u.String(); got != tt.str {
				t.Errorf("String() = %q, want %q", got, tt.str)
			}

			again, err := ParseURI(u.String())
			if err != nil {
				t.Fatalf("ParseURI(String()) error = %v", err)
			}
			if again != u {
				t.Errorf("round trip = %#v, want %#v", again, u)
			}
		})
	}
}

func TestURIParseInvalid(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ""},
		{name: "scheme only", raw: "xdb://"},
		{name: "scheme and slash only", raw: "xdb:///"},
		{name: "other scheme", raw: "http://host/posts/p-1"},
		{name: "uppercase scheme", raw: "XDB:///posts/p-1"},
		{name: "empty schema after namespace", raw: "xdb://billing/"},
		{name: "empty id after schema", raw: "xdb:///posts/"},
		{name: "empty id segment", raw: "xdb:///posts/a//b"},
		{name: "trailing id slash", raw: "posts/a/b/"},
		{name: "leading slash shorthand", raw: "/posts/p-1"},
		{name: "empty attr", raw: "posts/p-1#"},
		{name: "attr without schema", raw: "xdb://billing#total"},
		{name: "attr only", raw: "#title"},
		{name: "double fragment", raw: "posts/p-1#a#b"},
		{name: "slash in attr", raw: "posts/p-1#a/b"},
		{name: "space in schema", raw: "my posts/p-1"},
		{name: "space in id", raw: "posts/p 1"},
		{name: "query string", raw: "posts/p-1?x=1"},
		{name: "colon in namespace", raw: "xdb://host:5432/posts"},
		{name: "unicode schema", raw: "pöst/p-1"},
		{name: "dot schema", raw: "./p-1"},
		{name: "dot dot id segment", raw: "posts/a/../b"},
		{name: "dot namespace", raw: "xdb://../posts"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseURI(tt.raw)
			assertInvalid(t, err, ErrInvalidURI)
		})
	}
}

func TestURINew(t *testing.T) {
	tests := []struct {
		name   string
		ns     string
		schema string
		id     string
		depth  int
		str    string
	}{
		{
			name:   "default namespace record",
			schema: "posts",
			id:     "p-1",
			depth:  3,
			str:    "xdb:///posts/p-1",
		},
		{
			name:   "named namespace record",
			ns:     "billing",
			schema: "invoices",
			id:     "i-1",
			depth:  3,
			str:    "xdb://billing/invoices/i-1",
		},
		{
			name:   "schema only",
			schema: "posts",
			depth:  2,
			str:    "xdb:///posts",
		},
		{
			name:  "namespace only",
			ns:    "billing",
			depth: 1,
			str:   "xdb://billing",
		},
		{
			name:   "hierarchical id",
			schema: "files",
			id:     "a/b",
			depth:  3,
			str:    "xdb:///files/a/b",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u, err := NewURI(tt.ns, tt.schema, tt.id)
			if err != nil {
				t.Fatalf("NewURI() error = %v", err)
			}

			assertURI(t, u, tt.ns, tt.schema, tt.id, "")

			if got := u.Depth(); got != tt.depth {
				t.Errorf("Depth() = %d, want %d", got, tt.depth)
			}
			if got := u.String(); got != tt.str {
				t.Errorf("String() = %q, want %q", got, tt.str)
			}
		})
	}
}

func TestURINewInvalid(t *testing.T) {
	tests := []struct {
		name   string
		ns     string
		schema string
		id     string
	}{
		{name: "all empty"},
		{name: "id without schema", id: "p-1"},
		{name: "id without schema in namespace", ns: "billing", id: "p-1"},
		{name: "slash in namespace", ns: "a/b", schema: "posts"},
		{name: "slash in schema", schema: "a/b", id: "p-1"},
		{name: "hash in id", schema: "posts", id: "p#1"},
		{name: "leading slash in id", schema: "posts", id: "/p-1"},
		{name: "space in namespace", ns: "my ns", schema: "posts"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewURI(tt.ns, tt.schema, tt.id)
			assertInvalid(t, err, ErrInvalidURI)
		})
	}
}

func TestURIWithAttr(t *testing.T) {
	base, err := ParseURI("xdb://billing/invoices/i-1")
	if err != nil {
		t.Fatalf("ParseURI() error = %v", err)
	}

	withTotal, err := base.WithAttr("total")
	if err != nil {
		t.Fatalf("WithAttr() error = %v", err)
	}

	assertURI(t, withTotal, "billing", "invoices", "i-1", "total")
	assertURI(t, base, "billing", "invoices", "i-1", "")

	if got := withTotal.String(); got != "xdb://billing/invoices/i-1#total" {
		t.Errorf("String() = %q", got)
	}

	replaced, err := withTotal.WithAttr("tax")
	if err != nil {
		t.Fatalf("WithAttr() error = %v", err)
	}
	assertURI(t, replaced, "billing", "invoices", "i-1", "tax")
	assertURI(t, withTotal, "billing", "invoices", "i-1", "total")

	if got := withTotal.RecordURI(); got != base {
		t.Errorf("RecordURI() = %#v, want %#v", got, base)
	}

	schemaURI := withTotal.SchemaURI()
	assertURI(t, schemaURI, "billing", "invoices", "", "")
}

func TestURIWithAttrInvalid(t *testing.T) {
	record, err := ParseURI("posts/p-1")
	if err != nil {
		t.Fatalf("ParseURI() error = %v", err)
	}

	nsOnly, err := ParseURI("xdb://billing")
	if err != nil {
		t.Fatalf("ParseURI() error = %v", err)
	}

	tests := []struct {
		name string
		uri  URI
		attr string
	}{
		{name: "empty attr", uri: record, attr: ""},
		{name: "slash in attr", uri: record, attr: "a/b"},
		{name: "hash in attr", uri: record, attr: "a#b"},
		{name: "space in attr", uri: record, attr: "a b"},
		{name: "namespace only uri", uri: nsOnly, attr: "total"},
		{name: "zero uri", uri: URI{}, attr: "total"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.uri.WithAttr(tt.attr)
			assertInvalid(t, err, ErrInvalidURI)
		})
	}
}

func TestURIZero(t *testing.T) {
	var u URI

	if got := u.Depth(); got != 0 {
		t.Errorf("Depth() = %d, want 0", got)
	}
	if got := u.String(); got != "" {
		t.Errorf("String() = %q, want empty", got)
	}
}

func TestURIComparable(t *testing.T) {
	full, err := ParseURI("xdb:///posts/p-1")
	if err != nil {
		t.Fatalf("ParseURI() error = %v", err)
	}

	short, err := ParseURI("posts/p-1")
	if err != nil {
		t.Fatalf("ParseURI() error = %v", err)
	}

	built, err := NewURI("", "posts", "p-1")
	if err != nil {
		t.Fatalf("NewURI() error = %v", err)
	}

	if full != short || short != built {
		t.Errorf("equal URIs differ: %#v %#v %#v", full, short, built)
	}

	seen := map[URI]bool{full: true}
	if !seen[built] {
		t.Error("URI does not work as a map key")
	}
}

func assertURI(t *testing.T, u URI, ns, schema, id, attr string) {
	t.Helper()

	if got := u.NS(); got != ns {
		t.Errorf("NS() = %q, want %q", got, ns)
	}
	if got := u.Schema(); got != schema {
		t.Errorf("Schema() = %q, want %q", got, schema)
	}
	if got := u.ID(); got != id {
		t.Errorf("ID() = %q, want %q", got, id)
	}
	if got := u.Attr(); got != attr {
		t.Errorf("Attr() = %q, want %q", got, attr)
	}
}

// assertInvalid checks that err matches sentinel and is an [Error] with
// [CodeInvalidArgument].
func assertInvalid(t *testing.T, err, sentinel error) {
	t.Helper()

	if err == nil {
		t.Fatalf("error = nil, want %v", sentinel)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("errors.Is(%v, %v) = false", err, sentinel)
	}

	var xerr *Error
	if !errors.As(err, &xerr) {
		t.Fatalf("errors.As(%v, *Error) = false", err)
	}
	if xerr.Code != CodeInvalidArgument {
		t.Errorf("Code = %q, want %q", xerr.Code, CodeInvalidArgument)
	}
}
