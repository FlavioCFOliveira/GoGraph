package cyphergen

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
)

// eval_value.go — the value semantics of openCypher CIP2016-06-14 ("Define
// comparability and equality as well as orderability and equivalence",
// adopted): equality (three-valued), comparability (three-valued), the total
// orderability that ORDER BY, min and max use, and equivalence (DISTINCT and
// grouping keys).

// tri is a three-valued boolean: true, false or null (unknown).
type tri uint8

const (
	triFalse tri = iota
	triTrue
	triNull
)

func triOf(b bool) tri {
	if b {
		return triTrue
	}
	return triFalse
}

func (t tri) value() any {
	switch t {
	case triTrue:
		return true
	case triFalse:
		return false
	}
	return nil
}

func triAnd(a, b tri) tri {
	if a == triFalse || b == triFalse {
		return triFalse
	}
	if a == triNull || b == triNull {
		return triNull
	}
	return triTrue
}

func triOr(a, b tri) tri {
	if a == triTrue || b == triTrue {
		return triTrue
	}
	if a == triNull || b == triNull {
		return triNull
	}
	return triFalse
}

func triNot(a tri) tri {
	switch a {
	case triTrue:
		return triFalse
	case triFalse:
		return triTrue
	}
	return triNull
}

func isNumber(v any) bool {
	switch v.(type) {
	case int64, float64:
		return true
	}
	return false
}

func isNaN(v any) bool {
	f, ok := v.(float64)
	return ok && math.IsNaN(f)
}

// numCmp compares two numbers exactly (CIP: "as if both numbers would have
// been coerced to unlimited precision big decimals"); neither may be NaN.
func numCmp(a, b any) int {
	ai, aInt := a.(int64)
	bi, bInt := b.(int64)
	if aInt && bInt {
		return cmp.Compare(ai, bi)
	}
	return bigOf(a).Cmp(bigOf(b))
}

func bigOf(v any) *big.Float {
	switch x := v.(type) {
	case int64:
		return new(big.Float).SetInt64(x)
	case float64:
		return big.NewFloat(x)
	}
	panic("cyphergen: bigOf on a non-number")
}

// equal is openCypher equality (=). It reports ErrUnsupported (through the
// second result) for a comparison the evaluator cannot decide.
func equal(a, b any) (tri, error) {
	if a == nil || b == nil {
		return triNull, nil
	}
	if _, ok := a.(unsupportedValue); ok {
		return 0, ErrUnsupported
	}
	if _, ok := b.(unsupportedValue); ok {
		return 0, ErrUnsupported
	}
	if isNumber(a) && isNumber(b) {
		if isNaN(a) || isNaN(b) {
			return triFalse, nil
		}
		return triOf(numCmp(a, b) == 0), nil
	}
	switch x := a.(type) {
	case bool:
		y, ok := b.(bool)
		return triOf(ok && x == y), nil
	case string:
		y, ok := b.(string)
		return triOf(ok && x == y), nil
	case NodeRef:
		y, ok := b.(NodeRef)
		return triOf(ok && x == y), nil
	case RelRef:
		y, ok := b.(RelRef)
		return triOf(ok && x == y), nil
	case []any:
		y, ok := b.([]any)
		if !ok {
			return triFalse, nil
		}
		if len(x) != len(y) {
			return triFalse, nil
		}
		res := triTrue
		for i := range x {
			e, err := equal(x[i], y[i])
			if err != nil {
				return 0, err
			}
			res = triAnd(res, e)
		}
		return res, nil
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return triFalse, nil
		}
		if len(x) != len(y) {
			return triFalse, nil
		}
		res := triTrue
		for k, xv := range x {
			yv, ok := y[k]
			if !ok {
				return triFalse, nil
			}
			e, err := equal(xv, yv)
			if err != nil {
				return 0, err
			}
			res = triAnd(res, e)
		}
		return res, nil
	}
	return triFalse, nil
}

// less is openCypher comparability (<): null when the operands are
// incomparable or either is null.
func less(a, b any) (tri, error) {
	if a == nil || b == nil {
		return triNull, nil
	}
	if _, ok := a.(unsupportedValue); ok {
		return 0, ErrUnsupported
	}
	if _, ok := b.(unsupportedValue); ok {
		return 0, ErrUnsupported
	}
	if isNumber(a) && isNumber(b) {
		if isNaN(a) || isNaN(b) {
			return triFalse, nil
		}
		return triOf(numCmp(a, b) < 0), nil
	}
	switch x := a.(type) {
	case bool:
		if y, ok := b.(bool); ok {
			return triOf(!x && y), nil
		}
	case string:
		if y, ok := b.(string); ok {
			// Code-point order: Go compares strings bytewise, which is code
			// point order on valid UTF-8 (CIP; GoGraph's declared collation,
			// docs/cypher.md "string ordering is by code point").
			return triOf(x < y), nil
		}
	case []any:
		if y, ok := b.([]any); ok {
			return lessList(x, y)
		}
	case NodeRef, RelRef, map[string]any:
		// Ordered by an implementation-specific order (CIP, Maps).
		if fmt.Sprintf("%T", a) == fmt.Sprintf("%T", b) {
			return 0, fmt.Errorf("%w: comparison of %T values", ErrUnsupported, a)
		}
	}
	return triNull, nil
}

