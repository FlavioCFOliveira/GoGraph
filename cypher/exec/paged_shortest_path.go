package exec

// paged_shortest_path.go — shortestPath() and allShortestPaths() over the paged
// engine (sprint 382 task 3454, catalogue need N71).
//
// [PagedShortestPath] and [PagedAllShortestPaths] are the paged counterparts of
// [ShortestPath] and [AllShortestPaths]. They keep the operators' contract —
// input and output schema, hop bounds, OPTIONAL null rows, the relationship
// type set, the fused whole-path predicate (#1786) and its per-element pruning
// (rmp #3315, shortest_path_elem.go), the edge-traversal caps of the exhaustive
// search — and the same algorithms, whose correctness arguments the CSR file
// documents:
//
//   - src != dst: level-synchronous BFS; a single predecessor per node for
//     shortestPath, every shortest predecessor for allShortestPaths. shortestPath searches
//     from both ends (rmp #4019, paged_shortest_path_bidir.go) and, without a
//     predicate, keeps the BFS of a source that several input
//     rows share (rmp #3584, see [pagedSourceTree]);
//   - src == dst with MinHops >= 1, directed: the closing-arc BFS (#1779);
//   - src == dst with MinHops >= 1, undirected: the Itai–Rodeh branch-collision
//     search (#1785), and its multi-predecessor form for allShortestPaths;
//   - conditions that are all on single nodes or relationships: the searches above, over the
//     nodes and relationships they admit (rmp #3315, #4137);
//   - a fused whole-path predicate: the exhaustive enumeration of
//     relationship-unique paths in non-decreasing length.
//
// Which of several shortest paths shortestPath returns is not specified by openCypher. Here it
// is the first one of the one-sided BFS, whichever of the searches answers the row.
//
// # Paged engine
//
// Neighbours are read through one kernel.RelTraversalCursor re-initialised per
// expanded node at the snapshot captured in Init, for the hop's direction and
// whole type set; an undirected traversal returns each self-loop once. A hop's
// edge cell is the relationship-record id (D6b) and its direction cell is
// [VLEDirReverse] when the hop runs against the relationship's stored
// direction, so no position table or reconstruction-time scan exists.
//
// # Memory (D14a)
//
// Every predecessor, distance, branch and frontier structure, the exhaustive
// search's path arena and the pending allShortestPaths rows reserve their bytes
// in the statement memory account before growing (see paged_traversal.go). A
// refusal fails the statement with memtrack's typed error, wrapped.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pagedPred records how a search first (or, for allShortestPaths, also) reached
// a node: from parent over arc rel, in against storage order when in is set.
type pagedPred struct {
	parent uint64
	rel    uint64
	in     bool
}

// pagedPredBytes is the key and value size of a pagedPred map entry.
const pagedPredBytes = 8 + 24

// pagedPredLink is one entry of a node's predecessor list in the
// allShortestPaths arena; next is the index of the node's next predecessor, -1
// at the end.
type pagedPredLink struct {
	pred pagedPred
	next int
}

// pagedPredLinkBytes is the size of one [pagedPredLink].
const pagedPredLinkBytes = 32

// pagedLevelNode is a node's BFS distance and the head of its predecessor list
// in the allShortestPaths arena (-1 when it has none).
type pagedLevelNode struct {
	dist int
	head int
}

// pagedLevelNodeBytes is the key and value size of a pagedLevelNode map entry.
const pagedLevelNodeBytes = 8 + 16

// pagedBranchNode is a node of the single-path branch-collision search: its BFS
// distance, the tree arc that discovered it (from parent) and its branch tag,
// the relationship by which its tree path leaves the source.
type pagedBranchNode struct {
	dist   int
	parent uint64
	arc    pagedArc
	branch uint64
}

// pagedBranchNodeBytes is the key and value size of a pagedBranchNode entry.
const pagedBranchNodeBytes = 8 + 56

// pagedChainEntry is one partial path of the exhaustive search: the node it
// ends on, the arc its last hop crossed and the entry one hop shorter (-1 for
// the source).
type pagedChainEntry struct {
	node   uint64
	arc    pagedArc
	parent int
}

// pagedChainEntryBytes is the size of one [pagedChainEntry].
const pagedChainEntryBytes = 48

// pagedHopBytes is the size of one [hop].
const pagedHopBytes = 24

// pagedDFSFrame is one frame of the iterative predecessor-DAG walk.
type pagedDFSFrame struct {
	node uint64
	link int
}

// pagedDFSFrameBytes is the size of one [pagedDFSFrame].
const pagedDFSFrameBytes = 16

// pagedPathSearch is the state shared by the two paged shortest-path operators.
// It is owned by one operator and is NOT safe for concurrent use.
type pagedPathSearch struct {
	t   pagedTraversal
	dir record.Direction
	// revDir crosses, from the far node, the relationships that dir crosses.
	revDir record.Direction
	// undirected is set for DirBoth.
	undirected bool

	srcCol, dstCol   int
	minHops, maxHops int // maxHops == shortestNoMaxHops means unbounded
	maxEdges         int // per-input-row cap of the exhaustive search
	maxTotalEdges    int // per-query cap of the exhaustive search
	totalEdges       int
	optional         bool
	pathPred         func(Row) (bool, error)
	elem             *elemFilter

	// tree is the single-source BFS that answers predicate-free rows of a repeated source.
	tree pagedSourceTree
	// back is the target side of the two-sided search.
	back pagedBackSide
	// lastSrc is the source of the previous predicate-free row, if haveLast is set.
	lastSrc  uint64
	haveLast bool

	// Reusable search structures, charged at their high-water marks.
	pred      map[uint64]pagedPred
	levels    map[uint64]pagedLevelNode
	branches  map[uint64]pagedBranchNode
	links     []pagedPredLink
	frontier  []uint64
	next      []uint64
	chain     []pagedChainEntry
	chainFr   []int
	chainNext []int
	hops      []hop
	frames    []pagedDFSFrame
	predN     chargedLen
	levelsN   chargedLen
	branchesN chargedLen
	linksN    chargedLen
	frontierN chargedLen
	nextN     chargedLen
	chainN    chargedLen
	chainFrN  chargedLen
	chainNxN  chargedLen
	hopsN     chargedLen
	framesN   chargedLen
	// arena is set while links, levels, frontier and next came from the pool or go to it
	// (paged_path_arena.go).
	arena *pathArena
}

// newPagedPathSearch returns the search state of a shortest-path operator.
func newPagedPathSearch(src PagedSource, types []string, dir Direction, srcCol, dstCol int) pagedPathSearch {
	if dir == 0 {
		dir = DirOut
	}
	rev := dir
	switch dir {
	case DirOut:
		rev = DirIn
	case DirIn:
		rev = DirOut
	}
	return pagedPathSearch{
		t:             pagedTraversal{src: src, names: append([]string(nil), types...)},
		dir:           pagedDirection(dir),
		revDir:        pagedDirection(rev),
		undirected:    dir == DirBoth,
		srcCol:        srcCol,
		dstCol:        dstCol,
		minHops:       1,
		maxHops:       shortestNoMaxHops,
		maxEdges:      defaultMaxEdgesTraversed,
		maxTotalEdges: defaultMaxTotalEdgesTraversed,
	}
}

// begin is the search part of the operator's Init.
func (s *pagedPathSearch) begin(ctx context.Context) error {
	rebound, err := s.t.begin(ctx)
	if err != nil {
		return err
	}
	if rebound {
		s.drop()
	}
	// The tree was built at the previous Init's snapshot.
	s.tree.valid = false
	s.haveLast = false
	return nil
}

// drop forgets every charged structure. The pooled ones go back to the pool.
func (s *pagedPathSearch) drop() {
	s.putArena()
	s.pred, s.levels, s.branches = nil, nil, nil
	s.links, s.frontier, s.next, s.chain, s.chainFr, s.chainNext, s.hops, s.frames = nil, nil, nil, nil, nil, nil, nil, nil
	s.predN, s.levelsN, s.branchesN, s.linksN, s.frontierN, s.nextN = 0, 0, 0, 0, 0, 0
	s.chainN, s.chainFrN, s.chainNxN, s.hopsN, s.framesN = 0, 0, 0, 0, 0
	s.tree, s.back = pagedSourceTree{}, pagedBackSide{}
}

// end is the search part of the operator's Close.
func (s *pagedPathSearch) end() {
	s.t.end()
	s.drop()
}

// beyond reports whether level exceeds the maximum hop bound.
func (s *pagedPathSearch) beyond(level int) bool {
	return s.maxHops != shortestNoMaxHops && level > s.maxHops
}

// pushNext appends v to the next BFS level.
func (s *pagedPathSearch) pushNext(v uint64) error {
	if err := s.t.charge(&s.nextN, len(s.next)+1, pagedU64Bytes); err != nil {
		return err
	}
	s.next = append(s.next, v)
	return nil
}

