package xdb

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"testing"
)

// scanDriver returns a driver with n prefs records k-0000, k-0001, ... whose
// attribute n holds their index.
func scanDriver(t *testing.T, n int) *fakeDriver {
	t.Helper()

	d := testDriver()
	for i := range n {
		seed(t, d, fmt.Sprintf("xdb:///prefs/k-%04d", i), Attr("n", i))
	}
	return d
}

// collectScan returns the record IDs of seq and its error.
func collectScan(seq iter.Seq2[Record, error]) ([]string, error) {
	ids := []string{}
	for rec, err := range seq {
		if err != nil {
			return ids, err
		}
		ids = append(ids, rec.URI().ID())
	}
	return ids, nil
}

func scanIDs(from, to int) []string {
	ids := make([]string, 0, to-from)
	for i := from; i < to; i++ {
		ids = append(ids, fmt.Sprintf("k-%04d", i))
	}
	return ids
}

func TestListAfter(t *testing.T) {
	s := newTestStore(t, scanDriver(t, 5))

	first, err := s.List(t.Context(), "prefs", Limit(2))
	assertErrIs(t, err, nil)
	if !first.HasMore() || first.NextCursor() == "" {
		t.Fatalf("first page: HasMore = %v, NextCursor = %q", first.HasMore(), first.NextCursor())
	}

	last, err := s.List(t.Context(), "prefs", Limit(3), After(first.NextCursor()))
	assertErrIs(t, err, nil)
	if last.Len() != 3 || last.HasMore() || last.NextCursor() != "" {
		t.Fatalf("last page: len %d, HasMore %v, NextCursor %q", last.Len(), last.HasMore(), last.NextCursor())
	}
}

func TestAfterRejected(t *testing.T) {
	s := newTestStore(t, scanDriver(t, 1))
	ctx := t.Context()

	tests := []struct {
		name string
		call func() error
	}{
		{"list with offset", func() error {
			_, err := s.List(ctx, "prefs", After("c"), Offset(1))
			return err
		}},
		{"scan with offset", func() error {
			_, err := collectScan(s.Scan(ctx, "prefs", Offset(1), After("c")))
			return err
		}},
		{"neighbors", func() error {
			_, err := s.Neighbors(ctx, "posts/p-1", "tags", After("c"))
			return err
		}},
		{"backlinks", func() error {
			_, err := s.Backlinks(ctx, "tags/go", "posts.tags", After("c"))
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			assertErrIs(t, err, ErrInvalidArgument)
			assertCode(t, err, CodeInvalidArgument)
		})
	}

	_, err := s.List(ctx, "prefs", After(""), Offset(1))
	assertErrIs(t, err, nil)
}

func TestScan(t *testing.T) {
	const n = 2*scanChunk + 10

	tests := []struct {
		name       string
		opts       []ListOption
		noCursors  bool
		want       []string
		wantLimits []int
	}{
		{
			name:       "all",
			want:       scanIDs(0, n),
			wantLimits: []int{scanChunk, scanChunk, scanChunk},
		},
		{
			name:       "limit is a total cap",
			opts:       []ListOption{Limit(scanChunk + 4)},
			want:       scanIDs(0, scanChunk+4),
			wantLimits: []int{scanChunk, 4},
		},
		{
			name:       "small limit",
			opts:       []ListOption{Limit(3)},
			want:       scanIDs(0, 3),
			wantLimits: []int{3},
		},
		{
			name:       "filter",
			opts:       []ListOption{Lt("n", 2)},
			want:       scanIDs(0, 2),
			wantLimits: []int{scanChunk},
		},
		{
			name:       "after",
			opts:       []ListOption{After("xdb:///prefs/k-0519")},
			want:       scanIDs(520, n),
			wantLimits: []int{scanChunk},
		},
		{
			name:       "offset applies once",
			opts:       []ListOption{Offset(5)},
			want:       scanIDs(5, n),
			wantLimits: []int{scanChunk, scanChunk, scanChunk},
		},
		{
			name:       "driver without cursors",
			opts:       []ListOption{Offset(5)},
			noCursors:  true,
			want:       scanIDs(5, n),
			wantLimits: []int{scanChunk, scanChunk, scanChunk},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := scanDriver(t, n)
			d.noCursors = tt.noCursors
			s := newTestStore(t, d)

			got, err := collectScan(s.Scan(t.Context(), "prefs", tt.opts...))
			assertErrIs(t, err, nil)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("Scan() returned %d IDs, want %d", len(got), len(tt.want))
			}

			var limits []int
			for _, lo := range d.lists {
				limits = append(limits, lo.Limit)
				if !lo.SkipTotal {
					t.Error("Scan() asked the driver for a total")
				}
			}
			if !slices.Equal(limits, tt.wantLimits) {
				t.Fatalf("page limits = %v, want %v", limits, tt.wantLimits)
			}
		})
	}
}

