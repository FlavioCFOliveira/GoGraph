package expr_test

// bind_3348_test.go — variable references bound to row slots once per plan
// (rmp #3348, bind.go), reached through internal/exprseam as the engine
// reaches them.
//
//   - EQUIVALENCE: every expression of a broad corpus evaluates, bound, to the
//     value and the error its name-lookup form gives, over every context form the
//     evaluator meets: the bound layout's slots, an overflow map over them, a
//     context derived by With, a wide (hashed) layout, a different layout and a
//     context with none.
//   - COUNTER: over the bound layout, evaluating the bound form performs no
//     RowLayout.Index call on any row; the name-lookup form performs some, which
//     proves the probe counts.
//   - FALLBACK: against a context whose layout is not the bound one, the bound
//     form takes the name lookup and still answers exactly.
//
// Layer: short.

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/exprseam"
)

// bindNames is the bound layout of these tests, in slot order. c1 and c2 are
// node values, as Q055's filter reads them; d and dur are temporal; the rest are
// the differential test's bindings.
var bindNames = []string{"c1", "c2", "d", "dur", "i", "f", "g", "big", "bf", "s", "n", "t", "l", "m", "nested"}

// bindRow returns the values of bindNames for row number r: the node
// properties, the integer and the list vary with r, so successive rows differ.
func bindRow(tb testing.TB, r int) []expr.Value {
	tb.Helper()
	reg := funcs.DefaultRegistry
	day := func(off int) expr.Value {
		v, err := expr.Eval(parseRowExpr(tb, "date('2012-01-01') + duration({days: "+strconv.Itoa(off)+"})"), expr.RowContext{}, nil, reg)
		if err != nil {
			tb.Fatal(err)
		}
		return v
	}
	dur, err := expr.Eval(parseRowExpr(tb, "duration({days: 30})"), expr.RowContext{}, nil, reg)
	if err != nil {
		tb.Fatal(err)
	}
	node := func(id, off, key int) expr.Value {
		props := expr.MapValue{"signingDate": day(off), "contractId": expr.IntegerValue(int64(key)), "price": expr.FloatValue(float64(key) * 1.5)}
		if key%4 == 0 {
			delete(props, "signingDate") // a missing property reads as NULL
		}
		return expr.NodeValue{ID: uint64(id), Labels: []string{"Contract"}, Properties: props}
	}
	return []expr.Value{
		node(1, r%40, r%7),
		node(2, (r*13)%40, (r*5)%7),
		day(r % 9),
		dur,
		expr.IntegerValue(int64(r%5 + 1)),
		expr.FloatValue(7.0),
		expr.FloatValue(7.5),
		expr.IntegerValue(1<<53 + 1),
		expr.FloatValue(1 << 53),
		expr.StringValue("ab"),
		expr.Null,
		expr.BoolValue(r%2 == 0),
		expr.ListValue{expr.IntegerValue(1), expr.IntegerValue(int64(r % 4)), expr.IntegerValue(3)},
		expr.MapValue{"k": expr.IntegerValue(int64(r)), "j": expr.StringValue("x")},
		expr.MapValue{"in": expr.ListValue{expr.MapValue{"v": expr.IntegerValue(int64(r))}, expr.Null}},
	}
}

// bindCorpus is the equivalence corpus: the differential test's corpus plus
// the shapes rmp #3348 names — Q055's OR filter, boolean combinations, CASE,
// comprehensions and reduce with shadowing, nested maps and lists, NULL,
// temporal arithmetic, parameters, and expressions that raise.
var bindCorpus = append(slices.Clone(differentialCorpus),
	// Q055's burst filter, whole and in parts
	"(c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.contractId > c1.contractId)) AND c2.signingDate <= c1.signingDate + duration({days: 30})",
	"c2.signingDate <= c1.signingDate + duration({days: 30})", "c1.signingDate + dur", "c2.signingDate >= c1.signingDate",
	"c1.signingDate < date('2012-01-20')", "c1.signingDate >= d", "d + dur", "d - dur", "duration.between(d, c1.signingDate)",
	// boolean combinations
	"NOT (i > 2 OR t)", "i > 2 AND NOT t", "(i = 1 OR i = 2) AND (t OR n)", "NOT n OR NOT t", "t XOR (i > 3)",
	// CASE over variables
	"CASE WHEN c1.price > c2.price THEN c1.contractId WHEN n IS NULL THEN i ELSE 0 END",
	"CASE i WHEN 1 THEN s WHEN 2 THEN m.j ELSE nested.in[0].v END", "CASE WHEN zz IS NULL THEN 'unbound' END",
	// nested maps and lists
	"{a: i, b: [c1.contractId, {c: m.k, d: [l[0], nested]}]}", "nested.in[0].v + i", "[l, [i, [f, n]]][1][1]",
	"{k: m}.k.j", "[x IN [c1, c2] | x.contractId]", "l[i - 1..i + 1]", "m[s]", "size([c1, c2, n])",
	// label predicate, properties of nodes, keys
	"c1:Contract", "c2:Other", "'price' IN keys(c1)", "c1 = c2", "id(c1) < id(c2)",
	// parameters beside variables
	"$p + i", "i IN $list", "coalesce($absent, i, $p)", "c1.contractId = $p", "{x: $p, y: i}",
	// comprehensions, quantifiers and reduce rebinding a layout name
	"[c1 IN l | c1 + i]", "[x IN l WHERE x > i | c1.contractId]", "any(i IN l WHERE i = 3)", "all(x IN l WHERE x <= i + 3)",
	"reduce(c1 = 0, x IN l | c1 + x + i)", "reduce(acc = c1.contractId, i IN l | acc + i)", "reduce(s = '', x IN l | s + toString(x))",
	"[x IN l | reduce(y = x, z IN l | y + z + i)]", "[x IN l | [i IN l | i + x]]",
	// map projection with variable selectors
	"c1 {.contractId, i, k: c2.contractId}", "m {.*, s}", "nested {.in, f}",
	// expressions that raise
	"i + true", "c1.signingDate + s", "l[s]", "toInteger(m)",
)

