package anomaly

// verdict_bound_3955_test.go — the bound on the enumeration of cycles does not decide
// the verdict (rmp #3955): a history rich in permitted write skew has more cycles than
// the bound and is still judged.

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// skewHistory returns n concurrent transactions that each read every key and write a
// key of their own: an anti-dependency joins every pair in both directions, so the
// history is full of write skew and of nothing else.
func skewHistory(n int) *History {
	setup := Txn{ID: 1, Start: 1, Commit: 1}
	key := func(i int) string { return fmt.Sprintf("k%d", i) }
	for i := range n {
		setup.Ops = append(setup.Ops, Op{Kind: Write, Key: key(i), Ver: Version(i + 1)})
	}
	h := &History{Txns: []Txn{setup}}
	for i := range n {
		tx := Txn{ID: TxID(i + 2), Start: 10, Commit: uint64(20 + i)}
		for k := range n {
			tx.Ops = append(tx.Ops, Op{Kind: Read, Key: key(k), Ver: Version(k + 1)})
		}
		tx.Ops = append(tx.Ops, Op{Kind: Write, Key: key(i), Ver: Version(100 + i)})
		h.Txns = append(h.Txns, tx)
	}
	return h
}

// TestVerdictBeyondTheCycleBound judges a history whose write skew alone passes the
// bound: it is clean under snapshot isolation. The same history with a lost update
// among its last transactions, behind the bound, is not.
func TestVerdictBeyondTheCycleBound(t *testing.T) {
	testfw.Begin(t)
	const n = 12
	for _, lost := range []bool{false, true} {
		h := skewHistory(n)
		if lost {
			// The last transaction overwrites the key of the one before it, which it
			// read before that one wrote it.
			last := &h.Txns[n]
			last.Ops = append(last.Ops, Op{Kind: Write, Key: fmt.Sprintf("k%d", n-2), Ver: 200})
		}
		rep, err := Check(h, SnapshotIsolation)
		if err != nil {
			t.Fatal(err)
		}
		if !rep.Truncated {
			t.Fatalf("lost update %v: the enumeration did not reach its bound; the test proves nothing", lost)
		}
		if rep.Clean() == lost || rep.Undecided || (len(rep.Violations) > 0) != lost {
			t.Errorf("lost update %v: clean %v, undecided %v, %d violations", lost, rep.Clean(), rep.Undecided, len(rep.Violations))
		}
	}
}

// TestWitnessDecidesLikeTheFullEnumeration compares, on small random graphs whose
// cycles are all enumerated, the witness search alone with the enumeration: it must
// find a cycle snapshot isolation forbids exactly when one exists, or say that it is
// undecided.
func TestWitnessDecidesLikeTheFullEnumeration(t *testing.T) {
	r := testfw.Begin(t).Rand()
	forbidden := func(cycles [][]Edge) bool {
		for _, c := range cycles {
			if forbids(SnapshotIsolation, cycleType(c)) {
				return true
			}
		}
		return false
	}
	seen := map[bool]int{}
	for i := range 4000 {
		n := testfw.IntBetween(r, 2, 6) // below maxCycleLength
		deps := []Dep{WW, WR, RW, RW, RW}
		var edges []Edge
		for from := 1; from <= n; from++ {
			for to := 1; to <= n; to++ {
				if from != to && r.IntN(3) == 0 {
					edges = append(edges, Edge{From: TxID(from), To: TxID(to), Dep: deps[r.IntN(len(deps))], Key: "k"})
				}
			}
		}
		g := newDSG(n, edges)
		all, truncated := findCycles(g)
		if truncated {
			continue
		}
		want := forbidden(all)
		witnesses, undecided := witnessCycles(g, nil)
		if got := forbidden(witnesses); got != want && (got || !undecided) {
			t.Fatalf("graph %d: the witness search finds a forbidden cycle: %v (undecided %v), the enumeration: %v\n%v", i, got, undecided, want, edges)
		}
		if !undecided {
			seen[want]++
		}
	}
	if seen[true] < 100 || seen[false] < 100 {
		t.Fatalf("%d graphs with and %d without a forbidden cycle; want at least 100 of each", seen[true], seen[false])
	}
}
