package bulk

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// build_env.go — the paged-engine components a build writes through, and the
// unlogged page writes of the build.
//
// The page cache and the page-level services over it (arena, frame and page
// tables, evictor, pager, page logger, page allocators, page reclaimer,
// B+tree directory and forest, chain store) are built by paged.NewCache, the
// one assembly the store open (paged.Assemble) also uses, over the new
// store's data files and the build's WAL; the build adds only its BulkWrite
// ring and its budget accounts.
//
// Unlogged writes. Record pages (nodes.bin, rels.bin), dynamic and chain pages
// (props.bin), space-map fields of props.bin and meta slots are changed in the
// page cache without a WAL record: the build is not recovered from its WAL,
// which holds only the B+tree SMO records and the statistics records, because
// the store is published only after a checkpoint whose redo LSN is the end of
// that WAL (every page written and fsynced first). A crash before publication
// leaves an uncommitted store that is never opened. Each unlogged change is
// made under the page's exclusive latch with atomic word stores (§1.3) and
// marks the frame dirty, so eviction and the final checkpoint write it.

// env is the set of components of one build. It is owned by the build
// goroutine; the components it holds are safe for concurrent use with the
// background goroutines they own.
type env struct {
	headBuf   []byte // a packed chain's head run payload (writePackedChain)
	budget    *memtrack.Budget
	placeRoom int64 // the budget the grouping of nodes may take: a quarter of what is not spoken for
	cache     *paged.Cache
	acctSort  *memtrack.Account
	acctDict  *memtrack.Account
	wal       *wal.Writer
	files     *pagefile.DataFiles
	arena     *pagecache.Arena
	frames    *pagecache.FrameTable
	pages     *pagecache.PageTable
	evictor   *pagecache.Evictor
	pager     *pagecache.Pager
	logger    *pagecache.PageLogger
	ring      *pagecache.Ring
	allocs    [7]*pagefile.Allocator
	reclaimer *record.PageReclaimer
	dir       *btree.Directory
	forest    *btree.Forest
	chains    *record.ChainStore
	horizon   *mvcc.Horizon
	clock     *mvcc.Clock
	chainEnc  *record.ChainPageEncoder
	dyn       *dynCursor // takes the next runs; step 1 gives each group of nodes its own
	weight    pagefile.WeightEncoding
}

// dynCursor is a dynamic page of props.bin being filled.
type dynCursor struct {
	img    record.DynPageImage
	alloc  pagefile.Allocation
	active bool
}

// open creates the staging directory, the WAL and the data files, and
// assembles the components.
func (b *builder) open(ctx context.Context) error {
	b.staging = filepath.Join(b.dir, stagingDirName)
	b.scratch = newScratch(b.fs.data, filepath.Join(b.staging, scratchDirName))
	// The target is empty (prepareTarget), so MkdirAll creates both.
	if err := b.fs.data.MkdirAll(b.staging); err != nil {
		return fmt.Errorf("bulk: create staging directory: %w", err)
	}
	// The staging directory marks a creation that has not committed: the open takes data
	// files without it and without a control file for a store that lost its control file
	// (§3.3). So it is durable before the first data file gets its name (rmp #4044).
	if err := b.fs.data.SyncDir(b.dir); err != nil {
		return fmt.Errorf("bulk: sync store directory: %w", err)
	}
	// Then the name of the store directory, when the mark is in it: a process that dies in an
	// fsync that fails leaves a directory whose name a power failure takes away, whatever a
	// later process syncs (rmp #4053). No open may take it for an empty directory.
	if err := b.fs.data.SyncDir(filepath.Dir(claimdir.RealDir(b.dir))); err != nil {
		b.nameLost = true
		return fmt.Errorf("bulk: sync parent of build target: %w", err)
	}
	if err := b.fs.data.MkdirAll(b.scratch.dir); err != nil {
		return fmt.Errorf("bulk: create scratch directory: %w", err)
	}
	e := &env{weight: b.cfg.weight, horizon: &mvcc.Horizon{}, clock: &mvcc.Clock{}}
	b.env = e
	w, err := b.fs.openWAL(filepath.Join(b.staging, walBaseName), wal.Options{
		FrameVersion: wal.PagedVersion, BufferBytes: b.cfg.walBuffer,
	})
	if err != nil {
		return fmt.Errorf("bulk: open WAL: %w", err)
	}
	e.wal = w
	if err := pagefile.Create(b.dir, pagefile.CreateOptions{FS: createFS{b.fs.data, filepath.Dir(filepath.Clean(b.dir))}, StoreID: w.StoreID(), Lineage: w.Control().Lineage, Weight: b.cfg.weight, Codecs: b.cfg.codecs}); err != nil {
		return fmt.Errorf("bulk: create data files: %w", err)
	}
	weight := b.cfg.weight
	files, err := pagefile.OpenAll(b.dir, pagefile.OpenOptions{FS: b.fs.data, IOMode: pagefile.DefaultIOMode, StoreID: w.StoreID(), Weight: &weight})
	if err != nil {
		return fmt.Errorf("bulk: open data files: %w", err)
	}
	e.files = files
	return e.assemble(ctx, b.cfg)
}

