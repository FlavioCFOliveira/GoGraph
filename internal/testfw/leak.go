package testfw

import "go.uber.org/goleak"

// LeakIgnores lists every goroutine the framework's leak checks ignore, each
// with the goroutine it covers and why it is not a leak. go.uber.org/goleak
// already ignores the testing package's own goroutines and the runtime's; no
// further goroutine is ignored today. Treat the slice as read-only: it is
// shared by every check in the process.
var LeakIgnores = []goleak.Option{}

// leakCheck snapshots the goroutines alive now and returns the cleanup that
// fails the test when a goroutine started since is still alive. The check is
// skipped for a test marked [Env.Parallel].
func (e *Env) leakCheck() func() {
	current := goleak.IgnoreCurrent()
	return func() {
		if e.parallel {
			return
		}
		goleak.VerifyNone(e.t, append([]goleak.Option{current}, LeakIgnores...)...)
	}
}
