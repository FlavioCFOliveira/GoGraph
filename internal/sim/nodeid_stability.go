package sim

// nodeid_stability.go — the DST "NodeID stability" oracle (WAL v2 step 3, rmp
// #3021 A, docs/design-wal-v2.md §9 step 3).
//
// Every commit marker names the exact node ids its transaction created, and
// recovery places each key at that id. So every node that is alive both before a
// crash and after its recovery must have the SAME id on both sides. A node alive
// before the crash and absent after it was not durable — the durability oracle
// owns that question — and is not compared here.

import (
	"context"
	"fmt"
	"sort"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// liveNodeIDs returns key -> id for every keyed node g holds alive now. A
// node without a user key has no identity independent of its id and is not
// compared. A nil graph, or a scan that fails, yields nil: the durability
// oracle owns a store that cannot be read.
func liveNodeIDs(g *paged.Graph[string, float64]) map[string]graph.NodeID {
	if g == nil {
		return nil
	}
	nodes, err := simLiveNodes(context.Background(), g)
	if err != nil {
		return nil
	}
	out := make(map[string]graph.NodeID, len(nodes))
	for _, n := range nodes {
		if n.keyed {
			out[n.key] = graph.NodeID(n.id)
		}
	}
	return out
}

// checkNodeIDStability compares the ids of the nodes alive on both sides of a
// recovery and reports every one that moved. It returns the number compared.
func checkNodeIDStability(tick int64, before map[string]graph.NodeID, after *paged.Graph[string, float64]) (int, []Violation) {
	now := liveNodeIDs(after)
	var moved []string
	compared := 0
	for k, id := range before {
		got, ok := now[k]
		if !ok {
			continue
		}
		compared++
		if got != id {
			moved = append(moved, fmt.Sprintf("%s: %d before the crash, %d after", k, uint64(id), uint64(got)))
		}
	}
	if len(moved) == 0 {
		return compared, nil
	}
	sort.Strings(moved)
	if len(moved) > 4 {
		moved = append(moved[:4], fmt.Sprintf("… %d more", len(moved)-4))
	}
	return compared, []Violation{{
		Kind:    ViolationACIDDurability,
		Tick:    tick,
		Op:      "<crash recovery: NodeID stability>",
		Message: fmt.Sprintf("NodeID stability: %d of %d surviving nodes changed id across recovery: %v", len(moved), compared, moved),
	}}
}
