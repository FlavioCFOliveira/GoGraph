package wal_test

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestPreallocateFile: allocating ahead leaves the size and the content of a file as they
// are, can be repeated, and refuses more than the disk holds without keeping a part.
func TestPreallocateFile(t *testing.T) {
	env := testfw.Begin(t)
	f, err := os.Create(filepath.Join(env.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }() // checked by the reads below
	if _, err := f.WriteString("content"); err != nil {
		t.Fatal(err)
	}
	preallocate4060(t, f, "content")
}

// TestPreallocateInFilledFile: as before in a file that already has zeros after the place where the space is
// wanted, as the log has.
func TestPreallocateInFilledFile(t *testing.T) {
	env := testfw.Begin(t)
	f, err := os.Create(filepath.Join(env.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }() // checked by the reads below
	content := "content" + string(make([]byte, 64<<10))
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil { // so that the space of the zeros is counted
		t.Fatal(err)
	}
	preallocate4060(t, f, content)
}

// preallocate4060 allocates space from byte 7 of f on, which holds content.
func preallocate4060(t *testing.T, f *os.File, content string) {
	t.Helper()
	for range 2 {
		if err := wal.PreallocateFile(f, 7, 1<<20); err != nil {
			if errors.Is(err, errors.ErrUnsupported) {
				t.Skip("no allocation ahead on this system")
			}
			t.Fatal(err)
		}
	}
	if n := blocks4060(t, f); n < 1<<20 {
		t.Errorf("the file takes %d bytes of the disk after 1 MiB was allocated", n)
	}
	if n := blocks4060(t, f); n > 1<<20+1<<16 {
		t.Errorf("the file takes %d bytes of the disk after 1 MiB was allocated twice", n)
	}
	if err := wal.PreallocateFile(f, 7, math.MaxInt64/4); err == nil {
		t.Error("two exabytes were allocated")
	}
	if n := blocks4060(t, f); n > 1<<20+1<<16 {
		t.Errorf("the file takes %d bytes of the disk after a refusal", n)
	}
	if b, err := os.ReadFile(f.Name()); err != nil || string(b) != content {
		t.Errorf("the file holds %d bytes, %v, want its %d bytes", len(b), err, len(content))
	}
}
