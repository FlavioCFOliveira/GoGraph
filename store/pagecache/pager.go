package pagecache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// FrameSource supplies the FREE frames the fault path fills. [Evictor] (sprint
// 382 task 3402) implements it: free list, CLOCK sweep, cooperative eviction of
// clean frames, [ErrCacheExhausted] after bounded laps (3390 C8).
//
// Implementations are safe for concurrent use by any number of goroutines.
type FrameSource interface {
	// AcquireFree returns a frame whose exclusive latch the caller now holds,
	// in state FREE, bound to [Unbound], clean and unpinned. It honours ctx
	// while it waits and returns a typed error when no frame can be found.
	AcquireFree(ctx context.Context) (uint32, error)
	// ReleaseFree takes back a frame obtained from AcquireFree and not used:
	// FREE, [Unbound], clean, unpinned, and no longer latched by the caller.
	ReleaseFree(f uint32)
}

// WALGate is the WAL-before-data hook of the write-back path: a page never
// reaches its data file before the WAL record covering its page LSN is durable
// (storage format §15.1, sprint 382 D1a steal policy; PostgreSQL REL_18_7
// FlushBuffer calls XLogFlush(page LSN) before the write, bufmgr.c:4307-4371).
// The paged engine's *wal.Writer implements it ([wal.Writer.EnsureDurable],
// task 3411): a lock-free durable-position check, else a group-committed WAL
// force.
//
// Implementations are safe for concurrent use by any number of goroutines.
type WALGate interface {
	// EnsureDurable returns once the WAL is durable at least up to lsn, a page
	// LSN (the end position of the last record applied to the page, §14.1).
	// An error is the WAL's sticky failure: the Pager fail-stops on it.
	EnsureDurable(lsn uint64) error
}

// durableLog is implemented by a [WALGate] that knows how far the log is durable
// (*wal.Writer). The Pager then refuses a page that is newer than the log.
type durableLog interface {
	// DurablePos is the durable end of the log, one atomic load.
	DurablePos() int64
}

// DefaultMaxConcurrentIO is the default bound on concurrent data-file reads
// and writes of a Pager: the queue depth measured on Darwin with F_NOCACHE
// (8 workers, 22 125 IOPS cold vs 2 372 at QD1; task 3384 FINDING 4197).
// Deeper queues were not measured (3390 C8: at most a few dozen until a
// deeper queue is shown to pay).
const DefaultMaxConcurrentIO = 8

// maxConcurrentIO caps the configurable I/O bound.
const maxConcurrentIO = 1024

// optimisticRetries is the number of optimistic attempts ReadPage makes before
// it falls back to the shared latch (3390 C4).
const optimisticRetries = 4

// ErrFailed is the fail-stop state of a Pager: a page read from disk failed
// its checksum or structural checks, a data-file fsync or page write failed,
// or the WAL gate reported its sticky failure. Every later call returns an
// error wrapping ErrFailed and the original cause; the store reports itself
// unavailable (docs/storage-format-v1.md §17) and is never repaired in place.
// ErrFailed wraps [pagefile.ErrStoreUnavailable], so every Pager fail-stop
// error satisfies errors.Is(err, pagefile.ErrStoreUnavailable).
var ErrFailed = fmt.Errorf("pagecache: page I/O failed; store stopped: %w", pagefile.ErrStoreUnavailable)

// PagerConfig configures [NewPager]. The Pager uses, but does not own, the
// arena, frame table, page table and files: their owner closes them after
// [Pager.Close].
//
// A PagerConfig is a plain value; NewPager does not retain it.
type PagerConfig struct {
	// StoreID is the id of the store; page checksums start from it.
	StoreID uint64
	// Arena is the frame memory; its page size must equal pagefile.PageSize.
	Arena *Arena
	// Frames is the frame metadata of Arena (same frame count).
	Frames *FrameTable
	// Pages is the page table; it must have a file slot for every kind in
	// Files (page-table file index = pagefile.FileKind).
	Pages *PageTable
	// Files maps each data-file kind to its open file.
	Files map[pagefile.FileKind]pagefile.File
	// Source supplies FREE frames to faults.
	Source FrameSource
	// WAL is the WAL-before-data hook.
	WAL WALGate
	// MaxConcurrentIO bounds concurrent data-file reads and writes; 0
	// selects DefaultMaxConcurrentIO.
	MaxConcurrentIO int
	// Acct, when non-nil, is charged for the I/O scratch buffers
	// (MaxConcurrentIO pages) and the write-back state (32 bytes
	// per frame).
	Acct *memtrack.Account
}