// assemble builds the page cache and the store components over the open WAL
// and data files.
func (e *env) assemble(ctx context.Context, cfg *buildConfig) error {
	budget, err := memtrack.NewBudget(cfg.memory, cfg.cache)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBuildBudget, err)
	}
	e.budget = budget
	if e.acctSort, err = budget.Account("bulk-sort"); err != nil {
		return err
	}
	if e.acctDict, err = budget.Account("bulk-dictionaries"); err != nil {
		return err
	}
	if e.cache, err = paged.NewCache(&paged.CacheConfig{
		Files: e.files, WAL: e.wal, Budget: budget, Account: "bulk-pagecache-metadata",
		PageCacheBytes: cfg.cache, Horizon: e.horizon, Clock: e.clock,
	}); err != nil {
		return budgetErr("page cache", err)
	}
	free, err := checkFixedReservations(budget, cfg)
	if err != nil {
		return err
	}
	e.placeRoom = free / 4
	pc := e.cache
	e.arena, e.frames, e.pages, e.evictor, e.pager, e.logger = pc.Arena, pc.Frames, pc.Pages, pc.Evictor, pc.Pager, pc.Logger
	e.allocs, e.reclaimer, e.dir, e.forest, e.chains = pc.Allocs, pc.Reclaimer, pc.Directory, pc.Forest, pc.Chains
	if e.ring, err = pagecache.NewRing(&pagecache.RingConfig{Pager: e.pager, Evictor: e.evictor, Strategy: pagecache.BulkWrite}); err != nil {
		return fmt.Errorf("bulk: bulk-write ring: %w", err)
	}
	if err := e.reclaimer.Start(ctx); err != nil {
		return fmt.Errorf("bulk: start page reclaimer: %w", err)
	}
	e.chainEnc = new(record.ChainPageEncoder)
	e.dyn = new(dynCursor)
	for id := btree.TreeTokens; id <= btree.TreeFreeRelIDs; id++ {
		d, _ := btree.SystemDescriptor(id)
		if err := e.dir.Create(ctx, id, d); err != nil {
			return fmt.Errorf("bulk: create system tree %d: %w", id, err)
		}
	}
	return nil
}

// checkFixedReservations refuses, with ErrBuildBudget, a budget whose shared
// pool cannot hold the build's fixed reservations beside the page cache's
// bookkeeping (frame table, page table, evictor, pager I/O buffers), which
// paged.NewCache has just reserved from it. The fixed reservations are those
// held together at the peak of step 3: the two sort buffers (index stream,
// adjacency), the count aggregation and one node's adjacency
// buffer. It runs before step 1, so a budget too small for the build fails
// without reading the input (task 3501, NOTE 5161); what remains after it is
// for the token dictionary, the grouping of nodes and page-table growth, which depend on the
// input; it returns that rest.
func checkFixedReservations(budget *memtrack.Budget, cfg *buildConfig) (int64, error) {
	need := 2*int64(cfg.sortChunk) + int64(cfg.aggEntries)*aggEntryCharge + int64(cfg.adjEntries)*adjEntryCharge
	pool := budget.Pool()
	cache := budget.MetadataUsed()
	free := pool.Limit() - pool.Used()
	if need > free {
		return 0, fmt.Errorf("%w: %d bytes outside the page cache hold its %d bytes of bookkeeping, leaving %d for the %d bytes of sort buffers and counters",
			ErrBuildBudget, budget.Shared(), cache, free, need)
	}
	return free - need, nil
}

