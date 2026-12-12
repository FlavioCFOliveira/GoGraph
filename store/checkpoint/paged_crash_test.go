//go:build gograph_crashinject

package checkpoint_test

// Crashpoints of the fuzzy checkpointer (sprint 382 task 3499; implementation
// task 3446): a process killed with SIGKILL at each of the four crashpoints —
// after the flush, after the data-file fsyncs, after the durable CHECKPOINT
// record, after the control-file mark — leaves a store that recovers with
// every acknowledged commit, the previous checkpoint in force before the mark
// and the new one after it, and that checkpoints, closes and reopens cleanly.
//
// Compiled only with the gograph_crashinject tag, under which
// crashpoint.Breakpoint kills the process:
//
//	go test -tags gograph_crashinject -run TestPagedCrashpoints ./store/checkpoint/

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
)

// crashChildDirEnv switches the test binary into crash-child mode on the
// store directory it names.
const crashChildDirEnv = "GOGRAPH_TEST_PAGED_CRASH_DIR"

// Workload of the crash child: two acknowledged batches around a completed
// checkpoint, then one transaction left in flight when the second
// checkpoint is killed.
const (
	crashBatch1, crashBatch2 = 30, 30
	crashAckFile             = "acked"
)

// TestPagedCrashChild is the child of TestPagedCrashpoints; it does nothing
// unless crashChildDirEnv is set.
func TestPagedCrashChild(t *testing.T) {
	dir := os.Getenv(crashChildDirEnv)
	if dir == "" {
		t.Skip("crash-child mode only (run by TestPagedCrashpoints)")
	}
	ctx := context.Background()
	s, err := openStore(t, dir, storeOptions(t))
	if err != nil {
		t.Fatalf("child open: %v", err)
	}
	commitNodes(t, s.g, crashBatch1, 2000)
	// The first hit of the crashpoint is skipped (GOGRAPH_CRASH_AFTER=1):
	// this checkpoint completes and is the one in force at the crash.
	if err := s.c.Checkpoint.RunOnce(ctx); err != nil {
		t.Fatalf("child first checkpoint: %v", err)
	}
	redo1 := s.c.Checkpoint.Stats().RedoLSN
	commitNodes(t, s.g, crashBatch2, 2000)
	ack := fmt.Sprintf("%d %d", crashBatch1+crashBatch2, redo1)
	// dir is the parent test's t.TempDir(), passed through the environment.
	if err := os.WriteFile(filepath.Join(dir, crashAckFile), []byte(ack), 0o600); err != nil { //nolint:gosec // G703: test-owned temporary directory
		t.Fatalf("child ack: %v", err)
	}
	loser := openTx(t, s.g) // a loser at the crash; the process dies with it open
	err = s.c.Checkpoint.RunOnce(ctx)
	// Reached only when the crashpoint did not fire: end the transaction, or
	// the store's Close would wait for it.
	t.Errorf("child survived its crashpoint (second checkpoint returned %v)", err)
	if err := loser.Rollback(ctx); err != nil {
		t.Errorf("child rollback: %v", err)
	}
}

// TestPagedCrashpoints kills a child at each crashpoint and recovers its store.
func TestPagedCrashpoints(t *testing.T) {
	for _, name := range []string{
		checkpoint.CrashpointPagedFlushed,
		checkpoint.CrashpointPagedSynced,
		checkpoint.CrashpointPagedRecorded,
		checkpoint.CrashpointPagedMarked,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			createStore(t, dir)
			runCrashChild(t, dir, name)

			raw, err := os.ReadFile(filepath.Join(dir, crashAckFile)) //nolint:gosec // G304: this test's own temporary directory
			if err != nil {
				t.Fatalf("read the child's acknowledgement: %v", err)
			}
			var acked, redo1 uint64
			if _, err := fmt.Sscan(string(raw), &acked, &redo1); err != nil {
				t.Fatalf("parse acknowledgement %q: %v", raw, err)
			}
			ctl := readControl(t, filepath.Join(dir, "wal"))
			_, ckpts := readLog(t, filepath.Join(dir, "wal"))
			last := ckpts[len(ckpts)-1]
			switch name {
			case checkpoint.CrashpointPagedMarked:
				if ctl.CheckpointRedoPos <= redo1 || last.redo != ctl.CheckpointRedoPos {
					t.Fatalf("control redo %d (last record redo %d): the mark before the crash is not in force over %d", ctl.CheckpointRedoPos, last.redo, redo1)
				}
			case checkpoint.CrashpointPagedRecorded:
				if ctl.CheckpointRedoPos != redo1 || last.redo <= redo1 {
					t.Fatalf("control redo %d, last record redo %d: want the previous redo %d in force and a newer durable record", ctl.CheckpointRedoPos, last.redo, redo1)
				}
			default:
				if ctl.CheckpointRedoPos != redo1 || last.redo != redo1 {
					t.Fatalf("control redo %d, last record redo %d: want the previous checkpoint %d in force and no newer record", ctl.CheckpointRedoPos, last.redo, redo1)
				}
			}

			ctx := context.Background()
			s, err := openStore(t, dir, storeOptions(t))
			if err != nil {
				t.Fatalf("recover after a crash at %s: %v", name, err)
			}
			if n, err := s.g.Order(ctx); err != nil || n != acked {
				s.close(t, true)
				t.Fatalf("Order after recovery = %d, %v; want %d acknowledged nodes", n, err, acked)
			}
			commitNodes(t, s.g, 1, 10)
			if err := s.c.Checkpoint.RunOnce(ctx); err != nil {
				t.Fatalf("checkpoint after recovery: %v", err)
			}
			s.close(t, false)

			s, err = openStore(t, dir, storeOptions(t))
			if err != nil {
				t.Fatalf("reopen after the post-recovery checkpoint: %v", err)
			}
			defer s.close(t, false)
			if n, err := s.g.Order(ctx); err != nil || n != acked+1 {
				t.Fatalf("Order after reopen = %d, %v; want %d", n, err, acked+1)
			}
		})
	}
}

// runCrashChild runs TestPagedCrashChild on dir with the crashpoint armed on
// its second hit and requires that it died by SIGKILL.
func runCrashChild(t *testing.T, dir, point string) {
	t.Helper()
	// os.Args[0] is this test binary, not user input.
	cmd := exec.Command(os.Args[0], "-test.run=^TestPagedCrashChild$", "-test.count=1", "-test.v") //nolint:gosec // G204: the test binary itself
	env := make([]string, 0, len(os.Environ())+3)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, crashpoint.EnvCrashAt+"=") && !strings.HasPrefix(e, crashpoint.EnvCrashAfter+"=") {
			env = append(env, e)
		}
	}
	env = append(env,
		crashChildDirEnv+"="+dir,
		crashpoint.EnvCrashAt+"="+point,
		crashpoint.EnvCrashAfter+"="+strconv.Itoa(1),
	)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("child at %s: %v\n%s", point, err, out)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("child at %s did not die by SIGKILL (%v)\n%s", point, err, out)
	}
}
