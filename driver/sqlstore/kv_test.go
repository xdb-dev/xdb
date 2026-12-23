package sqlstore

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/xdb-dev/xdb"
)

const kvRead = "SELECT attr, value, _version, _updated FROM prefs WHERE id = "

func prefsSchema() xdb.SchemaDef {
	return xdb.Schema("prefs", xdb.ModeKV)
}

func prefsRows() fakeResult {
	return fakeResult{rows: [][]any{
		{"editor.tab_size", "2", int64(3), tsText},
		{"theme", []byte(`"dark"`), int64(3), tsText},
	}}
}

func TestKVGetRecord(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, prefsSchema())
	env.db.on(kvRead, prefsRows())

	got, err := env.store.GetRecord(ctx, mustURI(t, "prefs/u-1"), xdb.GetOptions{})
	if err != nil {
		t.Fatalf("GetRecord: %v", err)
	}
	if q := env.db.find(t, kvRead).query; q != kvRead+"? ORDER BY attr ASC" {
		t.Errorf("query = %s", q)
	}
	if attrs := attrsOf(got); attrs != "editor.tab_size=2 theme=dark" {
		t.Errorf("attrs = %s", attrs)
	}
	if v, _ := got.Get("editor.tab_size"); v.Kind() != xdb.Int {
		t.Errorf("tab_size kind = %s", v.Kind())
	}
	if got.Version() != 3 || !got.Updated().Equal(fixedNow) {
		t.Errorf("meta = %d %s", got.Version(), got.Updated())
	}

	env2 := newTestEnv(t, "?")
	env2.db.define(t, prefsSchema())
	_, err = env2.store.GetRecord(ctx, mustURI(t, "prefs/u-1"), xdb.GetOptions{})
	assertErrorIs(t, err, xdb.ErrNotFound)
}

func TestKVGetField(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "$")
	env.db.define(t, prefsSchema())
	env.db.once("SELECT value FROM prefs", fakeResult{rows: [][]any{{[]byte(`"dark"`)}}})

	v, err := env.store.GetField(ctx, mustURI(t, "prefs/u-1#theme"))
	if err != nil || v.String() != "dark" {
		t.Fatalf("GetField = %v, %v", v, err)
	}

	call := env.db.find(t, "SELECT value FROM prefs")
	if call.query != "SELECT value FROM prefs WHERE id = $1 AND attr = $2" {
		t.Errorf("query = %s", call.query)
	}
	if !reflect.DeepEqual(call.args, []any{"u-1", "theme"}) {
		t.Errorf("args = %#v", call.args)
	}

	_, err = env.store.GetField(ctx, mustURI(t, "prefs/u-1#font"))
	assertErrorIs(t, err, xdb.ErrNotFound)
}

