package exec

// worker_panic.go: a panic of a parallel leaf's worker ends the statement, not the process (rmp #4117).

import (
	"context"
	"fmt"
	"runtime/debug"
	"runtime/pprof"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// metricWorkerPanics counts the panics recovered in workers. It also counts one that nobody
// asks for any more, because the leaf was closed before its next row was read.
const metricWorkerPanics = "cypher.parallel.worker.panics"

// WorkerPanic is the value of the panic by which a parallel leaf hands a panic of one of its
// workers to the goroutine that reads the leaf. It is immutable and safe for concurrent use.
type WorkerPanic struct {
	// Value is what the worker panicked with.
	Value any
	// Stack is the stack of the worker at its panic.
	Stack []byte
}

// String returns the text of the value the worker panicked with.
func (p *WorkerPanic) String() string { return fmt.Sprint(p.Value) }

// panicTrap takes the first panic of the workers of one run of a leaf to the goroutine that
// reads the leaf. The workers share it; [panicTrap.rethrow] is for that goroutine. The zero
// trap, of a run without workers, never holds a panic.
type panicTrap struct {
	cancel context.CancelFunc // stops the other workers of the run
	once   sync.Once
	first  *WorkerPanic // written before died is closed
	died   chan struct{}
}

// newPanicTrap returns the trap of a run whose workers cancel stops.
func newPanicTrap(cancel context.CancelFunc) *panicTrap {
	return &panicTrap{cancel: cancel, died: make(chan struct{})}
}

// run runs work under the pprof labels given. A panic of work, or its runtime.Goexit, is kept
// and the other workers are stopped; it is kept before they are, so whoever sees the effect of
// the stop also finds the panic.
func (t *panicTrap) run(ctx context.Context, labels pprof.LabelSet, work func(context.Context)) {
	returned := false
	defer func() {
		v := recover()
		if returned {
			return
		}
		if v == nil {
			v = "runtime.Goexit in a worker"
		}
		stack := debug.Stack()
		t.once.Do(func() {
			t.first = &WorkerPanic{Value: v, Stack: stack}
			close(t.died)
		})
		t.cancel()
		defer func() { _ = recover() }() // the metrics backend of the host may be what panics
		metrics.IncCounter(metricWorkerPanics, 1)
	}()
	pprof.Do(ctx, labels, work)
	returned = true
}

// rethrow panics with the [WorkerPanic] of the run, if it has one. The leaf calls it where it
// takes what its workers made: after it has joined them, or before it believes an error or the
// end of the rows, either of which may only be the effect of the stop. Close does not call it.
func (t *panicTrap) rethrow() {
	select {
	case <-t.died:
		panic(t.first)
	default:
	}
}