// lessList compares lists in dictionary order (CIP, Lists; TCK Comparison2
// [4]): the first element pair that is not equal decides, an incomparable or
// null pair makes the result null, and a proper prefix is less.
func lessList(x, y []any) (tri, error) {
	for i := range min(len(x), len(y)) {
		if isNaN(x[i]) || isNaN(y[i]) {
			return 0, fmt.Errorf("%w: list comparison involving NaN", ErrUnsupported)
		}
		eq, err := equal(x[i], y[i])
		if err != nil {
			return 0, err
		}
		if eq == triTrue {
			continue
		}
		lt, err := less(x[i], y[i])
		if err != nil {
			return 0, err
		}
		if lt == triNull || eq == triNull {
			return triNull, nil
		}
		gt, err := less(y[i], x[i])
		if err != nil {
			return 0, err
		}
		if lt == triFalse && gt == triFalse {
			return triNull, nil
		}
		return lt, nil
	}
	return triOf(len(x) < len(y)), nil
}

// compareOp evaluates one of =, <>, <, <=, >, >= with the derived operators of
// the CIP ("a <= b is a < b OR a = b"), NaN making every ordering test false.
func compareOp(op string, a, b any) (any, error) {
	switch op {
	case "=":
		t, err := equal(a, b)
		return t.value(), err
	case "<>":
		t, err := equal(a, b)
		return triNot(t).value(), err
	}
	if isNumber(a) && isNumber(b) && (isNaN(a) || isNaN(b)) {
		return false, nil
	}
	var lt, eq tri
	var err error
	switch op {
	case "<", "<=":
		lt, err = less(a, b)
	case ">", ">=":
		lt, err = less(b, a)
	default:
		return nil, fmt.Errorf("%w: operator %s", ErrUnsupported, op)
	}
	if err != nil {
		return nil, err
	}
	if op == "<" || op == ">" {
		return lt.value(), nil
	}
	eq, err = equal(a, b)
	if err != nil {
		return nil, err
	}
	return triOr(lt, eq).value(), nil
}

// typeRank is the position of v's type in the ascending global sort order of
// orderability (CIP): map, node, relationship, list, path, the temporals,
// string, boolean, number; null last.
func typeRank(v any) int {
	switch v.(type) {
	case map[string]any:
		return 0
	case NodeRef:
		return 1
	case RelRef:
		return 2
	case []any:
		return 3
	case string:
		return 11
	case bool:
		return 12
	case int64, float64:
		return 13
	case nil:
		return 15
	}
	return 14 // values outside the domain: never ordered, see orderUnsupported
}

// Order compares two values of the evaluator's domain under orderability
// (CIP2016-06-14): -1, 0 or +1 in the ascending global sort order, NaN after
// every other number, null after every value.
func Order(a, b any) int { return order(a, b) }

// order is orderability: a total order (CIP), NaN after every other number,
// null after every value, containers ordered element-wise by orderability.
func order(a, b any) int {
	ra, rb := typeRank(a), typeRank(b)
	if ra != rb {
		return cmp.Compare(ra, rb)
	}
	switch x := a.(type) {
	case nil:
		return 0
	case int64, float64:
		an, bn := isNaN(a), isNaN(b)
		switch {
		case an && bn:
			return 0
		case an:
			return 1
		case bn:
			return -1
		}
		return numCmp(x, b)
	case string:
		y, _ := b.(string)
		return cmp.Compare(x, y)
	case bool:
		y, _ := b.(bool)
		switch {
		case x == y:
			return 0
		case !x:
			return -1
		}
		return 1
	case NodeRef:
		y, _ := b.(NodeRef)
		return cmp.Compare(x.ID, y.ID)
	case RelRef:
		y, _ := b.(RelRef)
		return cmp.Compare(x.ID, y.ID)
	case []any:
		y, _ := b.([]any)
		for i := range min(len(x), len(y)) {
			if c := order(x[i], y[i]); c != 0 {
				return c
			}
		}
		return cmp.Compare(len(x), len(y))
	case map[string]any:
		y, _ := b.(map[string]any)
		return cmp.Compare(equivKey(x), equivKey(y))
	}
	return 0
}

