---
title: Records
description: Immutable record values, copy-on-write updates, and generic struct collections.
package: github.com/xdb-dev/xdb
---

# Records

An `xdb.Record` is an immutable value that holds a record [URI](uris.md), stamped [version metadata](versioning.md), and named [typed attributes](types.md). Goroutines can pass and share a `Record` concurrently without locks or defensive copies.

```mermaid
flowchart LR
  accTitle: Record lifecycle across Go and Store
  accDescr: Callers construct an immutable Record with NewRecord or Collection, pass it to Store.Put or Store.Patch, and receive a new Record stamped with Version and Updated.
  Build["xdb.NewRecord / Collection[T]"] --> Write["Store.Put / Store.Patch"]
  Write --> Stamped["Stamped xdb.Record (Version, Updated)"]
  Stamped --> Read["rec.Get / rec.Attrs / rec.With"]
```

## Constructing Records

Build a record with `xdb.NewRecord` and `xdb.Attr`. `NewRecord` validates that the URI has depth 3 with no `#attr` fragment, rejects duplicate or invalid attribute names, and converts each attribute value with `xdb.ValueOf`:

```go
rec, _ := xdb.NewRecord("posts/p-1",
	xdb.Attr("title", "First Principles"),
	xdb.Attr("views", 10),
	xdb.Attr("published", true),
)
```

To derive a modified copy without mutating the original record, call `With`:

```go
updatedRec, _ := rec.With("views", 11)
// rec still has views = 10; updatedRec has views = 11.
```

## Reading Attributes and Metadata

```go
rec.URI()     // xdb.URI, e.g. xdb:///posts/p-1
rec.Version() // int64, 0 before saving, >= 1 when stored
rec.Updated() // time.Time, UTC write timestamp (zero before saving)
rec.Len()     // int, number of attributes on the record

if v, ok := rec.Get("title"); ok {
	title, _ := v.AsString()
	fmt.Println(title)
}

// Attrs yields attributes in deterministic ascending key order.
for name, val := range rec.Attrs() {
	fmt.Println(name, val.Kind(), val.String())
}
```

## Writing and Reading via Store or Tx

Both `*xdb.Store` and `*xdb.Tx` implement `xdb.Session`:

- `Put(ctx, rec, opts...) (Record, error)`: writes the full record, fills in omitted [schema](schemas.md) defaults, checks required fields and `Single` [edges](edges.md), and returns the newly stamped `Record`. Any attributes omitted from `Put` are cleared.
- `Patch(ctx, rec, opts...) (Record, error)`: updates only the attributes present on `rec` and returns the full stamped `Record`. Pass `xdb.Attr("subtitle", nil)` to unset an optional attribute. On a KV schema, `Patch` creates the record if it does not exist yet.
- `Get(ctx, uri, opts...) (Record, error)`: fetches one record by URI. Pass `xdb.Expand{"author"}` to hydrate named `Single` edges inline as `xdb.JSON` objects.
- `GetField(ctx, "posts/p-1#title") (Value, error)`: fetches one attribute value directly.
- `DeleteField(ctx, "posts/p-1#subtitle", opts...) error`: unsets one optional attribute.
- `Delete(ctx, "posts/p-1", opts...) error`: deletes the record and cleans up its same-namespace links.

In the CLI:

```bash
xdb put posts/p-1 --json '{"title":"First Principles","author":"u-1"}'
xdb patch posts/p-1 --json '{"views":11,"subtitle":null}'
xdb get posts/p-1 --expand author
xdb get posts/p-1#title
xdb rm posts/p-1#subtitle
xdb rm posts/p-1
```

## Typed Struct Collections

For compile-time typed CRUD without a separate struct codec package, bind a Go struct to a schema URI with `xdb.Collection[T](session, schemaURI)`. `Collection` accepts any `xdb.Session`, so the same handle pattern works on `*xdb.Store` and `*xdb.Tx`.

```go
type Post struct {
	ID      string    `xdb:"_id"`
	Version int64     `xdb:"_version"`
	Updated time.Time `xdb:"_updated"`
	Title   string    `xdb:"title"`
	Views   int64     `xdb:"views"`
	Summary *string   `xdb:"summary"`
	Draft   bool      `xdb:"-"` // skipped
}

posts := xdb.Collection[Post](store, "posts")

// Write a struct at ID "p-1".
_, _ = posts.Put(ctx, "p-1", Post{
	Title: "First Principles",
	Views: 10,
})

// Read the decoded struct alongside its stamped Record.
post, rec, _ := posts.Get(ctx, "p-1")
fmt.Println(post.Title, rec.Version())

// Patch specific fields without rewriting the whole struct.
_, _ = posts.Patch(ctx, "p-1", []xdb.AttrPair{
	xdb.Attr("views", 12),
}, xdb.IfVersion(rec.Version()))

// List returns Page[Item[Post]], pairing each decoded struct with its Record.
page, _ := posts.List(ctx, xdb.Gte("views", 10), xdb.OrderBy{"-views"})

// Scan streams every Item[Post] page by page.
for item, err := range posts.Scan(ctx) {
	if err != nil {
		break
	}
	fmt.Println(item.Value().Title)
}
for item := range page.All() {
	fmt.Println(item.Value().ID, item.Value().Title, item.Record().Version())
}
```

Struct mapping rules:

- Exported fields map by their `xdb:"name"` tag, falling back to the Go field name. `xdb:"-"` skips the field.
- Supported field types are `string`, signed and unsigned integers, `float32`, `float64`, `bool`, `[]byte`, `time.Time`, `json.RawMessage`, and pointers to any of these.
- A `nil` pointer or empty `json.RawMessage` encodes as a null `Value`. A missing or null attribute decodes as the zero value.
- Fields tagged `xdb:"_id"` (`string`), `xdb:"_version"` (`int64`), and `xdb:"_updated"` (`time.Time`) receive the record ID, version, and update timestamp on reads and are ignored on writes. On a [log](logs.md), the tags are `xdb:"seq"` (`int64`) and `xdb:"_ts"` (`time.Time`).

## Related Concepts

- [Types](types.md): `Value` kinds and `As*` accessors

- [Schemas](schemas.md): Strict and KV validation rules applied on `Put` and `Patch`

- [Versioning](versioning.md): Stamped metadata and `xdb.IfVersion`

- [Stores](stores.md): `Session`, pagination, and transactions
