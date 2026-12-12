package cypher

// rel_index.go — relationship-property and relationship-type (LOOKUP) indexes
// (rmp #2166, docs/design-schema-indexes-376.md §6).
//
// The index structure and its maintenance live in graph/index/relprop. This
// file is the engine's side of it:
//
//   - how a relationship instance is READ ([relResolver]): the stable edge
//     handle, the per-handle type record and the per-handle property, exactly
//     the route a query reads a bound relationship through (lazyRelResolver's
//     ByHandle route), so the index can never disagree with the scan it
//     replaces;
//   - the commit-time state ([commitNodeState.RelationshipInstances]), which
//     resolves a pair as the committing transaction's commit produces it
//     (rmp #2931), never from other transactions' uncommitted writes;
//   - the DDL ([Engine.runCreateRelIndex]), the backfill and the recovery
//     rebuild ([Engine.registerRecoveredRelIndex]).
//
// # Atomic DDL and backfill under concurrent writes
//
// CREATE INDEX for a relationship index uses the catch-up build protocol; see
// [Engine.runCreateRelIndex]. Writers are not held during the O(E) backfill
// (audit F5 of rmp #2166).

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// relKindOfIR maps a parsed CREATE INDEX to the relationship index flavour.
func relKindOfIR(t ir.IndexType) relprop.Kind {
	switch t {
	case ir.IndexTypeBTree:
		return relprop.KindBTree
	case ir.IndexTypeLookup:
		return relprop.KindLookup
	default:
		return relprop.KindHash
	}
}

// txnRelKind maps a relationship index flavour to its durable wire kind.
func txnRelKind(k relprop.Kind) txn.IndexKind {
	switch k {
	case relprop.KindBTree:
		return txn.IndexKindRelBTree
	case relprop.KindLookup:
		return txn.IndexKindRelLookup
	default:
		return txn.IndexKindRelHash
	}
}

// relKindFromTxn maps a durable wire kind to a relationship index flavour; ok
// is false for a node index kind.
func relKindFromTxn(k txn.IndexKind) (relprop.Kind, bool) {
	switch k {
	case txn.IndexKindRelHash:
		return relprop.KindHash, true
	case txn.IndexKindRelBTree:
		return relprop.KindBTree, true
	case txn.IndexKindRelLookup:
		return relprop.KindLookup, true
	}
	return 0, false
}

// relResolver reads every instance stored from start to end in g as of snap
// (nil: the present). A slot with no handle yields Handle 0, and a handle with
// no per-handle type record yields no Types: the index counts both as
// unresolved rather than guessing which of the pair's types they carry.
//
// On the paged engine (task 3456) the resolver reports no instance: the
// relationship indexes are the paged store's B+trees, written with the records
// (task 3444), and the planner seeks them through exec.PagedPropIndex; the
// in-memory index is a catalogue descriptor no change feeds, and the graph's
// in-memory engine is an empty skeleton.
func relResolver(g *lpg.Graph[string, float64], snap *lpg.Snapshot) relprop.Resolver {
	if g.Backend() != nil {
		return func(graph.NodeID, graph.NodeID, string, func(relprop.Instance)) {}
	}
	mapper := g.AdjList().Mapper()
	return func(start, end graph.NodeID, property string, fn func(relprop.Instance)) {
		sk, ok := mapper.Resolve(start)
		if !ok {
			return
		}
		ek, ok := mapper.Resolve(end)
		if !ok {
			return
		}
		var buf [8]uint64
		for _, h := range g.AppendEdgeHandlesAsOf(sk, ek, buf[:0], snap) {
			in := relprop.Instance{Handle: h}
			if h != 0 {
				in.Types = g.EdgeLabelsByHandleIDAsOf(start, end, h, snap)
				if property != "" {
					if pv, has := g.EdgePropertyByHandleIDAsOf(start, end, h, property, snap); has {
						in.Value, in.HasValue = pv, true
					}
				}
			}
			fn(in)
		}
	}
}

// projectRelKey is the relprop key projection: a string, or an integer or
// float as a float64 key (NaN excluded, as the node numeric companion does).
// Every other kind is carried unindexed.
func projectRelKey(v any) (s string, f float64, str, ok bool) {
	if s, ok := projectStringPropValue(v); ok {
		return s, 0, true, true
	}
	if f, ok := projectNumericPropValue(v); ok {
		return "", f, false, true
	}
	return "", 0, false, false
}

// newRelIndex builds an unpopulated relationship index on g.
func newRelIndex(g *lpg.Graph[string, float64], kind relprop.Kind, relType, prop string) *relprop.Index {
	b := relprop.Binding{
		Type:     relType,
		Property: prop,
		Project:  projectRelKey,
		Resolve:  relResolver(g, nil),
	}
	if relType != "" {
		b.TypeID = checkedLabelID(g, relType)
	}
	if prop != "" {
		b.PropertyID = checkedKeyID(g, prop)
	}
	return relprop.New(kind, b)
}

