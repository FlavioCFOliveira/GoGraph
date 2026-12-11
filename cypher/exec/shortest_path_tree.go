package exec

// shortest_path_tree.go — single-source answering of consecutive shortestPath()
// / allShortestPaths() rows that share one endpoint (rmp #3320).
//
// # Problem
//
// `MATCH (b {key: $k}) MATCH p = shortestPath((b)-[*..6]-(x:L))` binds x by a
// label scan below the operator, so the operator receives one input row per
// candidate x, all with the same b, and ran one pair search per row: 227,201
// searches and 597.5 M db hits for 37,576 reachable targets on the portal-base
// Q087 (rmp #3300 triage).
//
// # Approach (after Neo4j's StatefulShortestPath(All))
//
// The Neo4j Cypher manual (current, "Operators" → StatefulShortestPath(Into) and
// StatefulShortestPath(All)) plans a shortest path between two bound nodes as a
// bidirectional BFS, and a shortest path from one bound node to every node that
// matches the target pattern as ONE breadth-first search "from a single node to
// multiple target nodes", with the target predicate inlined. Only that idea is
// taken; no Neo4j code is used.
//
// Here the operator keeps its per-row contract and the planner keeps producing
// the candidate rows (labels, inline properties and WHERE parts on the far end
// stay where they are planned), so the set of rows is by construction the
// per-pair one. What changes is how a row is answered: when consecutive input
// rows share an endpoint (the ANCHOR), the operator keeps one BFS tree rooted at
// the anchor and answers each row by a lookup in it. The tree is grown lazily,
// one whole BFS level at a time, only as far as the current row's other endpoint
// needs, so the total work over a run of rows is at most one BFS to the hop
// bound, against one search per row before.
//
// # Why the answers equal the per-pair answers
//
// A forward tree rooted at src, grown level by level with the same expansion
// routine ([ShortestPath.spExpand] / [AllShortestPaths.aspExpand]), the same
// frontier order and the same admission tests, is after level L identical to the
// state the per-pair forward search holds when it stops at level L: the per-pair
// search always completes the level on which it finds dst. Hence:
//
//   - allShortestPaths: the predecessor DAG restricted to levels ≤ dist(dst) is
//     the per-pair one, so [AllShortestPaths.reconstructAll] returns the same
//     paths in the same order.
//   - shortestPath: the predecessor of every node is its FIRST discoverer in
//     (frontier order, forward CSR before reverse CSR, slot order), which is the
//     rule of the per-pair forward search ([ShortestPath.bfsShortestPathForward]),
//     so the tree returns exactly that path. The per-pair route for an untyped or
//     exactly typed search is the two-sided BFS ([ShortestPath.biBFSShortestPath]),
//     whose choice among equal-length paths follows its meeting order instead.
//     openCypher and Neo4j leave that choice unspecified ("a" shortest path); the
//     length, and every path being a valid shortest path, are identical. To keep
//     a lone pair on the two-sided search, the FIRST row of a run is answered by
//     the per-pair search and the tree is built from the second row on.
//
// Unreachable targets, the hop bounds and the relationship-type filter follow
// from the same argument: a row whose other endpoint is not in the tree after it
// has been exhausted (frontier empty or maxHops reached) has no path, exactly as
// the per-pair search finds none.
//
// # Anchored at dst
//
// When the shared endpoint is dst (the bound node was written on the right),
// the tree is rooted at dst and walks AGAINST the query direction, reading for
// each CSR the opposite one — the duality the backward half of the two-sided
// search uses (shortest_path_bidir.go). The path is read from src towards the
// root, each hop resolved like a backward-half hop. The choice among
// equal-length paths is then the backward tree's; allShortestPaths returns the
// same SET of paths in a different order (Cypher defines no order). This
// orientation is used only where the reverse-slot type test is exact: for
// shortestPath the two-sided search's gate ([ShortestPath.canBidirectional]),
// for allShortestPaths a DirIn or DirBoth search (whose per-pair route already
// relies on the same reverse-slot test); and never with element predicates.
//
// # What stays per pair
//
// A row whose endpoints are equal (a cycle or the zero-length path), a lower
// hop bound above one, a fused whole-path predicate that is not purely
// per-element (#1786 exhaustive search), and per-element predicates (rmp #3315)
// that read any variable but their own element — their verdicts may then differ
// between rows, so one tree cannot serve two rows. Per-element predicates that
// read only their element (and parameters) are planner-flagged
// ([ShortestPath.WithRowInvariantElementPredicates]); their verdicts are then
// memoised for the whole tree. If one raises an error, the tree is abandoned for
// the rest of this Init and every remaining row takes the per-pair route, which
// replays the unpruned search exactly as before.
//
// The tree is dropped at every Init — a CorrelatedApply re-Inits the operator
// once per outer row, possibly over another adjacency snapshot — and whenever
// the anchor changes, so its memory is bounded by one BFS of the snapshot.

