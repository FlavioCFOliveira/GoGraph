//go:build !gograph_testpoint

package crashpoint_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestSetHook_InertWithoutTag pins the default-build contract of task #3638:
// without the gograph_testpoint tag SetHook stores nothing, so Breakpoint
// never calls a hook, a second SetHook does not panic, and every restore
// function may be called any number of times.
func TestSetHook_InertWithoutTag(t *testing.T) {
	testfw.Begin(t)

	// A name no GOGRAPH_CRASH_AT value in the test environment selects, so
	// the gograph_crashinject build of this file never self-kills.
	const name = "test.hook.inert"

	calls := 0
	restore1 := crashpoint.SetHook(func(string) { calls++ })
	restore2 := crashpoint.SetHook(func(string) { calls++ }) // must not panic
	if restore1 == nil || restore2 == nil {
		t.Fatal("SetHook returned a nil restore function")
	}
	crashpoint.Breakpoint(name)
	if calls != 0 {
		t.Fatalf("hook called %d times; without the gograph_testpoint tag Breakpoint must call no hook", calls)
	}
	restore2()
	restore1()
	restore1()
}
