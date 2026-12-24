package drivertest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// testCursors covers keyset pagination with [xdb.After] and [xdb.Store.Scan]
// on strict and KV schemas.
func (h *harness) testCursors(t *testing.T) {
	e := h.open(t)
	e.define(t, kindsSchema(), looseSchema())
	e.putSparse(t)

	t.Run("StrictPages", func(t *testing.T) {
		orders := []xdb.OrderBy{
			nil,
			{"-id"},
			{"str"},
			{"-str"},
			{"num"},
			{"-num"},
			{"real"},
			{"-flag"},
			{"blob"},
			{"-at"},
			{"doc"},
			{"flag", "-num"},
			{"-flag", "str", "-real"},
			{"num", "-id"},
			{"-_updated"},
			{"_version", "num"},
		}
		e.checkPages(t, "xdb:///kinds", "r-05", orders)
	})

	t.Run("KVPages", func(t *testing.T) {
		orders := []xdb.OrderBy{
			nil,
			{"-id"},
			{"num"},
			{"-num"},
			{"flag", "-str"},
			{"mixed"},
			{"-mixed", "num"},
			{"_version", "num"},
		}
		e.checkPages(t, "xdb:///loose", "r-05", orders)
	})

	t.Run("Page", e.testCursorPage)
	t.Run("Rejects", e.testCursorRejects)
	t.Run("StableUnderWrites", e.testCursorWrites)
	t.Run("Scan", h.testScan)
	t.Run("ScanExpand", h.testScanExpand)
}

// looseSchema is a KV schema for records that mix kinds in one attribute.
func looseSchema() xdb.SchemaDef {
	return xdb.Schema("loose", xdb.ModeKV)
}

// putSparse writes 12 records to kinds and loose, with ties and nulls in every
// attribute.
func (e *env) putSparse(t *testing.T) {
	t.Helper()

	base := time.Date(2026, 3, 1, 12, 0, 0, 123456000, time.UTC)
	mixed := []any{1, 1.5, "one", true, 2}

	for i := range 12 {
		id := fmt.Sprintf("r-%02d", i)
		attrs := []xdb.AttrPair{xdb.Attr("num", i%5)}
		if i%3 != 0 {
			attrs = append(attrs, xdb.Attr("str", fmt.Sprintf("s%d", i%4)))
			attrs = append(attrs, xdb.Attr("flag", i%2 == 0))
		}
		if i%4 != 1 {
			attrs = append(attrs, xdb.Attr("real", float64(i%3)))
			attrs = append(attrs, xdb.Attr("at", base.Add(time.Duration(i%4)*time.Microsecond)))
		}
		if i%5 != 2 {
			attrs = append(attrs, xdb.Attr("blob", []byte{byte(i % 3), 0xff}))
			attrs = append(attrs, xdb.Attr("doc", json.RawMessage(fmt.Sprintf(`{ "n": %d }`, i%3))))
		}
		if i == 7 {
			attrs = attrs[1:]
		}
		e.put(t, recordURI("kinds", id), attrs...)

		attrs = append(attrs, xdb.Attr("mixed", mixed[i%len(mixed)]))
		e.put(t, recordURI("loose", id), attrs...)
	}
	e.patch(t, recordURI("kinds", "r-03"), xdb.Attr("num", 3))
	e.patch(t, recordURI("loose", "r-03"), xdb.Attr("num", 3))
}

// checkPages checks that cursor pages of several sizes join to the
// unpaginated list for each order. A filter leaves out the record skip of the
// 12 records at uri.
func (e *env) checkPages(t *testing.T, uri, skip string, orders []xdb.OrderBy) {
	filter := xdb.Ne("id", skip)

	for _, order := range orders {
		t.Run("order="+strings.Join(order, ","), func(t *testing.T) {
			want := recordIDs(e.list(t, uri, order, filter))
			requireEqual(t, len(want), 11, "List(%v) records", order)

			for _, limit := range []int{1, 2, 5} {
				var got []string
				after := ""
				for range len(want) + 1 {
					page := e.list(t, uri, order, filter, xdb.Limit(limit), xdb.After(after))
					requireEqual(t, page.Total(), len(want), "Total of a cursor page")
					got = append(got, recordIDs(page)...)
					after = page.NextCursor()
					if after == "" {
						break
					}
				}
				requireStrings(t, got, want, "IDs across pages of %d", limit)
			}
		})
	}
}

