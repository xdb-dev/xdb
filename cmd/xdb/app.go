package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/postgres"
	"github.com/xdb-dev/xdb/driver/sqlite"
)

// Exit codes of [Run].
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

// envStore names the environment variable that selects the store when
// --store is absent.
const envStore = "XDB_STORE"

// Markers of a DuckDB store in a store target.
const (
	duckDBScheme = "duckdb://"
	duckDBExt    = ".duckdb"
	sqliteExt    = ".db"
)

// Store kinds returned by [storeTarget].
const (
	kindSQLite   = "sqlite"
	kindPostgres = "postgres"
	kindDuckDB   = "duckdb"
	kindRemote   = "remote"
)

// runFunc runs a command with its positional arguments.
type runFunc func(ctx context.Context, a *app, args []string) error

// command is one entry of the command tree. setup registers the flags of the
// command on fs and returns the function that runs it.
type command struct {
	name    string
	args    string
	summary string
	minArgs int
	maxArgs int
	setup   func(fs *flag.FlagSet) runFunc
}

func (c command) usage() string {
	if c.args == "" {
		return "xdb " + c.name + " [flags]"
	}
	return "xdb " + c.name + " " + c.args + " [flags]"
}

// groups are the command words that take a subcommand.
var groups = map[string]bool{
	"schema":     true,
	"schemas":    true,
	"namespaces": true,
}

// commands returns the command tree in display order.
func commands() []command {
	return []command{
		cmdSchemaDiff,
		cmdSchemaApply,
		cmdSchemasCreate,
		cmdSchemasGet,
		cmdSchemasList,
		cmdSchemasRemove,
		cmdNamespacesList,
		cmdGet,
		cmdList,
		cmdScan,
		cmdCount,
		cmdAgg,
		cmdPut,
		cmdPatch,
		cmdRemove,
		cmdAppend,
		cmdPrune,
		cmdCompact,
		cmdLink,
		cmdUnlink,
		cmdLinks,
		cmdWalk,
		cmdWatch,
		cmdBatch,
		cmdServe,
		newDescribeCommand(),
	}
}

func findCommand(name string) (command, bool) {
	for _, c := range commands() {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// app holds the I/O streams, the global flags, and the lazily opened store of
// one CLI run.
type app struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer

	override  xdb.Driver
	storeFlag string
	output    string

	store *xdb.Store
}

// Run executes the xdb CLI with args (without the program name) and returns
// the process exit code.
//
// A non-nil drv replaces the store selected by --store or XDB_STORE, so tests
// can run the CLI against any [xdb.Driver]. Run does not close drv.
func Run(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	drv xdb.Driver,
) int {
	a := &app{
		stdin:    stdin,
		stdout:   stdout,
		stderr:   stderr,
		override: drv,
	}
	defer a.close()

	err := a.run(ctx, args)
	return a.report(err)
}

func (a *app) run(ctx context.Context, args []string) error {
	global := a.flagSet("xdb")
	rest, err := parseLeading(global, args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(a.stdout, overview())
		return nil
	}
	if err != nil {
		return usageErr("%v", err)
	}

	if len(rest) == 0 {
		fmt.Fprint(a.stderr, overview())
		return errSilentUsage
	}
	if rest[0] == "help" {
		fmt.Fprint(a.stdout, overview())
		return nil
	}

	cmd, cmdArgs, err := resolve(rest)
	if err != nil {
		return err
	}
	return a.runCommand(ctx, cmd, cmdArgs)
}

// resolve finds the command named by the first one or two words of args.
func resolve(args []string) (command, []string, error) {
	name := args[0]
	rest := args[1:]

	if groups[name] {
		if len(rest) == 0 {
			return command{}, nil, usageErr("%q needs a subcommand", name)
		}
		name += " " + rest[0]
		rest = rest[1:]
	}

	cmd, ok := findCommand(name)
	if !ok {
		return command{}, nil, usageErr("unknown command %q", name)
	}
	return cmd, rest, nil
}

func (a *app) runCommand(ctx context.Context, cmd command, args []string) error {
	fs := a.flagSet(cmd.name)
	runner := cmd.setup(fs)

	positional, err := parseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(a.stdout, commandHelp(cmd))
		return nil
	}
	if err != nil {
		return usageErr("%v", err)
	}

	tooFew := len(positional) < cmd.minArgs
	tooMany := cmd.maxArgs >= 0 && len(positional) > cmd.maxArgs
	if tooFew || tooMany {
		return usageErr("usage: %s", cmd.usage())
	}

	if _, err := a.format(); err != nil {
		return err
	}
	return runner(ctx, a, positional)
}

// flagSet returns a silent flag set with the global flags registered.
func (a *app) flagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	a.registerGlobals(fs)
	return fs
}

// parseLeading parses the flags before the first positional argument.
func parseLeading(fs *flag.FlagSet, args []string) ([]string, error) {
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return fs.Args(), nil
}

