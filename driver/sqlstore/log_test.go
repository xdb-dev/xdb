package sqlstore

import (
	"context"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

func TestFilterBoundsPrunePartitions(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	parts := []partition{
		{table: "d1", minTS: day(1), maxTS: day(2), minSeq: 1, maxSeq: 10},
		{table: "d2", minTS: day(2), maxTS: day(3), minSeq: 11, maxSeq: 20},
		{table: "d3", minTS: day(3), maxTS: day(4), minSeq: 21, maxSeq: math.MaxInt64},
	}
	all := []string{"d1", "d2", "d3"}

	cases := []struct {
		name   string
		filter xdb.Filter
		want   []string
	}{
		{"no bound", xdb.Eq("name", "x"), all},
		{"seq", xdb.Eq("seq", 11), []string{"d2"}},
		{"open partition", xdb.Gte("seq", 5000), []string{"d3"}},
		{"seq range", xdb.And(xdb.Gte("seq", 5), xdb.Lte("seq", 11)), []string{"d1", "d2"}},
		{"nested and", xdb.And(xdb.Eq("name", "x"), xdb.And(xdb.Lt("seq", 5))), []string{"d1"}},
		{"time", xdb.Gte("_ts", day(2)), []string{"d2", "d3"}},
		{"time text", xdb.Lte("_ts", "2026-12-01T10:00:00Z"), []string{"d1"}},
		{"end is exclusive", xdb.And(xdb.Gte("_ts", day(2)), xdb.Lt("_ts", day(2).Add(time.Hour))), []string{"d2"}},
		{"or gives no bound", xdb.Or(xdb.Eq("seq", 1), xdb.Eq("seq", 11)), all},
		{"not gives no bound", xdb.Not(xdb.Eq("seq", 1)), all},
		{"ne gives no bound", xdb.Ne("seq", 1), all},
		{"no match", xdb.And(xdb.Gt("seq", 20), xdb.Lt("seq", 5)), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := filterBounds(&tc.filter)
			var got []string
			for _, p := range parts {
				if b.overlaps(p) {
					got = append(got, p.table)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("partitions = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPageBounds(t *testing.T) {
	at := func(id string, order ...string) xdb.ListOptions {
		c := Cursor{Order: order, ID: id}
		for range order {
			c.Key = append(c.Key, xdb.IntVal(7))
		}
		return xdb.ListOptions{OrderBy: order, After: c.String(), SkipTotal: true}
	}
	counted := at("7")
	counted.SkipTotal = false

	cases := []struct {
		name string
		opts xdb.ListOptions
		want logBounds
	}{
		{"no cursor", xdb.ListOptions{}, allRecords()},
		{"default order", at("7"), seqBounds(7, math.MaxInt64)},
		{"seq", at("7", "seq"), seqBounds(7, math.MaxInt64)},
		{"descending", at("7", "-seq"), seqBounds(1, 7)},
		{"other order", at("7", "name", "seq"), allRecords()},
		{"with a total", counted, allRecords()},
	}
	for _, tc := range cases {
		got, err := pageBounds(tc.opts)
		if err != nil || got != tc.want {
			t.Errorf("%s: pageBounds = %+v, %v, want %+v", tc.name, got, err, tc.want)
		}
	}

	_, err := pageBounds(at("e-1"))
	assertErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestLogKeyset(t *testing.T) {
	l := newLayout(xdb.Schema("events", xdb.ModeLog, xdb.Field("name", xdb.String, xdb.Required)))
	cases := []struct {
		name  string
		order []string
		key   []xdb.Value
		id    string
		want  string
	}{
		{"default order", nil, nil, "10", "seq > ?"},
		{"descending", []string{"-seq"}, []xdb.Value{xdb.IntVal(10)}, "10", "seq < ?"},
		{"tiebreaker", []string{"name"}, []xdb.Value{xdb.StringVal("a")}, "10", "name >= ? AND (name > ? OR (name = ? AND seq > ?))"},
		{"id is no seq", nil, nil, "e-1", ""},
	}
	for _, tc := range cases {
		b := newBuilder(newFakeDialect("?"))
		k := Keyset{
			Cursor:   Cursor{Order: tc.order, Key: tc.key, ID: tc.id},
			Resolve:  l.resolver(""),
			Nullable: l.nullable,
			NullsLow: true,
			Bind:     b.bindValue,
		}
		got, err := k.SQL()
		if tc.want == "" {
			assertErrorIs(t, err, xdb.ErrInvalidArgument)
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: SQL = %q, %v, want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestLogOrder(t *testing.T) {
	cases := []struct{ in, want []string }{
		{nil, nil},
		{[]string{"_ts"}, []string{"seq"}},
		{[]string{"-_ts", "name"}, []string{"-seq"}},
		{[]string{"name", "-id", "x"}, []string{"name", "-seq"}},
	}
	for _, tc := range cases {
		if got := logOrder(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("logOrder(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestUnionAllGroupsTerms(t *testing.T) {
	l := newLayout(xdb.Schema("events", xdb.ModeLog, xdb.PartitionBy("_ts", xdb.Hour)))
	parts := make([]partition, maxUnionTerms*2+1)
	for i := range parts {
		parts[i].table = "p"
	}

	sql := l.unionAll(parts)
	if n := strings.Count(sql, "FROM p"); n != len(parts) {
		t.Errorf("the union reads %d tables, want %d", n, len(parts))
	}
	if n := strings.Count(sql, "AS g"); n != 3 {
		t.Errorf("the union has %d groups, want 3", n)
	}
}

func TestParseSeq(t *testing.T) {
	for _, id := range []string{"", "0", "-1", "+1", "01", "1.0", "x", "9223372036854775808"} {
		if seq, ok := parseSeq(id); ok {
			t.Errorf("parseSeq(%q) = %d", id, seq)
		}
	}
	if seq, ok := parseSeq("42"); !ok || seq != 42 {
		t.Errorf("parseSeq(42) = %d, %v", seq, ok)
	}
}

// TestAppendRecordsWith checks that insert replaces only the INSERT of an
// append: the store reserves the seqs before it and updates the rollups after.
func TestAppendRecordsWith(t *testing.T) {
	def := xdb.Schema("events",
		xdb.ModeLog,
		xdb.Field("name", xdb.String),
		xdb.Field("score", xdb.Float),
		xdb.Rollup("names", xdb.Group("name"), xdb.Metrics(xdb.CountAll("n"))),
	)
	entry := func(attrs ...xdb.AttrPair) xdb.Record {
		rec, err := xdb.NewEntry(attrs...)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	recs := []xdb.Record{
		entry(xdb.Attr("name", "a"), xdb.Attr("score", 2)),
		entry(xdb.Attr("name", "b")),
	}

	env := newTestEnv(t, "$")
	env.db.define(t, def)
	env.db.on("RETURNING next_seq", fakeResult{
		cols: []string{"next_seq", "last_ts"},
		rows: [][]any{{int64(9), fixedNow}},
	})

	var got LogRows
	var rows [][]any
	insert := func(_ context.Context, r LogRows) error {
		got = r
		env.db.find(t, "RETURNING next_seq")
		for n := range r.Len {
			row, err := r.Row(n)
			if err != nil {
				return err
			}
			rows = append(rows, row)
		}
		return nil
	}
	saved, err := env.store.AppendRecordsWith(t.Context(), def.URI(), recs, insert)
	if err != nil {
		t.Fatalf("AppendRecordsWith: %v", err)
	}

	if got.Table != "events" || !slices.Equal(got.Columns, []string{"seq", "name", "score", "_ts"}) {
		t.Errorf("table = %s, columns = %v", got.Table, got.Columns)
	}
	if want := []xdb.Kind{xdb.Int, xdb.String, xdb.Float, xdb.Time}; !slices.Equal(got.Kinds, want) {
		t.Errorf("kinds = %v, want %v", got.Kinds, want)
	}
	want := [][]any{
		{int64(7), "a", 2.0, fixedNow},
		{int64(8), "b", nil, fixedNow},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %v, want %v", rows, want)
	}
	if len(saved) != 2 || saved[0].Seq() != 7 || saved[1].Seq() != 8 {
		t.Errorf("saved = %v", saved)
	}

	env.db.find(t, `INSERT INTO "events_rollup_names"`)
	for _, q := range env.db.writes() {
		if strings.HasPrefix(q, "INSERT INTO events ") {
			t.Errorf("the store inserted the rows too: %s", q)
		}
	}

	failed := func(context.Context, LogRows) error { return errFakeUnique }
	_, err = env.store.AppendRecordsWith(t.Context(), def.URI(), recs, failed)
	assertErrorIs(t, err, xdb.ErrUniqueViolation)
	if n := env.db.openTxCount(); n != 0 {
		t.Errorf("%d transactions are open", n)
	}
}
