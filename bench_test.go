package xdb

import (
	"context"
	"testing"
	"time"
)

func BenchmarkURI(b *testing.B) {
	b.Run("ParseFull", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseURI("xdb://billing/invoices/inv-001#total"); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("ParseShorthand", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseURI("posts/p-1"); err != nil {
				b.Fatal(err)
			}
		}
	})

	u, _ := ParseURI("xdb://billing/invoices/inv-001#total")
	b.Run("String", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = u.String()
		}
	})
}

func BenchmarkRecord(b *testing.B) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	b.Run("NewRecord", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := NewRecord("xdb:///posts/p-1",
				Attr("title", "Plain tables"),
				Attr("status", "published"),
				Attr("views", 120),
				Attr("active", true),
				Attr("published_at", now),
			); err != nil {
				b.Fatal(err)
			}
		}
	})

	rec, _ := NewRecord("xdb:///posts/p-1",
		Attr("title", "Plain tables"),
		Attr("status", "published"),
		Attr("views", 120),
		Attr("active", true),
		Attr("published_at", now),
	)

	b.Run("Get", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			v, ok := rec.Get("views")
			if !ok {
				b.Fatal("missing views")
			}
			_, _ = v.AsInt()
		}
	})

	b.Run("With", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := rec.With("views", 121); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Attrs", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for k, v := range rec.Attrs() {
				_, _ = k, v
			}
		}
	})
}

func BenchmarkFilter(b *testing.B) {
	raw := []byte(`{"status":"published","views":{"gte":100},"$or":[{"title":{"icontains":"sql"}},{"author":"u-1"}]}`)

	b.Run("ParseFilter", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseFilter(raw); err != nil {
				b.Fatal(err)
			}
		}
	})

	f, err := ParseFilter(raw)
	if err != nil {
		b.Fatal(err)
	}
	rec, _ := NewRecord("xdb:///posts/p-1",
		Attr("title", "Plain SQL tables"),
		Attr("status", "published"),
		Attr("views", 250),
		Attr("author", "u-2"),
	)

	b.Run("Match", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !f.Match(rec) {
				b.Fatal("expected match")
			}
		}
	})

	b.Run("MarshalJSON", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := f.MarshalJSON(); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkSchema(b *testing.B) {
	raw := []byte(`{
		"name": "posts",
		"mode": "strict",
		"fields": {
			"title": {"type": "string", "required": true},
			"status": {"type": "string", "indexed": true, "default": "draft"},
			"views": {"type": "int"},
			"active": {"type": "bool"}
		},
		"edges": {
			"author": {"target": "users", "cardinality": "single", "required": true},
			"tags": {"target": "tags", "cardinality": "many"}
		}
	}`)

	b.Run("ParseSchemaJSON", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseSchemaJSON(raw); err != nil {
				b.Fatal(err)
			}
		}
	})

	cur, _ := ParseSchemaJSON(raw)
	want := Schema("posts",
		Field("title", String, Required),
		Field("status", String, Indexed, Default(StringVal("draft"))),
		Field("views", Int),
		Field("active", Bool),
		Field("summary", String),
		Edge("author", "users", Single, Required),
		Edge("tags", "tags"),
	)

	b.Run("DiffSchemas", func(b *testing.B) {
		current := []SchemaDef{cur}
		desired := []SchemaDef{want}
		b.ReportAllocs()
		for b.Loop() {
			changes := DiffSchemas(current, desired)
			if len(changes) == 0 {
				b.Fatal("expected changes")
			}
		}
	})
}

type benchPost struct {
	ID     string `xdb:"_id"`
	Title  string `xdb:"title"`
	Status string `xdb:"status"`
	Views  int64  `xdb:"views"`
	Active bool   `xdb:"active"`
}

func BenchmarkCollection(b *testing.B) {
	drv := newFakeDriver()
	st, err := Open(drv)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })

	ctx := context.Background()
	def := Schema("posts",
		Field("title", String, Required),
		Field("status", String),
		Field("views", Int),
		Field("active", Bool),
	)
	if err := st.Define(ctx, def); err != nil {
		b.Fatal(err)
	}

	posts := Collection[benchPost](st, "xdb:///posts")
	sample := benchPost{
		Title:  "Plain tables",
		Status: "published",
		Views:  120,
		Active: true,
	}

	b.Run("Put", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := posts.Put(ctx, "p-1", sample); err != nil {
				b.Fatal(err)
			}
		}
	})

	if _, err := posts.Put(ctx, "p-1", sample); err != nil {
		b.Fatal(err)
	}

	b.Run("Get", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, _, err := posts.Get(ctx, "p-1"); err != nil {
				b.Fatal(err)
			}
		}
	})
}
