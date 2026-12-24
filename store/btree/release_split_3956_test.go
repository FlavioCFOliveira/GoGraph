package btree

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// allocatedPages returns the pages of file k its space map marks ALLOCATED.
func (h *harness) allocatedPages(ctx context.Context, t *testing.T, k pagefile.FileKind) []uint64 {
	t.Helper()
	src := h.liveSource(ctx)
	var out []uint64
	for p := range h.allocs[k].Extent() {
		c, err := spaceCode(src, k, p)
		if err != nil {
			t.Fatal(err)
		}
		if c == pagefile.SpaceAllocated {
			out = append(out, p)
		}
	}
	return out
}

// TestSplitExcludesTreeRelease is a regression test of rmp #3956: an index tree
// is released while an insert splits one of its leaves. An index build keeps
// the tree's handle across transactions, and one that starts after the DROP
// committed does not hold the release back. The split added a page to the
// released tree: no tree names it, and nothing frees it.
func TestSplitExcludesTreeRelease(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{})
	const k = pagefile.FileKindIndex
	other := h.userTree(ctx, FirstUserTree+1) // its first page initialises the space map
	if err := other.Insert(ctx, Entry{Key: []byte("k"), Value: []byte("v")}, h.leafLogger()); err != nil {
		t.Fatal(err)
	}
	before := h.allocatedPages(ctx, t, k)
	tr := h.userTree(ctx, FirstUserTree)
	insert := func(i uint32) error {
		return tr.Insert(ctx, Entry{Key: binary.BigEndian.AppendUint32(nil, i), Value: make([]byte, 200)}, h.leafLogger())
	}
	const entries = 200 // more than one leaf, so that the next split has a parent
	for i := range uint32(entries) {
		if err := insert(2 * i); err != nil {
			t.Fatal(err)
		}
	}
	result := duringSMO(tr, func() error {
		if err := h.dirs.Drop(ctx, tr.id); err != nil {
			return err
		}
		return h.dirs.Release(ctx, tr.id)
	})
	var err error
	for i := uint32(0); err == nil && i < entries; i++ {
		err = insert(2*i + 1)
	}
	if !errors.Is(err, ErrTreeDropped) && !errors.Is(err, ErrTreeNotFound) {
		t.Errorf("insert into the released tree: %v, want ErrTreeDropped or ErrTreeNotFound", err)
	}
	if err, reached := result(); err != nil || !reached {
		t.Errorf("drop and release: %v (a split was reached: %v)", err, reached)
	}
	if after := h.allocatedPages(ctx, t, k); !slices.Equal(after, before) {
		t.Errorf("pages still ALLOCATED after the release %v, want %v", after, before)
	}
	if d := h.reclaim.duplicates(); len(d) != 0 {
		t.Errorf("pages retired twice: %v", d)
	}
}

// pausedReclaimer is a Reclaimer whose first call waits until resume is closed.
type pausedReclaimer struct {
	Reclaimer
	paused, resume chan struct{}
	once           sync.Once
}

func (r *pausedReclaimer) Retire(k pagefile.FileKind, pages []uint64) {
	r.once.Do(func() {
		close(r.paused)
		<-r.resume
	})
	r.Reclaimer.Retire(k, pages)
}

// TestReleaseLetsOtherTreesSplit pauses the release of a tree in its last walk
// and splits a live tree that shares its gate. The walks of a release take as
// long as the tree is large, so they must not hold the gate: an insert that
// waits there keeps the locks of its entity and value.
func TestReleaseLetsOtherTreesSplit(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{})
	insert := func(ctx context.Context, tr *Tree, i uint32) error {
		return tr.Insert(ctx, Entry{Key: binary.BigEndian.AppendUint32(nil, i), Value: make([]byte, 200)}, h.leafLogger())
	}
	dropped := h.userTree(ctx, FirstUserTree)
	live := h.userTree(ctx, FirstUserTree+releaseGates)
	if dropped.env.releaseGate(dropped.owner) != live.env.releaseGate(live.owner) {
		t.Fatal("the two trees do not share a gate: the case is not exercised")
	}
	if err := insert(ctx, dropped, 0); err != nil {
		t.Fatal(err)
	}
	if err := h.dirs.Drop(ctx, dropped.id); err != nil {
		t.Fatal(err)
	}
	r := &pausedReclaimer{Reclaimer: h.reclaim, paused: make(chan struct{}), resume: make(chan struct{})}
	dropped.env.reclaim = r
	released := make(chan error, 1)
	go func() { released <- h.dirs.Release(ctx, dropped.id) }()
	select {
	case <-r.paused:
	case err := <-released:
		t.Fatalf("the release ended before its last walk: %v", err)
	}

	ictx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	const entries = 200 // more than one leaf
	for i := range uint32(entries) {
		if err := insert(ictx, live, i); err != nil {
			t.Errorf("insert %d into a live tree during the release of another: %v", i, err)
			break
		}
	}
	close(r.resume)
	if err := <-released; err != nil {
		t.Errorf("release: %v", err)
	}
	if _, pages, err := checkDirTree(h.liveSource(ctx), live, h.allocs[pagefile.FileKindIndex].Extent()); err != nil {
		t.Error(err)
	} else if !t.Failed() && len(pages) < 2 {
		t.Error("the live tree did not split: the case is not exercised")
	}
}
