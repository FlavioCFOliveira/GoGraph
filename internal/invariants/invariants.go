// Package invariants provides hardened assertion helpers for graph
// property-based tests. Each helper takes a *lpg.Graph (or related
// type), checks a structural invariant, and calls t.Errorf (not
// t.Fatalf) so a single test can validate multiple invariants and
// accumulate all failures in one pass.
//
// Failure messages always include a counter-example — an offending
// vertex pair, component ID, or edge — so the caller can reproduce
// the failure from the log without a debugger.
//
// # Concurrency
//
// The helpers may run concurrently with each other on the same graph. Each
// one reads a graph at one committed state per read (the shape helpers pin
// one snapshot per graph); a concurrent mutation makes the asserted state the
// one committed when the read started.
package invariants

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// AssertConnected fails t when the underlying undirected view of g
// has more than one weakly connected component. On failure the
// message states the number of components found. g is read at its newest
// committed state through its CSR projection ([lpgtest.CSR]).
//
// An empty graph (Order = 0) is considered vacuously connected.
func AssertConnected[N comparable, W any](t testing.TB, g *lpg.Graph[N, W]) {
	t.Helper()
	c := lpgtest.CSR(t, g)
	if c.Order() == 0 {
		return
	}
	_, k, err := search.WCC(c)
	if err != nil {
		t.Errorf("invariants.AssertConnected: WCC failed: %v", err)
		return
	}
	if k != 1 {
		t.Errorf("invariants.AssertConnected: graph has %d weakly connected components, want 1", k)
	}
}

// AssertDAG fails t when g contains a directed cycle (i.e. when any
// strongly connected component has size > 1, or a single-node SCC
// carries a self-loop). On failure it prints the first offending SCC
// (up to 5 nodes) as a counter-example. g is read at its newest committed
// state through its CSR projection ([lpgtest.Project]).
func AssertDAG[N comparable, W any](t testing.TB, g *lpg.Graph[N, W]) {
	t.Helper()
	p := lpgtest.Project(t, g)
	c := p.CSR
	key := func(id graph.NodeID) any {
		if n, ok := p.Resolve(id); ok {
			return n
		}
		return id
	}
	for _, scc := range search.TarjanSCC(c) {
		if len(scc) == 1 {
			// A single-node SCC is a DAG violation only if a self-loop
			// exists (u → u).
			id := scc[0]
			for nb := range c.NeighboursByID(id) {
				if nb == id {
					t.Errorf("invariants.AssertDAG: self-loop on node %v (NodeID %d)", key(id), id)
					return
				}
			}
			continue
		}
		// Multi-node SCC — build a human-readable summary.
		labels := make([]string, 0, min(len(scc), 5))
		for _, id := range scc {
			if len(labels) >= 5 {
				labels = append(labels, "…")
				break
			}
			labels = append(labels, fmt.Sprintf("%v", key(id)))
		}
		t.Errorf("invariants.AssertDAG: directed cycle detected; SCC of size %d: [%s]",
			len(scc), strings.Join(labels, ", "))
		return
	}
}

// AssertBipartite fails t when g is not 2-colourable. It performs a
// BFS 2-colouring over the undirected view of g (ignoring edge
// direction and weight), read at g's newest committed state through the
// symmetric CSR projection ([lpgtest.Project], csr.CSR.BuildSymmetric). On
// failure the message identifies the offending edge (u, v) where both
// endpoints received the same colour.
func AssertBipartite[N comparable, W any](t testing.TB, g *lpg.Graph[N, W]) {
	t.Helper()
	p := lpgtest.Project(t, g)
	if p.Len() == 0 {
		return
	}

	const (
		uncoloured uint8 = 0
		colourA    uint8 = 1
		colourB    uint8 = 2
	)

	// The undirected view: storage holds each edge once, in its own direction,
	// so the 2-colouring walks the symmetric projection.
	c := p.CSR.BuildSymmetric()
	colour := make([]uint8, uint64(c.MaxNodeID())+1)

	p.Walk(func(seed graph.NodeID, _ N) bool {
		if colour[seed] != uncoloured {
			return true
		}
		// BFS from this seed.
		colour[seed] = colourA
		queue := []graph.NodeID{seed}
		for len(queue) > 0 {
			u := queue[0]
			queue = queue[1:]
			nextColour := colourB
			if colour[u] == colourB {
				nextColour = colourA
			}
			for vID := range c.NeighboursByID(u) {
				switch colour[vID] {
				case uncoloured:
					colour[vID] = nextColour
					queue = append(queue, vID)
				case colour[u]:
					ku, _ := p.Resolve(u)
					kv, _ := p.Resolve(vID)
					t.Errorf("invariants.AssertBipartite: odd cycle; edge (%v → %v) has same colour", ku, kv)
					return false
				}
			}
		}
		return true
	})
}

