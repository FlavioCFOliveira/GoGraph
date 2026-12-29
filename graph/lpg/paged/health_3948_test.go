package paged_test

// Regression tests of rmp #3948: one failed page read stopped purge for good. The undo
// space filled up, every write failed with ErrUndoSpace, and neither an error nor a
// moving gauge told the host why.

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// gauges3948 is a metrics backend that keeps the last value of each gauge.
type gauges3948 struct{ m sync.Map }

func (g *gauges3948) IncCounter(string, uint64)            {}
func (g *gauges3948) ObserveLatency(string, time.Duration) {}
func (g *gauges3948) SetGauge(name string, v float64)      { g.m.Store(name, v) }
func (g *gauges3948) get(name string) float64 {
	v, _ := g.m.Load(name)
	f, _ := v.(float64)
	return f
}

// broken3948 fails the next page reads of the purge goroutine: left of them.
type broken3948 struct{ left, hits atomic.Int64 }

// onPurge reports whether the caller is the purge goroutine.
func onPurge() bool {
	buf := make([]byte, 16<<10)
	return strings.Contains(string(buf[:runtime.Stack(buf, false)]), "(*Purger).run(")
}

func open3948(t *testing.T, env *testfw.Env, limit int64) (*store.Opened[int, int64], *broken3948) {
	t.Helper()
	b := &broken3948{}
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	c.FailOn(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindRead && b.left.Load() > 0 && onPurge() {
			b.left.Add(-1)
			b.hits.Add(1)
			return syscall.EIO
		}
		return nil
	})
	o, err := store.OpenPaged(filepath.Join(env.TempDir(), "db"), intStoreOptions(), &paged.Options{
		FS: c.PageFS(pagefile.NewOSFS(nil)), PageCacheBytes: paged.MinPageCacheBytes, Streams: 2, NoSync: true,
		UndoSpaceLimit: limit, MaxTxUndoBytes: limit / 2, UndoRetentionBytes: -1,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b.left.Store(0)
		if err := closeOpened(t, o); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	if err := o.Health(); err != nil {
		t.Fatalf("Health of a new store: %v", err)
	}
	return o, b
}

func await3948(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s", what)
		}
	}
}

// fill3948 creates n nodes with an indexed property and returns their ids.
func fill3948(t *testing.T, g *paged.Graph[int, int64], n int) []uint64 {
	t.Helper()
	ctx := t.Context()
	ids := make([]uint64, n)
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
		for i := range ids {
			if ids[i], err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.StringValue(strings.Repeat("v", 500))}, {Key: "n", Value: value.Int64Value(0)}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

// write3948 changes every node once.
func write3948(t *testing.T, g *paged.Graph[int, int64], ids []uint64, v int) error {
	ctx := t.Context()
	return g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for _, id := range ids {
			if err := tx.SetNodeProperty(ctx, id, "n", value.Int64Value(int64(v))); err != nil {
				return err
			}
		}
		return nil
	})
}

// TestPurgeSurvivesFailedReads fails the page reads of purge:
// once, and for as long as it takes to fill the undo space. Not parallel: it installs
// the metrics backend of the process.
func TestPurgeSurvivesFailedReads(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int64
	}{{"one read", 1}, {"every read", 1 << 40}} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			gauges := &gauges3948{}
			metrics.SetBackend(gauges)
			t.Cleanup(func() { metrics.SetBackend(nil) })
			const limit = 4 << 20
			o, b := open3948(t, env, limit)
			g := o.Paged()
			ids := fill3948(t, g, 300)
			hold := g.BeginRead() // keeps the history, so that its pages leave the cache
			for v := range 8 {
				if err := write3948(t, g, ids, v); err != nil {
					t.Fatal(err)
				}
			}
			b.left.Store(tc.n)
			g.EndRead(hold)
			p := g.Components().Purger
			await3948(t, "a failed read of purge", func() bool { return b.hits.Load() > 0 })
			if tc.n > 1 {
				await3948(t, "Health reports purge", func() bool { return o.Health() != nil })
				if err := o.Health(); !errors.Is(err, store.ErrDegraded) || errors.Is(err, store.ErrStoreUnavailable) || !strings.Contains(err.Error(), "purge") {
					t.Errorf("Health while purge fails: %v", err)
				}
				var err error
				for v := 0; err == nil && v < 1000; v++ {
					err = write3948(t, g, ids, v)
				}
				if !errors.Is(err, undo.ErrUndoSpace) || !strings.Contains(err.Error(), "purge keeps failing") {
					t.Errorf("writes at the limit: %v", err)
				}
				p.PublishMetrics()
				if live, want := gauges.get("undo.space.live_bytes"), float64(g.Components().Undo.LiveUndoBytes()); live != want || gauges.get("undo.purge.failing") != 1 {
					t.Errorf("live_bytes %v, want %v; failing %v, want 1", live, want, gauges.get("undo.purge.failing"))
				}
				b.left.Store(0)
			}
			await3948(t, "purge goes on", func() bool { p.Notify(); return p.Stats().History == 0 && p.Retrying() == nil })
			if err := errors.Join(o.Health(), p.Err()); err != nil {
				t.Errorf("Health after the failure has passed: %v", err)
			}
			// Writes of more than the undo space holds: purge frees it. The writer waits until it
			// has, as it may be the faster of the two and is refused then, which is no failure.
			c := g.Components()
			from := c.Undo.Stats().Bytes
			for v := 0; c.Undo.Stats().Bytes-from < 2*limit; v++ {
				await3948(t, "purge frees the undo space", func() bool { p.Notify(); return c.Undo.LiveUndoBytes() < limit/2 })
				if err := write3948(t, g, ids, v); err != nil {
					t.Fatalf("write %d after the failure has passed: %v", v, err)
				}
			}
			p.PublishMetrics()
			if f := gauges.get("undo.purge.failing"); f != 0 {
				t.Errorf("undo.purge.failing = %v, want 0", f)
			}
		})
	}
}

// TestHealthOfStoppedStore: Health reports a stopped and a closed store.
func TestHealthOfStoppedStore(t *testing.T) {
	testfw.Begin(t)
	o, ffs := openFaulty(t, seedStore(t, 3))
	ffs.armWrite(true)
	_ = o.Paged().Components().Checkpoint.RunOnce(t.Context()) // may have nothing to write
	if err := o.Paged().Update(t.Context(), func(tx *paged.Tx[int, int64]) error { _, err := tx.CreateNode(t.Context(), nil, nil); return err }); err == nil {
		_ = o.Paged().Components().Checkpoint.RunOnce(t.Context()) // fails and stops the store
	}
	if err := o.Health(); !errors.Is(err, store.ErrStoreUnavailable) || errors.Is(err, store.ErrDegraded) {
		t.Errorf("Health of a stopped store: %v", err)
	}
	ffs.armWrite(false)
	_ = closeOpened(t, o) // a stopped store may report its cause
	if o.Health() == nil {
		t.Error("Health of a closed store: nil")
	}
}
