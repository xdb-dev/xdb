package xdb

import (
	"iter"
	"maps"
	"slices"
)

// RollupMode controls when a [Rollup] table receives new records. RollupMode
// directly implements [RollupOption].
type RollupMode string

const (
	// RollupOnWrite updates the rollup inside each write transaction, so that
	// it always agrees with the records (default).
	RollupOnWrite RollupMode = "on_write"

	// RollupOnCompact fills the rollup of a [ModeLog] schema only in
	// [Store.Compact]. [Store.Aggregate] does not read it, because it lags
	// behind the records. Read its table with SQL.
	RollupOnCompact RollupMode = "on_compact"
)

func (m RollupMode) applyRollup(r *RollupDef) { r.mode = m }

// RollupOption configures a [RollupDef] constructed with [Rollup].
type RollupOption interface {
	applyRollup(*RollupDef)
}

func (g GroupSpec) applyRollup(r *RollupDef)   { r.groups = append(r.groups, g) }
func (o MetricSpecs) applyRollup(r *RollupDef) { r.metrics = append(r.metrics, o...) }

// RollupDef is an immutable description of one pre-aggregated table of a
// [SchemaDef].
type RollupDef struct {
	mode    RollupMode
	groups  []GroupSpec  // never mutated after construction
	metrics []MetricSpec // never mutated after construction
}

// Mode returns when the rollup receives new records.
func (r RollupDef) Mode() RollupMode { return r.mode }

// Groups iterates over the grouping keys in declaration order.
func (r RollupDef) Groups() iter.Seq[GroupSpec] { return slices.Values(r.groups) }

// Metrics iterates over the metrics in declaration order.
func (r RollupDef) Metrics() iter.Seq[MetricSpec] { return slices.Values(r.metrics) }

func (r RollupDef) equal(other RollupDef) bool {
	return r.mode == other.mode &&
		slices.Equal(r.groups, other.groups) &&
		slices.Equal(r.metrics, other.metrics)
}

// fields returns the attributes that the rollup reads.
func (r RollupDef) fields() []string {
	var out []string
	add := func(field string) {
		if attr, _, ok := SplitJSONPath(field); ok {
			field = attr
		}
		out = append(out, field)
	}

	for _, g := range r.groups {
		add(g.field)
	}
	for _, m := range r.metrics {
		add(m.field)
	}
	return out
}

type rollupDecl struct {
	name string
	def  RollupDef
}

func (o rollupDecl) applySchema(d *SchemaDef) { d.rollups[o.name] = o.def }

// Rollup declares a pre-aggregated table of a [ModeStrict] or [ModeLog] schema. SQL backends
// store it in <schema>_rollup_<name>, with one column for each alias, and
// [Store.Aggregate] reads it when it can answer a query:
//
//	xdb.Rollup("daily",
//		xdb.RollupOnWrite,
//		xdb.Bucket("at", xdb.BucketDay),
//		xdb.Group("path"),
//		xdb.Metrics(xdb.CountAll("views"), xdb.Sum("ms", "ms")),
//	)
//
// A rollup needs at least one [Group] or [Bucket] and at least one metric.
// Metrics must combine across writes: [CountAll], [Sum], [Min], and [Max].
// Nil options are ignored.
func Rollup(name string, opts ...RollupOption) SchemaOption {
	r := RollupDef{mode: RollupOnWrite}
	for _, opt := range opts {
		if opt != nil {
			opt.applyRollup(&r)
		}
	}
	return rollupDecl{name: name, def: r}
}

// Rollup returns the rollup called name.
func (d SchemaDef) Rollup(name string) (RollupDef, bool) { r, ok := d.rollups[name]; return r, ok }

// Rollups iterates over d's rollups in name order.
func (d SchemaDef) Rollups() iter.Seq2[string, RollupDef] {
	return func(yield func(string, RollupDef) bool) {
		for _, name := range slices.Sorted(maps.Keys(d.rollups)) {
			if !yield(name, d.rollups[name]) {
				return
			}
		}
	}
}

// maxRollupTable leaves room for the _key suffix of the index of the table.
const maxRollupTable = maxSQLName - len("_key")

// rollupTable returns the SQL table name of a rollup.
func rollupTable(schema, name string) string {
	return schema + "_rollup_" + name
}

// --- Validation ---

