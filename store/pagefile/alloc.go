package pagefile

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

// PageReader supplies a consistent image of one page of a data file: the
// page-cache content when the page is resident or faulted, an all-zero image
// for a page never written. store/pagecache's Pager implements it (its
// ReadPage method); the allocator reads SPACE_MAP pages through it so that it
// sees every change applied in the cache, logged or not yet written back.
//
// Implementations are safe for concurrent use and honour ctx while they wait
// for a latch, a frame or I/O.
type PageReader interface {
	ReadPage(ctx context.Context, k FileKind, pageNo uint64, dst *[PageSize / 8]uint64) error
}

// Allocation names one page allocation or free and the space-map field it
// changes. It is a plain value and safe for concurrent use.
type Allocation struct {
	// Kind is the data file.
	Kind FileKind
	// Page is the page allocated or freed.
	Page uint64
	// Group is the space-map group of Page.
	Group uint64
	// MapPage is the SPACE_MAP page of Group, the block of the MAP_SET op.
	MapPage uint64
	// PageInGroup is the MAP_SET pageInGroup operand (§14.4).
	PageInGroup uint32
}

// DefaultMaxPendingAllocs is the default bound on concurrent allocations of
// one [Allocator]: one per undo stream (§2.1 MaxUndoStreams), the largest
// number of writers that allocate at once.
const DefaultMaxPendingAllocs = MaxUndoStreams

// allocShards is the number of shards of the allocator's reservation state;
// group g uses shard g mod allocShards.
const allocShards = 64

// AllocatorConfig configures [NewAllocator].
//
// An AllocatorConfig is a plain value; NewAllocator does not retain it. It
// is safe for concurrent reads when no goroutine modifies it.
type AllocatorConfig struct {
	// Kind is the data file; it must have a space map ([FileKind.HasSpaceMap]).
	Kind FileKind
	// File is the open data file of Kind, extended by the allocator.
	File File
	// Pages reads SPACE_MAP pages; normally the store's page cache.
	Pages PageReader
	// MaxPending bounds the allocations in flight at once (reserved, not yet
	// logged); further Alloc calls wait. 0 selects DefaultMaxPendingAllocs.
	MaxPending int
	// InitGroup writes the SPACE_MAP page of group g and raises the file's
	// [MetaSlotMapGroups] above it, in one WAL record. Alloc calls it before the first
	// allocation in a group that has none; it must do nothing when another caller was
	// first. nil: only the groups that exist are used.
	InitGroup func(ctx context.Context, g uint64) error
}

// Allocator hands out and takes back the pages of one data file with a space
// map (docs/storage-format-v1.md §6; sprint 382 task 3409).
//
// # Protocol
//
// Allocation and free are structural, WAL-logged actions: the space-map
// field changes in the same WAL record (one AppendRun) as the change that
// gives the page its owner — the INIT of the new page in an UNDO_PAGE_INIT,
// SMO or SYS record, or the PAGE_FREE/PURGE record that frees it (§6, §14.5).
// Redo replays them; a loser's logical undo never reverses them (ARIES nested
// top action): a page allocated by an aborted transaction is freed only by the
// structure that owns it. The allocator builds no WAL record itself (it cannot
// import store/wal, which imports this package); [Allocator.Alloc] and
// [Allocator.Free] call the caller's apply function, which logs and applies
// the change.
//
// Before apply runs, the allocator holds a RAM reservation of the page (§6:
// per-stream batches are RAM reservations of FREE pages; nothing durable is
// written, so a crash never leaks a page). The hint argument spreads
// concurrent writers over distinct space-map groups once the file spans more
// than one group (3390 C16). A reservation becomes visible to other
// allocators' scans only through the space map itself: each group carries a
// generation bumped when a reservation is committed, and a scan whose map
// image predates a commit in its group rescans.
//
// Freed pages are reused only once the caller's reuse gate allows (task 3436
// owns the horizon rule); the allocator reuses a FREE page as soon as the map
// says FREE.
//
// # Concurrency
//
// Allocator is safe for concurrent use by any number of goroutines. There is
// no global lock: reservation state is sharded by group, file extension takes
// a per-file mutex once per [FileGrowthBytes], and the in-flight bound is a
// ctx-aware semaphore.
type Allocator struct {
	kind  FileKind
	file  File
	pages PageReader

	initGroup func(ctx context.Context, g uint64) error
	groups    atomic.Uint64 // groups whose SPACE_MAP page exists; grows only

	pending chan struct{} // in-flight bound; one token per Alloc in progress

	extent atomic.Uint64 // pages the file is known to hold; grows only
	growMu sync.Mutex    // serialises extension

	shards [allocShards]allocShard
	images sync.Pool // *[PageSize/8]uint64 map images
}

