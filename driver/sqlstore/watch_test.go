package sqlstore

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

// fakeInputs is a [WatchInputs] over lists of event times, in seconds. The
// seq of an event is its position in the list.
type fakeInputs struct {
	secs map[string][]int
	gone map[string]bool // logs that are dropped after Logs lists them
}

func (f *fakeInputs) Logs(context.Context) ([]string, error) {
	var logs []string
	for name := range f.secs {
		if name != EventsInput {
			logs = append(logs, name)
		}
	}
	slices.Sort(logs)
	return logs, nil
}

func (f *fakeInputs) End(_ context.Context, name string) (string, error) {
	if f.gone[name] {
		return "", notFound("", "log %q not found", name)
	}
	return strconv.Itoa(len(f.secs[name])), nil
}

func (f *fakeInputs) Open(name, cursor string) (WatchReader, error) {
	seq, err := parseSeqCursor(cursor)
	return &fakeReader{f: f, name: name, seq: int(seq)}, err
}

type fakeReader struct {
	f    *fakeInputs
	name string
	seq  int
}

// Next returns one event at a time.
func (r *fakeReader) Next(context.Context) ([]xdb.Event, bool, error) {
	if r.f.gone[r.name] {
		return nil, false, notFound("", "log %q not found", r.name)
	}
	secs := r.f.secs[r.name]
	if r.seq >= len(secs) {
		return nil, false, nil
	}

	at := time.Unix(int64(secs[r.seq]), 0)
	r.seq++
	seq := strconv.Itoa(r.seq)
	u, err := xdb.NewURI("", "s"+r.name, seq)
	return []xdb.Event{xdb.NewEvent(seq, xdb.EventAppend, u, 0, nil, at)}, true, err
}

// drainMerge returns the URIs and the last cursor of one drain since cursor.
func drainMerge(t *testing.T, inputs WatchInputs, since string, limit int) ([]string, string) {
	t.Helper()
	m, err := NewWatchMerge(t.Context(), inputs, since)
	if err != nil {
		t.Fatalf("NewWatchMerge(%q): %v", since, err)
	}

	var ids []string
	cursor := since
	_, err = m.Drain(t.Context(), func(ev xdb.Event, _ error) bool {
		ids = append(ids, ev.URI().Schema()+"/"+ev.URI().ID())
		cursor = ev.Cursor()
		return len(ids) < limit
	})
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return ids, cursor
}

func TestWatchMerge(t *testing.T) {
	inputs := &fakeInputs{
		secs: map[string][]int{
			EventsInput: {1, 4, 9},
			"a":         {2, 3, 8},
			"b":         {5},
		},
		gone: map[string]bool{},
	}
	want := []string{"s_e/1", "sa/1", "sa/2", "s_e/2", "sb/1", "sa/3", "s_e/3"}

	for n := 1; n <= len(want); n++ {
		head, cursor := drainMerge(t, inputs, "0", n)
		tail, _ := drainMerge(t, inputs, cursor, len(want)+1)
		if got := slices.Concat(head, tail); !slices.Equal(got, want) {
			t.Errorf("stop after %d and resume = %v, want %v", n, got, want)
		}
	}

	if got, _ := drainMerge(t, inputs, "", 1); got != nil {
		t.Errorf("a watch without a cursor replays %v", got)
	}

	inputs.gone["a"] = true
	got, _ := drainMerge(t, inputs, "0", 10)
	if want := []string{"s_e/1", "s_e/2", "sb/1", "s_e/3"}; !slices.Equal(got, want) {
		t.Errorf("events with a dropped log = %v, want %v", got, want)
	}
	if got, _ := drainMerge(t, inputs, "", 1); got != nil {
		t.Errorf("a watch without a cursor replays %v", got)
	}
}

func TestParseMergedCursorRejects(t *testing.T) {
	// The last three are {}, null, and {"_e":1}.
	for _, s := range []string{"42", "a b", "e30", "bnVsbA", "eyJfZSI6MX0"} {
		if _, err := parseMergedCursor(s); !errors.Is(err, xdb.ErrInvalidArgument) {
			t.Errorf("parseMergedCursor(%q) = %v, want ErrInvalidArgument", s, err)
		}
	}
}
