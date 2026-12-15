package query_test

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// ageRange returns a query.Predicate that accepts nodes whose "age"
// property satisfies lo <= age <= hi ([query.WithRange]). The store engine
// evaluates only the package's own predicates, so the range is no longer an
// ad-hoc function predicate.
func ageRange(lo, hi int64) query.Predicate[int, int64] {
	return query.WithRange[int, int64]("age", lpg.Int64Value(lo), lpg.Int64Value(hi))
}

// setupRangeGraph builds a 2000-node graph where:
//   - node i has "age" = int64(i % 101)   → values in [0, 100]
//   - nodes 0..999 carry label "Person"
func setupRangeGraph(tb testing.TB) (*lpg.Graph[int, int64], *csr.CSR[int64]) {
	tb.Helper()

	g := lpgtest.IntInt64(tb)

	for i := range 2000 {
		age := int64(i % 101)
		if err := g.SetNodeProperty(i, "age", lpg.Int64Value(age)); err != nil {
			tb.Fatalf("SetNodeProperty node %d: %v", i, err)
		}
		if i < 1000 {
			if err := g.SetNodeLabel(i, "Person"); err != nil {
				tb.Fatalf("SetNodeLabel node %d: %v", i, err)
			}
		}
	}

	c := lpgtest.CSR(tb, g)
	return g, c
}

// oracleRangePersonAge returns nodes (keys) that are "Person"
// (i < 1000) AND have age = i%101 in [lo, hi].
func oracleRangePersonAge(lo, hi int64) []int {
	out := make([]int, 0, 256)
	for i := range 1000 {
		age := int64(i % 101)
		if age >= lo && age <= hi {
			out = append(out, i)
		}
	}
	return out
}

func TestQuery_RangeBTree(t *testing.T) {
	t.Parallel()

	g, c := setupRangeGraph(t)
	e := query.New(t, g, c)

	cases := []struct {
		name   string
		lo, hi int64
	}{
		{"age [20,40]", 20, 40},
		{"age [0,0]", 0, 0},
		{"age [100,100]", 100, 100},
		{"age [50,60]", 50, 60},
		{"age [101,200]", 101, 200}, // above max age=100 → empty
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			want := oracleRangePersonAge(tc.lo, tc.hi)
			slices.Sort(want)

			got := e.Match().
				Vertex(
					query.WithLabel[int, int64]("Person"),
					ageRange(tc.lo, tc.hi),
				).
				Collect()
			slices.Sort(got)

			// Cardinality check.
			gotCard := e.Match().
				Vertex(
					query.WithLabel[int, int64]("Person"),
					ageRange(tc.lo, tc.hi),
				).
				Cardinality()
			wantCard := uint64(len(want))
			if gotCard != wantCard {
				t.Fatalf("Cardinality = %d, want %d", gotCard, wantCard)
			}

			if len(got) != len(want) {
				t.Fatalf("len(Collect()) = %d, want %d", len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("got[%d] = %d, want %d", i, got[i], want[i])
				}
			}
		})
	}
}
