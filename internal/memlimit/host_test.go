package memlimit

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestHostFrom covers the combinations of a readable physical RAM and the two
// cgroup files: the smaller bound wins, v2 shadows v1, and nothing readable
// reports no bound.
func TestHostFrom(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		return p
	}
	v2Low := write("v2low", "1073741824\n") // 1 GiB
	v2Max := write("v2max", "max\n")
	v1Low := write("v1low", "2147483648\n") // 2 GiB
	absent := filepath.Join(dir, "absent")
	const ram = 16 << 30
	for _, tc := range []struct {
		name   string
		phys   int64
		physOK bool
		v2, v1 string
		want   int64
		wantOK bool
	}{
		{"cgroup v2 below RAM", ram, true, v2Low, v1Low, 1 << 30, true},
		{"cgroup v1 below RAM, v2 absent", ram, true, absent, v1Low, 2 << 30, true},
		{"cgroup v2 unlimited falls to v1", ram, true, v2Max, v1Low, 2 << 30, true},
		{"RAM below cgroup", 512 << 20, true, v2Low, absent, 512 << 20, true},
		{"no cgroup: RAM", ram, true, absent, absent, ram, true},
		{"RAM unreadable: cgroup", 0, false, v2Low, absent, 1 << 30, true},
		{"nothing readable", 0, false, absent, v2Max, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := hostFrom(tc.phys, tc.physOK, tc.v2, tc.v1)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("hostFrom = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// TestPhysicalMemoryReadable pins that the installed RAM is read on the two
// platforms the store-sized page cache relies on.
func TestPhysicalMemoryReadable(t *testing.T) {
	t.Parallel()
	n, ok := physicalMemory()
	switch runtime.GOOS {
	case "linux", "darwin":
		if !ok || n < 64<<20 {
			t.Fatalf("physicalMemory() = (%d, %v), want at least 64 MiB on %s", n, ok, runtime.GOOS)
		}
	default:
		if ok {
			t.Fatalf("physicalMemory() = (%d, true) on %s, which has no reader", n, runtime.GOOS)
		}
	}
	if h, hok := Host(); !ok && !hok {
		t.Logf("no host bound on %s", runtime.GOOS)
	} else if hok && h <= 0 {
		t.Fatalf("Host() = (%d, true)", h)
	}
}
