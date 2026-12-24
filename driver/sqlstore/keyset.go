package sqlstore

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/xdb-dev/xdb"
)

// Keyset pagination continues a list after the sort key of the last record
// that the caller saw, so a page neither reads the earlier records nor shifts
// under concurrent writes. The exported names of this file are shared with
// SQL drivers that build their own queries, such as driver/postgres.

// Cursor is the decoded form of [xdb.Page.NextCursor]: the position of one
// record in a list.
type Cursor struct {
	Order []string    // the OrderBy fields of the list
	Key   []xdb.Value // the value of each Order field, null when unset
	ID    string      // the record ID, which breaks ties
}

// cursorWire is the JSON inside a cursor token.
type cursorWire struct {
	Order []string      `json:"o,omitempty"`
	Key   []cursorValue `json:"k,omitempty"`
	ID    string        `json:"id"`
}

// cursorValue holds the exact bytes of a value. JSON scalars would lose the
// kind of a whole float and the bytes of text that is not UTF-8.
type cursorValue struct {
	Kind xdb.Kind `json:"k"`
	Data []byte   `json:"v,omitempty"`
}

// CursorAt returns the position of rec in a list ordered by order.
func CursorAt(rec xdb.Record, order []string) Cursor {
	key := make([]xdb.Value, len(order))
	for i, raw := range order {
		key[i], _ = recordField(rec, strings.TrimPrefix(raw, "-"))
	}
	return Cursor{
		Order: order,
		Key:   key,
		ID:    rec.URI().ID(),
	}
}

