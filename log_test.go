package xdb

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// logFake is a [fakeDriver] with the [LogDriver] capability.
type logFake struct {
	*fakeDriver
	seq       int64
	appended  []Record
	lastPrune PruneOptions
}

func (d *logFake) AppendRecords(_ context.Context, schema URI, recs []Record) ([]Record, error) {
	d.callf("AppendRecords %s %d", schema, len(recs))
	d.appended = append(d.appended, recs...)

	out := make([]Record, 0, len(recs))
	for _, rec := range recs {
		d.seq++
		var attrs []AttrValue
		for name, v := range rec.Attrs() {
			attrs = append(attrs, AttrValue{name: name, value: v})
		}
		saved, err := NewLogRecord(schema, d.seq, d.now, attrs...)
		if err != nil {
			return nil, err
		}
		d.records[saved.URI()] = saved
		out = append(out, saved)
	}
	return out, nil
}

func (d *logFake) PruneRecords(_ context.Context, schema URI, opts PruneOptions) (int64, error) {
	d.callf("PruneRecords %s", schema)
	d.lastPrune = opts
	return 7, nil
}

func eventsSchema(opts ...SchemaOption) SchemaDef {
	base := []SchemaOption{
		ModeLog,
		Field("event_id", String),
		Field("name", String, Required),
		Field("level", String, Default(StringVal("info"))),
		Field("props", JSON),
	}
	return Schema("page_events", append(base, opts...)...)
}

func newLogStore(t *testing.T) (*Store, *logFake) {
	t.Helper()
	drv := &logFake{fakeDriver: newFakeDriver(eventsSchema(), postsSchema(), prefsSchema())}
	return newTestStore(t, drv), drv
}

func mustEntry(t *testing.T, attrs ...AttrPair) Record {
	t.Helper()
	rec, err := NewEntry(attrs...)
	if err != nil {
		t.Fatalf("NewEntry: %v", err)
	}
	return rec
}

