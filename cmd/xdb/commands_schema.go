package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

var cmdSchemaDiff = command{
	name:    "schema diff",
	summary: "Plan the changes from the store to the schema files in --dir",
	maxArgs: 0,
	setup: func(fs *flag.FlagSet) runFunc {
		src := addSchemaDirFlags(fs)
		name := fs.String("name", "", "write the plan to a migration file <timestamp>_<name>.sql")
		out := fs.String("out", "migrations", "directory of the migration file written by --name")

		return func(ctx context.Context, a *app, _ []string) error {
			if *name != "" && !slugPattern.MatchString(*name) {
				return usageErr("--name %q must match %s", *name, slugPattern)
			}

			plan, _, err := src.plan(ctx, a)
			if err != nil {
				return err
			}

			result := planObject(plan)
			if *name != "" && !plan.IsEmpty() {
				file, err := writeMigration(*out, *name, plan)
				if err != nil {
					return err
				}
				result = append(result, field{"file", file})
			}

			return a.emit(result, func() *table { return planTable(plan) })
		}
	},
}

var cmdSchemaApply = command{
	name:    "schema apply",
	summary: "Apply the schema files in --dir to the store",
	maxArgs: 0,
	setup: func(fs *flag.FlagSet) runFunc {
		src := addSchemaDirFlags(fs)
		dryRun := fs.Bool("dry-run", false, "check the plan and change nothing")
		destructive := fs.Bool("allow-destructive", false, "apply changes that can drop or rewrite data")

		return func(ctx context.Context, a *app, _ []string) error {
			plan, store, err := src.plan(ctx, a)
			if err != nil {
				return err
			}

			var opts []xdb.ApplyOption
			if *dryRun {
				opts = append(opts, xdb.DryRun)
			}
			if *destructive {
				opts = append(opts, xdb.AllowDestructive)
			}

			if err := store.Apply(ctx, plan, opts...); err != nil {
				return applyHint(err)
			}

			result := append(planObject(plan), field{"applied", !*dryRun})
			return a.emit(result, func() *table { return planTable(plan) })
		}
	},
}

// applyHint replaces the Go hint of a refused destructive plan with the CLI
// flag.
func applyHint(err error) error {
	xe, ok := errors.AsType[*xdb.Error](err)
	if !ok || xe.Code != xdb.CodeDestructiveMigration {
		return err
	}

	out := *xe
	out.Hint = "review the plan with xdb schema diff, then rerun with --allow-destructive"
	return &out
}

// slugPattern matches a migration name.
var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// schemaDir holds the flags that select the declarative schema files.
type schemaDir struct {
	dir string
	ns  string
}

func addSchemaDirFlags(fs *flag.FlagSet) *schemaDir {
	s := &schemaDir{}
	fs.StringVar(&s.dir, "dir", "schemas", "directory of declarative schema files (*.json)")
	fs.StringVar(&s.ns, "ns", "", "namespace of the schemas (default: the namespace in the files)")
	return s
}

// plan loads the schema files and plans them against the store.
func (s *schemaDir) plan(ctx context.Context, a *app) (xdb.Plan, *xdb.Store, error) {
	defs, err := loadSchemas(s.dir)
	if err != nil {
		return xdb.Plan{}, nil, err
	}

	ns := s.ns
	if ns == "" {
		ns = sharedNS(defs)
	}

	store, err := a.open()
	if err != nil {
		return xdb.Plan{}, nil, err
	}

	plan, err := store.Plan(ctx, ns, defs...)
	if err != nil {
		return xdb.Plan{}, nil, err
	}
	return plan, store, nil
}

// loadSchemas parses every *.json file in dir in name order.
func loadSchemas(dir string) ([]xdb.SchemaDef, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, usageErr("bad --dir %q: %v", dir, err)
	}
	if len(files) == 0 {
		return nil, usageErr("no schema files (*.json) in %q", dir)
	}
	slices.Sort(files)

	defs := make([]xdb.SchemaDef, 0, len(files))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, invalidArg("read %s: %v", file, err)
		}

		def, err := xdb.ParseSchemaJSON(data)
		if err != nil {
			return nil, invalidArg("%s: %s", file, messageOf(err))
		}
		defs = append(defs, def)
	}
	return defs, nil
}

