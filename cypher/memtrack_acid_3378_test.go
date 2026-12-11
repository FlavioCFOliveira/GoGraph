package cypher_test

// memtrack_acid_3378_test.go — rmp #3378 S2: a write that the statement memory
// bound refuses during execution is rolled back completely — no node, no index
// entry, no UNIQUE value survives it, in memory or after reopening the store —
// on the autocommit path and in an explicit transaction.
//
// Layer: short. The store lives under t.TempDir(), which the run points at the
// RAM drive.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// acid3378Open opens the store in dir and an engine over it with a 1 MiB
// statement memory limit.
func acid3378Open(t *testing.T, dir string) (*cypher.Engine, func()) {
	t.Helper()
	o, err := store.Open(dir, openedOptions())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	rec := o.Recovery()
	eng := cypher.NewEngineWithOptions(o.Store().Graph(), cypher.EngineOptions{
		Store:                  o.Store(),
		RecoveredConstraints:   cypher.ConstraintDefsFromRecovery(rec.Constraints),
		RecoveredIndexes:       cypher.IndexDefsFromRecovery(rec.Indexes),
		RecoveredIndexPayloads: rec,
		MaxStatementMemory:     1 << 20,
	})
	return eng, func() {
		if err := o.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Errorf("store.Close: %v", err)
		}
	}
}

// acid3378Count returns the single integer the read q produces.
func acid3378Count(t *testing.T, eng *cypher.Engine, q string) int64 {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	if !res.Next() {
		t.Fatalf("%s: no row (%v)", q, res.Err())
	}
	v, ok := res.Record()["c"].(expr.IntegerValue)
	if !ok {
		t.Fatalf("%s: c = %T %v", q, res.Record()["c"], res.Record()["c"])
	}
	return int64(v)
}

// acid3378Exec runs a write through RunInTx and drains it.
func acid3378Exec(eng *cypher.Engine, q string) error {
	res, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		return err
	}
	defer func() { _ = res.Close() }()
	for res.Next() {
	}
	return res.Err()
}

// acid3378Overflow creates 20 000 indexed, uniquely keyed nodes and then sorts
// them: the sort buffers about 4 MB, past the 1 MiB statement limit, AFTER every
// node, index entry and UNIQUE value has been written.
const acid3378Overflow = `UNWIND range(1, 20000) AS i
CREATE (n:P {k: i, u: 'u' + toString(i)})
WITH n ORDER BY n.u DESC
RETURN n.k AS k`

// acid3378State asserts the graph holds only the survivors: the seed (k = -1)
// and, when probe is set, the UNIQUE probe (k = -2). Nothing the refused
// statement wrote is visible through a scan, the k index or the u constraint.
func acid3378State(t *testing.T, eng *cypher.Engine, probe bool, when string) {
	t.Helper()
	want := int64(1)
	if probe {
		want = 2
	}
	if got := acid3378Count(t, eng, `MATCH (n:P) RETURN count(n) AS c`); got != want {
		t.Fatalf("%s: %d :P nodes, want %d", when, got, want)
	}
	if got := acid3378Count(t, eng, `MATCH (n:P) WHERE n.k >= 1 RETURN count(n) AS c`); got != 0 {
		t.Fatalf("%s: %d nodes of the refused statement survive a scan", when, got)
	}
	if got := acid3378Count(t, eng, `MATCH (n:P {k: 5}) RETURN count(n) AS c`); got != 0 {
		t.Fatalf("%s: the k index still finds a node of the refused statement", when)
	}
}

// TestMemoryRefusedWriteRollsBack_3378 refuses the same write on the autocommit
// path and in an explicit transaction, checks the graph, the index and the
// UNIQUE set after each, and checks again after reopening the store.
func TestMemoryRefusedWriteRollsBack_3378(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng, closeStore := acid3378Open(t, dir)
	for _, q := range []string{
		`CREATE INDEX p_k FOR (n:P) ON (n.k)`,
		`CREATE CONSTRAINT p_u FOR (n:P) REQUIRE n.u IS UNIQUE`,
		`CREATE (:P {k: -1, u: 'seed'})`,
	} {
		if err := acid3378Exec(eng, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	// Autocommit.
	if err := acid3378Exec(eng, acid3378Overflow); !errors.Is(err, cypher.ErrStatementMemoryExceeded) {
		t.Fatalf("RunInTx over the statement limit = %v, want ErrStatementMemoryExceeded", err)
	}
	acid3378State(t, eng, false, "after the refused autocommit write")

	// Explicit transaction: the refused statement fails the transaction, and
	// Commit must not make any of it durable.
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(acid3378Overflow, nil); !errors.Is(err, cypher.ErrStatementMemoryExceeded) {
		_ = tx.Rollback() // the Exec result is the failure reported
		t.Fatalf("ExplicitTx.Exec over the statement limit = %v, want ErrStatementMemoryExceeded", err)
	}
	if err := tx.Commit(); err == nil {
		t.Fatal("Commit of a transaction whose statement was refused succeeded")
	}
	// The refused statement poisoned the transaction, and Commit's refusal says
	// to roll it back: an open transaction keeps its UNIQUE reservations.
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback after the refused statement: %v", err)
	}
	acid3378State(t, eng, false, "after the refused explicit-transaction write")

	// The UNIQUE set holds none of the refused values: one of them is free.
	if err := acid3378Exec(eng, `CREATE (:P {k: -2, u: 'u5'})`); err != nil {
		t.Fatalf("UNIQUE value of the refused statement is still taken: %v", err)
	}
	acid3378State(t, eng, true, "after the UNIQUE probe")
	closeStore()

	eng, closeStore = acid3378Open(t, dir)
	defer closeStore()
	acid3378State(t, eng, true, "after reopening the store")
	if err := acid3378Exec(eng, `CREATE (:P {k: -3, u: 'u5'})`); err == nil {
		t.Fatal("the UNIQUE constraint was not recovered: a duplicate of the probe was accepted")
	}
}