// String returns the opaque, URL-safe token of c.
func (c Cursor) String() string {
	wire := cursorWire{
		Order: c.Order,
		ID:    c.ID,
	}
	for _, v := range c.Key {
		wire.Key = append(wire.Key, encodeCursorValue(v))
	}

	raw, err := json.Marshal(wire)
	if err != nil {
		// Strings, numbers, and bytes always marshal.
		panic("sqlstore: encode cursor: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// ParseCursor decodes the token s of a list ordered by order. Errors match
// [xdb.ErrInvalidArgument].
func ParseCursor(s string, order []string) (Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return Cursor{}, invalidCursor("it is not base64url")
	}

	var wire cursorWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return Cursor{}, invalidCursor("it is malformed")
	}
	if wire.ID == "" || len(wire.Key) != len(wire.Order) {
		return Cursor{}, invalidCursor("it is incomplete")
	}
	if !slices.Equal(wire.Order, order) {
		return Cursor{}, invalidCursor("it belongs to order %q, not %q", wire.Order, order)
	}

	c := Cursor{
		Order: wire.Order,
		ID:    wire.ID,
	}
	for _, cv := range wire.Key {
		v, err := decodeCursorValue(cv)
		if err != nil {
			return Cursor{}, err
		}
		c.Key = append(c.Key, v)
	}
	return c, nil
}

func invalidCursor(format string, args ...any) error {
	return invalidArgument("", "invalid list cursor: "+format, args...)
}

func encodeCursorValue(v xdb.Value) cursorValue {
	out := cursorValue{Kind: v.Kind()}
	switch v.Kind() {
	case xdb.String:
		s, _ := v.AsString()
		out.Data = []byte(s)
	case xdb.Int:
		n, _ := v.AsInt()
		out.Data = binary.BigEndian.AppendUint64(nil, uint64(n))
	case xdb.Float:
		f, _ := v.AsFloat()
		out.Data = binary.BigEndian.AppendUint64(nil, math.Float64bits(f))
	case xdb.Bool:
		b, _ := v.AsBool()
		out.Data = []byte{byte(boolRank(b))}
	case xdb.Bytes:
		out.Data, _ = v.AsBytes()
	case xdb.Time:
		t, _ := v.AsTime()
		out.Data, _ = t.UTC().MarshalBinary()
	case xdb.JSON:
		out.Data, _ = v.AsJSON()
	}
	return out
}

func decodeCursorValue(cv cursorValue) (xdb.Value, error) {
	bad := invalidCursor("it holds a bad %s value", cv.Kind)

	switch cv.Kind {
	case xdb.KindNull:
		return xdb.Value{}, nil
	case xdb.String:
		return xdb.StringVal(string(cv.Data)), nil
	case xdb.Int, xdb.Float:
		if len(cv.Data) != 8 {
			return xdb.Value{}, bad
		}
		bits := binary.BigEndian.Uint64(cv.Data)
		if cv.Kind == xdb.Int {
			return xdb.IntVal(int64(bits)), nil
		}
		return xdb.FloatVal(math.Float64frombits(bits)), nil
	case xdb.Bool:
		if len(cv.Data) != 1 {
			return xdb.Value{}, bad
		}
		return xdb.BoolVal(cv.Data[0] == 1), nil
	case xdb.Bytes:
		return xdb.BytesVal(cv.Data), nil
	case xdb.Time:
		var t time.Time
		if err := t.UnmarshalBinary(cv.Data); err != nil {
			return xdb.Value{}, bad
		}
		return xdb.TimeVal(t), nil
	case xdb.JSON:
		if !json.Valid(cv.Data) {
			return xdb.Value{}, bad
		}
		return xdb.JSONVal(json.RawMessage(cv.Data)), nil
	default:
		return xdb.Value{}, bad
	}
}

// Keyset compiles a [Cursor] to the SQL condition that selects the rows
// after it, in the order of the list with id as the last field. The last field
// of a log is seq.
type Keyset struct {
	Cursor   Cursor
	Resolve  func(field string) (expr string, kind xdb.Kind, ok bool)
	Nullable func(field string) bool           // whether the column can hold NULL
	NullsLow bool                              // whether NULL sorts below every value
	Bind     func(v xdb.Value) (string, error) // binds v and returns its placeholder
}

// SQL returns the condition. For the order (a, b, id) it is
//
//	a >= x AND (a > x OR (a = x AND b > y) OR (a = x AND b = y AND id > z))
//
// The leading bound is redundant, but it lets the database seek an index on a.
// It is absent when rows with a NULL sort after the cursor.
// Errors match [xdb.ErrInvalidArgument].
func (k Keyset) SQL() (string, error) {
	cols, err := k.columns()
	if err != nil {
		return "", err
	}

	first := cols[0]
	if len(cols) == 1 {
		return k.compare(first, first.op())
	}

	bound := ""
	if !first.val.IsNull() && !first.nullsAfter {
		bound, err = k.compare(first, first.op()+"=")
		if err != nil {
			return "", err
		}
		bound += " AND "
	}

	branches := make([]string, 0, len(cols))
	for i, col := range cols {
		// After a NULL that sorts last, only the later columns can advance.
		if col.val.IsNull() && !col.nullsFirst {
			continue
		}

		var conds []string
		for _, prev := range cols[:i] {
			eq, err := k.compare(prev, "=")
			if err != nil {
				return "", err
			}
			conds = append(conds, eq)
		}
		after, err := k.after(col)
		if err != nil {
			return "", err
		}
		conds = append(conds, after)

		branch := strings.Join(conds, " AND ")
		if len(conds) > 1 {
			branch = "(" + branch + ")"
		}
		branches = append(branches, branch)
	}

	if len(branches) == 1 {
		return bound + branches[0], nil
	}
	return bound + "(" + strings.Join(branches, " OR ") + ")", nil
}

// keysetColumn is one sort column with its value at the cursor.
type keysetColumn struct {
	expr       string
	val        xdb.Value
	desc       bool
	nullsFirst bool // NULL sorts before the values in this direction
	nullsAfter bool // the column can hold a NULL that sorts after the values
}

func (c keysetColumn) op() string {
	if c.desc {
		return "<"
	}
	return ">"
}

// columns returns the sort columns up to the unique tiebreaker.
func (k Keyset) columns() ([]keysetColumn, error) {
	var cols []keysetColumn
	add := func(field string, desc bool, val xdb.Value) error {
		expr, kind, ok := k.Resolve(field)
		if !ok {
			return invalidArgument("", "cannot order by %q", field)
		}
		nullable := k.Nullable(field)
		fits := val.Kind() == kind || (val.IsNull() && nullable)
		if !fits {
			return invalidCursor("field %q is %s, not %s", field, kind, val.Kind())
		}

		nullsFirst := k.NullsLow != desc
		cols = append(cols, keysetColumn{
			expr:       expr,
			val:        val,
			desc:       desc,
			nullsFirst: nullsFirst,
			nullsAfter: nullable && !nullsFirst,
		})
		return nil
	}

	last := tiebreaker(k.Resolve)
	for i, raw := range k.Cursor.Order {
		field, desc := strings.CutPrefix(raw, "-")
		if err := add(field, desc, k.Cursor.Key[i]); err != nil {
			return nil, err
		}
		if field == last {
			return cols, nil
		}
	}

	id := xdb.StringVal(k.Cursor.ID)
	if last == "seq" {
		seq, ok := parseSeq(k.Cursor.ID)
		if !ok {
			return nil, invalidCursor("%q is not a log seq", k.Cursor.ID)
		}
		id = xdb.IntVal(seq)
	}
	err := add(last, false, id)
	return cols, err
}

// compare returns "col op value". Equality with a NULL is IS NULL.
func (k Keyset) compare(c keysetColumn, op string) (string, error) {
	if c.val.IsNull() {
		return c.expr + " IS NULL", nil
	}

	param, err := k.Bind(c.val)
	if err != nil {
		return "", err
	}
	return c.expr + " " + op + " " + param, nil
}

// after returns the condition that c sorts after its value at the cursor.
func (k Keyset) after(c keysetColumn) (string, error) {
	if c.val.IsNull() {
		return c.expr + " IS NOT NULL", nil
	}

	cond, err := k.compare(c, c.op())
	if err != nil || !c.nullsAfter {
		return cond, err
	}
	return "(" + cond + " OR " + c.expr + " IS NULL)", nil
}

// Lookahead returns opts with one more item in its limit, so that
// [CutPage] can tell whether another page follows.
func Lookahead(opts xdb.ListOptions) xdb.ListOptions {
	if opts.Limit > 0 && opts.Limit < math.MaxInt {
		opts.Limit++
	}
	return opts
}

// CutPage drops the extra record that [Lookahead] asked for. It returns the
// records of the page, and the offset and cursor of the next page or zero
// values on the last one. A page read after a cursor has no offset.
func CutPage(recs []xdb.Record, opts xdb.ListOptions) ([]xdb.Record, int, string) {
	hasMore := opts.Limit > 0 && len(recs) > opts.Limit
	if !hasMore {
		return recs, 0, ""
	}

	recs = recs[:opts.Limit]
	next := CursorAt(recs[len(recs)-1], opts.OrderBy).String()
	if opts.After != "" {
		return recs, 0, next
	}
	return recs, max(opts.Offset, 0) + len(recs), next
}

// SortedPage filters and sorts recs in memory, and returns the page that opts
// selects. The records must belong to one schema.
// Errors match [xdb.ErrInvalidFilter] or [xdb.ErrInvalidArgument].
func SortedPage(recs []xdb.Record, opts xdb.ListOptions) (xdb.Page[xdb.Record], error) {
	terms, err := parseOrder(opts.OrderBy)
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}
	sorted, err := filterSort(recs, func(r xdb.Record) xdb.Record { return r }, opts.Filter, terms)
	if err != nil {
		return xdb.Page[xdb.Record]{}, err
	}

	start := min(max(opts.Offset, 0), len(sorted))
	if opts.After != "" {
		c, err := ParseCursor(opts.After, opts.OrderBy)
		if err != nil {
			return xdb.Page[xdb.Record]{}, err
		}
		isAfter := func(r xdb.Record) bool { return compareToCursor(r, c, terms) > 0 }
		start = slices.IndexFunc(sorted, isAfter)
		if start < 0 {
			start = len(sorted)
		}
	}

	page, offset, cursor := CutPage(sorted[start:], opts)
	return xdb.NewPageWithCursor(page, len(sorted), offset, cursor), nil
}

