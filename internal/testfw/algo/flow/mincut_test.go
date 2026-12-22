package flow_test

import (
	"context"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search/flow"
)

// requireCut checks that both forms cut w at weight want with a valid witness,
// and leave w unchanged.
func requireCut(t *testing.T, what string, w []int, n, want int) {
	t.Helper()
	before := slices.Clone(w)
	cut, err := flow.StoerWagnerCtx(context.Background(), w, n)
	if err != nil || cut.Weight != want {
		t.Fatalf("%s: StoerWagnerCtx = %+v, %v, want weight %d\nn=%d w=%v", what, cut, err, want, n, w)
	}
	if n < 2 {
		if cut.A != nil || cut.B != nil {
			t.Fatalf("%s: sides %v and %v for %d vertices, want none", what, cut.A, cut.B, n)
		}
	} else if err := oracle.CheckGlobalCut(w, n, cut.A, cut.B, cut.Weight); err != nil {
		t.Fatalf("%s: StoerWagnerCtx: %v\nn=%d w=%v", what, err, n, w)
	}
	if err := oracle.Identical(cut, flow.StoerWagner(w, n)); err != nil {
		t.Fatalf("%s: StoerWagner against StoerWagnerCtx: %v", what, err)
	}
	if !slices.Equal(before, w) {
		t.Fatalf("%s: the weight matrix changed", what)
	}
}

func drawMatrix(r *rand.Rand, d oracle.Domain, n int) ([]int, int) {
	g := oracle.Generate[int64](r, d, oracle.Spec{N: n})
	return oracle.WeightMatrix(g), g.N
}

// TestMinCutOracle compares the weight with the exhaustive minimum over every
// bipartition, and with n−1 minimum source–sink cuts on larger graphs, on every
// domain of non-negative weights.
func TestMinCutOracle(t *testing.T) {
	testfw.Begin(t)
	for _, d := range oracle.NonNegativeDomains[int64]() {
		t.Run(string(d), func(t *testing.T) {
			r := testfw.Begin(t).Rand()
			brute, byFlow, positive := 0, 0, 0
			check := func(n int) {
				w, n := drawMatrix(r, d, n)
				var want int
				if n <= 9 {
					want = oracle.GlobalMinCut(w, n)
					brute++
				} else {
					want = oracle.GlobalMinCutByFlow(w, n)
					byFlow++
				}
				requireCut(t, "random graph", w, n, want)
				if want > 0 {
					positive++
				}
			}
			for range testfw.AtLeast(r, 8) {
				check(2 + r.IntN(8))
			}
			if d != oracle.DomainBigID { // hundreds of vertices already
				check(14)
			}
			t.Logf("compared %d graphs with every bipartition and %d with source–sink cuts, %d with a positive cut", brute, byFlow, positive)
			if (d == oracle.DomainCyc || d == oracle.DomainDense || d == oracle.DomainTies) && positive == 0 {
				t.Error("every cut weighed 0")
			}
		})
	}
}

// TestMinCutMetamorphic checks the relations between the weights on a graph and
// on its transformations.
func TestMinCutMetamorphic(t *testing.T) {
	r := testfw.Begin(t).Rand()
	lowered := 0
	for i := range testfw.AtLeast(r, 40) {
		w, n := drawMatrix(r, testfw.Pick(r, []oracle.Domain{oracle.DomainCyc, oracle.DomainDense, oracle.DomainHub, oracle.DomainTies}), 3+r.IntN(9))
		weight := flow.StoerWagner(w, n).Weight
		at := func(m int, f func(i, j int) int) []int {
			out := make([]int, m*m)
			for i := range m {
				for j := range m {
					out[i*m+j] = f(i, j)
				}
			}
			return out
		}
		k := 2 + r.IntN(100)
		requireCut(t, "weights scaled", at(n, func(i, j int) int { return k * w[i*n+j] }), n, k*weight)
		p := r.Perm(n)
		requireCut(t, "vertices permuted", at(n, func(i, j int) int { return w[p[i]*n+p[j]] }), n, weight)
		requireCut(t, "diagonal filled", at(n, func(i, j int) int {
			if i == j {
				return 1 + i
			}
			return w[i*n+j]
		}), n, weight)
		// A vertex joined by one edge can always be cut off alone.
		host, x := r.IntN(n), r.IntN(2*weight+2)
		if i%4 == 0 {
			x = 0 // disconnected
		}
		requireCut(t, "pendant vertex", at(n+1, func(i, j int) int {
			switch {
			case i < n && j < n:
				return w[i*n+j]
			case min(i, j) == host:
				return x
			}
			return 0
		}), n+1, min(weight, x))
		if x < weight {
			lowered++
		}
	}
	if lowered == 0 {
		t.Error("no pendant vertex lowered the cut")
	}
}

