//go:build gograph_crashinject

package cypher

// in_transactions_crash_test.go — crash at every step of a CALL { … } IN
// TRANSACTIONS statement (rmp #3201; docs/design-statement-lifecycle.md §B.3).
//
// A child re-executes this test binary, runs a 10-row statement in batches of 2,
// and SIGKILLs itself at a crash point on the hit that falls in batch 3. The
// parent recovers the directory and counts what survived: whole batches only,
// and exactly the ones the crash point's position in the commit path implies.
//
// Compiled only under the gograph_crashinject build tag: without it
// internal/crashpoint's Breakpoint is empty and the child is never killed.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
)

const (
	itxCrashEnvDir   = "ITX_CRASH_DIR"
	itxCrashStmt     = "UNWIND range(1, 10) AS i CALL { WITH i CREATE (:K {i: i}) } IN TRANSACTIONS OF 2 ROWS RETURN count(*) AS c"
	itxCrashBatch    = 3 // the batch the crash lands in
	itxCrashPerBatch = 2
)

// TestInTxCrashChild is the child half; it does nothing unless the parent set
// its environment.
func TestInTxCrashChild(t *testing.T) {
	dir := os.Getenv(itxCrashEnvDir)
	if dir == "" {
		return
	}
	eng, _, _ := riOpen(t, dir)
	if err := riRun(t, eng, itxCrashStmt); err != nil {
		t.Fatalf("statement: %v", err)
	}
	_ = os.WriteFile(filepath.Join(dir, "completed"), nil, 0o600) //nolint:gosec // G703: dir is the t.TempDir the parent test passed to its own child
}

func TestInTransactions_CrashAtEveryStep(t *testing.T) {
	for _, sc := range []struct {
		point string
		// want lists the admissible numbers of surviving batches.
		want []int
	}{
		// Batch 3 applied in memory, not committed: batches 1 and 2 survive.
		{"cypher.intx.batch-applied-pre-commit", []int{itxCrashBatch - 1}},
		// Batch 3's WAL record written, its fsync not yet issued. A kill -9 loses
		// no page cache, so the record may or may not be read back; either way
		// batch 3 is whole or absent.
		{"wal.sync.pre-datasync", []int{itxCrashBatch - 1, itxCrashBatch}},
		// Batch 3 fsynced, not yet published: durable, so it survives.
		{"mvcc.commit.post-fsync-pre-publish", []int{itxCrashBatch}},
		// Batch 3 committed and visible, batch 4 not opened.
		{"cypher.intx.batch-committed", []int{itxCrashBatch}},
	} {
		t.Run(sc.point, func(t *testing.T) {
			dir := t.TempDir()
			_, _, w := riOpen(t, dir)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestInTxCrashChild$", "-test.count=1") //nolint:gosec // G204: re-executes this test binary with a fixed -test.run
			cmd.Env = append(os.Environ(),
				itxCrashEnvDir+"="+dir,
				"GOGRAPH_CRASH_AT="+sc.point,
				// Skip the hits of batches 1 and 2.
				"GOGRAPH_CRASH_AFTER="+strconv.Itoa(itxCrashBatch-1))
			out, err := cmd.CombinedOutput()
			var ee *exec.ExitError
			killed := errors.As(err, &ee) && ee.Sys().(syscall.WaitStatus).Signaled() &&
				ee.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL
			if !killed {
				t.Fatalf("child was not SIGKILLed at %s (err %v):\n%s", sc.point, err, out)
			}
			if _, err := os.Stat(filepath.Join(dir, "completed")); err == nil {
				t.Fatal("child completed the statement before the kill")
			}

			eng, _, w2 := riOpen(t, dir)
			defer func() { _ = w2.Close() }()
			got := itxCount(t, eng, "MATCH (k:K) RETURN count(k)")
			// The surviving nodes must be exactly the first batches, whole.
			if prefix := itxCount(t, eng, "MATCH (k:K) WHERE k.i <= "+strconv.FormatInt(got, 10)+" RETURN count(k)"); prefix != got {
				t.Fatalf("%s: the %d surviving :K nodes are not the first %d rows", sc.point, got, got)
			}
			for _, b := range sc.want {
				if got == int64(b*itxCrashPerBatch) {
					t.Logf("%s: %d batches survived", sc.point, b)
					return
				}
			}
			t.Fatalf("%s: %d :K nodes survived, want %d batches of %d", sc.point, got, sc.want, itxCrashPerBatch)
		})
	}
}
