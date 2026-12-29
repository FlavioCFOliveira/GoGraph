package pagefile

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// cappedFile refuses to grow beyond max bytes.
type cappedFile struct {
	File
	max int64
}

func (f *cappedFile) Truncate(n int64) error {
	if n > f.max {
		return &fs.PathError{Op: "truncate", Path: "undo.bin", Err: syscall.ENOSPC}
	}
	return f.File.Truncate(n)
}

// oneMap is the space map of group 0, which logged marks.
type oneMap struct{ img [PageSize / 8]uint64 }

func newOneMap() *oneMap {
	m := new(oneMap)
	h := SpaceMapHeader(0).Words()
	copy(m.img[:4], h[:])
	return m
}

func (m *oneMap) ReadPage(_ context.Context, _ FileKind, _ uint64, dst *[PageSize / 8]uint64) error {
	*dst = m.img
	return nil
}

func (m *oneMap) logged(al Allocation) error {
	word, shift, ok := SpaceMapField(al.PageInGroup)
	if !ok {
		return errors.New("no such page in a group")
	}
	m.img[word] = WithSpaceCode(m.img[word], shift, SpaceAllocated)
	return nil
}

// TestAllocKeep_4091: a caller that keeps pages at the end of the file makes the file grow
// before it gets one of them, and fails while the file cannot grow. A caller that keeps none
// gets exactly those pages.
func TestAllocKeep_4091(t *testing.T) {
	testfw.Begin(t)
	f, err := os.Create(filepath.Join(t.TempDir(), "undo.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()
	const step, keep = uint64(FileGrowthBytes / PageSize), uint64(5)
	file := &cappedFile{File: f, max: FileGrowthBytes}
	m := newOneMap()
	a, err := NewAllocator(AllocatorConfig{Kind: FileKindUndo, File: file, Pages: m})
	if err != nil {
		t.Fatal(err)
	}
	drain := func(keep, last uint64) {
		t.Helper()
		var page uint64
		for {
			p, err := a.AllocKeep(t.Context(), 0, keep, m.logged)
			if errors.Is(err, ErrDiskFull) {
				break
			}
			if err != nil || p <= page {
				t.Fatalf("page %d after %d: %v", p, page, err)
			}
			page = p
		}
		if page != last {
			t.Fatalf("the last page is %d, want %d", page, last)
		}
	}
	drain(keep, step-1-keep)
	if p, err := a.Alloc(t.Context(), 0, m.logged); err != nil || p != step-keep {
		t.Fatalf("a page of those kept: %d, %v", p, err)
	}
	file.max = 2 * FileGrowthBytes
	drain(keep, 2*step-1-keep)
	drain(0, 2*step-1)
}