func TestKVPatchRecord(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		style  string
		want   []string
		insert []any
	}{
		{
			style: "?",
			want: []string{
				"BEGIN",
				"SELECT MAX(_version) FROM prefs WHERE id = ?",
				"DELETE FROM prefs WHERE id = ? AND attr IN (?)",
				"INSERT INTO prefs (id, attr, value, _version, _updated) VALUES (?, ?, ?, ?, ?), (?, ?, ?, ?, ?) " +
					"ON CONFLICT (id, attr) DO UPDATE SET value = excluded.value, _version = excluded._version, _updated = excluded._updated",
				"UPDATE prefs SET _version = ?, _updated = ? WHERE id = ?",
				"INSERT INTO _xdb_events (op, uri, version, data, ts) VALUES (?, ?, ?, ?, ?)",
				kvRead + "? ORDER BY attr ASC",
				"COMMIT",
			},
			insert: []any{
				"u-1", "editor.tab_size", "2", int64(3), tsText,
				"u-1", "theme", `"dark"`, int64(3), tsText,
			},
		},
		{
			style: "$",
			want: []string{
				"BEGIN",
				"SELECT MAX(_version) FROM prefs WHERE id = $1",
				"DELETE FROM prefs WHERE id = $1 AND attr = ANY($2)",
				"INSERT INTO prefs (id, attr, value, _version, _updated) VALUES ($1, $2, $3, $4, $5), ($6, $7, $8, $9, $10) " +
					"ON CONFLICT (id, attr) DO UPDATE SET value = excluded.value, _version = excluded._version, _updated = excluded._updated",
				"UPDATE prefs SET _version = $1, _updated = $2 WHERE id = $3",
				"INSERT INTO _xdb_events (op, uri, version, data, ts) VALUES ($1, $2, $3, $4, $5)",
				kvRead + "$1 ORDER BY attr ASC",
				"COMMIT",
			},
			insert: []any{
				"u-1", "editor.tab_size", "2", int64(3), fixedNow,
				"u-1", "theme", `"dark"`, int64(3), fixedNow,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.style, func(t *testing.T) {
			env := newTestEnv(t, tc.style)
			env.db.define(t, prefsSchema())
			env.db.on("SELECT MAX(_version)", fakeResult{rows: [][]any{{int64(2)}}})
			env.db.on(kvRead, prefsRows())

			patch := mustRecord(t, "prefs/u-1",
				xdb.Attr("theme", "dark"),
				xdb.Attr("editor.tab_size", 2),
				xdb.Attr("old", nil),
			)
			two := int64(2)
			got, err := env.store.PatchRecord(ctx, patch, xdb.WriteOptions{IfVersion: &two})
			if err != nil {
				t.Fatalf("PatchRecord: %v", err)
			}
			if got.Version() != 3 {
				t.Errorf("version = %d", got.Version())
			}

			assertLog(t, env.db.writes(), tc.want)

			insert := env.db.find(t, "INSERT INTO prefs").args
			if !reflect.DeepEqual(insert, tc.insert) {
				t.Errorf("insert args = %#v, want %#v", insert, tc.insert)
			}
			event := env.db.find(t, "INSERT INTO _xdb_events").args
			if event[3] != `{"editor.tab_size":2,"old":null,"theme":"dark"}` {
				t.Errorf("event data = %#v", event[3])
			}
		})
	}
}

func TestKVPatchCreatesRecord(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, prefsSchema())
	env.db.on(kvRead, prefsRows())

	got, err := env.store.PatchRecord(ctx, mustRecord(t, "prefs/u-1", xdb.Attr("theme", "dark")), xdb.WriteOptions{})
	if err != nil {
		t.Fatalf("PatchRecord: %v", err)
	}
	if args := env.db.find(t, "INSERT INTO prefs").args; args[3] != int64(1) {
		t.Errorf("version arg = %#v, want 1", args[3])
	}
	if got.Len() != 2 {
		t.Errorf("record = %s", attrsOf(got))
	}
}

func TestKVVersionChecks(t *testing.T) {
	ctx := context.Background()
	two := int64(2)
	patch := func(t *testing.T) xdb.Record { return mustRecord(t, "prefs/u-1", xdb.Attr("theme", "dark")) }

	t.Run("conflict", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, prefsSchema())
		env.db.on("SELECT MAX(_version)", fakeResult{rows: [][]any{{int64(5)}}})

		_, err := env.store.PatchRecord(ctx, patch(t), xdb.WriteOptions{IfVersion: &two})
		assertErrorIs(t, err, xdb.ErrConflict)

		_, err = env.store.PutRecord(ctx, patch(t), xdb.WriteOptions{IfVersion: &two})
		assertErrorIs(t, err, xdb.ErrConflict)

		err = env.store.DeleteRecord(ctx, mustURI(t, "prefs/u-1"), xdb.WriteOptions{IfVersion: &two})
		assertErrorIs(t, err, xdb.ErrConflict)
	})

	t.Run("missing", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, prefsSchema())
		env.db.on("SELECT MAX(_version)", fakeResult{rows: [][]any{{nil}}})

		_, err := env.store.PatchRecord(ctx, patch(t), xdb.WriteOptions{IfVersion: &two})
		assertErrorIs(t, err, xdb.ErrNotFound)
	})
}

