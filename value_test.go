package xdb

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"
	"unsafe"
)

func TestValueSize(t *testing.T) {
	if got := unsafe.Sizeof(Value{}); got != 32 {
		t.Errorf("unsafe.Sizeof(Value{}) = %d, want 32", got)
	}
}

func TestValueOf(t *testing.T) {
	ts := time.Date(2026, 12, 21, 10, 30, 0, 123456789, time.UTC)

	tests := []struct {
		name string
		in   any
		want Value
	}{
		{name: "nil", in: nil, want: Value{}},
		{name: "value", in: IntVal(7), want: IntVal(7)},
		{name: "string", in: "hi", want: StringVal("hi")},
		{name: "empty string", in: "", want: StringVal("")},
		{name: "bool true", in: true, want: BoolVal(true)},
		{name: "bool false", in: false, want: BoolVal(false)},
		{name: "int", in: int(-3), want: IntVal(-3)},
		{name: "int8", in: int8(math.MinInt8), want: IntVal(math.MinInt8)},
		{name: "int16", in: int16(math.MaxInt16), want: IntVal(math.MaxInt16)},
		{name: "int32", in: int32(math.MinInt32), want: IntVal(math.MinInt32)},
		{name: "int64", in: int64(math.MaxInt64), want: IntVal(math.MaxInt64)},
		{name: "uint", in: uint(9), want: IntVal(9)},
		{name: "uint8", in: uint8(math.MaxUint8), want: IntVal(math.MaxUint8)},
		{name: "uint16", in: uint16(math.MaxUint16), want: IntVal(math.MaxUint16)},
		{name: "uint32", in: uint32(math.MaxUint32), want: IntVal(math.MaxUint32)},
		{name: "uint64 max int64", in: uint64(math.MaxInt64), want: IntVal(math.MaxInt64)},
		{name: "float32", in: float32(1.5), want: FloatVal(1.5)},
		{name: "float64", in: 2.25, want: FloatVal(2.25)},
		{name: "bytes", in: []byte("raw"), want: BytesVal([]byte("raw"))},
		{name: "time", in: ts, want: TimeVal(ts)},
		{name: "json", in: json.RawMessage(`{"a":1}`), want: JSONVal(json.RawMessage(`{"a":1}`))},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValueOf(tt.in)
			if err != nil {
				t.Fatalf("ValueOf(%#v) error = %v", tt.in, err)
			}
			if !got.Equal(tt.want) {
				t.Errorf("ValueOf(%#v) = %v (%s), want %v (%s)", tt.in, got, got.Kind(), tt.want, tt.want.Kind())
			}
		})
	}
}

func TestValueOfInvalid(t *testing.T) {
	str := "x"

	tests := []struct {
		name string
		in   any
	}{
		{name: "uint64 overflow", in: uint64(math.MaxInt64) + 1},
		{name: "uint overflow", in: uint(math.MaxInt64) + 1},
		{name: "invalid json", in: json.RawMessage(`{"a":`)},
		{name: "empty json", in: json.RawMessage(nil)},
		{name: "pointer", in: &str},
		{name: "struct", in: struct{ A int }{A: 1}},
		{name: "map", in: map[string]any{"a": 1}},
		{name: "slice", in: []string{"a"}},
		{name: "complex", in: complex(1, 2)},
		{name: "func", in: func() {}},
		{name: "channel", in: make(chan int)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValueOf(tt.in)
			assertInvalid(t, err, ErrInvalidArgument)

			if !errors.Is(err, ErrTypeMismatch) {
				t.Errorf("errors.Is(%v, ErrTypeMismatch) = false", err)
			}
			if !got.IsNull() {
				t.Errorf("ValueOf() = %v, want null on error", got)
			}
		})
	}
}