// TestMinCutGoldens compares the weight with networkx.
func TestMinCutGoldens(t *testing.T) {
	testfw.Begin(t)
	files := golden.LoadFamily(t, "mincut")
	for _, f := range files {
		g := f.Graph(t)
		requireCut(t, f.ID(), oracle.WeightMatrix(g), g.N, f.Values.Int(t, "weight"))
	}
	t.Logf("compared %d goldens", len(files))
}

// TestMinCutErrors checks malformed matrices, the weight bound on both sides,
// and that every phase polls the context.
func TestMinCutErrors(t *testing.T) {
	r := testfw.Begin(t).Rand()
	const half = math.MaxInt / 2
	requireCut(t, "largest total weight", []int{1, half, half, 0}, 2, half)
	cases := []struct {
		name string
		w    []int
		n    int
		want error
	}{
		{"negative size", nil, -1, flow.ErrInvalidInput},
		{"weights without vertices", []int{0}, 0, flow.ErrInvalidInput},
		{"too few weights", make([]int, 8), 3, flow.ErrInvalidInput},
		{"too many weights", make([]int, 10), 3, flow.ErrInvalidInput},
		{"a size whose square overflows", nil, 1 << 32, flow.ErrInvalidInput},
		{"negative weight", []int{0, -1, -1, 0}, 2, flow.ErrInvalidInput},
		{"negative diagonal", []int{-1, 1, 1, 0}, 2, flow.ErrInvalidInput},
		{"asymmetric", []int{0, 1, 2, 0}, 2, flow.ErrInvalidInput},
		{"total weight above the int range", []int{2, half, half, 0}, 2, flow.ErrCapacityOverflow},
	}
	refused := make([]oracle.Refusal, 0, len(cases))
	for _, c := range cases {
		refused = append(refused, oracle.Refusal{Name: c.name, Want: c.want, Run: func() error {
			cut, err := flow.StoerWagnerCtx(t.Context(), c.w, c.n)
			if e := oracle.Identical(flow.MinCutResult{}, cut); e != nil {
				t.Errorf("%s: the refused matrix yields %+v", c.name, cut)
			}
			if e := oracle.Identical(flow.MinCutResult{}, flow.StoerWagner(c.w, c.n)); e != nil {
				t.Errorf("%s: StoerWagner yields a cut: %v", c.name, e)
			}
			return err
		}})
	}
	w, n := drawMatrix(r, oracle.DomainCyc, 12)
	run := func(ctx context.Context) error { _, err := flow.StoerWagnerCtx(ctx, w, n); return err }
	(&oracle.Errors{Name: "StoerWagnerCtx", Ctx: run, Refused: refused}).Check(t)
	oracle.CheckPolls(t, (n-1)/oracle.GranularityOf("stoer-wagner").Steps, run)
}

// TestMinCutDetector proves the judgement rejects a witness whose weight is
// right for another cut, and a valid cut that is not minimum.
func TestMinCutDetector(t *testing.T) {
	testfw.Begin(t)
	// The path 0 –5– 1 –1– 2 –5– 3.
	g := &oracle.Graph[int64]{N: 4, Arcs: []oracle.Arc[int64]{{From: 0, To: 1, W: 5}, {From: 1, To: 2, W: 1}, {From: 2, To: 3, W: 5}}}
	w := oracle.WeightMatrix(g)
	cut := flow.StoerWagner(w, g.N)
	if cut.Weight != 1 {
		t.Fatalf("the cut weighs %d, want 1", cut.Weight)
	}
	if oracle.CheckGlobalCut(w, g.N, []int{0}, []int{1, 2, 3}, cut.Weight) == nil {
		t.Error("the certificate accepts the side {0} at the weight of another cut")
	}
	if err := oracle.CheckGlobalCut(w, g.N, []int{0}, []int{1, 2, 3}, 5); err != nil {
		t.Errorf("the certificate rejects a valid cut: %v", err)
	}
	if oracle.GlobalMinCut(w, g.N) == 5 || oracle.GlobalMinCut(w, g.N) != oracle.GlobalMinCutByFlow(w, g.N) {
		t.Error("the references accept a cut that is not minimum")
	}
}
