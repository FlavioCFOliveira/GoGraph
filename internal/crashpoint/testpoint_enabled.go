//go:build gograph_testpoint

package crashpoint

import "sync/atomic"

// hook is the installed test-point [Hook], nil when none is installed. It is
// process-wide by design: production code reaches a test point through the
// package-level [Breakpoint] and carries no handle a test could replace.
var hook atomic.Pointer[Hook]

// Breakpoint calls the installed test-point [Hook] with name, then runs the
// crash-injection check (a no-op unless the build also carries the
// gograph_crashinject tag, see crashpoint_enabled.go). An empty name is
// ignored by both.
//
// Breakpoint is safe for concurrent use: it loads the hook with one atomic
// read, and the hook itself must be safe for concurrent use.
func Breakpoint(name string) {
	if name != "" {
		if h := hook.Load(); h != nil {
			(*h)(name)
		}
	}
	crashAt(name)
}

// SetHook installs h as the test-point hook that [Breakpoint] calls on every
// hit, and returns a restore function that uninstalls it.
//
// Only one hook may be installed at a time: SetHook panics when a hook is
// already installed, and when h is nil. A test that installs a hook therefore
// owns every test point of the process for its duration and must not run in
// parallel with another hooking test.
//
// restore is idempotent and uninstalls only the hook this call installed, so
// a late call never removes a hook installed after it. A goroutine that loaded
// the hook just before restore may still complete one call into it.
//
// SetHook is safe for concurrent use with [Breakpoint].
func SetHook(h Hook) (restore func()) {
	if h == nil {
		panic("crashpoint: SetHook called with a nil hook")
	}
	p := &h
	if !hook.CompareAndSwap(nil, p) {
		panic("crashpoint: SetHook called while a hook is installed; hooking tests must not run in parallel")
	}
	return func() { hook.CompareAndSwap(p, nil) }
}