// sharedNS returns the namespace of the first schema that names one. Plan
// rejects schemas of another namespace.
func sharedNS(defs []xdb.SchemaDef) string {
	for _, def := range defs {
		if ns := def.URI().NS(); ns != "" {
			return ns
		}
	}
	return ""
}

// writeMigration writes the steps and SQL of plan to
// <dir>/<timestamp>_<name>.sql and returns the file path.
func writeMigration(dir, name string, plan xdb.Plan) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create migration directory: %w", err)
	}

	stamp := time.Now().UTC().Format("20060102150405")
	file := filepath.Join(dir, stamp+"_"+name+".sql")

	var b strings.Builder
	fmt.Fprintf(&b, "-- xdb migration %s\n", name)
	fmt.Fprintf(&b, "-- namespace: %q\n", plan.NS())
	for c := range plan.Changes() {
		marker := ""
		if c.Destructive() {
			marker = " (destructive)"
		}
		fmt.Fprintf(&b, "-- %s %s %s%s: %s\n", c.Kind(), c.Schema(), c.Target(), marker, c.Detail())
	}
	for _, stmt := range plan.SQL() {
		b.WriteString("\n")
		b.WriteString(strings.TrimRight(stmt, "; \n"))
		b.WriteString(";\n")
	}

	if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
		return "", fmt.Errorf("write migration: %w", err)
	}
	return file, nil
}

var cmdSchemasCreate = command{
	name:    "schemas create",
	args:    "[--uri <uri>] [-]",
	summary: "Create one schema from flags or a JSON schema payload",
	maxArgs: 2,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "schema URI, e.g. posts or xdb://billing/invoices")
		mode := fs.String("mode", "", "schema mode: strict, kv, or log (default strict)")
		body := addPayloadFlags(fs)

		return func(ctx context.Context, a *app, args []string) error {
			data, rest, err := body.read(a, args)
			if err != nil {
				return err
			}
			raw, err := resolveURI(*uriFlag, rest, true, "xdb schemas create --uri <uri> [-] [flags]")
			if err != nil {
				return err
			}

			def, err := schemaFromArgs(raw, *mode, data)
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			uri := def.URI().String()
			_, err = store.GetSchema(ctx, uri)
			if err == nil {
				return &xdb.Error{
					Code:    xdb.CodeAlreadyExists,
					Message: "schema already exists",
					URI:     uri,
					Hint:    "change a schema with xdb schema apply",
					Err:     xdb.ErrAlreadyExists,
				}
			}
			if !errors.Is(err, xdb.ErrNotFound) {
				return err
			}

			if err := store.Define(ctx, def); err != nil {
				return err
			}

			created, err := store.GetSchema(ctx, uri)
			if err != nil {
				return err
			}
			return a.emit(created, func() *table { return schemaTable(created) })
		}
	},
}

// schemaURI parses raw as the URI of a schema.
func schemaURI(raw string) (xdb.URI, error) {
	u, err := xdb.ParseURI(raw)
	if err != nil {
		return xdb.URI{}, err
	}
	isSchema := u.Depth() == 2 && u.Attr() == ""
	if !isSchema {
		return xdb.URI{}, invalidArg("want a schema URI such as posts or xdb://ns/posts, got %q", raw)
	}
	return u, nil
}

// schemaFromArgs builds the schema named by raw from the mode flag and an
// optional JSON schema payload.
func schemaFromArgs(raw, mode string, data []byte) (xdb.SchemaDef, error) {
	u, err := schemaURI(raw)
	if err != nil {
		return xdb.SchemaDef{}, err
	}
	modes := []string{"", string(xdb.ModeStrict), string(xdb.ModeKV), string(xdb.ModeLog)}
	if !slices.Contains(modes, mode) {
		return xdb.SchemaDef{}, invalidArg("--mode %q must be strict, kv, or log", mode)
	}
	name := u.Schema()
	if u.NS() != "" {
		name = u.NS() + "/" + u.Schema()
	}

	obj := map[string]json.RawMessage{}
	if data != nil {
		obj, err = decodeObject(data)
		if err != nil {
			return xdb.SchemaDef{}, err
		}
	}

	if given, ok := obj["name"]; ok {
		var s string
		mismatch := json.Unmarshal(given, &s) != nil || s != name
		if mismatch {
			return xdb.SchemaDef{}, invalidArg("payload name %s does not match %q", given, name)
		}
	}

	obj["name"], _ = json.Marshal(name)
	if mode != "" {
		obj["mode"], _ = json.Marshal(mode)
	}

	doc, err := json.Marshal(obj)
	if err != nil {
		return xdb.SchemaDef{}, err
	}
	return xdb.ParseSchemaJSON(doc)
}