// compareToCursor orders rec against c the way [compareRecords] orders two
// records.
func compareToCursor(rec xdb.Record, c Cursor, terms []orderTerm) int {
	for i, t := range terms {
		v, ok := recordField(rec, t.field)
		cmp := compareSortValues(v, ok, c.Key[i], !c.Key[i].IsNull())
		if t.desc {
			cmp = -cmp
		}
		if cmp != 0 {
			return cmp
		}
	}
	return strings.Compare(rec.URI().ID(), c.ID)
}

// scanWindow is the fewest records that [ScanWindows] reads at once.
const scanWindow = 256

// UseWindows reports whether [ScanWindows] can serve opts: a limited read in
// ID order that needs no total, as [xdb.Store.Scan] does by default.
func UseWindows(opts xdb.ListOptions) bool {
	return opts.SkipTotal && opts.Limit > 0 && opts.Offset == 0 && len(opts.OrderBy) == 0
}

// ScanWindows returns one page in ID order without reading the whole table.
// It filters in memory, so it reads windows until the page is full or the
// table ends. read returns the first n records with an ID above after.
func ScanWindows(
	opts xdb.ListOptions,
	read func(after string, n int) ([]xdb.Record, error),
) (xdb.Page[xdb.Record], error) {
	after := ""
	if opts.After != "" {
		c, err := ParseCursor(opts.After, opts.OrderBy)
		if err != nil {
			return xdb.Page[xdb.Record]{}, err
		}
		after = c.ID
	}

	want := Lookahead(opts).Limit
	size := max(want, scanWindow)

	var kept []xdb.Record
	for len(kept) < want {
		recs, err := read(after, size)
		if err != nil {
			return xdb.Page[xdb.Record]{}, err
		}
		for _, rec := range recs {
			if opts.Filter == nil || opts.Filter.Match(rec) {
				kept = append(kept, rec)
			}
		}
		if len(recs) < size {
			break
		}
		after = recs[len(recs)-1].URI().ID()
	}

	if len(kept) > want {
		kept = kept[:want]
	}
	page, offset, cursor := CutPage(kept, opts)
	return xdb.NewPageWithCursor(page, 0, offset, cursor), nil
}

// MatchEvent reports whether ev matches filter. The filter sees the
// attributes of a put or the changed attributes of a patch, with the record
// ID, version, and time of the event. Other events have no attributes, because
// the data of a link is not record data. A nil filter matches every event.
//
// A watch of a log does not need MatchEvent: it reads records, which
// [xdb.Filter.Match] accepts.
func MatchEvent(filter *xdb.Filter, ev xdb.Event) (bool, error) {
	if filter == nil {
		return true, nil
	}

	var attrs []xdb.AttrValue
	hasAttrs := ev.Op() == xdb.EventPut || ev.Op() == xdb.EventPatch
	if hasAttrs {
		var err error
		attrs, err = decodeAttrsJSON(ev.Data())
		if err != nil {
			return false, fmt.Errorf("event %s: %w", ev.Cursor(), err)
		}
	}

	rec, err := xdb.NewRecordWithMeta(ev.URI(), ev.Version(), ev.Time(), attrs...)
	if err != nil {
		return false, err
	}
	return filter.Match(rec), nil
}
