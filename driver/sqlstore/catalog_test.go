package sqlstore

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/xdb-dev/xdb"
)

func schemaJSON(t *testing.T, def xdb.SchemaDef) string {
	t.Helper()

	raw, err := json.Marshal(def)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func TestGetSchema(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.billing.define(t, xdb.Schema("invoices", xdb.Field("total", xdb.Int)))

	got, err := env.store.GetSchema(ctx, mustURI(t, "posts"))
	if err != nil {
		t.Fatalf("GetSchema: %v", err)
	}
	if got.URI().String() != "xdb:///posts" {
		t.Errorf("uri = %s", got.URI())
	}
	if got.Revision() != 1 {
		t.Errorf("revision = %d, want 1", got.Revision())
	}
	if _, ok := got.Edge("author"); !ok {
		t.Error("edge author missing")
	}

	inv, err := env.store.GetSchema(ctx, mustURI(t, "xdb://billing/invoices"))
	if err != nil {
		t.Fatalf("GetSchema billing: %v", err)
	}
	if inv.URI().String() != "xdb://billing/invoices" {
		t.Errorf("uri = %s, want xdb://billing/invoices", inv.URI())
	}

	_, err = env.store.GetSchema(ctx, mustURI(t, "missing"))
	assertErrorIs(t, err, xdb.ErrNotFound)
}

func TestListSchemas(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())
	env.db.define(t, xdb.Schema("authors"))

	defs, err := env.store.ListSchemas(ctx, "")
	if err != nil {
		t.Fatalf("ListSchemas: %v", err)
	}

	var names []string
	for _, d := range defs {
		names = append(names, d.URI().Schema())
	}
	if strings.Join(names, ",") != "authors,posts" {
		t.Errorf("names = %v", names)
	}
}

func TestDefineSchema(t *testing.T) {
	ctx := context.Background()

	t.Run("create", func(t *testing.T) {
		env := newTestEnv(t, "?")
		def := postsSchema()

		if err := env.store.DefineSchema(ctx, def); err != nil {
			t.Fatalf("DefineSchema: %v", err)
		}

		writes := env.db.writes()
		assertLog(t, writes[:3], []string{"BEGIN", "CREATE TABLE posts (...)", "CREATE TABLE posts_edges (...)"})
		upsert := writes[3]
		if !strings.HasPrefix(upsert, "INSERT INTO _xdb_schemas (name, revision, def) VALUES ('posts', 1, '{") {
			t.Errorf("catalog upsert = %s", upsert)
		}
		if !strings.HasSuffix(upsert, "ON CONFLICT (name) DO UPDATE SET revision = excluded.revision, def = excluded.def") {
			t.Errorf("catalog upsert = %s", upsert)
		}
		if writes[4] != "COMMIT" {
			t.Errorf("last = %s", writes[4])
		}
		if n := env.dialect.afterWriteCount(); n != 0 {
			t.Errorf("AfterWriteTx = %d, want 0 for schema changes", n)
		}
	})

	t.Run("alter bumps revision", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, xdb.Schema("notes", xdb.Field("body", xdb.String)))

		want := xdb.Schema("notes",
			xdb.Field("body", xdb.String),
			xdb.Field("summary", xdb.String),
		)
		if err := env.store.DefineSchema(ctx, want); err != nil {
			t.Fatalf("DefineSchema: %v", err)
		}

		writes := env.db.writes()
		if writes[1] != "-- add_field notes summary" {
			t.Errorf("ddl = %q", writes[1])
		}
		if !strings.Contains(writes[2], "VALUES ('notes', 2, '{") {
			t.Errorf("catalog upsert = %s", writes[2])
		}
	})

	t.Run("unchanged writes nothing", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.define(t, postsSchema())

		if err := env.store.DefineSchema(ctx, postsSchema()); err != nil {
			t.Fatalf("DefineSchema: %v", err)
		}
		assertLog(t, env.db.writes(), []string{"BEGIN", "COMMIT"})
	})

	t.Run("invalid", func(t *testing.T) {
		env := newTestEnv(t, "?")
		err := env.store.DefineSchema(ctx, xdb.Schema("Bad"))
		assertErrorIs(t, err, xdb.ErrInvalidArgument)
		assertLog(t, env.db.log(), nil)
	})

	t.Run("quotes literals", func(t *testing.T) {
		env := newTestEnv(t, "?")
		def := xdb.Schema("notes", xdb.Description("it's"))

		if err := env.store.DefineSchema(ctx, def); err != nil {
			t.Fatalf("DefineSchema: %v", err)
		}
		upsert := env.db.find(t, "INSERT INTO _xdb_schemas").query
		if !strings.Contains(upsert, `"description":"it''s"`) {
			t.Errorf("catalog upsert = %s", upsert)
		}
	})
}

func TestDeleteSchema(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, postsSchema())

	if err := env.store.DeleteSchema(ctx, mustURI(t, "posts")); err != nil {
		t.Fatalf("DeleteSchema: %v", err)
	}
	assertLog(t, env.db.writes(), []string{
		"BEGIN",
		"DROP TABLE posts",
		"DELETE FROM _xdb_schemas WHERE name = 'posts'",
		"COMMIT",
	})

	err := env.store.DeleteSchema(ctx, mustURI(t, "missing"))
	assertErrorIs(t, err, xdb.ErrNotFound)
}

func TestCatalogRoundTrip(t *testing.T) {
	def := xdb.Schema("billing/invoices",
		xdb.Description("Invoices"),
		xdb.Field("total", xdb.Int, xdb.Required),
	)

	stmt, err := catalogUpsert(def, 3)
	if err != nil {
		t.Fatalf("catalogUpsert: %v", err)
	}
	if !strings.Contains(stmt, `VALUES ('invoices', 3, '{`) {
		t.Errorf("stmt = %s", stmt)
	}
	if !strings.Contains(stmt, `"name":"invoices"`) || !strings.Contains(stmt, `"revision":3`) {
		t.Errorf("stmt = %s", stmt)
	}

	start := strings.Index(stmt, "'{") + 1
	end := strings.LastIndex(stmt, "}'") + 1
	stored := strings.ReplaceAll(stmt[start:end], "''", "'")

	got, err := parseCatalogDef("billing", "invoices", 3, []byte(stored))
	if err != nil {
		t.Fatalf("parseCatalogDef: %v", err)
	}
	if got.URI().String() != "xdb://billing/invoices" || got.Revision() != 3 {
		t.Errorf("got %s rev %d", got.URI(), got.Revision())
	}
	if schemaJSON(t, got) == "" {
		t.Error("empty schema JSON")
	}
}
