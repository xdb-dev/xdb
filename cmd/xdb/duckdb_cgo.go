//go:build cgo

package main

import (
	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/duckdb"
)

// openDuckDB opens the DuckDB store at target.
func openDuckDB(target string) (xdb.Driver, error) {
	return duckdb.Open(target)
}
