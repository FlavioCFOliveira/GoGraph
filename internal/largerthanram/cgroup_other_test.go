//go:build !linux

package largerthanram

import (
	"runtime"
	"testing"
)

// cgroupRun is the Linux cgroup v2 memory.max run (cgroup_linux_test.go). This
// platform has no cgroups: the run is an environment-precondition skip, and
// the hard memory limit stays unverified on it.
func cgroupRun(t *testing.T, _ string) {
	t.Skipf("cgroup v2 memory.max needs Linux; unverified on %s", runtime.GOOS)
}
