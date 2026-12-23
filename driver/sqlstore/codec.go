package sqlstore

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// KV values, edge props, and event data are plain JSON, so an
// ejected database stays readable with plain SQL. Bytes and time values,
// which have no JSON form of their own, are tagged objects:
//
//	{"$bytes": "<base64>"}
//	{"$time":  "<RFC 3339 with nanoseconds, UTC>"}
//	{"$json":  <scalar JSON document>}
//
// A JSON number without a fraction or exponent decodes as [xdb.Int], any
// other number as [xdb.Float]. A JSON object or array decodes as [xdb.JSON].
// A JSON value whose document is a bare scalar (string, number, bool, null)
// or a single-key object using a reserved $ tag is wrapped with "$json" so it
// round-trips as [xdb.JSON] without colliding with scalar kinds.
const (
	tagBytes = "$bytes"
	tagTime  = "$time"
	tagJSON  = "$json"
)

// encodeJSONValue encodes v as JSON. The null [xdb.Value] encodes as null.
func encodeJSONValue(v xdb.Value) (json.RawMessage, error) {
	switch v.Kind() {
	case xdb.KindNull:
		return json.RawMessage("null"), nil
	case xdb.String:
		s, _ := v.AsString()
		return json.Marshal(s)
	case xdb.Int:
		n, _ := v.AsInt()
		return strconv.AppendInt(nil, n, 10), nil
	case xdb.Float:
		f, _ := v.AsFloat()
		return json.Marshal(f)
	case xdb.Bool:
		b, _ := v.AsBool()
		return strconv.AppendBool(nil, b), nil
	case xdb.Bytes:
		b, _ := v.AsBytes()
		return json.Marshal(map[string]string{
			tagBytes: base64.StdEncoding.EncodeToString(b),
		})
	case xdb.Time:
		t, _ := v.AsTime()
		return json.Marshal(map[string]string{
			tagTime: t.Format(time.RFC3339Nano),
		})
	case xdb.JSON:
		j, _ := v.AsJSON()
		if !json.Valid(j) {
			return nil, fmt.Errorf("%w: invalid JSON value", xdb.ErrInvalidArgument)
		}
		var buf bytes.Buffer
		if err := json.Compact(&buf, j); err != nil {
			return nil, err
		}
		compacted := buf.Bytes()
		if needsJSONTag(compacted) {
			return json.Marshal(map[string]json.RawMessage{
				tagJSON: json.RawMessage(compacted),
			})
		}
		return compacted, nil
	default:
		return nil, fmt.Errorf("%w: unknown kind %s", xdb.ErrInvalidArgument, v.Kind())
	}
}

// decodeJSONValue is the inverse of [encodeJSONValue].
func decodeJSONValue(raw []byte) (xdb.Value, error) {
	raw = bytes.TrimSpace(raw)
	if !json.Valid(raw) {
		return xdb.Value{}, fmt.Errorf("sqlstore: invalid stored JSON %q", raw)
	}

	switch raw[0] {
	case 'n':
		return xdb.Value{}, nil
	case 't', 'f':
		return xdb.BoolVal(raw[0] == 't'), nil
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return xdb.Value{}, err
		}
		return xdb.StringVal(s), nil
	case '[':
		return xdb.JSONVal(json.RawMessage(raw)), nil
	case '{':
		return decodeJSONObject(raw)
	default:
		return decodeJSONNumber(string(raw))
	}
}

func decodeJSONNumber(s string) (xdb.Value, error) {
	isFloat := strings.ContainsAny(s, ".eE")
	if !isFloat {
		n, err := strconv.ParseInt(s, 10, 64)
		if err == nil {
			return xdb.IntVal(n), nil
		}
	}

	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return xdb.Value{}, fmt.Errorf("sqlstore: invalid stored number %q", s)
	}
	return xdb.FloatVal(f), nil
}

