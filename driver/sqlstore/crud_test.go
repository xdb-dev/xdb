package sqlstore

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/xdb-dev/xdb"
)

const (
	tsText     = "2026-12-21T09:00:00Z"
	postsCols  = "id, created, published, score, title, views, author_id, _version, _updated"
	postsWhere = "SELECT " + postsCols + " FROM posts WHERE id = "
)

func usersSchema() xdb.SchemaDef {
	return xdb.Schema("users", xdb.Field("name", xdb.String))
}

func returning(version int64, ts any) fakeResult {
	return fakeResult{
		cols: []string{"_version", "_updated"},
		rows: [][]any{{version, ts}},
	}
}

func postRow(version int64) []any {
	return []any{"p-1", nil, int64(1), nil, "Hi", int64(3), "u-1", version, tsText}
}

func attrsOf(rec xdb.Record) string {
	var parts []string
	for name, v := range rec.Attrs() {
		parts = append(parts, name+"="+v.String())
	}
	return strings.Join(parts, " ")
}

func TestPutRecordStrict(t *testing.T) {
	ctx := context.Background()
	rec := func(t *testing.T) xdb.Record {
		return mustRecord(t, "posts/p-1",
			xdb.Attr("title", "Hi"),
			xdb.Attr("views", 3),
			xdb.Attr("author", "u-1"),
		)
	}

	tests := []struct {
		style   string
		insert  string
		wantTS  any
		eventTS any
	}{
		{
			style: "?",
			insert: "INSERT INTO posts (id, created, published, score, title, views, author_id, _version, _updated) " +
				"VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?) " +
				"ON CONFLICT (id) DO UPDATE SET created = excluded.created, published = excluded.published, " +
				"score = excluded.score, title = excluded.title, views = excluded.views, " +
				"author_id = excluded.author_id, _version = posts._version + 1, _updated = excluded._updated " +
				"RETURNING _version, _updated",
			wantTS: tsText,
		},
		{
			style: "$",
			insert: "INSERT INTO posts (id, created, published, score, title, views, author_id, _version, _updated) " +
				"VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $8) " +
				"ON CONFLICT (id) DO UPDATE SET created = excluded.created, published = excluded.published, " +
				"score = excluded.score, title = excluded.title, views = excluded.views, " +
				"author_id = excluded.author_id, _version = posts._version + 1, _updated = excluded._updated " +
				"RETURNING _version, _updated",
			wantTS: fixedNow,
		},
	}

	for _, tc := range tests {
		t.Run(tc.style, func(t *testing.T) {
			env := newTestEnv(t, tc.style)
			env.db.define(t, postsSchema())
			env.db.on("INSERT INTO posts", returning(1, tc.wantTS))

			got, err := env.store.PutRecord(ctx, rec(t), xdb.WriteOptions{})
			if err != nil {
				t.Fatalf("PutRecord: %v", err)
			}
			if got.Version() != 1 || !got.Updated().Equal(fixedNow) {
				t.Errorf("meta = %d %s", got.Version(), got.Updated())
			}

			writes := env.db.writes()
			if len(writes) != 4 || writes[1] != tc.insert {
				t.Fatalf("writes:\n%s", strings.Join(writes, "\n"))
			}
			if !strings.HasPrefix(writes[2], "INSERT INTO _xdb_events") || writes[3] != "COMMIT" {
				t.Errorf("writes:\n%s", strings.Join(writes, "\n"))
			}

			args := env.db.find(t, "INSERT INTO posts").args
			want := []any{"p-1", nil, nil, nil, "Hi", int64(3), "u-1", tc.wantTS}
			if !reflect.DeepEqual(args, want) {
				t.Errorf("args = %#v, want %#v", args, want)
			}

			event := env.db.find(t, "INSERT INTO _xdb_events").args
			wantEvent := []any{"put", "posts/p-1", int64(1), `{"author":"u-1","title":"Hi","views":3}`}
			if !reflect.DeepEqual(event[:4], wantEvent) {
				t.Errorf("event = %#v, want %#v", event[:4], wantEvent)
			}
			if env.dialect.afterWriteCount() != 1 {
				t.Errorf("AfterWriteTx = %d, want 1", env.dialect.afterWriteCount())
			}
		})
	}
}

