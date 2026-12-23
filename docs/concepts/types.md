---
title: Types
description: Compact immutable 32-byte values, kinds, and SQL type mappings.
package: github.com/xdb-dev/xdb
---

# Types

Every attribute on a [record](records.md) and every property on an [edge](edges.md) holds an `xdb.Value`. A `Value` is a 32-byte immutable struct that stores its `xdb.Kind` and scalar payload inline with zero heap allocations.

## Value Kinds

`xdb.Kind` identifies the type of a `Value` or schema `FieldDef`:

| Kind Constant | Name | Go Type | SQLite (`STRICT`) | Postgres | JSON Wire Form |
| ------------- | ---- | ------- | ----------------- | -------- | -------------- |
| `xdb.KindNull` | `null` | `nil` / `xdb.Value{}` | `NULL` | `NULL` | `null` |
| `xdb.String` | `string` | `string` | `TEXT` | `TEXT` | JSON string |
| `xdb.Int` | `int` | `int64` | `INTEGER` | `BIGINT` | JSON integer |
| `xdb.Float` | `float` | `float64` | `REAL` | `DOUBLE PRECISION` | JSON number |
| `xdb.Bool` | `bool` | `bool` | `INTEGER` (`0` or `1`) | `BOOLEAN` | `true` or `false` |
| `xdb.Bytes` | `bytes` | `[]byte` | `BLOB` | `BYTEA` | Base64 string |
| `xdb.Time` | `time` | `time.Time` (UTC) | `TEXT` (fixed 9-digit RFC 3339) | `TIMESTAMPTZ` | RFC 3339 nano string |
| `xdb.JSON` | `json` | `json.RawMessage` | `TEXT` (`CHECK (json_valid(...))`) | `JSONB` | Raw JSON document |

Schema fields accept all non-null kinds (`String`, `Int`, `Float`, `Bool`, `Bytes`, `Time`, `JSON`). Structured arrays and nested objects use `xdb.JSON`.

```mermaid
flowchart LR
  accTitle: Value construction and storage encoding
  accDescr: Go values convert via typed constructors or ValueOf into an immutable 32-byte xdb.Value, which encodes into SQLite STRICT columns, Postgres native types, or JSON.
  GoVal["Go value"] --> Val["xdb.Value (32 bytes, immutable)"]
  Val --> SQLite["SQLite STRICT column"]
  Val --> PG["Postgres native column"]
  Val --> Wire["CLI / Watch JSON"]
```

## Constructing Values

Use the typed constructors when the static Go type is known:

```go
s := xdb.StringVal("hello")
n := xdb.IntVal(42)
f := xdb.FloatVal(3.14)
b := xdb.BoolVal(true)
raw := xdb.BytesVal([]byte{0xde, 0xad})
ts := xdb.TimeVal(time.Now())
doc := xdb.JSONVal(json.RawMessage(`{"tags":["go","sql"]}`))
nullVal := xdb.Value{} // KindNull
```

`BytesVal` and `JSONVal` copy the input slice into an immutable string on construction, so mutating the caller slice never mutates the `Value`. `TimeVal` normalizes the instant to UTC and stores full nanosecond precision inline.

`xdb.ValueOf(v any) (xdb.Value, error)` converts dynamic Go values without panicking:

- `nil` becomes the zero null `Value{}` (`KindNull`).
- `xdb.Value` passes through unchanged.
- All signed integers (`int`, `int8`, `int16`, `int32`, `int64`) and unsigned integers up to `math.MaxInt64` (`uint`, `uint8`, `uint16`, `uint32`, `uint64`) become `xdb.Int`.
- `float32` and `float64` become `xdb.Float`.
- `string`, `bool`, `[]byte`, `time.Time`, and valid `json.RawMessage` map to their corresponding kinds.

Unsupported types, unsigned integers above `math.MaxInt64`, and malformed `json.RawMessage` values return an error matching both `xdb.ErrInvalidArgument` and `xdb.ErrTypeMismatch`.

## Reading Values

Inspect the kind with `Kind()` and `IsNull()`, and extract the typed Go value with the `As*` methods:

```go
v, ok := rec.Get("views")
if ok && !v.IsNull() {
	count, _ := v.AsInt()
	fmt.Println(count)
}
```

Available accessors on `xdb.Value`:

```go
v.Kind()     // xdb.Kind
v.IsNull()   // bool
v.AsString() // (string, error)
v.AsInt()    // (int64, error)
v.AsFloat()  // (float64, error)
v.AsBool()   // (bool, error)
v.AsBytes()  // ([]byte, error), returns a fresh copy
v.AsTime()   // (time.Time, error), UTC instant
v.AsJSON()   // (json.RawMessage, error), returns a fresh copy
v.Equal(w)   // bool, true when Kind and stored data match
v.String()   // string, display formatting
```

Calling an `As*` accessor on a different kind, including `KindNull`, returns an error matching `xdb.ErrTypeMismatch`. `AsBytes` and `AsJSON` allocate a fresh slice on every call so callers cannot mutate internal storage.

## Precision and Equality Notes

- Equality: `v.Equal(other)` (and `v == other`) compares kind and exact representation. `Time` values compare as UTC instants. `Float` values compare by IEEE-754 bits, so `NaN` equals `NaN` and `0.0` differs from `-0.0`.
- SQLite timestamps: SQLite stores `Time` values in UTC using the fixed-width layout `2006-01-02T15:04:05.000000000Z` (years `0000` through `9999`), preserving full nanoseconds while ensuring lexicographical text order matches chronological order.
- Postgres timestamps: Postgres `TIMESTAMPTZ` has microsecond resolution. The Postgres driver truncates `Time` attributes and edge properties to microseconds on write so a stored record always equals the record read back.

## Related Concepts

- [Records](records.md): Constructing records with `Attr` and reading attributes with `Get`

- [Schemas](schemas.md): Declaring field kinds and default values

- [Filters](filters.md): Numeric and RFC 3339 time coercion during filtering

- [Ejectability](ejectability.md): How kinds map to SQLite and Postgres columns
