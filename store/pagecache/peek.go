package pagecache

import (
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func init() {
	readseam.Register(readseam.PagePeek, peek)
	readseam.Register(readseam.PageUse, pageUse)
	readseam.Register(readseam.CacheFull, cacheFull)
}

// peek reports whether page of data file k is resident or being read, and, when it is resident
// and no writer holds it, copies the words from first on into dst (copied). It is the look of the
// read-ahead of nodes, which asks about pages that its operation has not come to: it records no
// access, neither in the usage counter of the frame nor among the hits, waits for nothing and
// reads nothing. dst must not reach over the end of the page.
func peek(p *Pager, k pagefile.FileKind, page uint64, first int, dst []uint64) (resident, copied bool) {
	f, ok := p.pages.Lookup(uint8(k), page)
	if !ok || len(dst) == 0 {
		return ok, false
	}
	v, ok := p.frames.OptimisticBegin(f, MakeBinding(uint8(k), page))
	if !ok {
		return true, false
	}
	p.arena.CopyWords(f, first, dst)
	return true, p.frames.Validate(f, v)
}

// pageUse reports whether page of data file k is still resident, and whether anybody has read it since it was
// read ahead, with usage 1. A read through a ring does not raise the counter and is not seen. A sweep
// of the evictor lowers it, so one answer proves little and the balance of many is what counts.
func pageUse(p *Pager, k pagefile.FileKind, page uint64) (used, resident bool) {
	f, ok := p.pages.Lookup(uint8(k), page)
	if !ok || p.frames.Binding(f) != MakeBinding(uint8(k), page) {
		return false, false
	}
	return p.frames.State(f).Usage() > 1, true
}

// cacheFull reports whether e has ever evicted a page to make room, and the frames of its cache.
// While it has not, all that was read is still resident: the store fits, as far as it was used.
func cacheFull(e *Evictor) (evicted bool, frames uint32) {
	return e.stats.evictions.Load() != 0 || e.stats.cooperative.Load() != 0, e.frames.NumFrames()
}
