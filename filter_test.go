package xdb

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestFilterParse(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string // canonical MarshalJSON output
	}{
		{
			name:  "empty object matches all",
			input: `{}`,
			want:  `{}`,
		},
		{
			name:  "shorthand string equality",
			input: `{"status":"published"}`,
			want:  `{"status":{"eq":"published"}}`,
		},
		{
			name:  "shorthand int equality",
			input: `{"views":100}`,
			want:  `{"views":{"eq":100}}`,
		},
		{
			name:  "shorthand float equality",
			input: `{"price":9.5}`,
			want:  `{"price":{"eq":9.5}}`,
		},
		{
			name:  "shorthand bool equality",
			input: `{"draft":false}`,
			want:  `{"draft":{"eq":false}}`,
		},
		{
			name:  "single operator",
			input: `{"views":{"gte":100}}`,
			want:  `{"views":{"gte":100}}`,
		},
		{
			name:  "multiple operators are ANDed in operator order",
			input: `{"views":{"lt":5000,"gte":100}}`,
			want:  `{"$and":[{"views":{"gte":100}},{"views":{"lt":5000}}]}`,
		},
		{
			name:  "sibling keys are ANDed in key order",
			input: `{"status":"published","author":"u-1"}`,
			want:  `{"$and":[{"author":{"eq":"u-1"}},{"status":{"eq":"published"}}]}`,
		},
		{
			name:  "eq and ne",
			input: `{"a":{"eq":"x"},"b":{"ne":"y"}}`,
			want:  `{"$and":[{"a":{"eq":"x"}},{"b":{"ne":"y"}}]}`,
		},
		{
			name:  "gt and lte",
			input: `{"a":{"gt":1,"lte":2.25}}`,
			want:  `{"$and":[{"a":{"gt":1}},{"a":{"lte":2.25}}]}`,
		},
		{
			name:  "exponent number is a float",
			input: `{"a":{"lt":1e3}}`,
			want:  `{"a":{"lt":1000}}`,
		},
		{
			name:  "in",
			input: `{"status":{"in":["published","review"]}}`,
			want:  `{"status":{"in":["published","review"]}}`,
		},
		{
			name:  "in with mixed scalars",
			input: `{"x":{"in":[1,"a",true,2.5]}}`,
			want:  `{"x":{"in":[1,"a",true,2.5]}}`,
		},
		{
			name:  "empty in",
			input: `{"x":{"in":[]}}`,
			want:  `{"x":{"in":[]}}`,
		},
		{
			name:  "string operators",
			input: `{"title":{"contains":"SQL","starts_with":"Go","ends_with":"!"}}`,
			want:  `{"$and":[{"title":{"contains":"SQL"}},{"title":{"ends_with":"!"}},{"title":{"starts_with":"Go"}}]}`,
		},
		{
			name:  "is_null",
			input: `{"deleted_at":{"is_null":true}}`,
			want:  `{"deleted_at":{"is_null":true}}`,
		},
		{
			name:  "or",
			input: `{"$or":[{"author":"u-1"},{"title":{"contains":"SQL"}}]}`,
			want:  `{"$or":[{"author":{"eq":"u-1"}},{"title":{"contains":"SQL"}}]}`,
		},
		{
			name:  "explicit and",
			input: `{"$and":[{"a":1},{"b":2}]}`,
			want:  `{"$and":[{"a":{"eq":1}},{"b":{"eq":2}}]}`,
		},
		{
			name:  "not",
			input: `{"$not":{"status":"draft"}}`,
			want:  `{"$not":{"status":{"eq":"draft"}}}`,
		},
		{
			name:  "empty and and or",
			input: `{"$and":[],"$or":[]}`,
			want:  `{"$and":[{"$and":[]},{"$or":[]}]}`,
		},
		{
			name: "design doc example",
			input: `{
				"status": {"in": ["published", "review"]},
				"views":  {"gte": 100, "lt": 5000},
				"$or": [
					{"author": "u-1"},
					{"title": {"contains": "SQL"}}
				]
			}`,
			want: `{"$and":[` +
				`{"$or":[{"author":{"eq":"u-1"}},{"title":{"contains":"SQL"}}]},` +
				`{"status":{"in":["published","review"]}},` +
				`{"$and":[{"views":{"gte":100}},{"views":{"lt":5000}}]}]}`,
		},
		{
			name:  "nested combinators",
			input: `{"$not":{"$or":[{"a":1},{"$and":[{"b":2},{"c":{"is_null":false}}]}]}}`,
			want:  `{"$not":{"$or":[{"a":{"eq":1}},{"$and":[{"b":{"eq":2}},{"c":{"is_null":false}}]}]}}`,
		},
		{
			name:  "dotted and system field names",
			input: `{"editor.tab_size":2,"_version":{"gt":1}}`,
			want:  `{"$and":[{"_version":{"gt":1}},{"editor.tab_size":{"eq":2}}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := ParseFilter([]byte(tt.input))
			if err != nil {
				t.Fatalf("ParseFilter() error = %v", err)
			}
			if f.Err() != nil {
				t.Fatalf("Err() = %v, want nil", f.Err())
			}

			got, err := f.MarshalJSON()
			if err != nil {
				t.Fatalf("MarshalJSON() error = %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("MarshalJSON() =\n%s\nwant\n%s", got, tt.want)
			}

			again, err := ParseFilter(got)
			if err != nil {
				t.Fatalf("ParseFilter(canonical) error = %v", err)
			}
			gotAgain, err := again.MarshalJSON()
			if err != nil {
				t.Fatalf("MarshalJSON(reparsed) error = %v", err)
			}
			if string(gotAgain) != tt.want {
				t.Fatalf("canonical form is not stable:\n%s\nwant\n%s", gotAgain, tt.want)
			}
		})
	}
}

func TestFilterParseStructure(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantFld  string
		wantOp   FilterOp
		wantVal  Value
		wantVals []Value
	}{
		{
			name:    "shorthand string",
			input:   `{"status":"published"}`,
			wantFld: "status",
			wantOp:  OpEq,
			wantVal: StringVal("published"),
		},
		{
			name:    "int operand",
			input:   `{"views":{"gte":100}}`,
			wantFld: "views",
			wantOp:  OpGte,
			wantVal: IntVal(100),
		},
		{
			name:    "large int stays int",
			input:   `{"id":{"eq":9007199254740993}}`,
			wantFld: "id",
			wantOp:  OpEq,
			wantVal: IntVal(9007199254740993),
		},
		{
			name:    "float operand",
			input:   `{"price":{"lt":9.99}}`,
			wantFld: "price",
			wantOp:  OpLt,
			wantVal: FloatVal(9.99),
		},
		{
			name:    "bool operand",
			input:   `{"draft":true}`,
			wantFld: "draft",
			wantOp:  OpEq,
			wantVal: BoolVal(true),
		},
		{
			name:    "is_null operand",
			input:   `{"deleted":{"is_null":false}}`,
			wantFld: "deleted",
			wantOp:  OpIsNull,
			wantVal: BoolVal(false),
		},
		{
			name:     "in operands",
			input:    `{"status":{"in":["a",1]}}`,
			wantFld:  "status",
			wantOp:   OpIn,
			wantVals: []Value{StringVal("a"), IntVal(1)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := ParseFilter([]byte(tt.input))
			if err != nil {
				t.Fatalf("ParseFilter() error = %v", err)
			}
			if f.Field() != tt.wantFld {
				t.Errorf("Field() = %q, want %q", f.Field(), tt.wantFld)
			}
			if f.Op() != tt.wantOp {
				t.Errorf("Op() = %q, want %q", f.Op(), tt.wantOp)
			}
			if f.Value() != tt.wantVal {
				t.Errorf("Value() = %+v, want %+v", f.Value(), tt.wantVal)
			}

			var vals []Value
			for v := range f.Values() {
				vals = append(vals, v)
			}
			if len(vals) != len(tt.wantVals) {
				t.Fatalf("Values() = %+v, want %+v", vals, tt.wantVals)
			}
			for i := range vals {
				if vals[i] != tt.wantVals[i] {
					t.Errorf("Values()[%d] = %+v, want %+v", i, vals[i], tt.wantVals[i])
				}
			}
		})
	}
}

func TestFilterParseErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{name: "malformed", input: `{"a":`},
		{name: "empty input", input: ``},
		{name: "trailing data", input: `{"a":1} {}`},
		{name: "array", input: `[{"a":1}]`},
		{name: "string", input: `"a"`},
		{name: "null", input: `null`},
		{name: "empty field name", input: `{"":1}`},
		{name: "unknown operator", input: `{"a":{"like":"x"}}`},
		{name: "uppercase operator", input: `{"a":{"EQ":"x"}}`},
		{name: "unknown combinator", input: `{"$nor":[{"a":1}]}`},
		{name: "and not an array", input: `{"$and":{"a":1}}`},
		{name: "or not an array", input: `{"$or":"a"}`},
		{name: "and with non-object term", input: `{"$and":[1]}`},
		{name: "or with invalid term", input: `{"$or":[{"a":{"bad":1}}]}`},
		{name: "not an object", input: `{"$not":[{"a":1}]}`},
		{name: "not with invalid term", input: `{"$not":{"a":{"bad":1}}}`},
		{name: "empty operator object", input: `{"a":{}}`},
		{name: "null shorthand", input: `{"a":null}`},
		{name: "array shorthand", input: `{"a":[1,2]}`},
		{name: "null operand", input: `{"a":{"eq":null}}`},
		{name: "object operand", input: `{"a":{"eq":{"b":1}}}`},
		{name: "array operand for gt", input: `{"a":{"gt":[1]}}`},
		{name: "in with scalar", input: `{"a":{"in":"x"}}`},
		{name: "in with null element", input: `{"a":{"in":["x",null]}}`},
		{name: "in with nested array", input: `{"a":{"in":[["x"]]}}`},
		{name: "contains with number", input: `{"a":{"contains":1}}`},
		{name: "starts_with with bool", input: `{"a":{"starts_with":true}}`},
		{name: "ends_with with null", input: `{"a":{"ends_with":null}}`},
		{name: "is_null with string", input: `{"a":{"is_null":"yes"}}`},
		{name: "number out of float range", input: `{"a":{"eq":1e400}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := ParseFilter([]byte(tt.input))
			if err == nil {
				got, _ := f.MarshalJSON()
				t.Fatalf("ParseFilter(%s) = %s, want error", tt.input, got)
			}
			if !errors.Is(err, ErrInvalidFilter) {
				t.Fatalf("ParseFilter(%s) error = %v, want ErrInvalidFilter", tt.input, err)
			}
		})
	}
}

