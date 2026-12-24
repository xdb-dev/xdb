package main

import (
	"bytes"
	"encoding/json"
	"io"
	"iter"

	"github.com/xdb-dev/xdb"
)

// tableChunk is the number of records that a streamed table aligns at once.
const tableChunk = 256

// streamRecords writes the records of seq as they arrive. Without --output it
// writes a table on a terminal and NDJSON otherwise.
func (a *app) streamRecords(seq iter.Seq2[xdb.Record, error]) error {
	format, err := a.format()
	if err != nil {
		return err
	}

	switch {
	case format == formatTable:
		return streamTable(a.stdout, seq)
	case a.output == formatJSON:
		return streamJSON(a.stdout, seq)
	default:
		return streamNDJSON(a.stdout, seq)
	}
}

func streamNDJSON(w io.Writer, seq iter.Seq2[xdb.Record, error]) error {
	for rec, err := range seq {
		if err != nil {
			return err
		}
		obj, err := recordObject(rec)
		if err != nil {
			return err
		}
		if err := writeJSON(w, obj, false); err != nil {
			return err
		}
	}
	return nil
}

// streamJSON writes {"items": [...]} in the layout of [app.emitList], one item
// at a time. After an error in the middle of seq the document stays open, so a
// partial scan does not parse as a complete one.
func streamJSON(w io.Writer, seq iter.Seq2[xdb.Record, error]) error {
	const (
		prefix = "    "
		indent = "  "
	)

	n := 0
	for rec, err := range seq {
		if err != nil {
			return err
		}
		obj, err := recordObject(rec)
		if err != nil {
			return err
		}
		raw, err := marshalNoEscape(obj)
		if err != nil {
			return err
		}

		var buf bytes.Buffer
		if n == 0 {
			buf.WriteString("{\n  \"items\": [\n")
		} else {
			buf.WriteString(",\n")
		}
		buf.WriteString(prefix)
		if err := json.Indent(&buf, raw, prefix, indent); err != nil {
			return err
		}
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
		n++
	}

	end := "\n  ]\n}\n"
	if n == 0 {
		end = "{\n  \"items\": []\n}\n"
	}
	_, err := io.WriteString(w, end)
	return err
}

// streamTable writes one aligned table with its own header for each
// [tableChunk] records, because the records of a KV schema can differ in
// attributes.
func streamTable(w io.Writer, seq iter.Seq2[xdb.Record, error]) error {
	recs := make([]xdb.Record, 0, tableChunk)
	for rec, err := range seq {
		if err != nil {
			return err
		}
		recs = append(recs, rec)
		if len(recs) < tableChunk {
			continue
		}
		if err := recordsTable(recs).write(w); err != nil {
			return err
		}
		recs = recs[:0]
	}

	if len(recs) == 0 {
		return nil
	}
	return recordsTable(recs).write(w)
}