func TestValueAccessors(t *testing.T) {
	ts := time.Date(2026, 12, 21, 10, 30, 0, 123456789, time.UTC)

	tests := []struct {
		name  string
		value Value
		kind  Kind
		check func(t *testing.T, v Value)
	}{
		{
			name:  "string",
			value: StringVal("hello"),
			kind:  String,
			check: func(t *testing.T, v Value) {
				got, err := v.AsString()
				if err != nil || got != "hello" {
					t.Errorf("AsString() = %q, %v", got, err)
				}
			},
		},
		{
			name:  "int",
			value: IntVal(math.MinInt64),
			kind:  Int,
			check: func(t *testing.T, v Value) {
				got, err := v.AsInt()
				if err != nil || got != math.MinInt64 {
					t.Errorf("AsInt() = %d, %v", got, err)
				}
			},
		},
		{
			name:  "float",
			value: FloatVal(-0.125),
			kind:  Float,
			check: func(t *testing.T, v Value) {
				got, err := v.AsFloat()
				if err != nil || got != -0.125 {
					t.Errorf("AsFloat() = %v, %v", got, err)
				}
			},
		},
		{
			name:  "float infinity",
			value: FloatVal(math.Inf(1)),
			kind:  Float,
			check: func(t *testing.T, v Value) {
				got, err := v.AsFloat()
				if err != nil || !math.IsInf(got, 1) {
					t.Errorf("AsFloat() = %v, %v", got, err)
				}
			},
		},
		{
			name:  "bool",
			value: BoolVal(true),
			kind:  Bool,
			check: func(t *testing.T, v Value) {
				got, err := v.AsBool()
				if err != nil || !got {
					t.Errorf("AsBool() = %v, %v", got, err)
				}
			},
		},
		{
			name:  "bytes",
			value: BytesVal([]byte{0, 1, 2, 255}),
			kind:  Bytes,
			check: func(t *testing.T, v Value) {
				got, err := v.AsBytes()
				if err != nil || !bytes.Equal(got, []byte{0, 1, 2, 255}) {
					t.Errorf("AsBytes() = %v, %v", got, err)
				}
			},
		},
		{
			name:  "time",
			value: TimeVal(ts),
			kind:  Time,
			check: func(t *testing.T, v Value) {
				got, err := v.AsTime()
				if err != nil || !got.Equal(ts) {
					t.Errorf("AsTime() = %v, %v", got, err)
				}
			},
		},
		{
			name:  "json",
			value: JSONVal(json.RawMessage(`[1,2]`)),
			kind:  JSON,
			check: func(t *testing.T, v Value) {
				got, err := v.AsJSON()
				if err != nil || string(got) != `[1,2]` {
					t.Errorf("AsJSON() = %s, %v", got, err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.value.Kind(); got != tt.kind {
				t.Errorf("Kind() = %s, want %s", got, tt.kind)
			}
			if tt.value.IsNull() {
				t.Error("IsNull() = true")
			}
			tt.check(t, tt.value)
		})
	}
}

func TestValueAccessorMismatch(t *testing.T) {
	values := []Value{
		{},
		StringVal("s"),
		IntVal(1),
		FloatVal(1),
		BoolVal(true),
		BytesVal([]byte("b")),
		TimeVal(time.Unix(0, 0)),
		JSONVal(json.RawMessage(`1`)),
	}

	accessors := map[Kind]func(Value) error{
		String: func(v Value) error { _, err := v.AsString(); return err },
		Int:    func(v Value) error { _, err := v.AsInt(); return err },
		Float:  func(v Value) error { _, err := v.AsFloat(); return err },
		Bool:   func(v Value) error { _, err := v.AsBool(); return err },
		Bytes:  func(v Value) error { _, err := v.AsBytes(); return err },
		Time:   func(v Value) error { _, err := v.AsTime(); return err },
		JSON:   func(v Value) error { _, err := v.AsJSON(); return err },
	}

	for _, v := range values {
		for kind, access := range accessors {
			name := "As" + kind.String() + " on " + v.Kind().String()

			t.Run(name, func(t *testing.T) {
				err := access(v)
				if kind == v.Kind() {
					if err != nil {
						t.Errorf("error = %v, want nil", err)
					}
					return
				}
				assertInvalid(t, err, ErrTypeMismatch)
			})
		}
	}
}

func TestValueTimeRange(t *testing.T) {
	tests := []struct {
		name string
		in   time.Time
	}{
		{name: "zero time", in: time.Time{}},
		{name: "unix epoch", in: time.Unix(0, 0).UTC()},
		{name: "before epoch", in: time.Date(1969, 7, 20, 20, 17, 40, 999999999, time.UTC)},
		{name: "year 1", in: time.Date(1, 1, 1, 0, 0, 0, 1, time.UTC)},
		{name: "year 9999", in: time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := TimeVal(tt.in).AsTime()
			if err != nil {
				t.Fatalf("AsTime() error = %v", err)
			}
			if got != tt.in {
				t.Errorf("AsTime() = %#v, want %#v", got, tt.in)
			}
		})
	}

	zero, err := TimeVal(time.Time{}).AsTime()
	if err != nil {
		t.Fatalf("AsTime() error = %v", err)
	}
	if !zero.IsZero() {
		t.Errorf("AsTime().IsZero() = false for %v", zero)
	}
}

func TestValueTimeNormalizesToUTC(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	local := time.Date(2026, 12, 21, 16, 0, 0, 5, ist)
	utc := local.UTC()

	if !TimeVal(local).Equal(TimeVal(utc)) {
		t.Error("TimeVal(local) != TimeVal(utc) for the same instant")
	}

	got, err := TimeVal(local).AsTime()
	if err != nil {
		t.Fatalf("AsTime() error = %v", err)
	}
	if got.Location() != time.UTC {
		t.Errorf("AsTime().Location() = %v, want UTC", got.Location())
	}
	if got != utc {
		t.Errorf("AsTime() = %v, want %v", got, utc)
	}

	withMono := time.Now()
	fromMono, err := TimeVal(withMono).AsTime()
	if err != nil {
		t.Fatalf("AsTime() error = %v", err)
	}
	if !fromMono.Equal(withMono) {
		t.Errorf("AsTime() = %v, want %v", fromMono, withMono)
	}
}

func TestValueImmutability(t *testing.T) {
	t.Run("bytes input", func(t *testing.T) {
		in := []byte("abc")
		v := BytesVal(in)
		in[0] = 'X'

		got, _ := v.AsBytes()
		if string(got) != "abc" {
			t.Errorf("AsBytes() = %q after input mutation", got)
		}
	})

	t.Run("bytes output", func(t *testing.T) {
		v := BytesVal([]byte("abc"))
		out, _ := v.AsBytes()
		out[0] = 'X'

		again, _ := v.AsBytes()
		if string(again) != "abc" {
			t.Errorf("AsBytes() = %q after output mutation", again)
		}
	})

	t.Run("json input", func(t *testing.T) {
		in := json.RawMessage(`[1]`)
		v := JSONVal(in)
		in[1] = '9'

		got, _ := v.AsJSON()
		if string(got) != `[1]` {
			t.Errorf("AsJSON() = %s after input mutation", got)
		}
	})

	t.Run("json output", func(t *testing.T) {
		v := JSONVal(json.RawMessage(`[1]`))
		out, _ := v.AsJSON()
		out[1] = '9'

		again, _ := v.AsJSON()
		if string(again) != `[1]` {
			t.Errorf("AsJSON() = %s after output mutation", again)
		}
	})

	t.Run("value of bytes input", func(t *testing.T) {
		in := []byte("abc")
		v, err := ValueOf(in)
		if err != nil {
			t.Fatalf("ValueOf() error = %v", err)
		}
		in[0] = 'X'

		got, _ := v.AsBytes()
		if string(got) != "abc" {
			t.Errorf("AsBytes() = %q after input mutation", got)
		}
	})
}

func TestValueEqual(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)

	tests := []struct {
		name string
		a    Value
		b    Value
		want bool
	}{
		{name: "null null", a: Value{}, b: Value{}, want: true},
		{name: "same string", a: StringVal("a"), b: StringVal("a"), want: true},
		{name: "different string", a: StringVal("a"), b: StringVal("b"), want: false},
		{name: "same int", a: IntVal(1), b: IntVal(1), want: true},
		{name: "int vs float", a: IntVal(1), b: FloatVal(1), want: false},
		{name: "int vs bool", a: IntVal(1), b: BoolVal(true), want: false},
		{name: "string vs bytes", a: StringVal("a"), b: BytesVal([]byte("a")), want: false},
		{name: "string vs json", a: StringVal("1"), b: JSONVal(json.RawMessage(`1`)), want: false},
		{name: "same time", a: TimeVal(ts), b: TimeVal(ts), want: true},
		{name: "different nanos", a: TimeVal(ts), b: TimeVal(ts.Add(1)), want: false},
		{name: "same bytes", a: BytesVal([]byte{1}), b: BytesVal([]byte{1}), want: true},
		{name: "null vs empty string", a: Value{}, b: StringVal(""), want: false},
		{name: "null vs zero int", a: Value{}, b: IntVal(0), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a.Equal(tt.b); got != tt.want {
				t.Errorf("Equal() = %v, want %v", got, tt.want)
			}
			if got := tt.b.Equal(tt.a); got != tt.want {
				t.Errorf("reverse Equal() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValueString(t *testing.T) {
	tests := []struct {
		name  string
		value Value
		want  string
	}{
		{name: "null", value: Value{}, want: "null"},
		{name: "string", value: StringVal("hi"), want: "hi"},
		{name: "int", value: IntVal(-42), want: "-42"},
		{name: "float", value: FloatVal(1.5), want: "1.5"},
		{name: "float large", value: FloatVal(1e21), want: "1e+21"},
		{name: "bool", value: BoolVal(false), want: "false"},
		{name: "bytes", value: BytesVal([]byte("hi")), want: "aGk="},
		{
			name:  "time",
			value: TimeVal(time.Date(2026, 12, 21, 10, 30, 0, 5, time.UTC)),
			want:  "2026-12-21T10:30:00.000000005Z",
		},
		{name: "json", value: JSONVal(json.RawMessage(`{"a":1}`)), want: `{"a":1}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.value.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}

// Sinks keep the compiler from eliding the measured calls.
var (
	sinkValue Value
	sinkInt   int64
	sinkFloat float64
	sinkBool  bool
	sinkTime  time.Time
	sinkErr   error
)

func TestValueScalarZeroAllocs(t *testing.T) {
	ts := time.Date(2026, 12, 21, 10, 30, 0, 123, time.UTC)
	intV := IntVal(42)
	floatV := FloatVal(4.2)
	boolV := BoolVal(true)
	timeV := TimeVal(ts)

	tests := []struct {
		name string
		fn   func()
	}{
		{name: "IntVal", fn: func() { sinkValue = IntVal(42) }},
		{name: "FloatVal", fn: func() { sinkValue = FloatVal(4.2) }},
		{name: "BoolVal", fn: func() { sinkValue = BoolVal(true) }},
		{name: "TimeVal", fn: func() { sinkValue = TimeVal(ts) }},
		{name: "AsInt", fn: func() { sinkInt, sinkErr = intV.AsInt() }},
		{name: "AsFloat", fn: func() { sinkFloat, sinkErr = floatV.AsFloat() }},
		{name: "AsBool", fn: func() { sinkBool, sinkErr = boolV.AsBool() }},
		{name: "AsTime", fn: func() { sinkTime, sinkErr = timeV.AsTime() }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := testing.AllocsPerRun(1000, tt.fn); got != 0 {
				t.Errorf("allocs/op = %v, want 0", got)
			}
		})
	}
}

func BenchmarkValueScalars(b *testing.B) {
	ts := time.Date(2026, 12, 21, 10, 30, 0, 123, time.UTC)
	intV := IntVal(42)
	floatV := FloatVal(4.2)
	boolV := BoolVal(true)
	timeV := TimeVal(ts)

	b.Run("IntVal", func(b *testing.B) {
		b.ReportAllocs()
		for i := range b.N {
			sinkValue = IntVal(int64(i))
		}
	})
	b.Run("FloatVal", func(b *testing.B) {
		b.ReportAllocs()
		for i := range b.N {
			sinkValue = FloatVal(float64(i))
		}
	})
	b.Run("BoolVal", func(b *testing.B) {
		b.ReportAllocs()
		for i := range b.N {
			sinkValue = BoolVal(i%2 == 0)
		}
	})
	b.Run("TimeVal", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sinkValue = TimeVal(ts)
		}
	})
	b.Run("AsInt", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sinkInt, sinkErr = intV.AsInt()
		}
	})
	b.Run("AsFloat", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sinkFloat, sinkErr = floatV.AsFloat()
		}
	})
	b.Run("AsBool", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sinkBool, sinkErr = boolV.AsBool()
		}
	})
	b.Run("AsTime", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			sinkTime, sinkErr = timeV.AsTime()
		}
	})
}
