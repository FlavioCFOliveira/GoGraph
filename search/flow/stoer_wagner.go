package flow

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrInvalidInput is returned (wrapped, naming the violated rule) by
// [StoerWagnerCtx] when its weight matrix is malformed: n < 0,
// len(weights) != n*n, a negative weight, or an asymmetric matrix
// (w[i*n+j] != w[j*n+i]). An asymmetric matrix has no defined
// undirected cut, so it is rejected rather than assumed symmetric.
var ErrInvalidInput = errors.New("flow: invalid input")

// MinCutResult is the output of [StoerWagner].
//
// A and B are allocated fresh by the run that produced them and alias neither
// each other nor the caller's weight matrix, which [StoerWagnerCtx] copies
// before it merges vertices, so the receiving caller owns the result outright
// and may read it concurrently from any number of goroutines. Nothing in this
// package writes to a MinCutResult once it has been returned; a caller that
// mutates A or B must synchronise those writes itself.
type MinCutResult struct {
	A      []int // one side of the cut
	B      []int // the other side
	Weight int
}

// StoerWagner computes the global minimum cut on an undirected
// weighted graph represented as a dense n*n weight matrix in row-
// major order. Weights must be non-negative and the matrix symmetric
// (w[i*n+j] == w[j*n+i]); the diagonal is ignored by the cut.
//
// StoerWagner cannot surface an error in its signature: on any input
// [StoerWagnerCtx] rejects (see its error list) it returns the zero
// MinCutResult. n <= 1 yields a zero-weight result with nil sides.
//
// Complexity O(V^3) with the simple maximum-adjacency form.
func StoerWagner(weights []int, n int) MinCutResult {
	defer metrics.Time("search.flow.StoerWagner").Stop()
	out, _ := StoerWagnerCtx(context.Background(), weights, n)
	return out
}

// StoerWagnerCtx is the context-aware variant of [StoerWagner].
// ctx.Err() is checked at every phase boundary; on cancellation
// returns (zero MinCutResult, wrapped ctx.Err()).
//
// Before any work it validates the matrix and returns the zero
// MinCutResult with:
//
//   - an error wrapping [ErrInvalidInput] when n < 0,
//     len(weights) != n*n, any weight is negative, or the matrix is
//     not symmetric;
//   - an error wrapping [ErrCapacityOverflow] when the sum of all
//     weights does not fit an int, the bound that keeps every merged
//     weight and cut-of-the-phase value exact.
func StoerWagnerCtx(ctx context.Context, weights []int, n int) (MinCutResult, error) {
	defer metrics.Time("search.flow.StoerWagnerCtx").Stop()
	if err := validateStoerWagner(weights, n); err != nil {
		metrics.IncCounter("search.flow.StoerWagnerCtx.errors", 1)
		return MinCutResult{}, err
	}
	if n <= 1 {
		return MinCutResult{Weight: 0}, nil
	}
	// Copy the matrix so we can merge vertices in place.
	w := make([]int, len(weights))
	copy(w, weights)
	alive := make([]bool, n)
	for i := range alive {
		alive[i] = true
	}
	// Group records which original vertices were merged into i.
	group := make([][]int, n)
	for i := 0; i < n; i++ {
		group[i] = []int{i}
	}

	bestWeight := -1
	var bestA []int

	for phase := 0; phase < n-1; phase++ {
		if err := ctx.Err(); err != nil {
			metrics.IncCounter("search.flow.StoerWagnerCtx.errors", 1)
			return MinCutResult{}, err
		}
		s, tIdx, cutOfPhase := maxAdjacencyPhase(w, alive, n)
		if bestWeight < 0 || cutOfPhase < bestWeight {
			bestWeight = cutOfPhase
			bestA = append([]int(nil), group[tIdx]...)
		}
		// Merge t into s: combine groups, sum edge weights.
		group[s] = append(group[s], group[tIdx]...)
		group[tIdx] = nil
		for i := 0; i < n; i++ {
			if i == s || i == tIdx || !alive[i] {
				continue
			}
			w[i*n+s] += w[i*n+tIdx]
			w[s*n+i] = w[i*n+s]
		}
		alive[tIdx] = false
	}

	inA := make(map[int]struct{}, len(bestA))
	for _, v := range bestA {
		inA[v] = struct{}{}
	}
	var b []int
	for i := 0; i < n; i++ {
		if _, ok := inA[i]; !ok {
			b = append(b, i)
		}
	}
	return MinCutResult{Weight: bestWeight, A: bestA, B: b}, nil
}

// validateStoerWagner checks the public-boundary contract of
// [StoerWagnerCtx]. n*n is never computed, so a huge n cannot overflow
// the length test. The total weight bounds every value the algorithm
// forms: a merged weight w[i][s] is a sum of entries of row i, and a
// cut-of-the-phase value is a sum of merged weights of distinct pairs.
func validateStoerWagner(weights []int, n int) error {
	if n < 0 {
		return fmt.Errorf("%w: StoerWagner n = %d is negative", ErrInvalidInput, n)
	}
	l := len(weights)
	if (n == 0 && l != 0) || (n > 0 && (l%n != 0 || l/n != n)) {
		return fmt.Errorf("%w: StoerWagner weights length %d, want n*n with n = %d", ErrInvalidInput, l, n)
	}
	sum := 0
	for i := 0; i < n; i++ {
		row := weights[i*n : i*n+n]
		for j, w := range row {
			if w < 0 {
				return fmt.Errorf("%w: StoerWagner weight w[%d][%d] = %d is negative", ErrInvalidInput, i, j, w)
			}
			if j > i && w != weights[j*n+i] {
				return fmt.Errorf("%w: StoerWagner matrix is asymmetric: w[%d][%d] = %d, w[%d][%d] = %d",
					ErrInvalidInput, i, j, w, j, i, weights[j*n+i])
			}
			if sum > math.MaxInt-w {
				return fmt.Errorf("%w: StoerWagner total weight exceeds the int range", ErrCapacityOverflow)
			}
			sum += w
		}
	}
	return nil
}

// maxAdjacencyPhase runs one maximum-adjacency-ordering phase.
// Returns the two vertices last added (s = penultimate, tIdx =
// last) plus the cut-of-the-phase weight (the weighted degree of
// tIdx at the moment it was picked).
func maxAdjacencyPhase(w []int, alive []bool, n int) (s, tIdx, cutOfPhase int) {
	inA := make([]bool, n)
	adjacency := make([]int, n)
	last := -1
	prev := -1
	for picks := 0; picks < countAlive(alive); picks++ {
		k := -1
		bestVal := -1
		for i := 0; i < n; i++ {
			if !alive[i] || inA[i] {
				continue
			}
			if adjacency[i] > bestVal {
				bestVal = adjacency[i]
				k = i
			}
		}
		inA[k] = true
		prev = last
		last = k
		cutOfPhase = bestVal
		for j := 0; j < n; j++ {
			if alive[j] && !inA[j] {
				adjacency[j] += w[k*n+j]
			}
		}
	}
	return prev, last, cutOfPhase
}

func countAlive(alive []bool) int {
	n := 0
	for _, a := range alive {
		if a {
			n++
		}
	}
	return n
}