// swapLevels makes the next level the frontier.
func (s *pagedPathSearch) swapLevels() {
	s.frontier, s.next = s.next, s.frontier[:0]
	s.frontierN, s.nextN = s.nextN, s.frontierN
}

// seed makes root the only frontier node.
func (s *pagedPathSearch) seed(root uint64) error {
	if err := s.t.charge(&s.frontierN, 1, pagedU64Bytes); err != nil {
		return err
	}
	s.frontier = append(s.frontier[:0], root)
	s.next = s.next[:0]
	return nil
}

// ── element predicates (rmp #3315) ──────────────────────────────────────────

// admitNode is elemFilter.admitNode with the memo's growth reserved first.
func (s *pagedPathSearch) admitNode(id uint64) (bool, error) {
	f := s.elem
	if f.node == nil {
		return true, nil
	}
	if _, memo := f.nodeMemo[id]; !memo {
		if err := s.t.reserve(pagedMapEntryBytes(9)); err != nil {
			return false, err
		}
	}
	return f.admitNode(id), nil
}

// admitArc reports whether the relationship of arc, crossed from node, and its
// far node belong to the subgraph the element predicates admit.
func (s *pagedPathSearch) admitArc(node uint64, arc pagedArc) (bool, error) {
	f := s.elem
	if f.rel != nil {
		if _, memo := f.relMemo[arc.rel]; !memo {
			if err := s.t.reserve(pagedMapEntryBytes(9)); err != nil {
				return false, err
			}
		}
		if !f.admitRel(node, arc.hop(), nil) {
			return false, nil
		}
	}
	return s.admitNode(arc.nbr)
}

// nextArc returns the next relationship of the traversal that [pagedTraversal.start] began at u;
// ok is false after the last one. With admit set, the relationships and far nodes that the element
// predicates do not admit are passed over, so a search that reads its arcs here runs over the
// admitted subgraph.
func (s *pagedPathSearch) nextArc(u uint64, admit bool) (arc pagedArc, ok bool, err error) {
	for {
		arc, ok = s.t.next()
		if !ok {
			return pagedArc{}, false, s.t.err()
		}
		if admit {
			in, err := s.admitArc(u, arc)
			if err != nil {
				return pagedArc{}, false, err
			}
			if !in {
				continue
			}
		}
		return arc, true, nil
	}
}

// ── path lists ─────────────────────────────────────────────────────────────

// listFromReversed builds the flat path list of a path from src whose hops are
// given dst-first.
func listFromReversed(src uint64, rev []hop) expr.ListValue {
	n := len(rev)
	lv := make(expr.ListValue, 1+VLEHopStride*n)
	lv[0] = expr.IntegerValue(int64(src))
	for i, h := range rev {
		writeHop(lv, n-1-i, h)
	}
	return lv
}

// writeHop writes hop h at position i of the flat path list lv.
func writeHop(lv expr.ListValue, i int, h hop) {
	dir := VLEDirForward
	if h.reversed {
		dir = VLEDirReverse
	}
	lv[1+VLEHopStride*i] = expr.IntegerValue(int64(h.fwdPos))
	lv[2+VLEHopStride*i] = expr.IntegerValue(int64(h.dstID))
	lv[3+VLEHopStride*i] = expr.IntegerValue(int64(dir))
}

// pathListBytes is the estimated heap of the flat list of an n-hop path.
func pathListBytes(n int) int64 { return int64(1+VLEHopStride*n) * pagedValueBytes }

// predList builds the path src → … → node from the single-predecessor map
// pred, followed by tail when tail is set (the closing hop of a cycle).
func (s *pagedPathSearch) predList(pred map[uint64]pagedPred, src, node uint64, tail *hop) (expr.ListValue, error) {
	s.hops = s.hops[:0]
	if tail != nil {
		if err := s.t.charge(&s.hopsN, 1, pagedHopBytes); err != nil {
			return nil, err
		}
		s.hops = append(s.hops, *tail)
	}
	for cur := node; cur != src; {
		p := pred[cur]
		if err := s.t.charge(&s.hopsN, len(s.hops)+1, pagedHopBytes); err != nil {
			return nil, err
		}
		s.hops = append(s.hops, hop{dstID: cur, fwdPos: p.rel, reversed: p.in})
		cur = p.parent
	}
	return listFromReversed(src, s.hops), nil
}

// ── shortestPath: src != dst ────────────────────────────────────────────────

// bfsPair is the single-predecessor BFS from src to dst (src != dst). With
// admit set, only the arcs and nodes the element predicates admit are crossed.
func (s *pagedPathSearch) bfsPair(src, dst uint64, admit bool) (expr.Value, bool, error) {
	if s.pred == nil {
		s.pred = make(map[uint64]pagedPred)
	}
	clear(s.pred)
	if err := s.t.charge(&s.predN, 1, pagedMapEntryBytes(pagedPredBytes)); err != nil {
		return nil, false, err
	}
	s.pred[src] = pagedPred{parent: src}
	if err := s.seed(src); err != nil {
		return nil, false, err
	}
	for level := 1; len(s.frontier) > 0; level++ {
		if err := s.t.ctx.Err(); err != nil {
			return nil, false, err
		}
		if s.beyond(level) {
			break
		}
		s.next = s.next[:0]
		for _, u := range s.frontier {
			found, err := s.bfsPairNode(u, dst, admit)
			if err != nil {
				return nil, false, err
			}
			if found {
				if level < s.minHops {
					return expr.Null, false, nil
				}
				lv, err := s.predList(s.pred, src, dst, nil)
				if err != nil {
					return nil, false, err
				}
				return lv, true, nil
			}
		}
		s.swapLevels()
	}
	return expr.Null, false, nil
}

// bfsPairNode expands u for [pagedPathSearch.bfsPair] and reports whether dst
// was discovered.
func (s *pagedPathSearch) bfsPairNode(u, dst uint64, admit bool) (bool, error) {
	s.t.start(u, s.dir)
	for {
		arc, ok := s.t.next()
		if !ok {
			break
		}
		if _, seen := s.pred[arc.nbr]; seen {
			continue
		}
		if admit {
			ok, err := s.admitArc(u, arc)
			if err != nil {
				return false, err
			}
			if !ok {
				continue
			}
		}
		if err := s.t.charge(&s.predN, len(s.pred)+1, pagedMapEntryBytes(pagedPredBytes)); err != nil {
			return false, err
		}
		s.pred[arc.nbr] = pagedPred{parent: u, rel: arc.rel, in: arc.in}
		if arc.nbr == dst {
			return true, nil
		}
		if err := s.pushNext(arc.nbr); err != nil {
			return false, err
		}
	}
	return false, s.t.err()
}

// ── shortestPath: src != dst, source tree kept across rows (rmp #3584) ──────

// pagedSourceTree is the single-predecessor BFS from one source that
// [PagedShortestPath] keeps across input rows when no predicate applies, so a
// run of rows sharing a source costs one BFS instead of one per row (portalbase
// Q087: one buyer against every Entity).
//
// It is [pagedPathSearch.bfsPair] made resumable. bfsPair is deterministic at a
// fixed snapshot: the frontier order and each node's relationship order are
// fixed, so pred[v] is set by v's first discoverer in one global discovery
// order and is never overwritten. A search that stops when it discovers dst has
// run a prefix of that order, so a row answered from a tree that has run a
// longer prefix, or that resumes where the previous row stopped, gets the same
// predecessor chain — the same path — as a fresh bfsPair. The expansion stops
// inside a node when it discovers dst, exactly as bfsPair does; the next row
// continues that node's cursor when nothing has moved it since, and otherwise
// restarts the node, whose arcs already crossed lead to nodes already in pred
// and are skipped, so the restart reproduces the same assignments.
//
// The tree is valid for one source within one Init (one snapshot); begin and a
// source change rebuild it. Its pred map and level slices are charged at their
// high-water marks, like bfsPair's, and hold at most the nodes within maxHops
// of the source — what one bfsPair row with an unreachable dst holds.
type pagedSourceTree struct {
	valid bool
	src   uint64
	// level is the BFS distance of the nodes the frontier's expansion
	// discovers; pos is the frontier index of the next node to expand.
	level int
	pos   int
	// done is set once no further node can be discovered: the frontier is
	// empty or level exceeds maxHops.
	done bool
	// parked is set when the expansion stopped inside frontier[pos] right
	// after the cursor read the arc numbered parkedReads (pagedTraversal.reads).
	parked      bool
	parkedReads int64

	pred      map[uint64]pagedPred
	frontier  []uint64
	next      []uint64
	predN     chargedLen
	frontierN chargedLen
	nextN     chargedLen
}

