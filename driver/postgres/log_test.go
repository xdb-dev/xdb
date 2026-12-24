package postgres

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xdb-dev/xdb"
)

const hitsURI = "xdb:///hits"

func hitsSchema(opts ...xdb.SchemaOption) xdb.SchemaDef {
	base := []xdb.SchemaOption{
		xdb.ModeLog,
		xdb.Field("event_id", xdb.String),
		xdb.Field("path", xdb.String, xdb.Required),
		xdb.Field("props", xdb.JSON),
		xdb.Index("path", "_ts"),
		xdb.Index("props.utm.source"),
		xdb.IdempotencyKey("event_id"),
	}
	return xdb.Schema("hits", append(base, opts...)...)
}

func TestDDLCreateLog(t *testing.T) {
	stmts := ddl(t, xdb.ChangeCreateSchema, hitsSchema(), "", false)

	assert.Equal(t, []string{
		"CREATE SEQUENCE hits_seq",
		`CREATE TABLE hits (
  seq BIGINT NOT NULL DEFAULT nextval('hits_seq'),
  event_id TEXT COLLATE "C",
  path TEXT COLLATE "C" NOT NULL,
  props JSONB,
  _ts TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (seq)
)`,
		"ALTER SEQUENCE hits_seq OWNED BY hits.seq",
		`CREATE INDEX IF NOT EXISTS "ix_hits_path,_ts" ON hits (path, _ts)`,
		`CREATE INDEX IF NOT EXISTS "ix_hits_props.utm.source" ON hits (((props#>>'{utm,source}') COLLATE "C"))`,
		"CREATE UNIQUE INDEX IF NOT EXISTS ix_hits__idempotency_key ON hits (event_id)",
		"INSERT INTO _xdb_logs (schema) VALUES ('hits')",
	}, stmts)
}

func TestDDLCreatePartitionedLog(t *testing.T) {
	stmts := ddl(t, xdb.ChangeCreateSchema, hitsSchema(xdb.PartitionBy("_ts", xdb.Day)), "", false)
	all := strings.Join(stmts, ";\n")

	assert.Contains(t, all, "  PRIMARY KEY (_ts, seq)\n) PARTITION BY RANGE (_ts)")
	assert.Contains(t, all, "CREATE INDEX IF NOT EXISTS ix_hits__seq ON hits (seq)")
	assert.Contains(t, all, "CREATE UNIQUE INDEX IF NOT EXISTS ix_hits__idempotency_key ON hits (event_id, _ts)")
}

func TestDDLLogChanges(t *testing.T) {
	def := hitsSchema()
	target := func(kind xdb.ChangeKind, name string) []string {
		return ddl(t, kind, def, name, false)
	}

	assert.Equal(t,
		[]string{`CREATE INDEX IF NOT EXISTS "ix_hits_path,_ts" ON hits (path, _ts)`},
		target(xdb.ChangeAddIndex, "path,_ts"),
	)
	assert.Equal(t,
		[]string{"CREATE UNIQUE INDEX IF NOT EXISTS ix_hits__idempotency_key ON hits (event_id)"},
		target(xdb.ChangeAddIndex, xdb.IdempotencyIndex),
	)
	assert.Equal(t,
		[]string{`DROP INDEX IF EXISTS "ix_hits_path,_ts"`},
		target(xdb.ChangeDropIndex, "path,_ts"),
	)
	assert.Equal(t,
		[]string{"DELETE FROM _xdb_logs WHERE schema = 'hits'", "DROP TABLE IF EXISTS hits CASCADE"},
		target(xdb.ChangeDropSchema, ""),
	)
	assert.Equal(t,
		[]string{"COMMENT ON TABLE hits IS NULL"},
		target(xdb.ChangeAlterSchema, ""),
	)
}

// openHits opens a store with the log hits and a settable clock.
func openHits(t *testing.T, p *probe, opts ...xdb.SchemaOption) (*xdb.Store, *pgx.Conn, *time.Time) {
	t.Helper()
	server := requireServerDSN(t)
	name := testPrefix(t) + "log"
	createDatabase(t, server, name)

	var open []Option
	if p != nil {
		open = append(open, poolHook(p.configure))
	}
	drv, err := Open(databaseDSN(t, server, name), open...)
	require.NoError(t, err)
	now := time.Date(2026, time.January, 1, 10, 0, 0, 0, time.UTC)
	drv.now = func() time.Time { return now }

	store, err := xdb.Open(drv)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Define(t.Context(), hitsSchema(opts...)))
	return store, connect(t, server, name), &now
}

