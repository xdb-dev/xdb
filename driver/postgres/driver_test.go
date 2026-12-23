package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

func TestDSNDatabase(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		want string
	}{
		{"url_server", "postgres://user:pass@localhost:5432", ""},
		{"url_server_slash", "postgres://user@localhost:5432/", ""},
		{"url_server_query", "postgres://user@localhost/?sslmode=disable", ""},
		{"url_database", "postgres://user:pass@localhost:5432/myapp", "myapp"},
		{"url_database_query", "postgresql://localhost/myapp?sslmode=disable", "myapp"},
		{"url_escaped", "postgres://localhost/my%20app", "my app"},
		{"keyword_server", "host=localhost user=postgres", ""},
		{"keyword_database", "host=localhost dbname=myapp user=postgres", "myapp"},
		{"keyword_quoted", "host=localhost dbname='my app'", "my app"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := dsnDatabase(tc.dsn)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	_, err := dsnDatabase("postgres://%zz")
	require.ErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestNewDialectModes(t *testing.T) {
	server, err := newDialect("postgres://u@localhost:5432", Options{DefaultNamespace: "main"})
	require.NoError(t, err)
	assert.Empty(t, server.single)

	single, err := newDialect("postgres://u@localhost:5432/myapp", Options{DefaultNamespace: "main"})
	require.NoError(t, err)
	assert.Equal(t, "myapp", single.single)

	_, err = newDialect("postgres://u@localhost:5432", Options{
		DefaultNamespace: "main",
		DatabasePrefix:   "Bad Prefix",
	})
	require.ErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestDatabaseName(t *testing.T) {
	server := &dialect{
		opts: Options{
			DefaultNamespace: "main",
			DatabasePrefix:   "app_",
		},
	}
	single := &dialect{
		single: "myapp",
		opts: Options{
			DefaultNamespace: "main",
		},
	}

	cases := []struct {
		name    string
		d       *dialect
		ns      string
		want    string
		wantErr error
	}{
		{"server_default", server, "", "app_main", nil},
		{"server_named", server, "billing", "app_billing", nil},
		{"server_explicit_default", server, "main", "app_main", nil},
		{"server_too_long", server, strings.Repeat("n", 60), "", xdb.ErrInvalidArgument},
		{"single_default", single, "", "myapp", nil},
		{"single_default_by_name", single, "main", "myapp", nil},
		{"single_named", single, "billing", "", xdb.ErrUnsupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.d.database(tc.ns)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestOptions(t *testing.T) {
	o := resolveOptions([]Option{
		DefaultNamespace("app"),
		DatabasePrefix("xdb_"),
		nil,
	})
	assert.Equal(t, "app", o.DefaultNamespace)
	assert.Equal(t, "xdb_", o.DatabasePrefix)

	assert.Equal(t, "main", resolveOptions(nil).DefaultNamespace)
}

func TestOpenRejectsBadDSN(t *testing.T) {
	_, err := Open("postgres://%zz")
	require.ErrorIs(t, err, xdb.ErrInvalidArgument)
}

func TestTruncateTimes(t *testing.T) {
	nanos := time.Date(2024, time.May, 6, 7, 8, 9, 123456789, time.UTC)
	micros := time.Date(2024, time.May, 6, 7, 8, 9, 123456000, time.UTC)
	before1970 := time.Date(1960, time.January, 1, 0, 0, 0, 999, time.UTC)

	rec, err := xdb.NewRecord("xdb:///kinds/k-1",
		xdb.Attr("at", nanos),
		xdb.Attr("old", before1970),
		xdb.Attr("name", "Ada"),
	)
	require.NoError(t, err)

	got, err := truncateTimes(rec)
	require.NoError(t, err)

	cases := []struct {
		attr string
		want xdb.Value
	}{
		{"at", xdb.TimeVal(micros)},
		{"old", xdb.TimeVal(time.Date(1960, time.January, 1, 0, 0, 0, 0, time.UTC))},
		{"name", xdb.StringVal("Ada")},
	}
	for _, tc := range cases {
		v, ok := got.Get(tc.attr)
		require.True(t, ok, tc.attr)
		assert.True(t, tc.want.Equal(v), "%s = %v, want %v", tc.attr, v, tc.want)
	}

	orig, _ := rec.Get("at")
	assert.True(t, xdb.TimeVal(nanos).Equal(orig), "truncateTimes leaves its input unchanged")
}
