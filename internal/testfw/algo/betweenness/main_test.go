package betweenness_test

import (
	"context"
	"math/big"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// ratTol is the tolerance against an exact score: a serial sum over the at most
// 384 sources of these graphs has a relative error far below it.
const ratTol = 1e-12

// kernel is one of the two algorithms with all its entry points.
type kernel struct {
	name        string
	weighted    bool
	domains     []oracle.Domain
	reference   func(g *oracle.Graph[float64]) []*big.Rat
	serial      func(c *csr.CSR[float64]) ([]float64, error)
	ctx         func(ctx context.Context, c *csr.CSR[float64]) ([]float64, error)
	parallel    func(c *csr.CSR[float64], workers int) ([]float64, error)
	parallelCtx func(ctx context.Context, c *csr.CSR[float64], workers int) ([]float64, error)
	store       func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, p search.Projection,
		b *memtrack.Account) ([]float64, error)
	parallelStore func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, p search.Projection,
		b *memtrack.Account, workers int) ([]float64, error)
}

func kernels() []kernel {
	return []kernel{
		{
			name:      "unweighted",
			domains:   oracle.Domains[float64](), // the weights are ignored, even NaN
			reference: oracle.Betweenness[float64],
			serial:    func(c *csr.CSR[float64]) ([]float64, error) { return centrality.Betweenness(c), nil },
			ctx:       centrality.BetweennessCtx[float64],
			parallel: func(c *csr.CSR[float64], workers int) ([]float64, error) {
				return centrality.BetweennessParallel(c, workers), nil
			},
			parallelCtx:   centrality.BetweennessParallelCtx[float64],
			store:         centrality.BetweennessStore[float64],
			parallelStore: centrality.BetweennessParallelStore[float64],
		},
		{
			name:          "weighted",
			weighted:      true,
			domains:       oracle.NonNegativeDomains[float64](),
			reference:     oracle.WeightedBetweenness[float64],
			serial:        centrality.WeightedBetweenness,
			ctx:           centrality.WeightedBetweennessCtx,
			parallel:      centrality.WeightedBetweennessParallel,
			parallelCtx:   centrality.WeightedBetweennessParallelCtx,
			store:         centrality.WeightedBetweennessStore,
			parallelStore: centrality.WeightedBetweennessParallelStore,
		},
	}
}

// draw returns a graph of domain d that k accepts: for the weighted algorithm a
// zero weight, which it refuses, becomes 1.
func (k *kernel) draw(env *testfw.Env, d oracle.Domain, lo, hi int) *oracle.Graph[float64] {
	r := env.Rand()
	n := testfw.IntBetween(r, lo, hi)
	if d == oracle.DomainBigID {
		n = min(n, 4) // up to 128 ids; the reference is O(N^4)
	}
	g := oracle.Generate[float64](r, d, oracle.Spec{N: n, Weights: oracle.WeightPositive})
	if !k.weighted {
		return g
	}
	return g.MapWeights(func(a oracle.Arc[float64]) float64 {
		if a.W == 0 {
			return 1
		}
		return a.W
	})
}

// must fails the test when err is not nil, printing the input.
func must(t *testing.T, what string, input any, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v\n%v", what, err, input)
	}
}

// concurrently runs run in four goroutines and requires each result to be
// identical to want.
func concurrently[R any](t *testing.T, what string, want R, run func() (R, error)) {
	t.Helper()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := run()
			if err == nil {
				err = oracle.Identical(want, got)
			}
			if err != nil {
				t.Errorf("%s, concurrent run: %v", what, err)
			}
		}()
	}
	wg.Wait()
}
