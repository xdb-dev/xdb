package main

import (
	"context"
	"flag"
	"strconv"
	"strings"

	"github.com/xdb-dev/xdb"
)

// describeTopics lists the topics of xdb describe in display order.
var describeTopics = []struct {
	name    string
	summary string
}{
	{"commands", "the command tree with arguments and summaries"},
	{"<command>", "the flags of one command, e.g. xdb describe links"},
	{"schema", "declarative JSON schema format (fields, edges, mode, defaults)"},
	{"batch", "NDJSON op formats for xdb batch"},
	{"types", "value types, their JSON wire form, and their SQL columns"},
	{"filters", "JSON query operators for --filter in ls, scan, links, and watch"},
	{"errors", "error codes and exit codes"},
	{"--uri <schema>", "the live schema from the store"},
}

var valueTypes = []struct {
	name     string
	wire     string
	sqlite   string
	postgres string
	note     string
}{
	{"string", `"hello"`, "TEXT", "TEXT", "UTF-8 text"},
	{"int", "42", "INTEGER", "BIGINT", "signed 64-bit; a JSON number without a fraction"},
	{"float", "3.14", "REAL", "DOUBLE PRECISION", "IEEE 754"},
	{"bool", "true", "INTEGER (0|1)", "BOOLEAN", "true or false"},
	{"bytes", `"aGVsbG8="`, "BLOB", "BYTEA", "standard base64 string"},
	{"time", `"2026-12-19T10:00:00Z"`, "TEXT (RFC3339Nano)", "TIMESTAMPTZ", "RFC 3339 string, stored in UTC"},
	{"json", `{"a":[1,2]}`, "TEXT", "JSONB", "any JSON document; an object or array in a KV schema"},
}

var filterOps = []struct {
	op      string
	example string
	summary string
}{
	{"eq", `{"status":"published"} or {"status":{"eq":"published"}}`, "equal; a bare value means eq"},
	{"ne", `{"status":{"ne":"draft"}}`, "not equal"},
	{"gt", `{"views":{"gt":100}}`, "greater than"},
	{"gte", `{"views":{"gte":100}}`, "greater than or equal"},
	{"lt", `{"views":{"lt":100}}`, "less than"},
	{"lte", `{"views":{"lte":100}}`, "less than or equal"},
	{"in", `{"status":{"in":["published","review"]}}`, "equal to one of the values"},
	{"contains", `{"title":{"contains":"SQL"}}`, "string contains the substring (case-sensitive)"},
	{"icontains", `{"title":{"icontains":"sql"}}`, "string contains the substring (case-insensitive)"},
	{"starts_with", `{"title":{"starts_with":"How"}}`, "string starts with the prefix"},
	{"ends_with", `{"file":{"ends_with":".md"}}`, "string ends with the suffix"},
	{"is_null", `{"deleted":{"is_null":true}}`, "attribute is absent or null (false: present)"},
	{"$and", `{"$and":[{"a":1},{"b":2}]}`, "all terms match; sibling keys are ANDed too"},
	{"$or", `{"$or":[{"author":"u-1"},{"title":{"contains":"SQL"}}]}`, "any term matches"},
	{"$not", `{"$not":{"status":"draft"}}`, "the term does not match"},
}

var errorDocs = []struct {
	code    xdb.ErrorCode
	exit    int
	summary string
}{
	{xdb.CodeInvalidArgument, exitUsage, "bad command line (exit 2), or a bad URI, payload, or filter (exit 1)"},
	{xdb.CodeNotFound, exitError, "the namespace, schema, record, attribute, or link does not exist"},
	{xdb.CodeAlreadyExists, exitError, "the schema already exists"},
	{xdb.CodeConflict, exitError, "--if-version does not match the stored version"},
	{xdb.CodeUniqueViolation, exitError, "a unique field already holds the value"},
	{xdb.CodeSchemaViolation, exitError, "the write breaks the schema: kinds, required fields, or edges"},
	{xdb.CodeCrossNamespaceTx, exitError, "a batch touches more than one namespace"},
	{xdb.CodeDestructiveMigration, exitError, "the plan can drop data; rerun with --allow-destructive"},
	{xdb.CodeUnsupported, exitError, "the store does not support the operation"},
	{xdb.CodeNotImplemented, exitError, "the operation is not implemented yet"},
	{codeInternal, exitError, "an unexpected error"},
}

