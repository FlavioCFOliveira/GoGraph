package pagefile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
)

// Dense id allocation for the id-addressed stores (sprint 382 task 3416;
// docs/storage-format-v1.md §5.2, §5.4, §7.5, §12.9; decisions D5b, D6b).
//
// Node and relationship records are addressed by id: record page
// 2 + id / perPage, slot id % perPage (§5.3). Property, overflow and undo
// space is page-addressed (§1.6 PagePtr) and is handed out by [Allocator]; the
// format has no id space for it, so this file serves the two id kinds only.
//
// Two sources feed an [IDAllocator]:
//
//   - fresh ids, above the file's idHighWater (meta slot 0 of nodes.bin and
//     rels.bin, §5.2). A writer takes them in extents of one record page
//     ([IDKind.ExtentIDs]: 127 node ids, 255 relationship ids), aligned to the
//     page, so concurrent creators on different undo streams write disjoint
//     record pages (3390 C16). The high-water is raised durably (one META_SET
//     in a WAL record, [IDLog.RaiseHighWater]) before any id of the extent is
//     handed out;
//   - reused ids, whose bit is set in the free-id tree (FREE_NODE_IDS,
//     FREE_REL_IDS, §12.9). Purge sets a bit in the PURGE record that clears
//     the record's slot, only once the deleting transaction's commit
//     timestamp is at or below the oldest snapshot (D5b, §15.6); allocation
//     clears it in a redo-only SYS ID_TAKE record ([IDLog.TakeFree]) before
//     the id is handed out, scanning with a rotating cursor in ascending id
//     order (§12.9, §7.5).
//
// # Reserved id 0
//
// Id 0 is never allocated, in either id space ([FirstID]; sprint 382 user
// decision "reserve id 0", format §5.4): 0 always means "no node" or "no
// relationship". The first extent of a fresh store starts at id 1 (slot 0 of
// record page 2 stays unused), and the free-id trees never hold it.
//
// # Invariant
//
// An IDAllocator never hands out an id that is live or visible to any
// snapshot. Fresh ids lie above every id ever handed out, because the
// high-water is durable before the extent is used. A reused id was released
// by purge past the oldest snapshot, and its free bit is cleared durably
// before it is handed out, so after a crash the id is either live (bit clear)
// or free (bit set), never both. An id that is lost — the unused part of an
// extent or a taken-but-unused reused id at a crash — is leaked: never handed
// out again until a space audit returns it, never handed out twice. Close
// returns the unused ids it still holds ([IDAllocator.Close], format §15.8).

// IDKind names an id space of the paged store.
//
// IDKind is a plain value and safe for concurrent use.
type IDKind uint8

// Id kinds.
const (
	// IDNode is the node id space (nodes.bin, FREE_NODE_IDS).
	IDNode IDKind = 1
	// IDRel is the relationship id space (rels.bin, FREE_REL_IDS).
	IDRel IDKind = 2
)

// FirstID is the lowest id an [IDAllocator] hands out, in both id spaces: id 0
// is reserved and means "none" (format §5.4).
const FirstID uint64 = 1

// FreeIDBits is the number of ids one free-id tree entry covers: entry
// id >> 6 holds a 64-bit bitset, bit id & 63 set when the id is free (§12.9).
const FreeIDBits = 64

// recordFirstPage is the first record page of nodes.bin and rels.bin (§5.3).
const recordFirstPage = 2

// Valid reports whether k is a known id kind.
func (k IDKind) Valid() bool { return k == IDNode || k == IDRel }

// String returns the id kind's name.
func (k IDKind) String() string {
	switch k {
	case IDNode:
		return "node"
	case IDRel:
		return "relationship"
	}
	return "IDKind(" + strconv.Itoa(int(k)) + ")"
}

// FileKind returns the data file whose records the ids address.
func (k IDKind) FileKind() FileKind {
	if k == IDRel {
		return FileKindRels
	}
	return FileKindNodes
}