func (e *env) testCursorPage(t *testing.T) {
	for _, uri := range []string{"xdb:///kinds", "xdb:///loose"} {
		first := e.list(t, uri, xdb.Limit(4), xdb.Offset(2))
		requireTrue(t, first.HasMore(), "an offset page has more items")
		requireEqual(t, first.NextOffset(), 6, "NextOffset of an offset page")

		second := e.list(t, uri, xdb.Limit(6), xdb.After(first.NextCursor()))
		requireStrings(t, recordIDs(second), []string{"r-06", "r-07", "r-08", "r-09", "r-10", "r-11"}, "page after an offset page")
		requireEqual(t, second.NextCursor(), "", "NextCursor of an exactly full last page")
		requireTrue(t, !second.HasMore(), "the last page has no more items")

		full := e.list(t, uri)
		requireEqual(t, full.NextCursor(), "", "NextCursor without a limit")
	}
}

func (e *env) testCursorRejects(t *testing.T) {
	for _, uri := range []string{"xdb:///kinds", "xdb:///loose"} {
		cursor := e.list(t, uri, xdb.OrderBy{"num"}, xdb.Limit(1)).NextCursor()

		cases := []struct {
			name string
			opts []xdb.ListOption
		}{
			{"malformed", []xdb.ListOption{xdb.After("not a cursor")}},
			{"truncated", []xdb.ListOption{xdb.OrderBy{"num"}, xdb.After(cursor[:len(cursor)-4])}},
			{"other order", []xdb.ListOption{xdb.OrderBy{"-num"}, xdb.After(cursor)}},
			{"with offset", []xdb.ListOption{xdb.OrderBy{"num"}, xdb.After(cursor), xdb.Offset(1)}},
		}
		for _, tc := range cases {
			_, err := e.store.List(e.ctx, uri, tc.opts...)
			requireErrorIs(t, err, xdb.ErrInvalidArgument, "List(%s) %s", uri, tc.name)

			_, err = scanIDs(e.store.Scan(e.ctx, uri, tc.opts...))
			requireErrorIs(t, err, xdb.ErrInvalidArgument, "Scan(%s) %s", uri, tc.name)
		}
	}
}

// testCursorWrites checks that inserts and deletes before the cursor do not
// shift the next page, not even when the cursor record itself is gone.
func (e *env) testCursorWrites(t *testing.T) {
	for _, schema := range []string{"kinds", "loose"} {
		uri := "xdb:///" + schema
		first := e.list(t, uri, xdb.Limit(4))
		requireStrings(t, recordIDs(first), []string{"r-00", "r-01", "r-02", "r-03"}, "first page")

		e.put(t, recordURI(schema, "a-1"), xdb.Attr("num", 1))
		e.put(t, recordURI(schema, "r-035"), xdb.Attr("num", 1))
		err := e.store.DeleteMany(e.ctx, []string{
			recordURI(schema, "r-01"),
			recordURI(schema, "r-03"),
		})
		requireNoError(t, err, "DeleteMany")

		second := e.list(t, uri, xdb.Limit(3), xdb.After(first.NextCursor()))
		requireStrings(t, recordIDs(second), []string{"r-035", "r-04", "r-05"}, "second page")
	}
}

