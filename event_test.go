package xdb

import (
	"encoding/json"
	"testing"
	"time"
)

func TestEventNewEvent(t *testing.T) {
	u := URI{schema: "posts", id: "p-1"}
	ts := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	data := json.RawMessage(`{"status":"published"}`)

	ev := NewEvent("143", EventPatch, u, 4, data, ts)

	if ev.Cursor() != "143" {
		t.Errorf("Cursor() = %q", ev.Cursor())
	}
	if ev.Op() != EventPatch {
		t.Errorf("Op() = %q", ev.Op())
	}
	if ev.URI() != u {
		t.Errorf("URI() = %+v", ev.URI())
	}
	if ev.Version() != 4 {
		t.Errorf("Version() = %d", ev.Version())
	}
	if !ev.Time().Equal(ts) {
		t.Errorf("Time() = %v", ev.Time())
	}

	data[2] = 'X'
	if string(ev.Data()) != `{"status":"published"}` {
		t.Errorf("NewEvent aliases its data: %s", ev.Data())
	}

	out := ev.Data()
	out[2] = 'Y'
	if string(ev.Data()) != `{"status":"published"}` {
		t.Errorf("Data() returns an alias: %s", ev.Data())
	}
}

func TestEventMarshalJSON(t *testing.T) {
	u := URI{schema: "posts", id: "p-1"}
	uriJSON := `"xdb:///posts/p-1"`
	ist := time.FixedZone("IST", 5*3600+1800)

	tests := []struct {
		name string
		ev   Event
		want string
	}{
		{
			name: "patch with data",
			ev: NewEvent(
				"143",
				EventPatch,
				u,
				4,
				json.RawMessage(`{"status": "published"}`),
				time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC),
			),
			want: `{"cursor":"143","op":"patch","uri":` + uriJSON +
				`,"version":4,"data":{"status":"published"},"ts":"2026-12-21T10:00:00Z"}`,
		},
		{
			name: "delete without data",
			ev: NewEvent(
				"144",
				EventDelete,
				u,
				5,
				nil,
				time.Date(2026, 12, 21, 10, 0, 1, 500, time.UTC),
			),
			want: `{"cursor":"144","op":"delete","uri":` + uriJSON +
				`,"version":5,"ts":"2026-12-21T10:00:01.0000005Z"}`,
		},
		{
			name: "unlink without version",
			ev: NewEvent(
				"145",
				EventUnlink,
				u,
				0,
				json.RawMessage(`{"edge":"tags","dst":"xdb:///tags/go"}`),
				time.Date(2026, 12, 21, 15, 30, 0, 0, ist),
			),
			want: `{"cursor":"145","op":"unlink","uri":` + uriJSON +
				`,"data":{"edge":"tags","dst":"xdb:///tags/go"},"ts":"2026-12-21T10:00:00Z"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.ev)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("Marshal() =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestEventMarshalJSONInvalidData(t *testing.T) {
	ev := NewEvent("1", EventPut, URI{schema: "posts", id: "p-1"}, 1, json.RawMessage(`{bad`), time.Now())

	if _, err := ev.MarshalJSON(); err == nil {
		t.Fatalf("MarshalJSON() = nil error for invalid data")
	}
}
