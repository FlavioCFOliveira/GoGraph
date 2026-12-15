package search_test

// source_parity_property_test.go — property-based cursor-versus-CSR parity
// (sprint 382 task 3485): random directed multigraphs with self-loops,
// parallel and deleted relationships, several types and either D18 weight
// path, drawn by pgregory.net/rapid and loaded into a paged store.

import (
	"context"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"

	"github.com/FlavioCFOliveira/GoGraph/search"
)

// TestSourceParityProperty proves, for every drawn graph, weight mode, type
// filter and pair of nodes: the CursorSource yields the model's arcs in
// kernel order; storecsr.Build reproduces the model's CSR; and every class-A
// entry point over the cursor equals its CSR entry point over the
// kernel-order CSR exactly and over the CSR-order CSR order-independently.
func TestSourceParityProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(1, 24).Draw(rt, "n")
		edges := rapid.SliceOfN(rapid.Custom(func(rt *rapid.T) [2]int {
			return [2]int{rapid.IntRange(0, n-1).Draw(rt, "src"), rapid.IntRange(0, n-1).Draw(rt, "dst")}
		}), 0, 4*n).Draw(rt, "edges")
		minW := rapid.Int64Range(0, 3).Draw(rt, "minW")
		spec := paritySpec{
			name:     "drawn",
			n:        n,
			edges:    edges,
			seed:     rapid.Uint64().Draw(rt, "seed"),
			types:    rapid.IntRange(1, 3).Draw(rt, "types"),
			loops:    rapid.IntRange(0, 4).Draw(rt, "loops"),
			parallel: rapid.IntRange(0, 4).Draw(rt, "parallel"),
			deletes:  rapid.IntRange(0, 5).Draw(rt, "deletes"),
			minW:     minW,
			maxW:     minW + rapid.Int64Range(0, 6).Draw(rt, "spanW"),
		}
		wm := weightModes[rapid.IntRange(0, len(weightModes)-1).Draw(rt, "weightMode")]
		weighted := rapid.Bool().Draw(rt, "weighted")
		f := newParityFixture(rt, &spec, wm)
		var types []uint32
		if rapid.Bool().Draw(rt, "filtered") {
			types = f.types([]int{rapid.IntRange(0, spec.types-1).Draw(rt, "type")})
		}
		src := f.nodes[rapid.IntRange(0, len(f.nodes)-1).Draw(rt, "srcNode")]
		dst := f.nodes[rapid.IntRange(0, len(f.nodes)-1).Draw(rt, "dstNode")]

		checkArcs(rt, f, weighted, types)

		acct := parityAccount(rt, 0)
		proj, err := storecsr.Build(context.Background(), f.storeSource(weighted), storecsr.Filter{Types: types}, acct)
		if err != nil {
			rt.Fatalf("Build: %v", err)
		}
		canon := f.canonicalCSR(rt, weighted, types)
		defer canon.Release()
		assertSameCSR(rt, proj, canon)
		proj.Release()

		kc, krev := f.kernelCSR(weighted, types)
		checkClassA(rt, f.cursorSource(rt, weighted, types), kc, krev, canon, []graph.NodeID{src, dst}, f.nodes)
		checkClassA(rt, search.NewCSRSource(kc, krev), kc, krev, canon, []graph.NodeID{src, dst}, f.nodes)
	})
}