// budgetErr wraps a component's construction error, classifying a refused
// budget reservation as ErrBuildBudget.
func budgetErr(what string, err error) error {
	if errors.Is(err, memtrack.ErrPoolExhausted) {
		return fmt.Errorf("%w: %s: %w", ErrBuildBudget, what, err)
	}
	return fmt.Errorf("bulk: %s: %w", what, err)
}

// recLSN returns the recLSN of a frame dirtied by an unlogged change: the
// WAL insert position, the value a logged change would use (§15.1).
func (e *env) recLSN() uint64 { return uint64(max(e.wal.InsertPos(), 0)) }

// putPage writes the whole image img into page of data file k through the
// BulkWrite ring, unlogged.
func (e *env) putPage(ctx context.Context, k pagefile.FileKind, page uint64, img *[pagefile.PageSize / 8]uint64) error {
	f, err := e.ring.NewPage(ctx, k, page)
	if err != nil {
		return fmt.Errorf("bulk: %s page %d: %w", k, page, err)
	}
	defer e.frames.ExclusiveRelease(f)
	e.arena.StoreWords(f, 0, img[:])
	e.frames.MarkDirty(f, e.recLSN())
	return nil
}

// setMeta stores v in meta slot slot of data file k, unlogged.
func (e *env) setMeta(ctx context.Context, k pagefile.FileKind, slot int, v uint64) error {
	w, ok := pagefile.MetaSlotWord(slot)
	if !ok {
		return fmt.Errorf("bulk: meta slot %d", slot)
	}
	f, err := e.pager.LatchExclusive(ctx, k, pagefile.MetaPageNo)
	if err != nil {
		return fmt.Errorf("bulk: %s meta page: %w", k, err)
	}
	defer e.frames.ExclusiveRelease(f)
	words := e.arena.Words(f)
	if pagefile.HeaderFromWords([4]uint64{0, atomic.LoadUint64(&words[1]), 0, 0}).Type != pagefile.PageTypeMeta {
		return &pagefile.CorruptError{File: k, Page: pagefile.MetaPageNo, Reason: "page 1 is not a meta page"}
	}
	atomic.StoreUint64(&words[w], v)
	e.frames.MarkDirty(f, e.recLSN())
	return nil
}

// setSpace changes the space-map field of allocation a from want to code,
// unlogged. The allocator has created the map page (§6).
func (e *env) setSpace(ctx context.Context, a pagefile.Allocation, want, code pagefile.SpaceCode) error {
	word, shift, ok := pagefile.SpaceMapField(a.PageInGroup)
	if !ok {
		return &pagefile.CorruptError{File: a.Kind, Page: a.MapPage, Reason: "space-map field out of range"}
	}
	f, err := e.pager.LatchExclusive(ctx, a.Kind, a.MapPage)
	if err != nil {
		return fmt.Errorf("bulk: %s space map %d: %w", a.Kind, a.MapPage, err)
	}
	defer e.frames.ExclusiveRelease(f)
	words := e.arena.Words(f)
	mw := atomic.LoadUint64(&words[word])
	if got := pagefile.SpaceCodeAt(mw, shift); got != want {
		return &pagefile.CorruptError{File: a.Kind, Page: a.MapPage,
			Reason: fmt.Sprintf("space-map field of page %d is %s, want %s", a.Page, got, want)}
	}
	atomic.StoreUint64(&words[word], pagefile.WithSpaceCode(mw, shift, code))
	e.frames.MarkDirty(f, e.recLSN())
	return nil
}

// allocProps allocates one props.bin page, marking it ALLOCATED, and returns
// it with its allocation (for a later space-class change).
func (e *env) allocProps(ctx context.Context) (pagefile.Allocation, error) {
	var got pagefile.Allocation
	_, err := e.allocs[pagefile.FileKindProps].Alloc(ctx, 0, func(a pagefile.Allocation) error {
		got = a
		return e.setSpace(ctx, a, pagefile.SpaceFree, pagefile.SpaceAllocated)
	})
	if err != nil {
		return pagefile.Allocation{}, fmt.Errorf("bulk: allocate props.bin page: %w", err)
	}
	return got, nil
}