// treePair answers the predicate-free row (src, dst), src != dst, from the
// source tree of src, growing it until dst is discovered or the BFS ends. The
// result is the one [pagedPathSearch.bfsPair] returns for the row.
func (s *pagedPathSearch) treePair(src, dst uint64) (expr.Value, bool, error) {
	tr := &s.tree
	if !tr.valid || tr.src != src {
		if err := s.treeReset(src); err != nil {
			tr.valid = false
			return nil, false, err
		}
	}
	if _, seen := tr.pred[dst]; !seen {
		found, err := s.treeGrow(dst)
		if err != nil {
			tr.valid = false
			return nil, false, err
		}
		if !found {
			return expr.Null, false, nil
		}
	}
	lv, err := s.predList(tr.pred, src, dst, nil)
	if err != nil {
		return nil, false, err
	}
	if n := (len(lv) - 1) / VLEHopStride; n < s.minHops {
		return expr.Null, false, nil
	}
	return lv, true, nil
}

// treeReset makes the tree the empty BFS of src: src discovered, frontier
// [src], level 1.
func (s *pagedPathSearch) treeReset(src uint64) error {
	tr := &s.tree
	tr.valid, tr.src, tr.level, tr.pos, tr.done, tr.parked = true, src, 1, 0, false, false
	if tr.pred == nil {
		tr.pred = make(map[uint64]pagedPred)
	}
	clear(tr.pred)
	if err := s.t.charge(&tr.predN, 1, pagedMapEntryBytes(pagedPredBytes)); err != nil {
		return err
	}
	tr.pred[src] = pagedPred{parent: src}
	if err := s.t.charge(&tr.frontierN, 1, pagedU64Bytes); err != nil {
		return err
	}
	tr.frontier = append(tr.frontier[:0], src)
	tr.next = tr.next[:0]
	return s.treeEnterLevel()
}

// treeEnterLevel checks cancellation and the hop bound as a level starts, as
// bfsPair does at the top of each level.
func (s *pagedPathSearch) treeEnterLevel() error {
	if err := s.t.ctx.Err(); err != nil {
		return err
	}
	tr := &s.tree
	if len(tr.frontier) == 0 || s.beyond(tr.level) {
		tr.done = true
	}
	return nil
}

// treeGrow continues the source tree's BFS until it discovers dst, and reports
// whether it did; false means dst is not within the hop bound.
func (s *pagedPathSearch) treeGrow(dst uint64) (bool, error) {
	tr := &s.tree
	for !tr.done {
		for tr.pos < len(tr.frontier) {
			found, err := s.treeExpand(tr.frontier[tr.pos], dst)
			if err != nil {
				return false, err
			}
			if found {
				return true, nil // frontier[pos] stays current: it may hold more arcs
			}
			tr.pos++
		}
		tr.frontier, tr.next = tr.next, tr.frontier[:0]
		tr.frontierN, tr.nextN = tr.nextN, tr.frontierN
		tr.pos = 0
		tr.level++
		if err := s.treeEnterLevel(); err != nil {
			return false, err
		}
	}
	return false, nil
}

// treeExpand expands u, the tree's current frontier node, from where the
// previous row stopped, and reports whether dst was discovered. Every node it
// discovers, dst included, joins the next level, so a later row can continue
// past it.
func (s *pagedPathSearch) treeExpand(u, dst uint64) (bool, error) {
	tr := &s.tree
	// Continue the parked cursor only when nothing has moved it since it read
	// dst's arc; otherwise restart u, whose arcs already crossed are skipped.
	if !tr.parked || !s.t.open || s.t.node != u || s.t.reads != tr.parkedReads {
		s.t.start(u, s.dir)
	}
	tr.parked = false
	for {
		arc, ok := s.t.next()
		if !ok {
			break
		}
		if _, seen := tr.pred[arc.nbr]; seen {
			continue
		}
		if err := s.t.charge(&tr.predN, len(tr.pred)+1, pagedMapEntryBytes(pagedPredBytes)); err != nil {
			return false, err
		}
		tr.pred[arc.nbr] = pagedPred{parent: u, rel: arc.rel, in: arc.in}
		if err := s.t.charge(&tr.nextN, len(tr.next)+1, pagedU64Bytes); err != nil {
			return false, err
		}
		tr.next = append(tr.next, arc.nbr)
		if arc.nbr == dst {
			tr.parked, tr.parkedReads = true, s.t.reads
			return true, nil
		}
	}
	return false, s.t.err()
}

// cycle answers the row (src, src): the path without a relationship when the bounds allow it, else
// a shortest cycle through src. With admit set, only the arcs and nodes the element predicates
// admit are crossed; the caller has admitted src. Every search below is exact on any graph, so it is
// exact on the admitted subgraph (see shortest_path_elem.go, "Cycles").
func (s *pagedPathSearch) cycle(src uint64, admit bool) (expr.Value, bool, error) {
	switch {
	case s.minHops == 0:
		return expr.ListValue{expr.IntegerValue(int64(src))}, true, nil
	case s.undirected:
		return s.cycleBranch(src, admit)
	default:
		return s.cycleDirected(src, admit)
	}
}

// allCycles is [pagedPathSearch.cycle] for allShortestPaths: every shortest one.
func (s *pagedPathSearch) allCycles(src uint64, admit bool) ([]expr.ListValue, error) {
	switch {
	case s.minHops == 0:
		return []expr.ListValue{{expr.IntegerValue(int64(src))}}, nil
	case s.undirected:
		return s.allCycleBranch(src, admit)
	default:
		return s.allCycleDirected(src, admit)
	}
}

// ── shortestPath: directed cycle ────────────────────────────────────────────

// cycleDirected is the directed shortest-cycle search through src (#1779): the
// shortest src → m prefix followed by the first closing arc m → src that the
// prefix does not already cross.
func (s *pagedPathSearch) cycleDirected(src uint64, admit bool) (expr.Value, bool, error) {
	if s.pred == nil {
		s.pred = make(map[uint64]pagedPred)
	}
	clear(s.pred)
	if err := s.seed(src); err != nil {
		return nil, false, err
	}
	for level := 1; len(s.frontier) > 0; level++ {
		if err := s.t.ctx.Err(); err != nil {
			return nil, false, err
		}
		if s.beyond(level) {
			break
		}
		s.next = s.next[:0]
		for _, u := range s.frontier {
			closing, found, err := s.cycleDirectedNode(src, u, admit)
			if err != nil {
				return nil, false, err
			}
			if found {
				if level < s.minHops {
					return expr.Null, false, nil
				}
				tail := closing.hop()
				lv, err := s.predList(s.pred, src, u, &tail)
				if err != nil {
					return nil, false, err
				}
				return lv, true, nil
			}
		}
		s.swapLevels()
	}
	return expr.Null, false, nil
}

// cycleDirectedNode expands u for [pagedPathSearch.cycleDirected]; it returns
// the closing arc back to src when u carries one the prefix does not cross.
func (s *pagedPathSearch) cycleDirectedNode(src, u uint64, admit bool) (pagedArc, bool, error) {
	s.t.start(u, s.dir)
	for {
		arc, ok, err := s.nextArc(u, admit)
		if err != nil || !ok {
			return pagedArc{}, false, err
		}
		if arc.nbr == src {
			if !s.prefixHas(src, u, arc.rel) {
				return arc, true, nil
			}
			continue
		}
		if _, seen := s.pred[arc.nbr]; seen {
			continue
		}
		if err := s.t.charge(&s.predN, len(s.pred)+1, pagedMapEntryBytes(pagedPredBytes)); err != nil {
			return pagedArc{}, false, err
		}
		s.pred[arc.nbr] = pagedPred{parent: u, rel: arc.rel, in: arc.in}
		if err := s.pushNext(arc.nbr); err != nil {
			return pagedArc{}, false, err
		}
	}
}

// prefixHas reports whether the shortest src → node prefix crosses rel.
func (s *pagedPathSearch) prefixHas(src, node, rel uint64) bool {
	for cur := node; cur != src; {
		p := s.pred[cur]
		if p.rel == rel {
			return true
		}
		cur = p.parent
	}
	return false
}

// ── shortestPath: undirected cycle (Itai–Rodeh) ─────────────────────────────