import "github.com/FlavioCFOliveira/GoGraph/cypher/expr"

// spTree is one incremental BFS tree. ShortestPath uses pred; AllShortestPaths
// uses preds and dist.
type spTree struct {
	pred  map[uint64]spPredEntry
	preds map[uint64][]aspPredEntry
	dist  map[uint64]int

	frontier []uint64
	root     uint64
	level    int
	// backward marks a tree rooted at dst that walks against the query direction.
	backward bool
	// done reports that no further level can be grown: the frontier is empty or
	// the hop bound is reached.
	done bool
	// rootRejected reports that the root is outside the subgraph the element
	// predicates admit, so no row of this anchor has a path.
	rootRejected bool
}

// spAnchor is the per-Init anchoring state of one operator.
type spAnchor struct {
	tree             spTree
	prevSrc, prevDst uint64
	// active reports that tree holds a usable tree for tree.root.
	active bool
	// havePrev reports that prevSrc/prevDst hold the previous valid row.
	havePrev bool
	// disabled is set when an element predicate raised while the tree was being
	// grown; every later row of this Init then takes the per-pair route.
	disabled bool
}

// reset drops the tree and the run state (called from Init).
func (a *spAnchor) reset() {
	a.active, a.havePrev, a.disabled = false, false, false
}

// release frees the tree's memory (called from Close).
func (a *spAnchor) release() {
	a.reset()
	a.tree = spTree{}
}

// anchorKind is the outcome of [spAnchor.choose].
type anchorKind uint8

const (
	anchorNone anchorKind = iota // answer the row per pair
	anchorKeep                   // the active tree serves the row
	anchorSrc                    // build a forward tree rooted at src
	anchorDst                    // build a backward tree rooted at dst
)

// choose decides how the row (src, dst) is answered and records it as the
// previous row. srcOK / dstOK report whether a tree of that orientation is
// admissible for this operator's configuration; fromFirst reports that a
// src-rooted tree costs no more than the per-pair search even for a lone row
// (the per-pair route is the forward BFS), so it may be built on the first row
// of a run.
func (a *spAnchor) choose(src, dst uint64, srcOK, dstOK, fromFirst bool) anchorKind {
	prevSrc, prevDst, havePrev := a.prevSrc, a.prevDst, a.havePrev
	a.prevSrc, a.prevDst, a.havePrev = src, dst, true
	if src == dst || a.disabled {
		return anchorNone
	}
	if a.active {
		if !a.tree.backward && a.tree.root == src {
			return anchorKeep
		}
		if a.tree.backward && a.tree.root == dst {
			return anchorKeep
		}
	}
	switch {
	case srcOK && havePrev && prevSrc == src:
		return anchorSrc
	case dstOK && havePrev && prevDst == dst:
		return anchorDst
	case srcOK && fromFirst:
		return anchorSrc
	}
	return anchorNone
}

