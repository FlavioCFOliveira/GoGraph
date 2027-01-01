package cypher

// expand_into_boxed_target_test.go — rmp #3318: an expand-into hop whose bound
// destination reaches it BOXED, as the expr.NodeValue a projection emits
// (`WITH DISTINCT a, b MATCH (a)<-[:K]-(c)-[:K]->(b)`).
//
// Before #3318 the seek and the in-operator filter both declined a boxed cell, so
// the hop emitted one row per neighbour of c and the equality Selection above
// discarded all but those landing on b. The rows were right; the work was not.
// These tests pin both halves:
//
//   - the ROWS of the boxed form equal an absolute oracle computed from the arc
//     list, the unboxed form of the same pattern (whose destination is a raw id,
//     the path the seek has always served), and the boxed form with the seek
//     disabled — in every direction, over parallel edges and self-loops, in a
//     write statement served from the live (MVCC) adjacency, and inside an
//     explicit transaction's snapshot;
//   - the ACCESS PATH: the seek fires on the boxed cell, and the expand-into
//     operator emits exactly the rows that survive, not every neighbour.
//
// Layer: short. None of these tests calls t.Parallel: they bracket process-global
// counters.

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
)

// boxedArcs is a K-multigraph over nodes 0..5: parallel edges in both directions,
// a self-loop group, an isolated node (5), and hubs with more neighbours than
// targets, so a hop that enumerates every neighbour emits visibly more rows than
// one that seeks.
var boxedArcs = []seekArc{
	{0, 1}, {0, 1}, {0, 2}, {0, 3}, {0, 4},
	{1, 0}, {1, 2}, {1, 2}, {1, 3},
	{2, 0}, {2, 1}, {2, 3}, {2, 4},
	{3, 3}, {3, 3}, {3, 0},
	{4, 1}, {4, 2}, {4, 2},
}

// boxedOracleOut counts the rows `MATCH (a), (b) MATCH (a)<-[:K]-(c)-[:K]->(b)`
// must return, from the arc list alone. The two hops leave the same c; for a != b
// they draw from disjoint groups, and for a == b from one group, so relationship
// isomorphism admits only ordered-distinct pairs there.
func boxedOracleOut(arcs []seekArc, n int) int {
	mult := map[seekArc]int{}
	for _, a := range arcs {
		mult[a]++
	}
	total := 0
	for a := 0; a < n; a++ {
		for b := 0; b < n; b++ {
			for c := 0; c < n; c++ {
				m1, m2 := mult[seekArc{c, a}], mult[seekArc{c, b}]
				if a == b {
					total += m1 * (m1 - 1)
					continue
				}
				total += m1 * m2
			}
		}
	}
	return total
}

// boxedDirectionCases are the closing-hop directions, each as a boxed query (the
// destination b crosses `WITH DISTINCT`) and its unboxed twin (b stays a raw id).
var boxedDirectionCases = []struct{ name, boxed, unboxed string }{
	{
		name:    "out",
		boxed:   `MATCH (a:P), (b:P) WITH DISTINCT a, b MATCH (a)<-[r1:K]-(c:P)-[r2:K]->(b) RETURN a.i AS ai, b.i AS bi, c.i AS ci, id(r1) AS r1, id(r2) AS r2`,
		unboxed: `MATCH (a:P), (b:P) MATCH (a)<-[r1:K]-(c:P)-[r2:K]->(b) RETURN a.i AS ai, b.i AS bi, c.i AS ci, id(r1) AS r1, id(r2) AS r2`,
	},
	{
		name:    "in",
		boxed:   `MATCH (a:P), (b:P) WITH DISTINCT a, b MATCH (a)-[r1:K]->(c:P)<-[r2:K]-(b) RETURN a.i AS ai, b.i AS bi, c.i AS ci, id(r1) AS r1, id(r2) AS r2`,
		unboxed: `MATCH (a:P), (b:P) MATCH (a)-[r1:K]->(c:P)<-[r2:K]-(b) RETURN a.i AS ai, b.i AS bi, c.i AS ci, id(r1) AS r1, id(r2) AS r2`,
	},
	{
		name:    "undirected",
		boxed:   `MATCH (a:P), (b:P) WITH DISTINCT a, b MATCH (a)-[r1:K]-(c:P)-[r2:K]-(b) RETURN a.i AS ai, b.i AS bi, c.i AS ci, id(r1) AS r1, id(r2) AS r2`,
		unboxed: `MATCH (a:P), (b:P) MATCH (a)-[r1:K]-(c:P)-[r2:K]-(b) RETURN a.i AS ai, b.i AS bi, c.i AS ci, id(r1) AS r1, id(r2) AS r2`,
	},
}