func TestScanIsLazy(t *testing.T) {
	d := scanDriver(t, 2*scanChunk)
	s := newTestStore(t, d)

	seq := s.Scan(t.Context(), "prefs")
	if len(d.lists) != 0 {
		t.Fatalf("Scan() read %d pages before iteration", len(d.lists))
	}

	for _, err := range seq {
		assertErrIs(t, err, nil)
		break
	}
	if len(d.lists) != 1 {
		t.Fatalf("Scan() with break read %d pages, want 1", len(d.lists))
	}
}

func TestScanErrors(t *testing.T) {
	boom := errors.New("boom")
	d := scanDriver(t, scanChunk+1)
	d.listErr = boom
	s := newTestStore(t, d)

	got, err := collectScan(s.Scan(t.Context(), "prefs"))
	assertErrIs(t, err, boom)
	if len(got) != scanChunk {
		t.Fatalf("records before the error = %d, want %d", len(got), scanChunk)
	}

	_, err = collectScan(s.Scan(t.Context(), "prefs/k-1"))
	assertErrIs(t, err, ErrInvalidURI)

	_, err = collectScan(s.Scan(t.Context(), "prefs", FilterJSON(`{`)))
	assertErrIs(t, err, ErrInvalidFilter)
}

func TestScanStopsOnCancel(t *testing.T) {
	s := newTestStore(t, scanDriver(t, 10))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var got int
	var gotErr error
	for _, err := range s.Scan(ctx, "prefs") {
		if err != nil {
			gotErr = err
			continue
		}
		got++
		if got == 3 {
			cancel()
		}
	}

	assertErrIs(t, gotErr, context.Canceled)
	if got != 3 {
		t.Fatalf("records = %d, want 3", got)
	}
}

func TestTxScan(t *testing.T) {
	s := newTestStore(t, txFake{scanDriver(t, 3)})

	err := s.Tx(t.Context(), "", func(tx *Tx) error {
		got, err := collectScan(tx.Scan(t.Context(), "prefs"))
		assertErrIs(t, err, nil)
		if !slices.Equal(got, scanIDs(0, 3)) {
			t.Errorf("Tx.Scan() = %v", got)
		}

		_, err = collectScan(tx.Scan(t.Context(), "xdb://billing/invoices"))
		assertErrIs(t, err, ErrCrossNamespaceTx)
		return nil
	})
	assertErrIs(t, err, nil)
}

func TestCollectionScan(t *testing.T) {
	type pref struct {
		N int `xdb:"n"`
	}

	d := scanDriver(t, 3)
	prefs := Collection[pref](newTestStore(t, d), "prefs")

	sum := 0
	for item, err := range prefs.Scan(t.Context(), Gte("n", 1)) {
		assertErrIs(t, err, nil)
		if item.Record().URI().ID() == "" {
			t.Error("Scan() item has no record")
		}
		sum += item.Value().N
	}
	if sum != 3 {
		t.Fatalf("sum = %d, want 3", sum)
	}

	page, err := prefs.List(t.Context(), Limit(1))
	assertErrIs(t, err, nil)
	if page.NextCursor() == "" {
		t.Error("List() dropped the cursor of the page")
	}

	seed(t, d, "xdb:///prefs/k-0001", Attr("n", "text"))
	var count int
	var gotErr error
	for _, err := range prefs.Scan(t.Context()) {
		if err != nil {
			gotErr = err
			continue
		}
		count++
	}
	assertErrIs(t, gotErr, ErrTypeMismatch)
	if count != 1 {
		t.Fatalf("items before the decode error = %d, want 1", count)
	}
}