// decodeJSONObject decodes a tagged bytes or time object, or any other object
// as [xdb.JSON].
func decodeJSONObject(raw []byte) (xdb.Value, error) {
	var tagged map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tagged); err != nil {
		return xdb.Value{}, err
	}

	plain := xdb.JSONVal(json.RawMessage(raw))
	if len(tagged) != 1 {
		return plain, nil
	}

	if b64, ok := tagged[tagBytes]; ok {
		var s string
		if err := json.Unmarshal(b64, &s); err != nil {
			return xdb.Value{}, fmt.Errorf("sqlstore: invalid %s: %w", tagBytes, err)
		}
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return xdb.Value{}, fmt.Errorf("sqlstore: invalid %s: %w", tagBytes, err)
		}
		return xdb.BytesVal(b), nil
	}

	if ts, ok := tagged[tagTime]; ok {
		var s string
		if err := json.Unmarshal(ts, &s); err != nil {
			return xdb.Value{}, fmt.Errorf("sqlstore: invalid %s: %w", tagTime, err)
		}
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return xdb.Value{}, fmt.Errorf("sqlstore: invalid %s: %w", tagTime, err)
		}
		return xdb.TimeVal(t), nil
	}

	if rawDoc, ok := tagged[tagJSON]; ok {
		var buf bytes.Buffer
		if err := json.Compact(&buf, rawDoc); err != nil {
			return xdb.Value{}, fmt.Errorf("sqlstore: invalid %s: %w", tagJSON, err)
		}
		return xdb.JSONVal(json.RawMessage(buf.Bytes())), nil
	}

	return plain, nil
}

// needsJSONTag reports whether a compacted JSON document must be wrapped with
// tagJSON to preserve its [xdb.JSON] kind on decode.
func needsJSONTag(compacted []byte) bool {
	if len(compacted) == 0 {
		return true
	}
	switch compacted[0] {
	case '[':
		return false
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(compacted, &obj); err != nil || len(obj) != 1 {
			return false
		}
		for k := range obj {
			return k == tagBytes || k == tagTime || k == tagJSON
		}
		return false
	default:
		return true
	}
}

// encodeAttrsJSON encodes attrs as one JSON object in name order. It skips
// null values and returns nil when no attribute remains.
func encodeAttrsJSON(attrs []xdb.AttrValue) (json.RawMessage, error) {
	return encodeAttrs(attrs, false)
}

// encodeDiffJSON encodes the attributes of a patch as one JSON object in name
// order. A null value stays null, because it unsets the attribute.
func encodeDiffJSON(attrs []xdb.AttrValue) (json.RawMessage, error) {
	return encodeAttrs(attrs, true)
}

func encodeAttrs(attrs []xdb.AttrValue, keepNull bool) (json.RawMessage, error) {
	sorted := slices.Clone(attrs)
	slices.SortFunc(sorted, func(a, b xdb.AttrValue) int {
		return strings.Compare(a.Name(), b.Name())
	})

	var buf bytes.Buffer
	n := 0
	for _, a := range sorted {
		if a.Value().IsNull() && !keepNull {
			continue
		}

		val, err := encodeJSONValue(a.Value())
		if err != nil {
			return nil, fmt.Errorf("attribute %q: %w", a.Name(), err)
		}
		key, err := json.Marshal(a.Name())
		if err != nil {
			return nil, err
		}

		if n == 0 {
			buf.WriteByte('{')
		} else {
			buf.WriteByte(',')
		}
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(val)
		n++
	}

	if n == 0 {
		return nil, nil
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// decodeAttrsJSON decodes a JSON object written by [encodeAttrsJSON] into
// attributes in name order. Empty or null input gives no attributes.
func decodeAttrsJSON(raw []byte) ([]xdb.AttrValue, error) {
	raw = bytes.TrimSpace(raw)
	isEmpty := len(raw) == 0 || string(raw) == "null"
	if isEmpty {
		return nil, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("sqlstore: invalid stored attributes: %w", err)
	}

	names := make([]string, 0, len(obj))
	for name := range obj {
		names = append(names, name)
	}
	slices.Sort(names)

	attrs := make([]xdb.AttrValue, 0, len(names))
	for _, name := range names {
		v, err := decodeJSONValue(obj[name])
		if err != nil {
			return nil, err
		}
		av, err := xdb.NewAttrValue(name, v)
		if err != nil {
			return nil, err
		}
		attrs = append(attrs, av)
	}
	return attrs, nil
}

// rawBytes returns the bytes of a scanned TEXT, BLOB, or JSON column, and
// false for NULL.
func rawBytes(raw any) ([]byte, bool) {
	switch x := raw.(type) {
	case nil:
		return nil, false
	case []byte:
		return x, true
	case string:
		return []byte(x), true
	default:
		return []byte(fmt.Sprint(x)), true
	}
}

// jsonArg returns raw as a string query argument, or nil for no document.
func jsonArg(raw json.RawMessage) any {
	if raw == nil {
		return nil
	}
	return string(raw)
}
