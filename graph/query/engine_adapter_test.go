package query

// engine_adapter_test.go — the tests' adapter of the retired in-memory Engine
// API (New, Engine.Match, Pattern.Vertex/Out/Cardinality/Collect/NodeIDs)
// over [StoreEngine] (task 3532, D645). The in-memory Engine read the old
// engine's adjacency list, label index and index manager, which the paged
// engine has no counterpart of; the patterns those tests express are now
// answered by the store engine over the paged engine behind every lpg.Graph,
// so the semantic tests (comparators, label intersection, expansion,
// deletion) keep running unchanged. A failure of a step fails the test.

import (
	"context"
	"iter"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// Engine is the test adapter of the retired in-memory engine.
type Engine[N comparable, W any] struct {
	tb testing.TB
	e  *StoreEngine[N, W]
}

// New returns the adapter over g's paged engine. c, the CSR the retired
// engine traversed, is ignored: the store engine traverses the store.
func New[N comparable, W any](tb testing.TB, g *lpg.Graph[N, W], _ *csr.CSR[W]) *Engine[N, W] {
	tb.Helper()
	pg, ok := g.Backend().(*paged.Graph[N, W])
	if !ok {
		tb.Fatalf("query test adapter: backend %T is not the paged engine", g.Backend())
	}
	return &Engine[N, W]{tb: tb, e: NewStore(pg)}
}

// Pattern is the test adapter of a retired Pattern: a StorePattern closed in
// the test's cleanup.
type Pattern[N comparable, W any] struct {
	tb testing.TB
	p  *StorePattern[N, W]
}

// Match opens a pattern at the newest committed state.
func (e *Engine[N, W]) Match() *Pattern[N, W] {
	e.tb.Helper()
	p, err := e.e.Match(context.Background())
	if err != nil {
		e.tb.Fatalf("StoreEngine.Match: %v", err)
	}
	e.tb.Cleanup(p.Close)
	return &Pattern[N, W]{tb: e.tb, p: p}
}

// Vertex is StorePattern.Vertex.
func (p *Pattern[N, W]) Vertex(preds ...Predicate[N, W]) *Pattern[N, W] {
	p.p.Vertex(context.Background(), preds...)
	return p
}

// Out is StorePattern.Out.
func (p *Pattern[N, W]) Out() *Pattern[N, W] {
	p.p.Out(context.Background())
	return p
}

// Cardinality is StorePattern.Cardinality, failing the test on error.
func (p *Pattern[N, W]) Cardinality() uint64 {
	p.tb.Helper()
	n, err := p.p.Cardinality()
	if err != nil {
		p.tb.Fatalf("StorePattern.Cardinality: %v", err)
	}
	return n
}

// Collect is StorePattern.Collect, failing the test on error.
func (p *Pattern[N, W]) Collect() []N {
	p.tb.Helper()
	out, err := p.p.Collect(context.Background())
	if err != nil {
		p.tb.Fatalf("StorePattern.Collect: %v", err)
	}
	return out
}

// NodeIDs is StorePattern.NodeIDs as graph.NodeID values.
func (p *Pattern[N, W]) NodeIDs() iter.Seq[graph.NodeID] {
	return func(yield func(graph.NodeID) bool) {
		for id := range p.p.NodeIDs() {
			if !yield(graph.NodeID(id)) {
				return
			}
		}
	}
}
