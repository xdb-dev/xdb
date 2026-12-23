package xdb

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"
)

type post struct {
	ID      string    `xdb:"_id"`
	Version int64     `xdb:"_version"`
	Updated time.Time `xdb:"_updated"`
	Title   string    `xdb:"title"`
	Status  string    `xdb:"status"`
	Views   int       `xdb:"views"`
	Author  string    `xdb:"author"`
	Skipped string    `xdb:"-"`
	hidden  string
}

type label string

type kinds struct {
	Str     string          `xdb:"str"`
	Named   label           `xdb:"named"`
	I       int             `xdb:"i"`
	I8      int8            `xdb:"i8"`
	I64     int64           `xdb:"i64"`
	U16     uint16          `xdb:"u16"`
	U64     uint64          `xdb:"u64"`
	F32     float32         `xdb:"f32"`
	F64     float64         `xdb:"f64"`
	B       bool            `xdb:"b"`
	Raw     []byte          `xdb:"raw"`
	T       time.Time       `xdb:"t"`
	Doc     json.RawMessage `xdb:"doc"`
	PStr    *string         `xdb:"p_str"`
	PInt    *int            `xdb:"p_int"`
	PTime   *time.Time      `xdb:"p_time"`
	NoTag   string
	Options string `xdb:"opts,omitempty"`
}

func kindsSchema() SchemaDef {
	return Schema("kinds", ModeKV)
}

func collectionDriver() *fakeDriver {
	d := testDriver()
	d.schemas[URI{schema: "kinds"}] = kindsSchema()
	return d
}

func ptr[T any](v T) *T { return &v }

func TestCollectionEncode(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)

	tests := []struct {
		name string
		in   kinds
		want map[string]Value
	}{
		{
			name: "every kind",
			in: kinds{
				Str:     "s",
				Named:   "n",
				I:       -1,
				I8:      8,
				I64:     64,
				U16:     16,
				U64:     math.MaxInt64,
				F32:     1.5,
				F64:     2.5,
				B:       true,
				Raw:     []byte{1, 2},
				T:       ts,
				Doc:     json.RawMessage(`{"a":1}`),
				PStr:    ptr("p"),
				PInt:    ptr(7),
				PTime:   ptr(ts),
				NoTag:   "x",
				Options: "o",
			},
			want: map[string]Value{
				"str":    StringVal("s"),
				"named":  StringVal("n"),
				"i":      IntVal(-1),
				"i8":     IntVal(8),
				"i64":    IntVal(64),
				"u16":    IntVal(16),
				"u64":    IntVal(math.MaxInt64),
				"f32":    FloatVal(1.5),
				"f64":    FloatVal(2.5),
				"b":      BoolVal(true),
				"raw":    BytesVal([]byte{1, 2}),
				"t":      TimeVal(ts),
				"doc":    JSONVal(json.RawMessage(`{"a":1}`)),
				"p_str":  StringVal("p"),
				"p_int":  IntVal(7),
				"p_time": TimeVal(ts),
				"NoTag":  StringVal("x"),
				"opts":   StringVal("o"),
			},
		},
		{
			name: "nil pointers and empty JSON are null",
			in:   kinds{},
			want: map[string]Value{
				"p_str":  {},
				"p_int":  {},
				"p_time": {},
				"doc":    {},
				"str":    StringVal(""),
				"i":      IntVal(0),
				"raw":    BytesVal(nil),
				"t":      TimeVal(time.Time{}),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := codecFor(reflect.TypeFor[kinds]())
			assertErrIs(t, err, nil)

			pairs, err := c.encode(reflect.ValueOf(tt.in))
			assertErrIs(t, err, nil)

			rec := mustRecord(t, "xdb:///kinds/k-1", pairs...)
			if rec.Len() != 18 {
				t.Fatalf("encoded %d attributes, want 18", rec.Len())
			}
			for name, want := range tt.want {
				assertAttr(t, rec, name, want)
			}
		})
	}
}