// allocShard is the reservation state of the groups g with g mod allocShards
// equal to its index.
type allocShard struct {
	mu       sync.Mutex
	groups   map[uint64]*groupState // guarded by mu
	reserved map[uint64]struct{}    // reserved pages; guarded by mu
	_        [104]byte              // keeps shards on separate cache lines
}

// groupState is the in-RAM state of one space-map group.
type groupState struct {
	gen  uint64 // bumped by every committed allocation in the group
	next uint32 // lower bound of the FREE, unreserved page indexes
}

// NewAllocator returns the allocator of cfg.Kind. It reads the file size once
// to learn the extent; it reads no page.
func NewAllocator(cfg AllocatorConfig) (*Allocator, error) {
	if !cfg.Kind.HasSpaceMap() {
		return nil, fmt.Errorf("%w: %s has no space map", ErrNotAllocatable, cfg.Kind)
	}
	if cfg.File == nil || cfg.Pages == nil {
		return nil, errors.New("pagefile: allocator needs a file and a page reader")
	}
	maxPending := cfg.MaxPending
	if maxPending == 0 {
		maxPending = DefaultMaxPendingAllocs
	}
	if maxPending < 0 {
		return nil, fmt.Errorf("pagefile: allocator: invalid MaxPending %d", cfg.MaxPending)
	}
	fi, err := cfg.File.Stat()
	if err != nil {
		return nil, fmt.Errorf("pagefile: allocator %s: stat: %w", cfg.Kind, wrapIO(err))
	}
	a := &Allocator{
		kind:      cfg.Kind,
		file:      cfg.File,
		pages:     cfg.Pages,
		initGroup: cfg.InitGroup,
		pending:   make(chan struct{}, maxPending),
	}
	a.extent.Store(pagesOf(fi.Size()))
	a.groups.Store(1) // written at creation
	a.images.New = func() any { return new([PageSize / 8]uint64) }
	for i := range a.shards {
		a.shards[i].groups = make(map[uint64]*groupState)
		a.shards[i].reserved = make(map[uint64]struct{})
	}
	return a, nil
}

// pagesOf returns the number of pages a file of size bytes spans.
func pagesOf(size int64) uint64 {
	if size <= 0 {
		return 0
	}
	return (uint64(size) + PageSize - 1) / PageSize
}

// Kind returns the data file the allocator serves.
func (a *Allocator) Kind() FileKind { return a.kind }

// Extent returns the number of pages the file is known to hold. Every page
// the allocator has returned is below it; callers check page numbers read
// from pages against it before use (§1.4 rule 5).
func (a *Allocator) Extent() uint64 { return a.extent.Load() }

// Alloc allocates one page. It reserves a FREE page (preferring the group
// selected by hint, typically the caller's undo stream), extends the file by
// [FileGrowthBytes] when the page lies at or beyond its end (§6), and calls
// apply with the allocation. apply must, in this order and in one WAL record:
// bind the page with the page cache's NewPage (no read) and INIT it; latch
// the SPACE_MAP page exclusively (latch order §15.1), check that the field is
// [SpaceFree] (anything else is corruption), store [SpaceAllocated] with
// [WithSpaceCode], and set both pages' LSN to the record's LSN. When
// apply returns nil the allocation is committed and Alloc returns the page;
// when it returns an error the reservation is dropped and the error returned.
//
// Alloc waits, honouring ctx, while [AllocatorConfig.MaxPending] allocations
// are in flight. It fails with an error wrapping [ErrDiskFull] when the file
// cannot grow (ENOSPC) or the 48-bit page range is exhausted, with an error
// wrapping [ErrIOFailure] when the file's size cannot be read or extended for
// another reason, with a *[CorruptError] for a malformed space-map image, and
// with the reader's error.
func (a *Allocator) Alloc(ctx context.Context, hint uint32, apply func(Allocation) error) (uint64, error) {
	return a.AllocKeep(ctx, hint, 0, apply)
}