// cycleBranch is the undirected shortest-cycle search through src (#1785); see
// [ShortestPath.bfsShortestCycleBranch] for the argument.
func (s *pagedPathSearch) cycleBranch(src uint64, admit bool) (expr.Value, bool, error) {
	if s.branches == nil {
		s.branches = make(map[uint64]pagedBranchNode)
	}
	clear(s.branches)
	if err := s.t.charge(&s.branchesN, 1, pagedMapEntryBytes(pagedBranchNodeBytes)); err != nil {
		return nil, false, err
	}
	s.branches[src] = pagedBranchNode{branch: srcBranchSentinel}

	var (
		found    bool
		bestLen  int
		wU, wV   uint64
		wArc     pagedArc
		selfLoop bool
		selfArc  pagedArc
		parallel bool
		pFirst   pagedArc
		pSecond  pagedArc
	)
	s.next = s.next[:0]
	s.t.start(src, s.dir)
	for {
		arc, ok, err := s.nextArc(src, admit)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			break
		}
		if arc.nbr == src {
			if !found || bestLen > 1 {
				found, bestLen, selfLoop, parallel, selfArc = true, 1, true, false, arc
			}
			continue
		}
		if n, ok := s.branches[arc.nbr]; ok {
			if !found || bestLen > 2 {
				found, bestLen, parallel, selfLoop = true, 2, true, false
				pFirst, pSecond = n.arc, arc
			}
			continue
		}
		if err := s.t.charge(&s.branchesN, len(s.branches)+1, pagedMapEntryBytes(pagedBranchNodeBytes)); err != nil {
			return nil, false, err
		}
		s.branches[arc.nbr] = pagedBranchNode{dist: 1, parent: src, arc: arc, branch: arc.rel}
		if err := s.pushNext(arc.nbr); err != nil {
			return nil, false, err
		}
	}
	s.swapLevels()

	for level := 1; len(s.frontier) > 0; level++ {
		if err := s.t.ctx.Err(); err != nil {
			return nil, false, err
		}
		if s.maxHops != shortestNoMaxHops && level >= s.maxHops {
			break
		}
		s.next = s.next[:0]
		for _, u := range s.frontier {
			un := s.branches[u]
			s.t.start(u, s.dir)
			for {
				arc, ok, err := s.nextArc(u, admit)
				if err != nil {
					return nil, false, err
				}
				if !ok {
					break
				}
				if arc.rel == un.arc.rel {
					continue // u's own tree arc, crossed back
				}
				vn, disc := s.branches[arc.nbr]
				if !disc {
					if err := s.t.charge(&s.branchesN, len(s.branches)+1, pagedMapEntryBytes(pagedBranchNodeBytes)); err != nil {
						return nil, false, err
					}
					s.branches[arc.nbr] = pagedBranchNode{dist: level + 1, parent: u, arc: arc, branch: un.branch}
					if err := s.pushNext(arc.nbr); err != nil {
						return nil, false, err
					}
					continue
				}
				if vn.dist == 0 {
					continue // an arc into src: covered by the seeding cases
				}
				if un.branch != vn.branch {
					if l := un.dist + vn.dist + 1; !found || l < bestLen {
						found, bestLen, wU, wV, wArc, selfLoop, parallel = true, l, u, arc.nbr, arc, false, false
					}
				}
			}
		}
		if found && 2*(level+1) > bestLen {
			break
		}
		s.swapLevels()
	}

	if !found || bestLen < s.minHops || (s.maxHops != shortestNoMaxHops && bestLen > s.maxHops) {
		return expr.Null, false, nil
	}
	switch {
	case selfLoop:
		lv := make(expr.ListValue, 1+VLEHopStride)
		lv[0] = expr.IntegerValue(int64(src))
		writeHop(lv, 0, hop{dstID: src, fwdPos: selfArc.rel})
		return lv, true, nil
	case parallel:
		m := pFirst.nbr
		lv := make(expr.ListValue, 1+2*VLEHopStride)
		lv[0] = expr.IntegerValue(int64(src))
		writeHop(lv, 0, hop{dstID: m, fwdPos: pFirst.rel, reversed: pFirst.in})
		writeHop(lv, 1, hop{dstID: src, fwdPos: pSecond.rel, reversed: !pSecond.in})
		return lv, true, nil
	default:
		return s.branchCycleList(src, wU, wV, wArc, bestLen), true, nil
	}
}

// branchCycleList builds the cycle src → … → u, u → v over join, v → … → src
// from the branch-search tree.
func (s *pagedPathSearch) branchCycleList(src, u, v uint64, join pagedArc, length int) expr.ListValue {
	lv := make(expr.ListValue, 1+VLEHopStride*length)
	lv[0] = expr.IntegerValue(int64(src))
	// Arm 1, src → u: the tree arcs from u back to src, written last to first.
	du := s.branches[u].dist
	for cur, i := u, du-1; cur != src; i-- {
		n := s.branches[cur]
		writeHop(lv, i, hop{dstID: cur, fwdPos: n.arc.rel, reversed: n.arc.in})
		cur = n.parent
	}
	writeHop(lv, du, hop{dstID: v, fwdPos: join.rel, reversed: join.in})
	// Arm 2, v → src: each tree arc crossed child → parent, against the
	// orientation it was discovered in.
	for cur, i := v, du+1; cur != src; i++ {
		n := s.branches[cur]
		writeHop(lv, i, hop{dstID: n.parent, fwdPos: n.arc.rel, reversed: !n.arc.in})
		cur = n.parent
	}
	return lv
}

// ── exhaustive search (#1786) ───────────────────────────────────────────────

// chainHas reports whether the partial path ending at chain entry idx crosses
// rel.
func (s *pagedPathSearch) chainHas(idx int, rel uint64) bool {
	for i := idx; i >= 0; {
		e := &s.chain[i]
		if e.parent < 0 {
			return false
		}
		if e.arc.rel == rel {
			return true
		}
		i = e.parent
	}
	return false
}

// chainList builds the flat path list of the partial path ending at idx.
func (s *pagedPathSearch) chainList(src uint64, idx, length int) expr.ListValue {
	lv := make(expr.ListValue, 1+VLEHopStride*length)
	lv[0] = expr.IntegerValue(int64(src))
	for i, h := idx, length-1; s.chain[i].parent >= 0; i, h = s.chain[i].parent, h-1 {
		writeHop(lv, h, s.chain[i].arc.hop())
	}
	return lv
}

// exhaustive returns the shortest src → dst paths satisfying pred, in
// non-decreasing length: the first one when all is false, every one of the
// minimum satisfying length otherwise. f, when non-nil, restricts the
// enumeration to the subgraph the element predicates admit, and pred is then
// the remaining whole-path conjuncts (nil accepts every candidate).
func (s *pagedPathSearch) exhaustive(src, dst uint64, inputRow Row, f *elemFilter, pred func(Row) (bool, error), all bool) ([]expr.ListValue, error) {
	// With f set, s.elem is f: the admission helpers read it from there.
	if f != nil {
		ok, err := s.admitNode(src)
		if err != nil || !ok {
			return nil, err
		}
	}
	if src == dst && s.minHops == 0 {
		cand := expr.ListValue{expr.IntegerValue(int64(src))}
		ok, err := testPathCandidate(pred, inputRow, cand)
		if err != nil {
			return nil, err
		}
		if ok {
			return []expr.ListValue{cand}, nil
		}
	}
	s.chain = s.chain[:0]
	if err := s.t.charge(&s.chainN, 1, pagedChainEntryBytes); err != nil {
		return nil, err
	}
	s.chain = append(s.chain, pagedChainEntry{node: src, parent: -1})
	if err := s.t.charge(&s.chainFrN, 1, pagedIntBytes); err != nil {
		return nil, err
	}
	s.chainFr = append(s.chainFr[:0], 0)

	effMax := s.maxHops
	if effMax == shortestNoMaxHops {
		effMax = defaultMaxUnboundedHops
	}
	var out []expr.ListValue
	iter := 0
	for level := 1; len(s.chainFr) > 0 && level <= effMax; level++ {
		s.chainNext = s.chainNext[:0]
		for _, idx := range s.chainFr {
			node := s.chain[idx].node
			s.t.start(node, s.dir)
			for {
				arc, ok := s.t.next()
				if !ok {
					break
				}
				iter++
				s.totalEdges++
				if iter > s.maxEdges || s.totalEdges > s.maxTotalEdges {
					return nil, ErrVarLenCapExceeded
				}
				if iter&(1024-1) == 0 {
					if err := s.t.ctx.Err(); err != nil {
						return nil, err
					}
				}
				if s.chainHas(idx, arc.rel) {
					continue
				}
				if f != nil {
					ok, err := s.admitArc(node, arc)
					if err != nil {
						return nil, err
					}
					if !ok {
						continue
					}
				}
				if err := s.t.charge(&s.chainN, len(s.chain)+1, pagedChainEntryBytes); err != nil {
					return nil, err
				}
				s.chain = append(s.chain, pagedChainEntry{node: arc.nbr, arc: arc, parent: idx})
				ni := len(s.chain) - 1
				if arc.nbr == dst && level >= s.minHops {
					if err := s.t.reserve(pathListBytes(level)); err != nil {
						return nil, err
					}
					cand := s.chainList(src, ni, level)
					ok, err := testPathCandidate(pred, inputRow, cand)
					if err != nil {
						return nil, err
					}
					if ok {
						if !all {
							return []expr.ListValue{cand}, nil
						}
						if err := s.t.reserve(pagedValueBytes); err != nil {
							return nil, err
						}
						out = append(out, cand)
					}
				}
				if len(out) == 0 {
					if err := s.t.charge(&s.chainNxN, len(s.chainNext)+1, pagedIntBytes); err != nil {
						return nil, err
					}
					s.chainNext = append(s.chainNext, ni)
				}
			}
			if err := s.t.err(); err != nil {
				return nil, err
			}
		}
		if len(out) > 0 {
			break
		}
		s.chainFr, s.chainNext = s.chainNext, s.chainFr[:0]
		s.chainFrN, s.chainNxN = s.chainNxN, s.chainFrN
	}
	return out, nil
}

