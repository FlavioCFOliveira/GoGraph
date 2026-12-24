//go:build !gograph_crashinject && !gograph_testpoint

package crashpoint

// Breakpoint is a no-op in every build that omits both the
// gograph_crashinject and the gograph_testpoint tags — which is every
// released binary.
//
// It takes no action: it does not read GOGRAPH_CRASH_AT, calls no hook,
// and links no syscall, so an inherited GOGRAPH_CRASH_AT value cannot make
// a production process kill itself, and there is no per-call overhead on
// the durability paths (store/wal.Writer.Truncate, store/checkpoint) that
// embed it. The compiler inlines this empty body to nothing.
//
// The crash-injection implementation lives in crashpoint_enabled.go
// (gograph_crashinject) and the test-point hook in testpoint_enabled.go
// (gograph_testpoint).
func Breakpoint(string) {}

// SetHook stores nothing in this build and returns a restore function that
// does nothing: without the gograph_testpoint tag [Breakpoint] never calls a
// hook. See testpoint_enabled.go for the active implementation.
func SetHook(Hook) (restore func()) { return noRestore }

// noRestore is the restore function SetHook returns when no hook can be
// installed.
func noRestore() {}
