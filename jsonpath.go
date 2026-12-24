package xdb

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// maxExactFloat is the largest magnitude below which every whole float64 is
// one exact integer.
const maxExactFloat = 1 << 53

// JSONPath returns the value at path inside a [JSON] value, or the whole
// document for an empty path. Each segment is an object key; arrays are not
// indexed. It reports false for a missing key, a JSON null, or a v of another
// kind.
//
// A JSON string, number, or bool becomes a [String], [Int], [Float], or [Bool]
// value, and an object or array becomes a compact [JSON] value. JSON has one
// number type, so 2.0 is the [Int] 2.
func (v Value) JSONPath(path ...string) (Value, bool) {
	if v.kind != JSON {
		return Value{}, false
	}

	raw := json.RawMessage(v.str)
	for _, key := range path {
		if jsonStart(raw) != '{' {
			return Value{}, false
		}

		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return Value{}, false
		}
		next, ok := obj[key]
		if !ok {
			return Value{}, false
		}
		raw = next
	}
	return jsonNodeValue(raw)
}

func jsonNodeValue(raw json.RawMessage) (Value, bool) {
	if !json.Valid(raw) {
		return Value{}, false
	}

	switch jsonStart(raw) {
	case 'n':
		return Value{}, false
	case '{', '[':
		var buf bytes.Buffer
		if err := json.Compact(&buf, raw); err != nil {
			return Value{}, false
		}
		return JSONVal(buf.Bytes()), true
	}

	v, err := parseFilterScalar(raw)
	if err != nil {
		return Value{}, false
	}
	return wholeNumber(v), true
}

// wholeNumber returns a [Float] with a whole value as an [Int], and any other
// value unchanged.
func wholeNumber(v Value) Value {
	if v.kind != Float {
		return v
	}

	f := rawFloat(v)
	isWhole := f == math.Trunc(f) && math.Abs(f) <= maxExactFloat
	if !isWhole {
		return v
	}
	return IntVal(int64(f))
}

// SplitJSONPath splits a field such as "props.utm.source" into the attribute
// "props" and the path "utm", "source" inside its [JSON] value. It reports
// false when field has no dot, or when a segment is not a non-empty name of
// [a-zA-Z0-9_-]. A valid segment is safe to inline in a SQL path literal.
func SplitJSONPath(field string) (attr string, path []string, ok bool) {
	segments := strings.Split(field, ".")
	if len(segments) < 2 {
		return "", nil, false
	}

	for _, s := range segments {
		if !validPathSegment(s) {
			return "", nil, false
		}
	}
	return segments[0], segments[1:], true
}

func validPathSegment(s string) bool {
	return validName(s) && !strings.Contains(s, ".")
}

// recordPathValue reads the JSON path field of rec.
func recordPathValue(rec Record, field string) (Value, bool) {
	attr, path, ok := SplitJSONPath(field)
	if !ok {
		return Value{}, false
	}
	return rec.attrs[attr].JSONPath(path...)
}

// checkFilterPaths rejects a dotted field of f that is not a valid JSON path.
func checkFilterPaths(f Filter) error {
	if strings.Contains(f.field, ".") {
		if _, _, ok := SplitJSONPath(f.field); !ok {
			return invalidFilter("field %s: want path segments of [a-zA-Z0-9_-]", strconv.Quote(f.field))
		}
	}

	if f.not != nil {
		if err := checkFilterPaths(*f.not); err != nil {
			return err
		}
	}
	for _, terms := range [][]Filter{f.and, f.or} {
		for _, t := range terms {
			if err := checkFilterPaths(t); err != nil {
				return err
			}
		}
	}
	return nil
}