var cmdSchemasGet = command{
	name:    "schemas get",
	args:    "[--uri <uri>]",
	summary: "Print one schema",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "schema URI, e.g. posts or xdb://billing/invoices")

		return func(ctx context.Context, a *app, args []string) error {
			raw, err := resolveURI(*uriFlag, args, true, "xdb schemas get --uri <uri>")
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			def, err := store.GetSchema(ctx, raw)
			if err != nil {
				return err
			}
			return a.emit(def, func() *table { return schemaTable(def) })
		}
	},
}

var cmdSchemasList = command{
	name:    "schemas ls",
	args:    "[--ns <ns>]",
	summary: "List the schemas of a namespace (default namespace when omitted)",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		nsFlag := fs.String("ns", "", "namespace name or xdb://ns URI")

		return func(ctx context.Context, a *app, args []string) error {
			if *nsFlag != "" && len(args) > 0 {
				return usageErr("pass the namespace either with --ns or as a positional argument, not both")
			}
			ns := namespaceArg(*nsFlag)
			if ns == "" && len(args) == 1 {
				ns = namespaceArg(args[0])
			}
			return listSchemas(ctx, a, ns)
		}
	},
}

// namespaceArg accepts a namespace as "billing", "xdb://billing", or
// "xdb://billing/".
func namespaceArg(raw string) string {
	ns := strings.TrimPrefix(raw, "xdb://")
	return strings.TrimSuffix(ns, "/")
}

func listSchemas(ctx context.Context, a *app, ns string) error {
	store, err := a.open()
	if err != nil {
		return err
	}

	defs, err := store.ListSchemas(ctx, ns)
	if err != nil {
		return err
	}

	items := make([]any, 0, len(defs))
	for _, def := range defs {
		items = append(items, def)
	}
	return a.emitList(items, nil, func() *table { return schemasTable(defs) })
}

var cmdSchemasRemove = command{
	name:    "schemas rm",
	args:    "[--uri <uri>]",
	summary: "Delete one schema and its data",
	maxArgs: 1,
	setup: func(fs *flag.FlagSet) runFunc {
		uriFlag := fs.String("uri", "", "schema URI, e.g. posts or xdb://billing/invoices")

		return func(ctx context.Context, a *app, args []string) error {
			raw, err := resolveURI(*uriFlag, args, true, "xdb schemas rm --uri <uri>")
			if err != nil {
				return err
			}

			store, err := a.open()
			if err != nil {
				return err
			}

			if err := store.DeleteSchema(ctx, raw); err != nil {
				return err
			}
			return a.emitDeleted(raw)
		}
	},
}

// emitDeleted writes the result of a delete command.
func (a *app) emitDeleted(raw string) error {
	uri := raw
	if u, err := xdb.ParseURI(raw); err == nil {
		uri = u.String()
	}

	result := object{
		{"uri", uri},
		{"deleted", true},
	}
	return a.emit(result, func() *table {
		return &table{rows: [][]string{{"deleted " + uri}}}
	})
}

var cmdNamespacesList = command{
	name:    "namespaces ls",
	summary: "List the namespaces of the store",
	maxArgs: 0,
	setup: func(_ *flag.FlagSet) runFunc {
		return func(ctx context.Context, a *app, _ []string) error {
			return listNamespaces(ctx, a)
		}
	},
}

func listNamespaces(ctx context.Context, a *app) error {
	store, err := a.open()
	if err != nil {
		return err
	}

	nss, err := store.ListNamespaces(ctx)
	if err != nil {
		return err
	}

	items := make([]any, 0, len(nss))
	render := &table{header: []string{"NAMESPACE"}}
	for _, ns := range nss {
		items = append(items, ns)

		label := ns
		if label == "" {
			label = "(default)"
		}
		render.add(label)
	}
	return a.emitList(items, nil, func() *table { return render })
}
