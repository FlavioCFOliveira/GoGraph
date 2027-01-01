package structure_test

import (
	"context"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// must fails the test when err is not nil, printing the input.
func must(t *testing.T, what string, input any, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v\n%v", what, err, input)
	}
}

// draw returns a graph of domain d with lo to hi ids (at most bigID live ones in
// the domain that spreads them over a larger id space). Weights are ignored by
// every algorithm of this package, so every domain is a valid input.
func draw(env *testfw.Env, d oracle.Domain, lo, hi, bigID int) *oracle.Graph[float64] {
	n := testfw.IntBetween(env.Rand(), lo, hi)
	if d == oracle.DomainBigID {
		n = min(n, bigID)
	}
	return oracle.Generate[float64](env.Rand(), d, oracle.Spec{N: n})
}

func symmetric(t *testing.T, g *oracle.Graph[float64]) *csr.CSR[float64] {
	t.Helper()
	return g.CSR(t).BuildSymmetric()
}

// concurrently runs run in four goroutines and requires each result to be
// identical to want.
func concurrently[R any](t *testing.T, what string, want R, run func() R) {
	t.Helper()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := oracle.Identical(want, run()); err != nil {
				t.Errorf("%s, concurrent run: %v", what, err)
			}
		}()
	}
	wg.Wait()
}

// checkStore duels a store entry point, which reads the undirected projection,
// with the CSR one, and checks its error contract.
func checkStore[R any](t *testing.T, ls *oracle.LoadedStore[float64], name string,
	onCSR func(ctx context.Context, c *csr.CSR[float64]) (R, error),
	onStore func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, b *memtrack.Account) (R, error),
) {
	t.Helper()
	oracle.DuelStore(t, ls, search.ProjectUndirected, onCSR, onStore)
	call := func(ctx context.Context, revoked func() bool, b *memtrack.Account) error {
		_, err := onStore(ctx, ls.CSRSource(revoked), storecsr.Filter{}, b)
		return err
	}
	(&oracle.Errors{
		Name:   name,
		Ctx:    func(ctx context.Context) error { return call(ctx, nil, oracle.NewAccount(t, 0)) },
		Budget: func(ctx context.Context, b *memtrack.Account) error { return call(ctx, nil, b) },
		Revoked: func(ctx context.Context) error {
			return call(ctx, func() bool { return true }, oracle.NewAccount(t, 0))
		},
	}).Check(t)
}