// Pager is the page cache's I/O layer (sprint 382 task 3400): it fills frames
// from the data files and writes them back, under the latch protocol of
// [FrameTable] and the rules of docs/storage-format-v1.md §4.3, §4.4, §15.1:
//
//   - [Pager.Fault] makes a page resident. Concurrent faults of one page share
//     one read: the first faulter installs its frame in the page table
//     (state FILLING, exclusive latch held) and the others park on it
//     (3390 C8). No other latch is held across the read.
//   - every read is verified under the filling exclusive latch: an all-zero
//     page is a valid empty page; otherwise CRC32C and §4.4 structure, and a
//     failure fail-stops the Pager ([ErrFailed]) (3392 R8). So does a page
//     whose LSN is past the durable end of the log, which write-back never
//     leaves (rmp #3992);
//   - [Pager.NewPage] binds a zeroed frame without reading the file and
//     returns it exclusively latched (PostgreSQL RBM_ZERO_AND_LOCK,
//     xlogutils.c:388-400, REL_18_7): the page allocator and redo of full-page
//     images and WILL_INIT blocks use it;
//   - [Pager.WriteBack] copies a dirty frame under its shared latch, releases
//     the latch, makes the WAL durable up to the copy's page LSN and that of
//     any content NewPage discarded from the frame, sets the checksum on the
//     copy and writes it unless a newer copy of the frame was
//     already written, then clears DIRTY only if the frame did not change
//     meanwhile; the frame stays pinned until the write-back ends;
//   - [Pager.SyncFile] fsyncs a data file; an fsync failure is fail-stop,
//     never retried (docs/isolation-design.md fsync policy).
//
// Large sequential operations fault through a [Ring] (buffer access
// strategy) instead, so that they recycle their own frames; [Pager.Stats]
// counts hits, faults, page I/O and limiter waits for the metrics.
//
// One admission limiter bounds every data-file read and write of the Pager;
// each of its slots owns one page-aligned scratch buffer, so DirectIO buffer
// alignment holds for write-back copies.
//
// Pager is safe for concurrent use by any number of goroutines. The hit path
// of Fault is lock-free (a page-table lookup, two atomic loads, the CLOCK
// touch and the hit counter, hitcount.go) and does not check its context. Close
// must not run concurrently with any other method.
//
// Cancellation: a fault checks ctx before it takes a frame to read a page and
// before it waits for a page being filled; [Pager.LatchExclusive] and
// [Pager.ReadPage] check it once per call; every latch, frame and I/O-slot
// wait honours it. A [Pager.Fault] or [Ring.Fault] that finds its page
// resident returns without checking ctx (task 3607: the check was 2.6% of the
// query CPU). A loop that faults many resident pages therefore observes
// cancellation through its own check, once per row, page or step, as every
// scan, cursor and chain walk of the store does (docs/page-cache.md §2).
type Pager struct {
	arena  *Arena
	frames *FrameTable
	pages  *PageTable
	files  [pagefile.FileKindUndo + 1]pagefile.File
	source FrameSource
	seed   pagefile.Seed
	// bounds holds, per file kind, the meta slot that says which pages must have been
	// written (pagefile.MustBeWritten). It is 0 until redo has run, and only grows.
	bounds [pagefile.FileKindUndo + 1]atomic.Uint64
	wal    WALGate
	log    durableLog // wal, when it implements it; nil otherwise

	scratch *Arena      // one page per I/O slot
	slots   chan uint32 // I/O admission limiter: free scratch slots
	wb      []wbFrame   // per-frame write-back state, indexed by frame

	acct      *memtrack.Account
	acctBytes int64

	failed atomic.Pointer[error]
	closed atomic.Bool

	stats pagerCounters
	hits  *hitCounter
}

// wbFrame orders the write-backs of one frame (rmp #3729). Two write-backs of
// a frame overlap freely while they wait for the WAL; their data-file writes
// do not: each write-back draws a ticket with its copy, and writes its copy
// under mu only if no write of a later ticket has completed. Without it, an
// older copy delayed in the WAL force could overwrite a newer image another
// write-back had already written and marked clean (a lost write).
//
// It also holds the page LSN that [Pager.NewPage] discards when it zeroes a
// resident page (rmp #3950).
type wbFrame struct {
	mu      sync.Mutex    // held across one data-file write of the frame's page
	written uint64        // guarded by mu: the newest ticket written to the file
	tickets atomic.Uint64 // the last ticket drawn; drawn under the shared latch
	// discarded is the highest page LSN NewPage zeroed in the frame: written
	// under the exclusive latch, read under the shared latch. It is never
	// reset: a frame is rebound only when clean, and the WAL is then durable
	// up to it, so for the next page it costs one comparison.
	discarded uint64
}

// wbFrameBytes is the RAM of one frame's write-back state, charged
// with the I/O buffers.
const wbFrameBytes = int64(unsafe.Sizeof(wbFrame{}))

// NewPager returns the I/O layer over cfg. It validates the configuration
// (wrapping [ErrInvalidConfig]) and allocates the scratch buffers and the
// per-frame write-back state, charged to cfg.Acct when set.
func NewPager(cfg *PagerConfig) (*Pager, error) {
	switch {
	case cfg == nil:
		return nil, fmt.Errorf("%w: nil pager configuration", ErrInvalidConfig)
	case cfg.Arena == nil || cfg.Frames == nil || cfg.Pages == nil:
		return nil, fmt.Errorf("%w: pager needs an arena, a frame table and a page table", ErrInvalidConfig)
	case cfg.Source == nil || cfg.WAL == nil:
		return nil, fmt.Errorf("%w: pager needs a frame source and a WAL gate", ErrInvalidConfig)
	case cfg.Arena.PageSize() != pagefile.PageSize:
		return nil, fmt.Errorf("%w: arena page size %d is not the format page size %d",
			ErrInvalidConfig, cfg.Arena.PageSize(), pagefile.PageSize)
	case cfg.Frames.NumFrames() != cfg.Arena.NumFrames():
		return nil, fmt.Errorf("%w: frame table has %d frames, arena %d",
			ErrInvalidConfig, cfg.Frames.NumFrames(), cfg.Arena.NumFrames())
	}
	n := cfg.MaxConcurrentIO
	if n == 0 {
		n = DefaultMaxConcurrentIO
	}
	if n < 0 || n > maxConcurrentIO {
		return nil, fmt.Errorf("%w: MaxConcurrentIO %d not in [1, %d]", ErrInvalidConfig, cfg.MaxConcurrentIO, maxConcurrentIO)
	}
	p := &Pager{
		arena:  cfg.Arena,
		frames: cfg.Frames,
		pages:  cfg.Pages,
		source: cfg.Source,
		wal:    cfg.WAL,
		seed:   pagefile.SeedOf(cfg.StoreID),
		acct:   cfg.Acct,
		hits:   new(hitCounter),
	}
	p.log, _ = cfg.WAL.(durableLog) // nil without the position
	cfg.Frames.arena = cfg.Arena
	for k, f := range cfg.Files {
		if !k.Valid() || f == nil {
			return nil, fmt.Errorf("%w: data file %s", ErrInvalidConfig, k)
		}
		if int(k) >= len(cfg.Pages.files) {
			return nil, fmt.Errorf("%w: page table has no slot for %s", ErrInvalidConfig, k)
		}
		p.files[k] = f
	}
	bytes := int64(n)*pagefile.PageSize + int64(cfg.Frames.NumFrames())*wbFrameBytes
	if p.acct != nil {
		if err := p.acct.Reserve(bytes); err != nil {
			return nil, fmt.Errorf("pagecache: pager I/O buffers: %w", err)
		}
		p.acctBytes = bytes
	}
	scratch, err := NewArena(int64(n)*pagefile.PageSize, pagefile.PageSize)
	if err != nil {
		p.releaseAcct()
		return nil, fmt.Errorf("pagecache: pager I/O buffers: %w", err)
	}
	p.scratch = scratch
	p.wb = make([]wbFrame, cfg.Frames.NumFrames())
	p.slots = make(chan uint32, n)
	for i := range uint32(n) {
		p.slots <- i
	}
	return p, nil
}

