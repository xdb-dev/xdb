package duckdb

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/xdb-dev/xdb"
)

// The event data of a bulk write uses the encoding of [sqlstore]: plain
// JSON, with a tagged object for each value that has no JSON form of its own.
const (
	tagBytes = "$bytes"
	tagTime  = "$time"
	tagJSON  = "$json"
)

// eventData returns the non-null attributes of rec as the text of one JSON
// object in name order, or nil when there are none.
func eventData(rec xdb.Record) (any, error) {
	var buf bytes.Buffer
	for name, v := range rec.Attrs() {
		if v.IsNull() {
			continue
		}

		key, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		val, err := encodeJSON(v)
		if err != nil {
			return nil, fmt.Errorf("attribute %q: %w", name, err)
		}

		sep := byte(',')
		if buf.Len() == 0 {
			sep = '{'
		}
		buf.WriteByte(sep)
		buf.Write(key)
		buf.WriteByte(':')
		buf.Write(val)
	}

	if buf.Len() == 0 {
		return nil, nil
	}
	buf.WriteByte('}')
	return buf.String(), nil
}

func encodeJSON(v xdb.Value) ([]byte, error) {
	switch v.Kind() {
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
		return json.Marshal(map[string]string{tagBytes: base64.StdEncoding.EncodeToString(b)})
	case xdb.Time:
		t, _ := v.AsTime()
		return json.Marshal(map[string]string{tagTime: t.Format(time.RFC3339Nano)})
	case xdb.JSON:
		j, _ := v.AsJSON()
		var buf bytes.Buffer
		if err := json.Compact(&buf, j); err != nil {
			return nil, invalidArgument("duckdb: invalid JSON value: %v", err)
		}
		if needsTag(buf.Bytes()) {
			return json.Marshal(map[string]json.RawMessage{tagJSON: buf.Bytes()})
		}
		return buf.Bytes(), nil
	default:
		return nil, invalidArgument("duckdb: cannot encode a %s value", v.Kind())
	}
}

// needsTag reports whether a compact JSON document reads as another kind
// without [tagJSON]: a scalar, or an object that looks like a tagged value.
func needsTag(doc []byte) bool {
	switch doc[0] {
	case '[':
		return false
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(doc, &obj); err != nil || len(obj) != 1 {
			return false
		}
		for key := range obj {
			return key == tagBytes || key == tagTime || key == tagJSON
		}
		return false
	default:
		return true
	}
}
