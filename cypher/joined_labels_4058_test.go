package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// pool4058 is the number of labels the test draws from: more than the 32 up to which the
// pair counters know a node (rmp #4060).
const pool4058 = 40

// statement4058 returns a statement that adds and removes labels of one of nodes nodes in
// joined items, with properties between them.
func statement4058(r *rand.Rand, nodes int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "MATCH (n {id: %d})", r.IntN(nodes))
	for range 1 + r.IntN(4) {
		size := testfw.Pick(r, []int{1, 2, 20, 33, pool4058})
		labels, from := "", r.IntN(pool4058)
		for i := range size {
			labels += fmt.Sprintf(":L%d", (from+i)%pool4058)
		}
		switch r.IntN(5) {
		case 0, 1:
			fmt.Fprintf(&b, " SET n%s, n.k = %d", labels, r.IntN(9))
		case 2:
			fmt.Fprintf(&b, " SET n.k = null, n%s", labels)
		default:
			fmt.Fprintf(&b, " REMOVE n%s, n.j", labels)
		}
	}
	return b.String()
}

// TestJoinedLabels_CountersAfterACrash: statements that add and remove labels in joined items
// leave the counters a scan finds, inside a transaction, after it ends either way, and after
// a crash and a recovery, for nodes on both sides of the limit of 32 labels. The epilogue of
// the store crashes it once more and compares every stored counter with a recount.
func TestJoinedLabels_CountersAfterACrash(t *testing.T) {
	env := testfw.Begin(t)
	ctx, r := t.Context(), env.Rand()
	s := storetest.Open[string, float64](t, env)
	eng := cypher.NewEngine(s.Opened().Graph())
	const nodes = 5
	do3582(t, eng, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:N {id: i, j: i})", nodes-1))
	do3582(t, eng, "MATCH (a:N), (b:N) WHERE (a.id + b.id) % 2 = 0 CREATE (a)-[:T]->(b)")

	wide, narrow := 0, 0
	check := func(run exec3582, when string) {
		t.Helper()
		one := func(q string) int64 {
			got, err := ints3582(run, q)
			if err != nil || len(got) != 1 {
				t.Fatalf("%s: %s: %v, %v", when, q, got, err)
			}
			return got[0]
		}
		if n := one("MATCH (n) WHERE size(labels(n)) > 32 RETURN count(n)"); n > 0 {
			wide++
		} else {
			narrow++
		}
		for _, l := range []int{0, 1, pool4058 / 2, r.IntN(pool4058)} {
			for _, q := range [][2]string{
				{"MATCH (n:L%[1]d) RETURN count(n)", "MATCH (n) WHERE 'L%[1]d' IN labels(n) RETURN count(n)"},
				{"MATCH (:L%[1]d)-[r:T]->() RETURN count(r)", "MATCH (a)-[r:T]->(b) WHERE 'L%[1]d' IN labels(a) RETURN count(r)"},
				{"MATCH (:L%[1]d)-[r:T]->(:L1) RETURN count(r)", "MATCH (a)-[r:T]->(b) WHERE 'L%[1]d' IN labels(a) AND 'L1' IN labels(b) RETURN count(r)"},
			} {
				counted, scanned := one(fmt.Sprintf(q[0], l)), one(fmt.Sprintf(q[1], l))
				if counted != scanned {
					t.Errorf("%s: %s = %d, a scan finds %d", when, fmt.Sprintf(q[0], l), counted, scanned)
				}
			}
		}
	}
	crash := func() {
		t.Helper()
		s.Crash(storetest.CrashProcess)
		_ = eng.Close() // the store is gone
		if err := s.Reopen(ctx); err != nil {
			t.Fatalf("reopen after a crash: %v", err)
		}
		eng = cypher.NewEngine(s.Opened().Graph())
		check(engine3582(ctx, eng), "after recovery")
	}
	rolledBack := 0
	for i := range testfw.AtLeast(r, 24) {
		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		done := make([]string, 1+r.IntN(3))
		for j := range done {
			q := statement4058(r, nodes)
			done[j] = q
			if _, err := ints3582(tx3582(tx), q); err != nil {
				t.Fatal(err)
			}
		}
		check(tx3582(tx), "in a transaction")
		if r.IntN(3) == 0 {
			rolledBack++
			err = tx.Rollback()
		} else {
			err = tx.Commit()
		}
		if err != nil {
			t.Fatal(err)
		}
		check(engine3582(ctx, eng), "after a transaction")
		if t.Failed() {
			t.Fatalf("transaction %d:\n%s", i, strings.Join(done, "\n"))
		}
		if i%8 == 7 {
			crash()
		}
	}
	t.Logf("%d checks with a wide node, %d without, %d rollbacks", wide, narrow, rolledBack)
	if err := errors.Join(eng.Close(), s.Close(context.Background())); err != nil {
		t.Errorf("close: %v", err)
	}
}