// RelationshipInstances implements [relprop.PairState] over the commit-apply
// snapshot, so a relationship index is maintained from the state the commit
// produces (rmp #2931).
func (s *commitNodeState) RelationshipInstances(start, end graph.NodeID, property string, fn func(relprop.Instance)) {
	relResolver(s.g, s.snap)(start, end, property, fn)
}

var _ relprop.PairState = (*commitNodeState)(nil)

// backfillRelIndex reconciles every stored pair of g as of snap into idx: for
// every node, each distinct in-neighbour and the node itself (self loops; the
// in-neighbour list excludes them). ctx is checked every 4096 nodes.
//
// On the paged engine it loads nothing; see [relResolver].
func (e *Engine) backfillRelIndex(ctx context.Context, idx *relprop.Index, snap *lpg.Snapshot) error {
	g := e.g
	if g.Backend() != nil {
		return nil
	}
	resolve := relResolver(g, snap)
	var ids []graph.NodeID
	g.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	seen := make(map[graph.NodeID]struct{}, 8)
	for i, id := range ids {
		if i&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if !g.NodeExistsAsOf(id, snap) {
			continue
		}
		clear(seen)
		for _, src := range g.InNeighbourIDsAsOf(id, snap) {
			if _, dup := seen[src]; dup {
				continue
			}
			seen[src] = struct{}{}
			idx.Reconcile(src, id, resolve)
		}
		idx.Reconcile(id, id, resolve)
	}
	return nil
}

// runCreateRelIndex executes CREATE INDEX … FOR ()-[r:T]-() ON (r.p) and
// CREATE LOOKUP INDEX … FOR ()-[r]-() ON EACH type(r) with the catch-up build
// protocol (audit F5 of rmp #2166; the protocol the node indexes use):
//
//  1. Under the schema gate, briefly: the name check and
//     [index.Manager.BeginEdgeBuild]. From here every commit that carries a
//     relationship change is recorded, with the pair resolved from its
//     committed state ([relprop.Index.Capture]). The gate is then RELEASED.
//  2. With no gate: wait for the commits already deciding and allocated, then
//     backfill from one committed snapshot taken after the recording began.
//     Writers commit throughout; none waits for the backfill.
//  3. Under the schema gate again: [index.Manager.FinishBuild] replays the
//     recorded pairs into the index (idempotent re-reconciliation, so a pair
//     the snapshot already held is simply rewritten with its later state) and
//     registers it in one exclusive hold of the manager, so no delivery can land
//     between the replay and the registration. Then the definition is recorded
//     and the WAL frame made durable; a failed WAL commit unwinds it.
//
// A crash before the fsync leaves no frame (the DDL was never acknowledged); a
// crash after it rebuilds the index from its definition on open.
func (e *Engine) runCreateRelIndex(ctx context.Context, p *ir.CreateIndex, idxMgr *index.Manager) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	kind := relKindOfIR(p.Type)
	idx := newRelIndex(e.g, kind, p.Label, p.Property)

	// Phase 1: name check and recording start, under the gate.
	if err := e.lockSchemaForDDL(ctx); err != nil {
		return nil, err
	}
	if _, gerr := idxMgr.GetIndex(p.Name); gerr == nil {
		e.schemaGate.StrongUnlock()
		if p.IfNotExists {
			return emptyDDLResult(), nil
		}
		return nil, fmt.Errorf("exec: CreateIndex %q: %w", p.Name, fmt.Errorf("%w: %q", index.ErrIndexExists, p.Name))
	}
	log := idxMgr.BeginEdgeBuild(idx.Capture)
	e.schemaGate.StrongUnlock()
	defer idxMgr.AbandonBuild(log)

	// Phase 2: backfill with no gate; writers are not held.
	if err := idxMgr.AwaitCommitDecisions(ctx); err != nil {
		return nil, err
	}
	if err := e.g.AwaitAllocatedCommits(ctx); err != nil {
		return nil, err
	}
	if err := func() error {
		snap := e.g.BeginRead()
		defer e.g.EndRead(snap)
		return e.backfillRelIndex(ctx, idx, snap)
	}(); err != nil {
		return nil, fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
	}
	if h := e.relIndexBackfilledHookForTest; h != nil {
		h()
	}

	// Phase 3: catch up, register and make durable, under the gate.
	if err := e.lockSchemaForDDL(ctx); err != nil {
		return nil, err
	}
	defer e.schemaGate.StrongUnlock()
	var tx *txn.Tx[string, float64]
	if e.store != nil {
		var err error
		if tx, err = e.store.BeginCtx(ctx); err != nil {
			return nil, err
		}
		// A no-op after CommitWALOnly finished the transaction (ErrTxFinished).
		defer func() { _ = tx.Rollback() }()
	}
	if err := idxMgr.FinishBuild(log, func(reg index.RegisterFunc) error {
		return reg(p.Name, idx)
	}); err != nil {
		if p.IfNotExists && errors.Is(err, index.ErrIndexExists) {
			return emptyDDLResult(), nil
		}
		return nil, fmt.Errorf("exec: CreateIndex %q: %w", p.Name, err)
	}
	e.ClearPlanCache()
	// Recorded before the WAL commit, inside the DDL window, for the reason
	// createHashIndexLocked gives (#F-STORE1).
	e.recordRelIndexDef(p.Name, kind, p.Label, p.Property)
	if tx != nil {
		if err := commitIndexTx(tx, txn.OpCreateIndex, txnRelKind(kind), p.Label, p.Property, p.Name); err != nil {
			e.forgetIndexDef(p.Name)
			if derr := idxMgr.DropIndex(p.Name); derr != nil {
				return nil, errors.Join(err, fmt.Errorf("cypher: unwind CREATE INDEX registration: %w", derr))
			}
			e.ClearPlanCache()
			return nil, err
		}
	}
	return countedDDLResult(func(c *exec.QueryCounters) { c.IndexesAdded++ }), nil
}

