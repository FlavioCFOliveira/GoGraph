package ds_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/ds"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// unionFinder is the integer-element surface of ds.UnionFind[int] and
// ds.UnionFindSlice.
type unionFinder interface {
	Union(a, b int) bool
	Connected(a, b int) bool
	Find(x int) int
}

// checkUnionFind applies ops random Union, Connected and Find calls over
// elements [0, n) to uf and to a naive partition (one label per element,
// relabelled on union), and describes the first disagreement.
func checkUnionFind(r *rand.Rand, uf unionFinder, n, ops int) error {
	label := make([]int, n)
	for i := range label {
		label[i] = i
	}
	for i := range ops {
		a, b := r.IntN(n), r.IntN(n)
		switch r.IntN(3) {
		case 0:
			want := label[a] != label[b]
			if got := uf.Union(a, b); got != want {
				return fmt.Errorf("op %d: Union(%d, %d) = %v, want %v", i, a, b, got, want)
			}
			if want {
				from, to := label[b], label[a]
				for j := range label {
					if label[j] == from {
						label[j] = to
					}
				}
			}
		case 1:
			if got, want := uf.Connected(a, b), label[a] == label[b]; got != want {
				return fmt.Errorf("op %d: Connected(%d, %d) = %v, want %v", i, a, b, got, want)
			}
		default:
			fa, fb := uf.Find(a), uf.Find(b)
			if fa < 0 || fa >= n || label[fa] != label[a] {
				return fmt.Errorf("op %d: Find(%d) = %d, not a member of %d's set", i, a, fa, a)
			}
			if (fa == fb) != (label[a] == label[b]) {
				return fmt.Errorf("op %d: Find(%d) = %d, Find(%d) = %d, but same set is %v", i, a, fa, b, fb, label[a] == label[b])
			}
		}
	}
	return nil
}

// keyedUF adapts ds.UnionFind[int64] over biased keys to unionFinder: element
// i is keys[i].
type keyedUF struct {
	u    *ds.UnionFind[int64]
	keys []int64
	idx  map[int64]int
}

func (k keyedUF) Union(a, b int) bool     { return k.u.Union(k.keys[a], k.keys[b]) }
func (k keyedUF) Connected(a, b int) bool { return k.u.Connected(k.keys[a], k.keys[b]) }
func (k keyedUF) Find(x int) int {
	i, ok := k.idx[k.u.Find(k.keys[x])]
	if !ok {
		return -1
	}
	return i
}

// TestUnionFindModel requires ds.UnionFind (int elements and biased int64
// keys) and ds.UnionFindSlice to agree with a naive partition under random
// unions, before and after Reset, and Len to count introduced elements (or
// the universe for the slice form).
func TestUnionFindModel(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name string
		run  func(r *rand.Rand, n, ops int) error
	}{
		{"UnionFind-int", func(r *rand.Rand, n, ops int) error {
			u := ds.New[int]()
			if err := checkUnionFind(r, u, n, ops); err != nil {
				return err
			}
			if u.Len() > n {
				return fmt.Errorf("Len = %d after operations over %d elements", u.Len(), n)
			}
			for i := range n {
				u.MakeSet(i)
				u.MakeSet(i)
			}
			if u.Len() != n {
				return fmt.Errorf("Len = %d after MakeSet of every element, want %d", u.Len(), n)
			}
			u.Reset()
			if u.Len() != 0 {
				return fmt.Errorf("Len = %d after Reset, want 0", u.Len())
			}
			return checkUnionFind(r, u, n, ops)
		}},
		{"UnionFind-int64-keys", func(r *rand.Rand, n, ops int) error {
			k := keyedUF{u: ds.New[int64](), idx: make(map[int64]int, n)}
			for len(k.keys) < n {
				v := randgen.Int64(r, math.MinInt64, math.MaxInt64)
				if _, dup := k.idx[v]; !dup {
					k.idx[v] = len(k.keys)
					k.keys = append(k.keys, v)
				}
			}
			return checkUnionFind(r, k, n, ops)
		}},
		{"UnionFindSlice", func(r *rand.Rand, n, ops int) error {
			u := ds.NewSlice(n)
			if u.Len() != n {
				return fmt.Errorf("Len = %d, want %d", u.Len(), n)
			}
			if err := checkUnionFind(r, u, n, ops); err != nil {
				return err
			}
			u.Reset()
			return checkUnionFind(r, u, n, ops)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			for i := range testfw.AtLeast(r, 20) {
				n := testfw.IntBetween(r, 1, 64)
				if err := tc.run(r, n, testfw.IntBetween(r, n, 4*n)); err != nil {
					t.Fatalf("round %d (n=%d): %v", i, n, err)
				}
			}
		})
	}
}

// TestUnionFindDetectors feeds checkUnionFind a deliberately broken union-find
// and requires it to report the defect with the expected message.
func TestUnionFindDetectors(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name   string
		detect func(r *rand.Rand) error
		want   string
	}{
		{"unionfind-drops-unions", func(r *rand.Rand) error {
			return checkUnionFind(r, &forgetful{u: ds.NewSlice(32)}, 32, 400)
		}, "op "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			err := tc.detect(env.Rand())
			if err == nil {
				t.Fatal("the check accepted the broken input")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("report %q lacks %q", err, tc.want)
			}
		})
	}
}

// forgetful is a UnionFindSlice that ignores every fourth Union while
// reporting it as a merge.
type forgetful struct {
	u     *ds.UnionFindSlice
	calls int
}

func (f *forgetful) Union(a, b int) bool {
	f.calls++
	if f.calls%4 == 0 && !f.u.Connected(a, b) {
		return true
	}
	return f.u.Union(a, b)
}
func (f *forgetful) Connected(a, b int) bool { return f.u.Connected(a, b) }
func (f *forgetful) Find(x int) int          { return f.u.Find(x) }