// newDescribeCommand returns the describe command. It is a function, not a
// variable, because describe reads the command tree that contains it.
func newDescribeCommand() command {
	return command{
		name:    "describe",
		args:    "[topic]",
		summary: "Describe commands, value types, filter operators, error codes, or a live schema",
		maxArgs: 2,
		setup: func(fs *flag.FlagSet) runFunc {
			uri := fs.String("uri", "", "describe the live schema at this URI")

			return func(ctx context.Context, a *app, args []string) error {
				if *uri != "" {
					return cmdSchemasGet.setup(flag.NewFlagSet("", flag.ContinueOnError))(ctx, a, []string{*uri})
				}

				topic := strings.Join(args, " ")
				switch topic {
				case "":
					return a.describeOverview()
				case "commands":
					return a.describeCommands()
				case "schema":
					return a.describeSchemaFormat()
				case "batch":
					return a.describeBatchFormat()
				case "types":
					return a.describeTypes()
				case "filters":
					return a.describeFilters()
				case "errors":
					return a.describeErrors()
				}

				if cmd, ok := findCommand(topic); ok {
					return a.describeCommand(cmd)
				}
				return usageErr("unknown topic %q: run xdb describe for the topics", topic)
			}
		},
	}
}

func (a *app) describeOverview() error {
	items := make([]any, 0, len(describeTopics))
	render := &table{header: []string{"TOPIC", "DESCRIBES"}}
	for _, t := range describeTopics {
		items = append(items, object{{"topic", t.name}, {"summary", t.summary}})
		render.add(t.name, t.summary)
	}
	return a.emitList(items, nil, func() *table { return render })
}

func (a *app) describeCommands() error {
	cmds := commands()
	items := make([]any, 0, len(cmds))
	render := &table{header: []string{"COMMAND", "USAGE", "SUMMARY"}}
	for _, c := range cmds {
		items = append(items, object{
			{"name", c.name},
			{"usage", c.usage()},
			{"summary", c.summary},
		})
		render.add(c.name, c.usage(), c.summary)
	}
	return a.emitList(items, nil, func() *table { return render })
}

func (a *app) describeCommand(cmd command) error {
	fs := flag.NewFlagSet(cmd.name, flag.ContinueOnError)
	(&app{}).registerGlobals(fs)
	cmd.setup(fs)

	flags := []any{}
	render := &table{header: []string{"FLAG", "DEFAULT", "USAGE"}}
	fs.VisitAll(func(f *flag.Flag) {
		name := "--" + f.Name
		if len(f.Name) == 1 {
			name = "-" + f.Name
		}
		flags = append(flags, object{
			{"flag", name},
			{"default", f.DefValue},
			{"usage", f.Usage},
		})
		render.add(name, f.DefValue, f.Usage)
	})

	result := object{
		{"name", cmd.name},
		{"usage", cmd.usage()},
		{"summary", cmd.summary},
		{"flags", flags},
	}
	return a.emit(result, func() *table { return render })
}

func (a *app) describeTypes() error {
	items := make([]any, 0, len(valueTypes))
	render := &table{header: []string{"TYPE", "JSON", "SQLITE", "POSTGRES", "NOTE"}}
	for _, t := range valueTypes {
		items = append(items, object{
			{"type", t.name},
			{"json", t.wire},
			{"sqlite", t.sqlite},
			{"postgres", t.postgres},
			{"note", t.note},
		})
		render.add(t.name, t.wire, t.sqlite, t.postgres, t.note)
	}
	return a.emitList(items, nil, func() *table { return render })
}

