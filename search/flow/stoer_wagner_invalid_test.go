package flow

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStoerWagnerInvalidInput is the regression test of rmp #3629: a
// malformed weight matrix makes StoerWagnerCtx return an error wrapping
// ErrInvalidInput (ErrCapacityOverflow for an overflowing total) and
// StoerWagner return the zero MinCutResult, never a panic.
func TestStoerWagnerInvalidInput(t *testing.T) {
	_ = testfw.Begin(t)
	tests := []struct {
		name    string
		weights []int
		n       int
		want    error
	}{
		{name: "negative weight", weights: []int{0, -5, 0, -5, 0, 1, 0, 1, 0}, n: 3, want: ErrInvalidInput},
		{name: "short slice", weights: []int{0, 1}, n: 3, want: ErrInvalidInput},
		{name: "long slice", weights: []int{0, 1, 1, 0, 7}, n: 2, want: ErrInvalidInput},
		{name: "negative n", weights: []int{}, n: -1, want: ErrInvalidInput},
		{name: "asymmetric matrix", weights: []int{0, 1, 2, 0}, n: 2, want: ErrInvalidInput},
		{name: "overflowing pair of weights", weights: []int{0, math.MaxInt, math.MaxInt, 0}, n: 2, want: ErrCapacityOverflow},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, err := StoerWagnerCtx(context.Background(), tc.weights, tc.n)
			if !errors.Is(err, tc.want) {
				t.Fatalf("StoerWagnerCtx error = %v, want %v", err, tc.want)
			}
			if !isZeroMinCut(r) {
				t.Fatalf("StoerWagnerCtx result = %+v with an error, want the zero MinCutResult", r)
			}
			if r := StoerWagner(tc.weights, tc.n); !isZeroMinCut(r) {
				t.Fatalf("StoerWagner = %+v, want the zero MinCutResult", r)
			}
		})
	}
}

// TestStoerWagnerValidInputOracle checks that valid inputs keep their
// results under the rmp #3629 validation: for n in {0, 1, 2, 5} and random
// symmetric non-negative matrices drawn from env.Rand(), the cut weight
// equals a brute-force minimum over every bipartition, and the returned
// sides partition [0, n) into a cut of that weight.
func TestStoerWagnerValidInputOracle(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, n := range []int{0, 1, 2, 5} {
		for range testfw.AtLeast(r, 20) {
			w := make([]int, n*n)
			for i := range n {
				for j := i + 1; j < n; j++ {
					v := testfw.IntBetween(r, 0, 9)
					w[i*n+j], w[j*n+i] = v, v
				}
				w[i*n+i] = testfw.IntBetween(r, 0, 9) // the diagonal never enters a cut
			}
			got, err := StoerWagnerCtx(context.Background(), w, n)
			if err != nil {
				t.Fatalf("n=%d w=%v: %v", n, w, err)
			}
			if n <= 1 {
				if !isZeroMinCut(got) {
					t.Fatalf("n=%d: %+v, want the zero MinCutResult", n, got)
				}
				continue
			}
			if want := bruteMinCut(w, n); got.Weight != want {
				t.Fatalf("n=%d w=%v: Weight = %d, brute-force minimum = %d", n, w, got.Weight, want)
			}
			side := make([]int, n) // 1: in A, 2: in B
			for _, v := range got.A {
				side[v]++
			}
			for _, v := range got.B {
				side[v] += 2
			}
			cut := 0
			for i := range n {
				if side[i] != 1 && side[i] != 2 {
					t.Fatalf("n=%d w=%v: A=%v B=%v is not a partition", n, w, got.A, got.B)
				}
				for j := i + 1; j < n; j++ {
					if side[i] != side[j] {
						cut += w[i*n+j]
					}
				}
			}
			if len(got.A) == 0 || len(got.B) == 0 || cut != got.Weight {
				t.Fatalf("n=%d w=%v: A=%v B=%v cuts %d, Weight %d", n, w, got.A, got.B, cut, got.Weight)
			}
		}
	}
}

// bruteMinCut returns the minimum weight of a cut (S, V\S) with 0 in S and
// V\S non-empty, over every such S.
func bruteMinCut(w []int, n int) int {
	best := math.MaxInt
	for mask := 0; mask < 1<<(n-1)-1; mask++ {
		inS := func(v int) bool { return v == 0 || mask&(1<<(v-1)) != 0 }
		cut := 0
		for i := range n {
			for j := i + 1; j < n; j++ {
				if inS(i) != inS(j) {
					cut += w[i*n+j]
				}
			}
		}
		best = min(best, cut)
	}
	return best
}

func isZeroMinCut(r MinCutResult) bool { return r.A == nil && r.B == nil && r.Weight == 0 }
