package paged_test

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// goexit4147 ends the goroutine at the call number at of the code of the host: of its metrics
// backend, of the context it passes, and of the test hooks of the commit.
type goexit4147 struct {
	context.Context              //nolint:containedctx // it is a context
	me              atomic.Int64 // the goroutine it is armed for, 0 for none
	at              atomic.Int64
	fired           atomic.Bool
}

func (g *goexit4147) call() {
	if g.me.Load() == goid4147() && g.at.Add(-1) == 0 {
		g.fired.Store(true)
		runtime.Goexit()
	}
}
func (g *goexit4147) Err() error                           { g.call(); return g.Context.Err() }
func (g *goexit4147) Done() <-chan struct{}                { g.call(); return g.Context.Done() }
func (g *goexit4147) IncCounter(string, uint64)            { g.call() }
func (g *goexit4147) ObserveLatency(string, time.Duration) { g.call() }
func (g *goexit4147) SetGauge(string, float64)             { g.call() }

// goid4147 is the number of the calling goroutine.
func goid4147() (n int64) {
	var b [32]byte
	for _, c := range b[len("goroutine "):runtime.Stack(b[:], false)] {
		if c < '0' || c > '9' {
			break
		}
		n = 10*n + int64(c-'0')
	}
	return n
}

// TestGoexitInACommit_4147: the code of the host ends the goroutine (runtime.Goexit) at each of its
// calls during a commit or a rollback, in turn. The transaction ends, the later commits do not wait
// for it, and the graph closes. Where it is not known whether the record of the commit is durable, the
// store stops instead, and refuses them at once; which call that is depends on the host.
func TestGoexitInACommit_4147(t *testing.T) {
	testfw.Begin(t)
	g := &goexit4147{Context: t.Context()}
	metrics.SetBackend(g)
	defer metrics.SetBackend(nil)
	hook := func(uint64, uint64) { g.call() }
	for name, end := range map[string]func(tx *paged.Tx[int, int64]) error{
		"commit":   func(tx *paged.Tx[int, int64]) error { return tx.Commit(g) },
		"rollback": func(tx *paged.Tx[int, int64]) error { return tx.Rollback(g) },
	} {
		open := func() *paged.Graph[int, int64] {
			pg, err := paged.OpenInMemory(t.Context(), intConfig(), &paged.Options{CommitHooks: &commithold.Hooks{AfterDurable: hook, AfterPublish: hook}})
			if err != nil {
				t.Fatal(err)
			}
			return pg
		}
		pg := open()
		k := 1
		for ; ; k++ {
			tx, err := pg.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := tx.CreateKeyedNode(t.Context(), -k, []string{"L"}, nil); err != nil {
				t.Fatal(err)
			}
			g.fired.Store(false)
			g.at.Store(int64(k))
			returned := false
			done := make(chan struct{})
			go func() {
				defer close(done)
				g.me.Store(goid4147())
				defer g.me.Store(0)
				err := end(tx)
				returned = true
				if err != nil {
					t.Errorf("%s: %v", name, err)
				}
			}()
			select {
			case <-done:
			case <-time.After(commitPanicBound):
				t.Fatalf("%s, call %d: it does not end", name, k)
			}
			if returned == g.fired.Load() {
				t.Fatalf("%s, call %d: returned %v, ended by the host %v", name, k, returned, !returned)
			}
			state := tx.CommitState()
			if errors.Is(state, paged.ErrCommitUnknown) {
				if _, err := pg.Begin(t.Context()); !errors.Is(err, pagefile.ErrStoreUnavailable) {
					t.Fatalf("%s, call %d: a transaction after the stop: %v, want ErrStoreUnavailable", name, k, err)
				}
				_ = closeBounded(pg) // the error is the cause of the stop
				t.Logf("%s, call %d: not known whether the record is durable, the store stopped", name, k)
				pg = open()
				continue
			}
			commitKeyed(t, pg, k) // it waits for ever behind a commit that never ends
			if there := keyVisible(t, pg, -k); there != (state != nil) || there && name == "rollback" {
				t.Errorf("%s, call %d: CommitState %v, and the node is there: %v", name, k, state, there)
			}
			if returned {
				break
			}
		}
		if err := closeBounded(pg); err != nil {
			t.Errorf("%s: close: %v", name, err)
		}
		t.Logf("%s: %d calls of the host", name, k-1)
		if k < 3 {
			t.Errorf("%s: only %d calls of the host", name, k-1)
		}
	}
}
