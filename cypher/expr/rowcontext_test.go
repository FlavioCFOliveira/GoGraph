package expr_test

// rowcontext_test.go — the slot-plus-overflow RowContext (rmp #2876, rmp #2210).
//
// Three groups of tests live here:
//
//   - the contract of RowLayout and RowContext themselves (lookup, shadowing,
//     ownership on Set, enumeration);
//   - a DIFFERENTIAL test: one corpus of expressions evaluated against the same
//     bindings held four ways — entirely in the overflow map (the pre-#2876
//     form), entirely in slots, split between the two, and in slots behind a
//     layout wide enough to take the hash-table index — must give identical
//     results, NULL and the int/float comparisons included;
//   - a TOTALITY test for the expression kinds that bind names at evaluation
//     time and so can never be resolved to a plan-time slot: each must still
//     evaluate correctly, including when its variable shadows a slot.

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
)

// parseRowExpr parses text as the single item of a RETURN clause.
func parseRowExpr(tb testing.TB, text string) ast.Expression {
	tb.Helper()
	q, err := parser.Parse("RETURN " + text + " AS out")
	if err != nil {
		tb.Fatalf("parse %q: %v", text, err)
	}
	sq, ok := q.(*ast.SingleQuery)
	if !ok || sq.Return == nil || sq.Return.Projection == nil || len(sq.Return.Projection.Items) != 1 {
		tb.Fatalf("parse %q: unexpected AST %T", text, q)
	}
	return sq.Return.Projection.Items[0].Expr
}

// sameValue reports whether a and b are the same Cypher value: the same kind and
// equivalent. The kind check keeps an integer from matching an equal float.
func sameValue(a, b expr.Value) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Kind() == b.Kind() && expr.Equivalent(a, b)
}

func TestRowLayout_Index(t *testing.T) {
	for _, width := range []int{0, 1, 5, 16, 17, 40} {
		names := make([]string, width)
		for i := range names {
			// Names sharing a prefix and a length collide often under a weak
			// hash, so the probe sequence of the wide form is exercised.
			names[i] = "v" + strconv.Itoa(1000-i)
		}
		l := expr.NewRowLayout(names)
		if l.Len() != width {
			t.Fatalf("width %d: Len = %d", width, l.Len())
		}
		for i, n := range names {
			if got := l.Index(n); got != i {
				t.Errorf("width %d: Index(%q) = %d, want %d", width, n, got, i)
			}
			if l.Name(i) != n {
				t.Errorf("width %d: Name(%d) = %q, want %q", width, i, l.Name(i), n)
			}
		}
		for _, missing := range []string{"", "v", "v999x", "zzz", "a"} {
			if got := l.Index(missing); got != -1 {
				t.Errorf("width %d: Index(%q) = %d, want -1", width, missing, got)
			}
		}
	}
	var nilLayout *expr.RowLayout
	if nilLayout.Len() != 0 || nilLayout.Index("x") != -1 {
		t.Error("a nil layout must have no slots")
	}
}

