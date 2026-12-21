//go:build gograph_testpoint && !gograph_crashinject

package crashpoint

// crashAt is the crash check of a build without the gograph_crashinject tag:
// it does nothing, so a test-point build never reads GOGRAPH_CRASH_AT.
func crashAt(string) {}
