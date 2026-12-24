//go:build gograph_crashinject && gograph_testpoint

package crashpoint_test

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBreakpoint_HookRunsBeforeCrash pins the combined-tag order of task
// #3638: the test-point hook runs first, then the crash check. The child
// installs a hook that writes a marker to standard output (unbuffered) and
// reaches a matching breakpoint; the marker can only appear if the hook ran
// before the SIGKILL. Child mode: hookChildEnv in breakpoint_selfkill_test.go.
func TestBreakpoint_HookRunsBeforeCrash(t *testing.T) {
	testfw.Begin(t)

	cmd := exec.Command(os.Args[0], "-test.run", "^TestBreakpointSelfKillChildMarker$") //nolint:gosec // G702/G204: os.Args[0] is the test binary itself, not user input
	cmd.Env = append(os.Environ(),
		hookChildEnv+"=1",
		crashpoint.EnvCrashAt+"="+selfKillPoint,
	)
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("child did not fail with an ExitError: %v (stdout %q)", err, out)
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("child did not die from SIGKILL: %v (stdout %q)", exitErr, out)
	}
	if want := hookMarker + selfKillPoint; !strings.Contains(string(out), want) {
		t.Fatalf("child stdout %q lacks %q: the hook did not run before the crash check", out, want)
	}
}
