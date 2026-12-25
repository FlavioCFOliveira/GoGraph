package count

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
)

// Reader-safe reuse of delta-log chunks (task 3530, decision D628).
//
// A chunk dropped from a stripe's view by [Counts.trimLocked] may still be in
// use: [Counts.Count] and [Counts.foldCell] read views without the stripe's
// mutex, so a reader that loaded the previous view can still be summing the
// dropped chunk. Resetting the chunk under that reader would make it miss
// deltas it must count. The reader's `ts <= s` filter does not make this safe.
//
// # Scheme
//
// Grace periods are detected by two-parity reader counters, the shape of
// Linux SRCU (kernel/rcu/srcutree.c), with crossbeam-epoch's rule that a
// retired object is reclaimed two epoch advances after it was unlinked:
//
//   - a reader [chunkReclaimer.pin]s before it loads a view and unpins after
//     its last chunk read. To pin, it reads the epoch e and increments the
//     counter of parity e&1 in its per-P slot;
//   - [Counts.trimLocked] unlinks chunks by publishing a new view, THEN reads
//     the epoch t and retires the chunks tagged t;
//   - the epoch advances from e to e+1 only when every slot's counter of
//     parity (e+1)&1 is zero ([chunkReclaimer.tryAdvance]). It is a
//     non-blocking poll: nothing ever waits for a reader;
//   - a chunk tagged t is reused only once the epoch is at least t+2.
//
// Why t+2 suffices: a reader that can hold the chunk loaded the old view
// before the unlink, so it registered on some parity before the tag was read.
// Both advances t→t+1 and t+1→t+2 happen after the tag was read, and between
// them they observe both parities drained, so the reader has unpinned. A
// reader that registers after one of those checks loads its view after the
// check, hence after the unlink, and cannot see the chunk. sync/atomic is
// sequentially consistent in Go, which gives the single order this argument
// needs. A goroutine increments and decrements the same slot, so a slot's
// counter is never below the number of readers active on it.
//
// # Bound
//
// Retired chunks wait in one pool per slot, each holding at most poolChunks.
// A chunk retired into a full pool is left to the garbage collector. The
// memory the pools retain is therefore bounded by
// slots × poolChunks × chunk size: 64 × 1 152 B = 72 KiB per slot. It is
// not charged to the account, whose bytes follow the live log (§15.9).

// poolChunks is the capacity of one slot's pool of retired chunks.
const poolChunks = 64

// rcuSlot is one slot's pair of parity counters, on its own cache line.
type rcuSlot struct {
	n [2]atomic.Int32
	_ [cacheLine - 8]byte
}

// retired is a chunk waiting for its grace period: tag is the epoch read
// after it was unlinked.
type retired struct {
	c   *chunk
	tag uint64
}

// chunkPool is one slot's FIFO of retired chunks. Tags are non-decreasing in
// FIFO order, because each is read under mu after an unlink.
type chunkPool struct {
	mu   sync.Mutex
	head int
	n    int
	ring [poolChunks]retired
	// reused and allocated count the chunks get served from this pool and
	// the chunks it allocated because none was ready. Guarded by mu: a
	// shared counter would be one contended line on the commit path.
	reused    uint64
	allocated uint64
	_         [cacheLine]byte
}

// chunkReclaimer detects grace periods for chunk reuse. It is safe for
// concurrent use; its zero value is not usable, construct it with
// [newChunkReclaimer].
type chunkReclaimer struct {
	epoch atomic.Uint64
	_     [cacheLine - 8]byte

	slots  []rcuSlot
	pools  []chunkPool
	tokens *sync.Pool
}

// newChunkReclaimer returns a reclaimer with n slots drawing per-P slot
// hints from tokens (the [rbToken] pool of the owning [Counts]). n must equal
// the slot count of the owning store's shard locks, whose slot numbers
// [chunkReclaimer.pinAt] accepts as hints.
func newChunkReclaimer(n int, tokens *sync.Pool) *chunkReclaimer {
	return &chunkReclaimer{
		slots:  make([]rcuSlot, n),
		pools:  make([]chunkPool, n),
		tokens: tokens,
	}
}