// start (re)initialises t as an empty tree rooted at root, reusing its maps.
func (t *spTree) start(root uint64, backward, multi bool) {
	t.root, t.backward = root, backward
	t.level, t.done, t.rootRejected = 0, false, false
	t.frontier = append(t.frontier[:0], root)
	if multi {
		if t.preds == nil {
			t.preds = make(map[uint64][]aspPredEntry)
			t.dist = make(map[uint64]int)
		} else {
			clear(t.preds)
			clear(t.dist)
		}
		t.dist[root] = 0
		return
	}
	if t.pred == nil {
		t.pred = make(map[uint64]spPredEntry)
	} else {
		clear(t.pred)
	}
	t.pred[root] = spPredEntry{parent: root}
}

// scanOrder returns which CSRs a tree level scans for each frontier node, in
// order: the per-pair forward search's order for a forward tree, the two-sided
// search's backward-half order for a backward one. revOK reports that a reverse
// CSR is available.
func scanOrder(dir Direction, backward, revOK bool) (first, second, useFirst, useSecond bool) {
	if !backward {
		// Forward CSR for forward hops, then reverse CSR for reverse hops.
		return true, false, dir != DirIn, dir != DirOut && revOK
	}
	// Against the direction: forward hops are found in the reverse CSR, reverse
	// hops in the forward CSR.
	return false, true, dir != DirIn && revOK, dir != DirOut
}

// ─────────────────────────────────────────────────────────────────────────────
// ShortestPath
// ─────────────────────────────────────────────────────────────────────────────

// WithRowInvariantElementPredicates declares that the element predicates set by
// [ShortestPath.WithElementPredicates] read no variable but their own element
// (parameters aside), so their verdicts are the same for every input row and a
// single-source tree may be shared across rows (rmp #3320). It has no effect
// when no element predicate is set. It returns op for chaining.
func (op *ShortestPath) WithRowInvariantElementPredicates() *ShortestPath {
	if op.elem != nil {
		op.elem.rowInvariant = true
	}
	return op
}

// treeShortestPath answers the row (src, dst) from a single-source tree when the
// row belongs to a run sharing an endpoint. handled is false when the row must
// take the per-pair route.
func (op *ShortestPath) treeShortestPath(src, dst uint64, inputRow Row) (path expr.Value, found, handled bool, err error) {
	f := op.elem
	base := op.minHops <= 1 &&
		((f == nil && op.pathPred == nil) || (f != nil && f.rest == nil && f.rowInvariant))
	bidir := op.canBidirectional()
	srcOK := base
	dstOK := base && f == nil && bidir
	fromFirst := f != nil || !bidir

	a := &op.anchor
	switch a.choose(src, dst, srcOK, dstOK, fromFirst) {
	case anchorNone:
		return nil, false, false, nil
	case anchorSrc:
		op.startTree(src, false, inputRow)
	case anchorDst:
		op.startTree(dst, true, inputRow)
	case anchorKeep:
		// A started tree has just reset the filter (and may already carry the
		// root's admission error); only a kept tree needs the row installed.
		if f != nil {
			f.inputRow, f.err = inputRow, nil
		}
	}

	t := &a.tree
	target := dst
	if t.backward {
		target = src
	}
	if !t.rootRejected && (f == nil || f.admitNode(target)) {
		err = op.growTree(t, target)
	}
	if f != nil && f.err != nil {
		// An element predicate raised: abandon the tree for this Init and answer
		// per pair, which replays the unpruned search exactly as before.
		a.active, a.disabled = false, true
		path, found, err = op.prunedShortestPath(src, dst, inputRow)
		return path, found, true, err
	}
	if err != nil {
		return nil, false, true, err
	}
	if _, ok := t.pred[target]; !ok || t.rootRejected {
		return expr.Null, false, true, nil
	}
	if !t.backward {
		return op.reconstructList(t.pred, src, dst), true, true, nil
	}
	var hops []hop
	for cur := src; cur != dst; {
		e := t.pred[cur]
		fwdPos, reversed := op.resolveBackwardHop(cur, e)
		hops = append(hops, hop{dstID: e.parent, fwdPos: fwdPos, reversed: reversed})
		cur = e.parent
	}
	return buildHopList(src, hops, op.fwdHandles), true, true, nil
}

