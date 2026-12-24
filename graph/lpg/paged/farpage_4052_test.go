package paged_test

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestFarPageIsRefused_4052: a page number that a crafted page names is compared with the
// size of the file before the page table grows for it. Its directory took 2 GiB for the
// first number below, and would have taken 1 TiB for the last one.
func TestFarPageIsRefused_4052(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: codec.Int(), Weightless: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	c := g.Components()
	calls := map[string]func(pagefile.FileKind, uint64) error{
		"Fault":          func(k pagefile.FileKind, p uint64) error { _, err := c.Pager.Fault(ctx, k, p); return err },
		"NewPage":        func(k pagefile.FileKind, p uint64) error { _, err := c.Pager.NewPage(ctx, k, p); return err },
		"LatchExclusive": func(k pagefile.FileKind, p uint64) error { _, err := c.Pager.LatchExclusive(ctx, k, p); return err },
	}
	far := []uint64{0x8912244895, 1 << 25, pagecache.MaxPageNo, 1<<25 + env.Rand().Uint64N(pagecache.MaxPageNo-1<<25)}
	for _, k := range pagefile.FileKinds() {
		for name, call := range calls {
			for _, page := range far {
				if err := call(k, page); !errors.Is(err, store.ErrCorruption) || !errors.Is(err, pagecache.ErrPageOutOfRange) {
					t.Errorf("%s of %s page %d = %v, want corruption", name, k, page, err)
				}
			}
		}
	}
	if n := c.Pages.Reserved(); n > 1<<20 {
		t.Errorf("the page table holds %d bytes", n)
	}
	if err := c.Pager.Err(); err != nil {
		t.Errorf("the store has stopped: %v", err)
	}
	// Near the end of the file a page may be asked for: a running store grows it later.
	if _, err := c.Pager.Fault(ctx, pagefile.FileKindProps, 1<<23+1); err != nil {
		t.Errorf("a page past the end of a small file: %v", err)
	}
}
