package metrics

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// maxPanicStack bounds the goroutine stack a contained panic records.
const maxPanicStack = 8 << 10

// Contained reports a panic r that a goroutine owned by the library has
// recovered, as CLAUDE.md "Failure handling" allows: to log it, count it and
// terminate cleanly (sprint 382 D653). It logs r and the goroutine's stack (at
// most 8 KiB) through slog.Default at error level, increments counter by one
// on the current backend, and returns an error wrapping cause that carries r
// and the stack, for the goroutine's fail-stop record. The caller then fails
// its component and lets the goroutine exit.
//
// The backend and the log handler may be the source of the panic being
// reported, so a panic either raises here is discarded: the goroutine must
// not crash the process while reporting. Call it from the deferred function
// that recovered r, so that the stack is the panicking one.
func Contained(r any, counter string, cause error) error {
	stack := debug.Stack()
	if len(stack) > maxPanicStack {
		stack = stack[:maxPanicStack]
	}
	err := fmt.Errorf("%w: %v\n%s", cause, r, stack)
	discardPanic(func() {
		slog.Default().Error("gograph: a library goroutine panicked; its component has stopped",
			slog.String("counter", counter), slog.Any("panic", r), slog.String("stack", string(stack)))
	})
	discardPanic(func() { IncCounter(counter, 1) })
	return err
}

// discardPanic runs fn and discards a panic it raises. Only [Contained] uses
// it, for the reports of a panic already contained.
func discardPanic(fn func()) {
	defer func() { _ = recover() }() // see the doc comment: a report of an already-contained panic
	fn()
}
