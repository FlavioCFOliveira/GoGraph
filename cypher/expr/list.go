package expr

// list.go — list-specific expression evaluation (task-264).
//
// Implements:
//   - List slicing: list[from..to] (ast.SliceExpr), half-open range [from, to).
//   - List comprehension: [x IN list WHERE pred | transform] (ast.ListComprehension).
//
// List indexing (list[n]) and list concatenation (list1 + list2) are handled
// in eval.go (evalSubscript and evalArith respectively) and are not duplicated
// here.
//
// NULL propagation:
//   - Slicing: a NULL source or a NULL bound gives NULL; any other value of the
//     wrong type is an InvalidArgumentType TypeError (rmp #4138).
//   - Comprehension: if the source is NULL, return NULL (rmp #3324); any other
//     non-list source is an InvalidArgumentType TypeError (rmp #3325).

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// evalSlice evaluates a [ast.SliceExpr]: expr[from..to].
//
// Semantics:
//   - A NULL source and a NULL bound give NULL: `list[1..null]`, `list[null..3]`
//     and `list[null..null]`.
//   - Any other source that is no List, and any other bound that is no Integer,
//     is an InvalidArgumentType TypeError, as for a subscript (rmp #4138).
//   - Bounds that are absent in the source (n.From or n.To is nil)
//     default to 0 and len(list) respectively.
//   - Negative bounds are resolved relative to the end of the
//     list. Out-of-range bounds are clamped to [0, len(list)].
//   - The result is the half-open slice [from, to).
func evalSlice(n *ast.SliceExpr, row RowContext, st *evalCallState, params map[string]Value, reg FunctionRegistry) (Value, error) {
	src, err := evalExpr(n.Expr, row, st, params, reg)
	if err != nil {
		return nil, err
	}
	if IsNull(src) {
		return Null, nil
	}
	// A nil Value is an absent bound.
	var fromVal, toVal Value
	if n.From != nil {
		if fromVal, err = evalExpr(n.From, row, st, params, reg); err != nil {
			return nil, err
		}
		if IsNull(fromVal) {
			return Null, nil
		}
	}
	if n.To != nil {
		if toVal, err = evalExpr(n.To, row, st, params, reg); err != nil {
			return nil, err
		}
		if IsNull(toVal) {
			return Null, nil
		}
	}

	list, ok := src.(ListValue)
	if !ok {
		return nil, &EvalError{Msg: fmt.Sprintf("InvalidArgumentType: cannot slice %s", src.Kind())}
	}
	from, err := sliceBound(fromVal, 0, len(list))
	if err != nil {
		return nil, err
	}
	to, err := sliceBound(toVal, len(list), len(list))
	if err != nil {
		return nil, err
	}
	if from > to {
		from = to
	}
	if err := st.hold(listHeaderBytes, int64(to-from)); err != nil {
		return nil, err
	}
	if err := st.spend(to - from); err != nil {
		return nil, err
	}
	result := make(ListValue, to-from)
	copy(result, list[from:to])
	return result, nil
}

// sliceBound returns the position in a list of length elements that the slice
// bound v names, or absent when v is nil.
func sliceBound(v Value, absent, length int) (int, error) {
	if v == nil {
		return absent, nil
	}
	iv, ok := v.(IntegerValue)
	if !ok {
		return 0, &EvalError{Msg: fmt.Sprintf("InvalidArgumentType: slice bound must be Integer, got %s", v.Kind())}
	}
	return resolveIndex(int(iv), length), nil
}

// resolveIndex resolves a list index, handling negative indices (from end).
// The returned index is clamped to [0, length].
func resolveIndex(idx, length int) int {
	if idx < 0 {
		idx = length + idx
	}
	if idx < 0 {
		idx = 0
	}
	if idx > length {
		idx = length
	}
	return idx
}

// evalListComprehension evaluates [variable IN source WHERE predicate | projection].
//
// If predicate is nil, all elements pass. If projection is nil, the element
// itself is the output. A NULL source yields NULL (null in, null out), so
// `[x IN nodes(p) | x]` over the null path of an unmatched OPTIONAL MATCH is
// NULL, as `nodes(null)` is (openCypher TCK Path1 [1], Path2 [3]; rmp #3324).
// Any other non-list source is an InvalidArgumentType TypeError
// ([nonListSourceError]; rmp #3325).
func evalListComprehension(n *ast.ListComprehension, row RowContext, st *evalCallState, params map[string]Value, reg FunctionRegistry) (Value, error) {
	before := st.holding()
	src, err := evalExpr(n.Source, row, st, params, reg)
	if err != nil {
		return nil, err
	}
	if IsNull(src) {
		return Null, nil
	}
	list, ok := src.(ListValue)
	if !ok {
		return nil, nonListSourceError("list comprehension", src)
	}
	// If the evaluation built the source, its slots are gone when the loop ends.
	dropped := min(st.holding()-before, listBytes(len(list)))

	// ctx is the (possibly cancellable) context the evaluation state carries;
	// on the bare Eval path it is context.Background() and the per-stride
	// cancellation check (#1477) never fires.
	ctx := st.evalContext()

	if err := st.hold(listBytes(len(list)), 0); err != nil {
		return nil, err
	}
	result := make(ListValue, 0, len(list))
	for i, elem := range list {
		// Honour cancellation/deadline on a fixed stride so a comprehension
		// over a large list — or a deeply nested one — is interruptible (#1477).
		if err := checkIterCtx(ctx, i); err != nil {
			return nil, err
		}
		// Bind the loop variable.
		innerRow := row.With(n.Variable, elem)

		// Apply WHERE predicate if present.
		if n.Predicate != nil {
			before := st.holding()
			pv, err := evalExpr(n.Predicate, innerRow, st, params, reg)
			if err != nil {
				return nil, err
			}
			st.drop(before)
			holds, err := Holds(pv)
			if err != nil {
				return nil, err
			}
			if !holds {
				continue
			}
		}

		// Charge the element this iteration appends against the per-evaluation
		// list-element budget so nested comprehensions (whose product is
		// N^depth) cannot materialise without bound (#1475).
		if st != nil {
			if err := st.budget.charge(1); err != nil {
				return nil, err
			}
		}

		// Apply projection if present, otherwise use the element as-is.
		if n.Projection != nil {
			before := st.holding()
			out, err := evalExpr(n.Projection, innerRow, st, params, reg)
			if err != nil {
				return nil, err
			}
			if err := st.settle(before, out); err != nil {
				return nil, err
			}
			if err := st.admit(out); err != nil {
				return nil, err
			}
			result = append(result, out)
		} else {
			result = append(result, elem)
		}
	}
	if len(result) < len(list)/2 { // the predicate refused most: give the room back
		result = append(make(ListValue, 0, len(result)), result...)
		dropped += valueSlotBytes * int64(len(list)-len(result))
	}
	if st != nil {
		st.mem.held -= dropped
	}
	return result, nil
}

// nonListSourceError is the runtime TypeError raised when the iteration source
// of a list comprehension, a quantifier (all/any/none/single) or reduce
// evaluates to a non-null value that is not a List. A String, a Map, a Node, a
// Relationship and a Path are not Lists in openCypher, so none of them is
// iterated. The "InvalidArgumentType:" prefix maps the error to the openCypher
// TypeError taxonomy, as for indexing a non-list (TCK List1 [6]). A source
// statically known not to be a List is rejected earlier, at compile time, by
// cypher/sema (rmp #3325).
func nonListSourceError(construct string, src Value) error {
	return &EvalError{Msg: fmt.Sprintf("InvalidArgumentType: the iteration source of %s must be a List, got %s", construct, src.Kind())}
}
