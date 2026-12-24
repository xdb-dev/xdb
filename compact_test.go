package xdb

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// compactFake is a [logFake] with the [CompactDriver] capability.
type compactFake struct {
	*logFake
	lastCompact CompactOptions
}

func (d *compactFake) CompactLog(_ context.Context, schema URI, opts CompactOptions) (CompactResult, error) {
	d.callf("CompactLog %s", schema)
	d.lastCompact = opts
	return CompactResult{RollupsUpdated: 2}, nil
}

func TestStoreCompact(t *testing.T) {
	cutoff := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		uri  string
		opts []CompactOption
		want CompactOptions
		err  error
	}{
		{
			name: "no options",
			uri:  "page_events",
		},
		{
			name: "every option",
			uri:  "page_events",
			opts: []CompactOption{BeforeTime(cutoff), ToParquet("cold"), DropHot, nil},
			want: CompactOptions{
				BeforeTime: cutoff,
				ToParquet:  "cold",
				DropHot:    true,
			},
		},
		{
			name: "drop without parquet",
			uri:  "page_events",
			opts: []CompactOption{BeforeTime(cutoff), DropHot},
			err:  ErrInvalidArgument,
		},
		{
			name: "drop without a cutoff",
			uri:  "page_events",
			opts: []CompactOption{ToParquet("cold"), DropHot},
			err:  ErrInvalidArgument,
		},
		{
			name: "strict schema",
			uri:  "posts",
			err:  ErrSchemaViolation,
		},
		{
			name: "missing schema",
			uri:  "nope",
			err:  ErrNotFound,
		},
		{
			name: "record URI",
			uri:  "page_events/1",
			err:  ErrInvalidURI,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, logs := newLogStore(t)
			drv := &compactFake{logFake: logs}
			store := newTestStore(t, drv)

			res, err := store.Compact(t.Context(), tc.uri, tc.opts...)
			if !errors.Is(err, tc.err) {
				t.Fatalf("Compact error = %v, want %v", err, tc.err)
			}
			if drv.lastCompact != tc.want {
				t.Errorf("driver options = %+v, want %+v", drv.lastCompact, tc.want)
			}

			called := slices.Contains(drv.calls, "CompactLog xdb:///page_events")
			if called != (tc.err == nil) {
				t.Errorf("CompactLog called = %t, calls %q", called, drv.calls)
			}
			if tc.err == nil && res.RollupsUpdated != 2 {
				t.Errorf("RollupsUpdated = %d, want 2", res.RollupsUpdated)
			}
		})
	}
}

func TestStoreCompactUnsupported(t *testing.T) {
	store, _ := newLogStore(t)
	if _, err := store.Compact(t.Context(), "page_events"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("Compact error = %v, want ErrUnsupported", err)
	}
}
