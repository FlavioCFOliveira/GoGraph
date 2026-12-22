package spectral_test

import (
	"context"
	"math"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// scored is the answer of an iterative algorithm.
type scored struct {
	Score []float64
	Iters int
}

func pack(score []float64, iters int, err error) (scored, error) { return scored{score, iters}, err }

// must fails the test when err is not nil, printing the input.
func must(t *testing.T, what string, input any, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v\n%v", what, err, input)
	}
}

// draw returns a graph of domain d with lo to hi ids; the algorithms of this
// package ignore the weights, so every domain is a valid input.
func draw(env *testfw.Env, d oracle.Domain, lo, hi int) *oracle.Graph[float64] {
	n := testfw.IntBetween(env.Rand(), lo, hi)
	if d == oracle.DomainBigID {
		n = min(n, 10)
	}
	return oracle.Generate[float64](env.Rand(), d, oracle.Spec{N: n})
}

// moved returns score at the ids place maps the old ones to, and 0 at the other
// ids of [0, n).
func moved[I ~uint64](score []float64, n int, place []I) []float64 {
	out := make([]float64, n)
	for v, x := range score {
		out[place[v]] = x
	}
	return out
}

func maxOutDegree(g *oracle.Graph[float64]) int { return oracle.MaxInDegree(g.Reverse()) }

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

type storeRun func(ctx context.Context, src storecsr.Source[float64], f storecsr.Filter, p search.Projection,
	b *memtrack.Account) (scored, error)

// storeErrors checks the error contract of a store entry point; projected is
// false for one that takes no projection.
func storeErrors(t *testing.T, ls *oracle.LoadedStore[float64], name string, projected bool, run storeRun) {
	t.Helper()
	call := func(ctx context.Context, revoked func() bool, p search.Projection, b *memtrack.Account) error {
		out, err := run(ctx, ls.CSRSource(revoked), storecsr.Filter{}, p, b)
		if err != nil && out.Score != nil {
			t.Errorf("%s returns scores with the error %v", name, err)
		}
		return err
	}
	e := &oracle.Errors{
		Name: name,
		Ctx: func(ctx context.Context) error {
			return call(ctx, nil, search.ProjectOutgoing, oracle.NewAccount(t, 0))
		},
		Budget: func(ctx context.Context, b *memtrack.Account) error { return call(ctx, nil, search.ProjectOutgoing, b) },
		Revoked: func(ctx context.Context) error {
			return call(ctx, func() bool { return true }, search.ProjectOutgoing, oracle.NewAccount(t, 0))
		},
	}
	if projected {
		e.Projection = func(ctx context.Context, p search.Projection) error {
			return call(ctx, nil, p, oracle.NewAccount(t, 0))
		}
	}
	e.Check(t)
}

// badUnit lists the values an option in (0, 1), 0 meaning the default, refuses.
func badUnit() map[string]float64 {
	return map[string]float64{
		"-0.1": -0.1, "1": 1, "1.5": 1.5, "NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1),
	}
}

// badTolerance lists the values a tolerance refuses.
func badTolerance() map[string]float64 {
	return map[string]float64{"-1e-9": -1e-9, "NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1)}
}
