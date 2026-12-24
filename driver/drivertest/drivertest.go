package drivertest

import (
	"context"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// Factory returns a new, empty [xdb.Driver]. The suite calls it once for each
// subtest, wraps the driver in an [xdb.Store], and closes the store when the
// subtest ends. Register extra cleanup, such as dropping a database, with
// t.Cleanup.
type Factory func(t *testing.T) xdb.Driver

// SuiteOptions describes the limits of a backend. The zero value describes a
// multi-namespace backend that stores times with nanosecond precision.
type SuiteOptions struct {
	// SingleNamespace marks a driver that serves only the default namespace,
	// such as a SQLite ":memory:" or single-file store. The suite then skips
	// the multi-namespace subtests and checks that a named namespace is
	// rejected.
	SingleNamespace bool

	// TimePrecision is the finest time resolution that the backend stores,
	// such as time.Microsecond for Postgres TIMESTAMPTZ. The suite truncates
	// the expected times to it. Zero means nanoseconds.
	TimePrecision time.Duration

	// WatchTimeout bounds each wait for a watch event. Zero means 10 seconds.
	WatchTimeout time.Duration

	// SetClock replaces the clock that drv stamps records with. The suite uses
	// it to append to several time partitions of a [xdb.ModeLog] schema, and
	// skips those subtests when it is nil.
	SetClock func(drv xdb.Driver, now func() time.Time)
}

const defaultWatchTimeout = 10 * time.Second

func (o SuiteOptions) withDefaults() SuiteOptions {
	if o.WatchTimeout <= 0 {
		o.WatchTimeout = defaultWatchTimeout
	}
	return o
}

// Run runs the full conformance suite against drivers from newDriver with the
// default [SuiteOptions].
func Run(t *testing.T, newDriver Factory) {
	t.Helper()
	RunWithOptions(t, newDriver, SuiteOptions{})
}

// RunWithOptions runs the full conformance suite against drivers from
// newDriver, adjusted to the backend limits in opts.
func RunWithOptions(t *testing.T, newDriver Factory, opts SuiteOptions) {
	t.Helper()
	if newDriver == nil {
		t.Fatal("drivertest: Factory must not be nil")
	}

	h := &harness{
		newDriver: newDriver,
		opts:      opts.withDefaults(),
	}

	suites := []struct {
		name string
		run  func(*testing.T)
	}{
		{"Schemas", h.testSchemas},
		{"Records", h.testRecords},
		{"BatchGet", h.testBatchGet},
		{"BatchWrite", h.testBatchWrite},
		{"KVSchemas", h.testKVSchemas},
		{"Edges", h.testEdges},
		{"Filters", h.testFilters},
		{"Cursors", h.testCursors},
		{"Analytics", h.testAnalytics},
		{"Rollups", h.testRollups},
		{"Tx", h.testTx},
		{"Migrations", h.testMigrations},
		{"Watch", h.testWatch},
		{"WatchLogs", h.testWatchLogs},
		{"Logs", h.testLogs},
		{"Collection", h.testCollection},
		{"Concurrency", h.testConcurrency},
	}
	for _, s := range suites {
		t.Run(s.name, s.run)
	}
}

// harness carries the factory and options to every suite.
type harness struct {
	newDriver Factory
	opts      SuiteOptions
}

// env is one fresh store for one subtest. Its methods take the *testing.T of
// the caller, so nested subtests can share one env.
type env struct {
	ctx   context.Context
	drv   xdb.Driver
	store *xdb.Store
	opts  SuiteOptions
}

// open returns a fresh store over a new driver. The store closes when t ends.
func (h *harness) open(t *testing.T) *env {
	t.Helper()

	drv := h.newDriver(t)
	if drv == nil {
		t.Fatal("drivertest: Factory returned a nil driver")
	}

	store, err := xdb.Open(drv)
	if err != nil {
		t.Fatalf("xdb.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Store.Close: %v", err)
		}
	})

	return &env{
		ctx:   t.Context(),
		drv:   drv,
		store: store,
		opts:  h.opts,
	}
}

// requireMultiNamespace skips t on a single-namespace backend.
func (e *env) requireMultiNamespace(t *testing.T) {
	t.Helper()
	if e.opts.SingleNamespace {
		t.Skip("backend serves only the default namespace")
	}
}

// requireTxDriver skips t when the driver has no native transactions.
func (e *env) requireTxDriver(t *testing.T) {
	t.Helper()
	if _, ok := e.drv.(xdb.TxDriver); !ok {
		t.Skip("driver does not implement xdb.TxDriver")
	}
}

// requireWatchDriver skips t when the driver cannot stream change events.
func (e *env) requireWatchDriver(t *testing.T) {
	t.Helper()
	if _, ok := e.drv.(xdb.WatchDriver); !ok {
		t.Skip("driver does not implement xdb.WatchDriver")
	}
}

// isMigrationDriver reports whether the driver generates DDL plans.
func (e *env) isMigrationDriver() bool {
	_, ok := e.drv.(xdb.MigrationDriver)
	return ok
}
