package cypher

// pattern_eval_varlen_paged.go — the paged-engine reads of the pattern
// evaluator's variable-length hop (sprint 382 task 3454, catalogue need N71).
//
// # Responsibility
//
// When the evaluator's read view implements [exec.PagedSource], the
// variable-length hop (pattern_eval_varlen.go) reads relationships through
// kernel relationship-traversal cursors instead of the old engine's adjacency
// entries and in-edge index. The search algorithms, the traversal budget and
// the semantics are unchanged; this file supplies only what differs:
//
//   - candidate relationships of a node, for the hop's direction and whole type
//     set, read at the reader's current snapshot (one cursor per expansion; an
//     undirected hop reads a self-loop once, as the cursor returns it);
//   - the reachability fast path's node-visited BFS over the same cursor;
//   - relationship property-map tests, relationship values and node values read
//     from the records.
//
// # Identity on the paged path
//
// A candidate's handle and slot are both the relationship-record id (D6b), and
// its srcID/dstID are the stored endpoints, so the [relInstance] relationship
// isomorphism tracks is (stored source, record id) — unique per relationship.
// The fixed hops of the same pattern must use the same identity on the paged
// path; that is the boundary with the pattern evaluator's own port (task
// 3456), which also owns the end-node tests ([patternEvaluator.checkEndNode],
// [patternEvaluator.endNodePatternOK]) this file calls unchanged.
//
// # Memory (D14a)
//
// The candidate buffers of the live search frames and the reachability BFS's
// visited set and queue reserve their bytes in the statement memory account
// before growing; a refusal fails the evaluation with memtrack's typed error,
// wrapped.

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Estimated heap bytes of the paged var-length search structures.
const (
	// candidateHopBytes is one [candidateHop] of a frame's candidate buffer.
	candidateHopBytes = 72
	// patBFSNodeBytes is one [patBFSNode] of the reachability queue.
	patBFSNodeBytes = 16
	// visitedEntryBytes is one entry of the reachability visited set: an 8-byte
	// key in a Swiss-table slot at the table's mean load.
	visitedEntryBytes = 16
)

// pagedHopDirection maps a pattern hop's direction to the kernel traversal
// direction.
func pagedHopDirection(d ast.RelDirection) record.Direction {
	switch d {
	case ast.RelDirectionOutgoing:
		return record.Outgoing
	case ast.RelDirectionIncoming:
		return record.Incoming
	default:
		return record.Both
	}
}

// pagedHopTypes resolves the hop's relationship type names to tokens. fillable is
// false when the hop names types and none of them exists, so no relationship
// can fill it; an untyped hop returns (nil, true).
func pagedHopTypes(ctx context.Context, ps exec.PagedSource, rel *ast.RelationshipPattern) (types []uint32, fillable bool, err error) {
	if rel == nil || len(rel.Types) == 0 {
		return nil, true, nil
	}
	ts := ps.PagedTokens()
	types = make([]uint32, 0, len(rel.Types))
	for _, name := range rel.Types {
		id, ok, err := ts.Lookup(ctx, record.TokenRelType, name)
		if err != nil {
			return nil, false, fmt.Errorf("cypher: resolve relationship type %q: %w", name, err)
		}
		if ok {
			types = append(types, id)
		}
	}
	return types, len(types) > 0, nil
}

// pagedRelPropsMatch reports whether relationship relID carries every property
// of props with an equal value (openCypher equality: a missing property or a
// NULL wanted value never matches), as [patternEvaluator.slotPropsMatch] does
// on the old engine.
func pagedRelPropsMatch(ctx context.Context, ps exec.PagedSource, relID uint64, props expr.MapValue) (bool, error) {
	r := pagedRead{ps: ps, ctx: ctx}
	for k, want := range props {
		pv, found, err := r.relProperty(relID, k)
		if err != nil {
			return false, err
		}
		if !found || !expr.IsTruthy(lpgPropToExpr(pv).Equal(want)) {
			return false, nil
		}
	}
	return true, nil
}