// AllocKeep is [Allocator.Alloc] for a caller that leaves the last keep pages of the file
// to those that must get a page when the file cannot grow, which call Alloc. Before it
// hands out one of them the file grows, so that keep pages lie behind the page; when the
// file cannot grow, it fails with an error wrapping [ErrDiskFull]. The pages kept are FREE
// ones: they are no state of the allocator or of the file.
func (a *Allocator) AllocKeep(ctx context.Context, hint uint32, keep uint64, apply func(Allocation) error) (uint64, error) {
	select {
	case a.pending <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-a.pending }()

	img, ok := a.images.Get().(*[PageSize / 8]uint64)
	if !ok {
		img = new([PageSize / 8]uint64)
	}
	defer a.images.Put(img)

	al, err := a.reserve(ctx, hint, keep, img)
	if err != nil {
		return 0, err
	}
	settled := false
	defer func() {
		if !settled {
			// An error, or a panic of apply. A panic may follow the record that
			// allocated the page: cancel makes scans read the map again.
			a.cancel(al)
		}
	}()
	if last := min(al.Page+keep, maxPageNo); last >= a.extent.Load() {
		if err := a.grow(last); err != nil {
			return 0, err
		}
	}
	if err := apply(al); err != nil {
		return 0, err
	}
	settled = true
	a.commit(al)
	return al.Page, nil
}

// Cover makes page lie inside the extent: when page is at or beyond it, the
// file is extended by whole [FileGrowthBytes] chunks, as [Allocator.Alloc]
// extends it, and the extent raised. Recovery calls it after redo for the
// highest page each data file's redo named (store/recovery.RecoverPaged):
// NewAllocator reads the file size before redo, and a page redo rebuilt past
// the durable end of the file (its size change not yet covered by a
// checkpoint's fsync) must be inside the extent before anything frees it or
// checks a page number against [Allocator.Extent]. Cover never shrinks the
// file and issues no fsync, for the reasons grow states. It fails with an
// error wrapping [ErrNotAllocatable] for a page past the 48-bit range, and
// with the errors of the file's Stat and Truncate.
func (a *Allocator) Cover(page uint64) error {
	if page < a.extent.Load() {
		return nil
	}
	if page > maxPageNo {
		return fmt.Errorf("%w: %s page %d is past the largest page number", ErrNotAllocatable, a.kind, page)
	}
	return a.grow(page)
}

// Free returns pageNo to the FREE state through apply, which must, in one
// WAL record (SYS PAGE_FREE or PURGE, §14.5) and under the SPACE_MAP page's
// exclusive latch, check that the field is [SpaceAllocated] or [SpaceOpen]
// (anything else is corruption), store [SpaceFree] and set the map page's
// LSN. The caller has already applied the reuse gate of task 3436. Free fails
// with [ErrNotAllocatable] for a reserved position (§5.3) or a page at or
// beyond the extent, and returns apply's error unchanged.
func (a *Allocator) Free(pageNo uint64, apply func(Allocation) error) error {
	g, mapPage, idx, ok := SpaceMapLocate(a.kind, pageNo)
	if !ok || IsReservedPage(a.kind, pageNo) || pageNo >= a.extent.Load() {
		return fmt.Errorf("%w: %s page %d", ErrNotAllocatable, a.kind, pageNo)
	}
	al := Allocation{Kind: a.kind, Page: pageNo, Group: g, MapPage: mapPage, PageInGroup: idx}
	if err := apply(al); err != nil {
		return err
	}
	sh := a.shard(g)
	sh.mu.Lock()
	st := sh.group(g)
	st.next = min(st.next, idx)
	sh.mu.Unlock()
	return nil
}

