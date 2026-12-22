package matching_test

import (
	"context"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/golden"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// assign solves c, certifies the answer and returns its total. The input must
// not change.
func assign(t *testing.T, c *oracle.CostMatrix) float64 {
	t.Helper()
	before := slices.Clone(c.Cost)
	a, err := search.HungarianCtx(context.Background(), c.Cost, c.N, c.M)
	if err != nil {
		t.Fatalf("Hungarian: %v\n%+v", err, c)
	}
	if err := oracle.CheckAssignment(c, a.RowToCol, a.TotalCost); err != nil {
		t.Fatalf("Hungarian: %v\nassignment %+v\n%+v", err, a, c)
	}
	if err := oracle.Identical(before, c.Cost); err != nil {
		t.Fatalf("Hungarian changed the cost matrix: %v", err)
	}
	return a.TotalCost
}

// costs draws an n×m matrix of one of three kinds, every sum exact: the
// oracle's dyadic costs, few distinct small integers, integers up to 2^40.
func costs(env *testfw.Env, kind, n, m int) *oracle.CostMatrix {
	r := env.Rand()
	c := oracle.RandomCosts(r, n, m)
	for i := range c.Cost {
		switch kind % 3 {
		case 1:
			c.Cost[i] = float64(r.IntN(4) - 1)
		case 2:
			c.Cost[i] = float64(r.Int64N(1<<41+1) - 1<<40)
		}
	}
	return c
}

// TestAssignmentOracle compares the total with the exhaustive minimum and
// certifies the assignment, on every shape up to 6×7 and on 7×8.
func TestAssignmentOracle(t *testing.T) {
	env := testfw.Begin(t)
	compared, wide, ties := 0, 0, 0
	check := func(kind, n, m int) {
		t.Helper()
		c := costs(env, kind, n, m)
		if got, want := assign(t, c), oracle.BestAssignment(c); got != want {
			t.Fatalf("Hungarian costs %v, want %v\n%+v", got, want, c)
		}
		compared++
		if n < m {
			wide++
		}
		if kind%3 == 1 {
			ties++
		}
	}
	for range testfw.AtLeast(env.Rand(), 3) {
		for n := range 7 {
			for m := n; m <= 7; m++ {
				for kind := range 3 {
					check(kind, n, m)
				}
			}
		}
	}
	check(0, 7, 8)
	check(1, 7, 8)
	t.Logf("compared %d assignments, %d with more columns than rows, %d with ties", compared, wide, ties)

	// Larger matrices: the certificate alone.
	for kind := range 6 {
		n := 12 + env.Rand().IntN(8)
		assign(t, costs(env, kind, n, n+env.Rand().IntN(8)))
	}
}

// TestAssignmentMetamorphic checks the relations between the totals of a matrix
// and of its transformations.
func TestAssignmentMetamorphic(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for i := range testfw.AtLeast(r, 40) {
		n := 1 + r.IntN(8)
		m := n + r.IntN(4)*(i%2) // square every other time
		c := costs(env, i, n, m)
		total := assign(t, c)
		mapped := func(what string, want float64, f func(row, col int, x float64) float64) {
			t.Helper()
			d := &oracle.CostMatrix{N: n, M: m, Cost: make([]float64, n*m)}
			for k, x := range c.Cost {
				d.Cost[k] = f(k/m, k%m, x)
			}
			if got := assign(t, d); got != want {
				t.Fatalf("%s: total %v, want %v\n%+v", what, got, want, c)
			}
		}
		row, col, shift := r.IntN(n), r.IntN(m), float64(r.IntN(2001)-1000)
		mapped("a row shifted", total+shift, func(i, _ int, x float64) float64 {
			if i == row {
				return x + shift
			}
			return x
		})
		mapped("scaled", total*3, func(_, _ int, x float64) float64 { return x * 3 })
		if n != m {
			continue
		}
		mapped("a column shifted", total+shift, func(_, j int, x float64) float64 {
			if j == col {
				return x + shift
			}
			return x
		})
		mapped("transposed", total, func(i, j int, _ float64) float64 { return c.Cost[j*m+i] })
	}
}

// TestAssignmentGoldens compares the total with scipy.
func TestAssignmentGoldens(t *testing.T) {
	testfw.Begin(t)
	files := golden.LoadFamily(t, "assignment")
	for _, f := range files {
		t.Run(f.Name, func(t *testing.T) {
			if got, want := assign(t, f.CostMatrix(t)), f.Values.Float(t, "total"); got != want {
				t.Errorf("Hungarian costs %v, scipy %v", got, want)
			}
		})
	}
	t.Logf("compared %d goldens", len(files))
}

// TestAssignmentErrors compares the plain entry point with the Ctx one and
// checks shapes, non-finite costs and cancellation.
func TestAssignmentErrors(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, shape := range [][2]int{{0, 0}, {0, 3}, {1, 1}, {4, 4}, {3, 6}, {4, 3}} {
		c := costs(env, 0, shape[0], shape[1])
		oracle.Duel(t,
			oracle.Variant[search.Assignment]{Name: "HungarianCtx", Run: func(ctx context.Context) (search.Assignment, error) {
				return search.HungarianCtx(ctx, c.Cost, c.N, c.M)
			}},
			oracle.Variant[search.Assignment]{Name: fmt.Sprintf("Hungarian %dx%d", c.N, c.M), Run: func(context.Context) (search.Assignment, error) {
				return search.Hungarian(c.Cost, c.N, c.M)
			}})
	}
	const n, m = 9, 12
	c := costs(env, 0, n, m)
	run := func(ctx context.Context) error { _, err := search.HungarianCtx(ctx, c.Cost, n, m); return err }
	refuse := func(name string, cost []float64, n, m int) oracle.Refusal {
		return oracle.Refusal{Name: name, Want: search.ErrInvalidInput, Run: func() error {
			a, err := search.HungarianCtx(t.Context(), cost, n, m)
			if a.RowToCol != nil || a.TotalCost != 0 {
				return fmt.Errorf("a refused input yields %+v", a)
			}
			return err
		}}
	}
	e := oracle.Errors{Name: "HungarianCtx", Ctx: run, Refused: []oracle.Refusal{
		refuse("more rows than columns", make([]float64, 6), 3, 2),
		refuse("rows without a column", nil, 2, 0),
		refuse("negative rows", nil, -1, 2),
		refuse("negative columns", nil, 0, -1),
		refuse("two negative dimensions", make([]float64, 2), -1, -2),
		refuse("too few costs", make([]float64, 5), 2, 3),
		refuse("too many costs", make([]float64, 7), 2, 3),
		refuse("a size that overflows", nil, 1<<32, 1<<32),
	}}
	for _, x := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		bad := slices.Clone(c.Cost)
		bad[r.IntN(len(bad))] = x
		e.Refused = append(e.Refused, refuse(fmt.Sprint("cost ", x), bad, n, m))
	}
	e.Check(t)
	// The godoc promises a poll per row and one per step of its augmenting
	// search, of which every row takes at least one.
	oracle.CheckPolls(t, 2*n, run)
}

// TestAssignmentDetector proves the certificate rejects an assignment that is
// valid and correctly summed but not cheapest.
func TestAssignmentDetector(t *testing.T) {
	env := testfw.Begin(t)
	rejected := 0
	for range 20 {
		c := costs(env, 0, 5, 6)
		a, err := search.Hungarian(c.Cost, c.N, c.M)
		if err != nil {
			t.Fatal(err)
		}
		cols := slices.Clone(a.RowToCol)
		cols[0], cols[1] = cols[1], cols[0]
		var total float64
		for i, j := range cols {
			total += c.Cost[i*c.M+j]
		}
		if total == a.TotalCost {
			continue // a tie: also cheapest
		}
		rejected++
		if oracle.CheckAssignment(c, cols, total) == nil {
			t.Fatalf("the certificate accepts %v of cost %v, the minimum is %v\n%+v", cols, total, a.TotalCost, c)
		}
	}
	if rejected == 0 {
		t.Error("no exchange changed the total")
	}
}
