package cypher_test

// snapshot_too_old_3141_test.go — an explicit Cypher read transaction held open
// past the graph's retention budget is revoked and reports mvcc.ErrSnapshotTooOld,
// never a result read after its versions were freed (rmp #3141); an explicit
// write transaction is not revocable and keeps its history (rmp #3566).

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// churnUntilRevoked writes through the graph's direct API until the retention
// budget has revoked at least one snapshot.
func churnUntilRevoked(t *testing.T, g *lpg.Graph[string, float64]) {
	t.Helper()
	ret := portIPaged(t, g).Components().Retention
	ret.SetBytes(1)
	t.Cleanup(func() { ret.SetBytes(0) })
	deadline := time.Now().Add(5 * time.Second)
	for i := int64(0); ret.Stats().Revoked == 0; i++ {
		if time.Now().After(deadline) {
			t.Fatalf("no snapshot revoked: %+v", ret.Stats())
		}
		if err := g.SetNodeProperty("a", "w", lpg.Int64Value(i)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSnapshotTooOld_ExplicitReadTx(t *testing.T) {
	t.Parallel()
	eng, g := storelessEngineWithGraph(t)
	if err := g.AddNode("a"); err != nil {
		t.Fatal(err)
	}
	tx, err := eng.BeginReadTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("MATCH (n) RETURN count(n) AS c", nil)
	if err != nil {
		t.Fatalf("first statement: %v", err)
	}
	if err := drainExec(t, res); err != nil {
		t.Fatalf("first statement drain: %v", err)
	}

	churnUntilRevoked(t, g)

	res, err = tx.Exec("MATCH (n) RETURN n.w AS w", nil)
	if !errors.Is(err, mvcc.ErrSnapshotTooOld) {
		t.Fatalf("statement after revocation: err = %v, want mvcc.ErrSnapshotTooOld", err)
	}
	if res != nil {
		t.Fatal("a revoked read returned a Result")
	}
}

// TestSnapshotTooOld_ExplicitWriteTx pins the paged engine's contract for an
// explicit WRITE transaction held open past the retention budget: it is never
// revoked. Only readers that opt in with mvcc.Horizon.MarkRevocable are revoked
// (docs/isolation-design.md §9); a write transaction does not opt in, so when it
// is the oldest reader the history behind it stays (counted as HeldByPlain) and
// is bounded by the undo space limit instead (rmp #3566). Its later statements
// therefore still read its own snapshot exactly, and its commit succeeds.
func TestSnapshotTooOld_ExplicitWriteTx(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"exec", "commit"} {
		t.Run(step, func(t *testing.T) {
			eng, g := storelessEngineWithGraph(t)
			if err := g.AddNode("a"); err != nil {
				t.Fatal(err)
			}
			tx, err := eng.BeginTx(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			done := false
			t.Cleanup(func() {
				if !done {
					_ = tx.Rollback()
				}
			})
			res, err := tx.Exec("CREATE (:Fresh {v: 1})", nil)
			if err != nil {
				t.Fatalf("write statement: %v", err)
			}
			if err := drainExec(t, res); err != nil {
				t.Fatalf("write statement drain: %v", err)
			}

			churnUntilHeldByPlain(t, g)

			if step == "exec" {
				// The snapshot predates every churned version of a.w: a
				// revoked or freed history would show one of them.
				res, err := tx.Exec("MATCH (n) WHERE n.w IS NOT NULL RETURN count(n) AS c", nil)
				if err != nil {
					t.Fatalf("statement after the budget was exceeded: %v", err)
				}
				if !res.Next() {
					t.Fatalf("no row (err %v)", res.Err())
				}
				if c, ok := res.Record()["c"].(expr.IntegerValue); !ok || int64(c) != 0 {
					t.Fatalf("the write transaction saw %v churned versions, want 0", res.Record()["c"])
				}
				if err := drainExec(t, res); err != nil {
					t.Fatalf("drain: %v", err)
				}
			}
			done = true
			if err := tx.Commit(); err != nil {
				t.Fatalf("Commit after the budget was exceeded: %v", err)
			}
			check, err := eng.Run(context.Background(), "MATCH (n:Fresh) RETURN count(n) AS c", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = check.Close() }()
			if !check.Next() {
				t.Fatal("no row")
			}
			if c, ok := check.Record()["c"].(expr.IntegerValue); !ok || int64(c) != 1 {
				t.Fatalf("committed write transaction's node: count = %v, want 1", check.Record()["c"])
			}
		})
	}
}

// churnUntilHeldByPlain writes through the graph's direct API until a
// retention pass has found the oldest reader not revocable, and fails t if any
// snapshot was revoked meanwhile: the only registered reader is the write
// transaction under test.
func churnUntilHeldByPlain(t *testing.T, g *lpg.Graph[string, float64]) {
	t.Helper()
	ret := portIPaged(t, g).Components().Retention
	ret.SetBytes(1)
	t.Cleanup(func() { ret.SetBytes(0) })
	deadline := time.Now().Add(5 * time.Second)
	for i := int64(0); ret.Stats().HeldByPlain == 0; i++ {
		if time.Now().After(deadline) {
			t.Fatalf("no retention pass held by the write transaction: %+v", ret.Stats())
		}
		if err := g.SetNodeProperty("a", "w", lpg.Int64Value(i)); err != nil {
			t.Fatal(err)
		}
	}
	if st := ret.Stats(); st.Revoked != 0 {
		t.Fatalf("a write transaction's snapshot was revoked: %+v", st)
	}
}