func TestRowContext_GetSetLenAll(t *testing.T) {
	layout := expr.NewRowLayout([]string{"a", "b", "c"})
	slots := []expr.Value{expr.IntegerValue(1), nil, expr.Null}
	r := expr.NewRowContext(layout, slots)

	check := func(name string, want expr.Value, wantOK bool) {
		t.Helper()
		got, ok := r.Get(name)
		if ok != wantOK || !sameValue(got, want) {
			t.Errorf("Get(%q) = (%v, %v), want (%v, %v)", name, got, ok, want, wantOK)
		}
	}
	check("a", expr.IntegerValue(1), true)
	check("b", nil, false)      // a nil slot is unbound
	check("c", expr.Null, true) // a NULL value is bound
	check("x", nil, false)

	// A layout name is written to its slot; any other name to the overflow map.
	r.Set("b", expr.StringValue("bee"))
	if slots[1] != expr.StringValue("bee") {
		t.Errorf("Set of a layout name did not write its slot: %v", slots[1])
	}
	r.Set("x", expr.IntegerValue(9))
	check("x", expr.IntegerValue(9), true)

	// A nil value cannot live in a slot: it is kept as a PRESENT binding, as a
	// map entry holding nil was.
	r.Set("a", nil)
	if v, ok := r.Get("a"); !ok || v != nil {
		t.Errorf("Set(a, nil): Get = (%v, %v), want (nil, true)", v, ok)
	}
	// A later non-nil Set of the same name wins again and drops the overflow entry.
	r.Set("a", expr.IntegerValue(2))
	check("a", expr.IntegerValue(2), true)

	if got := r.Len(); got != 4 {
		t.Errorf("Len = %d, want 4 (a, b, c, x)", got)
	}
	seen := map[string]expr.Value{}
	for k, v := range r.All() {
		if _, dup := seen[k]; dup {
			t.Errorf("All yielded %q twice", k)
		}
		seen[k] = v
	}
	want := map[string]expr.Value{"a": expr.IntegerValue(2), "b": expr.StringValue("bee"), "c": expr.Null, "x": expr.IntegerValue(9)}
	if !maps.EqualFunc(seen, want, sameValue) {
		t.Errorf("All = %v, want %v", seen, want)
	}

	var zero expr.RowContext
	if _, ok := zero.Get("a"); ok || zero.Len() != 0 {
		t.Error("the zero RowContext must be empty")
	}
	zero.Set("a", expr.IntegerValue(1))
	if v, ok := zero.Get("a"); !ok || v != expr.IntegerValue(1) {
		t.Error("Set on the zero RowContext must bind through the overflow map")
	}
}

func TestRowContext_WithShadowsAndDoesNotWriteThrough(t *testing.T) {
	layout := expr.NewRowLayout([]string{"a", "b"})
	slots := []expr.Value{expr.IntegerValue(1), expr.IntegerValue(2)}
	parent := expr.NewRowContext(layout, slots)

	child := parent.With("a", expr.StringValue("shadow"))
	if v, _ := child.Get("a"); v != expr.StringValue("shadow") {
		t.Errorf("With did not shadow the slot: %v", v)
	}
	if v, _ := child.Get("b"); v != expr.IntegerValue(2) {
		t.Errorf("With lost the parent's other slot: %v", v)
	}
	if v, _ := parent.Get("a"); v != expr.IntegerValue(1) {
		t.Errorf("With modified the parent: %v", v)
	}
	if child.Len() != 2 {
		t.Errorf("child Len = %d, want 2 (a shadowed, b)", child.Len())
	}

	// Set on a derived context must never reach the slots it shares.
	child.Set("b", expr.IntegerValue(99))
	if slots[1] != expr.IntegerValue(2) {
		t.Errorf("Set on a With child wrote the parent's slot: %v", slots[1])
	}
	if v, _ := child.Get("b"); v != expr.IntegerValue(99) {
		t.Errorf("Set on a With child was lost: %v", v)
	}

	two := parent.With2("acc", expr.IntegerValue(0), "acc", expr.IntegerValue(5))
	if v, _ := two.Get("acc"); v != expr.IntegerValue(5) {
		t.Errorf("With2 must apply its bindings in order: %v", v)
	}
}

func TestRowContext_CloneIsIndependent(t *testing.T) {
	layout := expr.NewRowLayout([]string{"a"})
	orig := expr.NewRowContext(layout, []expr.Value{expr.IntegerValue(1)})
	orig.Set("x", expr.IntegerValue(10))

	cl := orig.Clone()
	cl.Set("a", expr.IntegerValue(2))
	cl.Set("x", expr.IntegerValue(20))
	cl.Set("y", expr.IntegerValue(30))

	for name, want := range map[string]expr.Value{"a": expr.IntegerValue(1), "x": expr.IntegerValue(10)} {
		if v, _ := orig.Get(name); v != want {
			t.Errorf("Clone write reached the original %q: %v", name, v)
		}
	}
	if _, ok := orig.Get("y"); ok {
		t.Error("Clone write added a name to the original")
	}
	for name, want := range map[string]expr.Value{"a": expr.IntegerValue(2), "x": expr.IntegerValue(20), "y": expr.IntegerValue(30)} {
		if v, _ := cl.Get(name); v != want {
			t.Errorf("clone %q = %v, want %v", name, v, want)
		}
	}
}

