package cypher

// zz_portB_test.go — helpers shared by test files ported to the paged engine
// (rmp task 3532, lane B).

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// portBRelResolver is an inert [expr.RelationshipResolver]: it answers no
// property. It stands in where a test needs a comparable resolver value and
// never reads through it.
type portBRelResolver struct{}

// RelProperty implements [expr.RelationshipResolver].
func (portBRelResolver) RelProperty(expr.RelSource, string) (expr.Value, bool) { return nil, false }

// portBView returns a view of g pinned at a snapshot begun now and ended when
// tb ends. The paged engine serves its by-id and label reads only through a
// snapshot-bound view (lpg.ReadView.Paged is nil at a nil snapshot), which is
// the view every production read path uses.
func portBView(tb testing.TB, g *lpg.Graph[string, float64]) *lpg.ReadView[string, float64] {
	tb.Helper()
	snap := g.BeginRead()
	tb.Cleanup(func() { g.EndRead(snap) })
	return g.ReadAt(snap)
}

// portBResolve runs fn on a label resolver of e pinned at a snapshot begun now
// and ended on return, for the statsSource stubs that resolve one id per call.
func portBResolve(e *Engine, fn func(*lpgLabelResolver) (uint32, bool)) (uint32, bool) {
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	return fn(&lpgLabelResolver{g: e.g.ReadAt(snap), eng: e})
}
