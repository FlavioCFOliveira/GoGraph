package pagefile

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// emptyMaps reads every SPACE_MAP page as one that marks every page free.
type emptyMaps struct{}

func (emptyMaps) ReadPage(_ context.Context, _ FileKind, _ uint64, dst *[PageSize / 8]uint64) error {
	clear(dst[:])
	h := SpaceMapHeader(0).Words()
	copy(dst[:4], h[:])
	return nil
}

// TestAllocApplyPanicReturnsThePage: a panic in the function that logs an
// allocation gives the reserved page and the pending slot back (rmp #3969). The
// page stayed reserved until the store was opened again.
func TestAllocApplyPanicReturnsThePage(t *testing.T) {
	testfw.Begin(t)
	f, err := os.Create(filepath.Join(t.TempDir(), "props.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()
	a, err := NewAllocator(AllocatorConfig{Kind: FileKindProps, File: f, Pages: emptyMaps{}, MaxPending: 1})
	if err != nil {
		t.Fatal(err)
	}
	var lost uint64
	func() {
		defer func() {
			if r := recover(); r != any("apply") {
				t.Errorf("recovered %v, want the panic of apply", r)
			}
		}()
		_, _ = a.Alloc(t.Context(), 0, func(al Allocation) error { lost = al.Page; panic("apply") })
	}()
	got, err := a.Alloc(t.Context(), 0, func(Allocation) error { return nil })
	if err != nil || got != lost {
		t.Fatalf("the next allocation = %d, %v; want page %d", got, err, lost)
	}
}
