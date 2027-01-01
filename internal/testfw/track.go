package testfw

import (
	"io"
	"runtime/debug"
)

// trackedItem is one resource registered by [Env.CloseAfter] or
// [Env.RequireClosed], with the stack of its registration.
type trackedItem struct {
	closer   io.Closer   // CloseAfter
	what     string      // RequireClosed
	isClosed func() bool // RequireClosed
	stack    []byte
}

// CloseAfter closes c when the test ends, after the test's own cleanups, and
// fails the test, with the stack of this call, when Close returns an error.
func (e *Env) CloseAfter(c io.Closer) {
	e.tracked = append(e.tracked, trackedItem{closer: c, stack: debug.Stack()})
}

// RequireClosed fails the test, with the stack of this call, when isClosed
// reports false at test end, after the test's own cleanups. what names the
// resource in the failure.
func (e *Env) RequireClosed(what string, isClosed func() bool) {
	e.tracked = append(e.tracked, trackedItem{what: what, isClosed: isClosed, stack: debug.Stack()})
}

// checkTracked closes and checks the tracked resources in reverse order of
// registration.
func (e *Env) checkTracked() {
	for i := len(e.tracked) - 1; i >= 0; i-- {
		it := e.tracked[i]
		if it.closer != nil {
			if err := it.closer.Close(); err != nil {
				e.t.Errorf("testfw: closing %T registered with CloseAfter: %v\nregistered at:\n%s", it.closer, err, it.stack)
			}
			continue
		}
		if !it.isClosed() {
			e.t.Errorf("testfw: %s is still open at test end\nregistered at:\n%s", it.what, it.stack)
		}
	}
}
