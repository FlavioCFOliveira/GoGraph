package wal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfs"
)

// errorWALFS adapts a rule-driven *testfs.FS to walFS: only OpenFile's return
// type differs; every other method is the FS's own.
type errorWALFS struct{ *testfs.FS }

func (e errorWALFS) OpenFile(path string, flag int) (WALFile, error) {
	f, err := e.FS.OpenFile(path, flag)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// faultPayload returns a distinct payload of size bytes for commit i.
func faultPayload(i, size int) []byte {
	p := bytes.Repeat([]byte{byte(i)}, max(size, 8))
	binary.LittleEndian.PutUint64(p, uint64(i))
	return p
}

// commitOne appends payload as one run and makes it durable: an acknowledged
// commit when it returns nil.
func commitOne(w *Writer, payload []byte) error {
	mark, err := w.AppendRun(func(emit func([]byte) error) error { return emit(payload) })
	if err != nil {
		return err
	}
	return w.SyncGroup(mark)
}

// readPayloads returns every frame payload the log at walPath holds, failing
// the test on any tail error: an acknowledged log must read clean.
func readPayloads(t *testing.T, walPath string) [][]byte {
	t.Helper()
	log, err := OpenLog(walPath)
	if err != nil {
		t.Fatalf("OpenLog: %v", err)
	}
	var out [][]byte
	for f := range log.Frames() {
		out = append(out, bytes.Clone(f.Payload))
	}
	if err := log.TailError(); err != nil {
		t.Fatalf("the log does not read clean: %v", err)
	}
	return out
}

func assertPayloads(t *testing.T, walPath string, want [][]byte) {
	t.Helper()
	got := readPayloads(t, walPath)
	if !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("the log holds %d frames, want exactly the %d acknowledged ones (lost or phantom commit)", len(got), len(want))
	}
}

