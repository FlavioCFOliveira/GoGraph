package btree

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestCopyPageObservesCancellation: copyPage, the per-page step of the
// sibling and level walks (checkRun, pageWalk.next, retireLevel), fails with ctx's
// error on a resident page. The page cache does not check ctx on a hit (task
// 3607), so without this check those walks would run to their end on a
// cancelled context when every page is resident.
func TestCopyPageObservesCancellation(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{})
	h.userTree(ctx, 1) // writes the root-directory entry of tree 1
	tr := Tree{env: h.dirs.env}
	var img [PageSize]byte
	if err := tr.copyPage(ctx, rootDirFirstPage, &img); err != nil {
		t.Fatalf("copyPage: %v", err)
	}
	before := h.pager.Stats()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := tr.copyPage(cancelled, rootDirFirstPage, &img); !errors.Is(err, context.Canceled) {
		t.Fatalf("copyPage on a cancelled context: %v, want context.Canceled", err)
	}
	if after := h.pager.Stats(); after.Faults != before.Faults {
		t.Fatalf("faults %d -> %d: the page was not resident", before.Faults, after.Faults)
	}
}
