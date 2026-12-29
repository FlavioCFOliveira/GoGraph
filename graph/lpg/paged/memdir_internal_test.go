//go:build linux || darwin || freebsd || netbsd || openbsd

package paged

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReclaimMemDir pins what a sweep removes (rmp #4006): only a real directory whose
// lock file this host wrote and nobody holds. Its name and its age prove nothing.
func TestReclaimMemDir(t *testing.T) {
	testfw.Begin(t)
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		// lock prepares the lock file of dir.
		lock   func(t *testing.T, dir string)
		linked bool
		want   bool
	}{
		{name: "its owner is gone", want: true, lock: func(t *testing.T, dir string) {
			f, err := createMemLock(dir)
			if err != nil || f == nil {
				t.Fatalf("createMemLock = %v, %v", f, err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "in use", lock: func(t *testing.T, dir string) {
			f, err := createMemLock(dir)
			if err != nil || f == nil {
				t.Fatalf("createMemLock = %v, %v", f, err)
			}
			t.Cleanup(func() { _ = f.Close() }) // releases the lock
		}},
		{name: "of an earlier version", lock: func(*testing.T, string) {}},
		{name: "not locked yet", lock: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, memLockTemp), host)
		}},
		{name: "of another host", lock: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, memLockName), host+"x")
		}},
		{name: "lock file is a link", lock: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "target"), host)
			if err := os.Symlink("target", filepath.Join(dir, memLockName)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "directory is a link", linked: true, lock: func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, memLockName), host)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			dir := filepath.Join(env.TempDir(), memDirPrefix+"1")
			if err := os.MkdirAll(filepath.Join(dir, "pages"), 0o700); err != nil {
				t.Fatal(err)
			}
			data := filepath.Join(dir, "pages", "nodes.bin")
			write(t, data, "data")
			tc.lock(t, dir)
			named := dir
			if tc.linked {
				named = filepath.Join(env.TempDir(), memDirPrefix+"2")
				if err := os.Symlink(dir, named); err != nil {
					t.Fatal(err)
				}
			}
			removed, err := reclaimMemDir(named, host)
			if err != nil || removed != tc.want {
				t.Fatalf("reclaimMemDir = %t, %v; want %t", removed, err, tc.want)
			}
			if _, err := os.Stat(data); os.IsNotExist(err) != tc.want {
				t.Fatalf("the data file after the sweep: %v; want removed: %t", err, tc.want)
			}
		})
	}
}
