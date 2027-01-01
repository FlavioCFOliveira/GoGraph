package pagecache

import (
	"context"
	"errors"
	"io"
	"math/bits"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// run.go — one read for neighbouring pages (rmp #4227, #4228).
//
// Most of what a read of one page costs, it costs once for each request and not for each byte: on
// the development host a page of a run of eight costs a sixth of the time of a page read alone on a
// RAM drive, and a quarter of it on an external disk, and on both a seventh of the processor time. An
// operation that knows which pages it reads next therefore reads neighbours with one request, in
// its own goroutine: no other has to be woken and nothing is asked for twice.

// runPages is the largest number of pages of one [readRun]: half of a [BulkRead] ring, so that no
// page is recycled before the operation comes to it.
const runPages = 8

func init() { readseam.Register(readseam.PageRun, readRun) }

// runBuffers holds the memory that runs are read into (*[Arena] of runPages pages, aligned for
// DirectIO) between runs: ephemeral buffers without logical state. A run takes one only while it
// holds an I/O slot, so no more than MaxConcurrentIO are in use for one store.
var runBuffers sync.Pool

// runFrame is a frame of a run between its binding and the end of the read.
type runFrame struct {
	frame uint32
	slot  int
}

// readRun reads the pages of data file k that want names, bit i for page first+i, into frames of
// ring r with one read from the first to the last that is absent, and installs each as a fault
// does (page table, FILLING, verification), with usage 1. want has at most runPages bits.
//
// It is advice, as [Ring.Prefetch] is: a page that is resident or being read, or that finds no
// frame, is left out, and an error of the read is left to the fault that follows. It waits, under
// ctx, for one frame and for an I/O slot, as a fault does. A page that fails verification stops
// the Pager. The caller holds no latch and owns r. The pages count as read, not as faults.
func readRun(ctx context.Context, r *Ring, k pagefile.FileKind, first uint64, want uint8) {
	p := r.pager
	if want == 0 || r.closed.Load() || p.Err() != nil || ctx.Err() != nil {
		return
	}
	file, _, err := p.file(k, first+uint64(bits.Len8(want))-1) //nolint:gosec // G115: 1 to 8
	if err != nil {
		return
	}
	var frames [runPages]runFrame
	var held uint8 // the pages whose frame this run fills
	defer func() { // after an error, a panic of ctx, or a read that ended the goroutine
		for m := held; m != 0; m &= m - 1 {
			i := bits.TrailingZeros8(m)
			p.pages.Unbind(uint8(k), first+uint64(i), frames[i].frame) //nolint:gosec // G115: 0 to 7
			p.drop(frames[i].frame, r, frames[i].slot)
		}
	}()
	for m := want; m != 0; m &= m - 1 {
		i := bits.TrailingZeros8(m)
		page := first + uint64(i) //nolint:gosec // G115: 0 to 7
		if _, ok := p.pages.Lookup(uint8(k), page); ok {
			continue
		}
		// Only the first frame may be waited for: who holds frames must not wait for more.
		var fr runFrame
		if held == 0 {
			if fr.frame, fr.slot, err = r.acquire(ctx); err != nil {
				return
			}
		} else {
			var ok bool
			if fr.frame, fr.slot, ok = r.tryAcquire(); !ok {
				break
			}
		}
		p.frames.SetFrameState(fr.frame, FrameFilling) // see fault
		if _, bound, err := p.pages.Bind(uint8(k), page, fr.frame); err != nil || !bound {
			p.drop(fr.frame, r, fr.slot)
			continue
		}
		frames[i] = fr
		held |= 1 << i
	}
	if held == 0 {
		return
	}
	slot, err := p.acquireSlot(ctx)
	if err != nil {
		return
	}
	defer p.releaseSlot(slot)
	lo, hi := bits.TrailingZeros8(held), bits.Len8(held)
	var buf *Arena
	if hi-lo > 1 {
		if buf, _ = runBuffers.Get().(*Arena); buf == nil {
			if buf, err = NewArena(runPages*pagefile.PageSize, pagefile.PageSize); err != nil {
				return
			}
		}
		defer runBuffers.Put(buf)
		mem := buf.mem[:(hi-lo)*pagefile.PageSize]
		n, err := file.ReadAt(mem, int64(first+uint64(lo))*pagefile.PageSize) //nolint:gosec // G115: page <= MaxPageNo (2^48-1), so the offset is below 2^62.
		if err != nil && !errors.Is(err, io.EOF) {
			return
		}
		clear(mem[n:]) // see fillSlot
	}
	for i := lo; i < hi; i++ {
		if held&(1<<i) == 0 {
			continue // between two pages that are needed
		}
		f, page := frames[i].frame, first+uint64(i) //nolint:gosec // G115: 0 to 7
		if buf == nil {
			err = p.fillSlot(slot, f, file, k, page)
		} else {
			err = p.fillFrom(buf, uint32(i-lo), f, k, page) //nolint:gosec // G115: 0 to 7
		}
		if err != nil {
			return
		}
		b := MakeBinding(uint8(k), page)
		p.frames.Bind(f, b)
		p.frames.SetFrameState(f, FrameBound)
		p.frames.touchOnce(f)
		p.frames.ExclusiveRelease(f)
		r.put(frames[i].slot, f, b)
		held &^= 1 << i
	}
}

// fillFrom verifies page i of buf, read from page of data file k, and copies it into frame f,
// which the caller holds as for [Pager.fill].
func (p *Pager) fillFrom(buf *Arena, i, f uint32, k pagefile.FileKind, page uint64) error {
	p.stats.pagesRead.Add(1)
	if err := p.check(buf.Frame(i), k, page); err != nil {
		return err
	}
	if raceBuild {
		p.arena.StoreWords(f, 0, buf.Words(i))
		return nil
	}
	copy(p.arena.Frame(f), buf.Frame(i))
	return nil
}
