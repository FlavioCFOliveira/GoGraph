package exec_test

// crossproc_create_match_test.go — T914
//
// Process A executes a Cypher MERGE (which creates Bob when no node with that
// pattern exists) over a paged store, commits to disk, and exits cleanly.
// Process B reopens the same directory with store.OpenCtx (which recovers it),
// builds a fresh cypher.Engine, matches Bob, and sets a property on him.
//
// Note: MERGE idempotence (the searchFn re-check path in exec.Merge) is not yet
// implemented across process boundaries — the searchFn only scans the in-memory
// graph of the current process. This test therefore exercises the narrower but
// load-bearing contract: a durable MERGE-CREATE in proc A is visible as a
// MATCH target in proc B after the store is reopened.
//
// References: internal/subproc, cypher/exec (merge, scan_label, set), store,
// store/txn. Families 1 + 19.
//
// Layer: short. Race-clean; goleak-clean.

import (
	"fmt"
	"os"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
)

func init() {
	// Register the child handler for T914.
	// args[0] = the shared data directory passed by the parent.
	subproc.Register("cypher-exec-merge-create", func(args []string) int {
		if len(args) < 1 {
			fmt.Fprintln(os.Stderr, "cypher-exec-merge-create: missing dir arg")
			return 1
		}
		o, err := portDOpen(args[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "cypher-exec-merge-create: %v\n", err)
			return 1
		}
		eng := cypher.NewEngineWithOpened(o)

		// MERGE creates Bob when no matching node exists (ON CREATE path).
		_, mergeErr := portDCount(eng, `MERGE (n:Person {name: "Bob"}) RETURN n`, true)
		if closeErr := portDClose(eng, o); mergeErr == nil {
			mergeErr = closeErr
		}
		if mergeErr != nil {
			fmt.Fprintf(os.Stderr, "cypher-exec-merge-create: %v\n", mergeErr)
			return 1
		}
		return 0
	})
}

// TestCrossProc_Cypher_MergeCreate_MatchSet verifies end-to-end durability of a
// Cypher MERGE-CREATE write across OS process boundaries.
//
// Proc A (MERGE): opens a paged store in an empty directory and issues
// MERGE (n:Person {name:"Bob"}). Because no matching node exists, the ON CREATE
// path fires and Result.Close commits the transaction. Proc A then closes the
// store and exits 0.
//
// Proc B (MATCH + SET): reopens the same directory, which recovers what proc A
// committed. It then matches Bob and executes MATCH (n:Person) SET
// n.verified = "yes", asserting that exactly one node was matched and updated.
func TestCrossProc_Cypher_MergeCreate_MatchSet(t *testing.T) {
	t.Parallel()

	// Shared data directory owned by the parent (proc B).
	dir := t.TempDir()

	// Spawn proc A: MERGE creates Bob.
	_, stderr, err := subproc.Run(t, "cypher-exec-merge-create", dir)
	if err != nil {
		t.Fatalf("proc A (MERGE-CREATE) failed: %v\nstderr: %s", err, stderr)
	}
	if len(stderr) > 0 {
		t.Logf("proc A stderr: %s", stderr)
	}

	// Proc B: reopen (and so recover) the store written by proc A.
	o, err := portDOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	eng := cypher.NewEngineWithOpened(o)
	t.Cleanup(func() {
		if err := portDClose(eng, o); err != nil {
			t.Errorf("close: %v", err)
		}
	})

	// 1. Verify Bob is present via MATCH.
	matchCount, err := portDCount(eng, `MATCH (n:Person {name: "Bob"}) RETURN n`, false)
	if err != nil {
		t.Fatalf("MATCH Bob: %v", err)
	}
	if matchCount != 1 {
		t.Fatalf("MATCH (n:Person {name:\"Bob\"}) returned %d rows, want 1", matchCount)
	}

	// 2. SET a property on Bob through the store's write path.
	setCount, err := portDCount(eng, `MATCH (n:Person {name: "Bob"}) SET n.verified = "yes" RETURN n`, true)
	if err != nil {
		t.Fatalf("MATCH + SET Bob: %v", err)
	}
	if setCount != 1 {
		t.Fatalf("MATCH+SET (n:Person {name:\"Bob\"}) returned %d rows, want 1", setCount)
	}
}
