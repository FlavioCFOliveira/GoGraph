package cypher_test

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	internalmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// brokenBackend is a metrics backend of a host that panics at every call.
type brokenBackend struct{}

func (brokenBackend) IncCounter(name string, _ uint64)            { panic("host: " + name) }
func (brokenBackend) ObserveLatency(name string, _ time.Duration) { panic("host: " + name) }
func (brokenBackend) SetGauge(name string, _ float64)             { panic("host: " + name) }

// TestBrokenMetricsBackend_4147: the metrics backend of the host panics at every call. Every way to
// commit still reports its commit, transactions that are opened are ended, and the store closes.
func TestBrokenMetricsBackend_4147(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	metrics.SetBackend(brokenBackend{})
	defer metrics.SetBackend(nil)
	o, eng := portDOpen(t, t.TempDir())
	g := o.Graph()
	label := func(tx lpg.WriteTx, key string) error {
		return errors.Join(g.Writer(tx).AddNode(key), g.Writer(tx).SetNodeLabel(key, "X"))
	}
	ways := map[string]func(ctx context.Context, e *cypher.Engine) error{
		"Engine.RunAny": func(ctx context.Context, e *cypher.Engine) error {
			return failed4147(e.RunAny(ctx, "CREATE (n:X) RETURN n", nil))
		},
		"PROFILE": func(ctx context.Context, e *cypher.Engine) error {
			return failed4147(e.RunInTx(ctx, "PROFILE CREATE (n:X) RETURN n", nil))
		},
		"lpg.ApplyVersionedCtx": func(ctx context.Context, _ *cypher.Engine) error {
			return g.ApplyVersionedCtx(ctx, func(tx lpg.WriteTx) error { return label(tx, "a") })
		},
		"lpg.ApplyDurable": func(ctx context.Context, _ *cypher.Engine) error {
			return g.ApplyDurable(ctx, func(tx lpg.WriteTx) error { return label(tx, "b") }, func() error { return nil })
		},
		"lpg.EndVersionedTx": func(context.Context, *cypher.Engine) error {
			tx := g.BeginVersionedTx()
			err := label(tx, "c")
			g.EndVersionedTx(tx)
			return errors.Join(err, tx.Err())
		},
		"txn.Tx.CommitCtx": func(ctx context.Context, _ *cypher.Engine) error {
			return commitTxn4147(ctx, o)
		},
	}
	for name, do := range ways4147 {
		ways[name] = do
	}
	for name, do := range ways {
		before := count4147(t, eng)
		if err := do(t.Context(), eng); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if n := count4147(t, eng) - before; n != 1 {
			t.Errorf("%s: %d nodes are stored, want 1", name, n)
		}
	}
	rtx, err := eng.BeginReadTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := rtx.Commit(); err != nil {
		t.Error(err)
	}
	portDClose(t, o, eng) // it fails when a transaction is still open
}

func commitTxn4147(ctx context.Context, o *store.Opened[string, float64]) error {
	tx, err := o.Store().BeginCtx(ctx)
	if err != nil {
		return err
	}
	if err := errors.Join(tx.AddNode("d"), tx.SetNodeLabel("d", "X")); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.CommitCtx(ctx)
}

// exitBackend leaves the goroutine that armed it at its call number at: with a panic, or with
// runtime.Goexit.
type exitBackend struct {
	me     string
	at     int
	goexit bool
	armed  atomic.Bool
}

func (b *exitBackend) call() {
	if !b.armed.Load() || goroutine4147() != b.me {
		return
	}
	b.at--
	if b.at == 0 {
		b.armed.Store(false)
		if b.goexit {
			runtime.Goexit()
		}
		panic("host")
	}
}
func (b *exitBackend) IncCounter(string, uint64)            { b.call() }
func (b *exitBackend) ObserveLatency(string, time.Duration) { b.call() }
func (b *exitBackend) SetGauge(string, float64)             { b.call() }

func goroutine4147() string {
	var b [32]byte
	n := runtime.Stack(b[:], false)
	return string(b[:n])
}

// TestLeftTransactionIsReleased_4147: the metrics backend panics, or ends the goroutine, at each of
// its calls in the life of a transaction whose caller ends every handle it gets. None stays open:
// the store closes. The backend is installed below metrics.SetBackend, which contains panics.
func TestLeftTransactionIsReleased_4147(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	defer internalmetrics.SetBackend(nil)
	for name, begin := range map[string]func(*cypher.Engine, context.Context) (*cypher.ExplicitTx, error){
		"write": (*cypher.Engine).BeginTx, "read": (*cypher.Engine).BeginReadTx,
	} {
		for _, goexit := range []bool{false, true} {
			o, eng := portDOpen(t, t.TempDir())
			at := 1
			for ; ; at++ {
				b := &exitBackend{at: at, goexit: goexit}
				internalmetrics.SetBackend(b)
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer func() { _ = recover() }() // the panic of the backend
					b.me = goroutine4147()
					b.armed.Store(true)
					tx, err := begin(eng, t.Context())
					if err != nil {
						t.Error(err)
						return
					}
					defer func() { _ = tx.Rollback() }() // ErrTxFinished behind the Commit
					q := "MATCH (n:X) RETURN count(n)"
					if name == "write" {
						q = "CREATE (:X)"
					}
					if _, err := tx.Exec(q, nil); err == nil {
						_ = tx.Commit() // the backend may fail it
					}
				}()
				<-done
				if b.armed.Load() {
					break // the transaction made fewer calls
				}
			}
			internalmetrics.SetBackend(nil)
			t.Logf("%s, Goexit %v: %d calls", name, goexit, at-1)
			if at < 4 {
				t.Errorf("%s: only %d calls of the backend", name, at-1)
			}
			portDClose(t, o, eng)
		}
	}
}

// writeExitBackend ends the goroutine that takes a page for the undo records of a write.
type writeExitBackend struct{}

func (writeExitBackend) IncCounter(name string, _ uint64) {
	if name == "undo.pages.allocated" {
		runtime.Goexit()
	}
}
func (writeExitBackend) ObserveLatency(string, time.Duration) {}
func (writeExitBackend) SetGauge(string, float64)             {}

// TestGoexitInAStatement_4147: the backend ends the goroutine inside a statement of an explicit
// transaction, in the middle of a write, and the caller leaves the handle. As after a panic
// there, the transaction is rolled back, and the store closes. (A statement that creates nodes
// reserves no keys and so does not sync the log since rmp #3015.)
func TestGoexitInAStatement_4147(t *testing.T) {
	testfw.Begin(t)
	defer internalmetrics.SetBackend(nil)
	o, eng := portDOpen(t, t.TempDir())
	tx, err := eng.BeginTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	internalmetrics.SetBackend(writeExitBackend{})
	returned := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = tx.Exec("CREATE (:X)", nil)
		returned = true
	}()
	<-done
	internalmetrics.SetBackend(nil)
	if returned {
		t.Error("the statement took no page for its undo records")
	}
	if n := count4147(t, eng); n != 0 {
		t.Errorf("%d nodes are stored", n)
	}
	portDClose(t, o, eng)
}