// bindParams are the parameters of the corpus.
var bindParams = map[string]expr.Value{
	"p":    expr.IntegerValue(3),
	"list": expr.ListValue{expr.IntegerValue(2), expr.IntegerValue(4)},
}

// evalString renders an evaluation for a failure message: the value's kind
// and rendering, or the error.
func evalString(v expr.Value, err error) string {
	if err != nil {
		return "ERROR " + err.Error()
	}
	if v == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%v %v", v.Kind(), v)
}

// sameEval reports whether two evaluations agree: the same error text, or the
// same value by [sameValue], which ignores map iteration order.
func sameEval(v1 expr.Value, err1 error, v2 expr.Value, err2 error) bool {
	if err1 != nil || err2 != nil {
		return err1 != nil && err2 != nil && err1.Error() == err2.Error()
	}
	return sameValue(v1, v2)
}

// parseAll parses the corpus once.
func parseAll(tb testing.TB, texts []string) []ast.Expression {
	tb.Helper()
	out := make([]ast.Expression, len(texts))
	for i, text := range texts {
		out[i] = parseRowExpr(tb, text)
	}
	return out
}

func TestBind_EquivalentToNameLookup(t *testing.T) {
	reg := funcs.DefaultRegistry
	layout := expr.NewRowLayout(slices.Clone(bindNames))
	// A wide layout holds the same names behind padding, past the linear-scan
	// width, so the bound slots there come from the hashed index.
	wideNames := slices.Clone(bindNames)
	for i := range 24 {
		wideNames = append(wideNames, "pad"+strconv.Itoa(i))
	}
	wide := expr.NewRowLayout(wideNames)
	// other holds the same names in reverse order: a bound slot is wrong there.
	otherNames := slices.Clone(bindNames)
	slices.Reverse(otherNames)
	other := expr.NewRowLayout(otherNames)

	exprs := parseAll(t, bindCorpus)
	bound := make([]ast.Expression, len(exprs))
	boundWide := make([]ast.Expression, len(exprs))
	for i, e := range exprs {
		before := parseRowExpr(t, bindCorpus[i])
		bound[i] = exprseam.Bind(e, layout)
		boundWide[i] = exprseam.Bind(e, wide)
		if !reflect.DeepEqual(e, before) {
			t.Fatalf("%q: binding modified the source expression", bindCorpus[i])
		}
		// Every corpus entry names a variable, so every bound form is a copy.
		if bound[i] == e {
			t.Errorf("%q: nothing was bound", bindCorpus[i])
		}
		if bound[i].String() != e.String() {
			t.Errorf("%q: bound form prints %q, want %q", bindCorpus[i], bound[i].String(), e.String())
		}
	}

	raised := 0
	for r := range 24 {
		vals := bindRow(t, r)
		byName := make(map[string]expr.Value, len(vals))
		for i, n := range bindNames {
			byName[n] = vals[i]
		}
		wideVals := make([]expr.Value, len(wideNames))
		copy(wideVals, vals)
		otherVals := slices.Clone(vals)
		slices.Reverse(otherVals)
		overflow := expr.NewRowContext(layout, slices.Clone(vals))
		overflow.Set("zz", expr.IntegerValue(99)) // a name the layout lacks
		forms := []struct {
			name string
			row  expr.RowContext
			wide bool
		}{
			{"slots", expr.NewRowContext(layout, vals), false},
			{"overflow", overflow, false},
			{"with-shadow", expr.NewRowContext(layout, vals).With("i", expr.IntegerValue(40)), false},
			{"clone-set", func() expr.RowContext {
				c := expr.NewRowContext(layout, vals).Clone()
				c.Set("c1", vals[1])
				return c
			}(), false},
			{"wide", expr.NewRowContext(wide, wideVals), true},
			{"other-layout", expr.NewRowContext(other, otherVals), false},
			{"no-layout", expr.RowContextOf(byName), false},
		}
		for _, f := range forms {
			for i, e := range exprs {
				want, wantErr := expr.Eval(e, f.row, bindParams, reg)
				if wantErr != nil {
					raised++
				}
				b := bound[i]
				if f.wide {
					b = boundWide[i]
				}
				if got, err := expr.Eval(b, f.row, bindParams, reg); !sameEval(got, err, want, wantErr) {
					t.Errorf("row %d, %s: %q = %s, want %s (name lookup)", r, f.name, bindCorpus[i], evalString(got, err), evalString(want, wantErr))
				}
			}
		}
	}
	if raised == 0 {
		t.Error("no corpus entry raised: the error comparison is vacuous")
	}
}

