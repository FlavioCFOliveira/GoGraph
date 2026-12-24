package randgen

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// canonGraph renders g as text that is equal for equal graphs: %#v prints
// every value, NaN included, and GraphData holds no pointer.
func canonGraph(g *GraphData) string { return fmt.Sprintf("%#v", *g) }

// canonWorkload renders txs as text that is equal for equal workloads,
// dereferencing the DDL pointers %#v would print as addresses.
func canonWorkload(txs []Tx) string {
	var b strings.Builder
	for _, tx := range txs {
		fmt.Fprintf(&b, "%#v %v\n", tx.Ops, tx.Rollback)
		if d := tx.DDL; d != nil {
			if d.Index != nil {
				fmt.Fprintf(&b, "index %#v", *d.Index)
			}
			if d.Constraint != nil {
				fmt.Fprintf(&b, "constraint %#v", *d.Constraint)
			}
			fmt.Fprintf(&b, " %v\n", d.ExpectError)
		}
	}
	return b.String()
}

// TestDeterminism checks that the same generator state yields identical
// output for 1000 graphs and 1000 workloads, and that a different seed yields
// different output (so the comparison is not vacuous).
func TestDeterminism(t *testing.T) {
	env := testfw.Begin(t)
	seed1, seed2 := env.Rand().Uint64(), env.Rand().Uint64()
	gen := func(s1, s2 uint64) (graphs, workloads []string) {
		r := rand.New(rand.NewPCG(s1, s2)) //nolint:gosec // G404: a seeded, reproducible generator is the point; nothing here is a secret
		for range 1000 {
			spec := GraphSpec{
				Nodes: r.IntN(25), AvgDegree: r.Float64() * 3, SelfLoopProb: 0.1, ParallelProb: 0.1,
				HubSkew: r.Float64(), DuplicateValueProb: 0.3, MaxValueBytes: 24,
			}
			graphs = append(graphs, canonGraph(Graph(r, spec)))
		}
		for range 1000 {
			spec := WorkloadSpec{Txs: r.IntN(12), RollbackProb: 0.2, DDLProb: 0.1, MaxValueBytes: 24}
			workloads = append(workloads, canonWorkload(Workload(r, spec)))
		}
		return graphs, workloads
	}
	g1, w1 := gen(seed1, seed2)
	g2, w2 := gen(seed1, seed2)
	for i := range g1 {
		if g1[i] != g2[i] {
			t.Fatalf("graph %d differs between two runs with the same seed", i)
		}
		if w1[i] != w2[i] {
			t.Fatalf("workload %d differs between two runs with the same seed", i)
		}
	}
	g3, w3 := gen(seed1^1, seed2)
	same := 0
	for i := range g1 {
		if g1[i] == g3[i] && w1[i] == w3[i] {
			same++
		}
	}
	if same == len(g1) {
		t.Fatal("a different seed produced identical output: the comparison is vacuous")
	}
}
