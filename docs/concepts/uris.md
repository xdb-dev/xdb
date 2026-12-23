---
title: URIs
description: Immutable addresses for namespaces, schemas, records, and attributes.
package: github.com/xdb-dev/xdb
---

# URIs

An `xdb.URI` addresses a [namespace](namespaces.md), [schema](schemas.md), [record](records.md), or attribute using one grammar across Go and the CLI. `URI` is an immutable, comparable struct value.

## Syntax

XDB accepts both a full URI with the `xdb://` scheme and a shorthand path for the default namespace:

```
xdb://[NS]/SCHEMA[/ID][#ATTR]
SCHEMA[/ID][#ATTR]
```

| Component | Required | Rules |
| --------- | -------- | ----- |
| Scheme | In full form | Must be `xdb://` when a scheme is present |
| NS | No | `[a-zA-Z0-9._-]`, excluding `.` and `..`. Empty selects the default namespace |
| Schema | For depth 2 and 3 | `[a-zA-Z0-9._-]`, excluding `.` and `..` |
| ID | For records | One or more valid name segments joined by `/` |
| Attr | For attributes | `[a-zA-Z0-9._-]`, excluding `.` and `..`. Requires a schema |

An empty host in full form (`xdb:///posts/p-1`) and a shorthand path (`posts/p-1`) resolve to the exact same `URI` in the default namespace `""`.

## Resource Levels

Each additional path component narrows the addressed resource. `Depth()` returns `1` for a namespace, `2` for a schema, `3` for a record, and `0` for the zero `URI`. The `#attr` fragment is orthogonal to depth.

```mermaid
flowchart LR
  accTitle: URI hierarchy and depth levels
  accDescr: A namespace URI has depth 1, adding a schema gives depth 2, adding a record ID gives depth 3, and appending an attribute fragment selects one field at depth 3.
  NS["xdb://billing (depth 1)"] --> SC["xdb://billing/invoices (depth 2)"]
  SC --> REC["xdb://billing/invoices/inv-1 (depth 3)"]
  REC --> ATTR["xdb://billing/invoices/inv-1#total (depth 3 + attr)"]
```

Examples across the default namespace and a named namespace:

```text
xdb://billing                     # named namespace (depth 1)
xdb:///posts                      # schema in default namespace (depth 2)
posts                             # shorthand for xdb:///posts (depth 2)
xdb:///posts/p-1                  # record in default namespace (depth 3)
posts/p-1                         # shorthand for xdb:///posts/p-1 (depth 3)
files/docs/readme                 # hierarchical record ID "docs/readme" in schema "files"
posts/p-1#title                   # attribute "title" on record "posts/p-1"
```

## Parsing and Construction

Use `ParseURI` to parse a full URI or shorthand path, and `NewURI` to build a URI from validated components. Invalid inputs return an `*xdb.Error` that matches `xdb.ErrInvalidURI`.

```go
package main

import (
	"fmt"

	"github.com/xdb-dev/xdb"
)

func main() {
	// Shorthand and full forms produce identical URI values.
	a, _ := xdb.ParseURI("posts/p-1")
	b, _ := xdb.ParseURI("xdb:///posts/p-1")
	fmt.Println(a == b)     // true
	fmt.Println(a.String()) // xdb:///posts/p-1

	// Construct from components (ns, schema, id).
	inv, _ := xdb.NewURI("billing", "invoices", "inv-42")

	// Attach an attribute fragment to a copy of the URI.
	totalURI, _ := inv.WithAttr("total")
	fmt.Println(totalURI.String()) // xdb://billing/invoices/inv-42#total
}
```

## Component Access and Projections

`URI` methods return plain values and derive parent URIs without mutating the receiver:

```go
u, _ := xdb.ParseURI("xdb://billing/invoices/inv-42#total")

u.NS()        // "billing" ("" for the default namespace)
u.Schema()    // "invoices"
u.ID()        // "inv-42"
u.Attr()      // "total"
u.Depth()     // 3
u.SchemaURI() // xdb://billing/invoices (ID and Attr cleared)
u.RecordURI() // xdb://billing/invoices/inv-42 (Attr cleared)
```

Because `URI` is a plain value type with string fields, you can compare URIs with `==` and use `xdb.URI` directly as a Go map key.

## URIs in Store and CLI Calls

[Store](stores.md) methods take string URIs and validate the required shape before calling the driver:

- `Get`, `Delete`, `Link`, `Unlink`, `Neighbors`, `Backlinks`, and `Walk` require a record URI (depth 3, no attribute).
- `GetField` and `DeleteField` require an attribute URI (depth 3 with `#attr`).
- `List`, `GetSchema`, and `DeleteSchema` require a schema URI (depth 2, no attribute).
- `Watch` accepts an empty string (default namespace), a namespace URI, a schema URI, or a record URI.

In the CLI, commands accept the URI either as a positional argument or through `--uri`:

```bash
xdb get posts/p-1
xdb get posts/p-1#title
xdb ls xdb://billing/invoices
xdb rm posts/p-1#subtitle
```

## Related Concepts

- [Namespaces](namespaces.md): How the `NS` component maps to isolated databases

- [Schemas](schemas.md): How the `Schema` component maps to tables

- [Records](records.md): Reading and writing records and `#attr` fields

- [Errors](errors.md): `ErrInvalidURI` and structured error reporting
