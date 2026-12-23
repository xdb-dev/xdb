package xdb

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"time"
)

// Kind identifies the type of a [Value] or schema [FieldDef].
type Kind uint8

const (
	KindNull Kind = iota
	String
	Int
	Float
	Bool
	Bytes
	Time
	JSON
)

// String returns the lowercase type name (e.g. "string", "int", "time").
func (k Kind) String() string {
	switch k {
	case String:
		return "string"
	case Int:
		return "int"
	case Float:
		return "float"
	case Bool:
		return "bool"
	case Bytes:
		return "bytes"
	case Time:
		return "time"
	case JSON:
		return "json"
	default:
		return "null"
	}
}

// Value is a compact, immutable typed value (32 bytes, zero heap allocations
// for scalars).
//
// Scalar kinds (Int, Float, Bool) are stored inline in num; Time is stored
// inline as Unix seconds in num plus nanoseconds in nsec (full time.Time range,
// including zero time.Time{}). Bytes and JSON payloads are copied into str on
// construction and cloned on read so callers can never mutate a [Value].
type Value struct {
	kind Kind
	nsec int32  // fits in alignment padding after kind; nanoseconds for Time
	num  uint64 // int64, float64 bits, bool (0/1), or Time Unix seconds
	str  string // String, immutable copy of Bytes, or immutable copy of JSON
}

// Typed constructors.
func StringVal(v string) Value { return Value{kind: String, str: v} }
func IntVal(v int64) Value     { return Value{kind: Int, num: uint64(v)} }
func FloatVal(v float64) Value { return Value{kind: Float, num: math.Float64bits(v)} }
func BoolVal(v bool) Value {
	var n uint64
	if v {
		n = 1
	}
	return Value{kind: Bool, num: n}
}
func BytesVal(v []byte) Value { return Value{kind: Bytes, str: string(v)} }
func TimeVal(v time.Time) Value {
	utc := v.UTC()
	return Value{
		kind: Time,
		nsec: int32(utc.Nanosecond()),
		num:  uint64(utc.Unix()),
	}
}
func JSONVal(v json.RawMessage) Value { return Value{kind: JSON, str: string(v)} }

// ValueOf converts a supported Go value into an immutable [Value], returning
// an error for unsupported types instead of panicking. A nil input returns the
// zero null [Value] (KindNull) with a nil error.
//
// Supported types: [Value], string, bool, all signed and unsigned integer
// types (unsigned values above math.MaxInt64 are rejected), float32, float64,
// []byte, [time.Time], and [json.RawMessage] (which must be valid JSON).
// Errors match both [ErrInvalidArgument] and [ErrTypeMismatch].
func ValueOf(v any) (Value, error) {
	switch x := v.(type) {
	case nil:
		return Value{}, nil
	case Value:
		return x, nil
	case string:
		return StringVal(x), nil
	case bool:
		return BoolVal(x), nil
	case int:
		return IntVal(int64(x)), nil
	case int8:
		return IntVal(int64(x)), nil
	case int16:
		return IntVal(int64(x)), nil
	case int32:
		return IntVal(int64(x)), nil
	case int64:
		return IntVal(x), nil
	case uint:
		return uintValue(uint64(x))
	case uint8:
		return IntVal(int64(x)), nil
	case uint16:
		return IntVal(int64(x)), nil
	case uint32:
		return IntVal(int64(x)), nil
	case uint64:
		return uintValue(x)
	case float32:
		return FloatVal(float64(x)), nil
	case float64:
		return FloatVal(x), nil
	case []byte:
		return BytesVal(x), nil
	case time.Time:
		return TimeVal(x), nil
	case json.RawMessage:
		if !json.Valid(x) {
			return Value{}, unsupported("invalid JSON")
		}
		return JSONVal(x), nil
	default:
		return Value{}, unsupported("unsupported type %T", v)
	}
}

func uintValue(x uint64) (Value, error) {
	if x > math.MaxInt64 {
		return Value{}, unsupported("unsigned integer %d overflows int64", x)
	}
	return IntVal(int64(x)), nil
}

// errUnsupported matches both sentinels that a [ValueOf] error carries.
var errUnsupported = errors.Join(ErrInvalidArgument, ErrTypeMismatch)

func unsupported(format string, args ...any) error {
	return invalidArg(errUnsupported, "", format, args...)
}

// mismatch returns the error of a typed accessor called on the wrong kind.
func (v Value) mismatch(want Kind) error {
	return invalidArg(ErrTypeMismatch, "", "value is %s, not %s", v.kind, want)
}

// Kind returns the value's [Kind].
func (v Value) Kind() Kind { return v.kind }

// IsNull reports whether v is the zero/null value.
func (v Value) IsNull() bool { return v.kind == KindNull }

// Typed accessors return [ErrTypeMismatch] when v has a different kind.
// AsBytes and AsJSON return fresh copies so the underlying Value stays immutable.

// AsString returns the string of a [String] value.
func (v Value) AsString() (string, error) {
	if v.kind != String {
		return "", v.mismatch(String)
	}
	return v.str, nil
}

// AsInt returns the integer of an [Int] value.
func (v Value) AsInt() (int64, error) {
	if v.kind != Int {
		return 0, v.mismatch(Int)
	}
	return int64(v.num), nil
}

// AsFloat returns the number of a [Float] value.
func (v Value) AsFloat() (float64, error) {
	if v.kind != Float {
		return 0, v.mismatch(Float)
	}
	return math.Float64frombits(v.num), nil
}

// AsBool returns the boolean of a [Bool] value.
func (v Value) AsBool() (bool, error) {
	if v.kind != Bool {
		return false, v.mismatch(Bool)
	}
	return v.num == 1, nil
}

// AsBytes returns a fresh copy of the bytes of a [Bytes] value.
func (v Value) AsBytes() ([]byte, error) {
	if v.kind != Bytes {
		return nil, v.mismatch(Bytes)
	}
	return []byte(v.str), nil
}

// AsTime returns the instant of a [Time] value in UTC.
func (v Value) AsTime() (time.Time, error) {
	if v.kind != Time {
		return time.Time{}, v.mismatch(Time)
	}
	return time.Unix(int64(v.num), int64(v.nsec)).UTC(), nil
}

// AsJSON returns a fresh copy of the document of a [JSON] value.
func (v Value) AsJSON() (json.RawMessage, error) {
	if v.kind != JSON {
		return nil, v.mismatch(JSON)
	}
	return json.RawMessage(v.str), nil
}

// Equal reports whether v and other have the same kind and the same stored
// data. Times compare as instants. Floats compare by bits, so NaN equals NaN
// and 0.0 differs from -0.0. Values of different kinds are never equal.
func (v Value) Equal(other Value) bool {
	return v == other
}

// String formats v for display: "null", the string itself, a decimal number,
// "true" or "false", standard base64 for bytes, RFC 3339 with nanoseconds for
// times, and the raw document for JSON.
func (v Value) String() string {
	switch v.kind {
	case String, JSON:
		return v.str
	case Int:
		return strconv.FormatInt(int64(v.num), 10)
	case Float:
		return strconv.FormatFloat(math.Float64frombits(v.num), 'g', -1, 64)
	case Bool:
		return strconv.FormatBool(v.num == 1)
	case Bytes:
		return base64.StdEncoding.EncodeToString([]byte(v.str))
	case Time:
		t := time.Unix(int64(v.num), int64(v.nsec)).UTC()
		return t.Format(time.RFC3339Nano)
	default:
		return "null"
	}
}
