package exec

// shortest_path_elem.go — per-element predicate pruning for ShortestPath and
// AllShortestPaths (rmp #3315).
//
// # Problem
//
// A WHERE that references the path variable of a shortestPath() /
// allShortestPaths() binding is fused into the operator (#1786), which then
// enumerates every relationship-unique path in non-decreasing length and tests
// the whole predicate on each complete candidate. A predicate that constrains
// every node or every relationship of the path — `none(n IN nodes(p) WHERE
// n.k = 'x')` — gives that enumeration nothing to prune with, so a target whose
// shortest qualifying path is near the bound, or that has none, exhausts the
// edge-traversal budget ([ErrVarLenCapExceeded]) where the unfiltered BFS
// answers at once.
//
// # Approach (after Neo4j's fast versus exhaustive shortest-path search)
//
// The Neo4j Cypher manual (Cypher 25, "Shortest paths", section "ShortestPath
// operator: fast vs. exhaustive search") states that a predicate that "can be
// checked as the search progresses" lets the planner "exclude invalid paths
// early" and keep the fast BFS, while one that "requires inspecting the entire
// path after it has been matched" forces the slower exhaustive search. Only
// that idea is taken here; no Neo4j code is used.
//
// The planner splits the fused WHERE into three parts and hands them to
// WithElementPredicates:
//
//   - node — the conjunction of every `all/none(x IN nodes(p) WHERE φ(x))`
//     conjunct, evaluated on a zero-length path [v];
//   - rel  — the conjunction of every `all/none(x IN relationships(p) WHERE
//     φ(x))` conjunct, evaluated on the one-hop path of a single arc;
//   - rest — the remaining conjuncts (nil when none remain), evaluated on the
//     complete candidate path exactly as before.
//
// φ may read x, parameters and any variable bound before the pattern, never the
// path or its relationship-list variable, so it has one value per element for
// the whole search of one input row.
//
// # Why the pruned search is exact
//
// WHERE keeps a row only when its predicate is TRUE, and under three-valued
// logic a conjunction is TRUE exactly when every conjunct is TRUE. all(x IN L
// WHERE φ) is TRUE exactly when φ(x) is TRUE for every x in L; none(x IN L WHERE
// φ) is TRUE exactly when φ(x) is FALSE for every x. A NULL φ(x) makes the
// quantifier FALSE or NULL, never TRUE. Hence a path p qualifies if and only if
// every node of p (its endpoints included) is admitted by node, every
// relationship of p is admitted by rel, and rest(p) is TRUE. The node and rel
// tests on a one-element path return precisely the per-element verdict, NULL
// counting as rejection.
//
// So the qualifying paths are exactly the relationship-unique paths of the
// admitted subgraph G' (admitted nodes, admitted relationships between them)
// that satisfy rest. With no rest, the shortest qualifying paths are the
// shortest src→dst paths of G'; a shortest path is node-simple, hence
// relationship-unique, so the ordinary BFS over G' (and, for
// allShortestPaths, its multi-predecessor enumeration) returns exactly them,
// and nothing when src or dst is not admitted. With a rest, the exhaustive
// search still runs, but over G' only and testing rest alone.
//
// # Cycles
//
// For src = dst with a lower bound of 1 the qualifying paths are the closed trails through src in
// G' (rmp #4137). The searches without a predicate find the shortest closed trails through src of
// any graph; run over G' they find exactly those of G'.
//
// A shortest one repeats no node but src: the part between two visits of a node can be cut out,
// what is left is a shorter closed trail through src, and it still uses no relationship twice.
//
// Directed: such a cycle is a path src → m and an arc m → src. The arc cannot be on the path, which
// never comes back to src, so the least dist(src, m) + 1 over the arcs m → src is the length, and
// the BFS with src as the target gives it.
//
// Undirected: that BFS is wrong, because the arc back to src may be the relationship that led away
// from it. Let C = src, v1, …, v(L-1), src be a shortest cycle, and call the branch of a node the
// first relationship of a shortest path from src to it.
//
//   - Both ways around C are shortest paths up to its middle. If some P from src to v(i) were
//     shorter than both, then P differs in its first relationship from one of the two ways; P and
//     that way then contain a cycle through src, up to the first node they share, of at most
//     |P| + max(i, L-i) < min(i, L-i) + max(i, L-i) = L relationships.
//   - The branch of v1 is not that of v(L-1): each is the relationship that C uses there, or two
//     parallel ones close a cycle of length 2, which is looked for on its own, as a loop at src
//     is. So on the way around C the branch changes between two neighbours u and v, over a
//     relationship that no shortest path to them uses, and dist(u) + dist(v) + 1 ≤ L.
//   - Conversely, two shortest paths with different first relationships and a relationship between
//     their ends contain a cycle through src that is no longer than the three together. With one
//     tree path for each node the two share no node but src; allShortestPaths, which keeps every
//     shortest path, tests that they share no node and no relationship.
//
// So the least dist(u) + dist(v) + 1 over the relationships between two branches is the length.
//
// Errors: an element predicate that raises an error abandons the pruned search
// and replays the unpruned #1786 search with the full predicate, so a query
// whose predicate errors behaves as it did before pruning existed.