// startTree roots a fresh tree at root. With element predicates the memo is
// cleared once for the tree, and the root's own admission is decided now, as
// the per-pair search decides it before searching.
func (op *ShortestPath) startTree(root uint64, backward bool, inputRow Row) {
	a := &op.anchor
	a.tree.start(root, backward, false)
	a.active = true
	if f := op.elem; f != nil {
		f.reset(inputRow)
		if !f.admitNode(root) {
			a.tree.rootRejected = true
		}
	}
}

// growTree grows t one whole level at a time until target is in the tree or no
// level is left.
func (op *ShortestPath) growTree(t *spTree, target uint64) error {
	first, second, useFirst, useSecond := scanOrder(op.dir, t.backward, op.revVerts != nil)
	// An element predicate that raised stops the growth: the caller abandons the
	// tree.
	for !t.done && (op.elem == nil || op.elem.err == nil) {
		if _, ok := t.pred[target]; ok {
			return nil
		}
		if err := op.ctx.Err(); err != nil {
			return err
		}
		if op.maxHops != shortestNoMaxHops && t.level >= op.maxHops {
			t.done = true
			break
		}
		t.level++
		var next []uint64
		for _, node := range t.frontier {
			if useFirst {
				ns, _ := op.spExpand(node, t.pred, t.root, first)
				next = append(next, ns...)
			}
			if useSecond {
				ns, _ := op.spExpand(node, t.pred, t.root, second)
				next = append(next, ns...)
			}
		}
		t.frontier = next
		if len(next) == 0 {
			t.done = true
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// AllShortestPaths
// ─────────────────────────────────────────────────────────────────────────────

// WithRowInvariantElementPredicates is
// [ShortestPath.WithRowInvariantElementPredicates] for allShortestPaths. It
// returns op for chaining.
func (op *AllShortestPaths) WithRowInvariantElementPredicates() *AllShortestPaths {
	if op.elem != nil {
		op.elem.rowInvariant = true
	}
	return op
}

// treeAllShortest is [ShortestPath.treeShortestPath] for allShortestPaths. The
// per-pair route is always the forward level-synchronous BFS, so a src-rooted
// tree is built from the first row of a run.
func (op *AllShortestPaths) treeAllShortest(src, dst uint64, inputRow Row) (paths []expr.ListValue, handled bool, err error) {
	f := op.elem
	base := op.minHops <= 1 &&
		((f == nil && op.pathPred == nil) || (f != nil && f.rest == nil && f.rowInvariant))
	srcOK := base
	dstOK := base && f == nil && op.dir != DirOut && op.revVerts != nil

	a := &op.anchor
	switch a.choose(src, dst, srcOK, dstOK, true) {
	case anchorNone:
		return nil, false, nil
	case anchorSrc:
		op.startTree(src, false, inputRow)
	case anchorDst:
		op.startTree(dst, true, inputRow)
	case anchorKeep:
		// A started tree has just reset the filter (and may already carry the
		// root's admission error); only a kept tree needs the row installed.
		if f != nil {
			f.inputRow, f.err = inputRow, nil
		}
	}

	t := &a.tree
	target := dst
	if t.backward {
		target = src
	}
	if !t.rootRejected && (f == nil || f.admitNode(target)) {
		err = op.growTree(t, target)
	}
	if f != nil && f.err != nil {
		a.active, a.disabled = false, true
		paths, err = op.prunedAllShortest(src, dst, inputRow)
		return paths, true, err
	}
	if err != nil {
		return nil, true, err
	}
	if _, ok := t.dist[target]; !ok || t.rootRejected {
		return nil, true, nil
	}
	if !t.backward {
		paths, err = op.reconstructAll(t.preds, src, dst)
		return paths, true, err
	}
	paths, err = op.reconstructAllBackward(t.preds, src, dst)
	return paths, true, err
}

// startTree is [ShortestPath.startTree] for allShortestPaths.
func (op *AllShortestPaths) startTree(root uint64, backward bool, inputRow Row) {
	a := &op.anchor
	a.tree.start(root, backward, true)
	a.active = true
	if f := op.elem; f != nil {
		f.reset(inputRow)
		if !f.admitNode(root) {
			a.tree.rootRejected = true
		}
	}
}

// growTree is [ShortestPath.growTree] for allShortestPaths: whole levels, so the
// predecessor list of every node in the tree is complete.
func (op *AllShortestPaths) growTree(t *spTree, target uint64) error {
	first, second, useFirst, useSecond := scanOrder(op.dir, t.backward, op.revVerts != nil)
	// An element predicate that raised stops the growth: the caller abandons the
	// tree.
	for !t.done && (op.elem == nil || op.elem.err == nil) {
		if _, ok := t.dist[target]; ok {
			return nil
		}
		if err := op.ctx.Err(); err != nil {
			return err
		}
		if op.maxHops != shortestNoMaxHops && t.level >= op.maxHops {
			t.done = true
			break
		}
		t.level++
		var next []uint64
		for _, node := range t.frontier {
			if useFirst {
				ns, _ := op.aspExpand(node, t.dist, t.preds, t.level, t.root, first)
				next = append(next, ns...)
			}
			if useSecond {
				ns, _ := op.aspExpand(node, t.dist, t.preds, t.level, t.root, second)
				next = append(next, ns...)
			}
		}
		t.frontier = next
		if len(next) == 0 {
			t.done = true
		}
	}
	return nil
}

// reconstructAllBackward enumerates every shortest src→dst path of a tree rooted
// at dst: each predecessor entry of a node leads one step closer to dst, so the
// walk from src emits hops already in path order, each resolved like a
// backward-half hop of the two-sided search. Like
// [AllShortestPaths.reconstructAll] it checks op.ctx periodically (#1780).
func (op *AllShortestPaths) reconstructAllBackward(preds map[uint64][]aspPredEntry, src, dst uint64) ([]expr.ListValue, error) {
	type frame struct {
		partial []hop // hops collected so far, in path order (src→…)
		node    uint64
	}
	var paths []expr.ListValue
	stack := []frame{{node: src}}
	const ctxCheckEvery = 1024
	iter := 0
	for len(stack) > 0 {
		iter++
		if iter&(ctxCheckEvery-1) == 0 {
			if err := op.ctx.Err(); err != nil {
				return nil, err
			}
		}
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if top.node == dst {
			paths = append(paths, buildHopList(src, top.partial, op.fwdHandles))
			continue
		}
		for _, e := range preds[top.node] {
			fwdPos, reversed := op.resolveBackwardHop(e)
			np := make([]hop, len(top.partial)+1)
			copy(np, top.partial)
			np[len(top.partial)] = hop{dstID: e.parent, fwdPos: fwdPos, reversed: reversed}
			stack = append(stack, frame{node: e.parent, partial: np})
		}
	}
	return paths, nil
}

// resolveBackwardHop resolves a hop recorded by a backward tree. e was recorded
// while scanning e.parent's CSR; the path hop runs from the entry's own node to
// e.parent. A forward-CSR entry is therefore traversed against its stored
// direction; a reverse-CSR entry along it, at the resolved forward position.
// A backward allShortestPaths tree exists only for DirIn / DirBoth, where Init
// builds the reverse→forward table. See [ShortestPath.resolveBackwardHop].
func (op *AllShortestPaths) resolveBackwardHop(e aspPredEntry) (fwdPos uint64, reversed bool) {
	if e.fwd {
		return e.rawPos, true
	}
	return op.resolvedFwdPosOrSelf(e.rawPos), false
}