func TestCollectionEncodeErrors(t *testing.T) {
	type badJSON struct {
		Doc json.RawMessage `xdb:"doc"`
	}
	type bigUint struct {
		N uint64 `xdb:"n"`
	}

	tests := []struct {
		name string
		typ  reflect.Type
		val  any
	}{
		{"invalid JSON", reflect.TypeFor[badJSON](), badJSON{Doc: json.RawMessage(`{`)}},
		{"uint overflow", reflect.TypeFor[bigUint](), bigUint{N: math.MaxUint64}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := codecFor(tt.typ)
			assertErrIs(t, err, nil)

			_, err = c.encode(reflect.ValueOf(tt.val))
			assertErrIs(t, err, ErrInvalidArgument)
		})
	}
}

func TestCollectionCodecErrors(t *testing.T) {
	type withMap struct {
		M map[string]string `xdb:"m"`
	}
	type withStruct struct {
		Inner struct{ A int } `xdb:"inner"`
	}
	type withDoublePtr struct {
		P **string `xdb:"p"`
	}
	type dupNames struct {
		A string `xdb:"x"`
		B string `xdb:"x"`
	}
	type badVersion struct {
		V string `xdb:"_version"`
	}
	type badID struct {
		ID int `xdb:"_id"`
	}
	type badUpdated struct {
		U string `xdb:"_updated"`
	}
	type unknownMeta struct {
		X string `xdb:"_other"`
	}
	type badName struct {
		X string `xdb:"a b"`
	}

	tests := []struct {
		name string
		typ  reflect.Type
	}{
		{"not a struct", reflect.TypeFor[int]()},
		{"pointer to struct", reflect.TypeFor[*post]()},
		{"map field", reflect.TypeFor[withMap]()},
		{"struct field", reflect.TypeFor[withStruct]()},
		{"double pointer", reflect.TypeFor[withDoublePtr]()},
		{"duplicate names", reflect.TypeFor[dupNames]()},
		{"_version not an int", reflect.TypeFor[badVersion]()},
		{"_id not a string", reflect.TypeFor[badID]()},
		{"_updated not a time", reflect.TypeFor[badUpdated]()},
		{"unknown meta field", reflect.TypeFor[unknownMeta]()},
		{"invalid attribute name", reflect.TypeFor[badName]()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := codecFor(tt.typ)
			assertErrIs(t, err, ErrInvalidArgument)
			assertCode(t, err, CodeInvalidArgument)
		})
	}
}

func TestCollectionDecode(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	ctx := t.Context()
	d := collectionDriver()
	s := newTestStore(t, d)
	col := Collection[kinds](s, "xdb:///kinds")

	in := kinds{
		Str:   "s",
		Named: "n",
		I:     -1,
		I8:    -8,
		I64:   64,
		U16:   16,
		U64:   99,
		F32:   1.5,
		F64:   2.5,
		B:     true,
		Raw:   []byte{1, 2},
		T:     ts,
		Doc:   json.RawMessage(`{"a":1}`),
		PStr:  ptr("p"),
		PInt:  ptr(7),
		PTime: ptr(ts),
		NoTag: "x",
	}

	_, err := col.Put(ctx, "k-1", in)
	assertErrIs(t, err, nil)

	got, rec, err := col.Get(ctx, "k-1")
	assertErrIs(t, err, nil)
	if !reflect.DeepEqual(got, in) {
		t.Fatalf("Get() =\n%+v\nwant\n%+v", got, in)
	}
	if rec.URI().String() != "xdb:///kinds/k-1" {
		t.Fatalf("Record URI = %s", rec.URI())
	}

	_, err = col.Put(ctx, "k-2", kinds{})
	assertErrIs(t, err, nil)

	got, _, err = col.Get(ctx, "k-2")
	assertErrIs(t, err, nil)
	if got.PStr != nil || got.PInt != nil || got.PTime != nil || got.Doc != nil {
		t.Fatalf("null attributes decoded as %+v, want nil pointers and nil JSON", got)
	}
}