// AssertDistanceBound fails t when any BFS hop-distance exceeds the
// corresponding Dijkstra weighted distance. This verifies the
// well-known property: on a graph with unit or positive weights,
// BFS hop-count ≤ weighted shortest-path distance.
//
// bfsDepths is a map from NodeID to BFS depth produced by a call to
// [BuildBFSDepths]. dijkstra is the [search.Distances] result returned
// by [search.Dijkstra] from the same source node.
func AssertDistanceBound[W search.Weight](
	t testing.TB,
	bfsDepths map[graph.NodeID]int,
	dijkstra *search.Distances[W],
) {
	t.Helper()
	for nodeID, depth := range bfsDepths {
		djDist, reachable := dijkstra.Distance(nodeID)
		if !reachable {
			t.Errorf("invariants.AssertDistanceBound: node %d reachable by BFS (depth %d) but not by Dijkstra",
				nodeID, depth)
			continue
		}
		if toFloat64(djDist) < float64(depth) {
			t.Errorf("invariants.AssertDistanceBound: node %d: BFS depth %d > Dijkstra distance %v",
				nodeID, depth, djDist)
		}
	}
}

// toFloat64 converts a Weight to float64 for distance comparison.
// Integer depths in property-based tests fit safely in float64
// (< 2^53 nodes).
func toFloat64[W search.Weight](v W) float64 {
	switch x := any(v).(type) {
	case int:
		return float64(x)
	case int8:
		return float64(x)
	case int16:
		return float64(x)
	case int32:
		return float64(x)
	case int64:
		return float64(x)
	case uint:
		return float64(x)
	case uint8:
		return float64(x)
	case uint16:
		return float64(x)
	case uint32:
		return float64(x)
	case uint64:
		return float64(x)
	case float32:
		return float64(x)
	case float64:
		return x
	default:
		return 0
	}
}

// AssertShapeEqual fails t when graphs a and b do not have the same
// Order (vertex count), Size (edge count), or edge set. On failure
// the message identifies the first discrepancy found. Edge weights
// are intentionally ignored; only topology is compared. Each graph is read at
// its newest committed state through one [graph.View]; nodes are matched by
// user key.
//
// For multigraphs, per-(u,v) edge counts are compared so that
// differing multiplicities (e.g. u→v×2 vs u→v×1) are detected even
// when Order and Size are equal.
func AssertShapeEqual[N comparable, W any](t testing.TB, a, b *lpg.Graph[N, W]) {
	t.Helper()
	ctx := context.Background()
	va, err := a.View(ctx)
	if err != nil {
		t.Errorf("invariants.AssertShapeEqual: view of a: %v", err)
		return
	}
	defer va.Close()
	vb, err := b.View(ctx)
	if err != nil {
		t.Errorf("invariants.AssertShapeEqual: view of b: %v", err)
		return
	}
	defer vb.Close()
	if msg := shapeDiff(ctx, va, vb, "a", "b"); msg != "" {
		t.Errorf("invariants.AssertShapeEqual: %s", msg)
	}
}

