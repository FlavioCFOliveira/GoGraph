package exec

// varlen_prune.go — the endpoint-pruning traversal of [VarLengthExpand]
// (rmp #2164).
//
// # What it is for
//
// `MATCH (a)-[*1..3]->(b) RETURN DISTINCT b` needs the SET of nodes b that end
// a qualifying path from a, not the paths. Enumerating paths and deduplicating
// afterwards costs the number of PATHS, which grows combinatorially with the
// depth and the branching factor; the set itself costs the number of reachable
// NODES. Neo4j plans a PruningVarLengthExpand for the same shape. This file is
// the operator half; the planner half (cypher/vle_prune_plan.go) proves that the
// consumer observes neither the path, nor the relationship list, nor how many
// rows share a destination, and only then sets
// [VarLengthConfig.PruneToEndpoints].
//
// # Why a node BFS returns exactly the openCypher endpoint set
//
// openCypher matches a variable-length pattern against TRAILS — walks that
// repeat no relationship — whose length lies in [min, max]. The pruned
// traversal is a breadth-first search over nodes, i.e. over WALKS, so it is
// exact only where the trail endpoint set and the walk endpoint set coincide.
// It is applied only for min <= 1, where they do:
//
//   - b != a. A shortest walk from a to b repeats no node, hence no
//     relationship: it is a trail, and its length dist(a,b) is the least length
//     of any walk, so b ends a trail of length in [1, max] if and only if
//     1 <= dist(a,b) <= max. BFS to depth max finds exactly these b. This holds
//     for directed and undirected traversal alike.
//   - b == a with min == 0. The zero-length path qualifies; no search is needed.
//   - b == a with min == 1, directed (DirOut, DirIn). A trail from a back to a
//     of length L exists if and only if a closed walk of length <= L exists:
//     cutting the closed walk at its first return to a and removing every
//     sub-cycle between repeated inner nodes leaves a simple cycle through a
//     that is no longer and repeats no relationship. So a qualifies if and only
//     if some arc u->a has dist(a,u) + 1 <= max (u == a for a self-loop), and
//     the BFS sees every such arc while scanning the nodes at depth < max.
//   - b == a with min == 1, undirected (DirBoth). Here a walk may cross one
//     relationship back and forth, so the walk argument fails and a needs a
//     genuine cycle through it of length <= max. Every node v != a found by the
//     BFS records its tree relationship and its BRANCH — the relationship by
//     which its tree path leaves a. A non-tree relationship {u,v} whose
//     endpoints lie in different branches (a itself counting as a branch of its
//     own) closes a simple cycle through a of length d(u) + d(v) + 1: the two
//     tree paths meet only at a. Conversely, walk any simple cycle through a:
//     its first and last relationships either leave a by two different tree
//     relationships or one of them is itself a non-tree relationship at a, so
//     the branch labels along the cycle change somewhere, and they can change
//     only across a non-tree relationship {x,y}, for which d(x) + d(y) + 1 is
//     at most the cycle's length. So the least such sum is the length of the
//     shortest cycle through a, and a qualifies if and only if it is <= max. A
//     self-loop at a is a cycle of length 1, and two parallel relationships
//     between a and v a cycle of length 2, and both fall out of the same rule.
//     Only relationships between nodes at depth < max can matter (d(u) + d(v) +
//     1 <= max forces both below max), and the BFS scans each of those from both
//     ends, so it sees each candidate after both ends have been labelled.
//
// For min >= 2 the sets differ (a single arc a->b is a walk of length 3 from a
// to b on an undirected traversal but no trail of length 3), so the operator
// enumerates paths there, as it does when the row carries relationships the
// pattern must not reuse (ExcludedRelCols).
//
// # What stays identical
//
// Each slot is admitted by exactly the rules the path enumeration applies —
// direction, relationship type, the reverse-to-forward alias and the skipped
// reverse self-loop of an undirected traversal — and relationship identity is
// the same emitted id the uniqueness bitset keys on. The per-row and aggregate
// traversal budgets are charged one per slot read, as there; the pruned
// traversal reads far fewer slots, so a query the enumeration rejected with
// [ErrVarLenCapExceeded] may now complete, never the reverse. The emission ORDER
// differs from the enumeration's, which is why the planner also proves that no
// operator above observes order.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// vlePruneMark is one discovered node's BFS label.
type vlePruneMark struct {
	depth  int    // BFS distance from the source
	tree   uint64 // emitted id of the relationship that discovered the node
	branch uint64 // emitted id of the source's relationship that the tree path starts with
}

