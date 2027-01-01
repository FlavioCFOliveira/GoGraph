package exec

// rel_index_scan.go — the relationship index access paths (rmp #2166,
// docs/design-schema-indexes-376.md §6.4).
//
// Each operator replaces a leaf node scan plus a directed Expand,
//
//	Expand (a)-[r:T]->(b)  over  AllNodesScan(a) | NodeByLabelScan(a:L)
//
// and emits exactly the rows that pair would emit for the relationships the
// index names: [a, a, r, b] — the leaf's node column followed by the Expand's
// (source duplicate, edge handle, destination) triplet. The caller keeps the
// original predicate as a residual Filter above it, so an index answer that is
// a superset (a float64 key standing in for a large integer) or that names an
// instance whose value moved under a concurrent write is corrected there.
//
// # When the index is not used
//
// The operator is built with the pair it replaces as its FALLBACK, and runs it
// instead of the index when the index cannot be proved to describe the
// reader's snapshot ([SnapshotProof], rmp #2937). Because the fallback IS the
// plan without the index, a declined proof costs a scan and never a row.
//
// # Names
//
// The concrete type names are the EXPLAIN operator names, after Neo4j
// (neo4j/neo4j 2994b43b, LogicalPlan2PlanDescription.scala): an equality seek
// [DirectedRelationshipIndexSeek], a range seek
// [DirectedRelationshipIndexSeekByRange], and the type scan of the LOOKUP index
// [DirectedRelationshipTypeScan].

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// RelIndexHit is one relationship an index names: its handle and its stored
// start and end node.
type RelIndexHit struct {
	Handle     uint64
	Start, End graph.NodeID
}

// RelIndexScanConfig configures a relationship index access path.
type RelIndexScanConfig struct {
	// Fallback is the scan-plus-expand the operator replaces; it runs when the
	// snapshot proof does not hold. It must not be nil.
	Fallback Operator
	// Proof, when non-nil, must hold for StartTS or the fallback runs.
	Proof   SnapshotProof
	StartTS uint64
	// Fetch returns the instances the index names. It is called once, in Init.
	Fetch func() []RelIndexHit
	// FetchContext, when non-nil, replaces Fetch: the instances a paged index
	// names at the reader's snapshot, every candidate rechecked (D9a), or the
	// read failure. It is called once, in Init. A paged access path sets no
	// Proof, so it never runs the Fallback (sprint 382 task 3455).
	FetchContext func(ctx context.Context) ([]RelIndexHit, error)
	// Admit, when non-nil, filters the bound node a (the leaf's label).
	Admit func(a graph.NodeID) bool
	// Detail is the EXPLAIN detail, e.g. "r:T(w)".
	Detail string
	// Incoming selects (a)<-[r]-(b): a is the stored END of each instance.
	Incoming bool
}

type relIndexScan struct {
	cfg         RelIndexScanConfig
	ctx         context.Context //nolint:containedctx // stored for the per-Next ctx check, as every operator does
	hits        []RelIndexHit
	pos         int
	row         []expr.Value
	useFallback bool
	fallbackUp  bool
}

func (op *relIndexScan) init(ctx context.Context) error {
	op.ctx, op.pos, op.hits = ctx, 0, nil
	if op.cfg.FetchContext != nil {
		hits, err := op.cfg.FetchContext(ctx)
		if err != nil {
			return err
		}
		op.useFallback = false
		op.hits = hits
		return nil
	}
	// READ FIRST, THEN PROVE (audit F2). The proof certifies that no index
	// delivery overlapped the read, so it must be asked after the read: a
	// delivery that starts between an earlier proof and the read is invisible
	// to it, exactly the contract snapshotGuard.declines and
	// index.Manager.DescribesSnapshot state for the node seeks.
	hits := op.cfg.Fetch()
	op.useFallback = op.cfg.Proof != nil && !op.cfg.Proof.DescribesSnapshot(op.cfg.StartTS)
	if op.useFallback {
		op.fallbackUp = true
		return op.cfg.Fallback.Init(ctx)
	}
	op.hits = hits
	return nil
}

