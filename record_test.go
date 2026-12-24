package xdb

import (
	"slices"
	"testing"
	"time"
)

func TestRecordNew(t *testing.T) {
	rec, err := NewRecord("xdb:///prefs/u-1",
		Attr("theme", "dark"),
		Attr("editor.tab_size", 2),
		Attr("editor.word_wrap", true),
		Attr("cleared", nil),
	)
	if err != nil {
		t.Fatalf("NewRecord() error = %v", err)
	}

	assertURI(t, rec.URI(), "", "prefs", "u-1", "")

	if got := rec.Version(); got != 0 {
		t.Errorf("Version() = %d, want 0", got)
	}
	if got := rec.Updated(); !got.IsZero() {
		t.Errorf("Updated() = %v, want zero", got)
	}
	if got := rec.Len(); got != 4 {
		t.Errorf("Len() = %d, want 4", got)
	}

	want := map[string]Value{
		"theme":            StringVal("dark"),
		"editor.tab_size":  IntVal(2),
		"editor.word_wrap": BoolVal(true),
		"cleared":          {},
	}
	for name, wantValue := range want {
		got, ok := rec.Get(name)
		if !ok {
			t.Errorf("Get(%q) missing", name)
			continue
		}
		if !got.Equal(wantValue) {
			t.Errorf("Get(%q) = %v, want %v", name, got, wantValue)
		}
	}

	if _, ok := rec.Get("missing"); ok {
		t.Error(`Get("missing") ok = true`)
	}
}

func TestRecordNewShorthandAndNoAttrs(t *testing.T) {
	rec, err := NewRecord("posts/p-1")
	if err != nil {
		t.Fatalf("NewRecord() error = %v", err)
	}

	assertURI(t, rec.URI(), "", "posts", "p-1", "")

	if got := rec.Len(); got != 0 {
		t.Errorf("Len() = %d, want 0", got)
	}

	count := 0
	for range rec.Attrs() {
		count++
	}
	if count != 0 {
		t.Errorf("Attrs() yielded %d items, want 0", count)
	}
}

func TestRecordNewInvalid(t *testing.T) {
	tests := []struct {
		name     string
		uri      string
		attrs    []AttrPair
		sentinel error
	}{
		{name: "bad uri", uri: "posts//p-1", sentinel: ErrInvalidURI},
		{name: "schema uri", uri: "xdb:///posts", sentinel: ErrInvalidURI},
		{name: "namespace uri", uri: "xdb://billing", sentinel: ErrInvalidURI},
		{name: "attr uri", uri: "posts/p-1#title", sentinel: ErrInvalidURI},
		{
			name:     "unsupported value",
			uri:      "posts/p-1",
			attrs:    []AttrPair{Attr("tags", []string{"a"})},
			sentinel: ErrInvalidArgument,
		},
		{
			name:     "empty attr name",
			uri:      "posts/p-1",
			attrs:    []AttrPair{Attr("", "x")},
			sentinel: ErrInvalidArgument,
		},
		{
			name:     "slash in attr name",
			uri:      "posts/p-1",
			attrs:    []AttrPair{Attr("a/b", "x")},
			sentinel: ErrInvalidArgument,
		},
		{
			name:     "duplicate attr name",
			uri:      "posts/p-1",
			attrs:    []AttrPair{Attr("a", "x"), Attr("a", "y")},
			sentinel: ErrInvalidArgument,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, err := NewRecord(tt.uri, tt.attrs...)
			assertInvalid(t, err, tt.sentinel)

			if rec.Len() != 0 || rec.URI() != (URI{}) {
				t.Errorf("NewRecord() = %#v, want zero Record on error", rec)
			}
		})
	}
}

func TestRecordAttrsSorted(t *testing.T) {
	rec, err := NewRecord("posts/p-1",
		Attr("zeta", 1),
		Attr("alpha", 2),
		Attr("mid.b", 3),
		Attr("mid.a", 4),
		Attr("Upper", 5),
	)
	if err != nil {
		t.Fatalf("NewRecord() error = %v", err)
	}

	want := []string{"Upper", "alpha", "mid.a", "mid.b", "zeta"}

	for range 20 {
		var names []string
		for name, value := range rec.Attrs() {
			got, _ := rec.Get(name)
			if !got.Equal(value) {
				t.Errorf("Attrs() value for %q = %v, want %v", name, value, got)
			}
			names = append(names, name)
		}
		if !slices.Equal(names, want) {
			t.Fatalf("Attrs() order = %v, want %v", names, want)
		}
	}

	var first []string
	for name := range rec.Attrs() {
		first = append(first, name)
		if len(first) == 2 {
			break
		}
	}
	if !slices.Equal(first, want[:2]) {
		t.Errorf("Attrs() with break = %v, want %v", first, want[:2])
	}
}

