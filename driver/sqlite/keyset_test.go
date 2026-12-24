package sqlite

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
	"github.com/xdb-dev/xdb/driver/sqlstore"
)

// TestKeysetSeeksIndex checks that SQLite starts a cursor page with an index
// seek and does not sort the rest of the table.
func TestKeysetSeeksIndex(t *testing.T) {
	d, db := memoryDB(t)
	exec(t, db,
		"CREATE TABLE s (id TEXT NOT NULL PRIMARY KEY, day TEXT NOT NULL, views INTEGER) STRICT",
		"CREATE INDEX s_day ON s (day)",
		"CREATE INDEX s_views ON s (views)",
	)

	tests := []struct {
		name     string
		order    []string
		key      []xdb.Value
		orderSQL string
		want     string
	}{
		{
			name:     "id",
			orderSQL: "id ASC",
			want:     "(id>?)",
		},
		{
			name:     "required descending",
			order:    []string{"-day"},
			key:      []xdb.Value{xdb.StringVal("mon")},
			orderSQL: "day DESC NULLS LAST, id ASC",
			want:     "s_day (day<?)",
		},
		{
			name:     "nullable ascending",
			order:    []string{"views"},
			key:      []xdb.Value{xdb.IntVal(5)},
			orderSQL: "views ASC NULLS FIRST, id ASC",
			want:     "s_views (views>?)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var args []any
			k := sqlstore.Keyset{
				Cursor: sqlstore.Cursor{
					Order: tt.order,
					Key:   tt.key,
					ID:    "p-1",
				},
				Resolve: func(field string) (string, xdb.Kind, bool) {
					if field == "views" {
						return field, xdb.Int, true
					}
					return field, xdb.String, true
				},
				Nullable: func(field string) bool { return field == "views" },
				NullsLow: true,
				Bind: func(v xdb.Value) (string, error) {
					arg, err := d.EncodeValue(v)
					args = append(args, arg)
					return d.Placeholder(len(args)), err
				},
			}
			cond, err := k.SQL()
			require.NoError(t, err)

			query := "EXPLAIN QUERY PLAN SELECT * FROM s WHERE " + cond + " ORDER BY " + tt.orderSQL + " LIMIT 10"
			rows, err := db.QueryContext(t.Context(), query, args...)
			require.NoError(t, err)
			defer rows.Close()

			var plan []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				plan = append(plan, detail)
			}
			require.NoError(t, rows.Err())

			got := strings.Join(plan, "; ")
			assert.Contains(t, got, "SEARCH s USING")
			assert.Contains(t, got, tt.want)
			assert.NotContains(t, got, "TEMP B-TREE FOR ORDER BY")
		})
	}
}
