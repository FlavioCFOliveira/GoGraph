package expr_test

// date_filter_rowwaste_test.go — rmp #3330: the per-row waste of a filter such
// as portal-base Q076's `c.signingDate < firstSeen + duration({months: 12})`.
//
//   - duration() with a constant map argument is folded once per statement;
//   - `<Date> ± <folded call>` reuses its result while the operands repeat;
//   - `v.key op <Date>` on a lazily-resolved node compares the stored day count
//     without boxing it, with the generic verdict in every case.
//
// Layer: short.

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
)

// builtinHost is a call-site host over the real built-ins that counts the
// invocations of each function.
type builtinHost struct {
	folds bool
	sites sync.Map
	calls sync.Map // name -> *atomic.Int64
}

func (h *builtinHost) LoadCallSite(key *ast.FunctionInvocation) (any, bool) { return h.sites.Load(key) }

func (h *builtinHost) StoreCallSite(key *ast.FunctionInvocation, site any) any {
	actual, _ := h.sites.LoadOrStore(key, site)
	return actual
}

func (h *builtinHost) FoldsStatementConstants() bool { return h.folds }

func (h *builtinHost) counter(name string) *atomic.Int64 {
	c, _ := h.calls.LoadOrStore(name, new(atomic.Int64))
	return c.(*atomic.Int64)
}

func (h *builtinHost) Resolve(name string) (expr.BuiltinFn, bool) {
	fn, ok := funcs.DefaultRegistry.Resolve(name)
	if !ok {
		return nil, false
	}
	c := h.counter(name)
	return func(args []expr.Value) (expr.Value, error) {
		c.Add(1)
		return fn(args)
	}, true
}

// mapLit builds a map literal from alternating keys and values.
func mapLit(kv ...any) *ast.MapLiteral {
	m := &ast.MapLiteral{}
	for len(kv) >= 2 {
		m.Keys = append(m.Keys, kv[0].(string))
		m.Values = append(m.Values, kv[1].(ast.Expression))
		kv = kv[2:]
	}
	return m
}

func TestDurationMapArgument_FoldedOncePerStatement(t *testing.T) {
	params := map[string]expr.Value{
		"n": expr.IntegerValue(12),
		"m": expr.MapValue{"months": expr.IntegerValue(12)},
	}
	want := expr.DurationValue{Months: 12}
	for _, tc := range []struct {
		name string
		e    ast.Expression
	}{
		{"map literal of literals", call("duration", mapLit("months", &ast.IntLiteral{Value: 12}))},
		{"map literal of a parameter", call("duration", mapLit("months", &ast.Parameter{Name: "n"}))},
		{"map parameter", call("duration", &ast.Parameter{Name: "m"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &builtinHost{folds: true}
			for range 100 {
				v, err := expr.Eval(tc.e, expr.RowContextOf(map[string]expr.Value{"x": expr.IntegerValue(1)}), params, host)
				if err != nil || v != want {
					t.Fatalf("Eval = %v, %v; want %v", v, err, want)
				}
			}
			if got := host.counter("duration").Load(); got != 1 {
				t.Errorf("duration invoked %d times for 100 evaluations, want 1", got)
			}
		})
	}
}

func TestDurationMapArgument_NotFoldedWhenNotConstant(t *testing.T) {
	params := map[string]expr.Value{
		"l": expr.MapValue{"months": expr.ListValue{expr.IntegerValue(1)}},
	}
	for _, tc := range []struct {
		name, fn string
		folds    bool
		wantErr  bool
		e        ast.Expression
	}{
		{"variable value", "duration", true, false, call("duration", mapLit("months", &ast.Variable{Name: "x"}))},
		// A list component is a TypeError (rmp #3349); the failing call is not folded either.
		{"map parameter holding a list", "duration", true, true, call("duration", &ast.Parameter{Name: "l"})},
		{"date map form reads the clock", "date", true, false, call("date", mapLit("year", &ast.IntLiteral{Value: 2025}))},
		{"registry is not the built-ins", "duration", false, false, call("duration", mapLit("months", &ast.IntLiteral{Value: 12}))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := &builtinHost{folds: tc.folds}
			for range 50 {
				if _, err := expr.Eval(tc.e, expr.RowContextOf(map[string]expr.Value{"x": expr.IntegerValue(1)}), params, host); (err != nil) != tc.wantErr {
					t.Fatalf("Eval: error %v, want error %t", err, tc.wantErr)
				}
			}
			if got := host.counter(tc.fn).Load(); got != 50 {
				t.Errorf("%s invoked %d times for 50 evaluations, want 50", tc.fn, got)
			}
		})
	}
}