// orderUnsupported reports whether v holds a value orderability cannot place
// (outside the domain, or a node or relationship order, implementation
// specific).
func orderUnsupported(v any) bool {
	switch x := v.(type) {
	case unsupportedValue:
		return true
	case []any:
		return slices.ContainsFunc(x, orderUnsupported)
	case map[string]any:
		for _, e := range x {
			if orderUnsupported(e) {
				return true
			}
		}
	}
	return false
}

// EquivKey returns a key that two values of the evaluator's domain share
// exactly when they are equivalent (CIP2016-06-14): equality, except that
// null ≡ null and NaN ≡ NaN, recursively; 1 ≡ 1.0 and −0.0 ≡ 0.0. Equivalent
// values have the same position under orderability.
func EquivKey(v any) string { return equivKey(v) }

// equivKey renders v so that two values have the same key exactly when they
// are equivalent (CIP, Equivalence): equality, except that null ≡ null and
// NaN ≡ NaN, recursively; 1 ≡ 1.0 and −0.0 ≡ 0.0, as under equality.
func equivKey(v any) string {
	var b strings.Builder
	writeEquiv(&b, v)
	return b.String()
}

func writeEquiv(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case int64:
		b.WriteString("n:")
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		switch {
		case math.IsNaN(x):
			b.WriteString("nan")
		case x == math.Trunc(x) && x >= -(1<<63) && x < 1<<63: // -2^63 is an integer, 2^63 is none
			b.WriteString("n:")
			b.WriteString(strconv.FormatInt(int64(x), 10))
		default:
			b.WriteString("f:")
			b.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
		}
	case string:
		b.WriteString("s:")
		b.WriteString(strconv.Quote(x))
	case NodeRef:
		b.WriteString("node:")
		b.WriteString(strconv.FormatUint(x.ID, 10))
	case RelRef:
		b.WriteString("rel:")
		b.WriteString(strconv.FormatUint(x.ID, 10))
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			writeEquiv(b, e)
		}
		b.WriteByte(']')
	case map[string]any:
		b.WriteByte('{')
		for i, k := range slices.Sorted(maps.Keys(x)) {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Quote(k))
			b.WriteByte(':')
			writeEquiv(b, x[k])
		}
		b.WriteByte('}')
	default:
		fmt.Fprintf(b, "?%T:%v", v, v)
	}
}

// Render returns the canonical text of a value of the evaluator's domain,
// distinguishing every representation: an integer from an equal float, −0.0
// from 0.0. Two cells match exactly when their renders are equal. An Approx
// or Alt renders as its own form; CompareRows matches them by value.
func Render(v any) string {
	var b strings.Builder
	writeRender(&b, v)
	return b.String()
}

func writeRender(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case float64:
		b.WriteString("f:")
		b.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
	case string:
		b.WriteString(strconv.Quote(x))
	case NodeRef:
		b.WriteString("node(")
		b.WriteString(strconv.FormatUint(x.ID, 10))
		b.WriteByte(')')
	case RelRef:
		b.WriteString("rel(")
		b.WriteString(strconv.FormatUint(x.ID, 10))
		b.WriteByte(')')
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteString(", ")
			}
			writeRender(b, e)
		}
		b.WriteByte(']')
	case map[string]any:
		b.WriteByte('{')
		for i, k := range slices.Sorted(maps.Keys(x)) {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(k))
			b.WriteString(": ")
			writeRender(b, x[k])
		}
		b.WriteByte('}')
	case Approx:
		fmt.Fprintf(b, "~%s±%g", strconv.FormatFloat(x.V, 'g', -1, 64), x.Tol)
	case Alt:
		b.WriteString("alt(")
		for i, e := range x {
			if i > 0 {
				b.WriteString(" | ")
			}
			writeRender(b, e)
		}
		b.WriteByte(')')
	case Other:
		b.WriteString(x.Kind)
		b.WriteByte(':')
		b.WriteString(x.Text)
	case PathRef:
		b.WriteString("path(")
		for i, id := range x.Nodes {
			if i > 0 {
				b.WriteString(",r")
				b.WriteString(strconv.FormatUint(x.Rels[i-1], 10))
				b.WriteByte(',')
			}
			b.WriteByte('n')
			b.WriteString(strconv.FormatUint(id, 10))
		}
		b.WriteByte(')')
	default:
		fmt.Fprintf(b, "?%T:%v", v, v)
	}
}
