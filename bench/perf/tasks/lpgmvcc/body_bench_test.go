package lpgmvcc

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// BenchmarkNodeCreateBody (rmp #3285) compares what one measured NodeCreate
// execution runs with the bare kernel: "bare" is Session.ApplyVersionedCtx
// with a transaction that writes the node, its label and its property through
// Graph.Writer, the key and value built outside the timer; "body" is the
// NodeCreate task's Do, with its planning (SetupWorker's work), Verify and
// Teardown outside the timer. Before #3285 the body also formatted the key,
// built the closure and the digest, read the failure property and added to
// shared counters inside the timer. Each reports "timed-ns/op": the mean time
// of the measured call alone, read with two clock readings around it, as the
// engine times Do. Compare with benchstat: body must match bare within noise.
func BenchmarkNodeCreateBody(b *testing.B) {
	ctx := context.Background()
	b.Run("bare", func(b *testing.B) {
		s, err := open(ctx, 1<<10, 4, false)
		if err != nil {
			b.Fatal(err)
		}
		defer s.Close()
		sess := s.g.NewSession()
		var k string
		var v int64
		tx := func(tx lpg.WriteTx) error {
			wv := s.g.Writer(tx)
			err := errors.Join(wv.AddNode(k), wv.SetNodeLabel(k, labelCreated), wv.SetNodeProperty(k, propV, lpg.Int64Value(v)))
			if err == nil {
				err = tx.Err()
			}
			if err != nil {
				tx.Abandon()
			}
			return err
		}
		var timed time.Duration
		for i := 0; b.Loop(); i++ {
			w := perf.Worker{Width: 1, Iter: int64(i)}
			k, v = fmt.Sprintf("c%d.%d/%d.%d", 0, w.Index, w.Width, w.Iter), value(0, w, 0)
			t0 := time.Now()
			err := sess.ApplyVersionedCtx(ctx, tx)
			timed += time.Since(t0)
			if err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(timed.Nanoseconds())/float64(b.N), "timed-ns/op")
	})
	b.Run("body", func(b *testing.B) {
		s, err := open(ctx, 1<<10, 4, false)
		if err != nil {
			b.Fatal(err)
		}
		defer s.Close()
		sess := s.g.NewSession()
		f := &family{}
		t := &writeTask{f: f, keys: keysDisjoint, nodes: 1, plan: f.nodeCreate, inject: true}
		var timed time.Duration
		for i := 0; b.Loop(); i++ {
			w := perf.Worker{Width: 1, Iter: int64(i)}
			if err := t.prepare(s, sess, w, 0, false); err != nil {
				b.Fatal(err)
			}
			t0 := time.Now()
			res, err := t.do(ctx, nil, w)
			timed += time.Since(t0)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := t.verify(ctx, nil, w, res); err != nil {
				b.Fatal(err)
			}
			if err := t.teardown(ctx, nil, res); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(timed.Nanoseconds())/float64(b.N), "timed-ns/op")
	})
}
