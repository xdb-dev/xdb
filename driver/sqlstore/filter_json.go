package sqlstore

import (
	"strings"

	"github.com/xdb-dev/xdb"
)

// resolveJSONPath resolves a field such as "props.utm.source" to the
// expression of its [xdb.JSON] column and the path inside it.
func resolveJSONPath(field string, resolve FieldResolver) (col string, path []string, ok bool) {
	attr, path, ok := xdb.SplitJSONPath(field)
	if !ok {
		return "", nil, false
	}
	col, kind, ok := resolve(attr)
	return col, path, ok && kind == xdb.JSON
}

// jsonLeaf compiles one filter leaf on a path inside a JSON column. A path
// can hold any kind of value, so every condition also tests the kind:
//
//	(typed op ? AND (present IS NULL OR kind))
//
// It is NULL for a missing path and false for a value of another kind, as
// [xdb.Filter.Match] compares them. The typed term stays a top-level AND term,
// so an index on that expression can serve it.
type jsonLeaf struct {
	b    *builder
	f    xdb.Filter
	col  string
	path []string
}

func (l jsonLeaf) compile() (string, error) {
	field, op := l.f.Field(), l.f.Op()

	switch op {
	case xdb.OpIsNull:
		null, err := l.f.Value().AsBool()
		if err != nil {
			return "", invalidFilter("field %q is_null needs a bool", field)
		}
		if null {
			return l.present() + " IS NULL", nil
		}
		return l.present() + " IS NOT NULL", nil

	case xdb.OpEq, xdb.OpNe, xdb.OpGt, xdb.OpGte, xdb.OpLt, xdb.OpLte:
		return l.compare()

	case xdb.OpIn:
		return l.in()

	case xdb.OpContains, xdb.OpIContains, xdb.OpStartsWith, xdb.OpEndsWith:
		cond, err := compileString(l.b, l.f, l.typed(xdb.String), xdb.String)
		if err != nil {
			return "", err
		}
		return l.onlyKind(cond, xdb.String), nil

	default:
		return "", invalidFilter("field %q: unknown operator %q", field, op)
	}
}

func (l jsonLeaf) compare() (string, error) {
	kind, arg, err := l.operand(l.f.Value())
	if err != nil {
		return "", err
	}

	cond := l.typed(kind) + " " + compareOps[l.f.Op()] + " " + l.b.bind(arg)
	if l.f.Op() == xdb.OpNe {
		otherKind := "(" + l.present() + " IS NOT NULL AND NOT " + l.b.d.JSONKindExpr(l.col, l.path, kind) + ")"
		return "(" + cond + " OR " + otherKind + ")", nil
	}
	return l.onlyKind(cond, kind), nil
}

func (l jsonLeaf) in() (string, error) {
	args := map[xdb.Kind][]any{}
	for v := range l.f.Values() {
		kind, arg, err := l.operand(v)
		if err != nil {
			return "", err
		}
		args[kind] = append(args[kind], arg)
	}

	var conds []string
	for _, kind := range []xdb.Kind{xdb.String, xdb.Int, xdb.Bool} {
		if len(args[kind]) > 0 {
			conds = append(conds, l.onlyKind(l.b.in(l.typed(kind), args[kind]), kind))
		}
	}
	if len(conds) == 0 {
		return l.present() + " <> " + l.present(), nil
	}
	return "(" + strings.Join(conds, " OR ") + ")", nil
}

// operand returns the JSON kind that v compares with and its encoded argument.
// JSON has one number type, which [xdb.Int] stands for.
func (l jsonLeaf) operand(v xdb.Value) (xdb.Kind, any, error) {
	field, op := l.f.Field(), l.f.Op()

	kind := v.Kind()
	switch kind {
	case xdb.KindNull:
		return kind, nil, invalidFilter("field %q %s: null is not a value, use is_null", field, op)
	case xdb.Float:
		kind = xdb.Int
	case xdb.String, xdb.Int, xdb.Bool:
	default:
		return kind, nil, invalidFilter("field %q %s: a JSON path compares with a string, number, or bool, not %s", field, op, kind)
	}

	arg, err := l.b.d.EncodeValue(v)
	if err != nil {
		return kind, nil, invalidFilter("field %q: %v", field, err)
	}
	return kind, arg, nil
}

func (l jsonLeaf) typed(kind xdb.Kind) string {
	return l.b.d.JSONExtractExpr(l.col, l.path, kind)
}

func (l jsonLeaf) present() string { return l.typed(xdb.String) }

// onlyKind makes cond false for a present value of another kind.
func (l jsonLeaf) onlyKind(cond string, kind xdb.Kind) string {
	return "(" + cond + " AND (" + l.present() + " IS NULL OR " + l.b.d.JSONKindExpr(l.col, l.path, kind) + "))"
}
