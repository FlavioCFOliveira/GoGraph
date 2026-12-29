package pagecache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// words4010 returns the content the tests give to page.
func words4010(a *Arena, page uint64) []uint64 {
	w := make([]uint64, a.PageSize()/8)
	for i := range w {
		w[i] = page<<16 | uint64(i)
	}
	return w
}

// table4010 returns an arena of n frames, each bound to the page of its number + 1.
func table4010(t *testing.T, n uint32) (*Arena, *FrameTable) {
	t.Helper()
	a, err := NewArena(int64(n)*8192, 8192)
	if err != nil {
		t.Fatal(err)
	}
	ft, err := NewFrameTable(n, nil)
	if err != nil {
		t.Fatal(err)
	}
	ft.arena = a // as NewPager does
	for f := range n {
		if !ft.ExclusiveTryAcquire(f) {
			t.Fatalf("frame %d is latched", f)
		}
		a.StoreWords(f, 0, words4010(a, uint64(f)+1))
		ft.Bind(f, MakeBinding(0, uint64(f)+1))
		ft.SetFrameState(f, FrameBound)
		ft.ExclusiveRelease(f)
	}
	return a, ft
}

// TestRetire_4010: Retire detaches every frame that nobody holds, so that a section begun
// before cannot validate, and leaves a latched or a pinned frame as it is. Every frame
// stays readable.
func TestRetire_4010(t *testing.T) {
	r := testfw.Begin(t).Rand()
	const n = 64
	a, ft := table4010(t, n)
	held := map[uint32]func(){}
	for range 6 {
		f := r.Uint32N(n)
		if held[f] != nil {
			continue
		}
		switch r.IntN(3) {
		case 0:
			ft.SharedTryAcquire(f)
			held[f] = func() { ft.SharedRelease(f) }
		case 1:
			ft.ExclusiveTryAcquire(f)
			held[f] = func() { ft.ExclusiveRelease(f) }
		default:
			ft.Pin(f)
			held[f] = func() { ft.Unpin(f) }
		}
	}
	versions := make([]Version, n)
	begun := make([]bool, n)
	for f := range uint32(n) {
		versions[f], begun[f] = ft.OptimisticBegin(f, MakeBinding(0, uint64(f)+1))
	}
	if err := a.Retire(ft); err != nil {
		t.Fatal(err)
	}
	got := make([]uint64, a.PageSize()/8)
	for f := range uint32(n) {
		a.CopyWords(f, 0, got)
		valid := begun[f] && ft.Validate(f, versions[f])
		if held[f] == nil {
			if valid || ft.Binding(f) != Unbound || ft.State(f).FrameState() != FrameFree {
				t.Errorf("frame %d is quiet but not retired: valid %v, state %v", f, valid, ft.State(f).FrameState())
			}
			continue
		}
		if want := words4010(a, uint64(f)+1); got[0] != want[0] || got[len(got)-1] != want[len(want)-1] || ft.Binding(f) != MakeBinding(0, uint64(f)+1) {
			t.Errorf("frame %d is held but lost its page", f)
		}
		held[f]()
	}
	if err := a.ReleaseFrames(0, a.framesPerUnit); !errors.Is(err, ErrClosed) {
		t.Errorf("ReleaseFrames after Retire: %v", err)
	}
	if err := errors.Join(a.Retire(ft), a.Close()); err != nil {
		t.Errorf("second close: %v", err)
	}
}

// TestRetireUnderReaders_4010: an optimistic reader that runs while the arena is retired
// never validates another content than that of its page, and never faults.
func TestRetireUnderReaders_4010(t *testing.T) {
	env := testfw.Begin(t)
	const n = 32
	for range testfw.AtLeast(env.Rand(), 40) {
		a, ft := table4010(t, n)
		var wg sync.WaitGroup
		var reads atomic.Int64
		start := make(chan struct{})
		for range 4 {
			r := env.Fork()
			wg.Go(func() {
				<-start
				dst := make([]uint64, a.PageSize()/8)
				for misses := 0; misses < 200; {
					f := r.Uint32N(n)
					page := uint64(f) + 1
					v, ok := ft.OptimisticBegin(f, MakeBinding(0, page))
					if !ok {
						misses++
						continue
					}
					a.CopyWords(f, 0, dst)
					if !ft.Validate(f, v) {
						continue
					}
					reads.Add(1)
					for i, w := range dst {
						if w != page<<16|uint64(i) {
							t.Errorf("page %d validated with word %d = %#x", page, i, w)
							return
						}
					}
				}
			})
		}
		close(start)
		for reads.Load() < 50 && !t.Failed() {
			runtime.Gosched()
		}
		if err := a.Retire(ft); err != nil {
			t.Error(err)
		}
		wg.Wait()
	}
}

// TestClosedPagerIO_4010: a read and a write that find the files closed with the pager
// report ErrClosed and do not stop the store.
func TestClosedPagerIO_4010(t *testing.T) {
	testfw.Begin(t)
	p := &Pager{}
	p.closed.Store(true)
	if err := p.fail(fmt.Errorf("write: %w", os.ErrClosed)); !errors.Is(err, ErrClosed) || p.Err() != nil {
		t.Errorf("fail on a closed pager: %v, Err %v", err, p.Err())
	}
	if err := p.fail(context.Canceled); !errors.Is(err, ErrFailed) {
		t.Errorf("another failure on a closed pager: %v", err)
	}
}