// vlePruneSlot is one admitted adjacency slot: the far node and the emitted id
// of the relationship.
type vlePruneSlot struct {
	dst  uint64
	edge uint64
}

// vlePrune is [VarLengthExpand]'s reusable state for the pruning traversal.
type vlePrune struct {
	seen     map[uint64]vlePruneMark
	frontier []uint64
	next     []uint64
	slots    []vlePruneSlot
	out      []expr.Value // destinations of the current source, in emission order
	idx      int          // next element of out to emit
}

// reset forgets the current source's pending destinations.
func (p *vlePrune) reset() {
	p.out = p.out[:0]
	p.idx = 0
}

// pruneSource computes the destinations of the source srcID into op.pr.out.
// srcVal is the source column's value as the input row carries it: the
// zero-length path emits it unchanged, exactly as [VarLengthExpand.buildRow]
// does, while a cycle back to the source emits the IntegerValue the enumeration
// emits for a path's last hop.
func (op *VarLengthExpand) pruneSource(srcID uint64, srcVal expr.Value) error {
	if op.pr == nil {
		op.pr = &vlePrune{seen: make(map[uint64]vlePruneMark)}
	}
	p := op.pr
	p.reset()
	op.edgesVisited = 0
	if op.minHops == 0 {
		p.out = append(p.out, srcVal)
	}
	if op.maxHops <= 0 {
		return nil
	}
	clear(p.seen)
	p.seen[srcID] = vlePruneMark{}
	p.frontier = append(p.frontier[:0], srcID)
	undirected := op.dir == DirBoth
	cycle := false
	for depth := 0; depth < op.maxHops && len(p.frontier) > 0; depth++ {
		p.next = p.next[:0]
		for _, u := range p.frontier {
			if err := op.ctx.Err(); err != nil {
				return err
			}
			if err := op.pruneSlots(u); err != nil {
				return err
			}
			um := p.seen[u]
			for _, sl := range p.slots {
				v := sl.dst
				if v == srcID {
					// An arc back to the source closes a cycle of length depth+1,
					// which is <= maxHops. Undirected, it must not be u's own tree
					// relationship crossed back (u == src is a self-loop).
					if !undirected || u == srcID || sl.edge != um.tree {
						cycle = true
					}
					continue
				}
				vm, seen := p.seen[v]
				if !seen {
					branch := um.branch
					if u == srcID {
						branch = sl.edge
					}
					p.seen[v] = vlePruneMark{depth: depth + 1, tree: sl.edge, branch: branch}
					p.next = append(p.next, v)
					p.out = append(p.out, expr.IntegerValue(int64(v)))
					continue
				}
				// A cross-branch non-tree relationship closes a cycle through the
				// source of length depth + vm.depth + 1, which must be <= maxHops.
				if undirected && !cycle && sl.edge != vm.tree &&
					(u == srcID || (sl.edge != um.tree && vm.branch != um.branch)) &&
					depth+vm.depth < op.maxHops {
					cycle = true
				}
			}
		}
		p.frontier, p.next = p.next, p.frontier
	}
	if cycle {
		p.out = append(p.out, expr.IntegerValue(int64(srcID)))
	}
	return nil
}