func TestKVPutRecord(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, prefsSchema())
	env.db.on("SELECT MAX(_version)", fakeResult{rows: [][]any{{int64(4)}}})

	rec := mustRecord(t, "prefs/u-1", xdb.Attr("theme", "dark"), xdb.Attr("gone", nil))
	got, err := env.store.PutRecord(ctx, rec, xdb.WriteOptions{})
	if err != nil {
		t.Fatalf("PutRecord: %v", err)
	}
	if got.Version() != 5 || !got.Updated().Equal(fixedNow) {
		t.Errorf("meta = %d %s", got.Version(), got.Updated())
	}

	assertLog(t, env.db.writes(), []string{
		"BEGIN",
		"SELECT MAX(_version) FROM prefs WHERE id = ?",
		"DELETE FROM prefs WHERE id = ?",
		"INSERT INTO prefs (id, attr, value, _version, _updated) VALUES (?, ?, ?, ?, ?)",
		"INSERT INTO _xdb_events (op, uri, version, data, ts) VALUES (?, ?, ?, ?, ?)",
		"COMMIT",
	})
}

func TestKVDeleteRecord(t *testing.T) {
	ctx := context.Background()

	env := newTestEnv(t, "?")
	env.db.define(t, prefsSchema())
	if err := env.store.DeleteRecord(ctx, mustURI(t, "prefs/u-1"), xdb.WriteOptions{}); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
	env.db.find(t, "DELETE FROM prefs WHERE id = ?")

	missing := newTestEnv(t, "?")
	missing.db.define(t, prefsSchema())
	missing.db.on("DELETE FROM prefs", fakeResult{affected: 0})
	err := missing.store.DeleteRecord(ctx, mustURI(t, "prefs/u-1"), xdb.WriteOptions{})
	assertErrorIs(t, err, xdb.ErrNotFound)
}

func TestKVDeleteField(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, prefsSchema())
	env.db.on("SELECT MAX(_version)", fakeResult{rows: [][]any{{int64(1)}}})

	if err := env.store.DeleteField(ctx, mustURI(t, "prefs/u-1#theme"), xdb.WriteOptions{}); err != nil {
		t.Fatalf("DeleteField: %v", err)
	}

	call := env.db.find(t, "DELETE FROM prefs WHERE id = ? AND attr IN")
	if !reflect.DeepEqual(call.args, []any{"u-1", "theme"}) {
		t.Errorf("args = %#v", call.args)
	}
	for _, q := range env.db.log() {
		if strings.HasPrefix(q, "INSERT INTO prefs") {
			t.Errorf("unexpected insert: %s", q)
		}
	}
}

func TestKVListRecords(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, prefsSchema())
	env.db.on("SELECT id, attr, value, _version, _updated FROM prefs", fakeResult{rows: [][]any{
		{"u-1", "size", "1", int64(1), tsText},
		{"u-1", "theme", `"dark"`, int64(1), tsText},
		{"u-2", "size", "3", int64(2), tsText},
		{"u-2", "theme", `"dark"`, int64(2), tsText},
		{"u-3", "theme", `"light"`, int64(1), tsText},
	}})

	filter := xdb.Eq("theme", "dark")
	page, err := env.store.ListRecords(ctx, mustURI(t, "prefs"), xdb.ListOptions{
		Filter:  &filter,
		OrderBy: []string{"-size"},
		Limit:   1,
	})
	if err != nil {
		t.Fatalf("ListRecords: %v", err)
	}

	call := env.db.find(t, "FROM prefs")
	if call.query != "SELECT id, attr, value, _version, _updated FROM prefs ORDER BY id ASC, attr ASC" {
		t.Errorf("query = %s", call.query)
	}

	if page.Total() != 2 || page.Len() != 1 || page.NextOffset() != 1 {
		t.Fatalf("page = total %d len %d next %d", page.Total(), page.Len(), page.NextOffset())
	}
	for rec := range page.All() {
		if rec.URI().ID() != "u-2" || rec.Version() != 2 {
			t.Errorf("first = %s v%d", rec.URI(), rec.Version())
		}
	}

	bad := xdb.Eq("x", struct{}{})
	_, err = env.store.ListRecords(ctx, mustURI(t, "prefs"), xdb.ListOptions{Filter: &bad})
	assertErrorIs(t, err, xdb.ErrInvalidFilter)
}