// ── allShortestPaths ────────────────────────────────────────────────────────

// linkPred prepends predecessor p to node v's list in the arena.
func (s *pagedPathSearch) linkPred(v uint64, n pagedLevelNode, p pagedPred) error {
	if err := s.t.charge(&s.linksN, len(s.links)+1, pagedPredLinkBytes); err != nil {
		return err
	}
	s.links = append(s.links, pagedPredLink{pred: p, next: n.head})
	n.head = len(s.links) - 1
	s.levels[v] = n
	return nil
}

// resetLevels clears the multi-predecessor structures.
func (s *pagedPathSearch) resetLevels() {
	if s.levels == nil {
		s.levels = make(map[uint64]pagedLevelNode)
	}
	clear(s.levels)
	s.links = s.links[:0]
}

// setLevel records node v at distance d with no predecessor yet.
func (s *pagedPathSearch) setLevel(v uint64, d int) (pagedLevelNode, error) {
	if err := s.t.charge(&s.levelsN, len(s.levels)+1, pagedMapEntryBytes(pagedLevelNodeBytes)); err != nil {
		return pagedLevelNode{}, err
	}
	n := pagedLevelNode{dist: d, head: -1}
	s.levels[v] = n
	return n, nil
}

// allPair is the multi-predecessor BFS from src to dst (src != dst) and the
// enumeration of every shortest path.
func (s *pagedPathSearch) allPair(src, dst uint64, admit bool) ([]expr.ListValue, error) {
	s.resetLevels()
	if _, err := s.setLevel(src, 0); err != nil {
		return nil, err
	}
	if err := s.seed(src); err != nil {
		return nil, err
	}
	foundLevel := -1
	for level := 1; len(s.frontier) > 0; level++ {
		if err := s.t.ctx.Err(); err != nil {
			return nil, err
		}
		if foundLevel != -1 || s.beyond(level) {
			break
		}
		s.next = s.next[:0]
		for _, u := range s.frontier {
			found, err := s.allPairNode(u, dst, level, admit)
			if err != nil {
				return nil, err
			}
			if found {
				foundLevel = level
			}
		}
		s.swapLevels()
	}
	if foundLevel == -1 || foundLevel < s.minHops {
		return nil, nil
	}
	return s.enumerate(src, dst, s.levels[dst].head, nil)
}

// allPairNode expands u at level for [pagedPathSearch.allPair] and reports
// whether dst was reached.
func (s *pagedPathSearch) allPairNode(u, dst uint64, level int, admit bool) (bool, error) {
	found := false
	s.t.start(u, s.dir)
	for {
		arc, ok := s.t.next()
		if !ok {
			break
		}
		n, visited := s.levels[arc.nbr]
		if visited && n.dist < level {
			continue
		}
		if admit {
			ok, err := s.admitArc(u, arc)
			if err != nil {
				return false, err
			}
			if !ok {
				continue
			}
		}
		if !visited {
			var err error
			if n, err = s.setLevel(arc.nbr, level); err != nil {
				return false, err
			}
			if err := s.pushNext(arc.nbr); err != nil {
				return false, err
			}
		}
		if err := s.linkPred(arc.nbr, n, pagedPred{parent: u, rel: arc.rel, in: arc.in}); err != nil {
			return false, err
		}
		if arc.nbr == dst {
			found = true
		}
	}
	return found, s.t.err()
}

// enumerate walks the predecessor lists from end back to src, starting with the
// list whose head is head, and returns one path list per complete walk. tail,
// when set, is the closing hop of a cycle, already placed last; a walk that
// would cross a relationship twice is dropped (edge simplicity).
func (s *pagedPathSearch) enumerate(src, end uint64, head int, tail *hop) ([]expr.ListValue, error) {
	var out []expr.ListValue
	s.hops = s.hops[:0]
	if tail != nil {
		if err := s.t.charge(&s.hopsN, 1, pagedHopBytes); err != nil {
			return nil, err
		}
		s.hops = append(s.hops, *tail)
	}
	base := len(s.hops)
	if err := s.t.charge(&s.framesN, 1, pagedDFSFrameBytes); err != nil {
		return nil, err
	}
	s.frames = append(s.frames[:0], pagedDFSFrame{node: end, link: head})
	iter := 0
	for len(s.frames) > 0 {
		iter++
		if iter&(1024-1) == 0 {
			if err := s.t.ctx.Err(); err != nil {
				return nil, err
			}
		}
		top := &s.frames[len(s.frames)-1]
		if top.node == src {
			if err := s.t.reserve(pathListBytes(len(s.hops)) + pagedValueBytes); err != nil {
				return nil, err
			}
			out = append(out, listFromReversed(src, s.hops))
			s.popFrame(base)
			continue
		}
		if top.link < 0 {
			s.popFrame(base)
			continue
		}
		l := s.links[top.link]
		top.link = l.next
		if s.hopsHas(l.pred.rel) {
			continue
		}
		if err := s.t.charge(&s.hopsN, len(s.hops)+1, pagedHopBytes); err != nil {
			return nil, err
		}
		s.hops = append(s.hops, hop{dstID: top.node, fwdPos: l.pred.rel, reversed: l.pred.in})
		if err := s.t.charge(&s.framesN, len(s.frames)+1, pagedDFSFrameBytes); err != nil {
			return nil, err
		}
		parent := l.pred.parent
		s.frames = append(s.frames, pagedDFSFrame{node: parent, link: s.levels[parent].head})
	}
	return out, nil
}

// popFrame removes the top frame and the hop that entered it. While frames
// remain, the walk holds one hop per frame above the first, after the base hops
// that were present before it began.
func (s *pagedPathSearch) popFrame(base int) {
	s.frames = s.frames[:len(s.frames)-1]
	if len(s.frames) > 0 {
		s.hops = s.hops[:base+len(s.frames)-1]
	}
}

// hopsHas reports whether the walk's hops already cross rel.
func (s *pagedPathSearch) hopsHas(rel uint64) bool {
	for _, h := range s.hops {
		if h.fwdPos == rel {
			return true
		}
	}
	return false
}

// allCycleDirected enumerates every shortest directed cycle through src
// (#1779): all closing arcs m → src found at the minimum closing level, each
// with every shortest src → m prefix.
func (s *pagedPathSearch) allCycleDirected(src uint64, admit bool) ([]expr.ListValue, error) {
	s.resetLevels()
	if err := s.seed(src); err != nil {
		return nil, err
	}
	var closings []pagedPred
	closeLevel := -1
	for level := 1; len(s.frontier) > 0; level++ {
		if err := s.t.ctx.Err(); err != nil {
			return nil, err
		}
		if (closeLevel != -1 && level > closeLevel) || s.beyond(level) {
			break
		}
		s.next = s.next[:0]
		for _, u := range s.frontier {
			s.t.start(u, s.dir)
			for {
				arc, ok, err := s.nextArc(u, admit)
				if err != nil {
					return nil, err
				}
				if !ok {
					break
				}
				if arc.nbr == src {
					if closeLevel == -1 {
						closeLevel = level
					}
					if level == closeLevel {
						if err := s.t.reserve(pagedPredBytes); err != nil {
							return nil, err
						}
						closings = append(closings, pagedPred{parent: u, rel: arc.rel, in: arc.in})
					}
					continue
				}
				n, visited := s.levels[arc.nbr]
				if visited && n.dist < level {
					continue
				}
				if !visited {
					var err error
					if n, err = s.setLevel(arc.nbr, level); err != nil {
						return nil, err
					}
					if err := s.pushNext(arc.nbr); err != nil {
						return nil, err
					}
				}
				if err := s.linkPred(arc.nbr, n, pagedPred{parent: u, rel: arc.rel, in: arc.in}); err != nil {
					return nil, err
				}
			}
		}
		s.swapLevels()
	}
	if closeLevel == -1 || closeLevel < s.minHops {
		return nil, nil
	}
	var out []expr.ListValue
	for _, c := range closings {
		tail := hop{dstID: src, fwdPos: c.rel, reversed: c.in}
		head := -1
		if c.parent != src {
			head = s.levels[c.parent].head
		}
		paths, err := s.enumerate(src, c.parent, head, &tail)
		if err != nil {
			return nil, err
		}
		out = append(out, paths...)
	}
	return out, nil
}

// pagedCycleStep is one hop of an undirected cycle: from → to over rel, reversed
// when it runs against the relationship's stored direction.
type pagedCycleStep struct {
	from, to, rel uint64
	reversed      bool
}

