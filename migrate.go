package xdb

import (
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
)

// ChangeKind classifies a single schema migration step computed by [Store.Plan].
type ChangeKind string

const (
	ChangeCreateSchema ChangeKind = "create_schema"
	ChangeDropSchema   ChangeKind = "drop_schema"
	ChangeAlterSchema  ChangeKind = "alter_schema"
	ChangeAddField     ChangeKind = "add_field"
	ChangeDropField    ChangeKind = "drop_field"
	ChangeAlterField   ChangeKind = "alter_field"
	ChangeRenameField  ChangeKind = "rename_field"
	ChangeAddIndex     ChangeKind = "add_index"
	ChangeDropIndex    ChangeKind = "drop_index"
	ChangeAddEdge      ChangeKind = "add_edge"
	ChangeDropEdge     ChangeKind = "drop_edge"
	ChangeAlterEdge    ChangeKind = "alter_edge"
	ChangeAddRollup    ChangeKind = "add_rollup"
	ChangeDropRollup   ChangeKind = "drop_rollup"
)

// Change is an immutable description of one declarative schema diff step.
type Change struct {
	kind        ChangeKind
	schema      URI
	target      string // field, edge, index, or rollup name
	detail      string // human-readable summary
	destructive bool
}

// NewChange constructs an immutable [Change]. Drivers use it to build the
// steps of a [Plan].
func NewChange(
	kind ChangeKind,
	schema URI,
	target string,
	detail string,
	destructive bool,
) Change {
	return Change{
		kind:        kind,
		schema:      schema,
		target:      target,
		detail:      detail,
		destructive: destructive,
	}
}

func (c Change) Kind() ChangeKind  { return c.kind }
func (c Change) Schema() URI       { return c.schema }
func (c Change) Target() string    { return c.target }
func (c Change) Detail() string    { return c.detail }
func (c Change) Destructive() bool { return c.destructive }

// Plan is an immutable, single-namespace migration plan produced by
// [Store.Plan] comparing desired declarative [SchemaDef]s against the
// namespace's current state.
type Plan struct {
	ns      string
	changes []Change
	sql     []string             // backend-generated SQL statements for this namespace DB
	desired map[string]SchemaDef // populated by Store.Plan for non-MigrationDriver backends
}

// NewPlan constructs an immutable [Plan] for namespace ns. It copies changes
// and sql, so later changes to the caller's slices do not change the plan.
func NewPlan(ns string, changes []Change, sql []string) Plan {
	return Plan{
		ns:      ns,
		changes: slices.Clone(changes),
		sql:     slices.Clone(sql),
	}
}

// NS returns the target namespace for p (empty means default namespace).
func (p Plan) NS() string    { return p.ns }
func (p Plan) Len() int      { return len(p.changes) }
func (p Plan) IsEmpty() bool { return len(p.changes) == 0 }

// Changes iterates over the steps of p in order.
func (p Plan) Changes() iter.Seq[Change] {
	return func(yield func(Change) bool) {
		for _, c := range p.changes {
			if !yield(c) {
				return
			}
		}
	}
}

// HasDestructive reports whether any step in p can drop or rewrite existing data.
func (p Plan) HasDestructive() bool {
	for _, c := range p.changes {
		if c.destructive {
			return true
		}
	}
	return false
}

// SQL returns a fresh copy of the backend-specific SQL statements for p,
// suitable for previewing in `xdb schema diff` or writing to a migration file.
func (p Plan) SQL() []string {
	return slices.Clone(p.sql)
}