// pagedVarLenCandidates is [patternEvaluator.varLenCandidates] on the paged
// engine: it appends to buf every relationship the hop s may cross from cur in
// direction dir — of an accepted type, satisfying the hop's property map and
// not already on used — reserving each appended candidate in mem first. Every
// relationship read is charged to the traversal budget.
func (pe *patternEvaluator) pagedVarLenCandidates(ctx context.Context, ps exec.PagedSource, mem *memtrack.Local, cur graph.NodeID, s step, dir ast.RelDirection, used relPath, buf []candidateHop) ([]candidateHop, error) {
	types, fillable, err := pagedHopTypes(ctx, ps, s.rel)
	if err != nil || !fillable {
		return buf, err
	}
	tc := ps.PagedKernel().RelTraversalCursor()
	defer tc.Close()
	tc.Init(ctx, ps.PagedSnapshot(), uint64(cur), pagedHopDirection(dir), types)
	for tc.Next() {
		if err := pe.chargeVarLen(ctx, 1); err != nil {
			return buf, err
		}
		rel := tc.RelID()
		src, dst := graph.NodeID(tc.Source()), graph.NodeID(tc.Target())
		if relUsed(used, relInstance{src: src, slot: int(rel)}) {
			continue
		}
		if s.props != nil {
			ok, err := pagedRelPropsMatch(ctx, ps, rel, s.props)
			if err != nil {
				return buf, err
			}
			if !ok {
				continue
			}
		}
		if err := mem.Grow(candidateHopBytes); err != nil {
			return buf, fmt.Errorf("cypher: variable-length pattern memory: %w", err)
		}
		buf = append(buf, candidateHop{
			srcID:   src,
			dstID:   dst,
			handle:  rel,
			slot:    int(rel),
			forward: tc.Dir() != record.DirIn,
		})
	}
	if err := tc.Err(); err != nil {
		return buf, fmt.Errorf("cypher: paged traversal of node %d: %w", cur, err)
	}
	return buf, nil
}

// pagedVarLenReach is [patternEvaluator.varLenReach] on the paged engine: the
// node-visited BFS from from, exact under the conditions the file comment of
// pattern_eval_varlen.go states. With cycle set (a directed hop), from is also
// accepted when a node dequeued at depth d < max carries a qualifying
// relationship back to it.
func (pe *patternEvaluator) pagedVarLenReach(ctx context.Context, vs *varLenSearch, ps exec.PagedSource, mem *memtrack.Local, from graph.NodeID, cycle bool) (bool, error) {
	types, fillable, err := pagedHopTypes(ctx, ps, vs.s.rel)
	if err != nil {
		return false, err
	}
	charge := func(n int64) error {
		if err := mem.Grow(n); err != nil {
			return fmt.Errorf("cypher: variable-length pattern memory: %w", err)
		}
		return nil
	}
	if err := charge(patBFSNodeBytes + visitedEntryBytes); err != nil {
		return false, err
	}
	queue := []patBFSNode{{id: from, depth: 0}}
	visited := map[graph.NodeID]struct{}{from: {}}
	tc := ps.PagedKernel().RelTraversalCursor()
	defer tc.Close()
	snap := ps.PagedSnapshot()
	hopDir := pagedHopDirection(vs.dir)
	for head := 0; head < len(queue); head++ {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		cur := queue[head]
		if cur.depth >= vs.minDepth && vs.accepts(pe, cur.id) {
			return true, nil
		}
		if cur.depth >= vs.maxDepth || !fillable {
			continue
		}
		tc.Init(ctx, snap, uint64(cur.id), hopDir, types)
		for tc.Next() {
			nb := graph.NodeID(tc.Other())
			if !cycle || nb != from {
				if _, seen := visited[nb]; seen {
					continue
				}
			}
			if vs.s.props != nil {
				ok, err := pagedRelPropsMatch(ctx, ps, tc.RelID(), vs.s.props)
				if err != nil {
					return false, err
				}
				if !ok {
					continue
				}
			}
			if cycle && nb == from {
				return true, nil // the shortest from → cur path closed by this arc is a simple cycle
			}
			if err := charge(patBFSNodeBytes + visitedEntryBytes); err != nil {
				return false, err
			}
			visited[nb] = struct{}{}
			queue = append(queue, patBFSNode{id: nb, depth: cur.depth + 1})
		}
		if err := tc.Err(); err != nil {
			return false, fmt.Errorf("cypher: paged traversal of node %d: %w", cur.id, err)
		}
	}
	return false, nil
}

