package exec

// paged_varlen.go — variable-length expansion over the paged engine (sprint 382
// task 3454, catalogue need N71).
//
// [PagedVarLengthExpand] is the paged counterpart of [VarLengthExpand]: the same
// level-synchronous BFS over relationship-unique paths bounded by
// [minHops..maxHops], the same emission order, row layout, traversal caps and
// endpoint-pruning mode (varlen_prune.go explains why that mode is exact). What
// differs is where neighbours come from and how paths are held:
//
//   - Neighbours are read through one kernel.RelTraversalCursor re-initialised
//     per expanded node at the snapshot captured in Init, for the hop's
//     direction and its WHOLE type set. The cursor returns each self-loop once
//     for an undirected hop, so neither the reverse→forward position table nor
//     the reverse-self-loop skip of the CSR operator exists here.
//   - Paths live in a parent-pointer arena: one entry per relationship
//     traversed, naming its parent entry, instead of one copied []edgeStep per
//     hop. Relationship uniqueness walks the parent chain (at most maxHops
//     entries), as the CSR operator scans its path slice.
//   - Every growth of the arena, the frontiers, the pending results and the
//     pruning state reserves its bytes in the statement memory account first
//     (D14a: a refusal fails the statement with the tracker's typed error).
//
// # Row layout
//
// input row || path list || destination, where the path list is
// [src, rel0, dst0, dir0, rel1, dst1, dir1, …] at stride [VLEHopStride]. Each
// rel cell is a relationship-record id (D6b), which every paged hydrator
// decodes; dir is [VLEDirReverse] when the hop runs against the relationship's
// stored direction.

