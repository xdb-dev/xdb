package sqlstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

func TestCursorRoundTrip(t *testing.T) {
	values := []xdb.Value{
		{},
		xdb.StringVal(""),
		xdb.StringVal("日本 \xff/+"),
		xdb.IntVal(math.MinInt64),
		xdb.IntVal(math.MaxInt64),
		xdb.FloatVal(3),
		xdb.FloatVal(0.1),
		xdb.FloatVal(math.Inf(1)),
		xdb.BoolVal(true),
		xdb.BoolVal(false),
		xdb.BytesVal([]byte{0, 0xff}),
		xdb.TimeVal(time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)),
		xdb.TimeVal(time.Date(1066, 10, 14, 0, 0, 0, 0, time.UTC)),
		xdb.JSONVal(json.RawMessage(`{ "a": 1 }`)),
	}

	for _, v := range values {
		t.Run(v.Kind().String()+" "+v.String(), func(t *testing.T) {
			want := Cursor{
				Order: []string{"-a"},
				Key:   []xdb.Value{v},
				ID:    "p-1",
			}

			token := want.String()
			if url.QueryEscape(token) != token {
				t.Errorf("cursor %q is not URL-safe", token)
			}

			got, err := ParseCursor(token, want.Order)
			if err != nil {
				t.Fatalf("ParseCursor: %v", err)
			}
			if got.ID != want.ID || len(got.Key) != 1 {
				t.Fatalf("cursor = %+v", got)
			}
			if got.Key[0].Kind() != v.Kind() || !got.Key[0].Equal(v) {
				t.Errorf("key = %s(%v), want %s(%v)", got.Key[0].Kind(), got.Key[0], v.Kind(), v)
			}
		})
	}
}

func TestParseCursorRejects(t *testing.T) {
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	valid := Cursor{
		Order: []string{"views"},
		Key:   []xdb.Value{xdb.IntVal(1)},
		ID:    "p-1",
	}.String()

	tests := []struct {
		name  string
		token string
		order []string
	}{
		{"not base64", "!!", nil},
		{"not JSON", enc("nope"), nil},
		{"trailing data", enc(`{"id":"p-1"}{}`), nil},
		{"no id", enc(`{}`), nil},
		{"short key", enc(`{"o":["views"],"id":"p-1"}`), []string{"views"}},
		{"unknown kind", enc(`{"o":["views"],"k":[{"k":99}],"id":"p-1"}`), []string{"views"}},
		{"bad int", enc(`{"o":["views"],"k":[{"k":2,"v":"eA=="}],"id":"p-1"}`), []string{"views"}},
		{"bad time", enc(`{"o":["created"],"k":[{"k":6,"v":"eA=="}],"id":"p-1"}`), []string{"created"}},
		{"other order", valid, []string{"-views"}},
		{"no order", valid, nil},
		{"truncated", valid[:len(valid)-3], []string{"views"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCursor(tc.token, tc.order)
			assertErrorIs(t, err, xdb.ErrInvalidArgument)
		})
	}
}

