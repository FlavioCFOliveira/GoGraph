package datasets

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/bench/dimacs9"
	"github.com/FlavioCFOliveira/GoGraph/bench/ldbc"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/bench/rmat"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
)

// csrfixSpec returns the csrfix spec of row d, seeded as the bench seeds a
// fixture of generator gen (csrfix.Family.SpecFor) with seed syntheticSeed.
func csrfixSpec(d *Dataset) csrfix.Spec {
	return csrfix.Spec{Name: d.Name, Gen: d.gen, Nodes: 1 << d.size, Degree: int(d.degree),
		Seed: csrfix.Mix(syntheticSeed ^ csrfix.HashString(d.gen))}
}

// loadCSRFix generates a csrfix row; its ids are already dense.
func loadCSRFix(d *Dataset) (*ArcSet, error) {
	g, err := csrfix.Generate(csrfixSpec(d))
	if err != nil {
		return nil, err
	}
	return &ArcSet{N: g.N, Src: g.Src, Dst: g.Dst, W: g.W, Directed: d.gen != csrfix.GenSimple, Weighted: true}, nil
}

func int64Weight(w int64) float64 { return float64(w) }

// loadRMAT generates a bench/rmat row: 2^size vertices, edge factor degree,
// the Graph500 quadrants of rmat.DefaultSpec, seed syntheticSeed. The
// generator gives every edge weight 1, so the row is unweighted.
func loadRMAT(d *Dataset) (*ArcSet, error) {
	spec := rmat.DefaultSpec()
	spec.Scale, spec.EdgeFactor, spec.Seed = int(d.size), int(d.degree), syntheticSeed
	l := bulk.New(bulk.Options{MaxRows: int(d.degree << d.size)})
	if _, _, err := rmat.Generate(spec, l); err != nil {
		return nil, err
	}
	_, c, err := l.Finalise()
	if err != nil {
		return nil, err
	}
	return arcsFromSparse(c, int64Weight, true, false), nil
}

// loadDIMACS9 generates the bench/dimacs9 synthetic road-like graph.
func loadDIMACS9(ctx context.Context, d *Dataset) (*ArcSet, error) {
	adj, err := dimacs9.Synthetic(ctx, uint64(d.size), uint64(d.degree)) //nolint:gosec // G115: positive catalogue constants
	if err != nil {
		return nil, err
	}
	c, err := csr.BuildFromAdjListCtx(ctx, adj)
	if err != nil {
		return nil, err
	}
	return arcsFromSparse(c, int64Weight, true, true), nil
}

// loadLDBC generates the bench/ldbc synthetic social graph.
func loadLDBC(ctx context.Context, d *Dataset) (*ArcSet, error) {
	l := bulk.New(bulk.Options{MaxRows: int(d.degree)})
	ldbc.Synthetic(ctx, uint64(d.size), uint64(d.degree), l) //nolint:gosec // G115: positive catalogue constants
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, c, err := l.Finalise()
	if err != nil {
		return nil, err
	}
	return arcsFromSparse(c, int64Weight, true, true), nil
}

// snbSpec returns the fixture spec of an SNB row.
func snbSpec(d *Dataset) fixture.Spec {
	return fixture.Spec{Generator: fixture.GenLDBCSNB, Nodes: int(d.size), Degree: int(d.degree), Seed: syntheticSeed, Target: fixture.Store}
}

// loadSNB generates an SNB-like row: record i is node i, every relationship
// one arc with its weight.
func loadSNB(d *Dataset) (*ArcSet, error) {
	nodes, edges, err := fixture.Records(snbSpec(d))
	if err != nil {
		return nil, err
	}
	ids := make(map[string]graph.NodeID, len(nodes))
	for i, n := range nodes {
		ids[n.Key] = graph.NodeID(i)
	}
	a := &ArcSet{N: len(nodes), Directed: true, Weighted: true,
		Src: make([]graph.NodeID, len(edges)), Dst: make([]graph.NodeID, len(edges)), W: make([]float64, len(edges))}
	for k, e := range edges {
		s, ok1 := ids[e.Src]
		t, ok2 := ids[e.Dst]
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("relationship %q -> %q names an unknown node", e.Src, e.Dst)
		}
		a.Src[k], a.Dst[k], a.W[k] = s, t, e.Weight
	}
	return a, nil
}