func TestFilterMarshalJSON(t *testing.T) {
	ts := time.Date(2026, 12, 21, 10, 30, 0, 500, time.UTC)

	tests := []struct {
		name string
		f    Filter
		want string
	}{
		{
			name: "zero filter",
			f:    Filter{},
			want: `{}`,
		},
		{
			name: "contains",
			f:    Contains("title", "SQL"),
			want: `{"title":{"contains":"SQL"}}`,
		},
		{
			name: "starts_with",
			f:    StartsWith("title", "Go"),
			want: `{"title":{"starts_with":"Go"}}`,
		},
		{
			name: "ends_with",
			f:    EndsWith("title", "!"),
			want: `{"title":{"ends_with":"!"}}`,
		},
		{
			name: "is_null",
			f:    IsNull("deleted_at", true),
			want: `{"deleted_at":{"is_null":true}}`,
		},
		{
			name: "time operand",
			f:    Filter{field: "at", op: OpGt, val: TimeVal(ts)},
			want: `{"at":{"gt":"2026-12-21T10:30:00.0000005Z"}}`,
		},
		{
			name: "bytes operand",
			f:    Filter{field: "raw", op: OpEq, val: BytesVal([]byte("hi"))},
			want: `{"raw":{"eq":"aGk="}}`,
		},
		{
			name: "json operand",
			f:    Filter{field: "meta", op: OpEq, val: JSONVal(json.RawMessage(`{"a":1}`))},
			want: `{"meta":{"eq":{"a":1}}}`,
		},
		{
			name: "in operands",
			f:    Filter{field: "n", op: OpIn, vals: []Value{IntVal(1), FloatVal(2.5)}},
			want: `{"n":{"in":[1,2.5]}}`,
		},
		{
			name: "combinators",
			f: Or(
				And(Contains("a", "x"), IsNull("b", false)),
				Not(StartsWith("c", "y")),
			),
			want: `{"$or":[{"$and":[{"a":{"contains":"x"}},{"b":{"is_null":false}}]},{"$not":{"c":{"starts_with":"y"}}}]}`,
		},
		{
			name: "empty and",
			f:    And(),
			want: `{"$and":[]}`,
		},
		{
			name: "empty or",
			f:    Or(),
			want: `{"$or":[]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.f)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("Marshal() =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestFilterMarshalJSONErrors(t *testing.T) {
	errBad := errors.New("bad value")

	tests := []struct {
		name    string
		f       Filter
		wantErr error
	}{
		{
			name:    "own error",
			f:       Filter{field: "a", op: OpEq, err: errBad},
			wantErr: errBad,
		},
		{
			name:    "error inside and",
			f:       And(Contains("a", "x"), Filter{field: "b", op: OpEq, err: errBad}),
			wantErr: errBad,
		},
		{
			name:    "error inside or",
			f:       Or(Filter{field: "b", op: OpEq, err: errBad}),
			wantErr: errBad,
		},
		{
			name:    "error inside not",
			f:       Not(Filter{field: "b", op: OpEq, err: errBad}),
			wantErr: errBad,
		},
		{
			name:    "leaf without field",
			f:       Contains("", "x"),
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "unknown operator",
			f:       Filter{field: "a", op: FilterOp("like"), val: StringVal("x")},
			wantErr: ErrInvalidFilter,
		},
		{
			name:    "null operand",
			f:       Filter{field: "a", op: OpEq},
			wantErr: ErrInvalidFilter,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.f.MarshalJSON()
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("MarshalJSON() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestFilterErrPropagation(t *testing.T) {
	errBad := errors.New("bad value")
	bad := Filter{field: "a", op: OpEq, err: errBad}

	tests := []struct {
		name string
		f    Filter
	}{
		{name: "and", f: And(Contains("x", "y"), bad)},
		{name: "or", f: Or(bad)},
		{name: "not", f: Not(bad)},
		{name: "nested", f: Not(Or(And(bad)))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !errors.Is(tt.f.Err(), errBad) {
				t.Fatalf("Err() = %v, want %v", tt.f.Err(), errBad)
			}
			if tt.f.Match(Record{}) {
				t.Fatalf("Match() = true for a filter with an error")
			}
		})
	}
}

func TestFilterAccessors(t *testing.T) {
	a := Contains("a", "x")
	b := StartsWith("b", "y")
	c := EndsWith("c", "z")

	and := And(a, b, c)
	or := Or(a, b)
	not := Not(c)

	if got := collectFilters(and.AndTerms()); len(got) != 3 || got[2].Field() != "c" {
		t.Errorf("AndTerms() = %+v, want 3 terms ending with c", got)
	}
	if got := collectFilters(or.OrTerms()); len(got) != 2 || got[0].Field() != "a" {
		t.Errorf("OrTerms() = %+v, want 2 terms starting with a", got)
	}
	if got := collectFilters(a.AndTerms()); len(got) != 0 {
		t.Errorf("leaf AndTerms() = %+v, want none", got)
	}
	if got := collectFilters(a.OrTerms()); len(got) != 0 {
		t.Errorf("leaf OrTerms() = %+v, want none", got)
	}

	term, ok := not.NotTerm()
	if !ok || term.Field() != "c" {
		t.Errorf("NotTerm() = %+v, %v, want c, true", term, ok)
	}

	count := 0
	for range and.AndTerms() {
		count++
		break
	}
	if count != 1 {
		t.Errorf("AndTerms() early break yielded %d, want 1", count)
	}

	in := Filter{field: "n", op: OpIn, vals: []Value{IntVal(1), IntVal(2)}}
	count = 0
	for range in.Values() {
		count++
		break
	}
	if count != 1 {
		t.Errorf("Values() early break yielded %d, want 1", count)
	}
}

func TestFilterImmutable(t *testing.T) {
	terms := []Filter{Contains("a", "x"), Contains("b", "y")}
	and := And(terms...)
	or := Or(terms...)
	terms[0] = Contains("z", "z")

	if got := collectFilters(and.AndTerms()); got[0].Field() != "a" {
		t.Errorf("And() aliases its input: first term = %q", got[0].Field())
	}
	if got := collectFilters(or.OrTerms()); got[0].Field() != "a" {
		t.Errorf("Or() aliases its input: first term = %q", got[0].Field())
	}

	raw := []byte(`{"status":"published"}`)
	var opts ListOptions
	FilterJSON(raw).applyList(&opts)
	raw[2] = 'X'
	if string(opts.rawFilters[0]) != `{"status":"published"}` {
		t.Errorf("FilterJSON aliases its input: %s", opts.rawFilters[0])
	}
}

func TestFilterApplyList(t *testing.T) {
	var opts ListOptions

	Contains("a", "x").applyList(&opts)
	if opts.Filter == nil || opts.Filter.Field() != "a" {
		t.Fatalf("first filter = %+v, want leaf on a", opts.Filter)
	}

	StartsWith("b", "y").applyList(&opts)
	terms := collectFilters(opts.Filter.AndTerms())
	if len(terms) != 2 || terms[0].Field() != "a" || terms[1].Field() != "b" {
		t.Fatalf("combined filter terms = %+v, want [a b]", terms)
	}
}

func TestFilterMatch(t *testing.T) {
	updated := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	published := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)

	rec := Record{
		uri: URI{
			schema: "posts",
			id:     "p-1",
		},
		version: 3,
		updated: updated,
		attrs: map[string]Value{
			"status":    StringVal("published"),
			"title":     StringVal("Go and SQL!"),
			"views":     IntVal(150),
			"rating":    FloatVal(4.5),
			"draft":     BoolVal(false),
			"published": TimeVal(published),
			"raw":       BytesVal([]byte("hi")),
			"meta":      JSONVal(json.RawMessage(`{"a":1}`)),
			"cleared":   {},
		},
	}

	tests := []struct {
		name   string
		filter string
		want   bool
	}{
		{name: "empty matches", filter: `{}`, want: true},

		{name: "eq string hit", filter: `{"status":"published"}`, want: true},
		{name: "eq string miss", filter: `{"status":"draft"}`, want: false},
		{name: "eq int hit", filter: `{"views":150}`, want: true},
		{name: "eq int vs float operand", filter: `{"views":150.0}`, want: true},
		{name: "eq float vs int operand", filter: `{"rating":{"eq":4.5}}`, want: true},
		{name: "eq bool hit", filter: `{"draft":false}`, want: true},
		{name: "eq bool miss", filter: `{"draft":true}`, want: false},
		{name: "eq bytes as base64", filter: `{"raw":"aGk="}`, want: false},
		{name: "eq type mismatch", filter: `{"views":"150"}`, want: false},

		{name: "ne hit", filter: `{"status":{"ne":"draft"}}`, want: true},
		{name: "ne miss", filter: `{"status":{"ne":"published"}}`, want: false},
		{name: "ne type mismatch", filter: `{"views":{"ne":"x"}}`, want: true},

		{name: "gt hit", filter: `{"views":{"gt":100}}`, want: true},
		{name: "gt equal", filter: `{"views":{"gt":150}}`, want: false},
		{name: "gte equal", filter: `{"views":{"gte":150}}`, want: true},
		{name: "lt hit", filter: `{"views":{"lt":151}}`, want: true},
		{name: "lt miss", filter: `{"views":{"lt":150}}`, want: false},
		{name: "lte equal", filter: `{"views":{"lte":150}}`, want: true},
		{name: "range hit", filter: `{"views":{"gte":100,"lt":5000}}`, want: true},
		{name: "range miss", filter: `{"views":{"gte":200,"lt":5000}}`, want: false},
		{name: "float field int operand", filter: `{"rating":{"gt":4}}`, want: true},
		{name: "string ordering", filter: `{"status":{"gt":"draft"}}`, want: true},
		{name: "gt type mismatch", filter: `{"views":{"gt":"a"}}`, want: false},

		{name: "time gt", filter: `{"published":{"gt":"2026-01-01T00:00:00Z"}}`, want: true},
		{name: "time lt", filter: `{"published":{"lt":"2026-01-01T00:00:00Z"}}`, want: false},
		{name: "time eq", filter: `{"published":"2026-06-01T09:00:00Z"}`, want: true},
		{name: "time eq other zone", filter: `{"published":"2026-06-01T14:30:00+05:30"}`, want: true},
		{name: "time unparsable", filter: `{"published":{"gt":"yesterday"}}`, want: false},

		{name: "in hit", filter: `{"status":{"in":["review","published"]}}`, want: true},
		{name: "in miss", filter: `{"status":{"in":["review","draft"]}}`, want: false},
		{name: "in numeric", filter: `{"views":{"in":[1,150.0]}}`, want: true},
		{name: "in empty", filter: `{"status":{"in":[]}}`, want: false},

		{name: "contains hit", filter: `{"title":{"contains":"SQL"}}`, want: true},
		{name: "contains case-sensitive", filter: `{"title":{"contains":"sql"}}`, want: false},
		{name: "starts_with hit", filter: `{"title":{"starts_with":"Go "}}`, want: true},
		{name: "starts_with miss", filter: `{"title":{"starts_with":"go"}}`, want: false},
		{name: "ends_with hit", filter: `{"title":{"ends_with":"SQL!"}}`, want: true},
		{name: "ends_with miss", filter: `{"title":{"ends_with":"SQL"}}`, want: false},
		{name: "contains on int", filter: `{"views":{"contains":"1"}}`, want: false},

		{name: "is_null on missing", filter: `{"deleted_at":{"is_null":true}}`, want: true},
		{name: "is_null on explicit null", filter: `{"cleared":{"is_null":true}}`, want: true},
		{name: "is_null on present", filter: `{"status":{"is_null":true}}`, want: false},
		{name: "not null on present", filter: `{"status":{"is_null":false}}`, want: true},
		{name: "not null on missing", filter: `{"deleted_at":{"is_null":false}}`, want: false},

		{name: "missing eq", filter: `{"deleted_at":"x"}`, want: false},
		{name: "missing ne", filter: `{"deleted_at":{"ne":"x"}}`, want: false},
		{name: "null ne", filter: `{"cleared":{"ne":"x"}}`, want: false},
		{name: "missing in", filter: `{"deleted_at":{"in":["x"]}}`, want: false},
		{name: "not of missing eq", filter: `{"$not":{"deleted_at":"x"}}`, want: false},
		{name: "not of missing is_null", filter: `{"$not":{"deleted_at":{"is_null":true}}}`, want: false},

		{name: "not hit", filter: `{"$not":{"status":"draft"}}`, want: true},
		{name: "not miss", filter: `{"$not":{"status":"published"}}`, want: false},
		{name: "or first", filter: `{"$or":[{"status":"published"},{"views":1}]}`, want: true},
		{name: "or second", filter: `{"$or":[{"status":"draft"},{"views":150}]}`, want: true},
		{name: "or none", filter: `{"$or":[{"status":"draft"},{"views":1}]}`, want: false},
		{name: "or with unknown and true", filter: `{"$or":[{"deleted_at":"x"},{"views":150}]}`, want: true},
		{name: "not of or with unknown", filter: `{"$not":{"$or":[{"deleted_at":"x"},{"views":1}]}}`, want: false},
		{name: "not of and with false", filter: `{"$not":{"$and":[{"deleted_at":"x"},{"views":1}]}}`, want: true},
		{name: "and all", filter: `{"$and":[{"status":"published"},{"views":150}]}`, want: true},
		{name: "and one false", filter: `{"$and":[{"status":"published"},{"views":1}]}`, want: false},
		{name: "implicit and", filter: `{"status":"published","draft":false}`, want: true},
		{name: "implicit and miss", filter: `{"status":"published","draft":true}`, want: false},
		{name: "empty and", filter: `{"$and":[]}`, want: true},
		{name: "empty or", filter: `{"$or":[]}`, want: false},

		{name: "id system field", filter: `{"id":"p-1"}`, want: true},
		{name: "id system field miss", filter: `{"id":"p-2"}`, want: false},
		{name: "version system field", filter: `{"_version":{"gte":3}}`, want: true},
		{name: "updated system field", filter: `{"_updated":{"gt":"2026-11-30T00:00:00Z"}}`, want: true},

		{
			name: "design doc example",
			filter: `{
				"status": {"in": ["published", "review"]},
				"views":  {"gte": 100, "lt": 5000},
				"$or": [
					{"author": "u-1"},
					{"title": {"contains": "SQL"}}
				]
			}`,
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := ParseFilter([]byte(tt.filter))
			if err != nil {
				t.Fatalf("ParseFilter() error = %v", err)
			}
			if got := f.Match(rec); got != tt.want {
				t.Fatalf("Match(%s) = %v, want %v", tt.filter, got, tt.want)
			}
		})
	}
}

func TestFilterMatchConstructed(t *testing.T) {
	rec := Record{
		attrs: map[string]Value{
			"title":  StringVal("Go and SQL!"),
			"meta":   JSONVal(json.RawMessage(`{"a":1}`)),
			"raw":    BytesVal([]byte("hi")),
			"tagged": BoolVal(true),
		},
	}

	tests := []struct {
		name string
		f    Filter
		want bool
	}{
		{name: "zero filter", f: Filter{}, want: true},
		{name: "empty and", f: And(), want: true},
		{name: "empty or", f: Or(), want: false},
		{name: "contains", f: Contains("title", "and"), want: true},
		{name: "not contains", f: Not(Contains("title", "Rust")), want: true},
		{name: "json eq", f: Filter{field: "meta", op: OpEq, val: JSONVal(json.RawMessage(`{"a":1}`))}, want: true},
		{name: "bytes eq", f: Filter{field: "raw", op: OpEq, val: BytesVal([]byte("hi"))}, want: true},
		{name: "bool gt false", f: Filter{field: "tagged", op: OpGt, val: BoolVal(false)}, want: true},
		{name: "null operand", f: Filter{field: "title", op: OpEq}, want: false},
		{name: "unknown op", f: Filter{field: "title", op: FilterOp("like"), val: StringVal("Go")}, want: false},
		{name: "is_null without operand", f: Filter{field: "nope", op: OpIsNull}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.f.Match(rec); got != tt.want {
				t.Fatalf("Match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFilterConstructors(t *testing.T) {
	at := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		f    Filter
		want string
	}{
		{name: "eq", f: Eq("status", "published"), want: `{"status":{"eq":"published"}}`},
		{name: "ne", f: Ne("draft", true), want: `{"draft":{"ne":true}}`},
		{name: "gt", f: Gt("views", 100), want: `{"views":{"gt":100}}`},
		{name: "gte", f: Gte("rating", 4.5), want: `{"rating":{"gte":4.5}}`},
		{name: "lt", f: Lt("published", at), want: `{"published":{"lt":"2026-12-21T00:00:00Z"}}`},
		{name: "lte", f: Lte("views", int64(5000)), want: `{"views":{"lte":5000}}`},
		{name: "in", f: In("status", "published", "review"), want: `{"status":{"in":["published","review"]}}`},
		{name: "in values", f: In("n", IntVal(1), 2.5), want: `{"n":{"in":[1,2.5]}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.f.Err() != nil {
				t.Fatalf("Err() = %v", tt.f.Err())
			}
			got, err := tt.f.MarshalJSON()
			if err != nil {
				t.Fatalf("MarshalJSON() error = %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("MarshalJSON() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestFilterConstructorErrors(t *testing.T) {
	type unsupported struct{}

	tests := []struct {
		name string
		f    Filter
	}{
		{name: "eq", f: Eq("a", unsupported{})},
		{name: "gt", f: Gt("a", []string{"x"})},
		{name: "in", f: In("a", "x", unsupported{})},
		{name: "nested in and", f: And(Eq("b", 1), In("a", unsupported{}))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.f.Err() == nil {
				t.Fatalf("Err() = nil, want an error")
			}
			if _, err := tt.f.MarshalJSON(); err == nil {
				t.Fatalf("MarshalJSON() = nil error, want the constructor error")
			}
			if tt.f.Match(Record{}) {
				t.Fatalf("Match() = true for a filter with an error")
			}
		})
	}
}

func TestFilterMatchNewRecord(t *testing.T) {
	rec, err := NewRecord("xdb:///posts/p-1",
		Attr("status", "published"),
		Attr("views", 150),
		Attr("tags_count", uint8(3)),
	)
	if err != nil {
		t.Fatalf("NewRecord() error = %v", err)
	}

	tests := []struct {
		name string
		f    Filter
		want bool
	}{
		{name: "eq", f: Eq("status", "published"), want: true},
		{name: "in", f: In("status", "draft", "published"), want: true},
		{name: "range", f: And(Gte("views", 100), Lt("views", 5000.0)), want: true},
		{name: "uint attr", f: Eq("tags_count", 3), want: true},
		{name: "id", f: Eq("id", "p-1"), want: true},
		{name: "or miss", f: Or(Eq("status", "draft"), Gt("views", 1000)), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.f.Match(rec); got != tt.want {
				t.Fatalf("Match() = %v, want %v", got, tt.want)
			}
		})
	}
}

func collectFilters(seq func(func(Filter) bool)) []Filter {
	var out []Filter
	for f := range seq {
		out = append(out, f)
	}
	return out
}
