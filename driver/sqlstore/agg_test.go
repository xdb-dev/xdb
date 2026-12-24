package sqlstore

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

func hitsSchema(opts ...xdb.SchemaOption) xdb.SchemaDef {
	base := []xdb.SchemaOption{
		xdb.Field("path", xdb.String),
		xdb.Field("ms", xdb.Int),
		xdb.Field("at", xdb.Time),
		xdb.Field("props", xdb.JSON),
	}
	return xdb.Schema("hits", append(base, opts...)...)
}

func dailyRollup(mode xdb.RollupMode) xdb.SchemaOption {
	return xdb.Rollup("daily",
		mode,
		xdb.Bucket("at", xdb.BucketDay),
		xdb.Group("path"),
		xdb.Metrics(xdb.CountAll("views"), xdb.Sum("ms", "ms"), xdb.Max("ms", "max_ms")),
	)
}

func aggOptions(filter *xdb.Filter, groups []xdb.GroupSpec, metrics ...xdb.MetricSpec) xdb.AggOptions {
	return xdb.AggOptions{
		Filter:  filter,
		GroupBy: groups,
		Metrics: metrics,
	}
}

func TestCompileJSONPath(t *testing.T) {
	const guard = " AND (string(props:a.b) IS NULL OR "

	tests := []struct {
		name   string
		filter xdb.Filter
		want   string
		args   []any
	}{
		{"eq", xdb.Eq("props.a.b", "x"), "(string(props:a.b) = $1" + guard + "is_string(props:a.b)))", []any{"x"}},
		{"float is a number", xdb.Gt("props.a.b", 1.5), "(int(props:a.b) > $1" + guard + "is_int(props:a.b)))", []any{1.5}},
		{"ne", xdb.Ne("props.a.b", true), "(bool(props:a.b) <> $1 OR (string(props:a.b) IS NOT NULL AND NOT is_bool(props:a.b)))", []any{true}},
		{"is null", xdb.IsNull("props.a.b", true), "string(props:a.b) IS NULL", nil},
		{
			"in groups kinds", xdb.In("props.a.b", 1, "x", 2.5),
			"((string(props:a.b) = ANY($1)" + guard + "is_string(props:a.b))) OR (int(props:a.b) = ANY($2)" + guard + "is_int(props:a.b))))",
			[]any{[]any{"x"}, []any{int64(1), 2.5}},
		},
		{"in nothing", xdb.In("props.a.b"), "string(props:a.b) <> string(props:a.b)", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, args, err := CompileFilter(newFakeDialect("$"), tc.filter, newLayout(hitsSchema()).resolver(""), nil)
			if err != nil {
				t.Fatalf("CompileFilter: %v", err)
			}
			if got != tc.want {
				t.Errorf("sql  = %s\nwant = %s", got, tc.want)
			}
			if !reflect.DeepEqual(args, tc.args) {
				t.Errorf("args = %#v, want %#v", args, tc.args)
			}
		})
	}

	for _, f := range []xdb.Filter{
		xdb.Eq("path.a", 1),
		xdb.Eq("nope.a", 1),
		xdb.Eq("props.a'b", 1),
		xdb.Eq("props.a", time.Now()),
		xdb.Eq("props.a", json.RawMessage(`{}`)),
		xdb.And(xdb.Contains("props.a", "x"), xdb.Eq("props..a", 1)),
	} {
		_, _, err := CompileFilter(newFakeDialect("$"), f, newLayout(hitsSchema()).resolver(""), nil)
		assertErrorIs(t, err, xdb.ErrInvalidFilter)
	}
}

func TestCompileFilterContinuesArgs(t *testing.T) {
	got, args, err := CompileFilter(newFakeDialect("$"), xdb.Eq("path", "/a"), newLayout(hitsSchema()).resolver(""), []any{"x"})
	if err != nil {
		t.Fatalf("CompileFilter: %v", err)
	}
	if got != "path = $2" || !reflect.DeepEqual(args, []any{"x", "/a"}) {
		t.Errorf("got %s with %#v", got, args)
	}
}

