package concurrency

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	internalmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
	"github.com/FlavioCFOliveira/GoGraph/metrics"
)

// swapMetric is the counter the emitters increment; no other code emits it.
const swapMetric = "internal/testfw/battery/concurrency.swap"

// countingBackend counts swapMetric deltas. With dropEvery > 0 it drops
// every dropEvery-th delta: the broken variant of the detector test.
type countingBackend struct {
	dropEvery uint64
	seen      atomic.Uint64
	count     atomic.Uint64
}

func (b *countingBackend) IncCounter(name string, delta uint64) {
	if name != swapMetric {
		return
	}
	if b.dropEvery > 0 && b.seen.Add(1)%b.dropEvery == 0 {
		return
	}
	b.count.Add(delta)
}

func (*countingBackend) ObserveLatency(string, time.Duration) {}

func (*countingBackend) SetGauge(string, float64) {}

// runSwap emits swapMetric from concurrent emitters while swappers install
// fresh backends through the public metrics.SetBackend, and returns the
// number of deltas emitted and the number counted across every backend.
// Goroutines run, round-robin, emitter, swapper, emitter, emitter.
func runSwap(t *testing.T, env *testfw.Env, level, ops int, dropEvery uint64) (emitted, counted uint64) {
	t.Helper()
	t.Cleanup(func() { metrics.SetBackend(nil) })
	first := &countingBackend{dropEvery: dropEvery}
	metrics.SetBackend(first)
	emits := make([]uint64, level)                 // goroutine i writes only [i]
	installed := make([][]*countingBackend, level) // goroutine i writes only [i]
	emitter := func(_ context.Context, g *stress.Goroutine) error {
		for range g.Ops {
			if g.Stopped() {
				break
			}
			internalmetrics.IncCounter(swapMetric, 1)
			emits[g.Index]++
		}
		return nil
	}
	swapper := func(_ context.Context, g *stress.Goroutine) error {
		for range g.Ops/16 + 1 {
			if g.Stopped() {
				break
			}
			b := &countingBackend{dropEvery: dropEvery}
			metrics.SetBackend(b)
			installed[g.Index] = append(installed[g.Index], b)
		}
		return nil
	}
	stress.Run(t, env, stress.Config{
		Workers: []stress.Worker{emitter, swapper, emitter, emitter},
		Ops:     ops,
		Levels:  []int{level},
	})
	metrics.SetBackend(nil)
	counted = first.count.Load()
	for _, bs := range installed {
		for _, b := range bs {
			counted += b.count.Load()
		}
	}
	for _, n := range emits {
		emitted += n
	}
	return emitted, counted
}

// TestMetricsBackendSwapLosesNothing requires every counter delta emitted
// during concurrent backend swaps to land in exactly one backend, at every
// level.
func TestMetricsBackendSwapLosesNothing(t *testing.T) {
	env := testfw.Begin(t)
	ops := testfw.AtLeast(env.Rand(), 4000)
	for _, level := range stress.Levels(env) {
		t.Run(fmt.Sprintf("level=%d", level), func(t *testing.T) {
			env := testfw.Begin(t)
			emitted, counted := runSwap(t, env, level, ops, 0)
			if emitted == 0 || counted != emitted {
				t.Fatalf("emitted %d deltas, backends counted %d", emitted, counted)
			}
		})
	}
}

// TestMetricsSwapDetectorFires requires the comparison to report a loss for a
// backend that drops every seventh delta.
func TestMetricsSwapDetectorFires(t *testing.T) {
	env := testfw.Begin(t)
	emitted, counted := runSwap(t, env, stress.MaxShortLevel, 2000, 7)
	if counted >= emitted {
		t.Fatalf("a dropping backend went undetected: emitted %d, counted %d", emitted, counted)
	}
}