// TestDateOffset_MatchesArithmeticAndReusesResult evaluates `x ± duration({…})`
// over rows whose x repeats and changes, as a filter under a per-outer-row
// argument sees it: every result equals the plain arithmetic, and a repeated
// operand pair allocates no new result.
func TestDateOffset_MatchesArithmeticAndReusesResult(t *testing.T) {
	d := expr.DurationValue{Months: 12, Days: 3}
	dur := call("duration", mapLit("months", &ast.IntLiteral{Value: 12}, "days", &ast.IntLiteral{Value: 3}))
	host := &builtinHost{folds: true}
	dates := []expr.Value{
		expr.DateValue{Year: 2012, Month: 1, Day: 31},
		expr.DateValue{Year: 2012, Month: 1, Day: 31},
		expr.DateValue{Year: 2016, Month: 2, Day: 29},
		expr.DateValue{Year: 2012, Month: 1, Day: 31},
		expr.Null,
		expr.IntegerValue(3),
	}
	for _, op := range []string{"+", "-"} {
		e := &ast.BinaryOp{Operator: op, Left: &ast.Variable{Name: "x"}, Right: dur}
		for _, x := range dates {
			got, gerr := expr.Eval(e, expr.RowContextOf(map[string]expr.Value{"x": x}), nil, host)
			want, werr := expr.Eval(&ast.BinaryOp{Operator: op, Left: &ast.Variable{Name: "x"}, Right: &ast.Parameter{Name: "d"}},
				expr.RowContextOf(map[string]expr.Value{"x": x}), map[string]expr.Value{"d": d}, nil)
			if (gerr == nil) != (werr == nil) || (gerr == nil && !sameValue(got, want)) {
				t.Errorf("%v %s duration = %v, %v; want %v, %v", x, op, got, gerr, want, werr)
			}
		}
	}

	e := &ast.BinaryOp{Operator: "+", Left: &ast.Variable{Name: "x"}, Right: dur}
	row := expr.RowContextOf(map[string]expr.Value{"x": expr.DateValue{Year: 2013, Month: 5, Day: 1}})
	eval := func() {
		if _, err := expr.Eval(e, row, nil, host); err != nil {
			t.Fatalf("Eval: %v", err)
		}
	}
	eval()
	memo := testing.AllocsPerRun(50, eval)
	plain := &ast.BinaryOp{Operator: "+", Left: &ast.Variable{Name: "x"}, Right: &ast.Parameter{Name: "d"}}
	params := map[string]expr.Value{"d": d}
	direct := testing.AllocsPerRun(50, func() {
		if _, err := expr.Eval(plain, row, params, host); err != nil {
			t.Fatalf("Eval: %v", err)
		}
	})
	if memo >= direct {
		t.Errorf("x + duration(...) with a repeated x allocates %v per evaluation, want fewer than the %v "+
			"of recomputing the date", memo, direct)
	}
}

// dateResolver is an expr.NodeResolver over one node's properties. With
// unboxed set it also implements the evaluator's unboxed Date read, reporting a
// stored DateValue by its day count. It counts both reads.
type dateResolver struct {
	props   map[string]expr.Value
	boxed   int
	unboxed int
}

func (r *dateResolver) NodeProperty(_ uint64, key string) (expr.Value, bool) {
	r.boxed++
	v, ok := r.props[key]
	return v, ok
}

func (r *dateResolver) HasNodeLabel(uint64, string) bool { return false }

type unboxedDateResolver struct{ dateResolver }

func (r *unboxedDateResolver) NodeDateProperty(_ uint64, key string) (days int64, isDate, present bool) {
	r.unboxed++
	v, ok := r.props[key]
	if !ok {
		return 0, false, false
	}
	d, isD := v.(expr.DateValue)
	if !isD {
		return 0, false, true
	}
	return d.ToTime().Unix() / 86400, true, true
}

// TestDatePropertyOrdering_GenericVerdict compares `n.p op right` on a node
// whose resolver reads Dates unboxed with the same comparison on one that does
// not, for every ordering operator over Dates before, equal to and after the
// right operand, a missing property, stored values of other kinds, and right
// operands that are not canonical Dates. A stored Date must take the unboxed
// read and no boxed read.
func TestDatePropertyOrdering_GenericVerdict(t *testing.T) {
	stored := map[string]expr.Value{
		"before":   expr.DateValue{Year: 1969, Month: 12, Day: 31},
		"equal":    expr.DateValue{Year: 2012, Month: 2, Day: 29},
		"after":    expr.DateValue{Year: 2400, Month: 3, Day: 1},
		"ancient":  expr.DateValue{Year: -44, Month: 3, Day: 15},
		"string":   expr.StringValue("2012-02-29"),
		"integer":  expr.IntegerValue(15399),
		"datetime": expr.LocalDateTimeValue{T: expr.DateValue{Year: 2012, Month: 2, Day: 29}.ToTime()},
	}
	rights := []expr.Value{
		expr.DateValue{Year: 2012, Month: 2, Day: 29},
		expr.DateValue{Year: -44, Month: 3, Day: 15},
		expr.DateValue{Year: 2012, Month: 2, Day: 30}, // not canonical
		expr.Null,
		expr.IntegerValue(15399),
	}
	keys := []string{"before", "equal", "after", "ancient", "string", "integer", "datetime", "missing"}
	for _, op := range []string{"<", "<=", ">", ">="} {
		e := &ast.BinaryOp{Operator: op, Left: &ast.Property{Receiver: &ast.Variable{Name: "n"}, Key: ""}, Right: &ast.Variable{Name: "r"}}
		for _, key := range keys {
			for _, right := range rights {
				e.Left.(*ast.Property).Key = key
				fast := &unboxedDateResolver{dateResolver{props: stored}}
				slow := &dateResolver{props: stored}
				got, gerr := expr.Eval(e, expr.RowContextOf(map[string]expr.Value{"n": expr.NewLazyNodeValue(1, fast), "r": right}), nil, nil)
				want, werr := expr.Eval(e, expr.RowContextOf(map[string]expr.Value{"n": expr.NewLazyNodeValue(1, slow), "r": right}), nil, nil)
				if gerr != nil || werr != nil || !sameValue(got, want) {
					t.Errorf("n.%s %s %v = %v, %v; generic %v, %v", key, op, right, got, gerr, want, werr)
				}
				_, storedDate := stored[key].(expr.DateValue)
				if rd, ok := right.(expr.DateValue); ok && storedDate && rd.Day != 30 && (fast.unboxed != 1 || fast.boxed != 0) {
					t.Errorf("n.%s %s %v: %d unboxed and %d boxed reads, want 1 and 0", key, op, right, fast.unboxed, fast.boxed)
				}
			}
		}
	}
}