func (op *relIndexScan) next(out *Row) (bool, error) {
	if op.useFallback {
		return op.cfg.Fallback.Next(out)
	}
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	for refused := 1; op.pos < len(op.hits); refused++ {
		if refused&0xFFF == 0 {
			if err := op.ctx.Err(); err != nil {
				return false, err
			}
		}
		h := op.hits[op.pos]
		op.pos++
		a, b := h.Start, h.End
		if op.cfg.Incoming {
			a, b = h.End, h.Start
		}
		if op.cfg.Admit != nil && !op.cfg.Admit(a) {
			continue
		}
		if cap(op.row) < 4 {
			op.row = make([]expr.Value, 4)
		}
		op.row = op.row[:4]
		op.row[0] = expr.IntegerValue(a)
		op.row[1] = expr.IntegerValue(a)
		op.row[2] = expr.IntegerValue(h.Handle)
		op.row[3] = expr.IntegerValue(b)
		*out = op.row
		return true, nil
	}
	return false, nil
}

func (op *relIndexScan) close() error {
	if op.fallbackUp {
		op.fallbackUp = false
		return op.cfg.Fallback.Close()
	}
	return nil
}

// DirectedRelationshipIndexSeek is the equality seek of a relationship-property
// index. It is NOT safe for concurrent use, as no operator is.
type DirectedRelationshipIndexSeek struct{ relIndexScan }

// NewDirectedRelationshipIndexSeek returns the equality seek configured by cfg.
func NewDirectedRelationshipIndexSeek(cfg *RelIndexScanConfig) *DirectedRelationshipIndexSeek {
	return &DirectedRelationshipIndexSeek{relIndexScan{cfg: *cfg}}
}

// Init implements Operator.
func (op *DirectedRelationshipIndexSeek) Init(ctx context.Context) error { return op.init(ctx) }

// Next implements Operator.
func (op *DirectedRelationshipIndexSeek) Next(out *Row) (bool, error) { return op.next(out) }

// Close implements Operator.
func (op *DirectedRelationshipIndexSeek) Close() error { return op.close() }

// PlanDetail implements PlanDetail.
func (op *DirectedRelationshipIndexSeek) PlanDetail() string { return op.cfg.Detail }

// DirectedRelationshipIndexSeekByRange is the range seek of a btree
// relationship-property index. It is NOT safe for concurrent use.
type DirectedRelationshipIndexSeekByRange struct{ relIndexScan }

// NewDirectedRelationshipIndexSeekByRange returns the range seek configured by
// cfg.
func NewDirectedRelationshipIndexSeekByRange(cfg *RelIndexScanConfig) *DirectedRelationshipIndexSeekByRange {
	return &DirectedRelationshipIndexSeekByRange{relIndexScan{cfg: *cfg}}
}

// Init implements Operator.
func (op *DirectedRelationshipIndexSeekByRange) Init(ctx context.Context) error { return op.init(ctx) }

// Next implements Operator.
func (op *DirectedRelationshipIndexSeekByRange) Next(out *Row) (bool, error) { return op.next(out) }

// Close implements Operator.
func (op *DirectedRelationshipIndexSeekByRange) Close() error { return op.close() }

// PlanDetail implements PlanDetail.
func (op *DirectedRelationshipIndexSeekByRange) PlanDetail() string { return op.cfg.Detail }

// DirectedRelationshipTypeScan is the type scan of the relationship LOOKUP
// index. It is NOT safe for concurrent use.
type DirectedRelationshipTypeScan struct{ relIndexScan }

// NewDirectedRelationshipTypeScan returns the type scan configured by cfg.
func NewDirectedRelationshipTypeScan(cfg *RelIndexScanConfig) *DirectedRelationshipTypeScan {
	return &DirectedRelationshipTypeScan{relIndexScan{cfg: *cfg}}
}

// Init implements Operator.
func (op *DirectedRelationshipTypeScan) Init(ctx context.Context) error { return op.init(ctx) }

// Next implements Operator.
func (op *DirectedRelationshipTypeScan) Next(out *Row) (bool, error) { return op.next(out) }

// Close implements Operator.
func (op *DirectedRelationshipTypeScan) Close() error { return op.close() }

// PlanDetail implements PlanDetail.
func (op *DirectedRelationshipTypeScan) PlanDetail() string { return op.cfg.Detail }
