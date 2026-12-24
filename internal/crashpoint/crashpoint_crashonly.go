//go:build gograph_crashinject && !gograph_testpoint

package crashpoint

// Breakpoint runs the crash-injection check of crashpoint_enabled.go: it
// sends SIGKILL to the process when GOGRAPH_CRASH_AT equals name (after the
// GOGRAPH_CRASH_AFTER countdown). This build has no test-point hook.
//
// Breakpoint is safe for concurrent use.
func Breakpoint(name string) { crashAt(name) }

// SetHook stores nothing in this build and returns a restore function that
// does nothing: without the gograph_testpoint tag [Breakpoint] never calls a
// hook. See testpoint_enabled.go for the active implementation.
func SetHook(Hook) (restore func()) { return noRestore }

// noRestore is the restore function SetHook returns when no hook can be
// installed.
func noRestore() {}
