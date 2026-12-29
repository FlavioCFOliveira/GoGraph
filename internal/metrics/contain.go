package metrics

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// maxPanicStack bounds the goroutine stack a contained panic records.
const maxPanicStack = 8 << 10

// goexit is the value that [Ended] gives for runtime.Goexit.
const goexit = "runtime.Goexit in code of the host"

// Ended returns what ended the work of a goroutine that the library owns: r, the value that the
// deferred function recovered; or, when there is none and the work has not returned either, a text
// that names runtime.Goexit, which recover does not report (rmp #4150). It returns nil when the
// work has returned. The caller sets returned as the last act of the work:
//
//	returned := false
//	defer func() {
//		if r := metrics.Ended(recover(), returned); r != nil {
//			err := metrics.Contained(r, counter, cause)
//			...
//		}
//	}()
//	work()
//	returned = true
//
// Nothing stops a Goexit: the goroutine ends when its deferred functions have run.
func Ended(r any, returned bool) any {
	if r == nil && !returned {
		return goexit
	}
	return r
}

// Contained reports a panic r, or the Goexit that [Ended] found, that a goroutine owned by the library has
// recovered, as CLAUDE.md "Failure handling" allows: to log it, count it and
// terminate cleanly (sprint 382 D653). It logs r and the goroutine's stack (at
// most 8 KiB) through slog.Default at error level, increments counter by one
// on the current backend, and returns an error wrapping cause that carries r
// and the stack, for the goroutine's fail-stop record. The caller then fails
// its component and lets the goroutine exit.
//
// The backend and the log handler may be the source of the panic being
// reported, so a panic or a Goexit of either is discarded here: the goroutine must
// not crash the process while reporting, and the caller must get to its fail-stop. Call it from the deferred function
// that recovered r, so that the stack is the panicking one.
func Contained(r any, counter string, cause error) error {
	stack := debug.Stack()
	if len(stack) > maxPanicStack {
		stack = stack[:maxPanicStack]
	}
	err := fmt.Errorf("%w: %v\n%s", cause, r, stack)
	Report(func() {
		slog.Default().Error("gograph: a library goroutine panicked; its component has stopped",
			slog.String("counter", counter), slog.Any("panic", r), slog.String("stack", string(stack)))
	})
	Report(func() { IncCounter(counter, 1) })
	return err
}

// Report runs fn, which tells the host of a panic already contained, and discards a panic that
// it raises. fn has a goroutine of its own, so that a runtime.Goexit in it does
// not end the caller, who waits for it.
func Report(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }() // see the doc comment: a report of an already-contained panic
		fn()
	}()
	<-done
}
