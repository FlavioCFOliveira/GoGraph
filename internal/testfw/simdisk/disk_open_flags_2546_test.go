package simdisk

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// writeSimFile is the shared step of the open-flag tests: it creates path with
// content through an O_CREATE|O_WRONLY handle and closes it.
func writeSimFile(t *testing.T, d *Disk, path, content string) {
	t.Helper()
	h, err := d.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		t.Fatalf("OpenFile(%s, create): %v", path, err)
	}
	if _, err := h.Write([]byte(content)); err != nil {
		t.Fatalf("Write(%s): %v", path, err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close(%s): %v", path, err)
	}
}

// TestSimDisk_OpenExclusiveFailsOnExistingPath pins rmp #2546's first half:
// O_CREATE|O_EXCL on an existing path fails with an error satisfying
// errors.Is(err, fs.ErrExist) — what os.OpenFile returns on a osPath disk, checked
// side by side below — and leaves the existing file untouched; on an absent path
// it creates the file.
func TestSimDisk_OpenExclusiveFailsOnExistingPath(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	d := NewDisk(env.Rand().Uint64(), 0)
	writeSimFile(t, d, "leftover", "keep")

	excl := os.O_CREATE | os.O_EXCL | os.O_RDWR
	if h, err := d.OpenFile("leftover", excl); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("Disk O_CREATE|O_EXCL on an existing path = (%v, %v); want an error wrapping fs.ErrExist", h, err)
	}
	// O_TRUNC alongside O_EXCL must not truncate the file it refused to open.
	if _, err := d.OpenFile("leftover", excl|os.O_TRUNC); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("Disk O_CREATE|O_EXCL|O_TRUNC on an existing path err = %v; want fs.ErrExist", err)
	}
	if got, err := d.ReadFile("leftover"); err != nil || string(got) != "keep" {
		t.Fatalf("existing file after refused exclusive opens = (%q, %v); want (\"keep\", nil)", got, err)
	}

	h, err := d.OpenFile("fresh", excl)
	if err != nil {
		t.Fatalf("Disk O_CREATE|O_EXCL on an absent path: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !d.Exists("fresh") {
		t.Fatal("O_CREATE|O_EXCL on an absent path did not create the file")
	}

	// Reference: the osPath OS answers the same way.
	osPath := filepath.Join(t.TempDir(), "leftover")
	if err := os.WriteFile(osPath, []byte("keep"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if f, err := os.OpenFile(osPath, excl, 0o600); !errors.Is(err, fs.ErrExist) { //nolint:gosec // G304: osPath is under t.TempDir()
		if f != nil {
			_ = f.Close() // best-effort: the assertion below already fails the test
		}
		t.Fatalf("os.OpenFile O_CREATE|O_EXCL on an existing path err = %v; the reference changed", err)
	}
}

// TestSimDisk_WriteThroughReadOnlyHandleFails pins rmp #2546's second half: a
// Write through a handle opened O_RDONLY fails with EBADF, writes nothing and
// does not move the position — matching os.File.Write on a osPath disk, checked
// side by side — while O_WRONLY and O_RDWR handles still write.
func TestSimDisk_WriteThroughReadOnlyHandleFails(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	d := NewDisk(env.Rand().Uint64(), 0)
	writeSimFile(t, d, "f", "abc")

	rh, err := d.OpenFile("f", os.O_RDONLY)
	if err != nil {
		t.Fatalf("OpenFile(O_RDONLY): %v", err)
	}
	n, err := rh.Write([]byte("XYZ"))
	if n != 0 || !errors.Is(err, syscall.EBADF) {
		t.Fatalf("Disk Write through O_RDONLY = (%d, %v); want (0, EBADF)", n, err)
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Op != "write" || pe.Path != "f" {
		t.Fatalf("Disk Write through O_RDONLY err = %#v; want *fs.PathError{Op: \"write\", Path: \"f\"}", err)
	}
	// The handle still reads, from the unmoved position, the unchanged bytes.
	got, err := io.ReadAll(rh)
	if err != nil || string(got) != "abc" {
		t.Fatalf("read back through the O_RDONLY handle = (%q, %v); want (\"abc\", nil)", got, err)
	}
	if err := rh.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Control: the writable access modes still write.
	for _, mode := range []struct {
		name string
		flag int
	}{{"O_WRONLY", os.O_WRONLY}, {"O_RDWR", os.O_RDWR}} {
		h, err := d.OpenFile("f", mode.flag|os.O_APPEND)
		if err != nil {
			t.Fatalf("OpenFile(%s): %v", mode.name, err)
		}
		if n, err := h.Write([]byte("+")); n != 1 || err != nil {
			t.Fatalf("Write through %s = (%d, %v); want (1, nil)", mode.name, n, err)
		}
		if err := h.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	if got, _ := d.ReadFile("f"); string(got) != "abc++" {
		t.Fatalf("file after the writable-mode writes = %q; want \"abc++\"", got)
	}

	// Reference: os.File.Write on an O_RDONLY descriptor returns EBADF too.
	osPath := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(osPath, []byte("abc"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	f, err := os.Open(osPath) //nolint:gosec // G304: osPath is under t.TempDir()
	if err != nil {
		t.Fatalf("os.Open: %v", err)
	}
	defer func() { _ = f.Close() }() // best-effort: read-only reference handle
	if n, err := f.WriteString("XYZ"); n != 0 || !errors.Is(err, syscall.EBADF) {
		t.Fatalf("os.File.Write through O_RDONLY = (%d, %v); the reference changed", n, err)
	}
}
