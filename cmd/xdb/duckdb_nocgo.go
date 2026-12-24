//go:build !cgo

package main

import "github.com/xdb-dev/xdb"

// openDuckDB returns an error: the DuckDB driver needs CGO.
func openDuckDB(string) (xdb.Driver, error) {
	return nil, &xdb.Error{
		Code:    xdb.CodeUnsupported,
		Message: "duckdb stores require a cgo-enabled xdb binary",
		Hint:    "rebuild cmd/xdb with CGO_ENABLED=1",
		Err:     xdb.ErrUnsupported,
	}
}