// DiffSchemas computes the pure semantic changes required to move from current
// to desired schemas within one namespace, independent of any storage backend.
// It matches schemas by name and ignores the namespace of their URIs.
//
// The result is sorted by schema name. Within one schema, a schema-level
// change comes first, then dropped [Index] and [IdempotencyKey] indexes, then
// field changes in field name order, then edge changes in edge name order,
// then added indexes, then rollup changes in rollup name order. A change of
// [PartitionBy], or of the mode to or from [ModeLog], drops and creates the
// schema.
//
// Safe changes keep every existing record valid: create a schema, add an
// optional field or a field with a default, add a plain index, drop an index,
// add an optional edge, relax Required, rename a field through
// [RenamedFrom] to a field of the same kind, change a description or a
// default, and add or drop a rollup. Destructive changes can lose data or fail on existing records:
// drop a schema, field, or edge, change a field kind or the schema mode, add
// Required without a default, add a unique index or an idempotency key to an
// existing schema, change the partition, and change an edge target or
// cardinality.
func DiffSchemas(current, desired []SchemaDef) []Change {
	cur := schemasByName(current)
	want := schemasByName(desired)

	names := slices.Sorted(maps.Keys(cur))
	for name := range want {
		if _, ok := cur[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	var changes []Change
	for _, name := range names {
		c, inCur := cur[name]
		d, inWant := want[name]

		switch {
		case !inCur:
			changes = append(changes, Change{
				kind:   ChangeCreateSchema,
				schema: d.uri,
				detail: "create schema " + name,
			})
		case !inWant:
			changes = append(changes, Change{
				kind:        ChangeDropSchema,
				schema:      c.uri,
				detail:      "drop schema " + name + " and all its records",
				destructive: true,
			})
		default:
			if note := recreateNote(c, d); note != "" {
				changes = append(changes, recreateSchema(d, note)...)
				continue
			}
			changes = append(changes, diffSchema(c, d)...)
		}
	}
	return changes
}

func schemasByName(defs []SchemaDef) map[string]SchemaDef {
	out := make(map[string]SchemaDef, len(defs))
	for _, d := range defs {
		out[d.uri.schema] = d
	}
	return out
}

// sortedUnion returns the keys of a and b in order, without duplicates.
func sortedUnion[A, B any](a map[string]A, b map[string]B) []string {
	keys := slices.Collect(maps.Keys(a))
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

func diffSchema(cur, want SchemaDef) []Change {
	var changes []Change

	var notes []string
	destructive := false
	if cur.Mode() != want.Mode() {
		notes = append(notes, fmt.Sprintf("mode %s -> %s", cur.Mode(), want.Mode()))
		destructive = true
	}
	if cur.description != want.description {
		notes = append(notes, "description")
	}
	if len(notes) > 0 {
		changes = append(changes, Change{
			kind:        ChangeAlterSchema,
			schema:      want.uri,
			detail:      "alter schema " + want.uri.schema + ": " + strings.Join(notes, ", "),
			destructive: destructive,
		})
	}

	dropIndexes, addIndexes := diffIndexes(cur, want)
	changes = append(changes, dropIndexes...)
	changes = append(changes, diffFields(cur, want)...)
	changes = append(changes, diffEdges(cur, want)...)
	changes = append(changes, addIndexes...)
	return append(changes, diffRollups(cur, want)...)
}

// fieldRenames maps each desired field name to the current field it renames.
// A [RenamedFrom] hint applies only when the new name is not a current field,
// the old name is a current field that is no longer desired, and both have
// the same kind.
func fieldRenames(cur, want SchemaDef) map[string]string {
	renames := map[string]string{}
	taken := map[string]bool{}

	for name, f := range want.Fields() {
		old := f.renamedFrom
		if old == "" {
			continue
		}

		_, newExists := cur.fields[name]
		oldField, oldExists := cur.fields[old]
		_, oldWanted := want.fields[old]
		sameKind := oldField.kind == f.kind

		applies := !newExists && oldExists && !oldWanted && !taken[old] && sameKind
		if !applies {
			continue
		}
		renames[name] = old
		taken[old] = true
	}
	return renames
}

func diffFields(cur, want SchemaDef) []Change {
	uri := want.uri
	renames := fieldRenames(cur, want)

	remaining := maps.Clone(cur.fields)
	for _, old := range renames {
		delete(remaining, old)
	}

	var changes []Change
	for _, name := range sortedUnion(remaining, want.fields) {
		cf, inCur := remaining[name]
		wf, inWant := want.fields[name]

		if old, ok := renames[name]; ok {
			changes = append(changes, Change{
				kind:   ChangeRenameField,
				schema: uri,
				target: name,
				detail: fmt.Sprintf("rename field %s -> %s", old, name),
			})
			cf = cur.fields[old]
			inCur = true
		}

		switch {
		case !inCur:
			changes = append(changes, addField(uri, name, wf)...)
		case !inWant:
			changes = append(changes, Change{
				kind:        ChangeDropField,
				schema:      uri,
				target:      name,
				detail:      "drop field " + name + " and its data",
				destructive: true,
			})
		default:
			changes = append(changes, alterField(uri, name, cf, wf)...)
		}
	}
	return changes
}

func addField(uri URI, name string, f FieldDef) []Change {
	needsBackfill := f.required && f.defVal.IsNull()

	detail := fmt.Sprintf("add field %s %s", name, f.kind)
	if f.required {
		detail += " required"
	}

	changes := []Change{{
		kind:        ChangeAddField,
		schema:      uri,
		target:      name,
		detail:      detail,
		destructive: needsBackfill,
	}}

	if f.indexed {
		changes = append(changes, addIndex(uri, name, f))
	}
	return changes
}

func addIndex(uri URI, name string, f FieldDef) Change {
	detail := "add index on " + name
	if f.unique {
		detail = "add unique index on " + name
	}
	return Change{
		kind:        ChangeAddIndex,
		schema:      uri,
		target:      name,
		detail:      detail,
		destructive: f.unique,
	}
}

func alterField(uri URI, name string, cf, wf FieldDef) []Change {
	var changes []Change

	var notes []string
	destructive := false
	if cf.kind != wf.kind {
		notes = append(notes, fmt.Sprintf("kind %s -> %s", cf.kind, wf.kind))
		destructive = true
	}
	if !cf.required && wf.required {
		notes = append(notes, "required")
		if wf.defVal.IsNull() {
			destructive = true
		}
	}
	if cf.required && !wf.required {
		notes = append(notes, "optional")
	}
	if cf.defVal != wf.defVal {
		notes = append(notes, "default")
	}
	if cf.description != wf.description {
		notes = append(notes, "description")
	}
	if len(notes) > 0 {
		changes = append(changes, Change{
			kind:        ChangeAlterField,
			schema:      uri,
			target:      name,
			detail:      "alter field " + name + ": " + strings.Join(notes, ", "),
			destructive: destructive,
		})
	}

	indexChanged := cf.indexed != wf.indexed || cf.unique != wf.unique
	if !indexChanged {
		return changes
	}
	if cf.indexed {
		changes = append(changes, Change{
			kind:   ChangeDropIndex,
			schema: uri,
			target: name,
			detail: "drop index on " + name,
		})
	}
	if wf.indexed {
		changes = append(changes, addIndex(uri, name, wf))
	}
	return changes
}

func diffEdges(cur, want SchemaDef) []Change {
	uri := want.uri

	var changes []Change
	for _, name := range sortedUnion(cur.edges, want.edges) {
		ce, inCur := cur.edges[name]
		we, inWant := want.edges[name]

		switch {
		case !inCur:
			requiredSingle := we.cardinality == Single && we.required
			changes = append(changes, Change{
				kind:        ChangeAddEdge,
				schema:      uri,
				target:      name,
				detail:      fmt.Sprintf("add %s edge %s -> %s", we.cardinality, name, we.target),
				destructive: requiredSingle,
			})
		case !inWant:
			changes = append(changes, Change{
				kind:        ChangeDropEdge,
				schema:      uri,
				target:      name,
				detail:      "drop edge " + name + " and its links",
				destructive: true,
			})
		default:
			if c, ok := alterEdge(uri, name, ce, we); ok {
				changes = append(changes, c)
			}
		}
	}
	return changes
}

func alterEdge(uri URI, name string, ce, we EdgeDef) (Change, bool) {
	var notes []string
	destructive := false
	if ce.target != we.target {
		notes = append(notes, fmt.Sprintf("target %s -> %s", ce.target, we.target))
		destructive = true
	}
	if ce.cardinality != we.cardinality {
		notes = append(notes, fmt.Sprintf("cardinality %s -> %s", ce.cardinality, we.cardinality))
		destructive = true
	}
	if !ce.required && we.required {
		notes = append(notes, "required")
		destructive = true
	}
	if ce.required && !we.required {
		notes = append(notes, "optional")
	}
	if ce.description != we.description {
		notes = append(notes, "description")
	}

	if len(notes) == 0 {
		return Change{}, false
	}
	return Change{
		kind:        ChangeAlterEdge,
		schema:      uri,
		target:      name,
		detail:      "alter edge " + name + ": " + strings.Join(notes, ", "),
		destructive: destructive,
	}, true
}

// ApplyOptions holds resolved options for [Store.Apply].
type ApplyOptions struct {
	AllowDestructive bool
	DryRun           bool
}

// ApplyOption configures [Store.Apply].
type ApplyOption interface {
	applyMigrate(*ApplyOptions)
}

// AllowDestructiveFlag permits destructive changes during [Store.Apply].
type AllowDestructiveFlag struct{}

func (AllowDestructiveFlag) applyMigrate(o *ApplyOptions) { o.AllowDestructive = true }

// DryRunFlag validates a [Plan] without modifying the store.
type DryRunFlag struct{}

func (DryRunFlag) applyMigrate(o *ApplyOptions) { o.DryRun = true }

// Typed option constants for [Store.Apply].
var (
	AllowDestructive AllowDestructiveFlag
	DryRun           DryRunFlag
)