// TestWALErrorFS_CommitPathFaultsFailStop injects each I/O fault class at one
// chosen operation of the commit path — the data fsync and the write of the
// active segment, and the old-segment fsync, next-segment create and directory
// fsync of a rollover — plus a stalled fsync. Each must fail-stop: the commit
// that met the fault is refused with [ErrDurabilityFailed] wrapping the
// injected cause, the writer stays poisoned, the log holds exactly the
// acknowledged commits, and a reopen resumes appending.
//
// The writer is opened with [OpenFSWithOptions], which prepares segments
// synchronously, so the operation sequence and therefore the faulted operation
// are the same on every run.
func TestWALErrorFS_CommitPathFaultsFailStop(t *testing.T) {
	t.Parallel()
	const (
		small     = 64
		fill      = 64 << 10
		fillCount = 16 // 16 runs of 64 KiB put segment 1 at MinSegmentSize
		stall     = 20 * time.Millisecond
		watchdog  = 30 * time.Second
	)
	type faultCase struct {
		name     string
		rule     func(walPath string) testfs.Rule
		wantIs   []error
		prefill  int // runs of fill bytes before the fault; 0 = three small runs
		stallFS  bool
		rollover bool // the fault fires inside the rollover AppendRun starts
	}
	cases := []faultCase{
		{
			name: "sync/active-segment/EIO",
			rule: func(p string) testfs.Rule {
				return testfs.Rule{Ops: testfs.Ops(testfs.OpSync), Path: testfs.PathIs(SegmentPath(p, 1)), Err: testfs.ErrInjected}
			},
			wantIs: []error{testfs.ErrInjected, syscall.EIO},
		},
		{
			name: "write/active-segment/ENOSPC",
			rule: func(p string) testfs.Rule {
				return testfs.Rule{Ops: testfs.Ops(testfs.OpWrite), Path: testfs.PathIs(SegmentPath(p, 1)), Err: syscall.ENOSPC}
			},
			wantIs: []error{syscall.ENOSPC},
		},
		{
			name: "write/active-segment/short",
			rule: func(p string) testfs.Rule {
				return testfs.Rule{Ops: testfs.Ops(testfs.OpWrite), Path: testfs.PathIs(SegmentPath(p, 1)), ShortWrite: 7, Err: io.ErrShortWrite}
			},
			wantIs: []error{io.ErrShortWrite},
		},
		{
			name: "sync/rollover-old-segment/EIO",
			rule: func(p string) testfs.Rule {
				return testfs.Rule{Ops: testfs.Ops(testfs.OpSync), Path: testfs.PathIs(SegmentPath(p, 1)), Err: testfs.ErrInjected}
			},
			wantIs:   []error{testfs.ErrInjected},
			prefill:  fillCount,
			rollover: true,
		},
		{
			name: "create/next-segment/ENOSPC",
			rule: func(p string) testfs.Rule {
				return testfs.Rule{Ops: testfs.Ops(testfs.OpCreate), Path: testfs.PathIs(SegmentPath(p, 2)), Err: syscall.ENOSPC}
			},
			wantIs:   []error{syscall.ENOSPC},
			prefill:  fillCount,
			rollover: true,
		},
		{
			name: "dirsync/next-segment/EIO",
			rule: func(p string) testfs.Rule {
				return testfs.Rule{Ops: testfs.Ops(testfs.OpDirSync), Path: testfs.PathIs(SegmentPath(p, 2)), Err: testfs.ErrInjected}
			},
			wantIs:   []error{testfs.ErrInjected},
			prefill:  fillCount,
			rollover: true,
		},
		{
			name: "sync/active-segment/stalled",
			rule: func(p string) testfs.Rule {
				return testfs.Rule{Ops: testfs.Ops(testfs.OpSync), Path: testfs.PathIs(SegmentPath(p, 1)), Times: 1} // Block is set below
			},
			wantIs:  []error{testfs.ErrStalled},
			stallFS: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			walPath := filepath.Join(t.TempDir(), "wal")
			// The stalled sync blocks on release, which only the monitor's report
			// of that very sync (or the failing watchdog) closes: the report is
			// observed while the sync is in flight by construction, not by timing.
			var (
				reported atomic.Bool
				timedOut atomic.Bool
				once     sync.Once
			)
			release := make(chan struct{})
			blocked := testfs.Op{Kind: testfs.OpSync, Path: SegmentPath(walPath, 1)}
			opts := testfs.FSOptions{}
			if tc.stallFS {
				opts.OnStall = func(op testfs.Op, d time.Duration) {
					if op == blocked && d > stall {
						reported.Store(true)
						once.Do(func() { close(release) })
					}
				}
			}
			fs := testfs.NewFS(opts)
			defer func() { _ = fs.Close() }()
			w, err := OpenFSWithOptions(errorWALFS{fs}, walPath, Options{SegmentSize: MinSegmentSize})
			if err != nil {
				t.Fatal(err)
			}
			var acked [][]byte
			commit := func(p []byte) error {
				err := commitOne(w, p)
				if err == nil {
					acked = append(acked, p)
				}
				return err
			}
			if tc.prefill == 0 {
				for i := range 3 {
					if err := commit(faultPayload(i, small)); err != nil {
						t.Fatal(err)
					}
				}
			}
			for i := range tc.prefill {
				if err := commit(faultPayload(i, fill)); err != nil {
					t.Fatal(err)
				}
			}
			rule := tc.rule(walPath)
			var timer *time.Timer
			if tc.stallFS {
				// Armed after the setup and for syncs only, so no ordinary slow
				// operation can be taken for the stall under test.
				fs.SetStallThreshold(stall, testfs.Ops(testfs.OpSync))
				rule.Block = release
				timer = time.AfterFunc(watchdog, func() {
					timedOut.Store(true)
					once.Do(func() { close(release) })
				})
			}
			fs.Arm(rule)

			victim := faultPayload(1000, small)
			mark, err := w.AppendRun(func(emit func([]byte) error) error { return emit(victim) })
			if !tc.rollover {
				if err != nil {
					t.Fatalf("AppendRun before the faulted sync: %v", err)
				}
				err = w.SyncGroup(mark)
			}
			if tc.stallFS {
				timer.Stop()
				fs.SetStallThreshold(0, 0)
				if timedOut.Load() {
					t.Fatalf("the monitor did not report the blocked fsync within %s", watchdog)
				}
				if !reported.Load() {
					t.Fatal("the blocked fsync was released without a stall report")
				}
			}
			if !errors.Is(err, ErrDurabilityFailed) {
				t.Fatalf("the faulted commit returned %v, want ErrDurabilityFailed", err)
			}
			for _, want := range tc.wantIs {
				if !errors.Is(err, want) {
					t.Fatalf("the faulted commit returned %v, want it to wrap %v", err, want)
				}
			}
			inj := fs.Injected()
			if len(inj) == 0 || !rule.Ops.Contains(inj[0].Kind) || !rule.Path(inj[0].Path) {
				t.Fatalf("the first injected operation is %v, want one the rule selects", inj)
			}
			if tc.stallFS {
				var se *testfs.StallError
				if !errors.As(err, &se) || se.Op != blocked || se.Duration <= stall {
					t.Fatalf("the stalled commit returned %v, want a *StallError on %v longer than %s", err, blocked, stall)
				}
			}
			if perr := w.Poisoned(); !errors.Is(perr, ErrDurabilityFailed) {
				t.Fatalf("Poisoned() = %v after the fault, want the sticky error", perr)
			}
			if err := commit(faultPayload(1001, small)); !errors.Is(err, ErrDurabilityFailed) {
				t.Fatalf("a commit on the poisoned writer returned %v, want the sticky error", err)
			}
			fs.Disarm()
			if err := w.Close(); !errors.Is(err, ErrDurabilityFailed) {
				t.Fatalf("Close of the poisoned writer = %v, want the sticky error", err)
			}
			assertPayloads(t, walPath, acked)

			w2, err := OpenFSWithOptions(errorWALFS{fs}, walPath, Options{SegmentSize: MinSegmentSize})
			if err != nil {
				t.Fatalf("reopen after the fault: %v", err)
			}
			resumed := faultPayload(2000, small)
			if err := commitOne(w2, resumed); err != nil {
				_ = w2.Close()
				t.Fatalf("commit after the reopen: %v", err)
			}
			acked = append(acked, resumed)
			if err := w2.Close(); err != nil {
				t.Fatal(err)
			}
			assertPayloads(t, walPath, acked)
		})
	}
}

