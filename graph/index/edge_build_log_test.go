package index

// edge_build_log_test.go — re-audit R2 of rmp #2166: a relationship-index build
// log keeps ONE record per relationship pair, so repeated writes to a pair with
// many parallel edges during a build cost one record, not one per write.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// pairSubscriber records the replayed captures, as a relationship index would.
type pairSubscriber struct{ replayed []any }

func (*pairSubscriber) Kind() string         { return "pair" }
func (*pairSubscriber) Apply(Change)         {}
func (*pairSubscriber) Concerns(Change) bool { return true }
func (p *pairSubscriber) ApplyResolved(_ Change, cur any, _ bool) {
	p.replayed = append(p.replayed, cur)
}

func TestEdgeBuildLog_OneRecordPerPair(t *testing.T) {
	t.Parallel()
	m := NewManager()
	const multiplicity = 10000
	write := 0
	// Each resolution stands in for the capture of a pair with many parallel
	// edges: a slice as large as the pair's multiplicity, tagged with the write.
	l := m.BeginEdgeBuild(func(Change, NodeState) any {
		write++
		return [2]int{write, multiplicity}
	})
	defer m.AbandonBuild(l)
	if !m.Concerns([]Change{{Op: OpSetEdgeProperty, Node: 1, Dst: 2}}) {
		t.Fatal("an edge build in flight must concern relationship changes")
	}
	const writes = 5000
	for i := 0; i < writes; i++ {
		// Both orientations of the pair {1, 2}, the way commits deliver them.
		c := Change{Op: OpSetEdgeProperty, Node: 1, Dst: 2}
		if i%2 == 1 {
			c.Node, c.Dst = 2, 1
		}
		m.ApplyBatchInState([]Change{c}, nil)
		m.FinishApplied(uint64(i + 1))
	}
	// A nil NodeState is resolved too (the resolver answers for a replay that
	// reads the present); the last write to the pair uses a stub state.
	m.ApplyBatchInState([]Change{{Op: OpRemoveEdge, Node: 2, Dst: 1}}, stubState{})
	m.FinishApplied(writes + 1)
	m.ApplyBatchInState([]Change{{Op: OpRemoveEdge, Node: 3, Dst: graph.NodeID(4)}}, stubState{})
	m.FinishApplied(writes + 2)
	m.ApplyBatchInState([]Change{{Op: OpSetNodeProperty, Node: 9}}, stubState{}) // not recorded
	m.FinishApplied(writes + 3)
	if got := l.Len(); got != 2 {
		t.Fatalf("log holds %d records after %d writes to one pair and one to another, want 2", got, writes+1)
	}
	sub := &pairSubscriber{}
	if err := m.FinishBuild(l, func(reg RegisterFunc) error { return reg("x", sub) }); err != nil {
		t.Fatal(err)
	}
	if len(sub.replayed) != 2 {
		t.Fatalf("replayed %d records, want 2", len(sub.replayed))
	}
	if got, ok := sub.replayed[0].([2]int); !ok || got[0] != writes+1 {
		// The first slot belongs to pair {1, 2}; its record is the LATEST write,
		// the one resolved with a stub state (resolution writes+1).
		t.Fatalf("pair {1,2} replayed %v, want the latest resolution %d", sub.replayed[0], writes+1)
	}
}

// stubState is a NodeState answering nothing; the edge resolver ignores it.
type stubState struct{}

func (stubState) NodeValue(graph.NodeID, uint32) (any, bool)         { return nil, false }
func (stubState) NodeValueRetained(graph.NodeID, uint32) (any, bool) { return nil, false }
func (stubState) NodeEligible(graph.NodeID, uint32) bool             { return false }