// reserve finds and reserves a FREE page. First pass: the groups that
// intersect the current extent, starting at hint's group, pages below its last
// keep only (no growth while free pages exist). Second pass: the lowest free
// pages at or beyond those.
func (a *Allocator) reserve(ctx context.Context, hint uint32, keep uint64, img *[PageSize / 8]uint64) (Allocation, error) {
	ext := a.extent.Load()
	ext -= min(keep, ext)
	if groups := (ext + spaceMapGroupPages - 1) / spaceMapGroupPages; groups > 0 {
		start := uint64(hint) % groups
		for i := range groups {
			g := (start + i) % groups
			al, found, err := a.reserveInGroup(ctx, g, ext, img)
			if err != nil || found {
				return al, err
			}
		}
	}
	for g := ext / spaceMapGroupPages; g <= maxPageNo/spaceMapGroupPages; g++ {
		al, found, err := a.reserveInGroup(ctx, g, maxPageNo+1, img)
		if err != nil || found {
			return al, err
		}
	}
	return Allocation{}, fmt.Errorf("%w: %s reached the largest page number", ErrDiskFull, a.kind)
}

// reserveInGroup reserves the lowest FREE, unreserved, non-fixed page of
// group g below limit, reading the group's SPACE_MAP page into img. found is
// false when the group has none.
func (a *Allocator) reserveInGroup(ctx context.Context, g, limit uint64, img *[PageSize / 8]uint64) (Allocation, bool, error) {
	base := g * spaceMapGroupPages
	if base >= limit {
		return Allocation{}, false, nil
	}
	mapPage := SpaceMapPageOf(g)
	if err := a.ensureGroup(ctx, g, mapPage); err != nil {
		return Allocation{}, false, err
	}
	sh := a.shard(g)
	for {
		if err := ctx.Err(); err != nil {
			return Allocation{}, false, err
		}
		sh.mu.Lock()
		st := sh.group(g)
		gen, from := st.gen, st.next
		sh.mu.Unlock()

		if err := a.pages.ReadPage(ctx, a.kind, mapPage, img); err != nil {
			return Allocation{}, false, fmt.Errorf("pagefile: allocator %s: read space map page %d: %w", a.kind, mapPage, err)
		}
		if err := checkMapImage(img, a.kind, mapPage, g); err != nil {
			return Allocation{}, false, err
		}
		al, found, stale := a.scan(img, g, base, limit, gen, from)
		if !stale {
			return al, found, nil
		}
		// A commit in this group happened after the image was taken: rescan
		// a fresh image.
	}
}

// MapGroups returns the number of space-map groups that exist.
func (a *Allocator) MapGroups() uint64 { return a.groups.Load() }

// RaiseMapGroups tells the allocator that the first n groups exist: recovery calls it with
// the meta slot as redo left it, and [Allocator.Alloc] after it created one. It never
// lowers the number.
func (a *Allocator) RaiseMapGroups(n uint64) {
	for {
		cur := a.groups.Load()
		if n <= cur || a.groups.CompareAndSwap(cur, n) {
			return
		}
	}
}

// ensureGroup creates the SPACE_MAP page of group g when there is none (§6).
func (a *Allocator) ensureGroup(ctx context.Context, g, mapPage uint64) error {
	if g < a.groups.Load() {
		return nil
	}
	if a.initGroup == nil {
		return fmt.Errorf("%w: %s has no space map for group %d", ErrDiskFull, a.kind, g)
	}
	// The file covers the page before it is logged: a disk that is full refuses the
	// allocation, not a later write-back.
	if mapPage >= a.extent.Load() {
		if err := a.grow(mapPage); err != nil {
			return err
		}
	}
	if err := a.initGroup(ctx, g); err != nil {
		return fmt.Errorf("pagefile: allocator %s: create space map of group %d: %w", a.kind, g, err)
	}
	a.RaiseMapGroups(g + 1)
	return nil
}

