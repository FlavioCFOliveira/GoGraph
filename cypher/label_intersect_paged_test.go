package cypher

// label_intersect_paged_test.go — task 3531: the set-at-a-time label conjunction
// on the paged engine. Before the fix the paged planner never took the
// intersection: the gate's cardinality source declined, so `MATCH (n:A:B)`
// scanned all of :A and re-read every node to test :B, and the parallel tier
// anchored on one label. These tests pin that the gate now admits a selective
// conjunction (serial and parallel row shapes) and a nested one, and that every
// shape returns exactly the model's rows.

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// pagedLabelIntersectGraph opens a paged store holding 300 :A, 300 :B, 20
// :A:B, 10 :A:B:C:D and 10 :C nodes (|A ∩ B| = 30, |A ∩ B ∩ C| = 10 < |C| =
// 20, D ⊂ A), each with a distinct integer k, and returns an engine
// constructor over it.
func pagedLabelIntersectGraph(t *testing.T) func(EngineOptions) *Engine {
	t.Helper()
	o, err := store.OpenPaged(filepath.Join(t.TempDir(), "db"),
		store.Options[string, float64]{Codec: txn.NewStringCodec()}, &paged.Options{NoSync: true})
	if err != nil {
		t.Fatalf("open paged store: %v", err)
	}
	t.Cleanup(func() {
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Errorf("close paged store: %v", err)
		}
		lpgtest.ForgetCleanups(t)
	})
	seed := NewEngineWithOpened(o)
	for _, q := range []string{
		`UNWIND range(0, 299) AS i CREATE (:A {k: i})`,
		`UNWIND range(1000, 1019) AS i CREATE (:A:B {k: i})`,
		`UNWIND range(2000, 2299) AS i CREATE (:B {k: i})`,
		`UNWIND range(3000, 3009) AS i CREATE (:A:B:C:D {k: i})`,
		`UNWIND range(4000, 4009) AS i CREATE (:C {k: i})`,
	} {
		drain(t, seed, q)
	}
	return func(opts EngineOptions) *Engine { return NewEngineWithOptions(o.Graph(), opts) }
}

// intersectRows runs q and returns its single integer column, sorted.
func intersectRows(t *testing.T, eng *Engine, q string) []int {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("run %q: %v", q, err)
	}
	var out []int
	for res.Next() {
		n, err := strconv.Atoi(res.ValueAt(0).String())
		if err != nil {
			t.Fatalf("%q: cell %q: %v", q, res.ValueAt(0).String(), err)
		}
		out = append(out, n)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%q: %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("%q: close: %v", q, err)
	}
	slices.Sort(out)
	return out
}

// seq returns the integers in [lo, hi).
func seq(lo, hi int) []int {
	out := make([]int, 0, hi-lo)
	for i := lo; i < hi; i++ {
		out = append(out, i)
	}
	return out
}

func TestPagedLabelIntersect(t *testing.T) {
	with := pagedLabelIntersectGraph(t)
	ab := append(seq(1000, 1020), seq(3000, 3010)...)
	cases := []struct {
		name      string
		threshold int // ParallelScanThreshold: 100 keeps |A∩B| = 30 serial
		query     string
		want      []int
		wantFire  bool // the serial intersection operator is built
	}{
		{"count", 100, `MATCH (n:A:B) RETURN count(n) AS c`, []int{30}, true},
		{"rows_serial", 100, `MATCH (n:A:B) RETURN n.k AS k`, ab, true},
		{"rows_reversed", 100, `MATCH (n:B:A) RETURN n.k AS k`, ab, true},
		{"three_labels", 100, `MATCH (n:A:B:C) RETURN n.k AS k`, seq(3000, 3010), true},
		// D ⊂ A: the conjunction removes no row from a :D scan, but on the paged
		// engine it removes the residual filter's second record read per row, so
		// the paged gate admits it.
		{"nested_admitted", 100, `MATCH (n:D:A) RETURN n.k AS k`, seq(3000, 3010), true},

		// A label never created makes the conjunction provably empty: it fires.
		{"absent_label", 100, `MATCH (n:A:Zed) RETURN count(n) AS c`, []int{0}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := with(EngineOptions{ParallelScanThreshold: tc.threshold, MaxResultRows: MaxResultRowsUnlimited})
			before := labelIntersectBuildCount.Load()
			got := intersectRows(t, eng, tc.query)
			fired := labelIntersectBuildCount.Load() != before
			if !slices.Equal(got, tc.want) {
				t.Fatalf("%q = %v, want %v", tc.query, got, tc.want)
			}
			if fired != tc.wantFire {
				t.Fatalf("%q: intersection built = %v, want %v", tc.query, fired, tc.wantFire)
			}
		})
	}
}

// TestPagedLabelIntersectParallel pins the parallel row shape: with |A ∩ B| =
// 30 above the threshold, the morsel-parallel leaf divides the conjunction's
// ids — 30 records read — instead of scanning all 330 :A nodes and
// re-checking :B per row in every worker; and its rows are the model's.
func TestPagedLabelIntersectParallel(t *testing.T) {
	with := pagedLabelIntersectGraph(t)
	eng := with(EngineOptions{ParallelScanThreshold: 10, MaxResultRows: MaxResultRowsUnlimited})
	const q = `MATCH (n:A:B) RETURN n.k AS k`
	if got, want := intersectRows(t, eng, q), append(seq(1000, 1020), seq(3000, 3010)...); !slices.Equal(got, want) {
		t.Fatalf("%q = %v, want %v", q, got, want)
	}
	prof, err := eng.Profile(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("profile %q: %v", q, err)
	}
	if !strings.Contains(prof, "ParallelScanProject") || !strings.Contains(prof, "dbhits=30,") {
		t.Fatalf("%q: want a ParallelScanProject over the 30 conjunction ids, got:\n%s", q, prof)
	}
}