// pagedCycleStepBytes is the size of one [pagedCycleStep].
const pagedCycleStepBytes = 32

// pagedArmPred is one shortest tree arc into a node of the multi-predecessor
// branch search.
type pagedArmPred struct {
	parent uint64
	arc    pagedArc
}

// pagedWitness is a branch collision u → v over arc, closing a cycle of length
// l.
type pagedWitness struct {
	u, v uint64
	arc  pagedArc
	l    int
}

// allCycleBranch enumerates every shortest undirected relationship-unique cycle
// through src (#1785); see [AllShortestPaths.bfsAllShortestCycleBranch] for the
// argument. Its structures are per search and reserved as they grow.
func (s *pagedPathSearch) allCycleBranch(src uint64, admit bool) ([]expr.ListValue, error) {
	c, err := newPagedCycleSearch(s, src, admit)
	if err != nil {
		return nil, err
	}
	if err := c.seed(); err != nil {
		return nil, err
	}
	s.swapLevels()
	for level := 1; len(s.frontier) > 0; level++ {
		if err := s.t.ctx.Err(); err != nil {
			return nil, err
		}
		if s.maxHops != shortestNoMaxHops && level >= s.maxHops {
			break
		}
		s.next = s.next[:0]
		if err := c.expandLevel(level); err != nil {
			return nil, err
		}
		if c.bestLen != -1 && 2*(level+1)-1 >= c.bestLen {
			break
		}
		s.swapLevels()
	}
	if c.bestLen == -1 || c.bestLen < s.minHops || (s.maxHops != shortestNoMaxHops && c.bestLen > s.maxHops) {
		return nil, nil
	}
	if err := c.assemble(); err != nil {
		return nil, err
	}
	return c.out, nil
}

// pagedCycleSearch is the per-search state of
// [pagedPathSearch.allCycleBranch]: every node's distance, all its shortest
// tree arcs and the branch tags they carry, the collisions found and the cycles
// assembled.
type pagedCycleSearch struct {
	s         *pagedPathSearch
	src       uint64
	admit     bool // cross only what the element predicates admit
	dist      map[uint64]int
	apreds    map[uint64][]pagedArmPred
	tags      map[uint64]map[uint64]struct{}
	srcTags   map[uint64]struct{}
	bundleOf  map[uint64]int
	witnesses []pagedWitness
	selfLoops []pagedArc
	// bundles groups the source's arcs by neighbour: k >= 2 relationships
	// between src and m close k*(k-1) ordered 2-cycles (#3323).
	bundles [][]pagedArc
	bestLen int
	out     []expr.ListValue
	seen    map[string]struct{}
	iter    int
}

// newPagedCycleSearch returns the state of one search from src, its initial
// maps reserved.
func newPagedCycleSearch(s *pagedPathSearch, src uint64, admit bool) (*pagedCycleSearch, error) {
	if err := s.t.reserve(2*pagedMapEntryBytes(16) + pagedMapEntryBytes(8)); err != nil {
		return nil, err
	}
	return &pagedCycleSearch{
		s:        s,
		src:      src,
		admit:    admit,
		dist:     map[uint64]int{src: 0},
		apreds:   map[uint64][]pagedArmPred{},
		tags:     map[uint64]map[uint64]struct{}{},
		srcTags:  map[uint64]struct{}{srcBranchSentinel: {}},
		bundleOf: map[uint64]int{},
		seen:     map[string]struct{}{},
		bestLen:  -1,
	}, nil
}

// tagsOf returns the branch tags of node n.
func (c *pagedCycleSearch) tagsOf(n uint64) map[uint64]struct{} {
	if n == c.src {
		return c.srcTags
	}
	return c.tags[n]
}

// collides reports whether some arm into a and some arm into b carry different
// branch tags, so that an arc between them can close a cycle.
func (c *pagedCycleSearch) collides(a, b uint64) bool {
	for x := range c.tagsOf(a) {
		for y := range c.tagsOf(b) {
			if x != y {
				return true
			}
		}
	}
	return false
}

// addTags adds the branch tags of u to v.
func (c *pagedCycleSearch) addTags(v, u uint64) error {
	for t := range c.tagsOf(u) {
		if _, ok := c.tags[v][t]; ok {
			continue
		}
		if err := c.s.t.reserve(pagedMapEntryBytes(8)); err != nil {
			return err
		}
		c.tags[v][t] = struct{}{}
	}
	return nil
}

// improve records a cycle length l.
func (c *pagedCycleSearch) improve(l int) {
	if c.bestLen == -1 || l < c.bestLen {
		c.bestLen = l
	}
}

// seed reads the source's arcs: self-loops (length 1), parallel bundles
// (length 2) and the level-1 nodes, each tagged with its own branch.
func (c *pagedCycleSearch) seed() error {
	s := c.s
	s.next = s.next[:0]
	s.t.start(c.src, s.dir)
	for {
		arc, ok, err := s.nextArc(c.src, c.admit)
		if err != nil || !ok {
			return err
		}
		if arc.nbr == c.src {
			if err := s.t.reserve(pagedArcBytes); err != nil {
				return err
			}
			c.selfLoops = append(c.selfLoops, arc)
			c.improve(1)
			continue
		}
		if b, ok := c.bundleOf[arc.nbr]; ok {
			if err := s.t.reserve(pagedArcBytes); err != nil {
				return err
			}
			c.bundles[b] = append(c.bundles[b], arc)
			c.improve(2)
			continue
		}
		if err := s.t.reserve(pagedMapEntryBytes(16) + 2*pagedMapEntryBytes(32) + pagedMapEntryBytes(8) + 2*pagedArcBytes + 48); err != nil {
			return err
		}
		c.bundleOf[arc.nbr] = len(c.bundles)
		c.bundles = append(c.bundles, []pagedArc{arc})
		c.dist[arc.nbr] = 1
		c.tags[arc.nbr] = map[uint64]struct{}{arc.rel: {}}
		c.apreds[arc.nbr] = []pagedArmPred{{parent: c.src, arc: arc}}
		if err := s.pushNext(arc.nbr); err != nil {
			return err
		}
	}
}

// expandLevel expands every frontier node at level: it discovers the nodes of
// level+1, merges every further shortest arm into them and records every
// branch collision.
func (c *pagedCycleSearch) expandLevel(level int) error {
	s := c.s
	for _, u := range s.frontier {
		s.t.start(u, s.dir)
		for {
			arc, ok, err := s.nextArc(u, c.admit)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			if err := c.visit(u, arc, level); err != nil {
				return err
			}
		}
	}
	return nil
}

// visit handles the arc from u (at level) for [pagedCycleSearch.expandLevel].
func (c *pagedCycleSearch) visit(u uint64, arc pagedArc, level int) error {
	s := c.s
	v := arc.nbr
	vDist, disc := c.dist[v]
	switch {
	case !disc:
		if err := s.t.reserve(pagedMapEntryBytes(16) + 2*pagedMapEntryBytes(32) + pagedArcBytes + 48); err != nil {
			return err
		}
		c.dist[v] = level + 1
		c.tags[v] = map[uint64]struct{}{}
		if err := c.addTags(v, u); err != nil {
			return err
		}
		c.apreds[v] = []pagedArmPred{{parent: u, arc: arc}}
		return s.pushNext(v)
	case vDist == level+1:
		if err := s.t.reserve(48); err != nil {
			return err
		}
		c.apreds[v] = append(c.apreds[v], pagedArmPred{parent: u, arc: arc})
		return c.addTags(v, u)
	case v == c.src || vDist == 0:
		return nil // an arc into src: covered by the seeding cases
	case c.collides(u, v):
		if err := s.t.reserve(56); err != nil {
			return err
		}
		w := pagedWitness{u: u, v: v, arc: arc, l: c.dist[u] + vDist + 1}
		c.witnesses = append(c.witnesses, w)
		c.improve(w.l)
	}
	return nil
}

// assemble emits every cycle of length bestLen, de-duplicated by its ordered
// relationship sequence.
func (c *pagedCycleSearch) assemble() error {
	src := c.src
	switch c.bestLen {
	case 1:
		for _, a := range c.selfLoops {
			if err := c.emit([]pagedCycleStep{{from: src, to: src, rel: a.rel}}); err != nil {
				return err
			}
		}
	case 2:
		for _, b := range c.bundles {
			if err := c.emitBundle(b); err != nil {
				return err
			}
		}
	default:
		for _, w := range c.witnesses {
			if w.l != c.bestLen {
				continue
			}
			if err := c.emitWitness(w); err != nil {
				return err
			}
		}
	}
	return nil
}