// sortedBoxedRows returns rows as a sorted copy: the boxed and unboxed forms are
// different plans, so only their multisets are comparable.
func sortedBoxedRows(rows []string) []string {
	out := slices.Clone(rows)
	slices.Sort(out)
	return out
}

// seekFired runs fn and returns how many expand-into seeks it caused, forward and
// reverse.
func seekFired(fn func()) uint64 {
	before := exec.ExpandIntoSeekCount() + exec.ExpandIntoSeekReverseCount()
	fn()
	return exec.ExpandIntoSeekCount() + exec.ExpandIntoSeekReverseCount() - before
}

// TestExpandIntoBoxedTarget_RowsIdentical is the result-identity gate of #3318.
func TestExpandIntoBoxedTarget_RowsIdentical(t *testing.T) {
	const n = 6
	g := seekFixture(t, n, boxedArcs)
	on, off := seekEngines(g)
	for _, tc := range boxedDirectionCases {
		t.Run(tc.name, func(t *testing.T) {
			var boxed []string
			if fired := seekFired(func() { boxed = seekRows(t, on, tc.boxed) }); fired == 0 {
				t.Fatalf("the seek never fired on the boxed destination: the hop enumerated every neighbour")
			}
			unboxed := seekRows(t, on, tc.unboxed)
			filterOnly := seekRows(t, off, tc.boxed)
			if len(boxed) == 0 {
				t.Fatalf("no rows: the comparison is vacuous")
			}
			if !slices.Equal(sortedBoxedRows(boxed), sortedBoxedRows(unboxed)) {
				t.Fatalf("boxed and unboxed forms differ\n boxed:   %v\n unboxed: %v", sortedBoxedRows(boxed), sortedBoxedRows(unboxed))
			}
			// Same plan, seek on and off: the seek is order-preserving, so the
			// SEQUENCE must agree, not only the multiset.
			if !slices.Equal(boxed, filterOnly) {
				t.Fatalf("seek and filter-only arms differ on the boxed form\n seek:   %v\n filter: %v", boxed, filterOnly)
			}
			if tc.name == "out" {
				if want := boxedOracleOut(boxedArcs, n); len(boxed) != want {
					t.Fatalf("engine returned %d rows, the arc list implies %d", len(boxed), want)
				}
			}
		})
	}
}

// expandIntoRowsRe captures the emitted row count of the expand-into operator in a
// PROFILE rendering.
var expandIntoRowsRe = regexp.MustCompile(`Expand \[ExpandInto seek\] \(rows=(\d+)`)

// TestExpandIntoBoxedTarget_EmitsOnlyMatches pins the defect's own symptom: the
// expand-into operator emits exactly the rows that survive the pattern, never one
// row per neighbour of the source.
func TestExpandIntoBoxedTarget_EmitsOnlyMatches(t *testing.T) {
	t.Parallel()
	const n = 6
	g := seekFixture(t, n, boxedArcs)
	on, _ := seekEngines(g)
	q := `MATCH (a:P), (b:P) WITH DISTINCT a, b MATCH (a)<-[:K]-(c:P)-[:K]->(b) RETURN count(*) AS n`
	prof, err := on.Profile(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("Profile: %v", err)
	}
	m := expandIntoRowsRe.FindStringSubmatch(prof)
	if m == nil {
		t.Fatalf("no expand-into seek line in the plan:\n%s", prof)
	}
	got, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("rows %q: %v", m[1], err)
	}
	if want := boxedOracleOut(boxedArcs, n); got != want {
		t.Fatalf("expand-into emitted %d rows, %d match the pattern:\n%s", got, want, prof)
	}
}