// differentialBindings is the binding set of the differential test. It covers
// both numeric kinds at equal magnitude (the int/float comparison contract), a
// present NULL (three-valued logic), and the composite kinds the fallback
// expressions iterate over.
func differentialBindings() map[string]expr.Value {
	return map[string]expr.Value{
		"i":   expr.IntegerValue(7),
		"f":   expr.FloatValue(7.0),
		"g":   expr.FloatValue(7.5),
		"big": expr.IntegerValue(1<<53 + 1),
		"bf":  expr.FloatValue(1 << 53),
		"s":   expr.StringValue("ab"),
		"n":   expr.Null,
		"t":   expr.BoolValue(true),
		"l":   expr.ListValue{expr.IntegerValue(1), expr.IntegerValue(2), expr.IntegerValue(3)},
		"m":   expr.MapValue{"k": expr.IntegerValue(1), "j": expr.StringValue("x")},
	}
}

// differentialCorpus is every expression of the differential test. The fallback
// kinds — comprehensions, quantifiers, reduce, map projection — are the ones
// that bind names at evaluation time; several deliberately rebind a name the
// row already binds.
var differentialCorpus = []string{
	// variable reads, bound and unbound
	"i", "f", "n", "zz", "zz IS NULL", "n IS NULL", "i IS NOT NULL",
	// int/float comparison (CIP2016-06-14) across lanes
	"i = f", "i <> f", "i < g", "g > i", "big = bf", "big > bf", "bf < big", "i = 7.0", "f = 7",
	"i + f", "i * g", "i / 2", "f / 2", "i % 3",
	// three-valued logic
	"n = 1", "i > n", "NOT n", "t AND n", "t OR n", "n AND false", "n OR true", "t XOR n",
	"n IN l", "i IN l", "1 IN l", "zz = zz",
	// property, subscript, slice, string
	"m.k", "m.zz", "m['j']", "l[1]", "l[-1]", "l[0..2]", "l[i]", "s + 'c'", "s STARTS WITH 'a'",
	// functions
	"coalesce(n, i)", "coalesce(zz, n, f)", "size(l)", "toString(i)", "head(l) + i",
	// CASE
	"CASE WHEN i > 5 THEN 'hi' ELSE 'lo' END", "CASE n WHEN NULL THEN 1 ELSE 2 END", "CASE i WHEN 7.0 THEN 'eq' ELSE 'ne' END",
	// fallback kinds
	"[x IN l | x * i]", "[x IN l WHERE x > 1]", "[x IN l WHERE x > n]", "[i IN l | i]", "[x IN l | [y IN l | x + y + i]]",
	"all(x IN l WHERE x > 0)", "any(x IN l WHERE x = f)", "none(x IN l WHERE x > i)", "single(x IN l WHERE x = 2)",
	"any(x IN l WHERE x = n)", "all(i IN l WHERE i < 4)",
	"reduce(acc = 0, x IN l | acc + x + i)", "reduce(i = 0, x IN l | i + x)", "reduce(acc = f, x IN l | acc * x)",
	"m {.k, i}", "m {.*, f}", "m {s, total: i + f}",
}

