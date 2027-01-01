package oracle

import (
	"cmp"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// Values GoGraph reports at an id without an incident arc.
const (
	// GhostLabel is the label WCC, Leiden and label propagation report.
	GhostLabel = -1
	// GhostScore is the coreness and every centrality score.
	GhostScore = 0
	// Unmatched is the sentinel of an unmatched vertex in search.Matching.
	Unmatched = ^graph.NodeID(0)
)

// U is the unit roundoff of float64, 2^−53.
const U = 1.0 / (1 << 53)

// Compare judges a variant's result against the base result: nil when they
// agree, else an error that says where they differ.
type Compare[R any] func(base, got R) error

// Identical is the exact [Compare]: deep equality in which floating-point
// numbers are compared bit by bit (NaN equals the same NaN, -0 differs from +0)
// and a nil slice equals an empty one. It reads unexported fields, so result
// types such as *search.APSP compare as a whole.
func Identical[R any](base, got R) error {
	return identical(reflect.ValueOf(&base).Elem(), reflect.ValueOf(&got).Elem(), "result")
}

func identical(a, b reflect.Value, path string) error {
	if a.IsValid() != b.IsValid() {
		return fmt.Errorf("%s: only one side is set", path)
	}
	if !a.IsValid() {
		return nil
	}
	if a.Type() != b.Type() {
		return fmt.Errorf("%s: types %s and %s", path, a.Type(), b.Type())
	}
	switch a.Kind() {
	case reflect.Float32, reflect.Float64:
		if x, y := a.Float(), b.Float(); math.Float64bits(x) != math.Float64bits(y) {
			return fmt.Errorf("%s: %v (%x) and %v (%x)", path, x, x, y, y)
		}
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return fmt.Errorf("%s: lengths %d and %d", path, a.Len(), b.Len())
		}
		for i := range a.Len() {
			if err := identical(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Struct:
		for i := range a.NumField() {
			if err := identical(a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name); err != nil {
				return err
			}
		}
	case reflect.Pointer, reflect.Interface:
		if a.IsNil() != b.IsNil() {
			return fmt.Errorf("%s: nil and non-nil", path)
		}
		if !a.IsNil() {
			return identical(a.Elem(), b.Elem(), path)
		}
	case reflect.Map:
		if a.Len() != b.Len() {
			return fmt.Errorf("%s: %d and %d entries", path, a.Len(), b.Len())
		}
		for _, k := range a.MapKeys() {
			if err := identical(a.MapIndex(k), b.MapIndex(k), fmt.Sprintf("%s[%v]", path, k)); err != nil {
				return err
			}
		}
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return fmt.Errorf("%s: kind %s cannot be compared", path, a.Kind())
	default:
		if !a.Equal(b) {
			return fmt.Errorf("%s: %v and %v", path, a, b)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Partitions.

// CanonicalLabels renumbers labels by first occurrence in ascending index and
// returns the number of classes; negative labels ([GhostLabel]) stay -1. It is
// the numbering of WCC and Leiden: the rank of each class's smallest id.
func CanonicalLabels(labels []int) (canon []int, classes int) {
	canon = make([]int, len(labels))
	rank := map[int]int{}
	for i, l := range labels {
		if l < 0 {
			canon[i] = GhostLabel
			continue
		}
		c, ok := rank[l]
		if !ok {
			c = len(rank)
			rank[l] = c
		}
		canon[i] = c
	}
	return canon, len(rank)
}

// SamePartition returns an error unless a and b, two labellings of the same ids,
// put the same ids together and leave the same ids unlabelled (negative).
func SamePartition(a, b []int) error {
	if len(a) != len(b) {
		return fmt.Errorf("labellings of %d and %d ids", len(a), len(b))
	}
	x, _ := CanonicalLabels(a)
	y, _ := CanonicalLabels(b)
	for i := range x {
		if x[i] != y[i] {
			return fmt.Errorf("id %d: class %d and class %d in canonical numbering", i, x[i], y[i])
		}
	}
	return nil
}

// LabelsOf returns the labelling of [0, n) in which id v has the index of the
// class that contains it, and -1 when none does. It returns an error when an id
// is out of range or lies in two classes, or a class is empty.
func LabelsOf(n int, classes [][]graph.NodeID) ([]int, error) {
	labels := make([]int, n)
	for i := range labels {
		labels[i] = GhostLabel
	}
	for c, class := range classes {
		if len(class) == 0 {
			return nil, fmt.Errorf("class %d is empty", c)
		}
		for _, v := range class {
			if v >= nid(n) {
				return nil, fmt.Errorf("class %d holds id %d outside [0, %d)", c, v, n)
			}
			if labels[v] >= 0 {
				return nil, fmt.Errorf("id %d lies in classes %d and %d", v, labels[v], c)
			}
			labels[v] = c
		}
	}
	return labels, nil
}

// SameClasses returns an error unless a and b hold the same classes, whatever
// the order of the classes and of their members.
func SameClasses(a, b [][]graph.NodeID) error {
	x, y := sortedClasses(a), sortedClasses(b)
	if len(x) != len(y) {
		return fmt.Errorf("%d and %d classes: %v and %v", len(x), len(y), x, y)
	}
	for i := range x {
		if !slices.Equal(x[i], y[i]) {
			return fmt.Errorf("classes differ: %v and %v", x[i], y[i])
		}
	}
	return nil
}

func sortedClasses(classes [][]graph.NodeID) [][]graph.NodeID {
	out := make([][]graph.NodeID, len(classes))
	for i, c := range classes {
		out[i] = slices.Clone(c)
		slices.Sort(out[i])
	}
	slices.SortFunc(out, slices.Compare[[]graph.NodeID])
	return out
}

// SameBag returns an error unless a and b hold the same elements with the same
// multiplicities, in any order; it compares bags of paths, trails and rows.
func SameBag[E cmp.Ordered](a, b [][]E) error {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.SortFunc(x, slices.Compare[[]E])
	slices.SortFunc(y, slices.Compare[[]E])
	for i := range min(len(x), len(y)) {
		if c := slices.Compare(x[i], y[i]); c < 0 {
			return fmt.Errorf("%v occurs more often on the first side", x[i])
		} else if c > 0 {
			return fmt.Errorf("%v occurs more often on the second side", y[i])
		}
	}
	if len(x) != len(y) {
		return fmt.Errorf("%d and %d elements", len(x), len(y))
	}
	return nil
}

// ---------------------------------------------------------------------------
// Tolerances. Every bound is derived; see the cited source.

// L1 returns ‖a − b‖₁. The vectors must have equal length.
func L1(a, b []float64) float64 {
	var s float64
	for i := range a {
		s += math.Abs(a[i] - b[i])
	}
	return s
}

// WithinL1 returns an error unless a and b have equal length, no NaN, and
// ‖a − b‖₁ ≤ tol.
func WithinL1(a, b []float64, tol float64) error {
	if len(a) != len(b) {
		return fmt.Errorf("vectors of %d and %d values", len(a), len(b))
	}
	if d := L1(a, b); !(d <= tol) {
		return fmt.Errorf("L1 distance %g exceeds %g", d, tol)
	}
	return nil
}

// WithinAbs returns an error unless a and b have equal length and
// |a[i] − b[i]| ≤ tol everywhere.
func WithinAbs(a, b []float64, tol float64) error {
	return within(a, b, func(float64) float64 { return tol })
}

// WithinRel returns an error unless a and b have equal length and
// |a[i] − b[i]| ≤ rel·|a[i]| everywhere.
func WithinRel(a, b []float64, rel float64) error {
	return within(a, b, func(x float64) float64 { return rel * math.Abs(x) })
}

func within(a, b []float64, tol func(float64) float64) error {
	if len(a) != len(b) {
		return fmt.Errorf("vectors of %d and %d values", len(a), len(b))
	}
	for i := range a {
		if a[i] == b[i] {
			continue
		}
		if d := math.Abs(a[i] - b[i]); !(d <= tol(a[i])) {
			return fmt.Errorf("index %d: %v and %v differ by %g, more than %g", i, a[i], b[i], d, tol(a[i]))
		}
	}
	return nil
}

// WithinRat returns an error unless got[i] is within tol·max(1, want[i]) of the
// exact rational want[i] everywhere. The difference is formed exactly.
func WithinRat(want []*big.Rat, got []float64, tol float64) error {
	if len(want) != len(got) {
		return fmt.Errorf("vectors of %d and %d values", len(want), len(got))
	}
	for i, w := range want {
		g := new(big.Rat).SetFloat64(got[i])
		if g == nil {
			return fmt.Errorf("index %d: %v is not finite", i, got[i])
		}
		d, _ := g.Sub(g, w).Float64()
		x, _ := w.Float64()
		if math.Abs(d) > tol*max(1, math.Abs(x)) {
			return fmt.Errorf("index %d: %v, want %s (%v)", i, got[i], w.RatString(), x)
		}
	}
	return nil
}

// BrandesParallelTol returns the relative tolerance 2·n·u between the serial and
// a parallel Brandes sum of n sources: only the order of the n non-negative
// additions differs, and each order has relative error at most (n−1)·u
// (Higham, Accuracy and Stability of Numerical Algorithms, 2nd ed., §4.2).
func BrandesParallelTol(n int) float64 { return 2 * float64(n) * U }

// HarmonicTol returns the relative tolerance 4·n·u of a harmonic centrality:
// n rounded reciprocals summed in any order and one division (Higham §4.2).
func HarmonicTol(n int) float64 { return 4 * float64(n) * U }

// GraphalyticsTol is the relative tolerance of the LDBC Graphalytics epsilon
// match (specification v1.0.5).
const GraphalyticsTol = 1e-4

// PageRankStepBound returns the L1 distance from the fixed point implied by the
// last step ‖x_k − x_{k−1}‖₁: d/(1−d)·step. The PageRank map with uniform
// dangling redistribution contracts L1 distances by d (Banach; Langville and
// Meyer, Google's PageRank and Beyond, 2006, ch. 4).
func PageRankStepBound(damping, step float64) float64 { return damping / (1 - damping) * step }

// PageRankRestartTol returns the L1 tolerance 2d/(1−d)·tol between two runs that
// stopped at a step below tol from different starts: each is within
// [PageRankStepBound] of the same fixed point.
func PageRankRestartTol(damping, tol float64) float64 { return 2 * PageRankStepBound(damping, tol) }

// PageRankResidualBound returns the L1 distance from the fixed point implied by
// the residual ‖x − F(x)‖₁: residual/(1−d).
func PageRankResidualBound(damping, residual float64) float64 { return residual / (1 - damping) }

// KatzBound returns the maximum-norm distance from the solution of
// (I − αAᵀ)x = b implied by a residual of maximum norm r: r/(1 − α·maxIn), from
// the Neumann series, since ‖αAᵀ‖∞ = α·maxIn < 1.
func KatzBound(residual, alpha float64, maxIn int) float64 {
	return residual / (1 - alpha*float64(maxIn))
}

// DavisKahanBound returns the bound ‖r‖₂/gap on the sine of the angle between a
// unit vector with Rayleigh residual r and the dominant eigenvector of a
// symmetric matrix whose dominant eigenvalue is separated by gap (Davis and
// Kahan, SIAM J. Numer. Anal. 7(1), 1970).
func DavisKahanBound(residual, gap float64) float64 { return residual / gap }

// JohnsonCellTol returns the absolute tolerance (k+4)·u·(sum + |hi| + |hj|) of
// one cell of Johnson's matrix on non-dyadic weights: a path of k arcs with
// absolute weight sum sum, reweighted by the potentials hi and hj (Higham §3.1).
func JohnsonCellTol(k int, sum, hi, hj float64) float64 {
	return float64(k+4) * U * (sum + math.Abs(hi) + math.Abs(hj))
}