func TestLogSchemaValidate(t *testing.T) {
	long := strings.Repeat("a", 52)
	cases := []struct {
		name string
		def  SchemaDef
		want string // substring of the error, or "" when valid
	}{
		{"plain log", eventsSchema(), ""},
		{"every option", eventsSchema(
			Index("name", "_ts"),
			Index("props.utm.source"),
			Index("_ts"),
			Index("seq", "name"),
			PartitionBy("_ts", Day),
			IdempotencyKey("event_id"),
		), ""},
		{"strict index", Schema("a", Field("x", String), Field("p", JSON), Index("x", "p.k")), ""},
		{"log field seq", eventsSchema(Field("seq", Int)), "reserved"},
		{"strict field seq", Schema("a", Field("seq", Int)), ""},
		{"log unique", eventsSchema(Field("u", String, Unique)), "unique"},
		{"log edge", eventsSchema(Edge("author", "users")), "edges"},
		{"log name too long for its sequence", Schema(strings.Repeat("a", 60), ModeLog), "at most"},
		{"partition name too long", Schema(long, ModeLog, PartitionBy("_ts", Hour)), "at most"},
		{"long name without partitions", Schema(long, ModeLog), ""},
		{"empty index", Schema("a", Index()), "index"},
		{"unknown index column", Schema("a", Index("nope", "nope2")), "nope"},
		{"repeated index column", Schema("a", Field("x", String), Index("x", "x")), "twice"},
		{"repeated index", Schema("a", Field("x", String), Field("y", String), Index("x", "y"), Index("x", "y")), "twice"},
		{"single field index", Schema("a", Field("x", String), Index("x")), "Indexed"},
		{"seq index on strict", Schema("a", Field("x", String), Index("seq", "x")), "seq"},
		{"declared seq index on strict", Schema("a", Field("seq", Int), Field("x", String), Index("seq", "x")), ""},
		{"_ts index on strict", Schema("a", Index("_ts")), "_ts"},
		{"dot path into a string", Schema("a", Field("x", String), Index("x.y")), "json"},
		{"unsafe dot path", Schema("a", Field("p", JSON), Index("p.a'b")), "index"},
		{"empty dot path segment", Schema("a", Field("p", JSON), Index("p..b")), "index"},
		{"kv index", Schema("a", ModeKV, Index("x", "y")), "kv"},
		{"partition on strict", Schema("a", PartitionBy("_ts", Day)), "log"},
		{"partition field", eventsSchema(PartitionBy("name", Day)), "_ts"},
		{"partition interval", eventsSchema(PartitionBy("_ts", "week")), "week"},
		{"key on strict", Schema("a", Field("k", String), IdempotencyKey("k")), "log"},
		{"key not declared", eventsSchema(IdempotencyKey("nope")), "nope"},
		{"key not a string", eventsSchema(IdempotencyKey("props")), "string"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.def.Validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			assertErrIs(t, err, ErrInvalidArgument)
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestLogSchemaJSON(t *testing.T) {
	def := eventsSchema(
		Index("name", "_ts"),
		Index("props.utm_source"),
		PartitionBy("_ts", Day),
		IdempotencyKey("event_id"),
	)

	raw, err := json.Marshal(def)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"mode":"log"`,
		`"indexes":[["name","_ts"],["props.utm_source"]]`,
		`"partition":{"field":"_ts","interval":"day"}`,
		`"idempotency_key":"event_id"`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("JSON %s has no %s", raw, want)
		}
	}

	got, err := ParseSchemaJSON(raw)
	if err != nil {
		t.Fatalf("ParseSchemaJSON: %v", err)
	}
	if changes := DiffSchemas([]SchemaDef{def}, []SchemaDef{got}); len(changes) != 0 {
		t.Errorf("round trip changed the schema: %v", changes)
	}
	p, ok := got.Partition()
	if !ok || p.Field() != "_ts" || p.Interval() != Day {
		t.Errorf("Partition() = %v, %v", p, ok)
	}
	if got.IdempotencyKey() != "event_id" {
		t.Errorf("IdempotencyKey() = %q", got.IdempotencyKey())
	}

	plain, err := json.Marshal(Schema("a"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"indexes", "partition", "idempotency_key"} {
		if strings.Contains(string(plain), key) {
			t.Errorf("plain schema JSON %s has %q", plain, key)
		}
	}
}

func TestSchemaIndexesAreImmutable(t *testing.T) {
	cols := []string{"name", "_ts"}
	def := eventsSchema(Index(cols...))
	cols[0] = "changed"
	for idx := range def.Indexes() {
		idx[1] = "changed"
	}

	got := slices.Collect(def.Indexes())
	if len(got) != 1 || !slices.Equal(got[0], []string{"name", "_ts"}) {
		t.Errorf("Indexes() = %v", got)
	}
}

func TestPartitionIntervalPeriod(t *testing.T) {
	ts := time.Date(2026, 12, 31, 23, 45, 6, 7, time.FixedZone("IST", 19800))
	cases := []struct {
		interval   PartitionInterval
		start, end string
		suffix     string
	}{
		{Hour, "2026-12-31T18:00:00Z", "2026-12-31T19:00:00Z", "2026_12_31_18"},
		{Day, "2026-12-31T00:00:00Z", "2027-01-01T00:00:00Z", "2026_12_31"},
		{Month, "2026-12-01T00:00:00Z", "2027-01-01T00:00:00Z", "2026_12"},
	}
	for _, tc := range cases {
		t.Run(string(tc.interval), func(t *testing.T) {
			start, end := tc.interval.Period(ts)
			if got := start.Format(time.RFC3339); got != tc.start {
				t.Errorf("start = %s, want %s", got, tc.start)
			}
			if got := end.Format(time.RFC3339); got != tc.end {
				t.Errorf("end = %s, want %s", got, tc.end)
			}
			if got := tc.interval.Suffix(ts); got != tc.suffix {
				t.Errorf("suffix = %s, want %s", got, tc.suffix)
			}
		})
	}
}

func TestDiffLogSchemas(t *testing.T) {
	base := eventsSchema(Index("name", "_ts"))
	cases := []struct {
		name      string
		cur, want SchemaDef
		kinds     []ChangeKind
		targets   []string
		destroys  bool
	}{
		{
			name:    "add index",
			cur:     eventsSchema(),
			want:    base,
			kinds:   []ChangeKind{ChangeAddIndex},
			targets: []string{"name,_ts"},
		},
		{
			name:    "replace index",
			cur:     base,
			want:    eventsSchema(Index("level", "_ts")),
			kinds:   []ChangeKind{ChangeDropIndex, ChangeAddIndex},
			targets: []string{"name,_ts", "level,_ts"},
		},
		{
			name:    "drop index before its field",
			cur:     eventsSchema(Field("extra", String), Index("extra", "_ts")),
			want:    eventsSchema(),
			kinds:   []ChangeKind{ChangeDropIndex, ChangeDropField},
			targets: []string{"extra,_ts", "extra"},

			destroys: true,
		},
		{
			name:     "add key",
			cur:      eventsSchema(),
			want:     eventsSchema(IdempotencyKey("event_id")),
			kinds:    []ChangeKind{ChangeAddIndex},
			targets:  []string{IdempotencyIndex},
			destroys: true,
		},
		{
			name:    "drop key",
			cur:     eventsSchema(IdempotencyKey("event_id")),
			want:    eventsSchema(),
			kinds:   []ChangeKind{ChangeDropIndex},
			targets: []string{IdempotencyIndex},
		},
		{
			name:    "alter a field in an index and key",
			cur:     eventsSchema(Index("event_id", "_ts"), IdempotencyKey("event_id")),
			want:    eventsSchema(Index("event_id", "_ts"), IdempotencyKey("event_id"), Field("event_id", String, Default(StringVal("x")))),
			kinds:   []ChangeKind{ChangeDropIndex, ChangeDropIndex, ChangeAlterField, ChangeAddIndex, ChangeAddIndex},
			targets: []string{"event_id,_ts", IdempotencyIndex, "event_id", "event_id,_ts", IdempotencyIndex},
		},
		{
			name:     "partition change recreates",
			cur:      eventsSchema(),
			want:     eventsSchema(PartitionBy("_ts", Day)),
			kinds:    []ChangeKind{ChangeDropSchema, ChangeCreateSchema},
			targets:  []string{"", ""},
			destroys: true,
		},
		{
			name:     "strict to log recreates",
			cur:      Schema("page_events", Field("name", String, Required)),
			want:     eventsSchema(),
			kinds:    []ChangeKind{ChangeDropSchema, ChangeCreateSchema},
			targets:  []string{"", ""},
			destroys: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changes := DiffSchemas([]SchemaDef{tc.cur}, []SchemaDef{tc.want})
			var kinds []ChangeKind
			var targets []string
			destroys := false
			for _, c := range changes {
				kinds = append(kinds, c.Kind())
				targets = append(targets, c.Target())
				destroys = destroys || c.Destructive()
			}
			if !slices.Equal(kinds, tc.kinds) {
				t.Errorf("kinds = %v, want %v", kinds, tc.kinds)
			}
			if !slices.Equal(targets, tc.targets) {
				t.Errorf("targets = %v, want %v", targets, tc.targets)
			}
			if destroys != tc.destroys {
				t.Errorf("destructive = %v, want %v", destroys, tc.destroys)
			}
		})
	}
}

func TestLogRecord(t *testing.T) {
	ts := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	schema, err := ParseURI("xdb:///page_events")
	if err != nil {
		t.Fatal(err)
	}

	rec, err := NewLogRecord(schema, 42, ts, AttrValue{name: "name", value: StringVal("view")})
	if err != nil {
		t.Fatal(err)
	}
	if got := rec.URI().String(); got != "xdb:///page_events/42" {
		t.Errorf("URI = %s", got)
	}
	if rec.Seq() != 42 || !rec.Timestamp().Equal(ts) {
		t.Errorf("Seq, Timestamp = %d, %s", rec.Seq(), rec.Timestamp())
	}
	if rec.Version() != 0 || !rec.Updated().IsZero() {
		t.Errorf("a log record has version %d and update time %s", rec.Version(), rec.Updated())
	}

	matches := []Filter{
		Gte("seq", 42),
		Eq("_ts", ts),
		Eq("id", "42"),
	}
	for _, f := range matches {
		if !f.Match(rec) {
			t.Errorf("filter on %q does not match", f.Field())
		}
	}

	_, err = NewLogRecord(schema, 0, ts)
	assertErrIs(t, err, ErrInvalidArgument)
	_, err = NewLogRecord(rec.URI(), 1, ts)
	assertErrIs(t, err, ErrInvalidURI)

	plain := mustRecord(t, "xdb:///posts/p-1")
	if plain.Seq() != 0 || !plain.Timestamp().IsZero() {
		t.Error("a plain record has a seq or a timestamp")
	}
}

func TestStoreAppend(t *testing.T) {
	ctx := context.Background()
	const uri = "xdb:///page_events"

	t.Run("stamps and applies defaults", func(t *testing.T) {
		store, drv := newLogStore(t)
		rec, err := store.Append(ctx, uri, mustEntry(t, Attr("name", "view")))
		if err != nil {
			t.Fatal(err)
		}
		if rec.URI().String() != uri+"/1" || rec.Seq() != 1 {
			t.Errorf("appended %s seq %d", rec.URI(), rec.Seq())
		}
		if v, _ := drv.appended[0].Get("level"); v.String() != "info" {
			t.Errorf("default level = %s", v)
		}
	})

	t.Run("ignores the record ID", func(t *testing.T) {
		store, _ := newLogStore(t)
		rec, err := store.Append(ctx, uri, mustRecord(t, uri+"/ignored", Attr("name", "view")))
		if err != nil {
			t.Fatal(err)
		}
		if rec.URI().ID() != "1" {
			t.Errorf("ID = %s", rec.URI().ID())
		}
	})

	t.Run("AppendMany keeps the order", func(t *testing.T) {
		store, drv := newLogStore(t)
		recs := []Record{
			mustEntry(t, Attr("name", "a")),
			mustEntry(t, Attr("name", "b")),
		}
		saved, err := store.AppendMany(ctx, uri, recs)
		if err != nil {
			t.Fatal(err)
		}
		for i, want := range []string{"a", "b"} {
			v, _ := saved[i].Get("name")
			if v.String() != want || saved[i].Seq() != int64(i+1) {
				t.Errorf("saved[%d] = %s seq %d", i, v, saved[i].Seq())
			}
		}
		if n := len(drv.calls); drv.calls[n-1] != "AppendRecords "+uri+" 2" {
			t.Errorf("last call = %s", drv.calls[n-1])
		}
	})

	t.Run("empty batch", func(t *testing.T) {
		store, drv := newLogStore(t)
		saved, err := store.AppendMany(ctx, uri, nil)
		if err != nil || len(saved) != 0 || drv.called("AppendRecords") {
			t.Errorf("saved %v, err %v, calls %v", saved, err, drv.calls)
		}
	})

	rejects := []struct {
		name string
		uri  string
		rec  Record
		want error
	}{
		{"record URI", uri + "/1", mustEntry(t), ErrInvalidURI},
		{"missing required", uri, mustEntry(t), ErrSchemaViolation},
		{"undeclared", uri, mustEntry(t, Attr("name", "a"), Attr("nope", 1)), ErrSchemaViolation},
		{"client seq", uri, mustEntry(t, Attr("name", "a"), Attr("seq", 1)), ErrSchemaViolation},
		{"client _ts", uri, mustEntry(t, Attr("name", "a"), Attr("_ts", time.Now())), ErrSchemaViolation},
		{"wrong kind", uri, mustEntry(t, Attr("name", 1)), ErrSchemaViolation},
		{"strict schema", "xdb:///posts", mustEntry(t), ErrSchemaViolation},
		{"kv schema", "xdb:///prefs", mustEntry(t), ErrSchemaViolation},
		{"other schema record", uri, mustRecord(t, "xdb:///posts/p-1", Attr("name", "a")), ErrInvalidArgument},
		{"missing schema", "xdb:///nope", mustEntry(t), ErrNotFound},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			store, drv := newLogStore(t)
			_, err := store.Append(ctx, tc.uri, tc.rec)
			assertErrIs(t, err, tc.want)
			if drv.called("AppendRecords") {
				t.Error("a rejected record reached the driver")
			}
		})
	}

	t.Run("driver without logs", func(t *testing.T) {
		store := newTestStore(t, newFakeDriver(eventsSchema()))
		_, err := store.Append(ctx, uri, mustEntry(t, Attr("name", "a")))
		assertErrIs(t, err, ErrUnsupported)
		_, err = store.Prune(ctx, uri, BeforeSeq(2))
		assertErrIs(t, err, ErrUnsupported)
	})
}

func TestLogRejectsMutations(t *testing.T) {
	ctx := context.Background()
	store, drv := newLogStore(t)
	const uri = "xdb:///page_events/1"
	rec := mustRecord(t, uri, Attr("name", "view"))

	ops := map[string]func() error{
		"Put":         func() error { _, err := store.Put(ctx, rec); return err },
		"PutMany":     func() error { _, err := store.PutMany(ctx, []Record{rec}); return err },
		"Patch":       func() error { _, err := store.Patch(ctx, rec); return err },
		"Delete":      func() error { return store.Delete(ctx, uri) },
		"DeleteMany":  func() error { return store.DeleteMany(ctx, []string{"xdb:///posts/p-1", uri}) },
		"DeleteField": func() error { return store.DeleteField(ctx, uri+"#level") },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			drv.calls = nil
			err := op()
			assertErrIs(t, err, ErrSchemaViolation)
			if err != nil && !strings.Contains(err.Error(), "Append") {
				t.Errorf("error %q does not name Append", err)
			}
			for _, prefix := range []string{"Put", "Patch", "Delete"} {
				if drv.called(prefix) {
					t.Errorf("the driver got %v", drv.calls)
				}
			}
		})
	}
}

func TestStorePrune(t *testing.T) {
	ctx := context.Background()
	const uri = "xdb:///page_events"
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	store, drv := newLogStore(t)
	n, err := store.Prune(ctx, uri, BeforeSeq(10), BeforeTime(cutoff))
	if err != nil || n != 7 {
		t.Fatalf("Prune = %d, %v", n, err)
	}
	if drv.lastPrune.BeforeSeq != 10 || !drv.lastPrune.BeforeTime.Equal(cutoff) {
		t.Errorf("options = %+v", drv.lastPrune)
	}

	rejects := []struct {
		name string
		uri  string
		opts []PruneOption
		want error
	}{
		{"no cutoff", uri, nil, ErrInvalidArgument},
		{"zero seq", uri, []PruneOption{BeforeSeq(0)}, ErrInvalidArgument},
		{"zero time", uri, []PruneOption{BeforeTime(time.Time{})}, ErrInvalidArgument},
		{"record URI", uri + "/1", []PruneOption{BeforeSeq(1)}, ErrInvalidURI},
		{"strict schema", "xdb:///posts", []PruneOption{BeforeSeq(1)}, ErrSchemaViolation},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			store, drv := newLogStore(t)
			_, err := store.Prune(ctx, tc.uri, tc.opts...)
			assertErrIs(t, err, tc.want)
			if drv.called("PruneRecords") {
				t.Error("a rejected prune reached the driver")
			}
		})
	}
}

func TestPlanRejectsLogConflicts(t *testing.T) {
	partitioned := eventsSchema(PartitionBy("_ts", Day))
	cases := []struct {
		name    string
		schemas []SchemaDef
		ok      bool
	}{
		{"edge to a log", []SchemaDef{eventsSchema(), Schema("notes", Edge("cause", "page_events"))}, false},
		{"polymorphic edge", []SchemaDef{eventsSchema(), Schema("notes", Edge("cause", "*"))}, true},
		{"name of a partition", []SchemaDef{partitioned, Schema("page_events_2026_12_23")}, false},
		{"name of another interval", []SchemaDef{partitioned, Schema("page_events_2026_12")}, true},
		{"name of the sequence", []SchemaDef{eventsSchema(), Schema("page_events_seq")}, false},
		{"log without partitions", []SchemaDef{eventsSchema(), Schema("page_events_2026_12_23")}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t, newFakeDriver())
			_, err := store.Plan(context.Background(), "", tc.schemas...)
			if tc.ok {
				if err != nil {
					t.Fatalf("Plan: %v", err)
				}
				return
			}
			assertErrIs(t, err, ErrInvalidArgument)
		})
	}
}

func TestApplyRecreatesSchemaWithoutMigrationDriver(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t, newFakeDriver(eventsSchema()))
	want := eventsSchema(PartitionBy("_ts", Month))

	err := store.Define(ctx, want)
	assertErrIs(t, err, ErrDestructiveMigration)

	plan, err := store.Plan(ctx, "", want)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Apply(ctx, plan, AllowDestructive); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetSchema(ctx, "xdb:///page_events")
	if err != nil {
		t.Fatalf("the recreated schema is gone: %v", err)
	}
	if _, ok := got.Partition(); !ok {
		t.Error("the recreated schema has no partition")
	}
}

type pageEvent struct {
	Seq   int64           `xdb:"seq"`
	TS    time.Time       `xdb:"_ts"`
	Name  string          `xdb:"name"`
	Level string          `xdb:"level"`
	Props json.RawMessage `xdb:"props"`
}

func TestCollectionAppend(t *testing.T) {
	ctx := context.Background()
	store, drv := newLogStore(t)
	events := Collection[pageEvent](store, "xdb:///page_events")

	rec, err := events.Append(ctx, pageEvent{Seq: 99, Name: "view", Level: "warn"})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Seq() != 1 {
		t.Errorf("seq = %d, want the stamped 1", rec.Seq())
	}

	recs, err := events.AppendMany(ctx, []pageEvent{
		{Name: "a", Level: "info"},
		{Name: "b", Level: "info"},
	})
	if err != nil || len(recs) != 2 {
		t.Fatalf("AppendMany = %d records, %v", len(recs), err)
	}

	got, _, err := events.Get(ctx, strconv.FormatInt(rec.Seq(), 10))
	if err != nil {
		t.Fatal(err)
	}
	want := pageEvent{Seq: 1, TS: drv.now, Name: "view", Level: "warn"}
	if got.Seq != want.Seq || !got.TS.Equal(want.TS) || got.Name != want.Name || got.Level != want.Level {
		t.Errorf("Get = %+v, want %+v", got, want)
	}

	type badTS struct {
		TS string `xdb:"_ts"`
	}
	_, err = Collection[badTS](store, "xdb:///page_events").Append(ctx, badTS{})
	assertErrIs(t, err, ErrInvalidArgument)
}

func TestTxAppendScope(t *testing.T) {
	ctx := context.Background()
	store, drv := newLogStore(t)
	tx := &Tx{ns: "other", drv: drv}

	_, err := tx.Append(ctx, "xdb:///page_events", mustEntry(t, Attr("name", "a")))
	assertErrIs(t, err, ErrCrossNamespaceTx)

	var _ Session = store
	if errors.Is(err, ErrNotFound) {
		t.Error("the scope check ran after the schema read")
	}
}