// AssertViewShapeEqual fails t when the graph view v — typically a pinned
// snapshot of a store-backed graph (graph.GraphV2.View) — does not have the
// same Order, Size, node keys and per-(u,v) edge multiplicities as the oracle
// graph a, read at its newest committed state. Edge weights are ignored, as
// in [AssertShapeEqual]. A read error of v (v.Err) is a failure. v is read at
// ctx; it is not closed.
func AssertViewShapeEqual[N comparable, W any](ctx context.Context, t testing.TB, a *lpg.Graph[N, W], v graph.View[N, W]) {
	t.Helper()
	va, err := a.View(ctx)
	if err != nil {
		t.Errorf("invariants.AssertViewShapeEqual: view of the graph: %v", err)
		return
	}
	defer va.Close()
	if msg := shapeDiff(ctx, va, v, "graph", "view"); msg != "" {
		t.Errorf("invariants.AssertViewShapeEqual: %s", msg)
	}
}

// shapeDiff compares the topology of views a and b, named na and nb in the
// message, and returns the first discrepancy, or "" when they agree.
func shapeDiff[N comparable, W any](ctx context.Context, a, b graph.View[N, W], na, nb string) string {
	oa, err := a.Order(ctx)
	if err != nil {
		return fmt.Sprintf("%s Order: %v", na, err)
	}
	ob, err := b.Order(ctx)
	if err != nil {
		return fmt.Sprintf("%s Order: %v", nb, err)
	}
	if oa != ob {
		return fmt.Sprintf("Order mismatch: %s=%d %s=%d", na, oa, nb, ob)
	}
	sa, err := a.Size(ctx)
	if err != nil {
		return fmt.Sprintf("%s Size: %v", na, err)
	}
	sb, err := b.Size(ctx)
	if err != nil {
		return fmt.Sprintf("%s Size: %v", nb, err)
	}
	if sa != sb {
		return fmt.Sprintf("Size mismatch: %s=%d %s=%d", na, sa, nb, sb)
	}
	inB := make(map[N]struct{}, ob)
	for _, n := range b.Nodes(ctx) {
		inB[n] = struct{}{}
	}
	if err := b.Err(); err != nil {
		return fmt.Sprintf("%s nodes: %v", nb, err)
	}
	counts := func(v graph.View[N, W], n N) map[N]int {
		c := map[N]int{}
		for dst := range v.Neighbours(ctx, n) {
			c[dst]++
		}
		return c
	}
	msg := ""
	for _, n := range a.Nodes(ctx) {
		if _, ok := inB[n]; !ok {
			msg = fmt.Sprintf("node %v present in %s but missing from %s", n, na, nb)
			break
		}
		ca, cb := counts(a, n), counts(b, n)
		if err := errors.Join(a.Err(), b.Err()); err != nil {
			return fmt.Sprintf("neighbours of %v: %v", n, err)
		}
		for dst, c := range ca {
			if cb[dst] != c {
				msg = fmt.Sprintf("edge (%v → %v): count in %s=%d, count in %s=%d", n, dst, na, c, nb, cb[dst])
				break
			}
		}
		if msg != "" {
			break
		}
		for dst, c := range cb {
			if ca[dst] == 0 {
				msg = fmt.Sprintf("edge (%v → %v) ×%d present in %s but missing from %s", n, dst, c, nb, na)
				break
			}
		}
		if msg != "" {
			break
		}
	}
	if err := a.Err(); err != nil && msg == "" {
		return fmt.Sprintf("%s nodes: %v", na, err)
	}
	return msg
}

// BuildBFSDepths runs BFS from src on c and returns a map from
// NodeID to BFS depth (number of hops). This is a convenience helper
// for preparing the bfsDepths argument of [AssertDistanceBound].
func BuildBFSDepths[W any](ctx context.Context, c *csr.CSR[W], src graph.NodeID) (map[graph.NodeID]int, error) {
	depths := make(map[graph.NodeID]int)
	if err := search.BFSCtx(ctx, c, src, func(node graph.NodeID, depth int) bool {
		depths[node] = depth
		return true
	}); err != nil {
		return nil, err
	}
	return depths, nil
}