// writeChain writes data (1 to record.MaxValueBytes bytes) as an overflow
// chain owned by owner (§10.3), last page first, and returns its reference.
func (e *env) writeChain(ctx context.Context, owner uint64, data []byte) (record.ChainRef, error) {
	total := uint64(len(data))
	if total == 0 || total > record.MaxValueBytes {
		return record.ChainRef{}, fmt.Errorf("%w: chain of %d bytes", ErrInvalidInput, total)
	}
	n := record.ChainPages(total)
	var next uint64
	for i := n; i > 0; i-- {
		start := (i - 1) * record.ChainPayloadBytes
		end := min(start+record.ChainPayloadBytes, total)
		var pageTotal uint64
		if i == 1 {
			pageTotal = total
		}
		a, err := e.allocProps(ctx)
		if err != nil {
			return record.ChainRef{}, err
		}
		img, err := e.chainEnc.Encode(owner, next, pageTotal, data[start:end])
		if err != nil {
			return record.ChainRef{}, err
		}
		if err := e.putPage(ctx, pagefile.FileKindProps, a.Page, img); err != nil {
			return record.ChainRef{}, err
		}
		next = a.Page
	}
	ptr, ok := record.MakePagePtr(next, 0)
	if !ok {
		return record.ChainRef{}, &pagefile.CorruptError{File: pagefile.FileKindProps, Page: next, Reason: "chain page beyond the PagePtr range"}
	}
	return record.ChainRef{Ptr: ptr, Total: total}, nil
}

// writePackedChain writes data as a chain owned by owner that is packed
// (§10.5) when the store packs chains and the length leaves a head that fits a
// run: the whole pages of the tail first, then the head run — nextPage and the
// head bytes — packed with the other runs. Otherwise it is writeChain. The
// caller keeps each record within record.MaxPackedChains packed chains.
func (e *env) writePackedChain(ctx context.Context, owner uint64, data []byte) (record.ChainRef, error) {
	total := uint64(len(data))
	head, packed := record.PackedHeadBytes(total)
	if !packed || total > record.MaxValueBytes {
		return e.writeChain(ctx, owner, data)
	}
	var next uint64
	if int(total) > head {
		tail, err := e.writeChain(ctx, owner, data[head:])
		if err != nil {
			return record.ChainRef{}, err
		}
		next = tail.Page()
	}
	e.headBuf = binary.LittleEndian.AppendUint64(e.headBuf[:0], next)
	e.headBuf = append(e.headBuf, data[:head]...)
	ref, err := e.writeRun(ctx, owner, record.OwnerChain, e.headBuf)
	if err != nil {
		return record.ChainRef{}, err
	}
	return record.ChainRef{Ptr: ref, Total: total}, nil
}

// writeRun stores payload as a dynamic run of owner (§10.1) and returns its
// reference. Runs are packed into the page image of e.dyn; a page that
// cannot take the run is written first.
func (e *env) writeRun(ctx context.Context, owner uint64, kind record.OwnerKind, payload []byte) (record.PagePtr, error) {
	if e.dyn.active {
		if ref, ok := e.dyn.img.AddRun(owner, kind, payload); ok {
			return ref, nil
		}
		if err := e.flushDyn(ctx); err != nil {
			return 0, err
		}
	}
	a, err := e.allocProps(ctx)
	if err != nil {
		return 0, err
	}
	e.dyn.alloc = a
	e.dyn.img.Reset(a.Page)
	e.dyn.active = true
	ref, ok := e.dyn.img.AddRun(owner, kind, payload)
	if !ok {
		return 0, fmt.Errorf("%w: run payload of %d bytes", ErrInvalidInput, len(payload))
	}
	return ref, nil
}

// flushDyn writes the dynamic page being filled and sets its space class
// (OPEN when at least a quarter of its units are free, §10.2).
func (e *env) flushDyn(ctx context.Context) error {
	d := e.dyn
	if !d.active {
		return nil
	}
	d.active = false
	if err := e.putPage(ctx, pagefile.FileKindProps, d.img.Page(), d.img.Words()); err != nil {
		return err
	}
	if c := record.SpaceClass(d.img.FreeUnits()); c != pagefile.SpaceAllocated {
		return e.setSpace(ctx, d.alloc, pagefile.SpaceAllocated, c)
	}
	return nil
}