// ExtentIDs returns the number of ids of one extent: the record slots of one
// record page (§5.4 IdExtentPages = 1; §2.2: 127 node slots, 255
// relationship slots).
func (k IDKind) ExtentIDs() uint64 {
	if k == IDRel {
		return relSlotsPerPage
	}
	return nodeSlotsPerPage
}

// MaxID returns the largest id of kind k: the last slot of the last record
// page a 48-bit page number addresses (§1.6, §5.3).
func (k IDKind) MaxID() uint64 {
	return (maxPageNo-recordFirstPage+1)*k.ExtentIDs() - 1
}

// IDLog is the durable side of an [IDAllocator]: the WAL records that move the
// high-water and the free-id bits. The allocator decides which ids to hand
// out; the log makes each decision durable in the order the format requires.
// It is implemented by the engine layer that owns the meta pages of nodes.bin
// and rels.bin and the free-id trees of index.bin (store/wal, store/btree and
// store/pagecache, none of which this package may import).
//
// Implementations are safe for concurrent use by any number of goroutines and
// honour ctx in every wait. A method that returns an error logged nothing.
type IDLog interface {
	// RaiseHighWater sets meta slot idHighWater (§5.2) of kind's file to
	// max(slot, hw) in one WAL record (a SYS record whose block is the meta
	// page, op META_SET), under the meta page's exclusive latch. It returns
	// once the record is appended; durability follows from WAL order, because
	// every record that writes an id of the extent is appended after it.
	RaiseHighWater(ctx context.Context, kind IDKind, hw uint64) error
	// TakeFree finds the first free-id tree entry at or above fromEntry
	// (an id >> 6) whose bitset is non-zero, clears at most maxIDs of its set
	// bits, lowest first, in one redo-only SYS ID_TAKE record under the
	// leaf's exclusive latch (an entry whose bitset becomes zero is deleted),
	// and appends the taken ids to dst in ascending order. next is the entry
	// the next scan starts at (the taken entry while it keeps set bits, else
	// the one after it). found is false, with dst unchanged, when no entry at
	// or above fromEntry has a set bit; the scan never wraps.
	TakeFree(ctx context.Context, kind IDKind, fromEntry uint64, maxIDs int, dst []uint64) (ids []uint64, next uint64, found bool, err error)
	// ReturnFree sets the free bits of ids, given in ascending order, that
	// were never live — unused extent ids at Close —
	// in redo-only SYS records, at most one record per free-id tree entry.
	// Such ids need no horizon gate: no record and no snapshot ever saw
	// them.
	ReturnFree(ctx context.Context, kind IDKind, ids []uint64) error
}

// Errors of the id allocator.
var (
	// ErrInvalidIDConfig reports an [IDAllocatorConfig] the allocator cannot
	// run with.
	ErrInvalidIDConfig = errors.New("pagefile: invalid id allocator configuration")
	// ErrIDsExhausted reports an id space with no id left: the next extent
	// would exceed [IDKind.MaxID].
	ErrIDsExhausted = errors.New("pagefile: id space exhausted")
	// ErrIDAllocatorClosed reports a call after [IDAllocator.Close].
	ErrIDAllocatorClosed = fmt.Errorf("pagefile: id allocator closed: %w", ErrStoreClosed)
	// ErrInvalidStream reports a stream index outside the allocator's range.
	ErrInvalidStream = errors.New("pagefile: invalid undo stream for id allocation")
)

// IDAllocatorConfig configures [NewIDAllocator].
//
// An IDAllocatorConfig is a plain value; NewIDAllocator does not retain it.
// It is safe for concurrent reads when no goroutine modifies it.
type IDAllocatorConfig struct {
	// Kind is the id space.
	Kind IDKind
	// Log makes allocation decisions durable.
	Log IDLog
	// HighWater is the durable idHighWater restored at open (meta slot 0 of
	// Kind's file after recovery, §5.2, §15.7): every id at or above it was
	// never handed out. A fresh store's 0 is read as [FirstID]: id 0 is
	// reserved.
	HighWater uint64
	// Streams is the number of undo streams, each with its own extent and
	// reuse cache; it must lie in [1, MaxUndoStreams].
	Streams int
	// CacheIDs bounds the reused ids one stream takes from the free-id tree
	// at a time (one ID_TAKE record); 0 selects DefaultIDCache. It must not
	// exceed FreeIDBits.
	CacheIDs int
}