import "github.com/FlavioCFOliveira/GoGraph/cypher/expr"

// elemFilter holds the per-element admission predicates of one operator and
// their per-input-row memo. It is owned by a single operator and, like it, is
// NOT safe for concurrent use.
type elemFilter struct {
	node func(Row) (bool, error)
	rel  func(Row) (bool, error)
	rest func(Row) (bool, error)

	// rowInvariant reports that node and rel read no variable but their own
	// element, so one memo may serve every input row of a single-source tree
	// (rmp #3320; see shortest_path_tree.go).
	rowInvariant bool

	// Per-input-row state, reset by [elemFilter.reset].
	inputRow Row
	nodeMemo map[uint64]bool
	relMemo  map[uint64]bool
	scratch  Row
	// err is the first error an element predicate raised for the current input
	// row. Admission then reports false and the caller replays the unpruned
	// search.
	err error
}

// newElemFilter returns a filter, or nil when neither node nor rel is set (no
// pruning is possible).
func newElemFilter(node, rel, rest func(Row) (bool, error)) *elemFilter {
	if node == nil && rel == nil {
		return nil
	}
	return &elemFilter{node: node, rel: rel, rest: rest}
}

// reset prepares the filter for the search of one input row. The memo is kept
// per row because φ may read row-bound variables.
func (f *elemFilter) reset(inputRow Row) {
	f.inputRow = inputRow
	f.err = nil
	if f.nodeMemo == nil {
		f.nodeMemo = make(map[uint64]bool)
	} else {
		clear(f.nodeMemo)
	}
	if f.relMemo == nil {
		f.relMemo = make(map[uint64]bool)
	} else {
		clear(f.relMemo)
	}
}

// eval evaluates pred on the input row followed by the one-element path list.
// The scratch row is reused: the predicate returns a boolean and retains
// nothing of the row.
func (f *elemFilter) eval(pred func(Row) (bool, error), list expr.ListValue) bool {
	if f.err != nil {
		return false
	}
	f.scratch = append(f.scratch[:0], f.inputRow...)
	f.scratch = append(f.scratch, list)
	ok, err := pred(f.scratch)
	if err != nil {
		f.err = err
		return false
	}
	return ok
}

// admitNode reports whether node id belongs to the admitted subgraph.
func (f *elemFilter) admitNode(id uint64) bool {
	if f.node == nil {
		return true
	}
	if v, ok := f.nodeMemo[id]; ok {
		return v
	}
	ok := f.eval(f.node, expr.ListValue{expr.IntegerValue(int64(id))})
	if f.err == nil {
		f.nodeMemo[id] = ok
	}
	return ok
}

// admitRel reports whether the relationship of hop h, traversed from node from,
// belongs to the admitted subgraph. The verdict is memoised by the
// relationship's emitted identity: φ reads the relationship, not the direction
// it is traversed in.
func (f *elemFilter) admitRel(from uint64, h hop, handles []uint64) bool {
	if f.rel == nil {
		return true
	}
	key := emittedHopID(handles, h.fwdPos)
	if v, ok := f.relMemo[key]; ok {
		return v
	}
	ok := f.eval(f.rel, buildHopList(from, []hop{h}, handles))
	if f.err == nil {
		f.relMemo[key] = ok
	}
	return ok
}