import (
	"context"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PagedVarLengthConfig configures [NewPagedVarLengthExpand]. It carries the
// fields of [VarLengthConfig] that have a meaning on the paged engine.
//
// A PagedVarLengthConfig is a plain value; the constructor reads it and keeps
// copies of its slices.
type PagedVarLengthConfig struct {
	// Types are the relationship type names the hop accepts; empty accepts every
	// type.
	Types []string
	// ExcludedRelCols lists input-row columns holding relationships no path of
	// the row may traverse; see [VarLengthConfig.ExcludedRelCols].
	ExcludedRelCols []int
	// InputCol is the input-row column holding the source node.
	InputCol int
	// MinHops and MaxHops bound the path length; math.MaxInt means unbounded
	// and is replaced by [defaultMaxUnboundedHops].
	MinHops int
	MaxHops int
	// MaxEdgesTraversed and MaxTotalEdgesTraversed are the per-input-row and
	// per-query traversal caps; zero selects [defaultMaxEdgesTraversed] and
	// [defaultMaxTotalEdgesTraversed].
	MaxEdgesTraversed      int
	MaxTotalEdgesTraversed int
	// Direction is the hop's direction; zero means [DirOut].
	Direction Direction
	// PruneToEndpoints selects the endpoint-pruning traversal; see
	// [VarLengthConfig.PruneToEndpoints].
	PruneToEndpoints bool
}

// vleArenaEntry is one path of the BFS: the relationship its last hop crosses,
// the node it ends on and the entry of the path one hop shorter. The root entry
// (the zero-length path) has parent -1.
type vleArenaEntry struct {
	rel    uint64
	dst    uint64
	parent int
	hops   int
	in     bool
}

// vleArenaEntryBytes is the size of one [vleArenaEntry].
const vleArenaEntryBytes = 40

// PagedVarLengthExpand is a Volcano pipeline operator that performs bounded BFS
// variable-length expansion over the paged engine.
//
// PagedVarLengthExpand is NOT safe for concurrent use; it is driven by one
// goroutine.
type PagedVarLengthExpand struct {
	input Operator
	t     pagedTraversal
	dir   record.Direction

	inputCol        int
	minHops         int
	maxHops         int
	maxEdges        int // per-input-row cap
	maxTotalEdges   int // per-query cap, not reset per row
	excludedRelCols []int
	prune           bool

	edgesVisited      int
	totalEdgesVisited int

	// BFS state of the current input row; entries index arena.
	arena     []vleArenaEntry
	frontier  []int
	nextLevel []int
	results   []int
	resultIdx int
	arenaN    chargedLen
	frontierN chargedLen
	nextN     chargedLen
	resultsN  chargedLen

	excluded []uint64
	inputRow Row
	inputEOS bool
	outBuf   []expr.Value
	pull     Row

	pr *pagedVLEPrune
}

// pagedVLEPrune is the reusable state of the endpoint-pruning traversal.
type pagedVLEPrune struct {
	seen      map[uint64]vlePruneMark
	frontier  []uint64
	next      []uint64
	out       []expr.Value
	idx       int
	seenN     chargedLen
	frontierN chargedLen
	nextN     chargedLen
	outN      chargedLen
}

// vlePruneMarkBytes is the size of a [vlePruneMark] map entry's key and value.
const vlePruneMarkBytes = 8 + 24

// NewPagedVarLengthExpand returns the variable-length expansion of input's rows
// over src. cfg is read-only and taken by pointer, as [NewVarLengthExpand]
// takes its configuration.
func NewPagedVarLengthExpand(input Operator, src PagedSource, cfg *PagedVarLengthConfig) *PagedVarLengthExpand {
	dir := cfg.Direction
	if dir == 0 {
		dir = DirOut
	}
	maxEdges := cfg.MaxEdgesTraversed
	if maxEdges <= 0 {
		maxEdges = defaultMaxEdgesTraversed
	}
	maxTotal := cfg.MaxTotalEdgesTraversed
	if maxTotal <= 0 {
		maxTotal = defaultMaxTotalEdgesTraversed
	}
	maxHops := cfg.MaxHops
	if maxHops == math.MaxInt {
		maxHops = defaultMaxUnboundedHops
	}
	return &PagedVarLengthExpand{
		input:           input,
		t:               pagedTraversal{src: src, names: append([]string(nil), cfg.Types...)},
		dir:             pagedDirection(dir),
		inputCol:        cfg.InputCol,
		minHops:         cfg.MinHops,
		maxHops:         maxHops,
		maxEdges:        maxEdges,
		maxTotalEdges:   maxTotal,
		excludedRelCols: append([]int(nil), cfg.ExcludedRelCols...),
		prune:           cfg.PruneToEndpoints && cfg.MinHops <= 1 && len(cfg.ExcludedRelCols) == 0,
	}
}

// Init captures the reader's snapshot, resolves the type names, binds the
// memory account and initialises the input.
func (op *PagedVarLengthExpand) Init(ctx context.Context) error {
	rebound, err := op.t.begin(ctx)
	if err != nil {
		return err
	}
	if rebound {
		op.dropState()
	}
	op.arena = op.arena[:0]
	op.frontier = op.frontier[:0]
	op.nextLevel = op.nextLevel[:0]
	op.results = op.results[:0]
	op.resultIdx = 0
	if op.pr != nil {
		op.pr.out = op.pr.out[:0]
		op.pr.idx = 0
	}
	op.inputRow = nil
	op.inputEOS = false
	op.edgesVisited = 0
	op.totalEdgesVisited = 0
	return op.input.Init(ctx)
}

// dropState forgets every charged structure; the account no longer holds them.
func (op *PagedVarLengthExpand) dropState() {
	op.arena, op.frontier, op.nextLevel, op.results = nil, nil, nil, nil
	op.arenaN, op.frontierN, op.nextN, op.resultsN = 0, 0, 0, 0
	op.pr = nil
}

// Next emits the next (input row || path list || destination) row.
func (op *PagedVarLengthExpand) Next(out *Row) (bool, error) {
	for {
		if err := op.t.ctx.Err(); err != nil {
			return false, err
		}
		if op.pr != nil && op.pr.idx < len(op.pr.out) {
			v := op.pr.out[op.pr.idx]
			op.pr.idx++
			op.buildPrunedRow(out, v)
			return true, nil
		}
		if op.resultIdx < len(op.results) {
			idx := op.results[op.resultIdx]
			op.resultIdx++
			op.buildRow(out, idx)
			return true, nil
		}
		if len(op.frontier) > 0 {
			if err := op.runLevel(); err != nil {
				return false, err
			}
			continue
		}
		if op.inputEOS {
			return false, nil
		}
		row, ok, err := nextRow(op.input, &op.pull)
		if err != nil {
			return false, err
		}
		if !ok {
			op.inputEOS = true
			return false, nil
		}
		if err := op.beginRow(row); err != nil {
			return false, err
		}
	}
}

// beginRow takes a stable copy of row and seeds the BFS (or the pruning
// traversal) from its source node. A row without a node in the source column
// produces nothing.
func (op *PagedVarLengthExpand) beginRow(row Row) error {
	op.inputRow = append(op.inputRow[:0], row...)
	op.results = op.results[:0]
	op.resultIdx = 0
	op.frontier = op.frontier[:0]
	op.arena = op.arena[:0]
	op.edgesVisited = 0
	if op.inputCol >= len(row) {
		return nil
	}
	var srcID uint64
	switch v := row[op.inputCol].(type) {
	case expr.IntegerValue:
		srcID = uint64(v)
	case expr.NodeValue:
		srcID = v.ID
	default:
		return nil
	}
	if op.prune {
		return op.pruneSource(srcID, op.inputRow[op.inputCol])
	}
	op.excluded = op.excluded[:0]
	for _, c := range op.excludedRelCols {
		if c >= 0 && c < len(row) {
			op.excluded = appendExcludedFromValue(op.excluded, row[c])
		}
	}
	slices.Sort(op.excluded)

	// The root is the zero-length path; the first level emits it when MinHops is
	// 0 and expands it when MaxHops is positive.
	if err := op.t.charge(&op.arenaN, 1, vleArenaEntryBytes); err != nil {
		return err
	}
	op.arena = append(op.arena, vleArenaEntry{dst: srcID, parent: -1})
	if err := op.t.charge(&op.frontierN, 1, pagedIntBytes); err != nil {
		return err
	}
	op.frontier = append(op.frontier, 0)
	return nil
}

// runLevel consumes the current frontier: it records every path within the
// emission window and expands every path shorter than MaxHops into the next
// level, which then becomes the frontier.
func (op *PagedVarLengthExpand) runLevel() error {
	op.nextLevel = op.nextLevel[:0]
	for _, idx := range op.frontier {
		if err := op.t.ctx.Err(); err != nil {
			return err
		}
		e := op.arena[idx]
		if e.hops >= op.minHops && e.hops <= op.maxHops {
			if err := op.t.charge(&op.resultsN, len(op.results)+1, pagedIntBytes); err != nil {
				return err
			}
			op.results = append(op.results, idx)
		}
		if e.hops < op.maxHops {
			if err := op.expand(idx, e); err != nil {
				return err
			}
		}
	}
	op.frontier, op.nextLevel = op.nextLevel, op.frontier[:0]
	op.frontierN, op.nextN = op.nextN, op.frontierN
	return nil
}

// expand appends to the next level every one-hop extension of path idx (whose
// entry is e) over a relationship that is neither excluded nor already on it.
func (op *PagedVarLengthExpand) expand(idx int, e vleArenaEntry) error {
	op.t.start(e.dst, op.dir)
	for {
		arc, ok := op.t.next()
		if !ok {
			break
		}
		op.edgesVisited++
		op.totalEdgesVisited++
		if op.edgesVisited > op.maxEdges || op.totalEdgesVisited > op.maxTotalEdges {
			return ErrVarLenCapExceeded
		}
		if op.isExcluded(arc.rel) || op.pathHas(idx, arc.rel) {
			continue
		}
		if err := op.t.charge(&op.arenaN, len(op.arena)+1, vleArenaEntryBytes); err != nil {
			return err
		}
		op.arena = append(op.arena, vleArenaEntry{rel: arc.rel, dst: arc.nbr, parent: idx, hops: e.hops + 1, in: arc.in})
		if err := op.t.charge(&op.nextN, len(op.nextLevel)+1, pagedIntBytes); err != nil {
			return err
		}
		op.nextLevel = append(op.nextLevel, len(op.arena)-1)
	}
	return op.t.err()
}

// pathHas reports whether the path ending at arena entry idx crosses rel.
func (op *PagedVarLengthExpand) pathHas(idx int, rel uint64) bool {
	for i := idx; i >= 0; {
		e := &op.arena[i]
		if e.parent < 0 {
			return false
		}
		if e.rel == rel {
			return true
		}
		i = e.parent
	}
	return false
}

// isExcluded reports whether rel is one of the row's excluded sibling
// relationships; op.excluded is sorted.
func (op *PagedVarLengthExpand) isExcluded(rel uint64) bool {
	ex := op.excluded
	if len(ex) <= excludedLinearMax {
		return slices.Contains(ex, rel)
	}
	_, found := slices.BinarySearch(ex, rel)
	return found
}

// buildRow writes (input row || path list || destination) for the path ending
// at arena entry idx into out.
func (op *PagedVarLengthExpand) buildRow(out *Row, idx int) {
	srcCell := expr.Value(expr.Null)
	if op.inputCol < len(op.inputRow) {
		srcCell = op.inputRow[op.inputCol]
	}
	e := op.arena[idx]
	list := make(expr.ListValue, 1+VLEHopStride*e.hops)
	list[0] = srcCell
	if nv, ok := srcCell.(expr.NodeValue); ok {
		list[0] = expr.IntegerValue(int64(nv.ID))
	}
	for i := idx; op.arena[i].parent >= 0; i = op.arena[i].parent {
		a := op.arena[i]
		dir := VLEDirForward
		if a.in {
			dir = VLEDirReverse
		}
		h := a.hops - 1
		list[1+VLEHopStride*h] = expr.IntegerValue(int64(a.rel))
		list[2+VLEHopStride*h] = expr.IntegerValue(int64(a.dst))
		list[3+VLEHopStride*h] = expr.IntegerValue(int64(dir))
	}
	dst := srcCell
	if e.hops > 0 {
		dst = expr.IntegerValue(int64(e.dst))
	}
	buf := op.outRow()
	buf[len(op.inputRow)] = list
	buf[len(op.inputRow)+1] = dst
	*out = buf
}

// buildPrunedRow writes (input row || Null || destination) into out; the
// pruned traversal materialises no path.
func (op *PagedVarLengthExpand) buildPrunedRow(out *Row, dst expr.Value) {
	buf := op.outRow()
	buf[len(op.inputRow)] = expr.Null
	buf[len(op.inputRow)+1] = dst
	*out = buf
}

// outRow returns the reusable output buffer holding a copy of the input row and
// room for the two appended cells.
func (op *PagedVarLengthExpand) outRow() []expr.Value {
	need := len(op.inputRow) + 2
	if cap(op.outBuf) < need {
		op.outBuf = make([]expr.Value, need)
	}
	op.outBuf = op.outBuf[:need]
	copy(op.outBuf, op.inputRow)
	return op.outBuf
}

// pruneSource computes the endpoints of srcID into op.pr.out: every node at BFS
// distance 1..MaxHops, then srcID itself when a qualifying cycle closes on it.
// varlen_prune.go proves the result equals the set of endpoints of the
// relationship-unique paths for MinHops <= 1. srcVal is the source cell as the
// row carries it, emitted unchanged for the zero-length path.
func (op *PagedVarLengthExpand) pruneSource(srcID uint64, srcVal expr.Value) error {
	if op.pr == nil {
		op.pr = &pagedVLEPrune{seen: make(map[uint64]vlePruneMark)}
	}
	p := op.pr
	p.out = p.out[:0]
	p.idx = 0
	if op.minHops == 0 {
		if err := op.t.charge(&p.outN, 1, pagedValueBytes); err != nil {
			return err
		}
		p.out = append(p.out, srcVal)
	}
	if op.maxHops <= 0 {
		return nil
	}
	clear(p.seen)
	if err := op.t.charge(&p.seenN, 1, pagedMapEntryBytes(vlePruneMarkBytes)); err != nil {
		return err
	}
	// The source's own tree and branch are never compared (u == srcID is tested
	// first); the sentinel only keeps them distinct from every relationship id.
	p.seen[srcID] = vlePruneMark{tree: srcBranchSentinel, branch: srcBranchSentinel}
	if err := op.t.charge(&p.frontierN, 1, pagedU64Bytes); err != nil {
		return err
	}
	p.frontier = append(p.frontier[:0], srcID)
	undirected := op.dir == record.Both
	cycle := false
	for depth := 0; depth < op.maxHops && len(p.frontier) > 0; depth++ {
		p.next = p.next[:0]
		for _, u := range p.frontier {
			if err := op.t.ctx.Err(); err != nil {
				return err
			}
			um := p.seen[u]
			op.t.start(u, op.dir)
			for {
				arc, ok := op.t.next()
				if !ok {
					break
				}
				op.edgesVisited++
				op.totalEdgesVisited++
				if op.edgesVisited > op.maxEdges || op.totalEdgesVisited > op.maxTotalEdges {
					return ErrVarLenCapExceeded
				}
				v := arc.nbr
				if v == srcID {
					// A cycle of length depth+1 <= MaxHops closes on the source;
					// undirected, it must not cross u's own tree relationship back.
					if !undirected || u == srcID || arc.rel != um.tree {
						cycle = true
					}
					continue
				}
				vm, seen := p.seen[v]
				if !seen {
					branch := um.branch
					if u == srcID {
						branch = arc.rel
					}
					if err := op.t.charge(&p.seenN, len(p.seen)+1, pagedMapEntryBytes(vlePruneMarkBytes)); err != nil {
						return err
					}
					p.seen[v] = vlePruneMark{depth: depth + 1, tree: arc.rel, branch: branch}
					if err := op.t.charge(&p.nextN, len(p.next)+1, pagedU64Bytes); err != nil {
						return err
					}
					p.next = append(p.next, v)
					if err := op.t.charge(&p.outN, len(p.out)+1, pagedValueBytes); err != nil {
						return err
					}
					p.out = append(p.out, expr.IntegerValue(int64(v)))
					continue
				}
				// A cross-branch non-tree relationship closes a cycle through the
				// source of length depth + vm.depth + 1.
				if undirected && !cycle && arc.rel != vm.tree &&
					(u == srcID || (arc.rel != um.tree && vm.branch != um.branch)) &&
					depth+vm.depth < op.maxHops {
					cycle = true
				}
			}
			if err := op.t.err(); err != nil {
				return err
			}
		}
		p.frontier, p.next = p.next, p.frontier
		p.frontierN, p.nextN = p.nextN, p.frontierN
	}
	if cycle {
		if err := op.t.charge(&p.outN, len(p.out)+1, pagedValueBytes); err != nil {
			return err
		}
		p.out = append(p.out, expr.IntegerValue(int64(srcID)))
	}
	return nil
}

// storageAccesses reports the relationships the operator read over its life
// (rmp #2761).
func (op *PagedVarLengthExpand) storageAccesses() int64 { return op.t.reads }

// Close returns the cursor and every reserved byte, then closes the input. The
// operator may be initialised again.
func (op *PagedVarLengthExpand) Close() error {
	op.t.end()
	op.dropState()
	op.outBuf = nil
	op.inputRow = nil
	op.excluded = nil
	return op.input.Close()
}