func TestPutRecordIfVersion(t *testing.T) {
	ctx := context.Background()
	three := int64(3)

	t.Run("cas clause", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, postsSchema())
		env.db.on("INSERT INTO posts", returning(4, tsText))

		rec := mustRecord(t, "posts/p-1", xdb.Attr("title", "Hi"))
		if _, err := env.store.PutRecord(ctx, rec, xdb.WriteOptions{IfVersion: &three}); err != nil {
			t.Fatalf("PutRecord: %v", err)
		}

		call := env.db.find(t, "INSERT INTO posts")
		if !strings.Contains(call.query, "_updated = excluded._updated WHERE posts._version = ? RETURNING") {
			t.Errorf("query = %s", call.query)
		}
		if call.args[len(call.args)-1] != int64(3) {
			t.Errorf("last arg = %#v, want 3", call.args[len(call.args)-1])
		}
	})

	t.Run("conflict", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, postsSchema())
		env.db.on("INSERT INTO posts", fakeResult{cols: []string{"_version", "_updated"}})

		rec := mustRecord(t, "posts/p-1", xdb.Attr("title", "Hi"))
		_, err := env.store.PutRecord(ctx, rec, xdb.WriteOptions{IfVersion: &three})
		assertErrorIs(t, err, xdb.ErrConflict)

		writes := env.db.writes()
		if writes[len(writes)-1] != "ROLLBACK" {
			t.Errorf("writes:\n%s", strings.Join(writes, "\n"))
		}
	})

	t.Run("missing record", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, postsSchema())
		env.db.on("INSERT INTO posts", returning(1, tsText))

		rec := mustRecord(t, "posts/p-1", xdb.Attr("title", "Hi"))
		_, err := env.store.PutRecord(ctx, rec, xdb.WriteOptions{IfVersion: &three})
		assertErrorIs(t, err, xdb.ErrNotFound)
	})
}

func TestPutRecordRejects(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name string
		rec  func(t *testing.T) xdb.Record
		want error
	}{
		{
			name: "unknown attribute",
			rec:  func(t *testing.T) xdb.Record { return mustRecord(t, "posts/p-1", xdb.Attr("nope", "x")) },
			want: xdb.ErrSchemaViolation,
		},
		{
			name: "many edge as attribute",
			rec:  func(t *testing.T) xdb.Record { return mustRecord(t, "posts/p-1", xdb.Attr("tags", "x")) },
			want: xdb.ErrSchemaViolation,
		},
		{
			name: "kind mismatch",
			rec:  func(t *testing.T) xdb.Record { return mustRecord(t, "posts/p-1", xdb.Attr("title", 5)) },
			want: xdb.ErrSchemaViolation,
		},
		{
			name: "single edge needs a string id",
			rec:  func(t *testing.T) xdb.Record { return mustRecord(t, "posts/p-1", xdb.Attr("author", 5)) },
			want: xdb.ErrSchemaViolation,
		},
		{
			name: "missing schema",
			rec:  func(t *testing.T) xdb.Record { return mustRecord(t, "missing/p-1", xdb.Attr("title", "x")) },
			want: xdb.ErrNotFound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, "?")
			env.db.define(t, postsSchema())

			_, err := env.store.PutRecord(ctx, tc.rec(t), xdb.WriteOptions{})
			assertErrorIs(t, err, tc.want)
		})
	}
}

func TestPutRecordClassifiesErrors(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.db.on("INSERT INTO posts", fakeResult{err: errFakeUnique})

	_, err := env.store.PutRecord(ctx, mustRecord(t, "posts/p-1", xdb.Attr("title", "x")), xdb.WriteOptions{})
	assertErrorIs(t, err, xdb.ErrUniqueViolation)
}

func TestPutRecordIntIntoFloat(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.db.on("INSERT INTO posts", returning(1, tsText))

	_, err := env.store.PutRecord(ctx, mustRecord(t, "posts/p-1", xdb.Attr("score", 2)), xdb.WriteOptions{})
	if err != nil {
		t.Fatalf("PutRecord: %v", err)
	}
	if got := env.db.find(t, "INSERT INTO posts").args[3]; got != float64(2) {
		t.Errorf("score arg = %#v, want float64(2)", got)
	}
}