// parseInterleaved parses flags that appear before, between, or after the
// positional arguments, and returns the positional arguments in order. The
// "-" token is positional. Every argument after "--" is positional.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}

		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}

		consumed := len(args) - len(rest)
		stoppedAtDashes := consumed > 0 && args[consumed-1] == "--"
		if stoppedAtDashes {
			return append(positional, rest...), nil
		}

		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// open returns the store of this run. It opens the store on first use.
func (a *app) open() (*xdb.Store, error) {
	if a.store != nil {
		return a.store, nil
	}

	drv, err := a.driver()
	if err != nil {
		return nil, err
	}

	store, err := xdb.Open(drv)
	if err != nil {
		return nil, err
	}
	a.store = store
	return store, nil
}

func (a *app) driver() (xdb.Driver, error) {
	if a.override != nil {
		return a.override, nil
	}

	kind, target, err := storeTarget(a.storeFlag)
	if err != nil {
		return nil, err
	}

	switch kind {
	case kindPostgres:
		return postgres.Open(target)
	case kindDuckDB:
		return openDuckDB(target)
	case kindRemote:
		return nil, &xdb.Error{
			Code:    xdb.CodeUnsupported,
			Message: "remote stores are not supported: " + target,
			Hint:    "pass a SQLite path, a duckdb:// path, or a postgres:// DSN with --store",
			Err:     xdb.ErrUnsupported,
		}
	default:
		return sqlite.Open(target)
	}
}

// close closes the opened store. It leaves an injected driver open.
func (a *app) close() {
	if a.store == nil || a.override != nil {
		return
	}
	_ = a.store.Close()
}

// storeTarget resolves the store from flagValue, then XDB_STORE, then the
// default ~/.xdb/data. It returns the store kind and its path or DSN.
//
// A path is a DuckDB store when it has the duckdb:// scheme or the .duckdb
// extension, or when it is a directory that [holdsDuckDB]. Any other path is
// a SQLite store.
func storeTarget(flagValue string) (string, string, error) {
	target := flagValue
	if target == "" {
		target = os.Getenv(envStore)
	}
	if target == "" {
		target = "~/.xdb/data"
	}

	isPostgres := strings.HasPrefix(target, "postgres://") || strings.HasPrefix(target, "postgresql://")
	isRemote := strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://")

	switch {
	case isPostgres:
		return kindPostgres, target, nil
	case isRemote:
		return kindRemote, target, nil
	}

	target, hasScheme := strings.CutPrefix(target, duckDBScheme)
	path, err := expandHome(target)
	if err != nil {
		return "", "", err
	}

	isDuckFile := strings.EqualFold(filepath.Ext(path), duckDBExt)
	if hasScheme || isDuckFile || holdsDuckDB(path) {
		return kindDuckDB, path, nil
	}
	return kindSQLite, path, nil
}

// holdsDuckDB reports whether path is a directory with at least one .duckdb
// file and no .db file.
func holdsDuckDB(path string) bool {
	entries, err := os.ReadDir(path)
	if err != nil {
		return false
	}

	found := false
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		switch filepath.Ext(e.Name()) {
		case sqliteExt:
			return false
		case duckDBExt:
			found = true
		}
	}
	return found
}

func expandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
}

// overview returns the top-level help text.
func overview() string {
	var b strings.Builder
	b.WriteString("Usage: xdb [--store <path|dsn>] [-o json|ndjson|table] <command> [args] [flags]\n\n")
	b.WriteString("xdb opens the store directly. The default store is ~/.xdb/data.\n\n")
	b.WriteString("Commands:\n")
	for _, c := range commands() {
		fmt.Fprintf(&b, "  %-16s %s\n", c.name, c.summary)
	}
	b.WriteString("\nRun \"xdb <command> --help\" for the flags of a command.\n")
	b.WriteString("Run \"xdb describe\" for value types, filter operators, and error codes.\n")
	return b.String()
}

// commandHelp returns the help text of cmd.
func commandHelp(cmd command) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Usage: %s\n\n%s\n\nFlags:\n", cmd.usage(), cmd.summary)

	fs := flag.NewFlagSet(cmd.name, flag.ContinueOnError)
	fs.SetOutput(&b)
	(&app{}).registerGlobals(fs)
	cmd.setup(fs)
	fs.PrintDefaults()
	return b.String()
}

// registerGlobals registers the global flags on fs. A flag keeps the value
// that an earlier flag set gave it.
func (a *app) registerGlobals(fs *flag.FlagSet) {
	storeUsage := "store: SQLite directory or file, duckdb:// directory or file, .duckdb file, or postgres:// DSN (env " + envStore + ")"
	fs.StringVar(&a.storeFlag, "store", a.storeFlag, storeUsage)
	fs.StringVar(&a.output, "output", a.output, "output format: json, ndjson, or table")
	fs.StringVar(&a.output, "o", a.output, "shorthand for --output")
}