// WithElementPredicates configures per-element pruning (rmp #3315). node and
// rel are the conjunctions of the WHERE's `all/none(x IN nodes(p) …)` and
// `all/none(x IN relationships(p) …)` conjuncts, each called with the input row
// followed by a one-element path list; rest is the conjunction of the other
// conjuncts (nil when none remain), called with the full candidate row. The
// caller must also set [ShortestPath.WithPathPredicate] to the full predicate,
// which is equivalent to node ∧ rel ∧ rest: it is the fallback when an element
// predicate raises an error. When node and rel are both nil the call has no
// effect. It returns op for chaining.
func (op *ShortestPath) WithElementPredicates(node, rel, rest func(Row) (bool, error)) *ShortestPath {
	op.elem = newElemFilter(node, rel, rest)
	return op
}

// WithElementPredicates is [ShortestPath.WithElementPredicates] for
// allShortestPaths. It returns op for chaining.
func (op *AllShortestPaths) WithElementPredicates(node, rel, rest func(Row) (bool, error)) *AllShortestPaths {
	op.elem = newElemFilter(node, rel, rest)
	return op
}

// prunedShortestPath answers one input row with element pruning. Without a
// remaining whole-path conjunct it is the forward BFS restricted to the admitted
// subgraph, or for src == dst the cycle search restricted to it; otherwise (a
// remaining conjunct, or a lower bound above one) it is the exhaustive search
// over that subgraph. The two-sided BFS is not used: its
// backward half reads reverse positions it cannot always resolve to the
// relationship a predicate must see.
func (op *ShortestPath) prunedShortestPath(src, dst uint64, inputRow Row) (expr.Value, bool, error) {
	f := op.elem
	f.reset(inputRow)
	var (
		path  expr.Value
		found bool
		err   error
	)
	if f.rest == nil && op.minHops <= 1 {
		switch {
		case !f.admitNode(src) || !f.admitNode(dst):
			path = expr.Null
		case src != dst:
			path, found, err = op.bfsShortestPathForward(src, dst)
		case op.minHops == 0:
			path, found = expr.ListValue{expr.IntegerValue(int64(src))}, true
		default:
			path, found, err = op.bfsShortestCycle(src)
		}
	} else {
		path, found, err = op.exhaustiveShortestPath(src, dst, inputRow, f, f.rest)
	}
	if f.err != nil {
		// An element predicate raised an error: replay the unpruned search so the
		// error surfaces (or not) exactly as it did before pruning.
		f.err = nil
		return op.exhaustiveShortestPath(src, dst, inputRow, nil, op.pathPred)
	}
	return path, found, err
}

// admitArc applies the element predicates to the arc at CSR position pos (the
// forward CSR when isFwd) leading from node to neighbour.
func (op *ShortestPath) admitArc(node, neighbour, pos uint64, isFwd bool) bool {
	fwdPos, reversed := op.resolveFwdPos(spPredEntry{rawPos: pos, fwd: isFwd})
	return op.elem.admitRel(node, hop{dstID: neighbour, fwdPos: fwdPos, reversed: reversed}, op.fwdHandles) &&
		op.elem.admitNode(neighbour)
}

// prunedAllShortest is [ShortestPath.prunedShortestPath] for allShortestPaths.
func (op *AllShortestPaths) prunedAllShortest(src, dst uint64, inputRow Row) ([]expr.ListValue, error) {
	f := op.elem
	f.reset(inputRow)
	var (
		paths []expr.ListValue
		err   error
	)
	if f.rest == nil && op.minHops <= 1 {
		switch {
		case !f.admitNode(src) || !f.admitNode(dst):
		case src != dst:
			paths, err = op.bfsAllShortestPair(src, dst)
		case op.minHops == 0:
			paths = []expr.ListValue{{expr.IntegerValue(int64(src))}}
		case op.dir == DirBoth:
			paths, err = op.bfsAllShortestCycleBranch(src)
		default:
			paths, err = op.bfsAllShortestCycle(src)
		}
	} else {
		paths, err = op.exhaustiveAllShortest(src, dst, inputRow, f, f.rest)
	}
	if f.err != nil {
		f.err = nil
		return op.exhaustiveAllShortest(src, dst, inputRow, nil, op.pathPred)
	}
	return paths, err
}

// admitArc is [ShortestPath.admitArc] for allShortestPaths.
func (op *AllShortestPaths) admitArc(node, neighbour, pos uint64, isFwd bool) bool {
	fwdPos, reversed := op.resolveFwdPos(aspPredEntry{rawPos: pos, fwd: isFwd})
	return op.elem.admitRel(node, hop{dstID: neighbour, fwdPos: fwdPos, reversed: reversed}, op.fwdHandles) &&
		op.elem.admitNode(neighbour)
}
