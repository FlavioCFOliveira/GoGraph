package testfw

import (
	"runtime"
	"runtime/debug"
)

// SetGOMAXPROCS sets runtime.GOMAXPROCS(n) for the rest of the test and
// restores the previous value at test end. Like t.Setenv, it panics in a test
// marked [Env.Parallel], because the setting is process-wide.
func (e *Env) SetGOMAXPROCS(n int) {
	e.checkSerial("SetGOMAXPROCS")
	prev := runtime.GOMAXPROCS(n)
	e.globals = append(e.globals, func() { runtime.GOMAXPROCS(prev) })
}

// SetMemoryLimit sets debug.SetMemoryLimit(bytes) for the rest of the test and
// restores the previous limit at test end. It panics in a parallel test.
func (e *Env) SetMemoryLimit(bytes int64) {
	e.checkSerial("SetMemoryLimit")
	prev := debug.SetMemoryLimit(bytes)
	e.globals = append(e.globals, func() { debug.SetMemoryLimit(prev) })
}

// SetGCPercent sets debug.SetGCPercent(p) for the rest of the test and
// restores the previous value at test end. It panics in a parallel test.
func (e *Env) SetGCPercent(p int) {
	e.checkSerial("SetGCPercent")
	prev := debug.SetGCPercent(p)
	e.globals = append(e.globals, func() { debug.SetGCPercent(prev) })
}

// checkSerial panics when the test is parallel: a process-global change would
// leak into the tests running concurrently.
func (e *Env) checkSerial(what string) {
	if e.parallel {
		panic("testfw: Env." + what + " called after Env.Parallel; process globals cannot change in parallel tests")
	}
}

// restoreGlobals is the first framework cleanup: it undoes the process-global
// changes in reverse order.
func (e *Env) restoreGlobals() {
	for i := len(e.globals) - 1; i >= 0; i-- {
		e.globals[i]()
	}
}