func TestAggregateRecordsSQL(t *testing.T) {
	env := newTestEnv(t, "$")
	env.db.define(t, hitsSchema())
	env.db.on("AS agg", fakeResult{
		cols: []string{"k0", "k1", "m0"},
		rows: [][]any{{time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), `"hn"`, int64(2)}},
	})

	filter := xdb.Eq("path", "/a")
	opts := aggOptions(&filter,
		[]xdb.GroupSpec{xdb.Bucket("at", xdb.BucketDay), xdb.Group("props.src", "src")},
		xdb.Sum("ms", "ms"),
	)
	opts.OrderBy = []string{"-ms"}
	opts.Limit = 5

	rows, err := env.store.AggregateRecords(context.Background(), mustURI(t, "hits"), opts)
	if err != nil {
		t.Fatalf("AggregateRecords: %v", err)
	}

	want := "SELECT k0, k1, m0 FROM (" +
		"SELECT bucket_day(at) AS k0, json(props:src) AS k1, CAST(SUM(ms) AS INT) AS m0" +
		" FROM hits WHERE path = $1 GROUP BY 1, 2) AS agg" +
		" ORDER BY m0 DESC NULLS LAST, k0 ASC NULLS FIRST," +
		" is_int(k1:) ASC NULLS FIRST, CASE WHEN is_int(k1:) THEN int(k1:) END ASC NULLS FIRST, string(k1:) ASC NULLS FIRST" +
		" LIMIT 5"
	if got := env.db.find(t, "AS agg").query; got != want {
		t.Errorf("query = %s\nwant  = %s", got, want)
	}

	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != `[{"day":"2026-03-01T00:00:00Z","src":"hn","ms":2}]` {
		t.Errorf("rows = %s", raw)
	}
}

func TestRollupRouting(t *testing.T) {
	midnight := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	day := xdb.Bucket("at", xdb.BucketDay)
	views := xdb.CountAll("n")

	tests := []struct {
		name    string
		filter  xdb.Filter
		groups  []xdb.GroupSpec
		metric  xdb.MetricSpec
		compact bool
		want    bool
	}{
		{name: "all groups", groups: []xdb.GroupSpec{day, xdb.Group("path", "p")}, metric: views, want: true},
		{name: "some groups", groups: []xdb.GroupSpec{day}, metric: xdb.Sum("ms", "x"), want: true},
		{name: "no groups", metric: xdb.Max("ms", "x"), want: true},
		{name: "filter on a group", filter: xdb.Or(xdb.Eq("path", "/a"), xdb.Not(xdb.StartsWith("path", "/b"))), metric: views, want: true},
		{name: "bucket bounds", filter: xdb.And(xdb.Gte("at", midnight), xdb.Lt("at", midnight.AddDate(0, 0, 7))), metric: views, want: true},
		{name: "bound inside a bucket", filter: xdb.Gte("at", midnight.Add(time.Hour)), metric: views},
		{name: "exclusive bound", filter: xdb.Gt("at", midnight), metric: views},
		{name: "filter on another field", filter: xdb.Gt("ms", 1), metric: views},
		{name: "filter on a path", filter: xdb.Eq("props.a", 1), metric: views},
		{name: "other bucket", groups: []xdb.GroupSpec{xdb.Bucket("at", xdb.BucketHour)}, metric: views},
		{name: "other group", groups: []xdb.GroupSpec{xdb.Group("ms")}, metric: views},
		{name: "other metric", metric: xdb.Avg("ms", "x")},
		{name: "on compact", metric: views, compact: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mode := xdb.RollupOnWrite
			if tc.compact {
				mode = xdb.RollupOnCompact
			}
			env := newTestEnv(t, "$")
			env.db.define(t, hitsSchema(dailyRollup(mode)))

			_, err := env.store.AggregateRecords(context.Background(), mustURI(t, "hits"), aggOptions(&tc.filter, tc.groups, tc.metric))
			if err != nil {
				t.Fatalf("AggregateRecords: %v", err)
			}

			query := env.db.find(t, "AS agg").query
			if got := strings.Contains(query, `FROM "hits_rollup_daily"`); got != tc.want {
				t.Errorf("reads the rollup = %v, want %v: %s", got, tc.want, query)
			}
		})
	}
}

func TestRollupDDL(t *testing.T) {
	const (
		table = `CREATE TABLE "hits_rollup_daily" (` + "\n" +
			`  "day" TIME,` + "\n" + `  "path" STRING,` + "\n" +
			`  "views" INT,` + "\n" + `  "ms" INT,` + "\n" + `  "max_ms" INT` + "\n)"
		index = `CREATE UNIQUE INDEX "hits_rollup_daily_key" ON "hits_rollup_daily" (` +
			`COALESCE("day", CAST('0001-01-01T00:00:00Z' AS TIME)), ("day" IS NULL), COALESCE("path", ''), ("path" IS NULL))`
		fill = `INSERT INTO "hits_rollup_daily" ("day", "path", "views", "ms", "max_ms")` +
			` SELECT bucket_day(at), path, COUNT(*), CAST(SUM(ms) AS INT), MAX(ms) FROM hits GROUP BY 1, 2`
		drop = `DROP TABLE IF EXISTS "hits_rollup_daily"`
	)
	plain, daily := hitsSchema(), hitsSchema(dailyRollup(xdb.RollupOnWrite))

	tests := []struct {
		name string
		cur  []xdb.SchemaDef
		want []xdb.SchemaDef
		sql  []string
	}{
		{"create", nil, []xdb.SchemaDef{daily}, []string{"CREATE TABLE hits (...)", table, index, fill}},
		{"add", []xdb.SchemaDef{plain}, []xdb.SchemaDef{daily}, []string{table, index, fill}},
		{"on compact", []xdb.SchemaDef{plain}, []xdb.SchemaDef{hitsSchema(dailyRollup(xdb.RollupOnCompact))}, []string{table, index}},
		{"drop", []xdb.SchemaDef{daily}, []xdb.SchemaDef{plain}, []string{drop}},
		{"drop schema", []xdb.SchemaDef{daily}, nil, []string{"DROP TABLE hits", drop}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, stmts, err := New(newFakeDialect("?")).planSQL(tc.cur, tc.want, nil, nil)
			if err != nil {
				t.Fatalf("planSQL: %v", err)
			}
			got := stmts[:len(stmts)-1] // the last statement writes the catalog
			if !reflect.DeepEqual(got, tc.sql) {
				t.Errorf("sql = %s\nwant = %s", strings.Join(got, "\n"), strings.Join(tc.sql, "\n"))
			}
		})
	}
}