func TestRecordWith(t *testing.T) {
	updated := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	uri := mustURI(t, "posts/p-1")
	title := mustAttrValue(t, "title", StringVal("old"))

	base, err := NewRecordWithMeta(uri, 3, updated, title)
	if err != nil {
		t.Fatalf("NewRecordWithMeta() error = %v", err)
	}

	changed, err := base.With("title", "new")
	if err != nil {
		t.Fatalf("With() error = %v", err)
	}

	added, err := changed.With("status", "draft")
	if err != nil {
		t.Fatalf("With() error = %v", err)
	}

	assertAttr(t, base, "title", StringVal("old"))
	assertAttr(t, changed, "title", StringVal("new"))
	assertAttr(t, added, "title", StringVal("new"))
	assertAttr(t, added, "status", StringVal("draft"))

	if _, ok := changed.Get("status"); ok {
		t.Error("With() mutated an earlier record")
	}
	if base.Len() != 1 || changed.Len() != 1 || added.Len() != 2 {
		t.Errorf("Len() = %d, %d, %d, want 1, 1, 2", base.Len(), changed.Len(), added.Len())
	}

	if added.URI() != uri || added.Version() != 3 || !added.Updated().Equal(updated) {
		t.Errorf("With() lost metadata: %v %d %v", added.URI(), added.Version(), added.Updated())
	}
}

func TestRecordWithOnZeroRecord(t *testing.T) {
	var rec Record

	got, err := rec.With("a", 1)
	if err != nil {
		t.Fatalf("With() error = %v", err)
	}

	assertAttr(t, got, "a", IntVal(1))

	if rec.Len() != 0 {
		t.Errorf("With() mutated the zero Record")
	}
}

func TestRecordWithInvalid(t *testing.T) {
	rec, err := NewRecord("posts/p-1", Attr("a", 1))
	if err != nil {
		t.Fatalf("NewRecord() error = %v", err)
	}

	tests := []struct {
		name  string
		attr  string
		value any
	}{
		{name: "empty name", attr: "", value: 1},
		{name: "bad name", attr: "a b", value: 1},
		{name: "unsupported value", attr: "b", value: map[string]int{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := rec.With(tt.attr, tt.value)
			assertInvalid(t, err, ErrInvalidArgument)

			if rec.Len() != 1 {
				t.Errorf("With() mutated the receiver")
			}
		})
	}
}

func TestRecordWithMeta(t *testing.T) {
	rec, err := NewRecord("posts/p-1", Attr("a", 1))
	if err != nil {
		t.Fatalf("NewRecord() error = %v", err)
	}

	ist := time.FixedZone("IST", 5*3600+1800)
	ts := time.Date(2026, 12, 21, 16, 0, 0, 0, ist)

	stamped, err := rec.WithMeta(4, ts)
	if err != nil {
		t.Fatalf("WithMeta() error = %v", err)
	}

	if stamped.Version() != 4 {
		t.Errorf("Version() = %d, want 4", stamped.Version())
	}
	if got := stamped.Updated(); got != ts.UTC() {
		t.Errorf("Updated() = %v, want %v", got, ts.UTC())
	}
	if rec.Version() != 0 || !rec.Updated().IsZero() {
		t.Error("WithMeta() mutated the receiver")
	}

	assertAttr(t, stamped, "a", IntVal(1))

	_, err = rec.WithMeta(-1, ts)
	assertInvalid(t, err, ErrInvalidArgument)
}

func TestRecordNewWithMeta(t *testing.T) {
	uri := mustURI(t, "xdb://billing/invoices/i-1")
	ts := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	attrs := []AttrValue{
		mustAttrValue(t, "total", IntVal(100)),
		mustAttrValue(t, "currency", StringVal("INR")),
	}

	rec, err := NewRecordWithMeta(uri, 7, ts, attrs...)
	if err != nil {
		t.Fatalf("NewRecordWithMeta() error = %v", err)
	}

	attrs[0] = mustAttrValue(t, "total", IntVal(999))

	assertAttr(t, rec, "total", IntVal(100))
	assertAttr(t, rec, "currency", StringVal("INR"))

	if rec.URI() != uri || rec.Version() != 7 || rec.Updated() != ts {
		t.Errorf("metadata = %v %d %v", rec.URI(), rec.Version(), rec.Updated())
	}
}

