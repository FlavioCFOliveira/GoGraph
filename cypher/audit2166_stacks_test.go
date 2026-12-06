//go:build soak || nightly || gograph_crashinject

package cypher

import "runtime"

// auditAllStacks returns every goroutine's stack. Its only callers are the
// build-tagged audit2166_soak_test.go and audit2166_crash_test.go, so it is
// compiled under their tags alone.
func auditAllStacks() string {
	buf := make([]byte, 1<<20)
	return string(buf[:runtime.Stack(buf, true)])
}