// TestBind_NoNameLookupPerRow is the counter test of rmp #3348: over the bound
// layout, no expression of the corpus calls RowLayout.Index on any row.
func TestBind_NoNameLookupPerRow(t *testing.T) {
	reg := funcs.DefaultRegistry
	for _, width := range []string{"narrow", "wide"} {
		t.Run(width, func(t *testing.T) {
			names := slices.Clone(bindNames)
			if width == "wide" {
				for i := range 24 {
					names = append(names, "pad"+strconv.Itoa(i))
				}
			}
			layout := expr.NewRowLayout(names)
			var lookups atomic.Int64
			exprseam.SetIndexProbe(layout, &lookups)

			exprs := parseAll(t, bindCorpus)
			bound := make([]ast.Expression, len(exprs))
			for i, e := range exprs {
				bound[i] = exprseam.Bind(e, layout)
			}
			if lookups.Load() == 0 {
				t.Fatal("binding performed no lookup: the probe is not counting")
			}

			const rows = 64
			rowVals := make([][]expr.Value, rows)
			for r := range rows {
				vals := make([]expr.Value, len(names))
				copy(vals, bindRow(t, r))
				rowVals[r] = vals
			}
			run := func(es []ast.Expression) int64 {
				lookups.Store(0)
				for r := range rows {
					row := expr.NewRowContext(layout, rowVals[r])
					for _, e := range es {
						_, _ = expr.Eval(e, row, bindParams, reg) // the corpus includes expressions that raise
					}
				}
				return lookups.Load()
			}
			if n := run(exprs); n == 0 {
				t.Fatal("name-lookup form performed no lookup: the probe is not counting")
			}
			if n := run(bound); n != 0 {
				t.Errorf("bound form performed %d name lookups over %d rows × %d expressions, want 0", n, rows, len(bound))
			}
		})
	}
}

// TestBind_FallbackWhenLayoutNotFixed proves the fallback route: a form bound
// to one layout, evaluated against a context of another, looks its variables
// up by name in that context, and answers as the name-lookup form does.
func TestBind_FallbackWhenLayoutNotFixed(t *testing.T) {
	reg := funcs.DefaultRegistry
	bound := expr.NewRowLayout(slices.Clone(bindNames))
	otherNames := slices.Clone(bindNames)
	slices.Reverse(otherNames)
	other := expr.NewRowLayout(otherNames)
	var lookups atomic.Int64
	exprseam.SetIndexProbe(other, &lookups)

	const q055 = "(c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.contractId > c1.contractId)) AND c2.signingDate <= c1.signingDate + duration({days: 30})"
	e := parseRowExpr(t, q055)
	b := exprseam.Bind(e, bound)
	decided := 0
	for r := range 40 {
		vals := bindRow(t, r)
		slices.Reverse(vals)
		row := expr.NewRowContext(other, vals)
		want := evalString(expr.Eval(e, row, nil, reg))
		lookups.Store(0)
		got := evalString(expr.Eval(b, row, nil, reg))
		if got != want {
			t.Fatalf("row %d: %s, want %s", r, got, want)
		}
		if lookups.Load() == 0 {
			t.Fatalf("row %d: a context of another layout was read without a name lookup", r)
		}
		if want == evalString(expr.BoolValue(true), nil) {
			decided++
		}
	}
	if decided == 0 {
		t.Fatal("no row satisfied the filter: the comparison is vacuous")
	}
}

// TestBind_ConcurrentEvaluation evaluates one bound form from several
// goroutines over contexts of its layout. Meaningful under -race: the bound
// form is read-only.
func TestBind_ConcurrentEvaluation(t *testing.T) {
	reg := funcs.DefaultRegistry
	layout := expr.NewRowLayout(slices.Clone(bindNames))
	e := parseRowExpr(t, "c2.signingDate <= c1.signingDate + duration({days: 30}) OR [x IN l | x + i][0] > 2")
	b := exprseam.Bind(e, layout)
	rows := make([][]expr.Value, 16)
	for r := range rows {
		rows[r] = bindRow(t, r)
	}
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for r := range rows {
				row := expr.NewRowContext(layout, rows[(r+w)%len(rows)])
				want := evalString(expr.Eval(e, row, nil, reg))
				if got := evalString(expr.Eval(b, row, nil, reg)); got != want {
					t.Errorf("worker %d row %d: %s, want %s", w, r, got, want)
				}
			}
		})
	}
	wg.Wait()
}
