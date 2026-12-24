package xdb

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func dailyRollup(opts ...RollupOption) SchemaOption {
	base := []RollupOption{
		RollupOnWrite,
		Bucket("at", BucketDay),
		Group("path"),
		Group("props.src", "src"),
		Metrics(CountAll("views"), Sum("ms", "ms"), Max("score", "top")),
	}
	return Rollup("daily", append(base, opts...)...)
}

func TestRollupDef(t *testing.T) {
	def := viewsSchema(dailyRollup())
	if err := def.Validate(); err != nil {
		t.Fatal(err)
	}

	r, ok := def.Rollup("daily")
	if !ok {
		t.Fatal("Rollup(daily) is missing")
	}
	if r.Mode() != RollupOnWrite {
		t.Errorf("Mode = %q", r.Mode())
	}

	groups := make([]string, 0, 2)
	metrics := make([]string, 0, 2)
	for g := range r.Groups() {
		groups = append(groups, g.Alias())
	}
	for m := range r.Metrics() {
		metrics = append(metrics, m.Alias())
	}
	if want := []string{"day", "path", "src"}; !slices.Equal(groups, want) {
		t.Errorf("Groups = %q, want %q", groups, want)
	}
	if want := []string{"views", "ms", "top"}; !slices.Equal(metrics, want) {
		t.Errorf("Metrics = %q, want %q", metrics, want)
	}
}

func TestRollupJSONRoundTrip(t *testing.T) {
	def := viewsSchema(dailyRollup(), Rollup("cold", RollupOnCompact, Group("path"), Metrics(CountAll("n"))))

	data, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `{"field":"at","bucket":"day","as":"day"}`) {
		t.Errorf("schema JSON has no bucket: %s", data)
	}

	back, err := ParseSchemaJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	if changes := DiffSchemas([]SchemaDef{def}, []SchemaDef{back}); len(changes) != 0 {
		t.Errorf("round trip changed the schema: %v", changes)
	}

	short, err := ParseSchemaJSON([]byte(`{
		"name": "views",
		"fields": {"path": {"type": "string"}},
		"rollups": {"p": {"groups": [{"field": "path"}], "metrics": [{"op": "count", "as": "n"}]}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	r, _ := short.Rollup("p")
	if r.Mode() != RollupOnWrite {
		t.Errorf("default mode = %q, want %q", r.Mode(), RollupOnWrite)
	}
}

func TestRollupValidate(t *testing.T) {
	count := Metrics(CountAll("n"))

	tests := []struct {
		name string
		def  SchemaDef
		want string
	}{
		{"bad name", viewsSchema(Rollup("Bad", Group("path"), count)), "must match"},
		{"reserved name", viewsSchema(Rollup("edges", Group("path"), count)), "reserved"},
		{"long table name", viewsSchema(Rollup(strings.Repeat("a", 60), Group("path"), count)), "longer than"},
		{"no groups", viewsSchema(Rollup("r", count)), "at least one group"},
		{"no metrics", viewsSchema(Rollup("r", Group("path"))), "at least one metric"},
		{"bad mode", viewsSchema(Rollup("r", RollupMode("x"), Group("path"), count)), "mode"},
		{"unknown field", viewsSchema(Rollup("r", Group("nope"), count)), "nope"},
		{"avg", viewsSchema(Rollup("r", Group("path"), Metrics(Avg("ms", "a")))), "avg"},
		{"count distinct", viewsSchema(Rollup("r", Group("path"), Metrics(CountDistinct("ms", "a")))), "count_distinct"},
		{"path without alias", viewsSchema(Rollup("r", Group("props.src"), count)), "alias"},
		{"duplicate alias", viewsSchema(Rollup("r", Group("path", "n"), count)), "twice"},
		{"kv", Schema("prefs", ModeKV, Rollup("r", Group("path"), count)), "kv"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.def.Validate()
			if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Validate = %v, want ErrInvalidArgument with %q", err, tt.want)
			}
		})
	}
}

func TestLogRollupValidate(t *testing.T) {
	def := func(r SchemaOption) SchemaDef {
		return Schema("events", ModeLog, Field("name", String), r)
	}
	good := def(Rollup("daily", Bucket("_ts", BucketDay), Group("name"), Metrics(CountAll("n"), Max("seq", "last"))))
	if err := good.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}

	for name, bad := range map[string]SchemaDef{
		"_updated":   def(Rollup("r", Bucket("_updated", BucketDay), Metrics(CountAll("n")))),
		"_version":   def(Rollup("r", Group("name"), Metrics(Max("_version", "v")))),
		"strict seq": viewsSchema(Rollup("r", Group("seq"), Metrics(CountAll("n")))),
		"strict _ts": viewsSchema(Rollup("r", Bucket("_ts", BucketDay), Metrics(CountAll("n")))),
	} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Validate(%s) = %v, want ErrInvalidArgument", name, err)
		}
	}
}

func TestDiffRollups(t *testing.T) {
	plain := viewsSchema()
	with := viewsSchema(dailyRollup())

	required := viewsSchema(dailyRollup(), Field("ms", Int, Default(IntVal(0))))
	described := viewsSchema(dailyRollup(), Field("ms", Int, Description("latency")))
	other := viewsSchema(Rollup("daily", Group("path"), Metrics(CountAll("n"))))

	tests := []struct {
		name string
		cur  SchemaDef
		want SchemaDef
		kind []ChangeKind
	}{
		{"add", plain, with, []ChangeKind{ChangeAddRollup}},
		{"drop", with, plain, []ChangeKind{ChangeDropRollup}},
		{"same", with, viewsSchema(dailyRollup()), nil},
		{"changed", with, other, []ChangeKind{ChangeDropRollup, ChangeAddRollup}},
		{"source field changed", with, required, []ChangeKind{ChangeAlterField, ChangeDropRollup, ChangeAddRollup}},
		{"source description changed", with, described, []ChangeKind{ChangeAlterField}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var kinds []ChangeKind
			for _, c := range DiffSchemas([]SchemaDef{tt.cur}, []SchemaDef{tt.want}) {
				kinds = append(kinds, c.Kind())
				if c.Destructive() {
					t.Errorf("%s is destructive", c.Detail())
				}
			}
			if !slices.Equal(kinds, tt.kind) {
				t.Errorf("changes = %q, want %q", kinds, tt.kind)
			}
		})
	}
}

func TestPlanRejectsRollupTableClash(t *testing.T) {
	store, err := Open(newFakeDriver())
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.Plan(t.Context(), "", viewsSchema(dailyRollup()), Schema("views_rollup_daily"))
	if !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("Plan error = %v, want ErrInvalidArgument", err)
	}
}