func TestGetRecordStrict(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.db.on(postsWhere, fakeResult{rows: [][]any{postRow(2)}})

	got, err := env.store.GetRecord(ctx, mustURI(t, "posts/p-1"), xdb.GetOptions{})
	if err != nil {
		t.Fatalf("GetRecord: %v", err)
	}

	if q := env.db.find(t, postsWhere).query; q != postsWhere+"?" {
		t.Errorf("query = %s", q)
	}
	if got.URI().String() != "xdb:///posts/p-1" {
		t.Errorf("uri = %s", got.URI())
	}
	if got.Version() != 2 || !got.Updated().Equal(fixedNow) {
		t.Errorf("meta = %d %s", got.Version(), got.Updated())
	}
	if attrs := attrsOf(got); attrs != "author=u-1 published=true title=Hi views=3" {
		t.Errorf("attrs = %s", attrs)
	}

	_, err = env.store.GetRecord(ctx, mustURI(t, "posts/p-2"), xdb.GetOptions{})
	if err != nil {
		t.Fatalf("second get uses the same rule: %v", err)
	}
}

func TestGetRecordMissing(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())

	_, err := env.store.GetRecord(ctx, mustURI(t, "posts/p-1"), xdb.GetOptions{})
	assertErrorIs(t, err, xdb.ErrNotFound)

	_, err = env.store.GetRecord(ctx, mustURI(t, "missing/p-1"), xdb.GetOptions{})
	assertErrorIs(t, err, xdb.ErrNotFound)
}

func TestGetRecordExpand(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.db.define(t, usersSchema())
	env.db.on(postsWhere, fakeResult{rows: [][]any{postRow(1)}})
	env.db.on("SELECT id, name, _version, _updated FROM users WHERE id = ?", fakeResult{
		rows: [][]any{{"u-1", "Ravi", int64(1), tsText}},
	})

	got, err := env.store.GetRecord(ctx, mustURI(t, "posts/p-1"), xdb.GetOptions{Expand: []string{"author"}})
	if err != nil {
		t.Fatalf("GetRecord: %v", err)
	}

	author, _ := got.Get("author")
	raw, err := author.AsJSON()
	if err != nil {
		t.Fatalf("author kind = %s, want json", author.Kind())
	}
	if string(raw) != `{"id":"u-1","name":"Ravi"}` {
		t.Errorf("author = %s", raw)
	}
	if args := env.db.find(t, "FROM users WHERE id").args; args[0] != "u-1" {
		t.Errorf("users args = %#v", args)
	}

	_, err = env.store.GetRecord(ctx, mustURI(t, "posts/p-1"), xdb.GetOptions{Expand: []string{"tags"}})
	assertErrorIs(t, err, xdb.ErrInvalidArgument)

	_, err = env.store.GetRecord(ctx, mustURI(t, "posts/p-1"), xdb.GetOptions{Expand: []string{"nope"}})
	assertErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestPatchRecordStrict(t *testing.T) {
	ctx := context.Background()
	two := int64(2)

	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.db.on("UPDATE posts", returning(3, tsText))
	env.db.on(postsWhere, fakeResult{rows: [][]any{postRow(3)}})

	patch := mustRecord(t, "posts/p-1", xdb.Attr("title", "New"), xdb.Attr("score", nil))
	got, err := env.store.PatchRecord(ctx, patch, xdb.WriteOptions{IfVersion: &two})
	if err != nil {
		t.Fatalf("PatchRecord: %v", err)
	}
	if got.Version() != 3 {
		t.Errorf("version = %d", got.Version())
	}
	if _, ok := got.Get("views"); !ok {
		t.Error("patch must return the full record")
	}

	call := env.db.find(t, "UPDATE posts")
	wantSQL := "UPDATE posts SET score = ?, title = ?, _version = _version + 1, _updated = ? " +
		"WHERE id = ? AND _version = ? RETURNING _version, _updated"
	if call.query != wantSQL {
		t.Errorf("query = %s", call.query)
	}
	wantArgs := []any{nil, "New", tsText, "p-1", int64(2)}
	if !reflect.DeepEqual(call.args, wantArgs) {
		t.Errorf("args = %#v, want %#v", call.args, wantArgs)
	}

	event := env.db.find(t, "INSERT INTO _xdb_events").args
	if event[0] != "patch" || event[3] != `{"score":null,"title":"New"}` {
		t.Errorf("event = %#v", event)
	}
}

func TestPatchRecordMissingOrConflict(t *testing.T) {
	ctx := context.Background()
	two := int64(2)
	patch := func(t *testing.T) xdb.Record { return mustRecord(t, "posts/p-1", xdb.Attr("title", "x")) }

	t.Run("not found", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, postsSchema())
		env.db.on("UPDATE posts", fakeResult{cols: []string{"_version", "_updated"}})

		_, err := env.store.PatchRecord(ctx, patch(t), xdb.WriteOptions{IfVersion: &two})
		assertErrorIs(t, err, xdb.ErrNotFound)
		env.db.find(t, "SELECT _version FROM posts WHERE id = ?")
	})

	t.Run("conflict", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, postsSchema())
		env.db.on("UPDATE posts", fakeResult{cols: []string{"_version", "_updated"}})
		env.db.on("SELECT _version FROM posts", fakeResult{rows: [][]any{{int64(5)}}})

		_, err := env.store.PatchRecord(ctx, patch(t), xdb.WriteOptions{IfVersion: &two})
		assertErrorIs(t, err, xdb.ErrConflict)
	})
}

