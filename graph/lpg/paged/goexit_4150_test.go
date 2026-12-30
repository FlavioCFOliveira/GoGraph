package paged_test

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// exit4150 ends the goroutine whose stack holds frame, once, and then again where the end is reported.
type exit4150 struct {
	frame    string
	fired    atomic.Bool
	reported atomic.Int64
}

func (b *exit4150) call(name string) {
	if b.fired.Load() {
		if strings.HasSuffix(name, ".panics") {
			b.reported.Add(1)
			runtime.Goexit()
		}
		return
	}
	buf := make([]byte, 64<<10)
	if strings.Contains(string(buf[:runtime.Stack(buf, false)]), b.frame) && b.fired.CompareAndSwap(false, true) {
		runtime.Goexit()
	}
}
func (b *exit4150) IncCounter(name string, _ uint64)            { b.call(name) }
func (b *exit4150) ObserveLatency(name string, _ time.Duration) { b.call(name) }
func (b *exit4150) SetGauge(string, float64)                    {}

// TestGoexitInTheBackground_4150: the metrics backend ends each kind of background goroutine of the
// store with runtime.Goexit. It is reported, Health names it, the next write is refused, and Close
// ends. Not parallel: it installs the process-wide metrics backend.
func TestGoexitInTheBackground_4150(t *testing.T) {
	for _, c := range []struct {
		name, frame string
		opts        paged.Options
		work        func(t *testing.T, pg *paged.Graph[int, int64], b *exit4150)
	}{
		{name: "purge", frame: "(*Purger).run(", work: func(_ *testing.T, pg *paged.Graph[int, int64], _ *exit4150) {
			pg.Components().Purger.Notify()
		}},
		{name: "checkpoint", frame: "(*Paged).loop(", work: func(t *testing.T, pg *paged.Graph[int, int64], _ *exit4150) {
			ctx, cancel := context.WithTimeout(t.Context(), commitPanicBound)
			defer cancel()
			if err := pg.Components().Checkpoint.TriggerCtx(ctx); err == nil || ctx.Err() != nil {
				t.Errorf("TriggerCtx = %v, want the error of a stopped checkpointer", err)
			}
		}},
		{name: "rollback", frame: "(*RollbackPool).driveContained(", work: func(t *testing.T, pg *paged.Graph[int, int64], _ *exit4150) {
			tx, err := pg.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := tx.CreateKeyedNode(t.Context(), 2, []string{"L"}, nil); err != nil {
				t.Fatal(err)
			}
			ended, cancel := context.WithCancel(t.Context())
			cancel()
			_ = tx.Rollback(ended) // the pool takes it over
		}},
		{name: "write-back", frame: "(*Evictor).writeBack(", opts: paged.Options{PageCacheBytes: 8 << 20, WALFS: faultfs.OSWALFS{}}, work: func(t *testing.T, pg *paged.Graph[int, int64], b *exit4150) {
			tx, err := pg.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			pad := value.StringValue(strings.Repeat("x", 2048))
			for i := 10; i < 20000 && !b.fired.Load() && err == nil; i++ { // more pages than the cache holds
				_, _, err = tx.CreateKeyedNode(t.Context(), i, []string{"L"}, []paged.Property{{Key: "p", Value: pad}})
			}
			ctx, cancel := context.WithTimeout(t.Context(), commitPanicBound)
			defer cancel()
			_ = tx.Rollback(ctx) // the store may have stopped
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			testfw.Begin(t)
			pg, markClosed := openPanicFamily(t, &c.opts)
			commitKeyed(t, pg, 1)
			b := &exit4150{frame: c.frame}
			metrics.SetBackend(b)
			defer metrics.SetBackend(nil)
			c.work(t, pg, b)
			awaitCond(t, "the end of the goroutine", b.fired.Load)
			awaitCond(t, "the report in Health", func() bool { return pg.Health() != nil })
			if err := pg.Health(); !strings.Contains(err.Error(), "runtime.Goexit") {
				t.Errorf("Health = %v, want it to name runtime.Goexit", err)
			}
			if n := b.reported.Load(); n != 1 {
				t.Errorf("counted %d times, want 1", n)
			}
			if _, err := pg.Begin(t.Context()); !errors.Is(err, pagefile.ErrStoreUnavailable) {
				t.Errorf("Begin = %v, want ErrStoreUnavailable", err)
			}
			assertClosesAfterPanic(t, pg, markClosed)
		})
	}
}
