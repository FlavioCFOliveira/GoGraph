package pagecache

import (
	"sync/atomic"
	"unsafe"
)

// maxFreeStripes bounds the number of free-list stripes.
const maxFreeStripes = 64

// freeStripe is one lock-free stack of FREE frames (a Treiber stack). head
// packs a 32-bit tag (bits 32-63), incremented by every successful push and
// pop, with the index of the top frame (bits 0-31, [UnmappedFrame] when the
// stack is empty): a frame index alone would let a pop install a stale next
// index after a pop-push-pop of the same frame (ABA, 3390 FINDING 4225). The
// tag wraps only after 2^32 operations on one stripe between a pop's load and
// its CAS. count is the stripe's approximate length; it may lag a concurrent
// push or pop by one.
//
// Stripes are padded so that neighbouring heads do not share a cache line
// (128 bytes covers the Apple M4 line, 3390 FINDING 4214).
type freeStripe struct {
	head  atomic.Uint64
	count atomic.Int64
	_     [128 - 2*unsafe.Sizeof(atomic.Uint64{})]byte
}

// freeList is the striped free-frame list of an [Evictor] (3390 C13: striped
// lists with tagged heads, rotating start). next[f] is the frame below f on
// its stripe's stack; it is meaningful only while f is on a stack. The list
// is safe for concurrent use: every field is accessed with atomics.
type freeList struct {
	next    []atomic.Uint32
	stripes []freeStripe
	mask    uint32
}

// init sizes the list for numFrames frames and stripes stripes (a power of
// two), every stack empty.
func (l *freeList) init(numFrames uint32, stripes int) {
	l.next = make([]atomic.Uint32, numFrames)
	l.stripes = make([]freeStripe, stripes)
	l.mask = uint32(stripes - 1) //nolint:gosec // G115: stripes is a power of two in [1, maxFreeStripes].
	for i := range l.stripes {
		l.stripes[i].head.Store(uint64(UnmappedFrame))
	}
}

// push puts frame f on stripe s (taken modulo the stripe count).
func (l *freeList) push(s, f uint32) {
	st := &l.stripes[s&l.mask]
	for {
		h := st.head.Load()
		l.next[f].Store(uint32(h)) //nolint:gosec // G115: bits 0-31 of the head are the top frame index.
		if st.head.CompareAndSwap(h, (h>>32+1)<<32|uint64(f)) {
			st.count.Add(1)
			return
		}
	}
}

// pop takes a frame from the first non-empty stripe, starting at stripe start
// and rotating. It returns the frame, the length its stripe was left with, and
// false when every stripe was empty during the scan.
func (l *freeList) pop(start uint32) (uint32, int64, bool) {
	for i := range uint32(len(l.stripes)) { //nolint:gosec // G115: at most maxFreeStripes stripes.
		st := &l.stripes[(start+i)&l.mask]
		for {
			h := st.head.Load()
			f := uint32(h) //nolint:gosec // G115: bits 0-31 of the head are the top frame index.
			if f == UnmappedFrame {
				break
			}
			// A concurrent pop may have taken f and pushed it elsewhere; the
			// value read is then stale and the tagged CAS below fails.
			nxt := l.next[f].Load()
			if st.head.CompareAndSwap(h, (h>>32+1)<<32|uint64(nxt)) {
				return f, st.count.Add(-1), true
			}
		}
	}
	return UnmappedFrame, 0, false
}

// len returns the approximate number of frames on the list (never negative).
func (l *freeList) len() int64 {
	var n int64
	for i := range l.stripes {
		n += l.stripes[i].count.Load()
	}
	return max(n, 0)
}

// freeListBytes is the RAM of a free list of numFrames frames and stripes
// stripes.
func freeListBytes(numFrames uint32, stripes int) int64 {
	return int64(numFrames)*4 + int64(stripes)*int64(unsafe.Sizeof(freeStripe{}))
}
