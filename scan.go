package xdb

import (
	"context"
	"iter"
)

// scanChunk is the page size of [Store.Scan].
const scanChunk = 256

// Scan iterates over the records under a schema URI and fetches them lazily in
// pages, so a large schema never loads into memory at once. It takes the
// options of [Store.List], with two differences: [Limit] caps the total number
// of records, and no page counts the matching records.
//
// Scan seeks each page after the last record of the previous one, so a write
// between two pages never shifts, repeats, or skips an unchanged record. It is
// not a snapshot: it can return a record that changed during the scan, and a
// record whose [OrderBy] value moves can appear twice or not at all.
//
// The iterator yields one error and stops when a page fails or ctx ends.
func (s *Store) Scan(ctx context.Context, uri string, opts ...ListOption) iter.Seq2[Record, error] {
	return s.ops().scan(ctx, uri, opts)
}

// Scan iterates over records inside the transaction. See [Store.Scan].
func (t *Tx) Scan(ctx context.Context, uri string, opts ...ListOption) iter.Seq2[Record, error] {
	return t.ops().scan(ctx, uri, opts)
}

// Scan iterates over the records matching opts and decodes each one into T.
// A record that does not decode ends the scan with an error. See [Store.Scan].
func (c *TypedCollection[T]) Scan(ctx context.Context, opts ...ListOption) iter.Seq2[Item[T], error] {
	return func(yield func(Item[T], error) bool) {
		codec, err := codecOf[T]()
		if err != nil {
			yield(Item[T]{}, err)
			return
		}

		for rec, err := range c.session.Scan(ctx, c.schemaURI, opts...) {
			if err != nil {
				yield(Item[T]{}, err)
				return
			}

			v, err := decodeAs[T](codec, rec)
			if err != nil {
				yield(Item[T]{}, err)
				return
			}

			item := Item[T]{
				val: v,
				rec: rec,
			}
			if !yield(item, nil) {
				return
			}
		}
	}
}

func (o ops) scan(ctx context.Context, uri string, opts []ListOption) iter.Seq2[Record, error] {
	return func(yield func(Record, error) bool) {
		u, lo, err := o.listRequest(uri, opts)
		if err != nil {
			yield(Record{}, err)
			return
		}

		capped := lo.Limit > 0
		remaining := lo.Limit
		lo.SkipTotal = true

		for {
			lo.Limit = scanChunk
			if capped {
				lo.Limit = min(scanChunk, remaining)
			}

			page, err := o.drv.ListRecords(ctx, u, lo)
			if err != nil {
				yield(Record{}, err)
				return
			}

			for rec := range page.All() {
				if err := ctx.Err(); err != nil {
					yield(Record{}, err)
					return
				}
				if !yield(rec, nil) {
					return
				}
			}

			remaining -= page.Len()
			done := capped && remaining <= 0
			if done || !lo.advance(page) {
				return
			}
		}
	}
}

// advance moves l to the page after page, and reports false when there is
// none. A driver without cursors continues by offset.
func (l *ListOptions) advance(page Page[Record]) bool {
	if page.NextCursor() != "" {
		l.After = page.NextCursor()
		l.Offset = 0
		return true
	}

	if page.NextOffset() <= l.Offset {
		return false
	}
	l.Offset = page.NextOffset()
	return true
}