func TestRecordNewWithMetaInvalid(t *testing.T) {
	ts := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	a := mustAttrValue(t, "a", IntVal(1))

	tests := []struct {
		name     string
		uri      URI
		version  int64
		attrs    []AttrValue
		sentinel error
	}{
		{name: "zero uri", uri: URI{}, sentinel: ErrInvalidURI},
		{name: "schema uri", uri: mustURI(t, "posts"), sentinel: ErrInvalidURI},
		{name: "attr uri", uri: mustURI(t, "posts/p-1#a"), sentinel: ErrInvalidURI},
		{name: "negative version", uri: mustURI(t, "posts/p-1"), version: -1, sentinel: ErrInvalidArgument},
		{name: "zero attr value", uri: mustURI(t, "posts/p-1"), attrs: []AttrValue{{}}, sentinel: ErrInvalidArgument},
		{name: "duplicate attr", uri: mustURI(t, "posts/p-1"), attrs: []AttrValue{a, a}, sentinel: ErrInvalidArgument},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewRecordWithMeta(tt.uri, tt.version, ts, tt.attrs...)
			assertInvalid(t, err, tt.sentinel)
		})
	}
}

func TestRecordConcurrentReads(t *testing.T) {
	rec, err := NewRecord("posts/p-1", Attr("a", 1), Attr("b", 2))
	if err != nil {
		t.Fatalf("NewRecord() error = %v", err)
	}

	done := make(chan struct{})
	for i := range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			for range 100 {
				for range rec.Attrs() {
				}
				_, _ = rec.Get("a")
				_, _ = rec.With("c", i)
			}
		}()
	}
	for range 8 {
		<-done
	}

	if rec.Len() != 2 {
		t.Errorf("Len() = %d, want 2", rec.Len())
	}
}

func TestAttrValueNew(t *testing.T) {
	av, err := NewAttrValue("editor.tab_size", IntVal(2))
	if err != nil {
		t.Fatalf("NewAttrValue() error = %v", err)
	}
	if av.Name() != "editor.tab_size" || !av.Value().Equal(IntVal(2)) {
		t.Errorf("NewAttrValue() = %q %v", av.Name(), av.Value())
	}

	for _, name := range []string{"", "a/b", "a#b", "a b"} {
		t.Run(name, func(t *testing.T) {
			_, err := NewAttrValue(name, IntVal(1))
			assertInvalid(t, err, ErrInvalidArgument)
		})
	}
}

func TestLinkNew(t *testing.T) {
	src := mustURI(t, "posts/p-1")
	dst := mustURI(t, "tags/go")
	ts := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	props := []AttrValue{
		mustAttrValue(t, "weight", FloatVal(0.5)),
		mustAttrValue(t, "by", StringVal("ravi")),
		mustAttrValue(t, "at", TimeVal(ts)),
	}

	link, err := NewLink(src, "tags", dst, ts, props...)
	if err != nil {
		t.Fatalf("NewLink() error = %v", err)
	}

	props[1] = mustAttrValue(t, "by", StringVal("mutated"))

	if link.Src() != src || link.Dst() != dst || link.Edge() != "tags" {
		t.Errorf("NewLink() = %v %q %v", link.Src(), link.Edge(), link.Dst())
	}
	if link.Updated() != ts {
		t.Errorf("Updated() = %v, want %v", link.Updated(), ts)
	}

	by, ok := link.Prop("by")
	if !ok || !by.Equal(StringVal("ravi")) {
		t.Errorf("Prop(by) = %v, %v", by, ok)
	}

	var names []string
	for name, value := range link.Props() {
		got, _ := link.Prop(name)
		if !got.Equal(value) {
			t.Errorf("Props() value for %q = %v, want %v", name, value, got)
		}
		names = append(names, name)
	}
	if want := []string{"at", "by", "weight"}; !slices.Equal(names, want) {
		t.Errorf("Props() order = %v, want %v", names, want)
	}

	if _, ok := link.Record(); ok {
		t.Error("Record() ok = true without hydration")
	}
}

func TestLinkWithRecord(t *testing.T) {
	src := mustURI(t, "posts/p-1")
	dst := mustURI(t, "tags/go")

	link, err := NewLink(src, "tags", dst, time.Time{})
	if err != nil {
		t.Fatalf("NewLink() error = %v", err)
	}

	tag, err := NewRecord("tags/go", Attr("label", "Go"))
	if err != nil {
		t.Fatalf("NewRecord() error = %v", err)
	}

	hydrated := link.WithRecord(tag)

	if _, ok := link.Record(); ok {
		t.Error("WithRecord() mutated the receiver")
	}

	got, ok := hydrated.Record()
	if !ok {
		t.Fatal("Record() ok = false after WithRecord")
	}
	assertAttr(t, got, "label", StringVal("Go"))

	count := 0
	for range hydrated.Props() {
		count++
	}
	if count != 0 {
		t.Errorf("Props() yielded %d items, want 0", count)
	}
}