func appendHit(t *testing.T, store *xdb.Store, path string, attrs ...xdb.AttrPair) xdb.Record {
	t.Helper()
	entry, err := xdb.NewEntry(append(attrs, xdb.Attr("path", path))...)
	require.NoError(t, err)
	rec, err := store.Append(t.Context(), hitsURI, entry)
	require.NoError(t, err)
	return rec
}

func queryStrings(t *testing.T, conn *pgx.Conn, query string) []string {
	t.Helper()
	rows, err := conn.Query(t.Context(), query)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return out
}

const partitionsQuery = "SELECT c.relname::text || ' ' || pg_get_expr(c.relpartbound, c.oid)" +
	" FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid" +
	" WHERE i.inhparent = 'hits'::regclass ORDER BY 1"

// TestLogPartitions checks that a partitioned log is a native partitioned
// table: a client without xdb reads and writes it, and a prune drops whole
// partitions.
func TestLogPartitions(t *testing.T) {
	store, conn, now := openHits(t, nil, xdb.PartitionBy("_ts", xdb.Day))
	appendHit(t, store, "/a")
	*now = now.AddDate(0, 0, 1)
	appendHit(t, store, "/b")

	_, err := conn.Exec(t.Context(), "SET timezone = 'UTC'")
	require.NoError(t, err)
	assert.Equal(t, []string{
		"hits_2026_01_01 FOR VALUES FROM ('2026-01-01 00:00:00+00') TO ('2026-01-02 00:00:00+00')",
		"hits_2026_01_02 FOR VALUES FROM ('2026-01-02 00:00:00+00') TO ('2026-01-03 00:00:00+00')",
	}, queryStrings(t, conn, partitionsQuery))
	assert.Equal(t, []string{"0"}, queryStrings(t, conn, "SELECT count(*)::text FROM _xdb_events"))
	assert.Equal(t, []string{"4"}, queryStrings(t, conn,
		"SELECT count(*)::text FROM pg_indexes WHERE tablename = 'hits_2026_01_02' AND indexname NOT LIKE '%pkey'"),
		"each partition has the seq index and the declared ones")

	_, err = conn.Exec(t.Context(), "INSERT INTO hits (_ts, path) VALUES ('2026-01-02 12:00+00', '/plain')")
	require.NoError(t, err)
	assert.Equal(t, []string{"1 /a", "2 /b", "3 /plain"}, queryStrings(t, conn, "SELECT seq || ' ' || path FROM hits ORDER BY seq"))

	n, err := store.Prune(t.Context(), hitsURI, xdb.BeforeTime(*now))
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	assert.Len(t, queryStrings(t, conn, partitionsQuery), 1, "the prune drops the first partition")
}

// TestLogDropSchema checks that a dropped log leaves nothing behind.
func TestLogDropSchema(t *testing.T) {
	store, conn, _ := openHits(t, nil, xdb.PartitionBy("_ts", xdb.Month))
	appendHit(t, store, "/a")
	require.NoError(t, store.DeleteSchema(t.Context(), hitsURI))

	assert.Empty(t, queryStrings(t, conn, "SELECT relname::text FROM pg_class WHERE relname LIKE 'hits%'"))
	assert.Empty(t, queryStrings(t, conn, "SELECT schema FROM _xdb_logs"))
}

// TestLogQueriesUseIndexes checks that the filters of a list use the three
// index forms.
func TestLogQueriesUseIndexes(t *testing.T) {
	store, conn, _ := openHits(t, nil)
	appendHit(t, store, "/a", xdb.Attr("props", json.RawMessage(`{"utm":{"source":"ad"}}`)))
	_, err := conn.Exec(t.Context(), "SET enable_seqscan = off")
	require.NoError(t, err)

	l := newLayout(hitsSchema())
	explain := func(filter xdb.Filter) string {
		b := newBuilder(&dialect{})
		where, err := whereClause(b, &filter, l.resolver(""), "")
		require.NoError(t, err)

		args := append([]any{pgx.QueryExecModeExec}, b.args...)
		rows, err := conn.Query(t.Context(), "EXPLAIN SELECT * FROM hits"+where, args...)
		require.NoError(t, err)
		plan, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return strings.Join(plan, "\n")
	}
	since := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	assert.Contains(t, explain(xdb.And(xdb.Eq("path", "/a"), xdb.Gt("_ts", since))), `"ix_hits_path,_ts"`)
	assert.Contains(t, explain(xdb.Eq("props.utm.source", "ad")), `"ix_hits_props.utm.source"`)
	assert.Contains(t, explain(xdb.Eq("event_id", "k")), "ix_hits__idempotency_key")
}

