package sim

import (
	"context"
	"testing"
)

// ============================================================================
// Round-6 cross-layer (Target B) audit: drive the full stack
//   cypher engine -> store/txn -> graph/lpg -> store/wal -> recovery
// over a SimDisk, then RECOVER from a fresh store object and assert the
// acknowledged commits survive. Also re-verify WAL replay idempotence with a
// fresh angle (replay-twice == replay-once over an independent graph).
// ============================================================================

// TestCrossLayer_AckedCommitSurvivesCrash drives the REAL cypher.Engine over a
// WAL-backed txn.Store on a SimDisk, commits N nodes + edges (each RunWrite
// returning success is an ACK), then CRASHES (drops the in-memory stack WITHOUT
// a graceful close, so only the durable SimDisk WAL bytes survive — any buffered
// unsynced frame is lost exactly as kill -9 would lose it), reopens via real
// recovery, and asserts every acked datum is present. This is the durability
// claim end-to-end through every layer.
func TestCrossLayer_AckedCommitSurvivesCrash(t *testing.T) {
	disk := NewSimDisk(NewSeed(0x6A11), 0) // no data faults: isolate the crash boundary
	ctx := context.Background()

	store, err := OpenSimStore(disk, simulatorStoreConfig())
	if err != nil {
		t.Fatalf("OpenSimStore: %v", err)
	}
	eng := NewEngineAdapter(store.Engine())

	const nPeople = 25
	for i := 0; i < nPeople; i++ {
		name := nameAt(i)
		res, err := eng.RunWrite(ctx, tmplCreatePerson, map[string]any{"name": name, "age": int64(i)})
		if err != nil {
			t.Fatalf("CREATE person %q acked-failed: %v", name, err)
		}
		drain(res)
	}
	// A few edges chaining consecutive people.
	const nEdges = 10
	for i := 0; i < nEdges; i++ {
		res, err := eng.RunWrite(ctx, tmplCreateKnows, map[string]any{"a": nameAt(i), "b": nameAt(i + 1)})
		if err != nil {
			t.Fatalf("CREATE edge %d acked-failed: %v", i, err)
		}
		drain(res)
	}

	preN, _ := eng.NodeCount()
	preE, _ := eng.EdgeCount()
	if preN != nPeople || preE != nEdges {
		t.Fatalf("pre-crash counts: nodes=%d edges=%d, want %d,%d", preN, preE, nPeople, nEdges)
	}

	// CRASH: kill -9 — a PROCESS crash ([SimStore.CrashProcess]): every byte
	// written survives, fsynced or not, and the process's in-memory state (the
	// WAL buffer, the page cache) is lost.
	store.CrashProcess()

	// RECOVER from a fresh store object reading the same SimDisk image.
	store2, err := OpenSimStore(disk, simulatorStoreConfig())
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = store2.Close() }()
	eng2 := NewEngineAdapter(store2.Engine())

	gotN, _ := eng2.NodeCount()
	gotE, _ := eng2.EdgeCount()
	if gotN != nPeople {
		t.Fatalf("DURABILITY BREACH: recovered nodes=%d, want %d (acked commits lost)", gotN, nPeople)
	}
	if gotE != nEdges {
		t.Fatalf("DURABILITY BREACH: recovered edges=%d, want %d (acked commits lost)", gotE, nEdges)
	}
	// Spot-check identity, not just count.
	for i := 0; i < nPeople; i++ {
		res, err := eng2.Run(ctx, "MATCH (n:Person {name:$name}) RETURN count(n)", map[string]any{"name": nameAt(i)})
		if err != nil {
			t.Fatalf("post-recovery probe %d: %v", i, err)
		}
		if !res.Next() {
			t.Fatalf("post-recovery probe %d: no row", i)
		}
		c, _ := res.ScalarInt()
		_ = res.Close()
		if c != 1 {
			t.Fatalf("DURABILITY BREACH: person %q count=%d after recovery, want 1", nameAt(i), c)
		}
	}
	t.Logf("VERIFIED: %d acked nodes + %d acked edges survived a full-stack crash+recovery", nPeople, nEdges)
}

// TestCrossLayer_ReplayIdempotence re-verifies that recovery is idempotent and
// order-faithful: recovering the SAME durable image twice — the second time
// after a crash that followed the first recovery with no write in between —
// yields identical node and edge counts. A recovery that double-applied a redo
// record or dropped one would diverge.
func TestCrossLayer_ReplayIdempotence(t *testing.T) {
	disk := NewSimDisk(NewSeed(0x6B22), 0)
	ctx := context.Background()

	store, err := OpenSimStore(disk, simulatorStoreConfig())
	if err != nil {
		t.Fatalf("OpenSimStore: %v", err)
	}
	eng := NewEngineAdapter(store.Engine())
	for i := 0; i < 15; i++ {
		res, err := eng.RunWrite(ctx, tmplCreatePerson, map[string]any{"name": nameAt(i), "age": int64(i)})
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
		drain(res)
	}
	for i := 0; i < 7; i++ {
		res, err := eng.RunWrite(ctx, tmplCreateKnows, map[string]any{"a": nameAt(i), "b": nameAt(i + 1)})
		if err != nil {
			t.Fatalf("edge %d: %v", i, err)
		}
		drain(res)
	}
	store.CrashHost() // nothing checkpointed: every write is recovered by redo

	recoverOnce := func() (int64, int64, int) {
		st, err := OpenSimStore(disk, simulatorStoreConfig())
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		a := NewEngineAdapter(st.Engine())
		n, nerr := a.NodeCount()
		e, eerr := a.EdgeCount()
		if nerr != nil || eerr != nil {
			t.Fatalf("counts: %v %v", nerr, eerr)
		}
		ops := st.WALOps()
		st.CrashHost()
		return n, e, ops
	}
	n1, e1, ops1 := recoverOnce()
	n2, e2, ops2 := recoverOnce()
	if n1 != n2 || e1 != e2 {
		t.Fatalf("RECOVERY NON-DETERMINISM: first=(nodes %d, edges %d) second=(nodes %d, edges %d)", n1, e1, n2, e2)
	}
	if n1 != 15 || e1 != 7 {
		t.Fatalf("recovery produced nodes=%d edges=%d, want 15 and 7", n1, e1)
	}
	if ops1 == 0 {
		t.Fatal("the first recovery scanned no WAL record: the writes were not recovered by redo, so idempotence is untested")
	}
	t.Logf("VERIFIED: recover-twice == recover-once == (nodes=%d, edges=%d); records scanned %d then %d", n1, e1, ops1, ops2)
}

// nameAt produces a deterministic, distinct Person name for index i.
func nameAt(i int) string {
	return "p" + itoa(i)
}

func drain(res Result) {
	for res.Next() {
	}
	_ = res.Close()
}