// scan walks the bitmap of img from field index from and reserves the first
// candidate. stale reports that the group's generation moved past gen, so img
// may miss a committed allocation.
func (a *Allocator) scan(img *[PageSize / 8]uint64, g, base, limit, gen uint64, from uint32) (al Allocation, found, stale bool) {
	sh := a.shard(g)
	for w := int(from / 32); w < spaceMapWords; w++ {
		word := img[spaceMapFirstWord+w]
		field := uint(0)
		if w == int(from/32) {
			field = uint(from % 32)
		}
		for field < 32 {
			fi, ok := firstFreeField(word, field)
			if !ok {
				break
			}
			field = fi + 1
			idx := uint32(w)*32 + uint32(fi) //nolint:gosec // G115: w < 2044 and fi < 32, so idx < G.
			page := base + uint64(idx)
			if page >= limit {
				return Allocation{}, false, false
			}
			if IsReservedPage(a.kind, page) {
				continue
			}
			sh.mu.Lock()
			st := sh.group(g)
			if st.gen != gen {
				sh.mu.Unlock()
				return Allocation{}, false, true
			}
			if _, taken := sh.reserved[page]; taken {
				sh.mu.Unlock()
				continue
			}
			sh.reserved[page] = struct{}{}
			sh.mu.Unlock()
			return Allocation{Kind: a.kind, Page: page, Group: g, MapPage: SpaceMapPageOf(g), PageInGroup: idx}, true, false
		}
	}
	return Allocation{}, false, false
}

// commit drops the reservation of a logged allocation and bumps its group's
// generation, so scans holding an older map image rescan.
func (a *Allocator) commit(al Allocation) {
	sh := a.shard(al.Group)
	sh.mu.Lock()
	delete(sh.reserved, al.Page)
	st := sh.group(al.Group)
	st.gen++
	if st.next == al.PageInGroup {
		st.next++
	}
	sh.mu.Unlock()
}

// cancel drops the reservation of an allocation that did not end well. The
// page is usually not allocated; the generation moves all the same, so that no
// scan of an older map image hands out a page whose record was logged after all.
func (a *Allocator) cancel(al Allocation) {
	sh := a.shard(al.Group)
	sh.mu.Lock()
	delete(sh.reserved, al.Page)
	st := sh.group(al.Group)
	st.gen++
	st.next = min(st.next, al.PageInGroup)
	sh.mu.Unlock()
}

// grow extends the file so page lies inside it, by whole [FileGrowthBytes]
// chunks (§6). It never shrinks the file: the target is compared with the
// file's actual size under growMu, and every page written beyond the old end
// was handed out by this allocator, so it lies below the extent. No fsync is
// issued: a page beyond the durable end is re-created by redo (its INIT or
// image is in the WAL), and the checkpoint's fsync covers the size change
// before the redo point moves past it (§6, §15.3).
func (a *Allocator) grow(page uint64) error {
	a.growMu.Lock()
	defer a.growMu.Unlock()
	if page < a.extent.Load() {
		return nil
	}
	fi, err := a.file.Stat()
	if err != nil {
		return fmt.Errorf("pagefile: allocator %s: stat: %w", a.kind, wrapIO(err))
	}
	const chunk = FileGrowthBytes / PageSize
	target := min((page/chunk+1)*chunk, maxPageNo+1)
	if cur := pagesOf(fi.Size()); cur >= target {
		a.extent.Store(max(cur, a.extent.Load()))
		return nil
	}
	if err := a.file.Truncate(int64(target) * PageSize); err != nil {
		return fmt.Errorf("pagefile: allocator %s: extend to %d pages: %w", a.kind, target, wrapIO(err))
	}
	a.extent.Store(target)
	return nil
}

// shard returns the reservation shard of group g.
func (a *Allocator) shard(g uint64) *allocShard { return &a.shards[g%allocShards] }

// group returns the state of group g, creating it. Called with sh.mu held.
func (sh *allocShard) group(g uint64) *groupState {
	st := sh.groups[g]
	if st == nil {
		st = &groupState{}
		sh.groups[g] = st
	}
	return st
}

// checkMapImage checks that img is the SPACE_MAP page of group g. The full §4.4
// validation ran when the page was filled; this re-checks the identity of the copy.
func checkMapImage(img *[PageSize / 8]uint64, k FileKind, mapPage, g uint64) error {
	h := HeaderFromWords([4]uint64{img[0], img[1], img[2], img[3]})
	if h.Type != PageTypeSpaceMap || h.Owner != g {
		return corrupt(k, mapPage, "space-map page has a wrong type or owner")
	}
	return nil
}
