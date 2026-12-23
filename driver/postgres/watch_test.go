package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

func TestCursorRoundTrip(t *testing.T) {
	c := cursor{
		lo:  "10:12:10",
		hi:  "12:15:13,14",
		seq: 42,
	}

	text := c.String()
	assert.Equal(t, "10:12:10/12:15:13,14/42", text)

	back, err := parseCursor(text)
	require.NoError(t, err)
	assert.Equal(t, c, back)
}

func TestParseCursor(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want cursor
	}{
		{"bare_snapshot", "100:100:", cursor{hi: "100:100:"}},
		{"bare_snapshot_with_xip", "100:105:101,103", cursor{hi: "100:105:101,103"}},
		{"full", "1:2:/3:3:/7", cursor{lo: "1:2:", hi: "3:3:", seq: 7}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCursor(tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	bad := []string{
		"",
		"seq-12",
		"1:2:/3:3:",
		"1:2:/3:3:/x",
		"1:2:/3:3:/-1",
		"1:2:3'; DROP TABLE x; --",
		"a:b:",
	}
	for _, in := range bad {
		t.Run("bad_"+in, func(t *testing.T) {
			_, err := parseCursor(in)
			require.ErrorIs(t, err, xdb.ErrInvalidArgument)
		})
	}
}

func TestScopeFilter(t *testing.T) {
	ns, err := xdb.ParseURI("xdb://billing")
	require.NoError(t, err)
	schema, err := xdb.ParseURI("xdb:///notes")
	require.NoError(t, err)
	record, err := xdb.ParseURI("xdb:///notes/n-3")
	require.NoError(t, err)

	cases := []struct {
		name     string
		scope    xdb.URI
		wantSQL  string
		wantArgs []any
	}{
		{"namespace", ns, "", nil},
		{"schema", schema, " AND left(uri, length($3::text)) = $3::text", []any{"notes/"}},
		{"record", record, " AND uri = $3::text", []any{"notes/n-3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sql, args := scopeFilter(tc.scope, 3)
			assert.Equal(t, tc.wantSQL, sql)
			assert.Equal(t, tc.wantArgs, args)
		})
	}
}

func TestEventURI(t *testing.T) {
	scope, err := xdb.ParseURI("xdb:///notes")
	require.NoError(t, err)

	got, err := eventURI(scope, "notes/a/b")
	require.NoError(t, err)
	assert.Equal(t, "xdb:///notes/a/b", got.String())

	_, err = eventURI(scope, "no-slash")
	require.Error(t, err)
}