func TestGetFieldStrict(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.db.on("SELECT title FROM posts WHERE id = ?", fakeResult{rows: [][]any{{"Hi"}}})
	env.db.on("SELECT score FROM posts WHERE id = ?", fakeResult{rows: [][]any{{nil}}})

	v, err := env.store.GetField(ctx, mustURI(t, "posts/p-1#title"))
	if err != nil || v.String() != "Hi" {
		t.Errorf("title = %v, %v", v, err)
	}

	_, err = env.store.GetField(ctx, mustURI(t, "posts/p-1#score"))
	assertErrorIs(t, err, xdb.ErrNotFound)

	_, err = env.store.GetField(ctx, mustURI(t, "posts/p-1#views"))
	assertErrorIs(t, err, xdb.ErrNotFound)

	_, err = env.store.GetField(ctx, mustURI(t, "posts/p-1#nope"))
	assertErrorIs(t, err, xdb.ErrInvalidArgument)

	_, err = env.store.GetField(ctx, mustURI(t, "posts/p-1"))
	assertErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestDeleteFieldStrict(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.db.on("UPDATE posts", returning(2, tsText))
	env.db.on(postsWhere, fakeResult{rows: [][]any{postRow(2)}})

	if err := env.store.DeleteField(ctx, mustURI(t, "posts/p-1#title"), xdb.WriteOptions{}); err != nil {
		t.Fatalf("DeleteField: %v", err)
	}
	call := env.db.find(t, "UPDATE posts")
	if !strings.HasPrefix(call.query, "UPDATE posts SET title = ?, _version = _version + 1") || call.args[0] != nil {
		t.Errorf("call = %s %#v", call.query, call.args)
	}

	err := env.store.DeleteField(ctx, mustURI(t, "posts/p-1"), xdb.WriteOptions{})
	assertErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestDeleteRecordStrict(t *testing.T) {
	ctx := context.Background()

	t.Run("cleans up edges", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, xdb.Schema("posts",
			xdb.Field("title", xdb.String),
			xdb.Edge("tags", "tags"),
			xdb.Edge("mentions", "*"),
		))
		env.db.define(t, xdb.Schema("tags", xdb.Field("label", xdb.String)))

		if err := env.store.DeleteRecord(ctx, mustURI(t, "tags/go"), xdb.WriteOptions{}); err != nil {
			t.Fatalf("DeleteRecord: %v", err)
		}

		assertLog(t, env.db.writes(), []string{
			"BEGIN",
			"DELETE FROM tags WHERE id = ?",
			"DELETE FROM posts_edges WHERE rel = ? AND dst = ?",
			"DELETE FROM posts_edges WHERE rel = ? AND dst = ?",
			"INSERT INTO _xdb_events (op, uri, version, data, ts) VALUES (?, ?, ?, ?, ?)",
			"COMMIT",
		})

		var cleanups [][]any
		env.db.mu.Lock()
		for _, c := range env.db.calls {
			if strings.HasPrefix(c.query, "DELETE FROM posts_edges") {
				cleanups = append(cleanups, c.args)
			}
		}
		env.db.mu.Unlock()
		want := [][]any{{"mentions", "tags/go"}, {"tags", "go"}}
		if !reflect.DeepEqual(cleanups, want) {
			t.Errorf("cleanup args = %#v, want %#v", cleanups, want)
		}
	})

	t.Run("own edges", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, postsSchema())

		if err := env.store.DeleteRecord(ctx, mustURI(t, "posts/p-1"), xdb.WriteOptions{}); err != nil {
			t.Fatalf("DeleteRecord: %v", err)
		}
		env.db.find(t, "DELETE FROM posts_edges WHERE src = ?")
	})

	t.Run("not found", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, postsSchema())
		env.db.on("DELETE FROM posts WHERE", fakeResult{affected: 0})

		err := env.store.DeleteRecord(ctx, mustURI(t, "posts/p-1"), xdb.WriteOptions{})
		assertErrorIs(t, err, xdb.ErrNotFound)
	})

	t.Run("conflict", func(t *testing.T) {
		env := newTestEnv(t, "$")
		env.db.define(t, postsSchema())
		env.db.on("DELETE FROM posts WHERE", fakeResult{affected: 0})
		env.db.on("SELECT _version FROM posts", fakeResult{rows: [][]any{{int64(4)}}})

		two := int64(2)
		err := env.store.DeleteRecord(ctx, mustURI(t, "posts/p-1"), xdb.WriteOptions{IfVersion: &two})
		assertErrorIs(t, err, xdb.ErrConflict)
		if q := env.db.find(t, "DELETE FROM posts WHERE").query; q != "DELETE FROM posts WHERE id = $1 AND _version = $2" {
			t.Errorf("query = %s", q)
		}
	})
}

