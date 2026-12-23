package sqlstore

import (
	"testing"

	"github.com/xdb-dev/xdb"
)

func TestLayoutRules(t *testing.T) {
	tests := []struct {
		name      string
		def       xdb.SchemaDef
		wantKV    bool
		wantEdges bool
		wantCols  []string
	}{
		{
			name:      "strict with single and many edges",
			def:       postsSchema(),
			wantEdges: true,
			wantCols:  []string{"created", "published", "score", "title", "views", "author_id"},
		},
		{
			name:   "kv with no edges",
			def:    xdb.Schema("prefs", xdb.ModeKV),
			wantKV: true,
		},
		{
			name:      "kv with many edge is kv with edges",
			def:       xdb.Schema("prefs", xdb.ModeKV, xdb.Edge("links", "*")),
			wantKV:    true,
			wantEdges: true,
		},
		{
			name: "strict with no fields uses columns",
			def:  xdb.Schema("empty"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := UsesKV(tc.def); got != tc.wantKV {
				t.Errorf("UsesKV = %v, want %v", got, tc.wantKV)
			}
			if got := HasEdgesTable(tc.def); got != tc.wantEdges {
				t.Errorf("HasEdgesTable = %v, want %v", got, tc.wantEdges)
			}

			l := newLayout(tc.def)

			var cols []string
			for _, c := range l.columns {
				cols = append(cols, c.name)
			}
			if len(cols) != len(tc.wantCols) {
				t.Fatalf("columns = %v, want %v", cols, tc.wantCols)
			}
			for i := range cols {
				if cols[i] != tc.wantCols[i] {
					t.Errorf("columns = %v, want %v", cols, tc.wantCols)
				}
			}
		})
	}
}

func TestNames(t *testing.T) {
	if got := EdgesTable("posts"); got != "posts_edges" {
		t.Errorf("EdgesTable = %q", got)
	}
	if got := SingleEdgeColumn("author"); got != "author_id" {
		t.Errorf("SingleEdgeColumn = %q", got)
	}
}