// TestWALErrorFS_ControlWriteFaults injects faults into the control-file write
// of [Writer.MarkCheckpoint]: the rename that publishes it and the directory
// fsync that makes the rename durable. The checkpoint step must report the
// fault, the commit path must stay healthy (a control write never poisons the
// log), and the log must hold exactly the acknowledged commits before and
// after a reopen. A failed rename must leave the previous control file
// byte-for-byte and no temporary file behind.
func TestWALErrorFS_ControlWriteFaults(t *testing.T) {
	t.Parallel()
	cases := []struct {
		rule         func(walPath string) testfs.Rule
		name         string
		ctlUnchanged bool
	}{
		{
			name: "rename/control/EIO",
			rule: func(p string) testfs.Rule {
				return testfs.Rule{Ops: testfs.Ops(testfs.OpRename), Path: testfs.PathIs(ControlPath(p) + tmpSuffix), Err: testfs.ErrInjected, Times: 1}
			},
			ctlUnchanged: true,
		},
		{
			name: "dirsync/control/EIO",
			rule: func(p string) testfs.Rule {
				return testfs.Rule{Ops: testfs.Ops(testfs.OpDirSync), Path: testfs.PathIs(ControlPath(p)), Err: testfs.ErrInjected, Times: 1}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			walPath := filepath.Join(t.TempDir(), "wal")
			fs := testfs.NewFS(testfs.FSOptions{})
			defer func() { _ = fs.Close() }()
			w, err := OpenFSWithOptions(errorWALFS{fs}, walPath, Options{SegmentSize: MinSegmentSize})
			if err != nil {
				t.Fatal(err)
			}
			acked := make([][]byte, 0, 4)
			for i := range 3 {
				p := faultPayload(i, 64)
				if err := commitOne(w, p); err != nil {
					t.Fatal(err)
				}
				acked = append(acked, p)
			}
			before, err := os.ReadFile(ControlPath(walPath))
			if err != nil {
				t.Fatal(err)
			}
			fs.Arm(tc.rule(walPath))
			// Redo position 0 keeps every frame retained, so the log must still
			// hold every acknowledged commit whatever control file survives.
			if err := w.MarkCheckpoint(0, 0); !errors.Is(err, testfs.ErrInjected) {
				t.Fatalf("MarkCheckpoint = %v, want the injected error", err)
			}
			if len(fs.Injected()) != 1 {
				t.Fatalf("Injected = %v, want exactly the chosen operation", fs.Injected())
			}
			if tc.ctlUnchanged {
				after, err := os.ReadFile(ControlPath(walPath))
				if err != nil || !bytes.Equal(after, before) {
					t.Fatalf("a failed rename changed the control file (err %v)", err)
				}
				if _, err := os.Stat(ControlPath(walPath) + tmpSuffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a failed rename left its temporary file: %v", err)
				}
			}
			if perr := w.Poisoned(); perr != nil {
				t.Fatalf("a control-write fault poisoned the commit path: %v", perr)
			}
			p := faultPayload(3, 64)
			if err := commitOne(w, p); err != nil {
				t.Fatalf("commit after the control-write fault: %v", err)
			}
			acked = append(acked, p)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			assertPayloads(t, walPath, acked)
			w2, err := OpenFSWithOptions(errorWALFS{fs}, walPath, Options{SegmentSize: MinSegmentSize})
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			if err := w2.Close(); err != nil {
				t.Fatal(err)
			}
			assertPayloads(t, walPath, acked)
		})
	}
}