func TestRollupWrite(t *testing.T) {
	ctx := context.Background()
	rec, err := xdb.NewRecord("hits/h-1", xdb.Attr("path", "/a"))
	if err != nil {
		t.Fatalf("NewRecord: %v", err)
	}

	put := func(t *testing.T, stale ...[]any) string {
		env := newTestEnv(t, "?")
		env.db.define(t, hitsSchema(dailyRollup(xdb.RollupOnWrite)))
		env.db.on("SELECT DISTINCT", fakeResult{cols: []string{"day", "path"}, rows: stale})
		env.db.on("INSERT INTO hits ", returning(1, "2026-03-01T00:00:00Z"))
		if _, err := env.store.PutRecord(ctx, rec, xdb.WriteOptions{}); err != nil {
			t.Fatalf("PutRecord: %v", err)
		}
		return strings.Join(env.db.writes(), "\n")
	}

	const upsert = `ON CONFLICT (COALESCE("day", CAST('0001-01-01T00:00:00Z' AS TIME)), ("day" IS NULL), COALESCE("path", ''), ("path" IS NULL))` +
		` DO UPDATE SET "views" = COALESCE("hits_rollup_daily"."views" + excluded."views"`
	const remove = `DELETE FROM "hits_rollup_daily"`

	inserted := put(t)
	if !strings.Contains(inserted, upsert) || strings.Contains(inserted, remove) {
		t.Errorf("a new record must only upsert:\n%s", inserted)
	}

	replaced := put(t, []any{"2026-03-01T00:00:00Z", nil})
	for _, want := range []string{
		upsert,
		remove,
		"at >= ? AND at < ? AND path IS NULL GROUP BY 1, 2",
	} {
		if !strings.Contains(replaced, want) {
			t.Errorf("a replaced record needs %q:\n%s", want, replaced)
		}
	}
}

// mergeDialect is a [fakeDialect] with [RollupMerger].
type mergeDialect struct{ *fakeDialect }

func (mergeDialect) MergeRollups() bool { return true }

func TestRollupMerge(t *testing.T) {
	schema := hitsSchema(dailyRollup(xdb.RollupOnWrite))
	store := New(mergeDialect{newFakeDialect("$")})

	_, stmts, err := store.planSQL(nil, []xdb.SchemaDef{schema}, nil, nil)
	if err != nil {
		t.Fatalf("planSQL: %v", err)
	}
	if ddl := strings.Join(stmts, "\n"); strings.Contains(ddl, "INDEX") {
		t.Errorf("a merged rollup has no index:\n%s", ddl)
	}

	rollups, err := store.analytics().writeRollups(newLayout(schema).analyticsTable())
	if err != nil {
		t.Fatalf("writeRollups: %v", err)
	}
	const want = `MERGE INTO "hits_rollup_daily" USING (` +
		`SELECT bucket_day(at), path, COUNT(*), CAST(SUM(ms) AS INT), MAX(ms) FROM hits WHERE id = $1 GROUP BY 1, 2` +
		`) AS excluded ("day", "path", "views", "ms", "max_ms")` +
		` ON "hits_rollup_daily"."day" IS NOT DISTINCT FROM excluded."day"` +
		` AND "hits_rollup_daily"."path" IS NOT DISTINCT FROM excluded."path"` +
		` WHEN MATCHED THEN UPDATE SET "views" = `
	got := rollups[0].addSQL("id = $1")
	if !strings.HasPrefix(got, want) {
		t.Errorf("sql  = %s\nwant = %s...", got, want)
	}
	const insert = ` WHEN NOT MATCHED THEN INSERT ("day", "path", "views", "ms", "max_ms")` +
		` VALUES (excluded."day", excluded."path", excluded."views", excluded."ms", excluded."max_ms")`
	if !strings.HasSuffix(got, insert) {
		t.Errorf("sql  = %s\nwant = ...%s", got, insert)
	}
}