// slot returns the caller's preferred slot. The token is a hint for
// affinity, never a correctness input: any slot is correct, because a reader
// decrements the counter it incremented.
func (r *chunkReclaimer) slot() int {
	t, _ := r.tokens.Get().(*rbToken)
	if t == nil {
		t = new(rbToken)
	}
	if t.idx == 0 {
		t.idx = 1 + int(rand.UintN(uint(len(r.slots)))) //nolint:gosec // G115: len(slots) >= 1 by construction.
	}
	s := (t.idx - 1) % len(r.slots)
	r.tokens.Put(t)
	return s
}

// pinned is a reader's registration; [chunkReclaimer.unpin] releases it.
type pinned struct {
	slot int
	par  uint64
}

// pin registers a reader: no chunk the reader reaches through a view it
// loads afterwards is reused until it unpins.
func (r *chunkReclaimer) pin() pinned { return r.pinAt(-1) }

// pinAt is pin on slot hint, which must be below the slot count; a negative
// hint draws the caller's slot.
func (r *chunkReclaimer) pinAt(hint int) pinned {
	s := hint
	if s < 0 {
		s = r.slot()
	}
	par := r.epoch.Load() & 1
	r.slots[s].n[par].Add(1)
	return pinned{slot: s, par: par}
}

// unpin releases p.
func (r *chunkReclaimer) unpin(p pinned) {
	r.slots[p.slot].n[p.par].Add(-1)
}

// tryAdvance advances the epoch by one when no reader is registered on the
// parity the advance reuses. It never waits.
func (r *chunkReclaimer) tryAdvance() {
	e := r.epoch.Load()
	par := (e + 1) & 1
	for i := range r.slots {
		if r.slots[i].n[par].Load() != 0 {
			return
		}
	}
	r.epoch.CompareAndSwap(e, e+1)
}

// retire hands chunks, already unlinked from every view a new reader can
// load, to the pool of the caller's slot. Chunks that do not fit are left to
// the garbage collector.
func (r *chunkReclaimer) retire(chunks []*chunk) {
	if len(chunks) == 0 {
		return
	}
	r.retireAt(r.slot(), chunks)
}

// retireAt is retire into the pool of slot s.
func (r *chunkReclaimer) retireAt(s int, chunks []*chunk) {
	p := &r.pools[s]
	p.mu.Lock()
	// The tag is read after the unlink (the caller published the new view
	// before calling retire) and under mu, so tags stay non-decreasing.
	tag := r.epoch.Load()
	for _, c := range chunks {
		if len(c.e) != chunkEntries {
			continue // one of the first chunks of a stripe, too small to serve again
		}
		if p.n == poolChunks {
			break
		}
		p.ring[(p.head+p.n)%poolChunks] = retired{c: c, tag: tag}
		p.n++
	}
	p.mu.Unlock()
}

// get returns a reset chunk whose grace period has passed, or a new one.
func (r *chunkReclaimer) get() *chunk { return r.getAt(r.slot()) }

// getAt is get from the pool of slot s.
func (r *chunkReclaimer) getAt(s int) *chunk {
	p := &r.pools[s]
	p.mu.Lock()
	for attempt := 0; p.n > 0; attempt++ {
		e := &p.ring[p.head]
		if e.tag+2 <= r.epoch.Load() {
			c := e.c
			*e = retired{}
			p.head = (p.head + 1) % poolChunks
			p.n--
			p.reused++
			p.mu.Unlock()
			c.n.Store(0)
			c.sum = 0
			c.maxTS = 0
			return c
		}
		if attempt == 2 {
			break
		}
		r.tryAdvance()
	}
	p.allocated++
	p.mu.Unlock()
	return newChunk()
}

// counts returns the chunks served from the pools and the chunks allocated.
func (r *chunkReclaimer) counts() (reused, allocated uint64) {
	for i := range r.pools {
		p := &r.pools[i]
		p.mu.Lock()
		reused += p.reused
		allocated += p.allocated
		p.mu.Unlock()
	}
	return reused, allocated
}