// Close ends the pager and returns its budget reservation. It is idempotent. A
// goroutine that did not end in time may still be inside a method: its scratch
// buffer stays valid (see [Arena.Close]), and a read or a write that fails because
// the files were closed after the pager reports [ErrClosed], not a failure of the
// store.
func (p *Pager) Close() error {
	if p.closed.Swap(true) {
		return nil
	}
	p.releaseAcct()
	return p.scratch.Close()
}

// closedErr returns an error wrapping [ErrClosed] when err is that of a file which
// was closed with the pager, and nil otherwise.
func (p *Pager) closedErr(err error) error {
	if p.closed.Load() && errors.Is(err, os.ErrClosed) {
		return fmt.Errorf("%w: %w", ErrClosed, err)
	}
	return nil
}

func (p *Pager) releaseAcct() {
	if p.acct != nil && p.acctBytes > 0 {
		p.acct.Release(p.acctBytes)
		p.acctBytes = 0
	}
}

// Err returns nil while the Pager is healthy, and the fail-stop error
// (wrapping [ErrFailed] and its cause) once it has failed.
func (p *Pager) Err() error {
	if e := p.failed.Load(); e != nil {
		return *e
	}
	return nil
}

// Fail fail-stops the Pager with cause, as a page I/O failure does: from then
// on no page is written back and every later call returns an error wrapping
// [ErrFailed] and the first cause. It returns the Pager's fail-stop error. A
// component whose own goroutine panicked uses it to stop the store (sprint
// 382 D653). Safe for concurrent use.
func (p *Pager) Fail(cause error) error { return p.fail(cause) }

// fail records the first fail-stop cause and returns the Pager's error.
func (p *Pager) fail(cause error) error {
	if err := p.closedErr(cause); err != nil {
		return err
	}
	e := fmt.Errorf("%w: %w", ErrFailed, cause)
	p.failed.CompareAndSwap(nil, &e)
	return p.Err()
}

// file returns the data file of k and the binding of page, or an error for
// an unregistered kind or an out-of-range page.
func (p *Pager) file(k pagefile.FileKind, page uint64) (pagefile.File, Binding, error) {
	if !k.Valid() || p.files[k] == nil {
		return nil, Unbound, fmt.Errorf("%w: data file %s not registered", ErrPageOutOfRange, k)
	}
	if page > MaxPageNo {
		return nil, Unbound, fmt.Errorf("%w: %s page %d", ErrPageOutOfRange, k, page)
	}
	if page >= nearPages && !p.pages.covers(uint8(k), page) {
		if err := p.checkFar(k, page); err != nil {
			return nil, Unbound, err
		}
	}
	return p.files[k], MakeBinding(uint8(k), page), nil
}

// nearPages is the number of pages of a data file that may be asked for whatever the size of
// the file: 256 GiB, whose page-table directory takes 32 KiB.
const nearPages = 1 << 24

// checkFar refuses a page far past the end of data file k. A page number comes from another
// page, whose checksum does not prove that this store wrote it, and the directory of the
// page table grows with the highest page asked for: one crafted number would take up to
// 1 TiB (rmp #4052). The file may be behind the pages of a running store, which grow it as
// they are written, but not by several times its size.
func (p *Pager) checkFar(k pagefile.FileKind, page uint64) error {
	fi, err := p.files[k].Stat()
	if err != nil {
		if cerr := p.closedErr(err); cerr != nil {
			return cerr
		}
		return fmt.Errorf("pagecache: size of %s: %w: %w", k, pagefile.ErrIOFailure, err)
	}
	if page/4 < nearPages/4+uint64(max(fi.Size(), 0))/pagefile.PageSize {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrPageOutOfRange, &pagefile.CorruptError{File: k, Page: page, Reason: "page number far past the end of the file"})
}

