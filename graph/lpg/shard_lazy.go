package lpg

import "github.com/FlavioCFOliveira/GoGraph/graph"

// shard_lazy.go — structures an empty graph no longer allocates up front
// (rmp #3168).
//
// [New]'s fixed cost was paid by every graph, however small, and most of it
// was capacity a small graph never touches. Each structure here is allocated
// by its first user instead:
//
//   - the node label and node property shard maps, exactly as their delta maps
//     (d) already were: a nil map reads as empty, so only the writers allocate,
//     under the shard's write lock, which every reader of the field also takes;
//   - the commit-apply shard table, used only by a commit that registered a
//     [CommitApplier];
//   - the edge instance and handle side stores, through one atomic pointer.

// setBag stores bag for id, allocating the shard's map on its first write. The
// caller holds sh.mu for writing.
func (sh *nodeLabelShard) setBag(id graph.NodeID, bag labelBag) {
	if sh.m == nil {
		sh.m = make(map[graph.NodeID]labelBag)
	}
	sh.m[id] = bag
}

// setBag stores bag for id, allocating the shard's map on its first write. The
// caller holds s.mu for writing.
func (s *nodePropShard) setBag(id graph.NodeID, bag propBag) {
	if s.m == nil {
		s.m = make(map[graph.NodeID]propBag)
	}
	s.m[id] = bag
}

// commitApplyTable returns the commit-apply shard table, allocating it on the
// first commit that needs a shard. Two racing first commits agree on the table
// published first; the loser's is garbage and was never locked.
func (g *Graph[N, W]) commitApplyTable() *[commitApplyShards]commitApplyShard {
	if t := g.commitApply.Load(); t != nil {
		return t
	}
	fresh := new([commitApplyShards]commitApplyShard)
	if g.commitApply.CompareAndSwap(nil, fresh) {
		return fresh
	}
	return g.commitApply.Load()
}

// edgeInstanceStores holds the per-CREATE-instance and per-handle edge side
// stores, allocated together on first use ([Graph.edgeInstStores]).
type edgeInstanceStores struct {
	labels  [propMapShards]edgeInstanceLabelShard
	props   [propMapShards]edgeInstancePropShard
	handles [propMapShards]edgeHandleLabelShard
}

// edgeInstStores returns the edge instance stores, allocating them on first
// use. Every reader and writer of a shard reaches it through here, so a nil
// pointer means no shard has ever been touched; the reclamation sweeps, which
// only visit shards, skip the stores while it is nil.
func (g *Graph[N, W]) edgeInstStores() *edgeInstanceStores {
	if s := g.edgeInst.Load(); s != nil {
		return s
	}
	fresh := new(edgeInstanceStores)
	if g.edgeInst.CompareAndSwap(nil, fresh) {
		return fresh
	}
	return g.edgeInst.Load()
}
