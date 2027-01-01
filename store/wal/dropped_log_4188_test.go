package wal

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/nolog"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// dropFS4188 is the filesystem of a log that nobody will read.
type dropFS4188 struct{ osWALFS }

func (dropFS4188) DropsLog() nolog.Answer { return true }

// files4188 returns the name and content of every file of the log.
func files4188(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the test directory
		out[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestDroppedLog_4188: a writer whose log nobody will read builds no record and writes no byte. Its positions rise, each is
// handed out once and is durable at once, credits never wait, a checkpoint goes through all its
// steps, and a closed writer refuses.
func TestDroppedLog_4188(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := t.TempDir()
	w, err := OpenFSWithOptions(dropFS4188{}, filepath.Join(dir, "wal"), Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes})
	if err != nil {
		t.Fatal(err)
	}
	if w.pl.ring != nil {
		t.Error("the writer has a buffer")
	}
	before := files4188(t, dir)
	build := func(int64) ([]byte, error) {
		t.Error("a record was built")
		return nil, errors.New("not to be called")
	}
	const goroutines, each = 8, 2000
	lsns := make([][]int64, goroutines)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			var c Credits
			for range each {
				// More in all than the buffer would hold, and never given back.
				if err := w.AcquireCredits(ctx, &c, 1<<10); err != nil {
					t.Error(err)
					return
				}
				start := w.InsertPos()
				lsn, err := w.AppendRecordFPIWith(&c, build)
				if err != nil {
					t.Error(err)
					return
				}
				if lsn <= start {
					t.Errorf("record ends at %d, begun at or after %d", lsn, start)
				}
				if d := w.DurablePos(); d < lsn {
					t.Errorf("record ends at %d, durable to %d", lsn, d)
				}
				if err := w.EnsureDurable(uint64(lsn)); err != nil {
					t.Error(err)
				}
				if err := w.SyncCtx(ctx); err != nil {
					t.Error(err)
				}
				lsns[g] = append(lsns[g], lsn)
			}
			w.ReleaseCredits(&c)
			if c.Bytes() != 0 {
				t.Errorf("%d bytes of credits left", c.Bytes())
			}
		})
	}
	for range 20 { // checkpoints beside them
		p0, err := w.BeginCheckpoint()
		if err != nil {
			t.Fatal(err)
		}
		end, err := w.AppendRecordFPIWith(nil, build)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.MarkCheckpoint(p0, end); err != nil {
			t.Fatal(err)
		}
		if got := w.Control().CheckpointRedoPos; got != uint64(p0) {
			t.Fatalf("redo position %d, want %d", got, p0)
		}
		if _, err := w.ReclaimSegments(); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	all := slices.Sorted(slices.Values(slices.Concat(lsns...)))
	if n := len(slices.Compact(all)); n != goroutines*each {
		t.Errorf("%d different positions for %d records", n, goroutines*each)
	}
	if err := w.EnsureDurable(uint64(w.InsertPos()) + 1); !errors.Is(err, ErrLSNBeyondLog) {
		t.Errorf("a position past the end: %v, want ErrLSNBeyondLog", err)
	}
	if err := w.EnsureDurable(math.MaxUint64); !errors.Is(err, ErrLSNBeyondLog) {
		t.Errorf("a position that is none: %v, want ErrLSNBeyondLog", err)
	}
	if s := w.Stats(); s.Frames != 0 || s.Bytes != 0 {
		t.Errorf("%d frames and %d bytes logged, want none", s.Frames, s.Bytes)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	after := files4188(t, dir)
	for p, b := range after {
		if old, ok := before[p]; !ok || old != b {
			t.Errorf("%s was written", p)
		}
	}
	if len(after) != len(before) {
		t.Errorf("%d files, %d before", len(after), len(before))
	}
	if _, err := w.AppendRecordFPIWith(nil, build); !errors.Is(err, ErrWriterClosed) {
		t.Errorf("append to a closed writer: %v", err)
	}
	if err := w.AcquireCredits(context.Background(), new(Credits), 1); !errors.Is(err, ErrWriterClosed) {
		t.Errorf("credits of a closed writer: %v", err)
	}
}

// boolFS4188 is a filesystem of a caller with a method of the same name.
type boolFS4188 struct{ osWALFS }

func (boolFS4188) DropsLog() bool { return true }

// TestOnlyTheModuleDropsTheLog_4188: a method of another type does not switch off the log.
func TestOnlyTheModuleDropsTheLog_4188(t *testing.T) {
	testfw.Begin(t)
	if _, ok := any(boolFS4188{}).(logDropper); ok {
		t.Fatal("a filesystem from outside can switch off the log")
	}
	if _, ok := any(dropFS4188{}).(logDropper); !ok {
		t.Fatal("the test proves nothing: no filesystem can")
	}
}
