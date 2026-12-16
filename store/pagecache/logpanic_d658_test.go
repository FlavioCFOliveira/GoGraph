package pagecache

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// logpanic_d658_test.go — sprint 382 D658 safety net: a panic inside
// PageLogger.LogWith, after the caller applied its change and before the
// record's LSN was stamped, fail-stops the Pager, so the unlogged change is
// never written back and write-back never waits on the latches the
// panicking caller may still hold.

const d658PanicValue = "injected page-logging panic (D658)"

// d658PanicLog applies a change to frame f (exclusively latched by the
// caller) through e.change with the logger's fault armed, and returns the
// value of the panic LogWith raised, or nil.
func d658PanicLog(t *testing.T, e *t3479Env, f uint32) (r any) {
	t.Helper()
	fault := func() { panic(d658PanicValue) }
	e.log.logFault.Store(&fault)
	defer e.log.logFault.Store(nil)
	defer func() { r = recover() }()
	var buf LogBuffer
	_, _ = e.change(t, &buf, nil, f, 42, false) // a panic is the expected outcome
	return nil
}

func TestD658LogPanicStopsWriteBack(t *testing.T) {
	cases := []struct {
		name    string
		release bool // the panicking caller released its latch (a deferred release)
	}{
		{"latch released by the caller", true},
		{"latch left held by the caller", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := t3479NewEnv(t, 4, func(w *wal.Writer) WALGate { return w })
			e.log.StopPagerOnPanic(e.pager)
			ctx := context.Background()
			f, err := e.pager.NewPage(ctx, pagefile.FileKindNodes, 1)
			if err != nil {
				t.Fatal(err)
			}
			if r := d658PanicLog(t, e, f); r != d658PanicValue {
				t.Fatalf("LogWith raised %v, want the injected panic", r)
			}
			if c.release {
				e.frames.ExclusiveRelease(f)
			} else {
				t.Cleanup(func() { e.frames.ExclusiveRelease(f) })
			}
			// Write-back, as the checkpoint and Close run it, refuses at once:
			// it neither writes the unlogged change nor waits on the latch.
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			werr := e.pager.WriteBack(wctx, f)
			if n := e.file.writes.Load(); n != 0 {
				t.Fatalf("%d page write(s) reached the data file: an unlogged change was written back", n)
			}
			if !errors.Is(werr, ErrFailed) {
				t.Fatalf("WriteBack = %v, want the Pager's fail-stop error", werr)
			}
			if err := e.pager.Err(); !errors.Is(err, ErrFailed) || !errors.Is(err, pagefile.ErrStoreUnavailable) {
				t.Fatalf("Pager.Err() = %v, want the fail-stop (ErrFailed, ErrStoreUnavailable)", err)
			}
			done := make(chan error, 1)
			go func() { done <- e.pager.Close() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("Pager.Close: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Pager.Close did not complete")
			}
		})
	}
}