// pagedHopRelValue is [relValueFromHop] on the paged engine: the record of the
// relationship the hop crossed, with its stored endpoints, type and properties.
// A read failure is recorded on the view, which fails the statement; a
// relationship absent at the snapshot keeps the hop's identity and endpoints.
func pagedHopRelValue(ps exec.PagedSource, h candidateHop) expr.RelationshipValue {
	r := pagedReader(ps)
	rv, ok, err := r.rel(h.handle, propsAll, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
	}
	if err != nil || !ok {
		return expr.RelationshipValue{ID: h.handle, StartID: uint64(h.srcID), EndID: uint64(h.dstID)}
	}
	return rv
}

// varLenRelValue materialises the relationship hop h crossed, on either
// engine.
func (pe *patternEvaluator) varLenRelValue(h candidateHop, rel *ast.RelationshipPattern) expr.RelationshipValue {
	if ps := pagedOf(pe.g); ps != nil {
		return pagedHopRelValue(ps, h)
	}
	return relValueFromHop(pe.g, h, rel)
}

// varLenNodeValue materialises node id, on either engine.
func (pe *patternEvaluator) varLenNodeValue(id graph.NodeID) expr.NodeValue {
	if ps := pagedOf(pe.g); ps != nil {
		return pagedNodeValue(ps, id)
	}
	return nodeValueForID(pe.g, id)
}

// varLenPropsMatch reports whether the relationship hop h crossed satisfies
// props, on either engine.
func (pe *patternEvaluator) varLenPropsMatch(ctx context.Context, h candidateHop, props expr.MapValue) (bool, error) {
	if ps := pagedOf(pe.g); ps != nil {
		if len(props) == 0 {
			return true, nil
		}
		return pagedRelPropsMatch(ctx, ps, h.handle, props)
	}
	return pe.slotPropsMatch(h.srcID, h.dstID, h.srcKey, h.dstKey, h.handle, props), nil
}

// hopCandidates returns the candidates of one search frame on either engine;
// on the paged engine each is reserved in mem.
func (pe *patternEvaluator) hopCandidates(ctx context.Context, mem *memtrack.Local, cur graph.NodeID, s step, dir ast.RelDirection, used relPath, buf []candidateHop) ([]candidateHop, error) {
	if ps := pagedOf(pe.g); ps != nil {
		return pe.pagedVarLenCandidates(ctx, ps, mem, cur, s, dir, used, buf)
	}
	return pe.varLenCandidates(ctx, cur, s, dir, used, buf)
}

// leaveVarLenFrame closes a search frame of n candidates: it releases their
// reservation and pops the frame.
func (pe *patternEvaluator) leaveVarLenFrame(mem *memtrack.Local, n int) {
	pe.releaseVarLenCandidates(mem, n)
	pe.varLenFrame--
}

// releaseVarLenCandidates releases the reservation of n consumed candidates;
// on the old engine nothing was reserved.
func (pe *patternEvaluator) releaseVarLenCandidates(mem *memtrack.Local, n int) {
	if pagedOf(pe.g) != nil {
		mem.Shrink(int64(n) * candidateHopBytes)
	}
}

// bindVarLenMemory binds mem to the statement tracker ctx carries when the
// evaluator reads the paged engine, and returns the view's seam (nil on the
// old engine).
func (pe *patternEvaluator) bindVarLenMemory(ctx context.Context, mem *memtrack.Local) exec.PagedSource {
	ps := pagedOf(pe.g)
	if ps != nil {
		mem.Bind(memtrack.FromContext(ctx))
	}
	return ps
}