func TestRowContext_Differential(t *testing.T) {
	reg := funcs.DefaultRegistry
	b := differentialBindings()
	names := slices.Sorted(maps.Keys(b))

	// The four ways of holding the same bindings.
	mapForm := func() expr.RowContext { return expr.RowContextOf(maps.Clone(b)) }
	slotForm := func() expr.RowContext {
		vals := make([]expr.Value, len(names))
		for i, n := range names {
			vals[i] = b[n]
		}
		return expr.NewRowContext(expr.NewRowLayout(names), vals)
	}
	mixedForm := func() expr.RowContext {
		half := names[:len(names)/2]
		vals := make([]expr.Value, len(half))
		for i, n := range half {
			vals[i] = b[n]
		}
		r := expr.NewRowContext(expr.NewRowLayout(half), vals)
		for _, n := range names[len(names)/2:] {
			r.Set(n, b[n])
		}
		return r
	}
	wideForm := func() expr.RowContext {
		wide := slices.Clone(names)
		for i := 0; i < 24; i++ {
			wide = append(wide, "pad"+strconv.Itoa(i)) // unbound slots
		}
		vals := make([]expr.Value, len(wide))
		for i, n := range names {
			vals[i] = b[n]
		}
		return expr.NewRowContext(expr.NewRowLayout(wide), vals)
	}
	forms := []struct {
		name string
		make func() expr.RowContext
	}{{"slots", slotForm}, {"mixed", mixedForm}, {"wide", wideForm}}

	for _, text := range differentialCorpus {
		e := parseRowExpr(t, text)
		want, wantErr := expr.Eval(e, mapForm(), nil, reg)
		if wantErr != nil {
			// Every corpus entry is valid Cypher over these bindings; an error
			// here would make the comparison below vacuous.
			t.Errorf("map form: %q: %v", text, wantErr)
			continue
		}
		for _, f := range forms {
			got, err := expr.Eval(e, f.make(), nil, reg)
			if fmt.Sprint(err) != fmt.Sprint(wantErr) {
				t.Errorf("%s: %q error = %v, want %v (map form)", f.name, text, err, wantErr)
				continue
			}
			if !sameValue(got, want) {
				t.Errorf("%s: %q = %v, want %v (map form)", f.name, text, got, want)
			}
		}
	}
}

// TestRowContext_FallbackKindsAreTotal enumerates every expression kind that binds
// a name at evaluation time — and so cannot be resolved to a plan-time slot — and
// asserts its exact value over a slot-form context, including where the bound name
// shadows a slot. The subquery and pattern kinds need the engine and are covered
// by the cypher package's TestRowContextFallbackKindsEngine.
func TestRowContext_FallbackKindsAreTotal(t *testing.T) {
	reg := funcs.DefaultRegistry
	layout := expr.NewRowLayout([]string{"x", "l", "k", "mp"})
	row := expr.NewRowContext(layout, []expr.Value{
		expr.IntegerValue(100),
		expr.ListValue{expr.IntegerValue(1), expr.IntegerValue(2), expr.IntegerValue(3)},
		expr.IntegerValue(10),
		expr.MapValue{"a": expr.IntegerValue(1)},
	})
	il := func(vs ...int64) expr.ListValue {
		out := make(expr.ListValue, len(vs))
		for i, v := range vs {
			out[i] = expr.IntegerValue(v)
		}
		return out
	}
	cases := []struct {
		kind, text string
		want       expr.Value
	}{
		{"ListComprehension/projection", "[y IN l | y + k]", il(11, 12, 13)},
		{"ListComprehension/shadowing", "[x IN l | x + k]", il(11, 12, 13)},
		{"ListComprehension/filter", "[x IN l WHERE x >= 2]", il(2, 3)},
		{"ListComprehension/nested", "[x IN l | [y IN l WHERE y = x | y * k]]", expr.ListValue{il(10), il(20), il(30)}},
		{"Quantifier/all", "all(x IN l WHERE x < k)", expr.BoolValue(true)},
		{"Quantifier/any", "any(x IN l WHERE x = 3)", expr.BoolValue(true)},
		{"Quantifier/none", "none(x IN l WHERE x = k)", expr.BoolValue(true)},
		{"Quantifier/single", "single(x IN l WHERE x > 2)", expr.BoolValue(true)},
		{"Reduce/accumulator", "reduce(acc = k, y IN l | acc + y)", expr.IntegerValue(16)},
		{"Reduce/shadowing", "reduce(x = 0, k IN l | x + k)", expr.IntegerValue(6)},
		{"MapProjection/variable-selector", "mp {.a, k}", expr.MapValue{"a": expr.IntegerValue(1), "k": expr.IntegerValue(10)}},
		{"After/outer-binding-intact", "x + k", expr.IntegerValue(110)},
	}
	for _, c := range cases {
		got, err := expr.Eval(parseRowExpr(t, c.text), row, nil, reg)
		if err != nil {
			t.Errorf("%s: %q: %v", c.kind, c.text, err)
			continue
		}
		if !sameValue(got, c.want) {
			t.Errorf("%s: %q = %v, want %v", c.kind, c.text, got, c.want)
		}
	}
}