func TestKeysetSQL(t *testing.T) {
	def := xdb.Schema("events",
		xdb.Field("day", xdb.String, xdb.Required),
		xdb.Field("views", xdb.Int),
	)
	five := xdb.IntVal(5)
	mon := xdb.StringVal("mon")
	null := xdb.Value{}

	tests := []struct {
		name  string
		order []string
		key   []xdb.Value
		low   string // NULL sorts below every value (SQLite)
		high  string // NULL sorts above every value (Postgres)
	}{
		{
			name: "id only",
			low:  "id > ?",
			high: "id > ?",
		},
		{
			name:  "id descending",
			order: []string{"-id", "views"},
			key:   []xdb.Value{xdb.StringVal("p-1"), five},
			low:   "id < ?",
			high:  "id < ?",
		},
		{
			name:  "required",
			order: []string{"-day"},
			key:   []xdb.Value{mon},
			low:   "day <= ? AND (day < ? OR (day = ? AND id > ?))",
			high:  "day <= ? AND (day < ? OR (day = ? AND id > ?))",
		},
		{
			name:  "nullable ascending",
			order: []string{"views"},
			key:   []xdb.Value{five},
			low:   "views >= ? AND (views > ? OR (views = ? AND id > ?))",
			high:  "((views > ? OR views IS NULL) OR (views = ? AND id > ?))",
		},
		{
			name:  "nullable descending",
			order: []string{"-views"},
			key:   []xdb.Value{five},
			low:   "((views < ? OR views IS NULL) OR (views = ? AND id > ?))",
			high:  "views <= ? AND (views < ? OR (views = ? AND id > ?))",
		},
		{
			name:  "null ascending",
			order: []string{"views"},
			key:   []xdb.Value{null},
			low:   "(views IS NOT NULL OR (views IS NULL AND id > ?))",
			high:  "(views IS NULL AND id > ?)",
		},
		{
			name:  "null descending",
			order: []string{"-views"},
			key:   []xdb.Value{null},
			low:   "(views IS NULL AND id > ?)",
			high:  "(views IS NOT NULL OR (views IS NULL AND id > ?))",
		},
		{
			name:  "two fields",
			order: []string{"day", "-_version"},
			key:   []xdb.Value{mon, five},
			low: "day >= ? AND (day > ? OR (day = ? AND _version < ?)" +
				" OR (day = ? AND _version = ? AND id > ?))",
			high: "day >= ? AND (day > ? OR (day = ? AND _version < ?)" +
				" OR (day = ? AND _version = ? AND id > ?))",
		},
	}

	for _, tc := range tests {
		for _, nullsLow := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s low=%v", tc.name, nullsLow), func(t *testing.T) {
				l := newLayout(def)
				b := newBuilder(newFakeDialect("?"))
				k := Keyset{
					Cursor: Cursor{
						Order: tc.order,
						Key:   tc.key,
						ID:    "p-1",
					},
					Resolve:  l.resolver(""),
					Nullable: l.nullable,
					NullsLow: nullsLow,
					Bind:     b.bindValue,
				}

				got, err := k.SQL()
				if err != nil {
					t.Fatalf("SQL: %v", err)
				}
				want := tc.high
				if nullsLow {
					want = tc.low
				}
				if got != want {
					t.Errorf("SQL = %s\nwant  %s", got, want)
				}
				if n := strings.Count(got, "?"); n != len(b.args) {
					t.Errorf("args = %d, want %d", len(b.args), n)
				}
			})
		}
	}

	t.Run("kind mismatch", func(t *testing.T) {
		l := newLayout(def)
		k := Keyset{
			Cursor: Cursor{
				Order: []string{"views"},
				Key:   []xdb.Value{mon},
				ID:    "p-1",
			},
			Resolve:  l.resolver(""),
			Nullable: l.nullable,
			Bind:     newBuilder(newFakeDialect("?")).bindValue,
		}
		_, err := k.SQL()
		assertErrorIs(t, err, xdb.ErrInvalidArgument)
	})
}

func TestListRecordsAfter(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "$")
	env.db.define(t, postsSchema())
	env.db.on("SELECT "+postsCols+" FROM posts", fakeResult{rows: [][]any{postRow(1), postRow(2), postRow(3)}})

	filter := xdb.Eq("title", "Hi")
	opts := xdb.ListOptions{
		Filter:    &filter,
		OrderBy:   []string{"views"},
		Limit:     2,
		SkipTotal: true,
	}
	first, err := env.store.ListRecords(ctx, mustURI(t, "posts"), opts)
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}
	if first.Len() != 2 || first.NextOffset() != 2 || first.NextCursor() == "" {
		t.Fatalf("page = len %d next %d cursor %q", first.Len(), first.NextOffset(), first.NextCursor())
	}

	opts.After = first.NextCursor()
	next, err := env.store.ListRecords(ctx, mustURI(t, "posts"), opts)
	if err != nil {
		t.Fatalf("ListRecords(After): %v", err)
	}
	if next.NextOffset() != 0 || !next.HasMore() {
		t.Errorf("cursor page = next %d, HasMore %v", next.NextOffset(), next.HasMore())
	}

	call := env.db.find(t, "views >= ")
	want := "SELECT " + postsCols + " FROM posts" +
		" WHERE views >= $1 AND (views > $2 OR (views = $3 AND id > $4)) AND title = $5" +
		" ORDER BY views ASC NULLS FIRST, id ASC LIMIT $6 OFFSET $7"
	if call.query != want {
		t.Errorf("query = %s\nwant    %s", call.query, want)
	}
	args := []any{int64(3), int64(3), int64(3), "p-1", "Hi", int64(3), int64(0)}
	if !reflect.DeepEqual(call.args, args) {
		t.Errorf("args = %#v", call.args)
	}
	for _, q := range env.db.log() {
		if strings.Contains(q, "COUNT(*)") {
			t.Errorf("SkipTotal still counts: %s", q)
		}
	}

	opts.After = "bad cursor"
	_, err = env.store.ListRecords(ctx, mustURI(t, "posts"), opts)
	assertErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestSortedPageAfter(t *testing.T) {
	recs := []xdb.Record{
		mustRecord(t, "notes/a", xdb.Attr("rank", 2)),
		mustRecord(t, "notes/b"),
		mustRecord(t, "notes/c", xdb.Attr("rank", 1.5)),
		mustRecord(t, "notes/d", xdb.Attr("rank", "x"), xdb.Attr("id", "z")),
		mustRecord(t, "notes/e", xdb.Attr("rank", 2)),
		mustRecord(t, "notes/f"),
	}

	for _, order := range [][]string{nil, {"rank"}, {"-rank"}, {"-rank", "-id"}, {"id", "rank"}} {
		t.Run(strings.Join(order, ","), func(t *testing.T) {
			all, err := SortedPage(recs, xdb.ListOptions{OrderBy: order})
			if err != nil {
				t.Fatalf("SortedPage: %v", err)
			}

			var got []xdb.Record
			opts := xdb.ListOptions{
				OrderBy: order,
				Limit:   1,
			}
			for range len(recs) + 1 {
				page, err := SortedPage(recs, opts)
				if err != nil {
					t.Fatalf("SortedPage(After): %v", err)
				}
				if page.Total() != len(recs) {
					t.Errorf("total = %d", page.Total())
				}
				got = slices.AppendSeq(got, page.All())
				opts.After = page.NextCursor()
				if opts.After == "" {
					break
				}
			}

			want := slices.Collect(all.All())
			if !slices.EqualFunc(got, want, sameURI) {
				t.Errorf("pages = %v, want %v", got, want)
			}
		})
	}

	_, err := SortedPage(recs, xdb.ListOptions{After: "bad cursor"})
	assertErrorIs(t, err, xdb.ErrInvalidArgument)
}