// emitBundle emits the ordered 2-cycles of one parallel bundle: src → m over
// one relationship, back over another, both orientations.
func (c *pagedCycleSearch) emitBundle(b []pagedArc) error {
	m := b[0].nbr
	for i := range b {
		for j := range b {
			if i == j {
				continue
			}
			steps := []pagedCycleStep{
				{from: c.src, to: m, rel: b[i].rel, reversed: b[i].in},
				{from: m, to: c.src, rel: b[j].rel, reversed: !b[j].in},
			}
			if err := c.emit(steps); err != nil {
				return err
			}
		}
	}
	return nil
}

// emitWitness emits every cycle the collision w closes: each pair of shortest
// arms into its endpoints that are node- and relationship-disjoint.
func (c *pagedCycleSearch) emitWitness(w pagedWitness) error {
	s := c.s
	armsU, err := s.arms(c.apreds, c.src, w.u)
	if err != nil {
		return err
	}
	armsV, err := s.arms(c.apreds, c.src, w.v)
	if err != nil {
		return err
	}
	for _, au := range armsU {
		for _, av := range armsV {
			steps, ok, err := s.joinArms(au, av, w)
			if err != nil {
				return err
			}
			if ok {
				if err := c.emit(steps); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// emit appends the path list of the cycle steps unless the same oriented cycle
// was emitted before.
func (c *pagedCycleSearch) emit(steps []pagedCycleStep) error {
	s := c.s
	c.iter++
	if c.iter&(1024-1) == 0 {
		if err := s.t.ctx.Err(); err != nil {
			return err
		}
	}
	key := pagedCycleKey(steps)
	if _, dup := c.seen[key]; dup {
		return nil
	}
	if err := s.t.reserve(pagedMapEntryBytes(16) + int64(len(key)) + pathListBytes(len(steps)) + pagedValueBytes); err != nil {
		return err
	}
	c.seen[key] = struct{}{}
	lv := make(expr.ListValue, 1+VLEHopStride*len(steps))
	lv[0] = expr.IntegerValue(int64(c.src))
	for i, st := range steps {
		writeHop(lv, i, hop{dstID: st.to, fwdPos: st.rel, reversed: st.reversed})
	}
	c.out = append(c.out, lv)
	return nil
}

// arms returns every shortest src → target path of the multi-predecessor tree,
// in src-first order, each step oriented as its tree arc was discovered.
func (s *pagedPathSearch) arms(apreds map[uint64][]pagedArmPred, src, target uint64) ([][]pagedCycleStep, error) {
	if target == src {
		return [][]pagedCycleStep{nil}, nil
	}
	type frame struct {
		node  uint64
		steps []pagedCycleStep // child → parent order
	}
	var out [][]pagedCycleStep
	stack := []frame{{node: target}}
	for len(stack) > 0 {
		if err := s.t.ctx.Err(); err != nil {
			return nil, err
		}
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if top.node == src {
			n := len(top.steps)
			if err := s.t.reserve(int64(n)*pagedCycleStepBytes + 24); err != nil {
				return nil, err
			}
			steps := make([]pagedCycleStep, n)
			for i := range n {
				steps[i] = top.steps[n-1-i]
			}
			out = append(out, steps)
			continue
		}
		for _, p := range apreds[top.node] {
			if err := s.t.reserve(int64(len(top.steps)+1)*pagedCycleStepBytes + 32); err != nil {
				return nil, err
			}
			ns := make([]pagedCycleStep, len(top.steps)+1)
			copy(ns, top.steps)
			ns[len(top.steps)] = pagedCycleStep{from: p.parent, to: top.node, rel: p.arc.rel, reversed: p.arc.in}
			stack = append(stack, frame{node: p.parent, steps: ns})
		}
	}
	return out, nil
}

// joinArms joins arm au (src → u), the witness arc u → v and arm av (src → v)
// crossed back to src into one cycle. ok is false when the arms share a node
// other than src or a relationship, or when either arm crosses the witness
// arc: the cycle would not be relationship-unique and node-simple.
func (s *pagedPathSearch) joinArms(au, av []pagedCycleStep, w pagedWitness) ([]pagedCycleStep, bool, error) {
	for _, a := range au {
		if a.rel == w.arc.rel || a.to == w.v {
			return nil, false, nil
		}
		for _, b := range av {
			if a.rel == b.rel || (a.to == b.to && a.to != w.u) {
				return nil, false, nil
			}
		}
	}
	for _, b := range av {
		if b.rel == w.arc.rel || b.to == w.u {
			return nil, false, nil
		}
	}
	n := len(au) + 1 + len(av)
	if err := s.t.reserve(int64(n)*pagedCycleStepBytes + 24); err != nil {
		return nil, false, err
	}
	steps := make([]pagedCycleStep, 0, n)
	steps = append(steps, au...)
	steps = append(steps, pagedCycleStep{from: w.u, to: w.v, rel: w.arc.rel, reversed: w.arc.in})
	for i := len(av) - 1; i >= 0; i-- {
		b := av[i]
		steps = append(steps, pagedCycleStep{from: b.to, to: b.from, rel: b.rel, reversed: !b.reversed})
	}
	return steps, true, nil
}

// pagedCycleKey is the de-duplication key of an oriented cycle: its ordered
// relationship ids.
func pagedCycleKey(steps []pagedCycleStep) string {
	b := make([]byte, 0, len(steps)*8)
	for _, st := range steps {
		r := st.rel
		for range 8 {
			b = append(b, byte(r))
			r >>= 8
		}
	}
	return string(b)
}

// pagedArcBytes is the size of one [pagedArc].
const pagedArcBytes = 24

// ─────────────────────────────────────────────────────────────────────────────
// PagedShortestPath
// ─────────────────────────────────────────────────────────────────────────────

// PagedShortestPath is a Volcano pipeline operator that, for each input row,
// finds one shortest path from the node in srcCol to the node in dstCol over
// the paged engine and emits the row followed by the flat path list (Null for
// an OPTIONAL MATCH without a path; no row for a MATCH).
//
// PagedShortestPath is NOT safe for concurrent use; it is driven by one
// goroutine.
type PagedShortestPath struct {
	input  Operator
	s      pagedPathSearch
	outBuf []expr.Value
	pull   Row
}

// NewPagedShortestPath returns the shortestPath operator over src for the hop
// direction dir and the relationship type names types (empty accepts every
// type). It has a minimum length of 1, no maximum and no predicate; see the
// With* methods.
func NewPagedShortestPath(input Operator, src PagedSource, types []string, dir Direction, srcCol, dstCol int) *PagedShortestPath {
	return &PagedShortestPath{input: input, s: newPagedPathSearch(src, types, dir, srcCol, dstCol)}
}

// WithHopBounds sets the accepted path-length window; see
// [ShortestPath.WithHopBounds]. It returns op for chaining.
func (op *PagedShortestPath) WithHopBounds(minHops, maxHops int) *PagedShortestPath {
	op.s.minHops, op.s.maxHops = minHops, maxHops
	return op
}

// WithOptional selects the OPTIONAL MATCH no-path behaviour; see
// [ShortestPath.WithOptional]. It returns op for chaining.
func (op *PagedShortestPath) WithOptional(optional bool) *PagedShortestPath {
	op.s.optional = optional
	return op
}

// WithPathPredicate fuses a whole-path predicate; see
// [ShortestPath.WithPathPredicate]. It returns op for chaining.
func (op *PagedShortestPath) WithPathPredicate(pred func(Row) (bool, error)) *PagedShortestPath {
	op.s.pathPred = pred
	return op
}

// WithElementPredicates configures per-element pruning; see
// [ShortestPath.WithElementPredicates]. It returns op for chaining.
func (op *PagedShortestPath) WithElementPredicates(node, rel, rest func(Row) (bool, error)) *PagedShortestPath {
	op.s.elem = newElemFilter(node, rel, rest)
	return op
}

// WithWorkBudget overrides the exhaustive search's traversal caps; see
// [ShortestPath.WithWorkBudget]. It returns op for chaining.
func (op *PagedShortestPath) WithWorkBudget(maxPerRow, maxTotal int) *PagedShortestPath {
	if maxPerRow > 0 {
		op.s.maxEdges = maxPerRow
	}
	if maxTotal > 0 {
		op.s.maxTotalEdges = maxTotal
	}
	return op
}

// Init captures the reader's snapshot, resolves the type names, binds the
// memory account and initialises the input.
func (op *PagedShortestPath) Init(ctx context.Context) error {
	if err := op.s.begin(ctx); err != nil {
		return err
	}
	return op.input.Init(ctx)
}

// Next emits one row per input row with a path (or, OPTIONAL, without one).
func (op *PagedShortestPath) Next(out *Row) (bool, error) {
	for {
		if err := op.s.t.ctx.Err(); err != nil {
			return false, err
		}
		row, ok, err := nextRow(op.input, &op.pull)
		if err != nil || !ok {
			return false, err
		}
		path, found, err := op.search(row)
		op.s.t.releaseSearch()
		if err != nil {
			return false, err
		}
		if !found {
			if !op.s.optional {
				continue
			}
			path = expr.Null
		}
		*out = appendValue(&op.outBuf, row, path)
		return true, nil
	}
}

// search answers one input row.
func (op *PagedShortestPath) search(row Row) (expr.Value, bool, error) {
	s := &op.s
	src, dst, valid := extractEndpoints(row, s.srcCol, s.dstCol)
	if !valid {
		return expr.Null, false, nil
	}
	switch {
	case s.elem != nil:
		return op.pruned(src, dst, row)
	case s.pathPred != nil:
		return firstPath(s.exhaustive(src, dst, row, nil, s.pathPred, false))
	default:
		return op.plain(src, dst)
	}
}

// plain is the search without a predicate.
func (op *PagedShortestPath) plain(src, dst uint64) (expr.Value, bool, error) {
	if src != dst {
		return op.s.pair(src, dst)
	}
	return op.s.cycle(src, false)
}

// pruned is the search with per-element predicates; see
// [ShortestPath.prunedShortestPath].
func (op *PagedShortestPath) pruned(src, dst uint64, row Row) (expr.Value, bool, error) {
	s := &op.s
	f := s.elem
	f.reset(row)
	path := expr.Value(expr.Null)
	var (
		found bool
		err   error
	)
	if f.rest == nil && s.minHops <= 1 {
		var okSrc, okDst bool
		if okSrc, err = s.admitNode(src); err == nil && okSrc {
			okDst, err = s.admitNode(dst)
		}
		if err != nil {
			return nil, false, err
		}
		switch {
		case !okSrc || !okDst:
		case src == dst:
			path, found, err = s.cycle(src, true)
		default:
			path, found, err = s.admittedPair(src, dst)
		}
	} else {
		path, found, err = firstPath(s.exhaustive(src, dst, row, f, f.rest, false))
	}
	if f.err != nil {
		f.err = nil
		return firstPath(s.exhaustive(src, dst, row, nil, s.pathPred, false))
	}
	return path, found, err
}

// firstPath adapts the exhaustive search's result to the single-path form.
func firstPath(paths []expr.ListValue, err error) (expr.Value, bool, error) {
	if err != nil {
		return nil, false, err
	}
	if len(paths) == 0 {
		return expr.Null, false, nil
	}
	return paths[0], true, nil
}

// storageAccesses reports the relationships the operator read (rmp #2761).
func (op *PagedShortestPath) storageAccesses() int64 { return op.s.t.reads }

// Close returns the cursor and every reserved byte, then closes the input.
func (op *PagedShortestPath) Close() error {
	op.s.end()
	op.outBuf = nil
	return op.input.Close()
}

// ─────────────────────────────────────────────────────────────────────────────
// PagedAllShortestPaths
// ─────────────────────────────────────────────────────────────────────────────

// PagedAllShortestPaths is a Volcano pipeline operator that, for each input
// row, finds every shortest path from the node in srcCol to the node in dstCol
// over the paged engine and emits one row per path (one Null-path row for an
// OPTIONAL MATCH without a path; none for a MATCH).
//
// PagedAllShortestPaths is NOT safe for concurrent use; it is driven by one
// goroutine.
type PagedAllShortestPaths struct {
	input       Operator
	s           pagedPathSearch
	inputRow    Row
	pending     []expr.ListValue
	pendingIdx  int
	pendingNull bool
	inputEOS    bool
	outBuf      []expr.Value
	pull        Row
}

// NewPagedAllShortestPaths returns the allShortestPaths operator over src; see
// [NewPagedShortestPath] for the parameters and defaults.
func NewPagedAllShortestPaths(input Operator, src PagedSource, types []string, dir Direction, srcCol, dstCol int) *PagedAllShortestPaths {
	return &PagedAllShortestPaths{input: input, s: newPagedPathSearch(src, types, dir, srcCol, dstCol)}
}

// WithHopBounds sets the accepted path-length window. It returns op for
// chaining.
func (op *PagedAllShortestPaths) WithHopBounds(minHops, maxHops int) *PagedAllShortestPaths {
	op.s.minHops, op.s.maxHops = minHops, maxHops
	return op
}

// WithOptional selects the OPTIONAL MATCH no-path behaviour. It returns op for
// chaining.
func (op *PagedAllShortestPaths) WithOptional(optional bool) *PagedAllShortestPaths {
	op.s.optional = optional
	return op
}

// WithPathPredicate fuses a whole-path predicate. It returns op for chaining.
func (op *PagedAllShortestPaths) WithPathPredicate(pred func(Row) (bool, error)) *PagedAllShortestPaths {
	op.s.pathPred = pred
	return op
}

// WithElementPredicates configures per-element pruning. It returns op for
// chaining.
func (op *PagedAllShortestPaths) WithElementPredicates(node, rel, rest func(Row) (bool, error)) *PagedAllShortestPaths {
	op.s.elem = newElemFilter(node, rel, rest)
	return op
}

// WithWorkBudget overrides the exhaustive search's traversal caps. It returns
// op for chaining.
func (op *PagedAllShortestPaths) WithWorkBudget(maxPerRow, maxTotal int) *PagedAllShortestPaths {
	if maxPerRow > 0 {
		op.s.maxEdges = maxPerRow
	}
	if maxTotal > 0 {
		op.s.maxTotalEdges = maxTotal
	}
	return op
}

// Init captures the reader's snapshot, resolves the type names, binds the
// memory account and initialises the input.
func (op *PagedAllShortestPaths) Init(ctx context.Context) error {
	if err := op.s.begin(ctx); err != nil {
		return err
	}
	op.s.takeArena()
	op.pending = nil
	op.pendingIdx = 0
	op.pendingNull = false
	op.inputRow = op.inputRow[:0]
	op.inputEOS = false
	return op.input.Init(ctx)
}

// Next emits one row per shortest path per input row.
func (op *PagedAllShortestPaths) Next(out *Row) (bool, error) {
	for {
		if err := op.s.t.ctx.Err(); err != nil {
			return false, err
		}
		if op.pendingIdx < len(op.pending) {
			p := op.pending[op.pendingIdx]
			op.pendingIdx++
			*out = appendValue(&op.outBuf, op.inputRow, p)
			return true, nil
		}
		if op.pendingNull {
			op.pendingNull = false
			*out = appendValue(&op.outBuf, op.inputRow, expr.Null)
			return true, nil
		}
		if op.inputEOS {
			return false, nil
		}
		// The previous row's paths have all been handed on.
		op.pending = nil
		op.pendingIdx = 0
		op.s.t.releaseSearch()
		row, ok, err := nextRow(op.input, &op.pull)
		if err != nil {
			return false, err
		}
		if !ok {
			op.inputEOS = true
			return false, nil
		}
		op.inputRow = append(op.inputRow[:0], row...)
		paths, err := op.search(op.inputRow)
		if err != nil {
			return false, err
		}
		op.pending = paths
		op.pendingNull = len(paths) == 0 && op.s.optional
	}
}

// search answers one input row.
func (op *PagedAllShortestPaths) search(row Row) ([]expr.ListValue, error) {
	s := &op.s
	src, dst, valid := extractEndpoints(row, s.srcCol, s.dstCol)
	if !valid {
		return nil, nil
	}
	switch {
	case s.elem != nil:
		return op.pruned(src, dst, row)
	case s.pathPred != nil:
		return s.exhaustive(src, dst, row, nil, s.pathPred, true)
	case src != dst:
		return s.allPair(src, dst, false)
	default:
		return s.allCycles(src, false)
	}
}

// pruned is the search with per-element predicates; see
// [AllShortestPaths.prunedAllShortest].
func (op *PagedAllShortestPaths) pruned(src, dst uint64, row Row) ([]expr.ListValue, error) {
	s := &op.s
	f := s.elem
	f.reset(row)
	var (
		paths []expr.ListValue
		err   error
	)
	if f.rest == nil && s.minHops <= 1 {
		var okSrc, okDst bool
		if okSrc, err = s.admitNode(src); err == nil && okSrc {
			okDst, err = s.admitNode(dst)
		}
		if err != nil {
			return nil, err
		}
		switch {
		case !okSrc || !okDst:
		case src == dst:
			paths, err = s.allCycles(src, true)
		default:
			paths, err = s.allPair(src, dst, true)
		}
	} else {
		paths, err = s.exhaustive(src, dst, row, f, f.rest, true)
	}
	if f.err != nil {
		f.err = nil
		return s.exhaustive(src, dst, row, nil, s.pathPred, true)
	}
	return paths, err
}

// storageAccesses reports the relationships the operator read (rmp #2761).
func (op *PagedAllShortestPaths) storageAccesses() int64 { return op.s.t.reads }

// Close returns the cursor and every reserved byte, then closes the input.
func (op *PagedAllShortestPaths) Close() error {
	op.s.end()
	op.pending = nil
	op.outBuf = nil
	op.inputRow = nil
	return op.input.Close()
}
