package memory_test

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/memlimit"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// This file is named to sort before the files whose tests open stores and
// engines, which resolve memlimit.Available: Go runs a package's tests in file
// order, so TestAvailableLimit normally resolves it first, under its own limit.

// TestAvailableLimit: when memlimit.Available has not been resolved yet in
// the process, it reports the Go soft memory limit the test sets — the first
// of its documented sources and its only input a caller can inject. Whether or
// not it was resolved here, Remaining(reserved) is Available minus a positive
// reservation, clamped at zero, and Available itself for a non-positive one.
func TestAvailableLimit(t *testing.T) {
	env := testfw.Begin(t)
	const limit = 3 << 30
	if memlimit.ResolveCount() == 0 {
		env.SetMemoryLimit(limit)
		got, ok := memlimit.Available()
		if !ok || got != limit {
			t.Fatalf("Available() = (%d, %v) under a Go soft limit of %d, want (%d, true)", got, ok, int64(limit), int64(limit))
		}
	} else {
		env.AddNote("memlimit.Available resolved before this test: the soft-limit injection was not checked")
	}
	avail, ok := memlimit.Available()
	if !ok {
		if got, rok := memlimit.Remaining(1); rok || got != 0 {
			t.Fatalf("Remaining(1) = (%d, %v) with no bound, want (0, false)", got, rok)
		}
		return
	}
	if avail <= 0 {
		t.Fatalf("Available() = (%d, true)", avail)
	}
	for _, tc := range []struct{ reserved, want int64 }{
		{0, avail}, {-7, avail}, {1, avail - 1}, {avail / 2, avail - avail/2}, {avail, 0}, {avail + 1, 0},
	} {
		if got, rok := memlimit.Remaining(tc.reserved); !rok || got != tc.want {
			t.Errorf("Remaining(%d) = (%d, %v), want (%d, true)", tc.reserved, got, rok, tc.want)
		}
	}
}

// TestHostMemory: memlimit.Host reports a bound in (0, physical memory], the
// physical memory read independently of the package — `sysctl -n hw.memsize`
// on darwin, MemTotal of /proc/meminfo on linux.
func TestHostMemory(t *testing.T) {
	testfw.Begin(t)
	phys, ok := physicalMemory(t.Context())
	if !ok {
		t.Skipf("environment precondition: no independent physical-memory reader on %s", runtime.GOOS)
	}
	h, hok := memlimit.Host()
	if !hok || h <= 0 || h > phys {
		t.Fatalf("Host() = (%d, %v), want a bound in (0, %d]", h, hok, phys)
	}
}

// physicalMemory returns the installed RAM read without internal/memlimit.
func physicalMemory(ctx context.Context) (int64, bool) {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "hw.memsize").Output()
		if err != nil {
			return 0, false
		}
		n, err := strconv.ParseInt(string(bytes.TrimSpace(out)), 10, 64)
		return n, err == nil && n > 0
	case "linux":
		f, err := os.Open("/proc/meminfo")
		if err != nil {
			return 0, false
		}
		defer func() { _ = f.Close() }() // read-only file: a close error loses nothing
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) >= 2 && fields[0] == "MemTotal:" {
				kb, err := strconv.ParseInt(fields[1], 10, 64)
				return kb << 10, err == nil && kb > 0
			}
		}
	}
	return 0, false
}