func TestListRecordsStrict(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		style string
		rows  string
		count string
		args  []any
	}{
		{
			style: "?",
			rows:  "SELECT " + postsCols + " FROM posts WHERE title = ? ORDER BY views DESC NULLS LAST, id ASC LIMIT ? OFFSET ?",
			count: "SELECT COUNT(*) FROM posts WHERE title = ?",
			args:  []any{"Hi", int64(3), int64(1)},
		},
		{
			style: "$",
			rows:  "SELECT " + postsCols + " FROM posts WHERE title = $1 ORDER BY views DESC NULLS LAST, id ASC LIMIT $2 OFFSET $3",
			count: "SELECT COUNT(*) FROM posts WHERE title = $1",
			args:  []any{"Hi", int64(3), int64(1)},
		},
	}

	for _, tc := range tests {
		t.Run(tc.style, func(t *testing.T) {
			env := newTestEnv(t, tc.style)
			env.db.define(t, postsSchema())
			env.db.on("SELECT COUNT(*) FROM posts", fakeResult{rows: [][]any{{int64(5)}}})
			env.db.on("SELECT "+postsCols+" FROM posts", fakeResult{rows: [][]any{postRow(1), postRow(2), postRow(3)}})

			filter := xdb.Eq("title", "Hi")
			page, err := env.store.ListRecords(ctx, mustURI(t, "posts"), xdb.ListOptions{
				Filter:  &filter,
				OrderBy: []string{"-views"},
				Limit:   2,
				Offset:  1,
			})
			if err != nil {
				t.Fatalf("ListRecords: %v", err)
			}

			rows := env.db.find(t, "SELECT "+postsCols)
			if rows.query != tc.rows {
				t.Errorf("rows query = %s", rows.query)
			}
			if !reflect.DeepEqual(rows.args, tc.args) {
				t.Errorf("rows args = %#v", rows.args)
			}
			if q := env.db.find(t, "SELECT COUNT(*)").query; q != tc.count {
				t.Errorf("count query = %s", q)
			}

			if page.Len() != 2 || page.Total() != 5 || page.NextOffset() != 3 {
				t.Errorf("page = len %d total %d next %d", page.Len(), page.Total(), page.NextOffset())
			}
		})
	}
}

func TestListRecordsRejects(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())

	bad := xdb.Eq("nope", 1)
	_, err := env.store.ListRecords(ctx, mustURI(t, "posts"), xdb.ListOptions{Filter: &bad})
	assertErrorIs(t, err, xdb.ErrInvalidFilter)

	_, err = env.store.ListRecords(ctx, mustURI(t, "posts"), xdb.ListOptions{OrderBy: []string{"nope"}})
	assertErrorIs(t, err, xdb.ErrInvalidArgument)

	_, err = env.store.ListRecords(ctx, mustURI(t, "missing"), xdb.ListOptions{})
	assertErrorIs(t, err, xdb.ErrNotFound)
}

func TestListRecordsNoFilter(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.db.on("SELECT COUNT(*) FROM posts", fakeResult{rows: [][]any{{int64(0)}}})

	page, err := env.store.ListRecords(ctx, mustURI(t, "posts"), xdb.ListOptions{})
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}
	if page.Len() != 0 || page.NextOffset() != 0 {
		t.Errorf("page = %d %d", page.Len(), page.NextOffset())
	}

	call := env.db.find(t, "SELECT "+postsCols)
	if call.query != "SELECT "+postsCols+" FROM posts ORDER BY id ASC LIMIT ? OFFSET ?" {
		t.Errorf("query = %s", call.query)
	}
	if call.args[0] != noLimit || call.args[1] != int64(0) {
		t.Errorf("args = %#v", call.args)
	}
}
