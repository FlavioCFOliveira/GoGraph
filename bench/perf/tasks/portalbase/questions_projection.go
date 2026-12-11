package portalbase

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
)

// Projections of docs/benchmarks/portalbase-questions.md § 9.1, built once
// per question state (PortalBaseQuestions, outside every question record):
// GoGraph has no label or type projection, so the algorithm questions run on
// CSRs built from Cypher rows. Rows are aggregated per pair in Go (a
// per-pair Cypher aggregation can exceed exec.DefaultMaxGroups) and added in
// sorted pair order, so node ids and every algorithm output are identical
// from run to run.

// p1Query streams the award network: one row per (buyer, supplier) occurrence.
const p1Query = `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE b.key <> 'unidentified' AND s.key <> 'unidentified'
RETURN b.key AS buyer, s.key AS supplier, c.price AS value`

// p2MaxBidders bounds the bidder count of a contract that contributes to the
// co-bidding network (§ 9.1, $maxBidders).
const p2MaxBidders = 10

// p2Query streams the co-bidding network: one row per supplier pair per
// contract.
const p2Query = `MATCH (c:Contract)-[:HAD_BIDDER]->(x:Entity)
WITH c, collect(DISTINCT x.key) AS bs
WHERE size(bs) >= 2 AND size(bs) <= $maxBidders
UNWIND bs AS s1
UNWIND bs AS s2
WITH s1, s2 WHERE s1 < s2 AND s1 <> 'unidentified' AND s2 <> 'unidentified'
RETURN s1, s2`

// projPair is one aggregated pair of a projection.
type projPair struct {
	A, B   string
	Weight float64 // P1: summed contract value; P2: shared tenders
	Count  int64   // contract occurrences of the pair
}

// projection is an immutable projected network.
//
// Concurrency: immutable after construction; safe for concurrent reads.
type projection struct {
	adj      *adjlist.AdjList[string, float64]
	directed *csr.CSR[float64] // A → B; nil for P2
	sym      *csr.CSR[float64] // undirected
	pairs    []projPair        // sorted by (A, B)
	nodes    int64
	edges    int64
}

// Key returns the entity key of node id.
func (p *projection) Key(id graph.NodeID) (string, bool) { return p.adj.Mapper().Resolve(id) }

// ID returns the node id of entity key.
func (p *projection) ID(key string) (graph.NodeID, bool) { return p.adj.Mapper().Lookup(key) }

// Directed returns the directed CSR (P1 only).
func (p *projection) Directed() *csr.CSR[float64] { return p.directed }

// Symmetric returns the undirected CSR.
func (p *projection) Symmetric() *csr.CSR[float64] { return p.sym }

// Pairs returns the aggregated pairs, sorted by (A, B). The caller must not
// modify the slice.
func (p *projection) Pairs() []projPair { return p.pairs }

// buildProjection aggregates the rows of text (two key columns, an optional
// numeric weight column; without it each row weighs 1) and builds the CSRs.
func buildProjection(ctx context.Context, e *cypher.Engine, text string, args map[string]expr.Value, directed bool) (*projection, int64, error) {
	res, err := e.Run(ctx, text, args)
	if err != nil {
		return nil, 0, err
	}
	agg := map[pairKey]*projPair{}
	var rows int64
	weighted := len(res.Columns()) == 3
	for res.Next() {
		a, ok1 := res.ValueAt(0).(expr.StringValue)
		b, ok2 := res.ValueAt(1).(expr.StringValue)
		if !ok1 || !ok2 {
			return nil, 0, errors.Join(fmt.Errorf("portalbase: projection row %v, %v: want two keys", res.ValueAt(0), res.ValueAt(1)), res.Close())
		}
		w := 1.0
		if weighted {
			switch v := res.ValueAt(2).(type) {
			case expr.FloatValue:
				w = float64(v)
			case expr.IntegerValue:
				w = float64(v)
			default:
				w = 0
			}
		}
		k := pairKey{string(a), string(b)}
		p := agg[k]
		if p == nil {
			p = &projPair{A: k.a, B: k.b}
			agg[k] = p
		}
		p.Weight += w
		p.Count++
		rows++
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return nil, 0, err
	}
	pairs := make([]projPair, 0, len(agg))
	for _, p := range agg {
		pairs = append(pairs, *p)
	}
	slices.SortFunc(pairs, func(x, y projPair) int { return cmp.Or(cmp.Compare(x.A, y.A), cmp.Compare(x.B, y.B)) })
	// Intern every endpoint in sorted key order first, so node ids follow the
	// key order whatever the pair order.
	keys := map[string]struct{}{}
	for _, p := range pairs {
		keys[p.A], keys[p.B] = struct{}{}, struct{}{}
	}
	adj := adjlist.New[string, float64](adjlist.Config{})
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		if err := adj.AddNode(k); err != nil {
			return nil, 0, err
		}
	}
	for _, p := range pairs {
		if err := adj.AddEdge(p.A, p.B, p.Weight); err != nil {
			return nil, 0, err
		}
	}
	pr := &projection{adj: adj, pairs: pairs, nodes: int64(len(keys)), edges: int64(len(pairs)), sym: csr.BuildSymmetricFromAdjList(adj)}
	if directed {
		pr.directed = csr.BuildFromAdjList(adj)
	}
	return pr, rows, nil
}

// buildAwardProjection builds P1, the buyer → supplier award network weighted
// by awarded value.
func buildAwardProjection(ctx context.Context, e *cypher.Engine) (*projection, int64, error) {
	p, n, err := buildProjection(ctx, e, p1Query, nil, true)
	if err != nil {
		return nil, 0, fmt.Errorf("portalbase: projection P1: %w", err)
	}
	return p, n, nil
}

// buildCoBiddingProjection builds P2, the supplier–supplier co-bidding
// network weighted by shared tenders.
func buildCoBiddingProjection(ctx context.Context, e *cypher.Engine) (*projection, int64, error) {
	p, n, err := buildProjection(ctx, e, p2Query, map[string]expr.Value{"maxBidders": expr.IntegerValue(p2MaxBidders)}, false)
	if err != nil {
		return nil, 0, fmt.Errorf("portalbase: projection P2: %w", err)
	}
	return p, n, nil
}
