package cypher

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// ExactLiveHeap makes the collector of a child of [InOwnProcess] stop the program while it
// marks. A concurrent mark counts as live whatever is allocated while it runs, which on
// one processor, or on a loaded host, is tens of MiB of garbage; [liveHeapDuring] then
// measures the load and not the statement.
const ExactLiveHeap = "GODEBUG=gcstoptheworld=1"

// ownProcessEnv names the test a child of [InOwnProcess] runs.
const ownProcessEnv = "GOGRAPH_TEST_OWN_PROCESS"

// InOwnProcess is for a test that measures the heap or the allocations of its process.
// It runs t alone in a child process and returns false, or returns true in the child,
// where t goes on. The tests before it leave a heap of hundreds of MiB (the prediction
// cache of the parser alone takes more than 100) and thousands of allocation records;
// every collection and every read of the profile pays for them. A test whose process is
// its own can also be parallel: the child then runs beside the other tests. The same
// holds for a test that reads the build counters or sets a switch of the whole process.
//
// env is added to the environment of the child.
func InOwnProcess(t *testing.T, env ...string) bool {
	t.Helper()
	if os.Getenv(ownProcessEnv) == t.Name() {
		return true
	}
	args := []string{"-test.run=^" + t.Name() + "$", "-test.count=1", "-test.v"}
	if at, ok := t.Deadline(); ok { // the child reports its goroutines before this process ends
		args = append(args, "-test.timeout="+max(time.Until(at)-10*time.Second, time.Second).String())
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], args...) //nolint:gosec // G204: re-executes this test binary with a fixed -test.run
	cmd.Env = append(append(os.Environ(), ownProcessEnv+"="+t.Name()), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Logf("%s", out)
	return false
}
