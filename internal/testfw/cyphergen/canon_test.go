package cyphergen

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// matchByTrying is bagMatch by exhaustive search.
func matchByTrying(want, got [][]any, exact bool) bool {
	if exact && len(want) != len(got) {
		return false
	}
	if len(got) == 0 {
		return true
	}
	for i, w := range want {
		if rowMatch(w, got[0]) && matchByTrying(slices.Delete(slices.Clone(want), i, i+1), got[1:], false) {
			return true
		}
	}
	return false
}

// TestBagMatch_Small compares bagMatch with exhaustive search on small bags of rows with
// tolerances and alternatives that overlap (rmp #3933).
func TestBagMatch_Small(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	matched, refused := 0, 0
	for range testfw.AtLeast(r, 3000) {
		n := 1 + r.IntN(6)
		wantCell := func() any {
			v := float64(r.IntN(4))
			switch r.IntN(4) {
			case 0:
				return Approx{V: v, Tol: 1}
			case 1:
				return Approx{V: v, Tol: 0.1}
			case 2:
				return Alt{v, int64(r.IntN(4))}
			}
			return v
		}
		gotCell := func() any {
			if r.IntN(5) == 0 {
				return int64(r.IntN(4))
			}
			return float64(r.IntN(4))
		}
		want, got := make([][]any, 0, n), make([][]any, 0, n)
		for range n {
			want = append(want, []any{int64(r.IntN(2)), wantCell(), wantCell()})
		}
		for _, w := range want[:n-r.IntN(2)] {
			row := []any{w[0], gotCell(), gotCell()}
			for j := 1; j < 3; j++ { // near enough to match often
				if a, ok := w[j].(Approx); ok && r.IntN(4) > 0 {
					row[j] = a.V
				} else if a, ok := w[j].(Alt); ok && r.IntN(4) > 0 {
					row[j] = a[r.IntN(2)]
				} else if f, ok := w[j].(float64); ok && r.IntN(4) > 0 {
					row[j] = f
				}
			}
			got = append(got, row)
		}
		r.Shuffle(len(got), func(i, j int) { got[i], got[j] = got[j], got[i] })
		for _, exact := range []bool{false, true} {
			ok := matchByTrying(want, got, exact)
			if bagMatch(want, got, exact) != ok {
				t.Fatalf("bagMatch(%v, %v, exact %v) = %v, exhaustive search says %v", want, got, exact, !ok, ok)
			}
			if ok {
				matched++
			} else {
				refused++
			}
		}
	}
	if matched < 100 || refused < 100 {
		t.Errorf("%d matched and %d refused: one side is hardly tested", matched, refused)
	}
}

// TestBagMatch_Large matches many equal rows with a tolerance, and as many distinct ones.
// The search by single rows needed hours for the first (rmp #3933).
func TestBagMatch_Large(t *testing.T) {
	testfw.Begin(t)
	const n = 6000
	want, got := make([][]any, 0, n), make([][]any, 0, n)
	many, manyGot := make([][]any, 0, n), make([][]any, 0, n)
	for i := range n {
		want = append(want, []any{int64(i % 3), Approx{V: 1, Tol: 0.5}})
		got = append(got, []any{int64((i + 1) % 3), 1.0})
		many = append(many, []any{int64(i % 10), Approx{V: float64(i), Tol: 1.5}})
		manyGot = append(manyGot, []any{int64((n - 1 - i) % 10), float64(n - 1 - i)})
	}
	if !bagMatch(want, got, true) || !bagMatch(many, manyGot, true) {
		t.Error("equal bags do not match")
	}
	got[0][1], manyGot[0][1] = 9.0, -9.0
	if bagMatch(want, got, true) || bagMatch(many, manyGot, true) {
		t.Error("a bag with a foreign row matches")
	}
}
