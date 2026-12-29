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
	if b, err := os.ReadFile(f.Name()); err != nil || string(b) != "content" {
		t.Errorf("the file holds %q, %v", b, err)
	}
}
