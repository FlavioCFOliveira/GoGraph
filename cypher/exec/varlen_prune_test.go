package exec

// varlen_prune_test.go — rmp #2164: the endpoint-pruning traversal returns, for
// every source, exactly the SET of destinations the path enumeration returns.
//
// The enumeration is the oracle: it implements the openCypher trail semantics
// (no relationship repeated within a path), and the pruning traversal is a node
// search whose exactness rests on the argument in varlen_prune.go. The
// differential covers every case that argument distinguishes — directed and
// undirected, minimum 0 and 1, the source reached again through a self-loop,
// through parallel relationships and through longer cycles, a relationship-type
// filter — over the shared fixture shapes and a batch of dense random
// multigraphs, where cycles through the source of every length occur.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// pruneEndpointKeys runs a VarLengthExpand from one source row and returns the
// set of emitted destination values (printed with their type, so a NodeValue
// and an IntegerValue for the same id stay distinct, as they are to DISTINCT),
// together with the rows' path column values.
func pruneEndpointKeys(t *testing.T, src AdjacencySource, cfg *VarLengthConfig, srcVal expr.Value) (keys []string, paths []expr.Value) {
	t.Helper()
	op := NewVarLengthExpand(&memoRowsInput{rows: []Row{{srcVal}}}, src, cfg)
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	seen := map[string]bool{}
	for _, r := range drainCopy(t, op) {
		k := fmt.Sprintf("%T:%v", r[2], r[2])
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
		paths = append(paths, r[1])
	}
	slices.Sort(keys)
	return keys, paths
}

func pruneTestGraphs(t *testing.T) []struct {
	name string
	g    biTestGraph
} {
	cases := biGraphCases(t)
	cases = append(cases, []struct {
		name string
		g    biTestGraph
	}{
		// A single arc: undirected it is a walk a-b-a of length 2 but no trail,
		// the case that forbids a plain node search for the source itself.
		{"single arc", biTestGraph{2, [][2]int{{0, 1}}}},
		{"two parallel arcs", biTestGraph{2, [][2]int{{0, 1}, {0, 1}}}},
		{"antiparallel pair", biTestGraph{2, [][2]int{{0, 1}, {1, 0}}}},
		{"triangle", biTestGraph{3, [][2]int{{0, 1}, {1, 2}, {2, 0}}}},
		{"square with tail", biTestGraph{6, [][2]int{{0, 1}, {1, 2}, {2, 3}, {3, 0}, {0, 4}, {4, 5}}}},
		{"lollipop", biTestGraph{5, [][2]int{{0, 1}, {1, 2}, {2, 3}, {3, 4}, {4, 2}}}},
	}...)
	for _, seed := range []uint64{21, 22, 23, 24, 25, 26, 27, 28} {
		rng := rand.New(rand.NewPCG(seed, seed^0x9e37)) //nolint:gosec // G404: reproducible fixture, a CSPRNG would destroy that.
		n := 5 + int(rng.Uint64()%5)
		m := 2*n + int(rng.Uint64()%uint64(n))
		edges := make([][2]int, 0, m)
		for k := 0; k < m; k++ {
			edges = append(edges, [2]int{int(rng.Uint64() % uint64(n)), int(rng.Uint64() % uint64(n))})
		}
		cases = append(cases, struct {
			name string
			g    biTestGraph
		}{fmt.Sprintf("dense random seed%d (n=%d,m=%d)", seed, n, m), biTestGraph{n, edges}})
	}
	return cases
}

