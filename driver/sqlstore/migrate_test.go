package sqlstore

import (
	"context"
	"strings"
	"testing"

	"github.com/xdb-dev/xdb"
)

func TestPlanSchemas(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")
	env.db.define(t, xdb.Schema("notes", xdb.Field("body", xdb.String)))
	env.db.define(t, xdb.Schema("old"))

	desired := []xdb.SchemaDef{
		xdb.Schema("notes", xdb.Field("body", xdb.String), xdb.Field("tag", xdb.String)),
		xdb.Schema("users", xdb.Field("name", xdb.String)),
	}

	plan, err := env.store.PlanSchemas(ctx, "", desired)
	if err != nil {
		t.Fatalf("PlanSchemas: %v", err)
	}

	var kinds []string
	for c := range plan.Changes() {
		kinds = append(kinds, string(c.Kind())+" "+c.Schema().Schema())
	}
	wantKinds := "add_field notes,drop_schema old,create_schema users"
	if strings.Join(kinds, ",") != wantKinds {
		t.Errorf("changes = %v, want %s", kinds, wantKinds)
	}
	if !plan.HasDestructive() {
		t.Error("plan must be destructive: it drops old")
	}

	stmts := plan.SQL()
	wantPrefixes := []string{
		"-- add_field notes tag",
		"DROP TABLE old",
		"CREATE TABLE users (...)",
		"INSERT INTO _xdb_schemas (name, revision, def) VALUES ('notes', 2, '{",
		"DELETE FROM _xdb_schemas WHERE name = 'old'",
		"INSERT INTO _xdb_schemas (name, revision, def) VALUES ('users', 1, '{",
	}
	if len(stmts) != len(wantPrefixes) {
		t.Fatalf("sql = %d statements, want %d:\n%s", len(stmts), len(wantPrefixes), strings.Join(stmts, "\n"))
	}
	for i, p := range wantPrefixes {
		if !strings.HasPrefix(stmts[i], p) {
			t.Errorf("sql[%d] = %s, want prefix %s", i, stmts[i], p)
		}
	}

	assertLog(t, env.db.writes(), nil)
}

func TestPlanSchemasRejects(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, "?")

	_, err := env.store.PlanSchemas(ctx, "", []xdb.SchemaDef{xdb.Schema("billing/invoices")})
	assertErrorIs(t, err, xdb.ErrCrossNamespaceTx)

	_, err = env.store.PlanSchemas(ctx, "", []xdb.SchemaDef{xdb.Schema("Bad")})
	assertErrorIs(t, err, xdb.ErrInvalidArgument)

	_, err = env.store.PlanSchemas(ctx, "", []xdb.SchemaDef{xdb.Schema("a"), xdb.Schema("a")})
	assertErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestApplyPlan(t *testing.T) {
	ctx := context.Background()

	safe := xdb.NewPlan("", []xdb.Change{
		xdb.NewChange(xdb.ChangeCreateSchema, mustURI(t, "users"), "", "create", false),
	}, []string{"CREATE TABLE users (...)", "INSERT INTO _xdb_schemas x"})

	destructive := xdb.NewPlan("", []xdb.Change{
		xdb.NewChange(xdb.ChangeDropSchema, mustURI(t, "old"), "", "drop", true),
	}, []string{"DROP TABLE old", "DELETE FROM _xdb_schemas WHERE name = 'old'"})

	t.Run("safe", func(t *testing.T) {
		env := newTestEnv(t, "?")
		if err := env.store.ApplyPlan(ctx, safe, xdb.ApplyOptions{}); err != nil {
			t.Fatalf("ApplyPlan: %v", err)
		}
		assertLog(t, env.db.log(), []string{"BEGIN", "CREATE TABLE users (...)", "INSERT INTO _xdb_schemas x", "COMMIT"})
	})

	t.Run("destructive needs allow", func(t *testing.T) {
		env := newTestEnv(t, "?")
		err := env.store.ApplyPlan(ctx, destructive, xdb.ApplyOptions{})
		assertErrorIs(t, err, xdb.ErrDestructiveMigration)
		assertLog(t, env.db.log(), nil)

		err = env.store.ApplyPlan(ctx, destructive, xdb.ApplyOptions{AllowDestructive: true})
		if err != nil {
			t.Fatalf("ApplyPlan: %v", err)
		}
		assertLog(t, env.db.log(), []string{"BEGIN", "DROP TABLE old", "DELETE FROM _xdb_schemas WHERE name = 'old'", "COMMIT"})
	})

	t.Run("dry run rolls back", func(t *testing.T) {
		env := newTestEnv(t, "?")
		if err := env.store.ApplyPlan(ctx, safe, xdb.ApplyOptions{DryRun: true}); err != nil {
			t.Fatalf("ApplyPlan: %v", err)
		}
		assertLog(t, env.db.log(), []string{"BEGIN", "CREATE TABLE users (...)", "INSERT INTO _xdb_schemas x", "ROLLBACK"})
	})

	t.Run("dry run still checks destructive", func(t *testing.T) {
		env := newTestEnv(t, "?")
		err := env.store.ApplyPlan(ctx, destructive, xdb.ApplyOptions{DryRun: true})
		assertErrorIs(t, err, xdb.ErrDestructiveMigration)
	})

	t.Run("failure rolls back", func(t *testing.T) {
		env := newTestEnv(t, "?")
		env.db.on("CREATE TABLE users", fakeResult{err: errFakeUnique})

		err := env.store.ApplyPlan(ctx, safe, xdb.ApplyOptions{})
		assertErrorIs(t, err, xdb.ErrUniqueViolation)
		assertLog(t, env.db.log(), []string{"BEGIN", "CREATE TABLE users (...)", "ROLLBACK"})
	})

	t.Run("runs on the plan namespace", func(t *testing.T) {
		env := newTestEnv(t, "?")
		plan := xdb.NewPlan("billing", []xdb.Change{
			xdb.NewChange(xdb.ChangeCreateSchema, mustURI(t, "xdb://billing/invoices"), "", "create", false),
		}, []string{"CREATE TABLE invoices (...)"})

		if err := env.store.ApplyPlan(ctx, plan, xdb.ApplyOptions{}); err != nil {
			t.Fatalf("ApplyPlan: %v", err)
		}
		assertLog(t, env.billing.log(), []string{"BEGIN", "CREATE TABLE invoices (...)", "COMMIT"})
		assertLog(t, env.db.log(), nil)
	})

	t.Run("empty plan", func(t *testing.T) {
		env := newTestEnv(t, "?")
		if err := env.store.ApplyPlan(ctx, xdb.NewPlan("", nil, nil), xdb.ApplyOptions{}); err != nil {
			t.Fatalf("ApplyPlan: %v", err)
		}
		assertLog(t, env.db.log(), nil)
	})

	t.Run("inside tx uses the tx", func(t *testing.T) {
		env := newTestEnv(t, "?")
		err := env.store.Tx(ctx, "", func(tx xdb.Driver) error {
			return tx.(*Store).ApplyPlan(ctx, safe, xdb.ApplyOptions{})
		})
		if err != nil {
			t.Fatalf("Tx: %v", err)
		}
		assertLog(t, env.db.log(), []string{"BEGIN", "CREATE TABLE users (...)", "INSERT INTO _xdb_schemas x", "COMMIT"})
	})
}
