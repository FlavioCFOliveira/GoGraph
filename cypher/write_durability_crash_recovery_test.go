package cypher_test

// write_durability_crash_recovery_test.go — T870
//
// TestWrite_DurabilityCleanExit verifies that nodes created through a
// WAL-backed Cypher engine in a child process are visible after the child
// exits cleanly and the parent opens the same directory via
// recovery.Open.
//
// Architecture (cross-process clean-exit):
//   Child  (mode "cypher-write-and-exit"):
//     1. Open the paged store at <dir>/store and the engine over it.
//     2. Create 5 Person nodes via RunInTx.
//     3. Close the engine and the store.
//     4. Exit 0.
//
//   Parent:
//     1. Spawn child with t.TempDir() as the shared dir.
//     2. Open the same store (recovery) and the engine over it.
//     3. MATCH (n:Person) RETURN count(*) → assert count == 5.
//
// Layer: short. Race-clean; goleak-clean.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
)

func init() {
	// Register the child handler for T870.
	// args[0] = shared data directory.
	subproc.Register("cypher-write-and-exit", func(args []string) int {
		if len(args) < 1 {
			fmt.Fprintln(os.Stderr, "cypher-write-and-exit: missing dir arg")
			return 1
		}
		dir := args[0]

		o, eng, err := portDOpenErr(filepath.Join(dir, "store"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "cypher-write-and-exit: store.OpenCtx: %v\n", err)
			return 1
		}
		w := portIEngineStoreCloser{o: o, eng: eng}
		ctx := context.Background()

		// Create 5 distinct Person nodes.
		for i := 0; i < 5; i++ {
			q := fmt.Sprintf(`CREATE (n:Person {name: "person%d"})`, i)
			res, runErr := eng.RunInTx(ctx, q, nil)
			if runErr != nil {
				fmt.Fprintf(os.Stderr, "cypher-write-and-exit: RunInTx CREATE %d: %v\n", i, runErr)
				_ = w.Close()
				return 1
			}
			for res.Next() {
			}
			if iterErr := res.Err(); iterErr != nil {
				fmt.Fprintf(os.Stderr, "cypher-write-and-exit: res.Err CREATE %d: %v\n", i, iterErr)
				_ = res.Close()
				_ = w.Close()
				return 1
			}
			if closeErr := res.Close(); closeErr != nil {
				fmt.Fprintf(os.Stderr, "cypher-write-and-exit: res.Close CREATE %d: %v\n", i, closeErr)
				_ = w.Close()
				return 1
			}
		}

		if err := w.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "cypher-write-and-exit: w.Close: %v\n", err)
			return 1
		}
		return 0
	})
}

// TestWrite_DurabilityCleanExit spawns a child that writes 5 Person nodes to a
// WAL-backed engine and exits cleanly, then opens the same directory via
// recovery.OpenWithOptions and asserts that all 5 nodes are present.
func TestWrite_DurabilityCleanExit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// Spawn child: write 5 nodes and exit cleanly.
	_, stderr, err := subproc.Run(t, "cypher-write-and-exit", dir)
	if err != nil {
		t.Fatalf("child process failed: %v\nstderr: %s", err, stderr)
	}
	if len(stderr) > 0 {
		t.Logf("child stderr: %s", stderr)
	}

	// Parent: recover the store written by the child.
	_, recEng, _ := portIOpenDir(t, filepath.Join(dir, "store"))
	ctx := context.Background()

	countResult, err := recEng.Run(ctx, `MATCH (n:Person) RETURN count(*) AS c`, nil)
	if err != nil {
		t.Fatalf("MATCH count: %v", err)
	}
	rows := drainRecords(t, countResult)
	if len(rows) != 1 {
		t.Fatalf("count query returned %d rows, want 1", len(rows))
	}
	got := fmtAny(rows[0]["c"])
	if got != "5" {
		t.Errorf("recovered Person count = %s, want 5", got)
	}
}