func validateRollup(d SchemaDef, name string, r RollupDef, report func(string, ...any)) {
	table := rollupTable(d.uri.schema, name)
	switch {
	case !isSQLName(name):
		report("rollup %q must match [a-z][a-z0-9_]*", name)
		return
	case name == "edges":
		report("rollup %q is reserved: the _edges suffix names edge tables", name)
	case len(table) > maxRollupTable:
		report("rollup %q: table name %s is longer than %d bytes", name, table, maxRollupTable)
	}

	if d.Mode() == ModeKV {
		report("kv schema %q must not declare rollups", d.uri.schema)
		return
	}
	if r.mode != RollupOnWrite && r.mode != RollupOnCompact {
		report("rollup %q mode %q must be %q or %q", name, r.mode, RollupOnWrite, RollupOnCompact)
	}
	if len(r.groups) == 0 {
		report("rollup %q needs at least one group or bucket", name)
	}
	if len(r.metrics) == 0 {
		report("rollup %q needs at least one metric", name)
	}

	columns := map[string]bool{}
	checkAlias := func(alias string) {
		switch {
		case !isSQLName(alias):
			report("rollup %q alias %q must match [a-z][a-z0-9_]*, because it names a column", name, alias)
		case columns[alias]:
			report("rollup %q uses alias %q twice", name, alias)
		}
		columns[alias] = true
	}

	for _, g := range r.groups {
		if problem := checkGroup(d, g); problem != "" {
			report("rollup %q: %s", name, problem)
		}
		checkAlias(g.alias)
	}
	for _, m := range r.metrics {
		combines := m.op != MetricAvg && m.op != MetricCountDistinct
		if !combines {
			report("rollup %q cannot store %s: use count, sum, min, or max", name, m.op)
		}
		if problem := checkMetric(d, m); problem != "" {
			report("rollup %q: %s", name, problem)
		}
		checkAlias(m.alias)
	}
}

// checkRollupTables rejects a schema whose table is also the table of a rollup
// of another schema in defs.
func checkRollupTables(defs []SchemaDef) error {
	byName := schemasByName(defs)
	for _, d := range defs {
		for name := range d.rollups {
			table := rollupTable(d.uri.schema, name)
			if _, clash := byName[table]; clash {
				return invalidArg(
					ErrInvalidArgument,
					d.uri.String(),
					"rollup %q needs table %s, which is also a schema",
					name,
					table,
				)
			}
		}
	}
	return nil
}

// --- Diff ---

// diffRollups returns the rollup changes from cur to want. A rollup holds only
// derived data, so no change is destructive. A rollup whose source field
// changed is dropped and built again.
func diffRollups(cur, want SchemaDef) []Change {
	var changes []Change
	for _, name := range sortedUnion(cur.rollups, want.rollups) {
		cr, inCur := cur.rollups[name]
		wr, inWant := want.rollups[name]

		unchanged := inCur && inWant && cr.equal(wr) && !rollupSourceChanged(cur, want, wr)
		if unchanged {
			continue
		}

		if inCur {
			changes = append(changes, Change{
				kind:   ChangeDropRollup,
				schema: want.uri,
				target: name,
				detail: "drop rollup " + name,
			})
		}
		if inWant {
			changes = append(changes, Change{
				kind:   ChangeAddRollup,
				schema: want.uri,
				target: name,
				detail: "add rollup " + name + " and fill it from the records",
			})
		}
	}
	return changes
}

// rollupSourceChanged reports whether a migration from cur to want can change
// the stored values of a field that r reads.
func rollupSourceChanged(cur, want SchemaDef, r RollupDef) bool {
	for _, name := range r.fields() {
		cf, wf := cur.fields[name], want.fields[name]
		cf.description, wf.description = "", ""
		cf.renamedFrom, wf.renamedFrom = "", ""

		ce, we := cur.edges[name], want.edges[name]
		ce.description, we.description = "", ""

		if cf != wf || ce != we {
			return true
		}
	}
	return false
}

// --- JSON ---

type rollupJSON struct {
	Mode    RollupMode   `json:"mode,omitempty"`
	Groups  []groupJSON  `json:"groups"`
	Metrics []metricJSON `json:"metrics"`
}

type groupJSON struct {
	Field  string     `json:"field"`
	Bucket TimeBucket `json:"bucket,omitempty"`
	As     string     `json:"as,omitempty"`
}

type metricJSON struct {
	Op    MetricOp `json:"op"`
	Field string   `json:"field,omitempty"`
	As    string   `json:"as"`
}

func (r RollupDef) toJSON() rollupJSON {
	out := rollupJSON{
		Mode:    r.mode,
		Groups:  make([]groupJSON, 0, len(r.groups)),
		Metrics: make([]metricJSON, 0, len(r.metrics)),
	}
	for _, g := range r.groups {
		out.Groups = append(out.Groups, groupJSON{
			Field:  g.field,
			Bucket: g.bucket,
			As:     g.alias,
		})
	}
	for _, m := range r.metrics {
		out.Metrics = append(out.Metrics, metricJSON{
			Op:    m.op,
			Field: m.field,
			As:    m.alias,
		})
	}
	return out
}

func (rj rollupJSON) rollupDef() RollupDef {
	r := RollupDef{mode: rj.Mode}
	if r.mode == "" {
		r.mode = RollupOnWrite
	}

	for _, gj := range rj.Groups {
		g := Group(gj.Field)
		if gj.Bucket != "" {
			g = Bucket(gj.Field, gj.Bucket)
		}
		if gj.As != "" {
			g.alias = gj.As
		}
		r.groups = append(r.groups, g)
	}
	for _, mj := range rj.Metrics {
		r.metrics = append(r.metrics, MetricSpec{
			op:    mj.Op,
			field: mj.Field,
			alias: mj.As,
		})
	}
	return r
}

var (
	_ RollupOption = GroupSpec{}
	_ RollupOption = MetricSpecs(nil)
	_ RollupOption = RollupOnWrite
)