// DefaultIDCache is the default number of reused ids a stream takes per
// ID_TAKE record.
const DefaultIDCache = 16

// idReturnBatch bounds the ids one ReturnFree call carries.
const idReturnBatch = 256

// idStream is the allocation state of one undo stream, padded so that two
// streams never share a cache line.
type idStream struct {
	mu   sync.Mutex
	next uint64 // next fresh id of the extent [next, end); guarded by mu
	end  uint64 // guarded by mu
	// free holds reused ids already taken from the free-id tree, ascending,
	// free[head:head+n]; guarded by mu.
	free [FreeIDBits]uint64
	head uint8
	n    uint8
	_    [64 - (8+8+8+2)%64]byte
}

// IDStats is a point-in-time view of an [IDAllocator]. It is a plain value,
// safe for concurrent reads when no goroutine modifies it.
type IDStats struct {
	// HighWater is the in-RAM high-water: every id at or above it was never
	// handed out.
	HighWater uint64
	// Fresh counts ids handed out from extents; Reused those taken from the
	// free-id tree.
	Fresh, Reused uint64
	// Extents counts extents taken (one RaiseHighWater each).
	Extents uint64
	// Takes counts ID_TAKE records; EmptyScans the scans that found no free
	// id.
	Takes, EmptyScans uint64
	// Releases counts purge notifications ([IDAllocator.Release]).
	Releases uint64
	// Returned counts ids given back with ReturnFree (Close).
	Returned uint64
}

// IDAllocator hands out the dense ids of one id space (format §5.4, §12.9;
// decision D5b). See the comment at the top of ids.go for the protocol and
// the never-duplicate invariant.
//
// IDAllocator is safe for concurrent use by any number of goroutines. Each
// undo stream has its own extent and reuse cache behind its own mutex, so
// creators on different streams share no lock; the high-water is advanced
// with a compare-and-swap once per extent, and the free-id cursor and the
// counters are atomics. [IDAllocator.Close] must not run concurrently with
// Allocate.
type IDAllocator struct {
	kind   IDKind
	log    IDLog
	extent uint64
	maxID  uint64
	cache  int

	hw      atomic.Uint64 // RAM high-water; >= the durable one
	cursor  atomic.Uint64 // rotating free-id tree entry cursor (§12.9)
	closed  atomic.Bool
	streams []idStream

	// releases counts free-set growth (purge releases, returns); emptyAt is
	// the value of releases when a full scan last found the tree empty. A
	// scan is worth trying while releases > emptyAt. releases starts at 1 so
	// the first allocation after open scans once.
	releases atomic.Uint64
	emptyAt  atomic.Uint64

	fresh, reused, extents, takes, empty, returned atomic.Uint64
}

// NewIDAllocator returns the allocator of cfg.Kind resuming at cfg.HighWater.
// It reads nothing and logs nothing.
func NewIDAllocator(cfg IDAllocatorConfig) (*IDAllocator, error) {
	cacheIDs := cfg.CacheIDs
	if cacheIDs == 0 {
		cacheIDs = DefaultIDCache
	}
	switch {
	case !cfg.Kind.Valid():
		return nil, fmt.Errorf("%w: id kind %d", ErrInvalidIDConfig, cfg.Kind)
	case cfg.Log == nil:
		return nil, fmt.Errorf("%w: nil id log", ErrInvalidIDConfig)
	case cfg.Streams < 1 || cfg.Streams > MaxUndoStreams:
		return nil, fmt.Errorf("%w: %d streams not in [1, %d]", ErrInvalidIDConfig, cfg.Streams, MaxUndoStreams)
	case cacheIDs < 1 || cacheIDs > FreeIDBits:
		return nil, fmt.Errorf("%w: reuse cache of %d ids not in [1, %d]", ErrInvalidIDConfig, cfg.CacheIDs, FreeIDBits)
	case cfg.HighWater > cfg.Kind.MaxID()+1:
		return nil, fmt.Errorf("%w: %s high-water %d above the id space", ErrInvalidIDConfig, cfg.Kind, cfg.HighWater)
	}
	a := &IDAllocator{
		kind:    cfg.Kind,
		log:     cfg.Log,
		extent:  cfg.Kind.ExtentIDs(),
		maxID:   cfg.Kind.MaxID(),
		cache:   cacheIDs,
		streams: make([]idStream, cfg.Streams),
	}
	// Id 0 is reserved: the first extent of a fresh store starts at FirstID.
	a.hw.Store(max(cfg.HighWater, FirstID))
	a.releases.Store(1)
	return a, nil
}