func (h *harness) testScan(t *testing.T) {
	const n = 600

	e := h.open(t)
	e.define(t, itemsSchema(), looseSchema())

	for _, schema := range []string{"items", "loose"} {
		recs := make([]xdb.Record, n)
		ids := make([]string, n)
		for i := range n {
			ids[i] = fmt.Sprintf("i-%04d", i)
			recs[i] = e.record(t, recordURI(schema, ids[i]),
				xdb.Attr("name", "item"),
				xdb.Attr("qty", i/7),
			)
		}
		_, err := e.store.PutMany(e.ctx, recs)
		requireNoError(t, err, "PutMany(%s)", schema)

		reversed := slices.Clone(ids)
		slices.Reverse(reversed)
		uri := "xdb:///" + schema

		cases := []struct {
			name string
			opts []xdb.ListOption
			want []string
		}{
			{"all", nil, ids},
			{"limit", []xdb.ListOption{xdb.Limit(300)}, ids[:300]},
			{"offset", []xdb.ListOption{xdb.Offset(10), xdb.Limit(300)}, ids[10:310]},
			{"order", []xdb.ListOption{xdb.OrderBy{"-qty", "-id"}}, reversed},
			{"filter", []xdb.ListOption{xdb.Gte("qty", 40)}, ids[280:]},
			{"none", []xdb.ListOption{xdb.Lt("qty", 0)}, nil},
		}
		for _, tc := range cases {
			t.Run(schema+"/"+tc.name, func(t *testing.T) {
				got, err := scanIDs(e.store.Scan(e.ctx, uri, tc.opts...))
				requireNoError(t, err, "Scan")
				requireStrings(t, got, tc.want, "Scan IDs")
			})
		}

		t.Run(schema+"/after", func(t *testing.T) {
			page := e.list(t, uri, xdb.Limit(100))
			got, err := scanIDs(e.store.Scan(e.ctx, uri, xdb.After(page.NextCursor())))
			requireNoError(t, err, "Scan(After)")
			requireStrings(t, got, ids[100:], "Scan(After) IDs")
		})

		e.testScanLoop(t, schema, n)
	}

	t.Run("missing_schema", func(t *testing.T) {
		_, err := scanIDs(e.store.Scan(e.ctx, "xdb:///nope"))
		requireErrorIs(t, err, xdb.ErrNotFound, "Scan(nope)")
	})

	t.Run("tx", func(t *testing.T) {
		e.requireTxDriver(t)
		err := e.store.Tx(e.ctx, "", func(tx *xdb.Tx) error {
			_, err := tx.Put(e.ctx, e.record(t, recordURI("items", "z-1"), xdb.Attr("name", "new")))
			if err != nil {
				return err
			}
			got, err := scanIDs(tx.Scan(e.ctx, "xdb:///items"))
			if err != nil {
				return err
			}
			requireEqual(t, len(got), n+1, "records in Tx.Scan")
			return nil
		})
		requireNoError(t, err, "Tx")
	})
}

// testScanLoop writes and cancels inside the loop of a scan over n records.
func (e *env) testScanLoop(t *testing.T, schema string, n int) {
	uri := "xdb:///" + schema

	t.Run(schema+"/write_while_scanning", func(t *testing.T) {
		count := 0
		for rec, err := range e.store.Scan(e.ctx, uri) {
			requireNoError(t, err, "Scan")
			if count%100 == 0 {
				e.patch(t, rec.URI().String(), xdb.Attr("name", "seen"))
			}
			count++
		}
		requireEqual(t, count, n, "records seen while writing")
	})

	t.Run(schema+"/cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(e.ctx)
		defer cancel()

		var gotErr error
		count := 0
		for _, err := range e.store.Scan(ctx, uri) {
			if err != nil {
				gotErr = err
				break
			}
			count++
			if count == 5 {
				cancel()
			}
		}
		requireErrorIs(t, gotErr, context.Canceled, "Scan after cancel")
		requireEqual(t, count, 5, "records before cancel")
	})
}

// testScanExpand orders by the edge that it expands, so the cursor must hold
// the stored ID and not the expanded record.
func (h *harness) testScanExpand(t *testing.T) {
	e := h.open(t)
	e.define(t, usersSchema(), tagsSchema(), postsSchema())
	for i := range 3 {
		id := fmt.Sprintf("%d", i)
		e.put(t, recordURI("users", "u-"+id), xdb.Attr("name", "user "+id))
		e.put(t, recordURI("posts", "p-"+id), xdb.Attr("title", "post"), xdb.Attr("author", "u-"+id))
	}

	opts := []xdb.ListOption{xdb.OrderBy{"-author"}, xdb.Expand{"author"}, xdb.Limit(1)}
	var got []string
	after := ""
	for range 4 {
		page := e.list(t, "xdb:///posts", append(opts, xdb.After(after))...)
		got = append(got, recordIDs(page)...)
		after = page.NextCursor()
		if after == "" {
			break
		}
	}
	requireStrings(t, got, []string{"p-2", "p-1", "p-0"}, "expanded pages")
}

func scanIDs(seq func(yield func(xdb.Record, error) bool)) ([]string, error) {
	ids := []string{}
	for rec, err := range seq {
		if err != nil {
			return ids, err
		}
		ids = append(ids, rec.URI().ID())
	}
	return ids, nil
}