// TestLogAppendRoundTrips checks that an append costs a fixed number of round
// trips: BEGIN, schema signature, lock and lookups, inserts, COMMIT.
func TestLogAppendRoundTrips(t *testing.T) {
	p := &probe{}
	store, _, _ := openHits(t, p, xdb.PartitionBy("_ts", xdb.Day))
	entries := make([]xdb.Record, 300)
	for i := range entries {
		entry, err := xdb.NewEntry(xdb.Attr("path", "/a"))
		require.NoError(t, err)
		entries[i] = entry
	}
	run := func() {
		_, err := store.AppendMany(t.Context(), hitsURI, entries)
		require.NoError(t, err)
	}
	for range 3 {
		run()
	}

	before := p.trips.Load()
	run()
	assert.LessOrEqual(t, p.trips.Load()-before, int64(6))
}

// TestLogAppendAfterRead checks that a transaction that read a log before
// another client attached a partition still finds the keys in that partition.
func TestLogAppendAfterRead(t *testing.T) {
	store, _, _ := openHits(t, nil, xdb.PartitionBy("_ts", xdb.Day))

	err := store.Tx(t.Context(), "", func(tx *xdb.Tx) error {
		if _, err := tx.List(t.Context(), hitsURI); err != nil {
			return err
		}
		first := appendHit(t, store, "/a", xdb.Attr("event_id", "k"))

		entry, err := xdb.NewEntry(xdb.Attr("path", "/b"), xdb.Attr("event_id", "k"))
		if err != nil {
			return err
		}
		again, err := tx.Append(t.Context(), hitsURI, entry)
		assert.Equal(t, first.Seq(), again.Seq())
		return err
	})
	require.NoError(t, err)
}

func TestLogCompact(t *testing.T) {
	paths := xdb.Rollup("paths", xdb.RollupOnCompact, xdb.Group("path"), xdb.Metrics(xdb.CountAll("n")))
	store, conn, _ := openHits(t, nil, paths, xdb.PartitionBy("_ts", xdb.Day))
	entry, err := xdb.NewEntry(xdb.Attr("path", "/a"))
	require.NoError(t, err)
	_, err = store.AppendMany(t.Context(), hitsURI, []xdb.Record{entry, entry})
	require.NoError(t, err)

	for range 2 {
		res, err := store.Compact(t.Context(), hitsURI)
		require.NoError(t, err)
		assert.Equal(t, xdb.CompactResult{RollupsUpdated: 1}, res)

		var path string
		var n int64
		require.NoError(t, conn.QueryRow(t.Context(), "SELECT path, n FROM hits_rollup_paths").Scan(&path, &n))
		assert.Equal(t, "/a", path)
		assert.Equal(t, int64(2), n)
	}

	_, err = store.Compact(t.Context(), hitsURI, xdb.ToParquet(t.TempDir()))
	require.ErrorIs(t, err, xdb.ErrUnsupported)
}

// TestLogPruneKeepsBuckets checks that a prune at the start of a bucket leaves
// the rollup rows of later buckets alone, and that any other prune computes
// them again. A changed rollup row shows the difference.
func TestLogPruneKeepsBuckets(t *testing.T) {
	const marked = "2026-01-02 100"
	const computed = "2026-01-02 1"
	midnight := time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC)
	daily := xdb.Rollup("daily", xdb.Bucket("_ts", xdb.BucketDay), xdb.Metrics(xdb.CountAll("n")))

	variants := map[string][]xdb.SchemaOption{
		"plain":       {daily},
		"partitioned": {daily, xdb.PartitionBy("_ts", xdb.Day)},
	}
	cases := []struct {
		name string
		opt  xdb.PruneOption
		want string
	}{
		{"day start", xdb.BeforeTime(midnight), marked},
		{"midday", xdb.BeforeTime(midnight.Add(time.Hour)), computed},
		{"seq", xdb.BeforeSeq(2), computed},
	}
	for variant, opts := range variants {
		for _, tc := range cases {
			t.Run(variant+"/"+tc.name, func(t *testing.T) {
				store, conn, now := openHits(t, nil, opts...)
				appendHit(t, store, "/a")
				*now = now.AddDate(0, 0, 1)
				appendHit(t, store, "/b")
				_, err := conn.Exec(t.Context(), "UPDATE hits_rollup_daily SET n = 100")
				require.NoError(t, err)

				n, err := store.Prune(t.Context(), hitsURI, tc.opt)
				require.NoError(t, err)
				assert.Equal(t, int64(1), n)
				assert.Equal(t, []string{tc.want}, queryStrings(t, conn,
					"SELECT to_char(day AT TIME ZONE 'UTC', 'YYYY-MM-DD') || ' ' || n FROM hits_rollup_daily"))
			})
		}
	}
}