// Kind returns the id space the allocator serves.
func (a *IDAllocator) Kind() IDKind { return a.kind }

// HighWater returns the in-RAM high-water: every id at or above it was never
// handed out. The durable high-water may be lower only by extents whose
// RaiseHighWater record failed; their ids are never handed out.
func (a *IDAllocator) HighWater() uint64 { return a.hw.Load() }

// Allocate returns an id for a record the transaction holding undo stream
// stream is about to create. It prefers a reused id — from the stream's cache,
// refilled from the free-id tree with one ID_TAKE record — and otherwise takes
// the next id of the stream's extent, taking a new page-aligned extent with
// one RaiseHighWater record when the current one is used up. The returned id
// is neither live nor visible to any snapshot (see ids.go).
//
// The caller holds no page latch (format §15.1: the records are logged and
// their latches taken inside). It fails with [ErrInvalidStream],
// [ErrIDsExhausted], [ErrIDAllocatorClosed], ctx's error and the log's errors;
// a failed RaiseHighWater leaks the extent it reserved (never reused).
func (a *IDAllocator) Allocate(ctx context.Context, stream int) (uint64, error) {
	if a.closed.Load() {
		return 0, ErrIDAllocatorClosed
	}
	if stream < 0 || stream >= len(a.streams) {
		return 0, fmt.Errorf("%w: stream %d of %d", ErrInvalidStream, stream, len(a.streams))
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	st := &a.streams[stream]
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.n == 0 && a.reuseLikely() {
		if err := a.refill(ctx, st); err != nil {
			return 0, err
		}
	}
	if st.n > 0 {
		id := st.free[st.head]
		st.head++
		st.n--
		a.reused.Add(1)
		return id, nil
	}
	if st.next >= st.end {
		start, end, err := a.takeExtent(ctx)
		if err != nil {
			return 0, err
		}
		st.next, st.end = start, end
	}
	id := st.next
	st.next++
	a.fresh.Add(1)
	return id, nil
}

// reuseLikely reports whether the free-id tree may hold a free id: the free
// set grew since a full scan last found it empty.
func (a *IDAllocator) reuseLikely() bool { return a.releases.Load() > a.emptyAt.Load() }

// refill takes up to a.cache free ids from the tree into st's cache, scanning
// from the rotating cursor and wrapping to entry 0 once. Called with st.mu
// held.
func (a *IDAllocator) refill(ctx context.Context, st *idStream) error {
	gen := a.releases.Load()
	from := a.cursor.Load()
	for pass := 0; pass < 2; pass++ {
		ids, next, found, err := a.log.TakeFree(ctx, a.kind, from, a.cache, st.free[:0])
		if err != nil {
			return fmt.Errorf("pagefile: take free %s ids: %w", a.kind, err)
		}
		if found {
			if len(ids) == 0 || len(ids) > a.cache {
				return fmt.Errorf("pagefile: take free %s ids: log returned %d ids for a cache of %d", a.kind, len(ids), a.cache)
			}
			for _, id := range ids {
				if id < FirstID || id > a.maxID || id >= a.hw.Load() {
					return fmt.Errorf("pagefile: take free %s ids: id %d outside the allocated range", a.kind, id)
				}
			}
			a.cursor.Store(next)
			st.head, st.n = 0, uint8(len(ids)) //nolint:gosec // G115: len(ids) <= cache <= FreeIDBits.
			a.takes.Add(1)
			return nil
		}
		if from == 0 {
			break
		}
		from = 0
	}
	// The whole tree is empty as of gen: no scan until the free set grows.
	for {
		cur := a.emptyAt.Load()
		if cur >= gen || a.emptyAt.CompareAndSwap(cur, gen) {
			break
		}
	}
	a.cursor.Store(0)
	a.empty.Add(1)
	return nil
}

// takeExtent reserves the next page-aligned extent above the high-water and
// makes it durable with one RaiseHighWater record.
func (a *IDAllocator) takeExtent(ctx context.Context) (start, end uint64, err error) {
	for {
		cur := a.hw.Load()
		start = cur
		end = (cur/a.extent + 1) * a.extent
		if end-1 > a.maxID || end < cur {
			return 0, 0, fmt.Errorf("%w: %s", ErrIDsExhausted, a.kind)
		}
		if a.hw.CompareAndSwap(cur, end) {
			break
		}
	}
	if err := a.log.RaiseHighWater(ctx, a.kind, end); err != nil {
		// The extent stays reserved in RAM and is never handed out: a leak,
		// never a duplicate.
		return 0, 0, fmt.Errorf("pagefile: raise %s high-water to %d: %w", a.kind, end, err)
	}
	a.extents.Add(1)
	return start, end, nil
}

// Release is purge's notification that the free bit of id was set in a PURGE
// record (format §12.9, §15.6): the free set grew, so the next allocation
// that finds its cache empty scans the free-id tree. It does not hand id out
// by itself and never blocks. Ids of another kind, the reserved id 0 and ids
// above the high-water are ignored.
func (a *IDAllocator) Release(id uint64) {
	if id < FirstID || id >= a.hw.Load() {
		return
	}
	a.releases.Add(1)
}

// Close returns every id the allocator still holds — the unused part of each
// stream's extent and the reused ids taken but not handed out — to the
// free-id tree (format §15.8), then refuses further allocation. The store's
// Close calls it after every transaction ended. A failed return leaks the ids
// not yet returned (never duplicates them). Close is idempotent; ctx bounds
// the log's waits.
func (a *IDAllocator) Close(ctx context.Context) error {
	if a.closed.Swap(true) {
		return nil
	}
	var buf [idReturnBatch]uint64
	ids := buf[:0]
	flush := func() error {
		if len(ids) == 0 {
			return nil
		}
		slices.Sort(ids)
		if err := a.log.ReturnFree(ctx, a.kind, ids); err != nil {
			return fmt.Errorf("pagefile: return %d %s ids at close: %w", len(ids), a.kind, err)
		}
		a.returned.Add(uint64(len(ids)))
		ids = ids[:0]
		return nil
	}
	for i := range a.streams {
		st := &a.streams[i]
		st.mu.Lock()
		cached := st.free[st.head : st.head+st.n]
		next, end := st.next, st.end
		st.head, st.n, st.next, st.end = 0, 0, 0, 0
		st.mu.Unlock()
		for _, id := range cached {
			ids = append(ids, id)
			if len(ids) == cap(ids) {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		for id := next; id < end; id++ {
			ids = append(ids, id)
			if len(ids) == cap(ids) {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if err := flush(); err != nil {
			return err
		}
	}
	return nil
}

// Stats returns a point-in-time view of the allocator. It takes no lock.
func (a *IDAllocator) Stats() IDStats {
	return IDStats{
		HighWater:  a.hw.Load(),
		Fresh:      a.fresh.Load(),
		Reused:     a.reused.Load(),
		Extents:    a.extents.Load(),
		Takes:      a.takes.Load(),
		EmptyScans: a.empty.Load(),
		Releases:   a.releases.Load() - 1,
		Returned:   a.returned.Load(),
	}
}
