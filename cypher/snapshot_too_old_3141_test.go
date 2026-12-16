package cypher_test

// snapshot_too_old_3141_test.go — an explicit Cypher transaction held open past
// the graph's retention budget is revoked and reports mvcc.ErrSnapshotTooOld,
// never a result read after its versions were freed (rmp #3141).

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

func TestSnapshotTooOld_ExplicitWriteTx(t *testing.T) {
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
			res, err := tx.Exec("CREATE (:Fresh {v: 1})", nil)
			if err != nil {
				t.Fatalf("write statement: %v", err)
			}
			if err := drainExec(t, res); err != nil {
				t.Fatalf("write statement drain: %v", err)
			}

			churnUntilRevoked(t, g)

			switch step {
			case "exec":
				_, err = tx.Exec("MATCH (n) RETURN count(n) AS c", nil)
				if !errors.Is(err, mvcc.ErrSnapshotTooOld) {
					t.Fatalf("statement after revocation: err = %v, want mvcc.ErrSnapshotTooOld", err)
				}
				_ = tx.Rollback()
			case "commit":
				if err := tx.Commit(); !errors.Is(err, mvcc.ErrSnapshotTooOld) {
					t.Fatalf("Commit after revocation: err = %v, want mvcc.ErrSnapshotTooOld", err)
				}
			}
			// Nothing the revoked transaction wrote is visible.
			check, err := eng.Run(context.Background(), "MATCH (n:Fresh) RETURN count(n) AS c", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = check.Close() }()
			if !check.Next() {
				t.Fatal("no row")
			}
			if c, ok := check.Record()["c"].(expr.IntegerValue); !ok || int64(c) != 0 {
				t.Fatalf("revoked transaction's node is visible: count = %v", check.Record()["c"])
			}
		})
	}
}
