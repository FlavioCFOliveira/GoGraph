package cypher

// plan_memory.go — the memory a plan holds for its length (rmp #3985).
//
// Every operator of a chain keeps the row it emits, and a row has a column for every
// variable of the clauses before it, so n clauses hold rows of n²/2 columns; a scan or
// a hop also keeps a cursor with its page buffers. An ordinary plan holds some
// kilobytes. One of thousands of clauses holds gigabytes over a graph of one node, so
// the amount is estimated once for each plan, and a statement that would exceed its
// limit is refused before its plan is built.

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

const (
	// planColumnBytes is the size of one column of a row: an interface value.
	planColumnBytes = 16
	// planOperatorBytes is an operator and what the build keeps for it.
	planOperatorBytes = 1 << 10
	// planNodeCursorBytes and planRelCursorBytes are the cursors of store/kernel a scan
	// and a hop keep open, measured with a heap profile of 4,000 of each.
	planNodeCursorBytes = 56 << 10
	planRelCursorBytes  = 112 << 10

	// planMemoryAccounted is the size from which a plan is charged to its statement. No
	// plan of a few dozen operators reaches it.
	planMemoryAccounted = 8 << 20
	// defaultPlanMemory is the limit of a plan when no statement limit is set.
	defaultPlanMemory = 1 << 30
)

// planMemory returns an estimate of the bytes the rows and cursors of p hold while it
// runs. arg is the width of the row that enters p through an [ir.Argument].
func planMemory(p ir.LogicalPlan, arg int) int64 {
	var c planCost
	c.visit(p, arg)
	return c.bytes
}

type planCost struct{ bytes int64 }

// visit adds the cost of p and returns the width of its rows.
func (c *planCost) visit(p ir.LogicalPlan, arg int) int {
	if p == nil {
		return 0
	}
	width := 0
	rows := 1 // the rows of that width the operator keeps
	switch n := p.(type) {
	case *ir.Argument:
		return arg
	case *ir.AllNodesScan, *ir.NodeByLabelScan, *ir.NodeByIndexSeek, *ir.NodeByIndexRangeScan:
		width = 1
		c.bytes += planNodeCursorBytes
	case *ir.Expand:
		// Source, relationship, target, and the direction of an undirected hop.
		width = c.visit(n.Child, arg) + 4
		c.bytes += planRelCursorBytes
	case *ir.OptionalExpand:
		width = c.visit(n.Child, arg) + 4
		c.bytes += planRelCursorBytes
	case *ir.VarLengthExpand:
		width = c.visit(n.Child, arg) + 4
		c.bytes += planRelCursorBytes + 16*int64(len(n.ExcludedRelVars))
	case *ir.Eager:
		// It charges the rows it keeps itself, however few they are.
		width = c.visit(n.Child, arg)
		rows = 0
	case *ir.Projection:
		c.visit(n.Child, arg)
		width = len(n.Items)
	case *ir.EagerAggregation:
		c.visit(n.Child, arg)
		width = len(n.GroupBy) + len(n.Aggregates)
	case *ir.Apply:
		width = c.visit(n.Outer, arg) + c.visit(n.Inner, 0)
		rows = 2
	case *ir.CorrelatedApply:
		width = c.visit(n.Inner, c.visit(n.Outer, arg))
		rows = 2
	case *ir.OptionalApply:
		width = c.visit(n.Inner, c.visit(n.Outer, arg))
		rows = 2
	case *ir.CallSubquery:
		outer := c.visit(n.Outer, arg)
		c.visit(n.Inner, outer)
		width = outer + len(n.Columns)
		rows = 2
	case *ir.Union:
		width = max(c.visit(n.Left, arg), c.visit(n.Right, arg))
	case *ir.UnionAll:
		width = max(c.visit(n.Left, arg), c.visit(n.Right, arg))
	case *ir.CreateRelationship:
		width = c.visit(n.Child, arg)
		if n.RelVar != "" {
			width++
		}
	case *ir.Merge:
		width = c.visit(n.Child, arg) + 1
		rows = 3
	case *ir.ProcedureCall:
		width = c.visit(n.Child, arg) + len(n.YieldVars)
	case *ir.MergePattern:
		// Two rows of its own; the Eager below it charges its own.
		width = c.visit(n.Child, arg) + len(n.Hops)
		for i := range n.Nodes {
			if !n.Nodes[i].Bound {
				width++
			}
		}
		rows = 2
	default:
		// The first child gives the row, as the outer plan of an apply and the input of
		// any other operator.
		for i, child := range p.Children() {
			if i == 0 {
				width = c.visit(child, arg)
			} else {
				c.visit(child, width)
			}
		}
		if !keepsWidth(p) {
			width++
		}
	}
	c.bytes += planOperatorBytes + int64(rows*width)*planColumnBytes
	return width
}

// keepsWidth reports whether p, an operator [planCost.visit] has no case for, emits rows
// as wide as its input; any other adds one variable to them.
func keepsWidth(p ir.LogicalPlan) bool {
	switch p.(type) {
	case *ir.Selection, *ir.Sort, *ir.Top, *ir.Limit, *ir.Skip, *ir.Distinct, *ir.EntityCheck,
		*ir.SemiApply, *ir.AntiSemiApply, *ir.Foreach, *ir.MergeActions, *ir.ProduceResults,
		*ir.SetProperty, *ir.SetAllProperties, *ir.SetLabels, *ir.RemoveProperty, *ir.RemoveLabels,
		*ir.DeleteNode, *ir.DeleteRelationship, *ir.DetachDelete:
		return true
	}
	return false
}

// planMemoryLimit is the most a plan may hold: the limit of the statement, or
// [defaultPlanMemory] without one.
func planMemoryLimit(statement int64) int64 {
	if statement > 0 {
		return statement
	}
	return defaultPlanMemory
}

// checkPlanMemory returns an error that wraps [ErrStatementMemoryExceeded] when a plan of
// bytes is over limit.
func checkPlanMemory(bytes, limit int64) error {
	if bytes <= limit {
		return nil
	}
	cmetrics.IncCounter("cypher.memory.rejected.statement", 1)
	return fmt.Errorf("cypher: the plan needs about %d MiB, over the limit of %d MiB: %w",
		bytes>>20, limit>>20, ErrStatementMemoryExceeded)
}

// chargePlan charges a plan of bytes to the statement ctx carries, if there is one.
func chargePlan(ctx context.Context, bytes int64) error {
	st := memtrack.FromContext(ctx)
	if st == nil {
		return nil
	}
	// The statement returns the grant when it ends, as it does those of its operators.
	var account memtrack.Local
	account.Bind(st)
	return account.Grow(bytes)
}
