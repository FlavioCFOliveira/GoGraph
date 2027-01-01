package paged_test

// writes_refused_3959_test.go — a snapshot that cannot be revoked still stops the
// writers in the end. The host sees it: Health says that writes are refused, which
// bound is used up and for how long the oldest snapshot has held purge back, the
// refusal says the same, and gauges show it before (rmp #3959).

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Not parallel: it installs the metrics backend of the process.
func TestHealthReportsRefusedWrites(t *testing.T) {
	type graph = paged.Graph[int, float64]
	type tx = paged.Tx[int, float64]
	for _, c := range []struct {
		name  string
		opts  paged.Options
		value int // bytes of the value each write sets
		want  error
		bound string
	}{
		{"commit-status rings", paged.Options{Streams: 1}, 8, mvcc.ErrNoUndoStream, "commit-status rings"},
		{"undo space", paged.Options{Streams: 32, UndoSpaceLimit: 1 << 20, MaxTxUndoBytes: 1 << 19}, 500, undo.ErrUndoSpace, "undo space"},
	} {
		t.Run(c.name, func(t *testing.T) {
			testfw.Begin(t)
			gauges := &gauges3948{}
			metrics.SetBackend(gauges)
			t.Cleanup(func() { metrics.SetBackend(nil) })
			ctx := t.Context()
			g, err := paged.OpenInMemory[int, float64](ctx, paged.Config[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()}, &c.opts)
			if err != nil {
				t.Fatal(err)
			}
			defer close3959(t, g)
			var id uint64
			if err := g.Update(ctx, func(x *tx) (err error) { id, _, err = x.MergeNode(ctx, 1); return err }); err != nil {
				t.Fatal(err)
			}
			if err := g.Health(); err != nil {
				t.Fatalf("Health of a new store: %v", err)
			}
			write := func(g *graph, n int) error {
				return g.Update(ctx, func(x *tx) error {
					return x.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat(string(rune('a'+n%26)), c.value)))
				})
			}
			// An explicit transaction that only read: a silent client of a server.
			idle, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var refused error
			for n := 0; refused == nil; n++ {
				if n > 10_000 {
					t.Fatal("no write was refused")
				}
				refused = write(g, n)
			}
			if !errors.Is(refused, c.want) || !strings.Contains(refused.Error(), "the oldest snapshot has held purge back for") {
				t.Errorf("refusal: %v, want %v with the age of the oldest snapshot", refused, c.want)
			}
			herr := g.Health()
			if !errors.Is(herr, paged.ErrWritesRefused) || errors.Is(herr, paged.ErrDegraded) {
				t.Fatalf("Health = %v, want ErrWritesRefused alone", herr)
			}
			for _, part := range []string{c.bound, "the oldest snapshot has held purge back for"} {
				if !strings.Contains(herr.Error(), part) {
					t.Errorf("Health = %q does not name %q", herr, part)
				}
			}
			comp := g.Components()
			comp.Purger.PublishMetrics()
			if st := comp.Purger.Stats(); st.HeldFor <= 0 || st.HeldCommits == 0 {
				t.Errorf("purge %+v, want the time and the commits the snapshot holds", st)
			}
			for _, name := range []string{"undo.purge.held_seconds", "undo.purge.held_commits", "lpg.mvcc.rings.entries", "lpg.mvcc.rings.capacity", "lpg.mvcc.snapshots.active"} {
				if gauges.get(name) <= 0 {
					t.Errorf("gauge %s = %v, want it above 0", name, gauges.get(name))
				}
			}
			if err := idle.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(20 * time.Second); g.Health() != nil; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("Health after the transaction ended: %v", g.Health())
				}
			}
			if err := write(g, 0); err != nil {
				t.Errorf("write after the transaction ended: %v", err)
			}
			for deadline := time.Now().Add(20 * time.Second); comp.Purger.Stats().HeldFor != 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("no snapshot is open, and purge reports one: %+v", comp.Purger.Stats())
				}
			}
		})
	}
}