// recordRelIndexDef records a relationship index definition; see
// [Engine.recordIndexDef].
func (e *Engine) recordRelIndexDef(name string, kind relprop.Kind, relType, prop string) {
	e.indexDefReg.record(name, indexDefEntry{rel: kind, label: relType, property: prop})
	e.syncIndexCount()
}

// registerRecoveredRelIndex rebuilds a recovered relationship index from the
// recovered graph and registers it. Recovery runs before the engine is
// published, so the present IS the committed state (rmp #2778).
func (e *Engine) registerRecoveredRelIndex(d IndexDef, kind relprop.Kind) {
	e.indexDefReg.record(d.Name, indexDefEntry{rel: kind, label: d.Label, property: d.Property})
	idxMgr := e.g.IndexManager()
	if _, gerr := idxMgr.GetIndex(d.Name); gerr == nil {
		return
	}
	idx := newRelIndex(e.g, kind, d.Label, d.Property)
	// A background context never cancels, so the backfill cannot fail.
	_ = e.backfillRelIndex(context.Background(), idx, nil)
	_ = idxMgr.CreateIndex(d.Name, idx) // absorb ErrIndexExists
}

// enqueueEdgeRemoval queues an [index.OpRemoveEdge] for the pair (src, dst)
// when an index is registered, so a relationship index reconciles the pair at
// commit (rmp #2166). It is queued before the removal: the change carries no
// value, and the index reads the pair from the committed state.
//
// It is queued whenever a change buffer exists, NOT only while an index is
// registered (audit F3): an explicit transaction is not waited for by a
// CREATE INDEX until it decides, so an index registered after this write still
// receives the change at commit; index.Manager.Concerns drops it when nothing
// is concerned. The change carries no value, so it costs one buffer append.
func enqueueEdgeRemoval(g *lpg.Graph[string, float64], buf *exec.IndexBuffer, src, dst string) {
	if buf == nil || g.Backend() != nil {
		// The paged store maintains its relationship indexes with the records.
		return
	}
	m := g.AdjList().Mapper()
	s, ok1 := m.Lookup(src)
	d, ok2 := m.Lookup(dst)
	if !ok1 || !ok2 {
		return
	}
	buf.Enqueue(index.Change{Op: index.OpRemoveEdge, Node: s, Dst: d})
}

// enqueueEdgeTyped queues an [index.OpAddEdgeLabel] for the per-handle typing
// of an instance of (src, dst), which is the authoritative once-per-edge type
// hook a relationship index keys instances by (rmp #2166).
//
// Queued whenever a change buffer exists, for the reason given on
// [enqueueEdgeRemoval] (audit F3).
func enqueueEdgeTyped(g *lpg.Graph[string, float64], buf *exec.IndexBuffer, src, dst, label string) {
	if buf == nil || g.Backend() != nil {
		// The paged store maintains its relationship indexes with the records.
		return
	}
	m := g.AdjList().Mapper()
	s, ok1 := m.Lookup(src)
	d, ok2 := m.Lookup(dst)
	if !ok1 || !ok2 {
		return
	}
	buf.Enqueue(index.Change{Op: index.OpAddEdgeLabel, Node: s, Dst: d, Label: checkedLabelID(g, label)})
}
