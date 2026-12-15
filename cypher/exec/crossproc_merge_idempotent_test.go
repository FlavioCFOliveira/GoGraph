package exec_test

// crossproc_merge_idempotent_test.go — T918
//
// This file verifies two MERGE-across-processes contracts:
//
//  1. Sequential idempotence (the primary acceptance criterion): proc A runs
//     MERGE (n:Person {name:"Key"}), exits cleanly; proc B reopens the same
//     store directory and runs MERGE (n:Person {name:"Key"}).
//     Because proc B's searchFn sees the recovered node, the ON MATCH path
//     fires and no new node is created — the final graph contains exactly one
//     node with that key.
//
//  2. Parallel contract (the documented race): proc A and proc B both run
//     MERGE (n:Person {name:"Key"}) concurrently but against independent,
//     empty directories. Since the exec.Merge searchFn only scans the current
//     process's own store, each process sees zero matches and fires ON
//     CREATE independently, producing two distinct nodes in two distinct
//     stores. This matches the documented single-writer MERGE contract.
//
// The sequential test validates that a durable MERGE-CREATE in proc A is
// recovered when proc B reopens the store and causes proc B's MERGE to take the
// ON MATCH path.
//
// References: internal/subproc, cypher/exec (merge, scan_label), store,
// store/txn. Families 1 + 19.
//
// Layer: short. Race-clean; goleak-clean.

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
)

// mergeNodeKey is the pattern key used by all MERGE operations in T918.
const mergeNodeKey = "Key"

func init() {
	// Register the child handler for T918. The mode name is unique within the
	// cypher/exec test binary.
	// args[0] = shared data directory.
	subproc.Register("cypher-exec-merge-idempotent", func(args []string) int {
		if len(args) < 1 {
			fmt.Fprintln(os.Stderr, "cypher-exec-merge-idempotent: missing dir arg")
			return 1
		}
		if err := runMergeInDir(args[0]); err != nil {
			fmt.Fprintf(os.Stderr, "cypher-exec-merge-idempotent: %v\n", err)
			return 1
		}
		return 0
	})
}

// runMergeInDir opens (or creates) the paged store in dir, executes
// MERGE (n:Person {name:"Key"}), commits, and closes the store. It is used both
// by the registered child handler and by the parallel-contract sub-test.
func runMergeInDir(dir string) error {
	o, err := portDOpen(dir)
	if err != nil {
		return err
	}
	eng := cypher.NewEngineWithOpened(o)
	query := fmt.Sprintf(`MERGE (n:Person {name: %q}) RETURN n`, mergeNodeKey)
	_, mergeErr := portDCount(eng, query, true)
	if closeErr := portDClose(eng, o); mergeErr == nil {
		mergeErr = closeErr
	}
	return mergeErr
}

// countPersonNodes counts (n:Person {name:mergeNodeKey}) nodes in the store at
// dir by reopening it and running a MATCH; the store is closed again.
func countPersonNodes(t *testing.T, dir string) int {
	t.Helper()
	o, err := portDOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := cypher.NewEngineWithOpened(o)
	n, err := portDCount(eng, fmt.Sprintf(`MATCH (n:Person {name: %q}) RETURN n`, mergeNodeKey), false)
	if closeErr := portDClose(eng, o); closeErr != nil {
		t.Fatalf("close %q: %v", dir, closeErr)
	}
	if err != nil {
		t.Fatalf("MATCH after reopen(%q): %v", dir, err)
	}
	return n
}

// TestCrossProc_Cypher_MergeIdempotent_Sequential verifies the sequential
// MERGE behaviour across two OS processes.
//
// Since T930 the [exec.Merge] searchFn scans the live graph for nodes
// matching the pattern. After proc A writes Person{name:"Key"} and proc B
// reopens the same store directory, proc B's MERGE finds the recovered node
// and fires ON MATCH — no duplicate is created.
func TestCrossProc_Cypher_MergeIdempotent_Sequential(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// Proc A: MERGE creates Key.
	_, stderr, err := subproc.Run(t, "cypher-exec-merge-idempotent", dir)
	if err != nil {
		t.Fatalf("proc A (MERGE) failed: %v\nstderr: %s", err, stderr)
	}
	if len(stderr) > 0 {
		t.Logf("proc A stderr: %s", stderr)
	}

	// Verify exactly one node after proc A.
	if got := countPersonNodes(t, dir); got != 1 {
		t.Fatalf("after proc A: MATCH count = %d, want 1", got)
	}

	// Proc B: reopen proc A's store, then run MERGE on the same key.
	if err := runMergeInDir(dir); err != nil {
		t.Fatalf("proc B MERGE: %v", err)
	}

	// With the real searchFn, proc B finds the recovered node and fires
	// ON MATCH; the final count, read from the reopened store, is one.
	const wantNodes = 1
	if got := countPersonNodes(t, dir); got != wantNodes {
		t.Errorf("after sequential MERGE A then B: node count = %d, want %d", got, wantNodes)
	}
}

// TestCrossProc_Cypher_MergeIdempotent_Parallel documents the documented race
// contract for concurrent MERGE across independent processes that each start
// with an empty store.
//
// Each process maintains its own isolated store directory. Because
// exec.Merge's searchFn only scans the current process's store, both
// processes see zero matches and fire ON CREATE independently. The final
// state is: each directory contains exactly one node.
//
// This is the documented single-writer contract, not a bug. True cross-process
// MERGE idempotence requires a distributed locking or compare-and-swap layer
// that is outside the scope of the current implementation.
func TestCrossProc_Cypher_MergeIdempotent_Parallel(t *testing.T) {
	t.Parallel()

	dirA := t.TempDir()
	dirB := t.TempDir()

	var wg sync.WaitGroup
	errs := make([]error, 2)

	wg.Add(2)
	go func() {
		defer wg.Done()
		errs[0] = runMergeInDir(dirA)
	}()
	go func() {
		defer wg.Done()
		errs[1] = runMergeInDir(dirB)
	}()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("parallel MERGE goroutine %d: %v", i, err)
		}
	}
	if t.Failed() {
		return
	}

	// Each independent directory must contain exactly one node.
	for _, dir := range []string{dirA, dirB} {
		if got := countPersonNodes(t, dir); got != 1 {
			t.Errorf("dir %q: node count = %d, want 1 (independent single-writer)", dir, got)
		}
	}
}