// execLog is a [Querier] that records the statements of Exec.
type execLog struct {
	stmts []string
	args  []any
}

func (l *execLog) Exec(_ context.Context, query string, args ...any) error {
	l.stmts = append(l.stmts, query)
	l.args = append(l.args, args...)
	return nil
}

func (l *execLog) Query(context.Context, string, []any, []xdb.Kind, func([]any) error) error {
	return nil
}

func TestPruneLogRollups(t *testing.T) {
	const (
		cut     = "cut"     // deletes the buckets before the cutoff
		rebuild = "rebuild" // aggregates the records that are left
	)
	monday := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) // starts a month too
	tuesday := monday.AddDate(0, 0, 1)
	before := func(at time.Time) xdb.PruneOptions { return xdb.PruneOptions{BeforeTime: at} }
	bucket := func(b xdb.TimeBucket) []xdb.RollupOption {
		return []xdb.RollupOption{xdb.Bucket("_ts", b, "start"), xdb.Group("path")}
	}

	cases := []struct {
		name string
		keys []xdb.RollupOption
		opts xdb.PruneOptions
		want string
	}{
		{"day", bucket(xdb.BucketDay), before(tuesday), cut},
		{"day in another zone", bucket(xdb.BucketDay), before(tuesday.In(time.FixedZone("", 19800))), cut},
		{"local midnight", bucket(xdb.BucketDay), before(time.Date(2026, 6, 2, 0, 0, 0, 0, time.FixedZone("", 19800))), rebuild},
		{"within a day", bucket(xdb.BucketDay), before(tuesday.Add(12 * time.Hour)), rebuild},
		{"just after a day", bucket(xdb.BucketDay), before(tuesday.Add(1)), rebuild},
		{"hour", bucket(xdb.BucketHour), before(tuesday.Add(time.Hour)), cut},
		{"minute", bucket(xdb.BucketMinute), before(tuesday.Add(time.Minute)), cut},
		{"week", bucket(xdb.BucketWeek), before(monday), cut},
		{"within a week", bucket(xdb.BucketWeek), before(tuesday), rebuild},
		{"month", bucket(xdb.BucketMonth), before(monday), cut},
		{"within a month", bucket(xdb.BucketMonth), before(tuesday), rebuild},
		{
			"second bucket",
			[]xdb.RollupOption{xdb.Bucket("_ts", xdb.BucketMonth), xdb.Bucket("_ts", xdb.BucketDay, "start")},
			before(tuesday),
			cut,
		},
		{"seq", bucket(xdb.BucketDay), xdb.PruneOptions{BeforeSeq: 9}, rebuild},
		{"seq and time", bucket(xdb.BucketDay), xdb.PruneOptions{BeforeSeq: 9, BeforeTime: tuesday}, rebuild},
		{"no bucket", []xdb.RollupOption{xdb.Group("path")}, before(tuesday), rebuild},
		{"plain time group", []xdb.RollupOption{xdb.Group("_ts", "at")}, before(tuesday), rebuild},
		{"bucket of a field", []xdb.RollupOption{xdb.Bucket("at", xdb.BucketDay)}, before(tuesday), rebuild},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rollup := append([]xdb.RollupOption{xdb.Metrics(xdb.CountAll("n"))}, tc.keys...)
			def := hitsSchema(xdb.ModeLog, xdb.Rollup("r", rollup...))
			a := Analytics{Exprs: newFakeDialect("$")}
			var got execLog
			if err := a.PruneLog(t.Context(), &got, newLayout(def).analyticsTable(), tc.opts); err != nil {
				t.Fatalf("PruneLog: %v", err)
			}

			if tc.want == cut {
				want := []string{`DELETE FROM "hits_rollup_r" WHERE "start" < $1`}
				if !reflect.DeepEqual(got.stmts, want) {
					t.Errorf("statements = %q, want %q", got.stmts, want)
				}
				wantArgs := []any{tc.opts.BeforeTime.UTC()}
				if !reflect.DeepEqual(got.args, wantArgs) {
					t.Errorf("args = %v, want %v", got.args, wantArgs)
				}
				return
			}
			isRebuild := len(got.stmts) == 2 &&
				got.stmts[0] == `DELETE FROM "hits_rollup_r"` &&
				strings.HasPrefix(got.stmts[1], `INSERT INTO "hits_rollup_r"`)
			if !isRebuild {
				t.Errorf("statements = %q, want a rebuild", got.stmts)
			}
		})
	}
}
