package exec

// procedure_call.go — ProcedureCallOp Volcano operator (task-301).
//
// ProcedureCallOp implements the CALL clause by looking up and invoking a
// registered procedure for each driving row produced by its child. When no
// child is provided (standalone CALL at query start) a single synthetic empty
// row drives the procedure exactly once.
//
// # Execution model
//
// For each driving row the operator:
//  1. Evaluates its argExprs against the driver row.
//  2. Invokes the procedure via reg.Lookup + entry.Impl.
//  3. Buffers all result rows internally.
//  4. Emits buffered rows one at a time via successive Next calls.
//
// When the child is exhausted and all buffered rows have been emitted, Next
// returns (false, nil).
//
// # YIELD filtering
//
// A row holds the driver row and then one cell for each yielded column, in the order of
// the YIELD list, and nothing else: the planner numbers the next column of the row after
// the last one yielded, so a cell too many or too few would put every later variable on
// the wrong column (rmp #4023). A cell that a procedure leaves out of its row is null, and
// one it adds beyond its declared outputs is dropped.
//
// # Concurrency
//
// ProcedureCallOp is NOT safe for concurrent use.

import (
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
)

// ProcedureCallOp invokes a registered procedure and emits its result rows.
//
// ProcedureCallOp is NOT safe for concurrent use.
type ProcedureCallOp struct {
	child Operator        // nil for standalone CALL
	ctx   context.Context //nolint:containedctx // stored for per-Next ctx check
	reg   *procs.Registry

	name      string
	namespace []string
	argExprs  []func(Row) (expr.Value, error)
	yieldVars []string
	rows      [][]expr.Value
	// slots holds, for each cell the operator appends, the index of its column in a
	// result row, or -1 for a column the procedure does not declare.
	slots []int

	mem rowMemory // of rows

	currentDriverRow Row // driver row whose result is currently buffered

	rowIdx    int
	doneChild bool // true once the child (or synthetic single row) is exhausted

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewProcedureCallOp creates a ProcedureCallOp.
//
// namespace and name identify the procedure. argExprs evaluate procedure
// arguments against the current driver row. yieldVars names the declared output columns
// to emit, in that order, not the aliases they are bound to; none means all of them.
// child is the driving subplan; pass nil for a standalone CALL. reg is the
// procedure registry used for lookup at runtime.
func NewProcedureCallOp(
	namespace []string,
	name string,
	argExprs []func(Row) (expr.Value, error),
	yieldVars []string,
	child Operator,
	reg *procs.Registry,
) *ProcedureCallOp {
	return &ProcedureCallOp{
		namespace: namespace,
		name:      name,
		argExprs:  argExprs,
		yieldVars: yieldVars,
		child:     child,
		reg:       reg,
	}
}

// Init resets internal state and initialises the child if present.
func (op *ProcedureCallOp) Init(ctx context.Context) error {
	op.ctx = ctx
	op.rows = nil
	op.rowIdx = 0
	op.doneChild = false
	op.mem.begin(ctx)
	if op.child != nil {
		return op.child.Init(ctx)
	}
	return nil
}

// Next advances the operator by one row.
//
// It draws driving rows from the child (or a synthetic empty row when child is
// nil), invokes the procedure for each, buffers all result rows, and emits
// them one at a time.
//
// Void procedure semantics. A procedure declared with no output columns
// (len(yieldVars) == 0) is treated as a side-effect-only step. When
// invoked in-query (op.child != nil) it must NOT consume the driver row;
// instead each driver row is emitted unchanged once the impl has run,
// preserving the upstream variable bindings for any downstream RETURN.
// Standalone CALL (op.child == nil) emits nothing.
func (op *ProcedureCallOp) Next(out *Row) (bool, error) {
	for {
		if err := op.ctx.Err(); err != nil {
			return false, err
		}

		// Emit next buffered row when available. The driver row is
		// prefixed onto each result row so downstream operators (RETURN,
		// further CALL/MATCH) still see upstream bindings — `CALL …
		// YIELD label WITH count(*) AS c CALL … YIELD label` needs `c`
		// to flow through to RETURN (Call6 [1]).
		if op.rowIdx < len(op.rows) {
			result := op.rows[op.rowIdx]
			combined := make(Row, 0, len(op.currentDriverRow)+len(op.slots))
			combined = append(combined, op.currentDriverRow...)
			for _, i := range op.slots {
				v := expr.Value(expr.Null)
				if i >= 0 && i < len(result) && result[i] != nil {
					v = result[i]
				}
				combined = append(combined, v)
			}
			*out = combined
			op.rowIdx++
			return true, nil
		}

		// All buffered rows consumed; fetch the next driver row.
		if op.doneChild {
			return false, nil
		}

		var driverRow Row
		if op.child != nil {
			childOut, ok, err := nextRow(op.child, &op.pull)
			if err != nil {
				return false, err
			}
			if !ok {
				op.doneChild = true
				return false, nil
			}
			driverRow = childOut
		} else {
			// Standalone CALL: drive exactly once with an empty row.
			op.doneChild = true
			driverRow = Row{}
		}

		// Evaluate argument expressions.
		args, err := op.evalArgs(driverRow)
		if err != nil {
			return false, fmt.Errorf("exec: ProcedureCallOp %s: eval args: %w", op.fqn(), err)
		}

		// Look up and invoke the procedure.
		entry, err := op.reg.Lookup(op.namespace, op.name)
		if err != nil {
			return false, fmt.Errorf("exec: ProcedureCallOp: %w", err)
		}
		resultRows, err := entry.Impl(op.ctx, args)
		if err != nil {
			return false, fmt.Errorf("exec: ProcedureCallOp %s: %w", op.fqn(), err)
		}

		// Void-procedure passthrough. When the procedure declares no
		// outputs and there is a child, the driver row is emitted once
		// per call so downstream operators still see the upstream
		// bindings. Standalone CALL (no child) emits nothing.
		if len(op.yieldVars) == 0 && len(resultRows) == 0 && op.child != nil {
			*out = append((*out)[:0], driverRow...)
			return true, nil
		}

		op.mem.drop()
		for _, r := range resultRows {
			if err := op.mem.keep(r); err != nil {
				return false, fmt.Errorf("exec: ProcedureCallOp %s: %w", op.fqn(), err)
			}
		}

		// Buffer results and the driver row that produced them; loop back
		// to emit them.
		op.rows = resultRows
		op.rowIdx = 0
		op.currentDriverRow = driverRow
		op.slots = yieldSlots(op.slots[:0], op.yieldVars, entry.Sig.Outputs)
	}
}

// yieldSlots appends to dst the index in outputs of each name of yield, or of every output
// when yield is empty.
func yieldSlots(dst []int, yield []string, outputs []procs.NamedType) []int {
	if len(yield) == 0 {
		for i := range outputs {
			dst = append(dst, i)
		}
		return dst
	}
	for _, name := range yield {
		dst = append(dst, slices.IndexFunc(outputs, func(o procs.NamedType) bool { return o.Name == name }))
	}
	return dst
}

// Close releases resources and closes the child operator.
func (op *ProcedureCallOp) Close() error {
	op.rows = nil
	op.mem.end()
	if op.child != nil {
		return op.child.Close()
	}
	return nil
}

// evalArgs evaluates all argument expressions against driverRow.
func (op *ProcedureCallOp) evalArgs(driverRow Row) ([]expr.Value, error) {
	if len(op.argExprs) == 0 {
		return nil, nil
	}
	args := make([]expr.Value, len(op.argExprs))
	for i, fn := range op.argExprs {
		v, err := fn(driverRow)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	return args, nil
}

// fqn returns the fully-qualified procedure name for error messages.
func (op *ProcedureCallOp) fqn() string {
	if len(op.namespace) == 0 {
		return op.name
	}
	result := ""
	for _, ns := range op.namespace {
		result += ns + "."
	}
	return result + op.name
}
