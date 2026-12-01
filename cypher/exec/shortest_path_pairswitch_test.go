package exec

// shortest_path_pairswitch_test.go — rmp #3190: a ShortestPath re-Init'd over a
// DIFFERENT CSR pair must answer against that pair, not reuse the
// reverse→forward table it built for the previous one.
//
// Since rmp #2317 an [AdjacencySource] resolves the pair at every Init, and Init
// runs once per outer row under a CorrelatedApply, so one operator can see two
// pairs in one statement. The oracle is a fresh operator per Init, which can only
// ever see one pair.

import (
	"context"
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

func TestShortestPath_ReInitOverADifferentPairMatchesAFreshOperator(t *testing.T) {
	t.Parallel()
	cases := biGraphCases(t)
	for ci, gc := range cases {
		other := cases[(ci+1)%len(cases)].g
		f1, r1 := gc.g.csrPair()
		f2, r2 := other.csrPair()
		n := max(gc.g.n, other.n)
		pairFor := func(init int) (CSRAdjacency, CSRAdjacency) {
			if init%2 == 1 {
				return f2, r2
			}
			return f1, r1
		}
		for _, dir := range []Direction{DirIn, DirBoth} {
			calls := 0
			reused := NewShortestPath(&memoRowsInput{}, func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) {
				f, r := pairFor(calls)
				calls++
				return f, r, RelTypeAdmit{}
			}, dir, 0, 1)
			for s := 0; s < n; s++ {
				rows := make([]Row, 0, n)
				for d := 0; d < n; d++ {
					rows = append(rows, Row{expr.IntegerValue(int64(s)), expr.IntegerValue(int64(d))})
				}
				f, r := pairFor(s)
				fresh := NewShortestPath(&memoRowsInput{rows: rows}, StaticAdjacency(f, r, nil), dir, 0, 1)
				if err := fresh.Init(context.Background()); err != nil {
					t.Fatalf("fresh Init: %v", err)
				}
				want := drainCopy(t, fresh)

				reused.input.(*memoRowsInput).rows = rows
				if err := reused.Init(context.Background()); err != nil {
					t.Fatalf("re-Init: %v", err)
				}
				got := drainCopy(t, reused)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s dir %v outer row %d: re-Init'd operator answered\n %v\nwhere a fresh one over the same pair answers\n %v",
						gc.name, dir, s, got, want)
				}
			}
		}
	}
}