// TestExpandIntoBoxedTarget_LiveAndSnapshot runs the boxed form where the closing
// hop reads the transaction's live (MVCC) adjacency: in a write statement, and in
// an explicit transaction whose own write is visible while a later commit by
// another statement is not.
func TestExpandIntoBoxedTarget_LiveAndSnapshot(t *testing.T) {
	const n = 6
	g := seekFixture(t, n, boxedArcs)
	eng := NewEngine(g)
	tc := boxedDirectionCases[0]
	ctx := context.Background()

	// Write statement: SET c.hit keeps the statement a write so its forward hops
	// are served from the live adjacency.
	write := func(q string) []string {
		res, err := eng.RunInTx(ctx, q, nil)
		if err != nil {
			t.Fatalf("RunInTx: %v", err)
		}
		return liveDrain(t, res, q)
	}
	boxedQ := `MATCH (a:P), (b:P) WITH DISTINCT a, b MATCH (a)<-[r1:K]-(c:P)-[r2:K]->(b) WITH a, b, c, r1, r2`
	unboxedQ := `MATCH (a:P), (b:P) MATCH (a)<-[r1:K]-(c:P)-[r2:K]->(b) WITH a, b, c, r1, r2`
	setHit, ret := ` SET c.hit = true`, ` RETURN a.i, b.i, c.i, id(r1), id(r2)`
	// The paged engine has no separate live adjacency: every hop of a write
	// statement reads the transaction's MVCC view through the kernel cursor, so
	// the in-memory engine's live-run counter (exec.LiveOutRunServedCount) has
	// nothing to observe here (rmp #3532, lane E).
	var boxed []string
	if fired := seekFired(func() { boxed = write(boxedQ + setHit + ret) }); fired == 0 {
		t.Fatalf("the seek never fired on the boxed destination in a write statement")
	}
	unboxed := write(unboxedQ + setHit + ret)
	if !slices.Equal(sortedBoxedRows(boxed), sortedBoxedRows(unboxed)) {
		t.Fatalf("live: boxed and unboxed forms differ\n boxed:   %v\n unboxed: %v", sortedBoxedRows(boxed), sortedBoxedRows(unboxed))
	}
	if want := boxedOracleOut(boxedArcs, n); len(boxed) != want {
		t.Fatalf("live: %d rows, the arc list implies %d", len(boxed), want)
	}

	// Explicit transaction: its own edges 5->0 and 5->1 are visible to it; an edge
	// 4->0 committed by another statement after it began is not.
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	liveExec(t, tx, `MATCH (x:P {i: 5}), (y:P {i: 0}), (z:P {i: 1}) CREATE (x)-[:K]->(y), (x)-[:K]->(z)`)
	res, err := eng.RunInTx(ctx, `MATCH (x:P {i: 4}), (y:P {i: 3}) CREATE (x)-[:K]->(y)`, nil)
	if err != nil {
		t.Fatalf("RunInTx: %v", err)
	}
	liveDrain(t, res, "concurrent commit")

	txBoxed := liveExec(t, tx, tc.boxed)
	txUnboxed := liveExec(t, tx, tc.unboxed)
	if !slices.Equal(sortedBoxedRows(txBoxed), sortedBoxedRows(txUnboxed)) {
		t.Fatalf("tx: boxed and unboxed forms differ\n boxed:   %v\n unboxed: %v", sortedBoxedRows(txBoxed), sortedBoxedRows(txUnboxed))
	}
	ownArcs := append(slices.Clone(boxedArcs), seekArc{5, 0}, seekArc{5, 1})
	if want := boxedOracleOut(ownArcs, n); len(txBoxed) != want {
		t.Fatalf("tx: %d rows, its snapshot plus its own writes imply %d (a later commit leaked, or its own write was missed)", len(txBoxed), want)
	}
}
