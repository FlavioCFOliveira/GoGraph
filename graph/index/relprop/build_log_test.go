package relprop

// build_log_test.go — rmp #3720: an index built through
// index.Manager.BeginEdgeBuild(Index.Capture) keeps a pair's committed change
// when a later change to the same pair does not concern the index.

import (
	"maps"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// pairSnapshot is a committed state: a NodeState that also answers pairs.
type pairSnapshot map[[2]graph.NodeID][]Instance

func (pairSnapshot) NodeValue(graph.NodeID, uint32) (any, bool)         { return nil, false }
func (pairSnapshot) NodeValueRetained(graph.NodeID, uint32) (any, bool) { return nil, false }
func (pairSnapshot) NodeEligible(graph.NodeID, uint32) bool             { return false }
func (p pairSnapshot) RelationshipInstances(s, e graph.NodeID, _ string, fn func(Instance)) {
	for _, in := range p[[2]graph.NodeID{s, e}] {
		fn(in)
	}
}

// TestCapture_NilOnlyWhenNotConcerned pins the BeginEdgeBuild resolver
// contract Capture implements: nil exactly for a change the index ignores,
// non-nil for a concerning change with or without a PairState.
func TestCapture_NilOnlyWhenNotConcerned(t *testing.T) {
	testfw.Begin(t)
	x := New(KindHash, Binding{Type: "R", Property: "x", TypeID: 1, PropertyID: 2})
	for _, tc := range []struct {
		st   index.NodeState
		name string
		c    index.Change
		want bool
	}{
		{name: "concerning-with-state", c: index.Change{Op: index.OpAddEdgeLabel, Label: 1, Node: 1, Dst: 2}, st: pairSnapshot{}, want: true},
		{name: "concerning-without-state", c: index.Change{Op: index.OpAddEdgeLabel, Label: 1, Node: 1, Dst: 2}, want: true},
		{name: "removal-without-state", c: index.Change{Op: index.OpRemoveEdge, Node: 1, Dst: 2}, want: true},
		{name: "other-type-with-state", c: index.Change{Op: index.OpAddEdgeLabel, Label: 3, Node: 1, Dst: 2}, st: pairSnapshot{}},
		{name: "other-property-without-state", c: index.Change{Op: index.OpSetEdgeProperty, Property: 4, Node: 1, Dst: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			if got := x.Capture(tc.c, tc.st) != nil; got != tc.want {
				t.Fatalf("Capture(%+v) non-nil = %v, want %v", tc.c, got, tc.want)
			}
		})
	}
}

// TestEdgeBuild_LaterNonConcerningChangeKeepsEntry builds an R(x) index while
// commits run: commit 1 creates (1)-[:R {x:7}]->(2) (or, in removed-entry,
// deletes x from an R instance the scan indexed), commit 2 creates a parallel
// :S relationship on the reversed pair. The registered index must equal a
// rebuild from the final committed state.
func TestEdgeBuild_LaterNonConcerningChangeKeepsEntry(t *testing.T) {
	testfw.Begin(t)
	const typeR, typeS, propX = 1, 2, 3
	r7 := typed(10, "R", "7")
	rNone := typed(10, "R", nil)
	s := typed(11, "S", nil)
	addR := index.Change{Op: index.OpAddEdgeLabel, Node: 1, Dst: 2, Label: typeR}
	delX := index.Change{Op: index.OpDelEdgeProperty, Node: 1, Dst: 2, Property: propX}
	addS := index.Change{Op: index.OpAddEdgeLabel, Node: 2, Dst: 1, Label: typeS}
	for _, tc := range []struct {
		name      string
		before    pairSnapshot // what the backfill scan reads
		commit1   pairSnapshot
		change1   index.Change
		wantCount int64
		stateless bool
	}{
		{name: "added-entry", before: pairSnapshot{}, commit1: pairSnapshot{{1, 2}: {r7}}, change1: addR, wantCount: 1},
		{name: "removed-entry", before: pairSnapshot{{1, 2}: {r7}}, commit1: pairSnapshot{{1, 2}: {rNone}}, change1: delX, wantCount: 0},
		{name: "added-entry-stateless", before: pairSnapshot{}, commit1: pairSnapshot{{1, 2}: {r7}}, change1: addR, wantCount: 1, stateless: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			commit2 := maps.Clone(tc.commit1)
			commit2[[2]graph.NodeID{2, 1}] = []Instance{s}
			present := commit2 // the live graph after both commits
			x := New(KindHash, Binding{
				Type: "R", Property: "x", TypeID: typeR, PropertyID: propX,
				Project: project, Resolve: present.RelationshipInstances,
			})
			m := index.NewManager()
			l := m.BeginEdgeBuild(x.Capture)
			defer m.AbandonBuild(l)
			for p := range tc.before {
				x.Reconcile(p[0], p[1], tc.before.RelationshipInstances)
			}
			deliver := func(c index.Change, st pairSnapshot) {
				if tc.stateless {
					m.ApplyBatch([]index.Change{c})
					return
				}
				m.ApplyBatchInState([]index.Change{c}, st)
				m.FinishApplied(1)
			}
			deliver(tc.change1, tc.commit1)
			deliver(addS, commit2)
			if err := m.FinishBuild(l, func(reg index.RegisterFunc) error { return reg("r_x", x) }); err != nil {
				t.Fatal(err)
			}
			if got := x.Count(); got != tc.wantCount {
				t.Fatalf("Count() = %d after the build-log replay, want %d", got, tc.wantCount)
			}
			if got := handles(x.SeekString("7", nil)); int64(len(got)) != tc.wantCount {
				t.Fatalf("SeekString(\"7\") = %v, want %d hit(s)", got, tc.wantCount)
			}
		})
	}
}
