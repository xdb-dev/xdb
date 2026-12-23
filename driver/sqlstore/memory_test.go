package sqlstore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

func TestCompareValues(t *testing.T) {
	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)

	tests := []struct {
		name string
		a, b xdb.Value
		want int
	}{
		{name: "int < float", a: xdb.IntVal(1), b: xdb.FloatVal(1.5), want: -1},
		{name: "float == int", a: xdb.FloatVal(2), b: xdb.IntVal(2), want: 0},
		{name: "strings", a: xdb.StringVal("b"), b: xdb.StringVal("a"), want: 1},
		{name: "bools", a: xdb.BoolVal(false), b: xdb.BoolVal(true), want: -1},
		{name: "times", a: xdb.TimeVal(late), b: xdb.TimeVal(early), want: 1},
		{name: "bytes", a: xdb.BytesVal([]byte{1}), b: xdb.BytesVal([]byte{2}), want: -1},
		{name: "kinds", a: xdb.StringVal("z"), b: xdb.BoolVal(true), want: -1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := compareValues(tc.a, tc.b); got != tc.want {
				t.Errorf("compareValues = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestFilterSortPage(t *testing.T) {
	mk := func(id string, version int64, attrs ...xdb.AttrPair) xdb.Record {
		rec := mustRecord(t, "notes/"+id, attrs...)
		rec, err := rec.WithMeta(version, fixedNow.Add(time.Duration(version)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	recs := []xdb.Record{
		mk("c", 1, xdb.Attr("rank", 2)),
		mk("a", 3),
		mk("b", 2, xdb.Attr("rank", 1)),
	}
	ids := func(p xdb.Page[xdb.Record]) string {
		var out []string
		for r := range p.All() {
			out = append(out, r.URI().ID())
		}
		return strings.Join(out, ",")
	}
	self := func(r xdb.Record) xdb.Record { return r }

	tests := []struct {
		name    string
		opts    xdb.ListOptions
		want    string
		wantErr error
	}{
		{name: "uri order", want: "a,b,c"},
		{name: "missing first", opts: xdb.ListOptions{OrderBy: []string{"rank"}}, want: "a,b,c"},
		{name: "descending", opts: xdb.ListOptions{OrderBy: []string{"-rank"}}, want: "c,b,a"},
		{name: "system version", opts: xdb.ListOptions{OrderBy: []string{"-_version"}}, want: "a,b,c"},
		{name: "system updated", opts: xdb.ListOptions{OrderBy: []string{"_updated"}}, want: "c,b,a"},
		{name: "system id", opts: xdb.ListOptions{OrderBy: []string{"-id"}}, want: "c,b,a"},
		{name: "offset and limit", opts: xdb.ListOptions{Offset: 1, Limit: 1}, want: "b"},
		{name: "offset past end", opts: xdb.ListOptions{Offset: 9}, want: ""},
		{name: "bad order", opts: xdb.ListOptions{OrderBy: []string{"a b"}}, wantErr: xdb.ErrInvalidArgument},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			page, err := filterSortPage(recs, self, tc.opts)
			if tc.wantErr != nil {
				assertErrorIs(t, err, tc.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("filterSortPage: %v", err)
			}
			if got := ids(page); got != tc.want {
				t.Errorf("ids = %q, want %q", got, tc.want)
			}
			if page.Total() != 3 {
				t.Errorf("total = %d", page.Total())
			}
		})
	}

	bad := xdb.Eq("x", struct{}{})
	_, err := filterSortPage(recs, self, xdb.ListOptions{Filter: &bad})
	assertErrorIs(t, err, xdb.ErrInvalidFilter)
}

func TestNextOffset(t *testing.T) {
	tests := []struct{ offset, n, total, want int }{
		{offset: 0, n: 2, total: 5, want: 2},
		{offset: 3, n: 2, total: 5, want: 0},
		{offset: 0, n: 0, total: 5, want: 0},
		{offset: -1, n: 1, total: 5, want: 1},
	}
	for _, tc := range tests {
		if got := nextOffset(tc.offset, tc.n, tc.total); got != tc.want {
			t.Errorf("nextOffset(%d, %d, %d) = %d, want %d", tc.offset, tc.n, tc.total, got, tc.want)
		}
	}
}

func TestDelegation(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")

	names, err := env.store.ListNamespaces(ctx)
	if err != nil || strings.Join(names, ",") != ",billing" {
		t.Errorf("ListNamespaces = %q, %v", names, err)
	}

	for _, err := range env.store.Watch(ctx, mustURI(t, "posts"), xdb.WatchOptions{}) {
		assertErrorIs(t, err, xdb.ErrNotImplemented)
	}
}

func TestTxRunsCRUDAndEdgesAtomically(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	graphSchemas(t, env.db)
	env.db.on("INSERT INTO posts (", returning(1, tsText))

	err := env.store.Tx(ctx, "", func(tx xdb.Driver) error {
		rec := mustRecord(t, "posts/p-2", xdb.Attr("title", "Hi"), xdb.Attr("author", "u-1"))
		if _, err := tx.PutRecord(ctx, rec, xdb.WriteOptions{}); err != nil {
			return err
		}
		return tx.Link(ctx, mustURI(t, "posts/p-2"), "tags", mustURI(t, "tags/go"), nil)
	})
	if err != nil {
		t.Fatalf("Tx: %v", err)
	}

	writes := env.db.writes()
	var kinds []string
	for _, w := range writes {
		kinds = append(kinds, strings.SplitN(w, " (", 2)[0])
	}
	want := []string{
		"BEGIN",
		"INSERT INTO posts",
		"INSERT INTO _xdb_events",
		"INSERT INTO posts_edges",
		"INSERT INTO _xdb_events",
		"COMMIT",
	}
	assertLog(t, kinds, want)

	if n := env.dialect.afterWriteCount(); n != 1 {
		t.Errorf("AfterWriteTx = %d, want 1", n)
	}
}