// acquireSlot takes an I/O slot, waiting while every slot is in use.
func (p *Pager) acquireSlot(ctx context.Context) (uint32, error) {
	select {
	case s := <-p.slots:
		return s, nil
	default:
	}
	p.stats.ioWaits.Add(1)
	select {
	case s := <-p.slots:
		return s, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// tryAcquireSlot takes an I/O slot only when one is free at once: advisory
// reads (prefetch) never queue behind demand faults for the limiter.
func (p *Pager) tryAcquireSlot() (uint32, bool) {
	select {
	case s := <-p.slots:
		return s, true
	default:
		return 0, false
	}
}

// releaseSlot returns an I/O slot.
func (p *Pager) releaseSlot(s uint32) { p.slots <- s }

// giveBack detaches f (exclusively latched by the caller, holding no page),
// releases its latch — waking goroutines parked on it, which then retry
// through the page table — and returns it to the frame source.
func (p *Pager) giveBack(f uint32) {
	p.frames.Bind(f, Unbound)
	p.frames.SetFrameState(f, FrameFree)
	p.frames.ExclusiveRelease(f)
	p.source.ReleaseFree(f)
}

// acquire takes a FREE frame, exclusively latched, for a fault or a new page:
// from the frame source (r == nil, slot -1) or recycled by ring r, which
// reports the ring slot the frame fills.
func (p *Pager) acquire(ctx context.Context, r *Ring) (uint32, int, error) {
	if r == nil {
		f, err := p.source.AcquireFree(ctx)
		return f, -1, err
	}
	return r.acquire(ctx)
}

// drop gives back frame f, acquired for ring slot slot of r (if any) and not
// used, and empties that slot.
func (p *Pager) drop(f uint32, r *Ring, slot int) {
	p.giveBack(f)
	if r != nil {
		r.put(slot, UnmappedFrame, Unbound)
	}
}

// touch records an access to frame f: a CLOCK usage increment for the default
// strategy, or at most usage 1 for a ring access, so that a scan never makes
// its pages look hot to the shared CLOCK (PostgreSQL REL_18_7 PinBuffer,
// bufmgr.c:3119-3133: "Ring buffers shouldn't evict others from pool").
func (p *Pager) touch(f uint32, r *Ring) {
	if r == nil {
		p.frames.Touch(f)
		return
	}
	p.frames.touchOnce(f)
}

// touchFrom is touch for a hit whose state word st was just loaded: a frame
// whose usage the access would not raise (saturated, or nonzero under a
// ring) is not loaded again, so a hit on a hot frame reads its state word
// once (task 3607).
func (p *Pager) touchFrom(f uint32, st State, r *Ring) {
	if r == nil {
		if st.Usage() < UsageMax {
			p.frames.Touch(f)
		}
		return
	}
	if st.Usage() == 0 {
		p.frames.touchOnce(f)
	}
}

// Fault makes page of data file k resident and returns its frame, recording
// the access in the frame's CLOCK usage counter ([FrameTable.Touch]). The frame
// index is a hint, exactly as a page-table lookup: the caller confirms it with
// [FrameTable.OptimisticBegin] or after taking a latch, and faults again when
// the binding no longer matches (the page may be evicted at any time once
// Fault returns; pins hold it, 3390 C1).
//
// A page at or beyond the end of the file reads as an all-zero page (§1.8).
// Fault honours ctx while it waits for a frame, for an I/O slot, or for a
// concurrent fault of the same page, and checks it before it reads; a hit on a
// resident page does not check ctx, so a cancelled ctx still returns a
// resident page. It fails with ctx's error, the frame
// source's error, an error wrapping [ErrPageOutOfRange] for an unregistered
// file or a page above [MaxPageNo], the read error of the file wrapped with
// [pagefile.ErrIOFailure] (the Pager stays healthy), or [ErrFailed] when the
// page fails verification or the Pager has failed.
func (p *Pager) Fault(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, error) {
	return p.fault(ctx, k, page, nil)
}

// ReadResident is the hit path of [Pager.Fault] fused with one optimistic
// section ([FrameTable.OptimisticBegin], [Arena.CopyWords],
// [FrameTable.Validate]): when page of data file k is resident, bound and not
// exclusively latched, it records the access as Fault does (CLOCK usage, hit
// count), copies words [0, len(head)) into head and words [first,
// first+len(dst)) into dst, and returns the frame and the version the copy
// validated against, with ok true. One load of the frame's state and binding
// serves both the hit test and the section's start (task 3610).
//
// ok is false, with head and dst undefined, when the page is not resident,
// is being filled or evicted, is exclusively latched, changed during the copy,
// or the Pager has failed: the caller then takes its fault, optimistic and
// shared-latch path, which reports any error. It never waits, does no I/O and,
// like a hit of Fault, does not check a context. first+len(dst) must not
// exceed the page. Safe for concurrent use; allocates nothing.
func (p *Pager) ReadResident(k pagefile.FileKind, page uint64, head []uint64, first int, dst []uint64) (frame uint32, v Version, ok bool) {
	if page > MaxPageNo || p.failed.Load() != nil {
		return UnmappedFrame, 0, false
	}
	f, ok := p.pages.Lookup(uint8(k), page)
	if !ok {
		return UnmappedFrame, 0, false
	}
	s := p.frames.state[f].Load()
	if s&bitX != 0 || s&frameStateMask != uint64(FrameBound)<<frameStateShift ||
		p.frames.binding[f].Load() != uint64(MakeBinding(uint8(k), page)) {
		return UnmappedFrame, 0, false
	}
	p.touchFrom(f, State(s), nil)
	p.hits.inc()
	p.arena.CopyWords(f, 0, head)
	p.arena.CopyWords(f, first, dst)
	if !p.frames.Validate(f, Version(s&validateMask)) {
		return UnmappedFrame, 0, false
	}
	return f, Version(s & validateMask), true
}

// LatchExclusive makes page of data file k resident and returns its frame with
// the exclusive latch held and the binding checked: the fault, then
// [FrameTable.ExclusiveAcquireBound], faulting again whenever the frame was
// rebound meanwhile. It is the one way to latch a page while other latches are
// held: the wait never lands on a frame eviction gave to another page (sprint
// 382 task 3436, FINDING 4651). Under a [TryOnly] context a held latch fails
// with [ErrWouldBlock]. Errors are those of [Pager.Fault] and ctx's.
//
// A method of ctx may panic here, and the caller may hold other latches: a
// section that holds a latch releases it in a deferred call (rmp #3969).
func (p *Pager) LatchExclusive(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, error) {
	// Checked once per call: the fault below does not check ctx on a hit, and
	// write loops (chain writes, tree retirement, page reclamation) observe
	// cancellation here.
	if err := ctx.Err(); err != nil {
		return UnmappedFrame, err
	}
	b := MakeBinding(uint8(k), page)
	for {
		f, err := p.fault(ctx, k, page, nil)
		if err != nil {
			return UnmappedFrame, err
		}
		ok, err := p.frames.ExclusiveAcquireBound(ctx, f, b)
		if err != nil {
			return UnmappedFrame, err
		}
		if ok {
			return f, nil
		}
	}
}

// fault is [Pager.Fault] for the default access strategy (r == nil) or for
// scan ring r ([Ring.Fault]): with a ring, a hit raises the usage counter to
// 1 at most and a miss fills a frame recycled by the ring (task 3403).
func (p *Pager) fault(ctx context.Context, k pagefile.FileKind, page uint64, r *Ring) (uint32, error) {
	file, b, err := p.file(k, page)
	if err != nil {
		return UnmappedFrame, err
	}
	fileIdx := uint8(k)
	for {
		if err := p.Err(); err != nil {
			return UnmappedFrame, err
		}
		if f, ok := p.pages.Lookup(fileIdx, page); ok {
			if st := p.frames.State(f); p.frames.Binding(f) == b && st.FrameState() == FrameBound {
				p.touchFrom(f, st, r)
				p.hits.inc()
				return f, nil
			}
			// ctx is checked before every wait and every read, never on a
			// hit: a resident page costs no context check (task 3607).
			if err := ctx.Err(); err != nil {
				return UnmappedFrame, err
			}
			// Another goroutine is filling the frame (or eviction is detaching
			// it): wait for its exclusive latch, then look again. The wait
			// ends early when the frame passes to another page, so a caller
			// holding a latch never waits on an unrelated page.
			if err := p.frames.WaitUnlockedBound(ctx, f, b); err != nil {
				return UnmappedFrame, err
			}
			if !p.frames.Holds(f, b) {
				// A stale entry that eviction is removing: let it finish.
				runtime.Gosched()
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return UnmappedFrame, err
		}
		f, filled, err := p.faultMiss(ctx, file, k, page, b, r)
		if err != nil {
			return UnmappedFrame, err
		}
		if !filled {
			// A concurrent fault of the same page won: share its read.
			if err := p.frames.WaitUnlockedBound(ctx, f, b); err != nil {
				return UnmappedFrame, err
			}
			continue
		}
		return f, nil
	}
}

// faultMiss reads page of data file k, not resident, into a frame of ring r or
// of the default strategy, and returns the frame. filled is false when a
// concurrent fault installed the page first: f is then that fault's frame. The
// frame taken for the read goes back on every other outcome, a panic of ctx
// included.
func (p *Pager) faultMiss(ctx context.Context, file pagefile.File, k pagefile.FileKind, page uint64, b Binding, r *Ring) (f uint32, filled bool, err error) {
	f, slot, err := p.acquire(ctx, r)
	if err != nil {
		return UnmappedFrame, false, err
	}
	fileIdx := uint8(k)
	bound := false
	defer func(mine uint32) {
		if filled {
			return
		}
		if bound {
			p.pages.Unbind(fileIdx, page, mine)
		}
		p.drop(mine, r, slot)
	}(f)
	// FILLING before the page-table entry is visible: a concurrent
	// faulter that finds the entry waits for this fill
	// ([FrameTable.Holds]) instead of spinning on a FREE frame.
	p.frames.SetFrameState(f, FrameFilling)
	got, bound, err := p.pages.Bind(fileIdx, page, f)
	if err != nil {
		return UnmappedFrame, false, err
	}
	if !bound {
		return got, false, nil
	}
	if err := p.fill(ctx, f, file, k, page); err != nil {
		return UnmappedFrame, false, err
	}
	p.frames.Bind(f, b)
	p.frames.SetFrameState(f, FrameBound)
	p.touch(f, r)
	p.frames.ExclusiveRelease(f)
	p.stats.faults.Add(1)
	if r != nil {
		r.put(slot, f, b)
	}
	return f, true, nil
}

// fill reads page of file k into frame f, which the caller holds exclusively
// in state FILLING after FREE, and verifies it (§4.3, §4.4, 3392 R8). A
// verification failure fail-stops the Pager.
func (p *Pager) fill(ctx context.Context, f uint32, file pagefile.File, k pagefile.FileKind, page uint64) error {
	slot, err := p.acquireSlot(ctx)
	if err != nil {
		return err
	}
	defer p.releaseSlot(slot)
	return p.fillSlot(slot, f, file, k, page)
}

// fillSlot is fill with I/O slot already held by the caller.
func (p *Pager) fillSlot(slot, f uint32, file pagefile.File, k pagefile.FileKind, page uint64) error {
	dst := p.arena.Frame(f)
	if raceBuild {
		dst = p.scratch.Frame(slot)
	}
	n, err := file.ReadAt(dst, int64(page)*pagefile.PageSize) //nolint:gosec // G115: page <= MaxPageNo (2^48-1), so the offset is below 2^62.
	if err != nil && !errors.Is(err, io.EOF) {
		if cerr := p.closedErr(err); cerr != nil {
			return cerr
		}
		return fmt.Errorf("pagecache: read %s page %d: %w: %w", k, page, pagefile.ErrIOFailure, err)
	}
	p.stats.pagesRead.Add(1)
	// Bytes past the end of the file read as zero (§1.8); a page cut short by
	// a torn extension is then caught by its checksum.
	clear(dst[n:])
	if err := p.check(dst, k, page); err != nil {
		return err
	}
	if raceBuild {
		p.arena.StoreWords(f, 0, p.scratch.Words(slot))
	}
	return nil
}

// check verifies img, the PageSize bytes read from page of data file k (§4.3, §4.4, 3392 R8). A
// failure fail-stops the Pager.
func (p *Pager) check(b []byte, k pagefile.FileKind, page uint64) error {
	img := (*[pagefile.PageSize]byte)(b)
	empty, err := pagefile.VerifyCRC(img, page, k, p.seed)
	if err != nil {
		p.stats.checksumFailures.Add(1)
		return p.fail(err)
	}
	if bound := p.bounds[k].Load(); empty && bound != 0 && pagefile.MustBeWritten(k, page, bound) {
		// The page was initialised in the record that raised the bound, and no write-back
		// of it can hold zeros (§1.8).
		p.stats.checksumFailures.Add(1)
		return p.fail(&pagefile.CorruptError{File: k, Page: page, Reason: "page is all-zero, but it was written: the file has lost it"})
	}
	if !empty {
		h, err := pagefile.DecodeHeader(img[:])
		if err == nil {
			err = h.Validate(k, page)
		}
		if err != nil {
			p.stats.checksumFailures.Add(1)
			return p.fail(err)
		}
		// Write-back forces the log up to the page's LSN first, so a page on disk is
		// never newer than the durable log, unless the log lost its end (rmp #3992).
		// Its changes could then belong to a transaction nothing else knows.
		if p.log != nil && h.LSN > uint64(p.log.DurablePos()) { //nolint:gosec // G115: log positions are non-negative
			return p.fail(&pagefile.CorruptError{File: k, Page: page, Reason: "page is newer than the end of the write-ahead log: the log has lost its last records"})
		}
	}
	return nil
}

// Bound returns the value given to [Pager.RaiseBound] for data file k.
func (p *Pager) Bound(k pagefile.FileKind) uint64 { return p.bounds[k].Load() }

// RaiseBound tells the Pager that the meta slot pagefile.BoundSlot(k) of data file k holds
// v. From then on a page that the slot covers and that reads as zeros is corruption. The
// caller has logged the record that raised the slot and initialised the pages, or redo has
// run. The bound never goes down.
func (p *Pager) RaiseBound(k pagefile.FileKind, v uint64) {
	b := &p.bounds[k]
	for {
		cur := b.Load()
		if v <= cur || b.CompareAndSwap(cur, v) {
			return
		}
	}
}

// NewPage binds page of data file k to a zeroed frame without reading the
// file and returns the frame with its exclusive latch held by the caller
// (PostgreSQL RBM_ZERO_AND_LOCK). If the page is already resident, its frame
// is latched and zeroed in place (its DIRTY bit and recLSN are kept, which is
// conservative), and its page LSN is remembered: whatever the caller does with
// the frame, it is not written before the WAL is durable up to that LSN. The
// caller initialises the page, marks the frame dirty with
// [FrameTable.MarkDirty] before it reserves the WAL record (§15.1), sets the
// page LSN, and releases with [FrameTable.ExclusiveRelease]. A caller that
// gives up before it changed the page releases the frame as it is: a page of
// zeros is a valid empty page (§1.8).
//
// Per §15.1 the caller holds no other data latch that a NewPage wait could
// deadlock against: NewPage may wait for a frame and for the page's latch,
// honouring ctx. Errors are those of [Pager.Fault] except read errors.
func (p *Pager) NewPage(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, error) {
	return p.newPage(ctx, k, page, nil)
}

// newPage is [Pager.NewPage] for the default access strategy (r == nil) or
// for ring r ([Ring.NewPage]).
func (p *Pager) newPage(ctx context.Context, k pagefile.FileKind, page uint64, r *Ring) (uint32, error) {
	if _, _, err := p.file(k, page); err != nil {
		return UnmappedFrame, err
	}
	b := MakeBinding(uint8(k), page)
	fileIdx := uint8(k)
	for {
		if err := p.Err(); err != nil {
			return UnmappedFrame, err
		}
		if f, ok := p.pages.Lookup(fileIdx, page); ok {
			got, err := p.frames.ExclusiveAcquireBound(ctx, f, b)
			if err != nil {
				return UnmappedFrame, err
			}
			if got {
				p.wb[f].discarded = max(p.wb[f].discarded, atomic.LoadUint64(&p.arena.Words(f)[0]))
				p.zero(f)
				p.touch(f, r)
				return f, nil
			}
			if !p.frames.Holds(f, b) {
				// The entry was stale or is being removed: let its owner
				// finish before looking again.
				runtime.Gosched()
			}
			continue
		}
		f, slot, err := p.acquire(ctx, r)
		if err != nil {
			return UnmappedFrame, err
		}
		p.frames.SetFrameState(f, FrameFilling) // see fault
		_, installed, err := p.pages.Bind(fileIdx, page, f)
		if err != nil {
			p.drop(f, r, slot)
			return UnmappedFrame, err
		}
		if !installed {
			p.drop(f, r, slot)
			continue
		}
		p.zero(f)
		p.frames.Bind(f, b)
		p.frames.SetFrameState(f, FrameBound)
		p.touch(f, r)
		if r != nil {
			r.put(slot, f, b)
		}
		return f, nil
	}
}

// zero clears frame f with atomic stores; the caller holds its exclusive
// latch, and stale optimistic readers may still copy it (§1.3).
func (p *Pager) zero(f uint32) {
	words := p.arena.Words(f)
	for i := range words {
		atomic.StoreUint64(&words[i], 0)
	}
}

// WriteBack writes dirty frame f to its data file (§15.1): it takes an I/O
// slot and the frame's shared latch together ([Pager.slotAndShared]), and
// returns nil at once when the frame is not BOUND or not dirty. Otherwise it
// pins the frame, copies the page into the slot's buffer, releases the latch,
// calls [WALGate.EnsureDurable] with the copy's page LSN, sets the checksum on
// the copy (a stable image, PostgreSQL PageSetChecksumCopy, bufpage.c:1509)
// unless it is all zero, and writes it; it then clears DIRTY only if no exclusive latch was taken
// since the copy ([FrameTable.CleanIfUnchanged]). No latch is held across the
// WAL force or the write, and no I/O slot is held while it waits for the
// latch.
//
// A page that [Pager.NewPage] zeroed and its caller released unlogged (a
// cancelled allocation) has page LSN 0, but writing it destroys the page's
// earlier content on disk. The WAL is therefore made durable up to the LSN of
// that content as well: it then holds the page's image and changes since the
// redo point, or the record that unlinked it, so recovery never finds a page
// of zeros where its tree or chain still names it (rmp #3950; MariaDB 11.4.4
// buf_page_t::flush forces the log up to the page LSN before it drops a freed
// page, buf0flu.cc:745-760).
//
// Concurrent write-backs of one frame (an evictor worker, the checkpoint, a
// bulk-write ring) are ordered (rmp #3729): each copy draws a ticket under
// the shared latch, so ticket order is content order (only an exclusive latch
// holder changes logged content); the data-file writes of a frame are
// serialised, and a copy is written only if no copy with a later ticket has
// been written, so the file never goes back to an older image. A skipped copy
// does not clear DIRTY. When WriteBack returns nil, the file holds an image at
// least as new as the frame was when WriteBack copied it, which is what the
// checkpoint's flush needs before it fsyncs the data files (§15.3 step 2).
// The pin keeps the frame bound to its page until the write-back ends, so no
// eviction can rebind it while a copy of its page is in flight; if the pin
// count is saturated the shared latch is kept instead, across the WAL force
// and the write, which blocks eviction the same way.
//
// It honours ctx while it waits for the slot and the latch; once the copy is
// taken it completes. ENOSPC yields an error wrapping [pagefile.ErrDiskFull]
// and leaves the frame dirty; every other write error, and a WAL gate error,
// fail-stops the Pager. Eviction (3402), the checkpoint (3446) and the
// write-back rings call it.
func (p *Pager) WriteBack(ctx context.Context, f uint32) error {
	return p.writeBack(ctx, f, true)
}

// errLatchBusy reports that a write-back that does not wait found its frame latched.
var errLatchBusy = errors.New("pagecache: frame latched")

// writeBack is [Pager.WriteBack]. With wait false it returns errLatchBusy, the frame
// untouched, instead of waiting for the frame's latch.
func (p *Pager) writeBack(ctx context.Context, f uint32, wait bool) error {
	if err := p.Err(); err != nil {
		return err
	}
	slot, err := p.slotAndShared(ctx, f, wait)
	if err != nil {
		return err
	}
	defer p.releaseSlot(slot)
	b := p.frames.Binding(f)
	st := p.frames.State(f)
	if b == Unbound || st.FrameState() != FrameBound || !st.Dirty() {
		p.frames.SharedRelease(f)
		return nil
	}
	k := pagefile.FileKind(b.File())
	page := b.Page()
	file, _, err := p.file(k, page)
	if err != nil {
		p.frames.SharedRelease(f)
		return err
	}
	pinned := p.frames.Pin(f)
	ticket := p.wb[f].tickets.Add(1)
	v := p.frames.VersionOf(f)
	words := p.scratch.Words(slot)
	p.arena.CopyWords(f, 0, words)
	lsn := max(words[0], p.wb[f].discarded)
	if pinned {
		p.frames.SharedRelease(f)
		defer p.frames.Unpin(f)
	} else {
		defer p.frames.SharedRelease(f)
	}

	if err := p.wal.EnsureDurable(lsn); err != nil {
		return p.fail(fmt.Errorf("WAL before %s page %d: %w", k, page, err))
	}
	img := (*[pagefile.PageSize]byte)(p.scratch.Frame(slot))
	if !pagefile.IsZeroPage(img) { // an empty page carries no checksum (§1.8)
		pagefile.SetCRC(img, page, k, p.seed)
	}
	wrote, err := p.writeOrdered(f, ticket, file, img, k, page)
	if err != nil || !wrote {
		return err
	}
	p.frames.CleanIfUnchanged(f, v)
	p.stats.pagesWritten.Add(1)
	return nil
}

// writeOrdered writes img, the copy of frame f that drew ticket, to page of
// data file k unless a copy of f with a later ticket has already been
// written; it reports whether it wrote. The frame's write mutex is held
// across the write only: its holders never wait for a latch or an I/O slot,
// so a write-back waiting for it always progresses (the I/O-slot rule of
// [Pager.slotAndShared] holds).
func (p *Pager) writeOrdered(f uint32, ticket uint64, file pagefile.File, img *[pagefile.PageSize]byte, k pagefile.FileKind, page uint64) (bool, error) {
	w := &p.wb[f]
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.written >= ticket {
		return false, nil
	}
	if err := p.Err(); err != nil {
		return false, err
	}
	if _, err := file.WriteAt(img[:], int64(page)*pagefile.PageSize); err != nil { //nolint:gosec // G115: page <= MaxPageNo, so the offset is below 2^62.
		p.stats.writeErrors.Add(1)
		if wrapped := pagefile.WrapDiskFull(err); errors.Is(wrapped, pagefile.ErrDiskFull) {
			return false, fmt.Errorf("pagecache: write %s page %d: %w", k, page, wrapped)
		}
		return false, p.fail(fmt.Errorf("write %s page %d: %w: %w", k, page, pagefile.ErrIOFailure, err))
	}
	w.written = ticket
	return true, nil
}

// slotAndShared returns an I/O slot with frame f's shared latch held, never
// waiting for one of the two while it holds the other.
//
// The order matters (sprint 382 task 3436, I/O-slot deadlock): a page fill
// waits for a slot while it holds its frame's exclusive latch, and its caller
// may hold further page latches (latch coupling, §15.1). Were a write-back to
// wait for a shared latch while holding a slot, the slots could all be held
// by write-backs waiting on latches whose holders wait for a slot. So the
// rule is: an I/O slot holder never waits for a page latch. Every slot holder
// (a fill, a prefetch read, the copy of a write-back) then releases its slot
// after I/O alone, and a waiter for a slot always progresses.
//
// It takes a slot (holding nothing) and try-acquires the latch; when the
// latch is busy it gives the slot back, waits for the latch (holding no
// slot), and try-takes a slot; when none is free it gives the latch back and
// starts again. An uncontended call costs what slot-then-latch cost.
//
// With wait false a busy latch ends the call with errLatchBusy.
func (p *Pager) slotAndShared(ctx context.Context, f uint32, wait bool) (uint32, error) {
	for {
		slot, err := p.acquireSlot(ctx)
		if err != nil {
			return 0, err
		}
		if p.frames.SharedTryAcquire(f) {
			return slot, nil
		}
		p.releaseSlot(slot)
		if !wait {
			return 0, errLatchBusy
		}
		if err := p.frames.SharedAcquire(ctx, f); err != nil {
			return 0, err
		}
		if slot, ok := p.tryAcquireSlot(); ok {
			return slot, nil
		}
		p.frames.SharedRelease(f)
	}
}

// SyncFile fsyncs data file k (Darwin F_FULLFSYNC through os.File.Sync). The
// fuzzy checkpoint calls it for every data file before it records its redo
// point (§15.3 step 2). A failure fail-stops the Pager and is never retried.
// It does not take an I/O slot: fsync is not bounded by the read/write queue
// depth and cannot be cancelled once issued.
func (p *Pager) SyncFile(k pagefile.FileKind) error {
	if err := p.Err(); err != nil {
		return err
	}
	if !k.Valid() || p.files[k] == nil {
		return fmt.Errorf("%w: data file %s not registered", ErrPageOutOfRange, k)
	}
	if err := p.files[k].Sync(); err != nil {
		return p.fail(fmt.Errorf("fsync %s: %w: %w", k, pagefile.ErrIOFailure, err))
	}
	return nil
}

// ReadPage copies a consistent image of page of data file k into dst: the
// resident content, faulting the page first when needed. It uses optimistic
// sections (copy with atomic loads, then validate), parks on the frame's
// exclusive latch between attempts, and after a bounded number of attempts
// copies under the shared latch (3390 C4). It satisfies
// [pagefile.PageReader]; the page allocator reads SPACE_MAP pages through it.
// Errors are those of [Pager.Fault] and ctx's; unlike Fault, ReadPage checks
// ctx on every call, so a chain walk that reads page after page observes
// cancellation even when every page is resident.
func (p *Pager) ReadPage(ctx context.Context, k pagefile.FileKind, page uint64, dst *[pagefile.PageSize / 8]uint64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b := MakeBinding(uint8(k), page)
	for attempt := 0; ; attempt++ {
		f, err := p.Fault(ctx, k, page)
		if err != nil {
			return err
		}
		if attempt < optimisticRetries {
			if v, ok := p.frames.OptimisticBegin(f, b); ok {
				p.arena.CopyWords(f, 0, dst[:])
				if p.frames.Validate(f, v) {
					return nil
				}
			}
			if err := p.frames.WaitUnlockedBound(ctx, f, b); err != nil {
				return err
			}
			continue
		}
		ok, err := p.frames.SharedAcquireBound(ctx, f, b)
		if err != nil {
			return err
		}
		if ok {
			p.arena.CopyWords(f, 0, dst[:])
			p.frames.SharedRelease(f)
			return nil
		}
		attempt = -1 // the frame was rebound: fault again, optimistically first
	}
}

var (
	_ pagefile.PageReader = (*Pager)(nil)
	_ WALGate             = (*wal.Writer)(nil)
)