func TestCollectionDecodeErrors(t *testing.T) {
	tests := []struct {
		name  string
		attrs []AttrPair
	}{
		{"kind mismatch", []AttrPair{Attr("str", 1)}},
		{"int overflow", []AttrPair{Attr("i8", 300)}},
		{"negative into uint", []AttrPair{Attr("u16", -1)}},
		{"pointer kind mismatch", []AttrPair{Attr("p_int", "seven")}},
		{"time kind mismatch", []AttrPair{Attr("t", "yesterday")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := collectionDriver()
			seed(t, d, "xdb:///kinds/k-1", tt.attrs...)
			s := newTestStore(t, d)

			_, _, err := Collection[kinds](s, "xdb:///kinds").Get(t.Context(), "k-1")
			assertErrIs(t, err, ErrTypeMismatch)
		})
	}
}

func TestCollectionCRUD(t *testing.T) {
	ctx := t.Context()
	d := collectionDriver()
	s := newTestStore(t, d)
	posts := Collection[post](s, "xdb:///posts")

	rec, err := posts.Put(ctx, "p-1", post{
		ID:      "ignored",
		Version: 42,
		Title:   "First principles",
		Status:  "published",
		Views:   3,
		Author:  "u-1",
		Skipped: "never stored",
		hidden:  "never stored",
	})
	assertErrIs(t, err, nil)
	if rec.Version() != 1 {
		t.Fatalf("Put() version = %d, want 1", rec.Version())
	}
	for _, name := range []string{"_id", "_version", "_updated", "Skipped", "hidden"} {
		if _, ok := rec.Get(name); ok {
			t.Fatalf("Put() stored %q", name)
		}
	}

	got, rec, err := posts.Get(ctx, "p-1")
	assertErrIs(t, err, nil)
	want := post{
		ID:      "p-1",
		Version: 1,
		Updated: d.now,
		Title:   "First principles",
		Status:  "published",
		Views:   3,
		Author:  "u-1",
	}
	if got != want {
		t.Fatalf("Get() =\n%+v\nwant\n%+v", got, want)
	}
	if rec.Version() != 1 {
		t.Fatalf("Get() record version = %d", rec.Version())
	}

	rec, err = posts.Patch(ctx, "p-1", []AttrPair{Attr("views", 4)}, IfVersion(1))
	assertErrIs(t, err, nil)
	assertAttr(t, rec, "views", IntVal(4))
	assertAttr(t, rec, "title", StringVal("First principles"))

	_, err = posts.Patch(ctx, "p-1", []AttrPair{Attr("title", nil)})
	assertErrIs(t, err, ErrSchemaViolation)

	_, err = posts.Put(ctx, "p-2", post{Author: "u-1"})
	assertErrIs(t, err, nil)
	got, _, err = posts.Get(ctx, "p-2")
	assertErrIs(t, err, nil)
	if got.Status != "" {
		t.Fatalf("Status = %q: an empty string is a value, not an omitted field", got.Status)
	}

	assertErrIs(t, posts.Delete(ctx, "p-2"), nil)
	_, _, err = posts.Get(ctx, "p-2")
	assertErrIs(t, err, ErrNotFound)
}

func TestCollectionList(t *testing.T) {
	ctx := t.Context()
	d := collectionDriver()
	s := newTestStore(t, d)
	posts := Collection[post](s, "xdb:///posts")

	for _, p := range []post{
		{ID: "p-1", Title: "A", Status: "published", Views: 1, Author: "u-1"},
		{ID: "p-2", Title: "B", Status: "draft", Views: 2, Author: "u-1"},
		{ID: "p-3", Title: "C", Status: "published", Views: 3, Author: "u-2"},
	} {
		_, err := posts.Put(ctx, p.ID, p)
		assertErrIs(t, err, nil)
	}

	page, err := posts.List(ctx,
		Eq("status", "published"),
		FilterJSON(`{"views": {"gte": 2}}`),
	)
	assertErrIs(t, err, nil)
	if page.Len() != 1 || page.Total() != 1 {
		t.Fatalf("List() len, total = %d, %d, want 1, 1", page.Len(), page.Total())
	}
	for item := range page.All() {
		if item.Value().ID != "p-3" || item.Value().Title != "C" {
			t.Fatalf("item = %+v", item.Value())
		}
		if item.Record().URI().ID() != "p-3" || item.Record().Version() != 1 {
			t.Fatalf("item record = %v", item.Record().URI())
		}
	}

	page, err = posts.List(ctx, Limit(2))
	assertErrIs(t, err, nil)
	if page.Len() != 2 || page.Total() != 3 || page.NextOffset() != 2 {
		t.Fatalf("List(Limit(2)) = len %d, total %d, next %d", page.Len(), page.Total(), page.NextOffset())
	}

	_, err = posts.List(ctx, FilterJSON(`{`))
	assertErrIs(t, err, ErrInvalidFilter)
}