func TestVarLengthPrune_EndpointSetEqualsPathEnumeration(t *testing.T) {
	t.Parallel()
	windows := [][2]int{{0, 0}, {0, 1}, {0, 2}, {0, 4}, {1, 1}, {1, 2}, {1, 3}, {1, 4}, {1, 6}}
	checked := 0
	for _, gc := range pruneTestGraphs(t) {
		fwd, rev := gc.g.csrPair()
		// The typed arm admits every other forward position, so the filter
		// decides on both the forward and the reverse side.
		typed := map[uint64]string{}
		for pos := 0; pos < len(fwd.edges); pos += 2 {
			typed[uint64(pos)] = "K"
		}
		for _, filter := range []map[uint64]string{nil, typed} {
			edgeType := ""
			if filter != nil {
				edgeType = "K"
			}
			src := StaticAdjacency(fwd, rev, filter)
			for _, dir := range []Direction{DirOut, DirIn, DirBoth} {
				for _, w := range windows {
					for s := 0; s < gc.g.n; s++ {
						cfg := VarLengthConfig{Direction: dir, EdgeType: edgeType, MinHops: w[0], MaxHops: w[1]}
						want, _ := pruneEndpointKeys(t, src, &cfg, expr.IntegerValue(int64(s)))
						cfg.PruneToEndpoints = true
						got, paths := pruneEndpointKeys(t, src, &cfg, expr.IntegerValue(int64(s)))
						if !slices.Equal(got, want) {
							t.Fatalf("%s typed=%v dir=%v *%d..%d from %d: pruned endpoints %v, enumerated %v",
								gc.name, filter != nil, dir, w[0], w[1], s, got, want)
						}
						for _, p := range paths {
							if p != expr.Null {
								t.Fatalf("%s: a pruned row carried path %v; the pruned traversal materialises none", gc.name, p)
							}
						}
						checked++
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no case was checked")
	}
}

// TestVarLengthPrune_ZeroHopKeepsTheSourceValueShape pins the one place the
// pruned rows must copy the enumeration's value SHAPE, not just its id: the
// zero-length path emits the source column as the row carries it (a NodeValue
// after a WITH), while a cycle back to the source emits an IntegerValue.
func TestVarLengthPrune_ZeroHopKeepsTheSourceValueShape(t *testing.T) {
	t.Parallel()
	g := biTestGraph{2, [][2]int{{0, 1}, {1, 0}}}
	fwd, rev := g.csrPair()
	src := StaticAdjacency(fwd, rev, nil)
	for _, w := range [][2]int{{0, 0}, {0, 2}, {1, 2}} {
		cfg := VarLengthConfig{Direction: DirOut, MinHops: w[0], MaxHops: w[1]}
		want, _ := pruneEndpointKeys(t, src, &cfg, expr.NodeValue{ID: 0})
		cfg.PruneToEndpoints = true
		got, _ := pruneEndpointKeys(t, src, &cfg, expr.NodeValue{ID: 0})
		if !slices.Equal(got, want) {
			t.Fatalf("*%d..%d: pruned %v, enumerated %v", w[0], w[1], got, want)
		}
	}
}

// TestVarLengthPrune_DeclinesWhereItIsNotExact pins the operator's own guard:
// a minimum above 1 or a relationship excluded by the row keeps enumeration.
func TestVarLengthPrune_DeclinesWhereItIsNotExact(t *testing.T) {
	t.Parallel()
	g := biTestGraph{2, [][2]int{{0, 1}}}
	fwd, rev := g.csrPair()
	for _, cfg := range []VarLengthConfig{
		{Direction: DirBoth, MinHops: 2, MaxHops: 2, PruneToEndpoints: true},
		{Direction: DirOut, MinHops: 1, MaxHops: 2, ExcludedRelCols: []int{0}, PruneToEndpoints: true},
	} {
		if op := NewVarLengthExpand(&memoRowsInput{}, StaticAdjacency(fwd, rev, nil), &cfg); op.prune {
			t.Fatalf("config %+v enabled pruning; the node search is not exact there", cfg)
		}
	}
}

// TestVarLengthPrune_ReadsFewerSlotsThanPaths is the cost claim at exec level:
// on a complete binary out-tree of depth d the enumeration reads every slot of
// every path prefix while the pruned search reads each node's run once; here
// the two coincide (a tree has one path per node), so a DAG with converging
// paths is used instead, where paths outnumber nodes exponentially.
func TestVarLengthPrune_ReadsFewerSlotsThanPaths(t *testing.T) {
	t.Parallel()
	// A ladder of k rungs: every rung i has two nodes, each linked to both nodes
	// of rung i+1, so the number of paths of length k is 2^k from one source
	// while the reachable node count is 2k.
	const k = 10
	var edges [][2]int
	for i := 0; i < k; i++ {
		for a := 0; a < 2; a++ {
			for b := 0; b < 2; b++ {
				edges = append(edges, [2]int{2*i + a, 2*(i+1) + b})
			}
		}
	}
	g := biTestGraph{2*k + 2, edges}
	fwd, rev := g.csrPair()
	src := StaticAdjacency(fwd, rev, nil)
	slots := func(prune bool) int64 {
		op := NewVarLengthExpand(&memoRowsInput{rows: []Row{{expr.IntegerValue(0)}}}, src, &VarLengthConfig{
			Direction: DirOut, MinHops: 1, MaxHops: k, PruneToEndpoints: prune,
		})
		if err := op.Init(context.Background()); err != nil {
			t.Fatalf("Init: %v", err)
		}
		drainCopy(t, op)
		return op.storageAccesses()
	}
	enumerated, pruned := slots(false), slots(true)
	if pruned > int64(len(edges)) {
		t.Fatalf("pruned traversal read %d slots, more than the %d the graph holds", pruned, len(edges))
	}
	if enumerated < 1<<k {
		t.Fatalf("enumeration read %d slots; the fixture should force at least 2^%d", enumerated, k)
	}
}
