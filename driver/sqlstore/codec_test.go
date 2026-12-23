package sqlstore

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/xdb-dev/xdb"
)

func TestValueJSONRoundTrip(t *testing.T) {
	ts := time.Date(2026, 12, 21, 10, 30, 0, 123456789, time.UTC)

	tests := []struct {
		name string
		val  xdb.Value
		want string
	}{
		{name: "string", val: xdb.StringVal("dark"), want: `"dark"`},
		{name: "int", val: xdb.IntVal(2), want: `2`},
		{name: "negative int", val: xdb.IntVal(-7), want: `-7`},
		{name: "float", val: xdb.FloatVal(1.5), want: `1.5`},
		{name: "bool", val: xdb.BoolVal(true), want: `true`},
		{name: "bytes", val: xdb.BytesVal([]byte{1, 2}), want: `{"$bytes":"AQI="}`},
		{name: "time", val: xdb.TimeVal(ts), want: `{"$time":"2026-12-21T10:30:00.123456789Z"}`},
		{name: "json object", val: xdb.JSONVal(json.RawMessage(`{"a":[1,2]}`)), want: `{"a":[1,2]}`},
		{name: "json array", val: xdb.JSONVal(json.RawMessage(`[1,"x"]`)), want: `[1,"x"]`},
		{name: "json string", val: xdb.JSONVal(json.RawMessage(`"text"`)), want: `{"$json":"text"}`},
		{name: "json number", val: xdb.JSONVal(json.RawMessage(`42`)), want: `{"$json":42}`},
		{name: "json bool", val: xdb.JSONVal(json.RawMessage(`true`)), want: `{"$json":true}`},
		{name: "json null", val: xdb.JSONVal(json.RawMessage(`null`)), want: `{"$json":null}`},
		{name: "json reserved key", val: xdb.JSONVal(json.RawMessage(`{"$time":"raw"}`)), want: `{"$json":{"$time":"raw"}}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := encodeJSONValue(tc.val)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			if string(raw) != tc.want {
				t.Errorf("encode = %s, want %s", raw, tc.want)
			}

			got, err := decodeJSONValue(raw)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !got.Equal(tc.val) {
				t.Errorf("decode = %v (%s), want %v (%s)", got, got.Kind(), tc.val, tc.val.Kind())
			}
		})
	}
}

func TestDecodeJSONValue(t *testing.T) {
	tests := []struct {
		raw     string
		want    xdb.Value
		wantErr bool
	}{
		{raw: `null`, want: xdb.Value{}},
		{raw: ` 3 `, want: xdb.IntVal(3)},
		{raw: `3.0`, want: xdb.FloatVal(3)},
		{raw: `1e3`, want: xdb.FloatVal(1000)},
		{raw: `false`, want: xdb.BoolVal(false)},
		{raw: `{"$bytes":"AQI=","x":1}`, want: xdb.JSONVal(json.RawMessage(`{"$bytes":"AQI=","x":1}`))},
		{raw: `{"$time":"nope"}`, wantErr: true},
		{raw: `{`, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := decodeJSONValue([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !got.Equal(tc.want) {
				t.Errorf("got %v (%s), want %v (%s)", got, got.Kind(), tc.want, tc.want.Kind())
			}
		})
	}
}

func TestAttrsJSON(t *testing.T) {
	attrs := []xdb.AttrValue{
		mustAttr(t, "theme", xdb.StringVal("dark")),
		mustAttr(t, "editor.tab_size", xdb.IntVal(2)),
		mustAttr(t, "gone", xdb.Value{}),
	}

	raw, err := encodeAttrsJSON(attrs)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	want := `{"editor.tab_size":2,"theme":"dark"}`
	if string(raw) != want {
		t.Errorf("encode = %s, want %s", raw, want)
	}

	got, err := decodeAttrsJSON(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != 2 || got[0].Name() != "editor.tab_size" || got[1].Name() != "theme" {
		t.Errorf("decode = %v", got)
	}

	empty, err := encodeAttrsJSON(nil)
	if err != nil || empty != nil {
		t.Errorf("encode nil = %s, %v; want nil", empty, err)
	}

	none, err := decodeAttrsJSON(nil)
	if err != nil || len(none) != 0 {
		t.Errorf("decode nil = %v, %v", none, err)
	}
}

func mustAttr(t *testing.T, name string, v xdb.Value) xdb.AttrValue {
	t.Helper()

	av, err := xdb.NewAttrValue(name, v)
	if err != nil {
		t.Fatalf("NewAttrValue: %v", err)
	}
	return av
}