// checkpoint makes the build durable with an empty redo tail (§15.3): the
// page reclaimer is stopped first (it logs PAGE_FREE records), then P0 is
// read, every dirty frame is written back, the six data files are fsynced,
// and a CHECKPOINT record with redo LSN P0 is appended, made durable and
// marked in the control file; the segments below P0 are reclaimed.
func (e *env) checkpoint(ctx context.Context) error {
	if err := e.reclaimer.Close(ctx); err != nil {
		return fmt.Errorf("bulk: stop page reclaimer: %w", err)
	}
	p0, err := e.wal.BeginCheckpoint()
	if err != nil {
		return fmt.Errorf("bulk: begin checkpoint: %w", err)
	}
	if err := e.flushAll(ctx); err != nil {
		return err
	}
	kinds := pagefile.FileKinds()
	if err := checkpoint.SyncStamped(e.wal, e.pager, kinds[:], e.files.WriteStamp, p0); err != nil {
		return fmt.Errorf("bulk: %w", err)
	}
	m := wal.CheckpointMain{
		StreamHighWater: make([]uint64, pagefile.MaxUndoStreams),
		RedoLSN:         uint64(p0), //nolint:gosec // G115: log positions are non-negative
		MaxCommitTS:     mvcc.FrozenTS,
	}
	main, err := wal.AppendCheckpointMain(nil, &m)
	if err != nil {
		return fmt.Errorf("bulk: encode checkpoint: %w", err)
	}
	rec, err := wal.EncodeRecord(nil, &wal.Record{Type: wal.RecCheckpoint, Main: main})
	if err != nil {
		return fmt.Errorf("bulk: encode checkpoint: %w", err)
	}
	lsn, err := e.wal.AppendRecord(rec)
	if err != nil {
		return fmt.Errorf("bulk: append checkpoint: %w", err)
	}
	if err := e.wal.SyncGroup(lsn); err != nil {
		return fmt.Errorf("bulk: sync checkpoint: %w", err)
	}
	if err := e.wal.MarkCheckpoint(p0, lsn); err != nil {
		return fmt.Errorf("bulk: mark checkpoint: %w", err)
	}
	if _, err := e.wal.ReclaimSegments(); err != nil {
		return fmt.Errorf("bulk: reclaim WAL segments: %w", err)
	}
	return nil
}

// flushAll writes back every dirty frame, in file and page order, until none
// is dirty (no other writer runs: the build is idle and the reclaimer is
// stopped, so a second pass only meets frames the evictor was writing).
func (e *env) flushAll(ctx context.Context) error {
	type target struct {
		b pagecache.Binding
		f uint32
	}
	var targets []target
	for range 4 {
		targets = targets[:0]
		for f := range e.frames.DirtyFrames() {
			targets = append(targets, target{b: e.frames.Binding(f), f: f})
		}
		if len(targets) == 0 {
			return nil
		}
		slices.SortFunc(targets, func(x, y target) int {
			switch {
			case x.b < y.b:
				return -1
			case x.b > y.b:
				return 1
			}
			return 0
		})
		for _, t := range targets {
			if err := e.pager.WriteBack(ctx, t.f); err != nil {
				return fmt.Errorf("bulk: checkpoint write-back: %w", err)
			}
		}
	}
	for range e.frames.DirtyFrames() {
		return errors.New("bulk: checkpoint: frames still dirty after write-back")
	}
	return nil
}

// close stops the background goroutines and releases every component, in the
// order of §15.8: ring, then the page cache (reclaimer, evictor before the
// WAL, pager, page and frame tables, arena), WAL, data files.
func (e *env) close(ctx context.Context) error {
	var errs []error
	if e.ring != nil {
		e.ring.Close()
	}
	if e.cache != nil {
		if err := e.cache.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if e.wal != nil {
		if err := e.wal.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			errs = append(errs, err)
		}
	}
	if e.files != nil {
		if err := e.files.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
