package record

import (
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Deferred freeing of B+tree pages (sprint 382 task 3436; docs/storage-format-
// v1.md §6, §11.5, §15.6; 3415 NOTE 4475).
//
// A structure modification (merge, root shrink) or a tree release
// (btree.Directory.Release, btree.Forest.Drop) unlinks pages in its SMO record
// and hands them to the [btree.Reclaimer]. They are still ALLOCATED, and an
// optimistic reader that read a parent before the SMO may still descend into
// one. A page returns to FREE only once every reader that could hold its
// number has finished: the page is stamped with the visible frontier when it
// is retired (Clock.ReadTS, after the SMO was logged), and freed when the test
// of mvcc.AbortedEntryReclaimable(horizon, stamp, frontier), sampled once per
// pass, holds: every reader registered at the check began after the stamp, or
// none is registered once the page is queued (3390 C10, the rule purge applies
// to aborted entries).
// Readers that do not register in the horizon (purge, checkpoint) descend
// with optimistic lock coupling, whose parent re-validation fails once the
// SMO changed the parent, so they never follow a retired page's number into
// a reused page undetected. A reader that still lands
// on a reused page detects the new page type or owner and restarts (§11.1).
// The release or drop of a whole tree changes no parent page: it excludes
// the deletes of background rollbacks, which do not register either, for its
// duration (btree.Tree.Delete, rmp #3952).
//
// The free is one redo-only SYS PAGE_FREE record per space-map page (MAP_SET
// RETIRED → FREE for each page, §6, §14.5).
//
// The same gate frees the props.bin overflow-chain pages of a replaced
// statistics generation (task 3443, sprint DECISION 545; statsgen.go): the
// statistics store marks them RETIRED in SYS PAGE_RETIRE records and hands
// them over through [PageReclaimer.Retire] with kind props.bin.
//
// # Durable retired list (DECISION 542, closing 3415 FINDING 4474)
//
// The record that unlinks a page marks it RETIRED (space-map code 3,
// [pagefile.SpaceRetired]; store/btree retire.go), so the space maps are the
// durable retired list and the RAM queue only its working copy. After
// recovery, [PageReclaimer.Recover] scans the SPACE_MAP pages of the
// reclaimer's files (one page per 1 022 MiB of file: well inside the open
// budget, D29)
// and queues every RETIRED page with stamp 0 — no reader of the crashed
// process survives — so it is freed by the first pass. A retirement dropped
// because the queue was full stays RETIRED and is recovered at the next open.

// Reclaimer bounds and defaults.
const (
	// DefaultMaxRetired bounds the pages waiting to be freed. A retirement
	// beyond it is leaked (counted in [ReclaimStats.Dropped]): Retire must not
	// block.
	DefaultMaxRetired = 1 << 16
	// reclaimBatch bounds the pages one SYS PAGE_FREE record frees.
	reclaimBatch = 256
	// reclaimPassPages bounds the pages one worker pass frees.
	reclaimPassPages = 4096
	// maxHeld bounds the pages of props.bin that Recover keeps until purge has passed
	// the open (16 GiB); one beyond it stays RETIRED until the next open.
	maxHeld           = 1 << 20
	reclaimMinBackoff = time.Millisecond
	reclaimMaxBackoff = 100 * time.Millisecond
)

// pageFreeCredits bounds one SYS PAGE_FREE record: one block (a full-page
// image, or at most reclaimBatch MAP_SET ops, both below a page plus 64
// bytes), its reference, the record header, the main data and the frame
// header.
const pageFreeCredits = pagefile.PageSize + 64 + wal.BlockRefBytes + wal.RecordHeaderBytes + 8 + wal.PagedHeaderSize

// ErrReclaimClosed reports a call after [PageReclaimer.Close].
var ErrReclaimClosed = fmt.Errorf("record: page reclaimer closed: %w", pagefile.ErrStoreClosed)

// PageReclaimerConfig configures [NewPageReclaimer].
//
// A PageReclaimerConfig is a plain value; NewPageReclaimer keeps the
// pointers it holds, not the struct.
type PageReclaimerConfig struct {
	// Pager, Frames and Arena reach the space-map pages.
	Pager  *pagecache.Pager
	Frames *pagecache.FrameTable
	Arena  *pagecache.Arena
	// Logger appends the SYS PAGE_FREE records.
	Logger *pagecache.PageLogger
	// WAL supplies the credits of each record.
	WAL *wal.Writer
	// Allocators are the page allocators of the files whose pages may be
	// retired: index.bin and dense.bin (the B+tree files) and props.bin
	// (statistics chains, [StatsStore]). At least one; one per file kind.
	Allocators []*pagefile.Allocator
	// Horizon and Clock give the reuse gate.
	Horizon *mvcc.Horizon
	Clock   *mvcc.Clock
	// MaxRetired bounds the waiting pages; 0 selects DefaultMaxRetired.
	MaxRetired int
	// Label names the store in its goroutines' pprof labels ("store"), so
	// the goroutines of two stores in one process are told apart; empty
	// selects "paged".
	Label string
}

// retiredPage is one page waiting to be freed.
type retiredPage struct {
	page uint64
	ts   uint64
	kind pagefile.FileKind
}

// ReclaimStats is a point-in-time view of a [PageReclaimer]. It is a plain
// value.
type ReclaimStats struct {
	// Queued is the number of pages waiting; Capacity its bound. Held is the number of
	// pages of props.bin that wait for purge to pass the open.
	Queued, Capacity, Held int
	// Retired counts pages handed in; Freed pages returned to FREE; Dropped
	// retirements not queued because the queue was full (they stay RETIRED
	// and are found by the next Recover); Recovered RETIRED pages queued by
	// Recover; Records the PAGE_FREE records appended; Busy the passes a
	// busy space-map latch ended (try-acquisition, format §15.1).
	Retired, Freed, Dropped, Recovered, Records, Busy uint64
	// Running reports whether the worker goroutine is alive.
	Running bool
}

// PageReclaimer implements [btree.Reclaimer]: it frees the pages structure
// modifications unlink once no reader can hold their numbers (see
// reclaim.go). It also implements [undo.PurgeHook], so purge passes wake it.
//
// PageReclaimer is safe for concurrent use by any number of goroutines:
// [PageReclaimer.Retire], the hook methods, [PageReclaimer.Stats] and
// [PageReclaimer.Err] never block on the worker; the queue is guarded by a
// mutex held only to append or detach entries. [PageReclaimer.Start] and
// [PageReclaimer.Close] are serialised by an internal mutex.
type PageReclaimer struct {
	label   string // pprof "store" label
	io      frameIO
	logger  *pagecache.PageLogger
	wal     *wal.Writer
	allocs  [pagefile.FileKindUndo + 1]*pagefile.Allocator
	horizon *mvcc.Horizon
	clock   *mvcc.Clock
	max     int

	mu    sync.Mutex
	queue []retiredPage // FIFO; guarded by mu
	// held are the RETIRED pages of props.bin that Recover found, ascending, and 0 for one
	// that purge took over (forgetHeld). From heldAt on they go to the queue once purge has
	// passed heldUntil. All guarded by mu; heldUntil is set by Recover, before Start.
	held      []uint64
	heldAt    int
	heldUntil uint64

	wake        chan struct{}
	wakePending atomic.Bool

	lifeMu  sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	done    chan struct{}
	running atomic.Bool

	failed   atomic.Pointer[error]
	retrying atomic.Pointer[error] // the transient error of the last pass

	// beforeScan, when set, runs in pass after the reader horizon was sampled
	// and before the queue is locked. Test-only seam (rmp #3949).
	beforeScan atomic.Pointer[func()]
	passFault  atomic.Pointer[func() error] // ends a pass with its error; tests only

	// Worker scratch: used by the worker, or by Close after the worker
	// stopped.
	batch []retiredPage
	keep  []retiredPage
	group []uint64
	free  freeScratch

	retired, freed, dropped, recovered, records, busy atomic.Uint64
	purged                                            atomic.Uint64 // the last PurgedThrough
}

// NewPageReclaimer returns the reclaimer over cfg. It fails with an error
// wrapping [ErrInvalidConfig] for a missing field, an allocator of a file
// without a space map or two allocators of one file.
func NewPageReclaimer(cfg *PageReclaimerConfig) (*PageReclaimer, error) {
	if cfg == nil || cfg.Pager == nil || cfg.Frames == nil || cfg.Arena == nil || cfg.Logger == nil || cfg.WAL == nil ||
		cfg.Horizon == nil || cfg.Clock == nil || len(cfg.Allocators) == 0 {
		return nil, fmt.Errorf("%w: page reclaimer needs a pager, frame table, arena, page logger, WAL writer, allocators, horizon and clock", ErrInvalidConfig)
	}
	if cfg.MaxRetired < 0 {
		return nil, fmt.Errorf("%w: MaxRetired %d", ErrInvalidConfig, cfg.MaxRetired)
	}
	r := &PageReclaimer{
		io:      frameIO{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena},
		logger:  cfg.Logger,
		wal:     cfg.WAL,
		horizon: cfg.Horizon,
		clock:   cfg.Clock,
		max:     cfg.MaxRetired,
		wake:    make(chan struct{}, 1),
		label:   cfg.Label,
	}
	if r.label == "" {
		r.label = "paged"
	}
	if r.max == 0 {
		r.max = DefaultMaxRetired
	}
	for _, a := range cfg.Allocators {
		if a == nil || !a.Kind().HasSpaceMap() || int(a.Kind()) >= len(r.allocs) || r.allocs[a.Kind()] != nil {
			return nil, fmt.Errorf("%w: page reclaimer allocators must be distinct files with a space map", ErrInvalidConfig)
		}
		r.allocs[a.Kind()] = a
	}
	return r, nil
}

// Retire implements [btree.Reclaimer]. It stamps pages with the visible
// frontier and queues them; it never blocks and does not retain pages. A page
// of a file the reclaimer has no allocator for, or one beyond the queue
// bound, is leaked and counted.
func (r *PageReclaimer) Retire(kind pagefile.FileKind, pages []uint64) {
	if len(pages) == 0 {
		return
	}
	ts := r.clock.ReadTS()
	n := uint64(len(pages))
	r.retired.Add(n)
	if int(kind) >= len(r.allocs) || r.allocs[kind] == nil {
		r.dropped.Add(n)
		return
	}
	r.mu.Lock()
	room := r.max - len(r.queue)
	take := min(len(pages), max(room, 0))
	for _, p := range pages[:take] {
		r.queue = append(r.queue, retiredPage{page: p, ts: ts, kind: kind})
	}
	r.mu.Unlock()
	if take < len(pages) {
		r.dropped.Add(uint64(len(pages) - take)) //nolint:gosec // G115: take <= len(pages)
	}
	r.Notify()
}

// IDReleased implements [undo.PurgeHook]; the reclaimer needs no id.
func (r *PageReclaimer) IDReleased(pagefile.IDKind, uint64) {}

// PurgedThrough implements [undo.PurgeHook]: a purge pass moved the horizon,
// so retired pages may have become free.
func (r *PageReclaimer) PurgedThrough(ts uint64) {
	r.purged.Store(ts)
	r.Notify()
}

// forgetHeld drops pages, sorted, from the held ones: purge has finished the version that
// named them and frees them itself. It is called before the first of them is freed, and
// before purge passes the transaction of that version, so none has left for the queue.
func (r *PageReclaimer) forgetHeld(pages []uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.heldAt == len(r.held) {
		return
	}
	taken := make(map[uint64]struct{}, len(pages))
	for _, p := range pages {
		taken[p] = struct{}{}
	}
	for i, p := range r.held {
		if _, ok := taken[p]; ok {
			r.held[i] = 0
		}
	}
}

// Notify wakes the worker. It never blocks.
func (r *PageReclaimer) Notify() {
	if r.wakePending.CompareAndSwap(false, true) {
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
}

// Start starts the worker goroutine (labelled gograph=page-reclaim and
// store=<Label>). It is idempotent and fails with [ErrReclaimClosed] after
// Close.
func (r *PageReclaimer) Start(ctx context.Context) error {
	r.lifeMu.Lock()
	defer r.lifeMu.Unlock()
	if r.closed {
		return ErrReclaimClosed
	}
	if r.started {
		return nil
	}
	lctx, cancel := context.WithCancel(ctx)
	r.started, r.cancel, r.done = true, cancel, make(chan struct{})
	done := r.done
	r.running.Store(true)
	go pprof.Do(lctx, pprof.Labels("gograph", "page-reclaim", "store", r.label), func(ctx context.Context) {
		returned := false
		defer func() {
			if !returned {
				// Code of the host, its metrics backend for example, has ended this goroutine with
				// runtime.Goexit: [PageReclaimer.Err] tells, and the next open frees the pages
				// (rmp #4150). A panic ends the process, so it is not looked for.
				r.failed.CompareAndSwap(nil, &errReclaimEnded)
			}
			r.running.Store(false)
			close(done)
		}()
		r.run(ctx)
		returned = true
	})
	return nil
}

// errReclaimEnded is the cause when something ended the worker with runtime.Goexit.
var errReclaimEnded = errors.New("record: the goroutine of the page reclaimer was ended by runtime.Goexit")

// Close stops the worker, then frees every queued page the reuse gate
// allows, bounded by ctx; the store calls it after every reader ended (format
// §15.8), when the gate allows them all. Pages it cannot free are leaked.
// Close is idempotent; later calls return nil.
func (r *PageReclaimer) Close(ctx context.Context) error {
	r.lifeMu.Lock()
	if r.closed {
		r.lifeMu.Unlock()
		return nil
	}
	r.closed = true
	cancel, done := r.cancel, r.done
	r.lifeMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	if err := r.Err(); err != nil {
		return err
	}
	for {
		n, err := r.pass(ctx, reclaimPassPages)
		if err != nil || n == 0 {
			return err
		}
	}
}

// Err returns nil while the reclaimer is healthy and the fail-stop cause
// after a free failed (a space-map field that is not ALLOCATED, a WAL
// failure). The worker has then stopped; retired pages are no longer freed.
func (r *PageReclaimer) Err() error {
	if e := r.failed.Load(); e != nil {
		return *e
	}
	return nil
}

// Retrying returns the transient error that ended the last pass, or nil. The worker
// repeats the pass until it succeeds.
func (r *PageReclaimer) Retrying() error {
	if e := r.retrying.Load(); e != nil {
		return *e
	}
	return nil
}

// Stats returns a point-in-time view of r.
func (r *PageReclaimer) Stats() ReclaimStats {
	r.mu.Lock()
	q, held := len(r.queue), len(r.held)-r.heldAt
	r.mu.Unlock()
	return ReclaimStats{
		Queued: q, Capacity: r.max, Held: held,
		Retired: r.retired.Load(), Freed: r.freed.Load(), Dropped: r.dropped.Load(),
		Recovered: r.recovered.Load(), Records: r.records.Load(), Busy: r.busy.Load(),
		Running: r.running.Load(),
	}
}

// run is the worker loop: a pass on every wake, and while pages wait, a pass
// after a backoff that doubles from reclaimMinBackoff to reclaimMaxBackoff
// between passes that freed nothing.
func (r *PageReclaimer) run(ctx context.Context) {
	backoff, retry := reclaimMinBackoff, pagecache.RetryMinBackoff
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	wake := r.wake // nil while the worker waits after a transient error
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			r.wakePending.Store(false)
		case <-timer.C:
		}
		// Background path: every page latch is try-acquired (format §15.1,
		// task 3436 DECISION 4660). A busy map page requeues its batch
		// (pass) and the worker backs off.
		n, err := r.pass(pagecache.TryOnly(ctx), reclaimPassPages)
		if errors.Is(err, pagecache.ErrWouldBlock) {
			r.busy.Add(1)
			n, err = 0, nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !pagecache.Transient(err) {
				r.failed.CompareAndSwap(nil, &err)
				metrics.IncCounter("store.record.reclaim.failures", 1)
				return
			}
			// The pages not freed are back in the queue (rmp #3948).
			r.retrying.Store(&err)
			metrics.IncCounter("store.record.reclaim.retries", 1)
			wake, backoff = nil, retry
			retry = min(2*retry, pagecache.RetryMaxBackoff)
		} else if n > 0 {
			r.retrying.Store(nil)
			wake, retry = r.wake, pagecache.RetryMinBackoff
			backoff = reclaimMinBackoff
		} else {
			r.retrying.Store(nil)
			wake, retry = r.wake, pagecache.RetryMinBackoff
			backoff = min(2*backoff, reclaimMaxBackoff)
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(backoff)
	}
}

// pass frees up to limit queued pages that the reuse gate allows and returns
// how many it freed. The gate is checked from the head of the FIFO, which is
// stamped in near-ascending order; the first page it refuses ends the scan, so
// a pass costs O(pages freed). Pages not freed (gate refused, or an error)
// return to the head of the queue.
func (r *PageReclaimer) pass(ctx context.Context, limit int) (int, error) {
	// mvcc.AbortedEntryReclaimable, sampled once per pass: the frontier
	// before the horizon (Horizon.Oldest contract), then the idle test. The
	// frontier bounds what oldest admits: a page retired after this point is
	// stamped at or above it. The idle test has no such bound, so it is
	// sampled under the queue lock: every page it is applied to was unlinked
	// and queued before the sample, and a reader that registers after it
	// cannot reach them. Sampled before the lock, it freed pages retired in
	// between under readers registered in between (rmp #3949).
	if f := r.passFault.Load(); f != nil {
		if err := (*f)(); err != nil {
			return 0, err
		}
	}
	frontier := r.clock.ReadTS()
	oldest := r.horizon.Oldest(frontier)
	if f := r.beforeScan.Load(); f != nil {
		(*f)() // test seam (rmp #3949); nil in production
	}
	r.mu.Lock()
	idle := r.horizon.Active() == 0
	if r.purged.Load() >= r.heldUntil {
		// No version that was there at the open can name them now.
		for ; r.heldAt < len(r.held) && len(r.queue) < limit; r.heldAt++ {
			if page := r.held[r.heldAt]; page != 0 {
				r.queue = append(r.queue, retiredPage{page: page, kind: pagefile.FileKindProps})
			}
		}
		if r.heldAt == len(r.held) {
			r.held, r.heldAt = nil, 0
		}
	}
	n := 0
	for n < len(r.queue) && n < limit && (idle || oldest > r.queue[n].ts) {
		n++
	}
	r.batch = append(r.batch[:0], r.queue[:n]...)
	r.queue = r.queue[:copy(r.queue, r.queue[n:])]
	r.mu.Unlock()
	if n == 0 {
		return 0, nil
	}
	// Group by file and space-map page; free each group in records of at
	// most reclaimBatch pages.
	slices.SortFunc(r.batch, func(a, b retiredPage) int {
		if a.kind != b.kind {
			return int(a.kind) - int(b.kind)
		}
		switch {
		case a.page < b.page:
			return -1
		case a.page > b.page:
			return 1
		}
		return 0
	})
	freed := 0
	var err error
	i := 0
	for i < len(r.batch) && err == nil {
		k := r.batch[i].kind
		_, mapPage, _, ok := pagefile.SpaceMapLocate(k, r.batch[i].page)
		if !ok {
			err = &pagefile.CorruptError{File: k, Page: r.batch[i].page, Reason: "retired page outside the space map"}
			break
		}
		j := i + 1
		for j < len(r.batch) && j-i < reclaimBatch && r.batch[j].kind == k {
			_, mp, _, _ := pagefile.SpaceMapLocate(k, r.batch[j].page)
			if mp != mapPage {
				break
			}
			j++
		}
		r.group = r.group[:0]
		for _, p := range r.batch[i:j] {
			r.group = append(r.group, p.page)
		}
		if err = freeRetiredGroup(ctx, &r.io, r.logger, r.wal, r.allocs[k], &r.free, mapPage, r.group); err == nil {
			r.records.Add(1)
			r.freed.Add(uint64(j - i))
			freed += j - i
			i = j
		}
	}
	if i < len(r.batch) {
		// Requeue what was not freed, ahead of later retirements.
		r.mu.Lock()
		r.keep = append(append(r.keep[:0], r.batch[i:]...), r.queue...)
		r.queue, r.keep = r.keep, r.queue[:0]
		r.mu.Unlock()
	}
	return freed, err
}

// freeScratch is the working memory of [freeRetiredGroup], owned by one goroutine.
type freeScratch struct {
	ops     wal.OpBuffer
	log     pagecache.LogBuffer
	main    []byte
	credits wal.Credits
	changes [1]pagecache.PageChange
}

// freeRetiredGroup frees pages, all RETIRED and on the SPACE_MAP page mapPage of
// alloc's file, at most reclaimBatch of them, in one
// SYS PAGE_FREE record: credits first, then the map page's exclusive latch,
// every field checked RETIRED before any change, then the MAP_SET ops
// applied through the allocator (whose RAM hint learns the free page) and
// logged.
func freeRetiredGroup(ctx context.Context, io *frameIO, logger *pagecache.PageLogger, log *wal.Writer, alloc *pagefile.Allocator, sc *freeScratch, mapPage uint64, pages []uint64) error {
	k, ext := alloc.Kind(), alloc.Extent()
	for _, p := range pages {
		if p >= ext || pagefile.IsReservedPage(k, p) {
			return &pagefile.CorruptError{File: k, Page: p, Reason: "retired page is reserved or beyond the file"}
		}
	}
	if err := log.AcquireCredits(ctx, &sc.credits, pageFreeCredits); err != nil {
		return fmt.Errorf("record: page-free record credits: %w", err)
	}
	defer log.ReleaseCredits(&sc.credits)
	mf, err := io.latchX(ctx, k, mapPage)
	if err != nil {
		return err
	}
	defer io.frames.ExclusiveRelease(mf)
	w := io.arena.Words(mf)
	var group uint64
	for i, p := range pages {
		g, _, idx, _ := pagefile.SpaceMapLocate(k, p)
		if i == 0 {
			group = g
			if err := checkMapHeader(w, k, mapPage, g); err != nil {
				return err
			}
		}
		word, shift, ok := pagefile.SpaceMapField(idx)
		if !ok || pagefile.SpaceCodeAt(atomic.LoadUint64(&w[word]), shift) != pagefile.SpaceRetired {
			return &pagefile.CorruptError{File: k, Page: mapPage, Reason: "retired page is not RETIRED in the space map"}
		}
	}
	logger.BeginChange(mf)
	logger.ResetOps(&sc.ops)
	for _, p := range pages {
		ferr := alloc.Free(p, func(al pagefile.Allocation) error {
			if al.MapPage != mapPage || al.Group != group {
				return &pagefile.CorruptError{File: k, Page: p, Reason: "space-map location changed"}
			}
			word, shift, _ := pagefile.SpaceMapField(al.PageInGroup)
			atomic.StoreUint64(&w[word], pagefile.WithSpaceCode(atomic.LoadUint64(&w[word]), shift, pagefile.SpaceFree))
			sc.ops.MapSet(al.PageInGroup, uint8(pagefile.SpaceFree))
			return nil
		})
		if ferr != nil {
			// Fields already changed are in the frame but not in the log:
			// fail-stop (pagecache.PageLogger.Log contract).
			return fmt.Errorf("record: free retired %s page %d: %w", k, p, ferr)
		}
	}
	ops, err := sc.ops.Bytes()
	if err != nil {
		return err
	}
	sc.main = wal.AppendSysMain(sc.main[:0], wal.SysPageFree, nil)
	sc.changes[0] = pagecache.PageChange{Frame: mf, Ops: ops}
	rec := pagecache.PageRecord{Type: wal.RecSys, Main: sc.main, Changes: sc.changes[:]}
	if _, err := logger.LogWith(&sc.credits, &sc.log, &rec); err != nil {
		return fmt.Errorf("record: log page free: %w", err)
	}
	return nil
}

// Recover queues every page the space maps of the reclaimer's files mark
// RETIRED (DECISION 542): the retirements a crash left unfreed. The engine
// calls it once after recovery, after btree.Directory.ResumeReleases (so no
// page of a tree still named by a RELEASING entry is queued) and
// [StatsStore.Recover] (whose Retire calls queue the RETIRED chain pages it
// finds; Recover skips pages already queued, while Retire does not, so the
// reverse order would queue them twice), and before [PageReclaimer.Start]. It reads each SPACE_MAP page within the files'
// extents as a consistent image, holding no latch, and queues each RETIRED
// page not already queued, with stamp 0 (no reader of the crashed process
// survives), up to the queue bound; pages beyond it stay RETIRED for the next
// Recover and are counted in [ReclaimStats.Dropped]. It returns the number of
// pages queued.
//
// A RETIRED page of props.bin may belong to a version whose purge the crash
// interrupted (recpurge.go, "Large versions"): purge still has to find it there. Such
// pages are held, up to maxHeld, until purge has passed every transaction committed by
// now, so the clock must have its restored value.
func (r *PageReclaimer) Recover(ctx context.Context) (int, error) {
	r.heldUntil = r.clock.ReadTS()
	r.mu.Lock()
	queued := make(map[retiredKey]struct{}, len(r.queue))
	for _, q := range r.queue {
		queued[retiredKey{kind: q.kind, page: q.page}] = struct{}{}
	}
	r.mu.Unlock()
	img := new([pagefile.PageSize / 8]uint64)
	total := 0
	for k, alloc := range r.allocs {
		if alloc == nil {
			continue
		}
		kind := pagefile.FileKind(k)
		ext := alloc.Extent()
		groups := (ext + pagefile.SpaceMapGroupPages - 1) / pagefile.SpaceMapGroupPages
		for g := range min(groups, alloc.MapGroups()) { // no page of a later group was ever allocated
			if err := ctx.Err(); err != nil {
				return total, err
			}
			mapPage := pagefile.SpaceMapPageOf(g)
			if mapPage >= ext {
				break
			}
			if err := r.io.pager.ReadPage(ctx, kind, mapPage, img); err != nil {
				return total, err
			}
			if pagefile.HeaderFromWords([4]uint64(img[:4])).Type != pagefile.PageTypeSpaceMap {
				return total, &pagefile.CorruptError{File: kind, Page: mapPage, Reason: "space-map page has another page type"}
			}
			base := g * pagefile.SpaceMapGroupPages
			limit := min(uint64(pagefile.SpaceMapGroupPages), ext-base)
			n, err := r.recoverGroup(kind, img, base, limit, queued)
			total += n
			if err != nil {
				return total, err
			}
		}
	}
	r.recovered.Add(uint64(total))
	if total > 0 {
		r.Notify()
	}
	return total, nil
}

// retiredKey identifies a retired page across files.
type retiredKey struct {
	page uint64
	kind pagefile.FileKind
}

// recoverGroup queues the RETIRED pages of the space-map image img of the
// group starting at base (limit pages of it lie inside the file).
func (r *PageReclaimer) recoverGroup(kind pagefile.FileKind, img *[pagefile.PageSize / 8]uint64, base, limit uint64, queued map[retiredKey]struct{}) (int, error) {
	n := 0
	for i := range uint32(limit) { //nolint:gosec // G115: limit <= SpaceMapGroupPages
		word, shift, ok := pagefile.SpaceMapField(i)
		if !ok {
			break
		}
		if pagefile.SpaceCodeAt(img[word], shift) != pagefile.SpaceRetired {
			continue
		}
		page := base + uint64(i)
		if pagefile.IsReservedPage(kind, page) {
			return n, &pagefile.CorruptError{File: kind, Page: page, Reason: "reserved page marked RETIRED"}
		}
		if _, ok := queued[retiredKey{kind: kind, page: page}]; ok {
			continue
		}
		r.mu.Lock()
		var full bool
		if kind == pagefile.FileKindProps {
			if full = len(r.held) >= maxHeld; !full {
				r.held = append(r.held, page)
			}
		} else if full = len(r.queue) >= r.max; !full {
			r.queue = append(r.queue, retiredPage{page: page, ts: 0, kind: kind})
		}
		r.mu.Unlock()
		if full {
			r.dropped.Add(1)
			continue
		}
		queued[retiredKey{kind: kind, page: page}] = struct{}{}
		n++
	}
	return n, nil
}

// checkMapHeader checks that the latched SPACE_MAP page words w carry the
// header of group g. A page with allocated fields always has one (§6).
func checkMapHeader(w []uint64, k pagefile.FileKind, mapPage, g uint64) error {
	var hw [4]uint64
	for i := range hw {
		hw[i] = atomic.LoadUint64(&w[i])
	}
	if h := pagefile.HeaderFromWords(hw); h.Type != pagefile.PageTypeSpaceMap || h.Owner != g {
		return &pagefile.CorruptError{File: k, Page: mapPage, Reason: "space-map page has a wrong type or owner"}
	}
	return nil
}

var (
	_ btree.Reclaimer = (*PageReclaimer)(nil)
	_ undo.PurgeHook  = (*PageReclaimer)(nil)
)
