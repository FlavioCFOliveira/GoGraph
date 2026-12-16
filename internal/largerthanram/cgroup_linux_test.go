//go:build linux

package largerthanram

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// cgroupParentEnv names a writable cgroup v2 directory whose
// cgroup.subtree_control enables the memory controller, for example a
// systemd-delegated scope. The run creates a child cgroup under it.
const cgroupParentEnv = "GOGRAPH_LTR_CGROUP"

// goHeapShare is the child's GOMEMLIMIT: the budget's share outside the
// page-cache arena (WAL buffer, query memory, RAM metadata), which lives in
// the Go heap; the arena is off-heap and GOMEMLIMIT does not see it.
const goHeapShare = budgetBytes - cacheBytes

// cgroupRun runs the read child in a cgroup v2 whose memory.max is the budget
// plus the overhead, with swap disabled, and checks that it completes without
// an OOM kill and that the cgroup's peak stays within memory.max
// (docs/research/sprint-382/phase2-gap-analysis.md §11 step 2).
//
// It needs a delegated cgroup v2 subtree (cgroupParentEnv); without one it is
// an environment-precondition skip.
func cgroupRun(t *testing.T, dir string) {
	parent := os.Getenv(cgroupParentEnv)
	if parent == "" {
		t.Skipf("%s is unset: no delegated cgroup v2 subtree to run under memory.max", cgroupParentEnv)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(parent, &st); err != nil || st.Type != unix.CGROUP2_SUPER_MAGIC {
		t.Skipf("%s=%s is not a cgroup v2 directory (%v)", cgroupParentEnv, parent, err)
	}
	ctrl, err := os.ReadFile(filepath.Join(parent, "cgroup.subtree_control"))
	if err != nil || !strings.Contains(" "+strings.TrimSpace(string(ctrl))+" ", " memory ") {
		t.Skipf("%s does not delegate the memory controller (%q, %v)", parent, ctrl, err)
	}
	cg := filepath.Join(parent, fmt.Sprintf("gograph-ltr-%d", os.Getpid()))
	if err := os.Mkdir(cg, 0o755); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			t.Skipf("cannot create a cgroup under %s: %v", parent, err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(cg); err != nil {
			t.Errorf("remove cgroup: %v", err)
		}
	})
	limit := int64(budgetBytes + overheadBytes)
	if err := os.WriteFile(filepath.Join(cg, "memory.max"), []byte(strconv.FormatInt(limit, 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cg, "memory.swap.max"), []byte("0"), 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	fd, err := unix.Open(cg, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }() // the child holds its own reference once started

	bin := buildChild(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	//nolint:gosec // G204: bin is the crashchild program this test just built; every argument is fixed by the test.
	cmd := exec.CommandContext(ctx, bin, "-mode", "read", "-dir", dir, "-papers", strconv.Itoa(papers),
		"-cache", strconv.Itoa(cacheBytes), "-budget", strconv.Itoa(budgetBytes), "-reads", "2000")
	cmd.Env = append(os.Environ(), "GOMEMLIMIT="+strconv.Itoa(goHeapShare))
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: fd}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("read child under memory.max=%d: %v\n%s\nmemory.events:\n%s", limit, err, out, readFile(cg, "memory.events"))
	}
	events := readFile(cg, "memory.events")
	for _, line := range strings.Split(events, "\n") {
		if k, v, ok := strings.Cut(line, " "); ok && (k == "oom" || k == "oom_kill") && v != "0" {
			t.Fatalf("memory.events %s=%s under memory.max=%d", k, v, limit)
		}
	}
	if p := strings.TrimSpace(readFile(cg, "memory.peak")); p != "" {
		peak, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			t.Fatalf("memory.peak %q", p)
		}
		t.Logf("cgroup memory.peak %d MiB of memory.max %d MiB", peak>>20, limit>>20)
		if peak > limit {
			t.Fatalf("memory.peak %d above memory.max %d", peak, limit)
		}
	}
}

// readFile returns dir/name, or "" when it cannot be read.
func readFile(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return ""
	}
	return string(b)
}