func TestLinkNewInvalid(t *testing.T) {
	src := mustURI(t, "posts/p-1")
	dst := mustURI(t, "tags/go")
	p := mustAttrValue(t, "by", StringVal("x"))

	tests := []struct {
		name     string
		src      URI
		edge     string
		dst      URI
		props    []AttrValue
		sentinel error
	}{
		{name: "zero src", src: URI{}, edge: "tags", dst: dst, sentinel: ErrInvalidURI},
		{name: "schema dst", src: src, edge: "tags", dst: mustURI(t, "tags"), sentinel: ErrInvalidURI},
		{name: "attr src", src: mustURI(t, "posts/p-1#a"), edge: "tags", dst: dst, sentinel: ErrInvalidURI},
		{name: "empty edge", src: src, edge: "", dst: dst, sentinel: ErrInvalidArgument},
		{name: "bad edge", src: src, edge: "a/b", dst: dst, sentinel: ErrInvalidArgument},
		{name: "zero prop", src: src, edge: "tags", dst: dst, props: []AttrValue{{}}, sentinel: ErrInvalidArgument},
		{name: "duplicate prop", src: src, edge: "tags", dst: dst, props: []AttrValue{p, p}, sentinel: ErrInvalidArgument},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewLink(tt.src, tt.edge, tt.dst, time.Time{}, tt.props...)
			assertInvalid(t, err, tt.sentinel)
		})
	}
}

func TestWalkNodeNew(t *testing.T) {
	uri := mustURI(t, "tasks/t-2")

	node, err := NewWalkNode(uri, 2)
	if err != nil {
		t.Fatalf("NewWalkNode() error = %v", err)
	}
	if node.URI() != uri || node.Depth() != 2 {
		t.Errorf("NewWalkNode() = %v %d", node.URI(), node.Depth())
	}

	tests := []struct {
		name     string
		uri      URI
		depth    int
		sentinel error
	}{
		{name: "zero uri", uri: URI{}, depth: 1, sentinel: ErrInvalidURI},
		{name: "schema uri", uri: mustURI(t, "tasks"), depth: 1, sentinel: ErrInvalidURI},
		{name: "negative depth", uri: uri, depth: -1, sentinel: ErrInvalidArgument},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewWalkNode(tt.uri, tt.depth)
			assertInvalid(t, err, tt.sentinel)
		})
	}
}

func TestPageNew(t *testing.T) {
	items := []string{"a", "b", "c"}
	page := NewPage(items, 10, 3)

	items[0] = "mutated"

	if page.Len() != 3 || page.Total() != 10 || page.NextOffset() != 3 {
		t.Errorf("NewPage() = len %d total %d next %d", page.Len(), page.Total(), page.NextOffset())
	}

	got := slices.Collect(page.All())
	if want := []string{"a", "b", "c"}; !slices.Equal(got, want) {
		t.Errorf("All() = %v, want %v", got, want)
	}

	var first []string
	for item := range page.All() {
		first = append(first, item)
		break
	}
	if !slices.Equal(first, []string{"a"}) {
		t.Errorf("All() with break = %v", first)
	}
}

func TestPageCursor(t *testing.T) {
	tests := []struct {
		name string
		page Page[string]
		more bool
	}{
		{"last page", NewPage([]string{"a"}, 1, 0), false},
		{"offset only", NewPage([]string{"a"}, 2, 1), true},
		{"cursor", NewPageWithCursor([]string{"a"}, 2, 0, "c"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.page.HasMore() != tt.more {
				t.Errorf("HasMore() = %v, want %v", tt.page.HasMore(), tt.more)
			}
		})
	}

	if got := tests[2].page.NextCursor(); got != "c" {
		t.Errorf("NextCursor() = %q, want c", got)
	}
}

func TestPageZero(t *testing.T) {
	var page Page[Record]

	if page.Len() != 0 || page.Total() != 0 || page.NextOffset() != 0 {
		t.Errorf("zero Page = len %d total %d next %d", page.Len(), page.Total(), page.NextOffset())
	}

	count := 0
	for range page.All() {
		count++
	}
	if count != 0 {
		t.Errorf("All() yielded %d items, want 0", count)
	}
}

func mustURI(t *testing.T, raw string) URI {
	t.Helper()

	u, err := ParseURI(raw)
	if err != nil {
		t.Fatalf("ParseURI(%q) error = %v", raw, err)
	}
	return u
}

func mustAttrValue(t *testing.T, name string, v Value) AttrValue {
	t.Helper()

	av, err := NewAttrValue(name, v)
	if err != nil {
		t.Fatalf("NewAttrValue(%q) error = %v", name, err)
	}
	return av
}

func assertAttr(t *testing.T, rec Record, name string, want Value) {
	t.Helper()

	got, ok := rec.Get(name)
	if !ok {
		t.Errorf("Get(%q) missing", name)
		return
	}
	if !got.Equal(want) {
		t.Errorf("Get(%q) = %v, want %v", name, got, want)
	}
}