func TestCollectionURIErrors(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t, collectionDriver())

	tests := []struct {
		name      string
		schemaURI string
		id        string
	}{
		{"record URI as schema", "xdb:///posts/p-1", "p-2"},
		{"attr URI as schema", "xdb:///posts#title", "p-1"},
		{"malformed schema URI", "::", "p-1"},
		{"invalid id", "xdb:///posts", "p 1"},
		{"empty id", "xdb:///posts", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			posts := Collection[post](s, tt.schemaURI)

			_, _, err := posts.Get(ctx, tt.id)
			assertErrIs(t, err, ErrInvalidURI)
			_, err = posts.Put(ctx, tt.id, post{})
			assertErrIs(t, err, ErrInvalidURI)
			_, err = posts.Patch(ctx, tt.id, nil)
			assertErrIs(t, err, ErrInvalidURI)
			assertErrIs(t, posts.Delete(ctx, tt.id), ErrInvalidURI)
		})
	}

	_, err := Collection[post](s, "xdb:///posts/p-1").List(ctx)
	assertErrIs(t, err, ErrInvalidURI)

	_, err = Collection[int](s, "xdb:///posts").Put(ctx, "p-1", 1)
	assertErrIs(t, err, ErrInvalidArgument)
}

func TestCollectionInTx(t *testing.T) {
	ctx := t.Context()
	d := collectionDriver()
	s := newTestStore(t, txFake{d})

	err := s.Tx(ctx, "", func(tx *Tx) error {
		posts := Collection[post](tx, "xdb:///posts")
		_, err := posts.Put(ctx, "p-1", post{Title: "Hi", Author: "u-1"})
		return err
	})
	assertErrIs(t, err, nil)

	got, _, err := Collection[post](s, "xdb:///posts").Get(ctx, "p-1")
	assertErrIs(t, err, nil)
	if got.Title != "Hi" || got.Version != 1 {
		t.Fatalf("Get() = %+v, want title Hi at version 1", got)
	}

	err = s.Tx(ctx, "", func(tx *Tx) error {
		invoices := Collection[post](tx, "xdb://billing/invoices")
		_, _, err := invoices.Get(ctx, "i-1")
		return err
	})
	assertErrIs(t, err, ErrCrossNamespaceTx)
}

func TestCollectionNamedNamespace(t *testing.T) {
	type invoice struct {
		ID    string `xdb:"_id"`
		Total int64  `xdb:"total"`
	}

	ctx := t.Context()
	s := newTestStore(t, collectionDriver())
	invoices := Collection[invoice](s, "xdb://billing/invoices")

	rec, err := invoices.Put(ctx, "i-1", invoice{Total: 5})
	assertErrIs(t, err, nil)
	if rec.URI().String() != "xdb://billing/invoices/i-1" {
		t.Fatalf("URI = %s", rec.URI())
	}

	page, err := invoices.List(ctx)
	assertErrIs(t, err, nil)
	ids := []string{}
	for item := range page.All() {
		ids = append(ids, item.Value().ID)
	}
	if !slices.Equal(ids, []string{"i-1"}) {
		t.Fatalf("List() ids = %q", ids)
	}
}