func (a *app) describeFilters() error {
	items := make([]any, 0, len(filterOps))
	render := &table{header: []string{"OPERATOR", "EXAMPLE", "MATCHES"}}
	for _, op := range filterOps {
		items = append(items, object{
			{"op", op.op},
			{"example", op.example},
			{"summary", op.summary},
		})
		render.add(op.op, op.example, op.summary)
	}
	return a.emitList(items, nil, func() *table { return render })
}

func (a *app) describeErrors() error {
	items := make([]any, 0, len(errorDocs))
	render := &table{header: []string{"CODE", "EXIT", "MEANING"}}
	for _, e := range errorDocs {
		items = append(items, object{
			{"code", e.code},
			{"exit", e.exit},
			{"summary", e.summary},
		})
		render.add(string(e.code), strconv.Itoa(e.exit), e.summary)
	}
	return a.emitList(items, nil, func() *table { return render })
}

func (a *app) describeSchemaFormat() error {
	keys := []struct {
		path    string
		values  string
		summary string
	}{
		{"name", `"posts" or "billing/invoices"`, "required in schema files; inferred from --uri in schemas create"},
		{"mode", `"strict" (default) | "kv"`, "strict declares typed columns; kv stores arbitrary attrs (no fields or single edges)"},
		{"description", "string", "optional schema description"},
		{"fields.<name>.type", "string|int|float|bool|bytes|time|json", "required field value type"},
		{"fields.<name>.required", "bool", "reject create/put when omitted or null"},
		{"fields.<name>.indexed", "bool", "create a backing index for filtering/sorting"},
		{"fields.<name>.unique", "bool", "enforce uniqueness across records in the schema"},
		{"fields.<name>.default", "JSON value matching type", "applied on put when omitted or null"},
		{"fields.<name>.renamed_from", "string", "hint for schema diff to rename an existing field"},
		{"edges.<name>.target", `"users" | "*"`, "target schema name in same namespace, or * for polymorphic"},
		{"edges.<name>.cardinality", `"many" (default) | "single"`, "single = 1:1/N:1 FK column; many = <schema>_edges table"},
		{"edges.<name>.required", "bool", "single edges only: reject create/put when omitted"},
	}

	items := make([]any, 0, len(keys))
	render := &table{header: []string{"KEY", "VALUES", "MEANING"}}
	for _, k := range keys {
		items = append(items, object{
			{"key", k.path},
			{"values", k.values},
			{"summary", k.summary},
		})
		render.add(k.path, k.values, k.summary)
	}
	return a.emitList(items, nil, func() *table { return render })
}

func (a *app) describeBatchFormat() error {
	ops := []struct {
		op      string
		example string
		summary string
	}{
		{"put", `{"op":"put","uri":"posts/p-1","data":{"title":"Hi","author":"u-1"},"if_version":1}`, "create or replace a record (if_version optional)"},
		{"patch", `{"op":"patch","uri":"posts/p-1","data":{"status":"published"},"if_version":1}`, "partial update; null unsets an attribute"},
		{"delete", `{"op":"delete","uri":"posts/p-1"}`, "delete a record (or uri#attr for one attribute)"},
		{"link", `{"op":"link","src":"posts/p-1","edge":"tags","dst":"tags/go","props":{"by":"ravi"}}`, "create or update an edge (uri/target aliases also accepted)"},
		{"unlink", `{"op":"unlink","src":"posts/p-1","edge":"tags","dst":"tags/go"}`, "remove an edge (uri/target aliases also accepted)"},
	}

	items := make([]any, 0, len(ops))
	render := &table{header: []string{"OP", "NDJSON LINE", "EFFECT"}}
	for _, o := range ops {
		items = append(items, object{
			{"op", o.op},
			{"example", o.example},
			{"summary", o.summary},
		})
		render.add(o.op, o.example, o.summary)
	}
	return a.emitList(items, nil, func() *table { return render })
}