// pruneSlots fills op.pr.slots with the admitted slots of uid's adjacency in
// the operator's direction, charging the traversal budgets one per slot read.
// The admission rules are [VarLengthExpand.enqueueEdges]' and
// [VarLengthExpand.enqueueLiveEdges]', minus relationship uniqueness, which the
// pruned traversal replaces with its BFS labels.
func (op *VarLengthExpand) pruneSlots(uid uint64) error {
	p := op.pr
	p.slots = p.slots[:0]
	if op.dir != DirIn {
		served := false
		if op.live != nil && op.live.src != nil {
			if run, ok := op.liveRun(graph.NodeID(uid)); ok {
				served = true
				if err := op.pruneLiveSlots(run); err != nil {
					return err
				}
			}
		}
		if !served {
			if err := op.pruneCSRSlots(uid, true); err != nil {
				return err
			}
		}
	}
	if op.dir != DirOut && op.revVerts != nil {
		return op.pruneCSRSlots(uid, false)
	}
	return nil
}

// pruneLiveSlots is the live-run half of [VarLengthExpand.pruneSlots].
func (op *VarLengthExpand) pruneLiveSlots(run *vleLiveRun) error {
	typed := op.edgeType != ""
	if typed {
		op.live.col.fwdCodes, op.live.col.fwdExtra = run.codes, run.extra
	}
	for i, d := range run.dsts {
		if err := op.chargeSlot(); err != nil {
			return err
		}
		if typed && !op.admit.Fwd(uint64(i)) {
			continue
		}
		op.pr.slots = append(op.pr.slots, vlePruneSlot{dst: uint64(d), edge: run.ids[i]})
	}
	return nil
}

// pruneCSRSlots is the whole-graph half of [VarLengthExpand.pruneSlots] for one
// direction.
func (op *VarLengthExpand) pruneCSRSlots(uid uint64, isFwd bool) error {
	verts, edges, base := op.fwdVerts, op.fwdEdges, uint64(0)
	if !isFwd {
		verts, edges, base = op.revVerts, op.revEdges, uint64(len(op.fwdEdges))
	}
	if uid+1 >= uint64(len(verts)) {
		return nil
	}
	for pos, end := verts[uid], verts[uid+1]; pos < end; pos++ {
		if err := op.chargeSlot(); err != nil {
			return err
		}
		absPos := base + pos
		dst := uint64(edges[pos])
		if !isFwd && op.dir == DirBoth && dst == uid {
			continue // the forward pass already produced this self-loop
		}
		fwdAbsPos := absPos
		if !isFwd && op.revToFwd != nil && pos < uint64(len(op.revToFwd)) {
			if mapped := op.revToFwd[pos]; mapped != unresolvedFwdPos {
				fwdAbsPos = mapped
			}
		}
		if op.edgeType != "" {
			if isFwd && !op.admit.Fwd(absPos) {
				continue
			}
			if !isFwd && fwdAbsPos != absPos && !op.admit.Fwd(fwdAbsPos) {
				continue
			}
		}
		op.pr.slots = append(op.pr.slots, vlePruneSlot{dst: dst, edge: op.emittedEdgeID(fwdAbsPos)})
	}
	return nil
}

// chargeSlot charges one slot read against the per-row and aggregate traversal
// budgets, as [VarLengthExpand.enqueueEdges] does.
func (op *VarLengthExpand) chargeSlot() error {
	op.edgesVisited++
	op.totalEdgesVisited++
	if op.edgesVisited > op.maxEdgesTraversed || op.totalEdgesVisited > op.maxTotalEdgesTraversed {
		return ErrVarLenCapExceeded
	}
	return nil
}

// buildPrunedRow writes (inputRow... || Null || dst) into out. The path column
// is Null because the pruned traversal does not materialise paths; the planner
// admits it only where nothing reads that column.
func (op *VarLengthExpand) buildPrunedRow(out *Row, inputRow Row, dst expr.Value) {
	need := len(inputRow) + 2
	if cap(op.outBuf) < need {
		op.outBuf = make([]expr.Value, need)
	}
	op.outBuf = op.outBuf[:need]
	copy(op.outBuf, inputRow)
	op.outBuf[len(inputRow)] = expr.Null
	op.outBuf[len(inputRow)+1] = dst
	*out = op.outBuf
}