func sameURI(a, b xdb.Record) bool { return a.URI() == b.URI() }

func TestScanWindows(t *testing.T) {
	const n = 1000
	all := make([]xdb.Record, n)
	for i := range all {
		all[i] = mustRecord(t, fmt.Sprintf("prefs/k-%04d", i), xdb.Attr("n", i))
	}

	read := 0
	window := func(after string, size int) ([]xdb.Record, error) {
		start, _ := slices.BinarySearchFunc(all, after, func(r xdb.Record, id string) int {
			if r.URI().ID() <= id {
				return -1
			}
			return 1
		})
		out := all[start:min(start+size, n)]
		read += len(out)
		return out, nil
	}

	filter := xdb.Gte("n", 600)
	opts := xdb.ListOptions{
		Filter:    &filter,
		Limit:     5,
		SkipTotal: true,
	}
	page, err := ScanWindows(opts, window)
	if err != nil {
		t.Fatalf("ScanWindows: %v", err)
	}
	if page.Len() != 5 || !page.HasMore() {
		t.Fatalf("page = len %d, HasMore %v", page.Len(), page.HasMore())
	}
	if read >= n {
		t.Errorf("read %d records, want an early stop", read)
	}

	opts.After = page.NextCursor()
	opts.Limit = n
	rest, err := ScanWindows(opts, window)
	if err != nil {
		t.Fatalf("ScanWindows(After): %v", err)
	}
	if rest.Len() != 395 || rest.HasMore() {
		t.Errorf("rest = len %d, HasMore %v", rest.Len(), rest.HasMore())
	}
}

func TestMatchEvent(t *testing.T) {
	event := func(op xdb.EventOp, data string) xdb.Event {
		return xdb.NewEvent("1", op, mustURI(t, "posts/p-1"), 2, json.RawMessage(data), fixedNow)
	}
	put := event(xdb.EventPut, `{"title":"Hi","views":3,"created":{"$time":"2026-01-02T00:00:00Z"}}`)

	tests := []struct {
		name   string
		filter xdb.Filter
		event  xdb.Event
		want   bool
	}{
		{"match", xdb.Eq("title", "Hi"), put, true},
		{"no match", xdb.Gt("views", 3), put, false},
		{"time", xdb.Gte("created", "2026-01-01T00:00:00Z"), put, true},
		{"system fields", xdb.And(xdb.Eq("id", "p-1"), xdb.Eq("_version", 2)), put, true},
		{"patched field", xdb.Eq("title", "Hi"), event(xdb.EventPatch, `{"title":"Hi"}`), true},
		{"unpatched field", xdb.Eq("title", "Hi"), event(xdb.EventPatch, `{"views":1}`), false},
		{"unset field", xdb.IsNull("title", true), event(xdb.EventPatch, `{"title":null}`), true},
		{"delete", xdb.Eq("title", "Hi"), event(xdb.EventDelete, ""), false},
		{"delete by id", xdb.Eq("id", "p-1"), event(xdb.EventDelete, ""), true},
		{"link data is not a record", xdb.Eq("edge", "tags"), event(xdb.EventLink, `{"edge":"tags"}`), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := MatchEvent(&tc.filter, tc.event)
			if err != nil {
				t.Fatalf("MatchEvent: %v", err)
			}
			if got != tc.want {
				t.Errorf("MatchEvent = %v, want %v", got, tc.want)
			}
		})
	}

	if got, err := MatchEvent(nil, put); err != nil || !got {
		t.Errorf("MatchEvent(nil) = %v, %v", got, err)
	}
	if _, err := MatchEvent(&tests[0].filter, event(xdb.EventPut, "{")); err == nil {
		t.Error("MatchEvent accepted broken event data")
	}
}
