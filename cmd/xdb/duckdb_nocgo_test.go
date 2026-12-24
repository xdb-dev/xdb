//go:build !cgo

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDuckDBNeedsCGO(t *testing.T) {
	got := cliErr(t, run(t, nil, "", "--store", "duckdb://:memory:", "namespaces", "ls"))
	assert.Equal(t, "UNSUPPORTED", got["code"])
	assert.Contains(t, got["message"], "cgo")
	assert.Contains(t, got["hint"], "CGO_ENABLED=1")
}
