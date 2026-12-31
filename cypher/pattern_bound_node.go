package cypher

// pattern_bound_node.go — the node that a variable of the row gives to a pattern (rmp #4203).
//
// A pattern in an expression starts at a variable that the row binds, and its value must name
// a node: a row carries a node as its id, which an integer of the user looks like. A scan or an
// expansion gives only nodes of the snapshot, so the store is not asked for a variable that
// nothing else binds ([buildOpts.scannedNodes]), and at most once in a row for any other.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// boundNodes is what a pattern evaluator knows of the nodes of its rows. The zero value knows
// nothing. It belongs to one evaluator.
type boundNodes struct {
	// scanned are the names of [buildOpts.scannedNodes], of the plan of the statement itself.
	scanned map[string]struct{}
	// inBody counts the subquery bodies being evaluated: a body has names of its own, so
	// scanned says nothing there ([bodyPatEval]).
	inBody int
	// last is the answer of the store for the node asked for last. It is kept only when the
	// snapshot stays the same for the whole statement ([patternEvaluator.memoVerdicts]).
	last struct {
		id            graph.NodeID
		asked, exists bool
	}
}

// binds reports whether v, the value of name in row, comes from a scan or an expansion. Both
// tests are needed: name must be such a variable of the statement, and its value must be that
// of its column, not of a variable of a list or a pattern comprehension with the same name.
func (b *boundNodes) binds(name string, v expr.Value, row expr.RowContext) bool {
	if b.inBody != 0 {
		return false
	}
	if _, ok := b.scanned[name]; !ok {
		return false
	}
	switch x := v.(type) {
	case expr.IntegerValue:
		if x < 0 {
			return false
		}
	case *expr.LazyNodeValue:
	default:
		return false
	}
	scalar, known := row.SlotScalar(name)
	return known && !scalar
}

// nodeThere reports whether node id exists at the snapshot. A failed read is recorded on the
// view, which fails the statement, and reports false.
func (pe *patternEvaluator) nodeThere(id graph.NodeID) bool {
	last := &pe.bound.last
	if pe.memoVerdicts && last.asked && last.id == id {
		return last.exists
	}
	exists := pagedNodeExists(pe.paged, id)
	last.id, last.asked, last.exists = id, true, exists
	return exists
}

// valueNodeID resolves v, the value of name in row, to the node it names: a node value names
// its id, an integer or a lazy node names a node only when that node exists.
func (pe *patternEvaluator) valueNodeID(name string, v expr.Value, row expr.RowContext) (graph.NodeID, bool) {
	id, isNode, ok := valueID(v)
	if !ok {
		return 0, false
	}
	return id, isNode || pe.bound.binds(name, v, row) || pe.nodeThere(id)
}

// valueID returns the id that v holds; isNode is that v is a whole node, which names its id
// even when the node is deleted. ok is false for a value that names no node.
func valueID(v expr.Value) (id graph.NodeID, isNode, ok bool) {
	switch t := v.(type) {
	case expr.NodeValue:
		return graph.NodeID(t.ID), true, true
	case *expr.LazyNodeValue:
		return graph.NodeID(t.ID()), false, true
	case expr.IntegerValue:
		return graph.NodeID(t), false, t >= 0
	}
	return 0, false, false
}

// anchorNodeID resolves v, the value of name in row, to a node that exists at the snapshot.
func anchorNodeID(ps exec.PagedSource, bound *boundNodes, name string, v expr.Value, row expr.RowContext) (graph.NodeID, bool) {
	id, _, ok := valueID(v)
	if !ok {
		return 0, false
	}
	return id, bound != nil && bound.binds(name, v, row) || pagedNodeExists(ps, id)
}

// bodyPatEval is the pattern evaluator of a read statement for the body of a subquery.
type bodyPatEval readBuildScaffold

// enter returns the evaluator of the statement, which knows that it is in a body until leave.
func (p *bodyPatEval) enter() (pe *patternEvaluator, leave func()) {
	pe = &(*readBuildScaffold)(p).evaluators().patEval
	pe.bound.inBody++
	return pe, func() { pe.bound.inBody-- }
}

// EvalPattern implements [expr.PatternEvaluator].
func (p *bodyPatEval) EvalPattern(ctx context.Context, pp *ast.PathPattern, row expr.RowContext, params map[string]expr.Value) (expr.Value, error) {
	pe, leave := p.enter()
	defer leave()
	return pe.EvalPattern(ctx, pp, row, params)
}

// EvalPatternComp implements [expr.PatternEvaluator].
func (p *bodyPatEval) EvalPatternComp(ctx context.Context, pc *ast.PatternComprehension, row expr.RowContext, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, error) {
	pe, leave := p.enter()
	defer leave()
	return pe.EvalPatternComp(ctx, pc, row, params, reg)
}

// CountPatternComp implements [expr.PatternCountEvaluator].
func (p *bodyPatEval) CountPatternComp(ctx context.Context, pc *ast.PatternComprehension, row expr.RowContext) (expr.Value, bool, error) {
	pe, leave := p.enter()
	defer leave()
	return pe.CountPatternComp(ctx, pc, row)
}

var (
	_ expr.PatternEvaluator      = (*bodyPatEval)(nil)
	_ expr.PatternCountEvaluator = (*bodyPatEval)(nil)
)

// patEvalOfBody returns the evaluator that the body of a subquery gets for pe.
func patEvalOfBody(pe expr.PatternEvaluator) expr.PatternEvaluator {
	if s, ok := pe.(*scaffoldPatEval); ok {
		return (*bodyPatEval)(s)
	}
	return pe
}
