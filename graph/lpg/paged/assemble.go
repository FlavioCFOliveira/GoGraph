package paged

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// WALFileName is the base name of a paged store's write-ahead log inside its
// directory: the control file is WALFileName+".control" and the segments live
// in WALFileName+".d" (storage format §3.1).
const WALFileName = "wal"

// Errors of the assembly.
var (
	// ErrInvalidOptions reports an [Options] field out of range.
	ErrInvalidOptions = errors.New("paged: invalid options")
	// ErrClosed reports an operation on a store after Close began.
	ErrClosed = pagefile.ErrStoreClosed
	// ErrTransactionsRemain reports a Close whose ctx ended while a reader
	// or a write transaction was still registered (§15.8 step 2); the error
	// also wraps ctx's error. Close then releases the store anyway, and the
	// transactions left open fail on their next use.
	ErrTransactionsRemain = errors.New("paged: close while transactions remain")
	// ErrNotCommitted reports a directory without the WAL control file of a
	// paged store (version 4): a creation that never reached its commit
	// point (storage format §3.2, §3.3), or no paged store at all. Assemble
	// refuses it without writing anything.
	ErrNotCommitted = errors.New("paged: no committed paged store (WAL control file version 4 missing)")
)

// closeWaitPoll is the interval at which Close re-checks that every reader
// and writer has left (§15.8 step 2).
const closeWaitPoll = time.Millisecond

// DefaultCloseQuiesceWait bounds Close's wait for registered readers and
// writers when its ctx has no deadline: a transaction its owner never ends
// must not block Close forever (task 3488). Close then reports
// [ErrTransactionsRemain] and releases the store.
const DefaultCloseQuiesceWait = 30 * time.Second

// Components is one assembled paged store: every component of the paged
// engine, built over the store's data files and WAL and recovered by
// [Assemble]. Its fields are exported for the layers built over it (the
// store-backed graph, the store open, diagnostics); they must not be
// replaced.
//
// The fields are set by Assemble and never change. Every component is safe
// for concurrent use as its own package documents; [Components.Start] and
// [Components.Close] must not run concurrently with each other.
type Components struct {
	// Dir is the store directory; WALPath its WAL's base path.
	Dir     string
	WALPath string

	Budget *memtrack.Budget
	Files  *pagefile.DataFiles
	WAL    *wal.Writer

	Arena    *pagecache.Arena
	Frames   *pagecache.FrameTable
	Pages    *pagecache.PageTable
	Pager    *pagecache.Pager
	Evictor  *pagecache.Evictor
	Logger   *pagecache.PageLogger
	Prefetch *pagecache.Prefetcher

	// Allocs holds the page allocator of every file kind with a space map,
	// indexed by pagefile.FileKind; nil elsewhere.
	Allocs [7]*pagefile.Allocator

	backup backupSlot

	Status  *mvcc.CommitStatus
	Clock   *mvcc.Clock
	Horizon *mvcc.Horizon
	Waits   *mvcc.WaitTable
	ATT     *checkpoint.ATT

	Undo      *undo.Store
	Reclaimer *record.PageReclaimer
	Directory *btree.Directory
	Forest    *btree.Forest
	FreeIDs   *record.FreeIDs
	IDLog     *record.IDLog
	NodeIDs   *pagefile.IDAllocator
	RelIDs    *pagefile.IDAllocator

	Dyn       *record.DynStore
	Chains    *record.ChainStore
	Nodes     *record.NodeStore
	Rels      *record.RelStore
	Dense     *record.DenseStore
	RelWriter *record.RelWriter
	Vis       *record.Visibility
	Tokens    *record.TokenStore
	Schema    *record.SchemaStore
	UserKeys  *record.UserKeyStore
	Stats     *record.StatsStore
	// SynthKeys is the durable high-water of the synthetic node keys that
	// earlier versions of the Cypher engine minted (D585).
	SynthKeys *record.SynthKeyCounter

	Indexes     *index.Indexes
	Constraints *index.Constraints
	Counts      *count.Counts
	Kernel      *kernel.Kernel

	Rollback   *undo.RollbackPool
	Retention  *undo.Retention
	Purger     *undo.Purger
	Checkpoint *checkpoint.Paged

	// Exporter publishes the page cache's metrics; Publisher runs it, the
	// page logger's, the budget's and the write counters' publication on a
	// timer from Start to Close.
	Exporter  *pagecache.MetricsExporter
	Publisher *metrics.Publisher
	// Writes counts the store's write-transaction outcomes (commits, aborts,
	// conflicts); the [Graph] built over these components counts into it, and
	// Publisher exports it as the lpg.mvcc write-side gauges (D575).
	Writes *mvcc.WriteCounters

	// Recovery is the outcome of the recovery Assemble ran, nil for a store
	// whose log held no frame (nothing to recover).
	Recovery *recovery.PagedOutcome

	// commitHooks is Options.CommitHooks (test seam, D591).
	commitHooks *commithold.Hooks
	// countRead, when set, is called for each node that a transaction reads for its count
	// deltas or their check (countreads.go). Test seam, set before the first transaction.
	countRead func(id uint64)
	// admit is the write-admission gate of the graph built over these
	// components (admission.go, task 3522).
	admit *admission
	// quiesceWait overrides DefaultCloseQuiesceWait; set only by tests.
	quiesceWait time.Duration
	// onStart, set by tests only, runs in Start after each background service
	// has started, with the name of the service.
	onStart func(service string)
	// purgeActions is the record purger chain (index → user keys → dense →
	// slots → schema), kept between two assembly steps.
	purgeActions undo.RecordPurger
	// slotPurger is the record purger of that chain whose counters tests read.
	slotPurger *record.SlotPurger
	// schemaPurger releases the trees of dropped indexes after each pass of purge.
	schemaPurger *record.SchemaPurger
	// router routes rollbacks to the record stores; the rollback pool is
	// built with it before recovery, and its fields are set once the stores
	// exist, before [Components.Start].
	router *record.RollbackRouter
	// tempDir is the in-memory mode's directory, deleted by Close.
	tempDir string
	// tempLock is the lock that says tempDir is in use (memdir.go), nil without one;
	// Close releases it after it deleted tempDir.
	tempLock *os.File
	// walLog is the read view of [Options.WALFS]; nil reads the WAL from the
	// operating-system filesystem.
	walLog wal.LogFS
	// spill is the index builds' run store over the data filesystem; nil
	// when that filesystem lacks pagefile.DirFS (or the components were not
	// assembled): the builds then spill to the operating system (indexsort.go).
	spill *spillFS
	// populating lists the ids of the definitions [Components.Start] loaded
	// POPULATING — the definition of a CREATE INDEX or CREATE CONSTRAINT
	// that was never acknowledged (a crash, or a failure whose drop the
	// store refused) — in schema order, for
	// [Graph.DropUnacknowledgedSchema] to drop (rmp #3752). Set once by
	// Start, moved to the graph by New.
	populating []populatingDef
	// life is the lifetime context of the background goroutines; stop
	// cancels it at Close.
	life context.Context //nolint:containedctx // the goroutines' lifetime, cancelled by Close
	stop context.CancelFunc

	started atomic.Bool
	closing atomic.Bool
	// ended is closed once Close no longer waits for the open transactions: a wait
	// that only one of them could end stops then with [ErrClosed] (rmp #4010).
	ended     chan struct{}
	closeOnce sync.Once
	closeErr  error
	// built lists, in construction order, the release of every component
	// that needs one; Close and a failed Assemble run it backwards.
	built []func() error
}

// Assemble opens the committed paged store in dir (data files under
// dir/pages, WAL at dir/[WALFileName]), recovers it and returns its
// components unstarted: no background goroutine runs except the evictor's.
// A nil opts selects every default. The caller then calls
// [Components.Start], which loads the schema and starts the background
// services; on any error after Assemble it calls [Components.Close].
//
// The open protocol is that of storage format §15.7:
//
//  1. The WAL control file must exist at version 4 ([ErrNotCommitted]
//     otherwise; nothing is written). The WAL writer is opened refusing a log
//     that does not end cleanly (wal.Options.RefuseUncleanTail): such a store
//     is refused with an error wrapping wal.ErrUncleanTail before any segment
//     or page is written. Its buffer is charged to the memory budget (D17a).
//  2. The six data files are opened and every page 0 validated against the
//     control file's store id.
//  3. The page cache is built (evictor → pager → evictor start), then the
//     active-transaction table. A store whose log holds no frame also builds
//     its count store and its transaction tables (commit-status table, undo
//     store, rollback pool) over Options.Streams here; any other store builds
//     them inside recovery, after redo (no page of a data file is read before
//     redo).
//  4. When the log holds a frame, recovery runs
//     (store/recovery.RecoverPaged): redo from the checkpoint's P0, the
//     transaction tables built over max(Options.Streams, the undo streams
//     the losers and unpurged history occupy) with only Options.Streams
//     handed to new transactions (rmp #3740), the clock
//     and stream floors, the count store opened and the count deltas replayed, losers recorded ABORTING and queued to
//     the rollback pool, interrupted tree releases completed, the
//     statistics cleanup (record.StatsStore.Recover) and the RETIRED pages
//     queued. Any recovery error fails Assemble, and the components are
//     released without a checkpoint.
//  5. The id allocators are built from the high-waters of the meta pages as
//     recovery left them, then the record stores, the indexes, the kernel,
//     the purge chain and the background services.
//  6. When recovery ran, the end-of-recovery checkpoint (rmp #3751;
//     PostgreSQL's CHECKPOINT_END_OF_RECOVERY, xlog.c) runs unthrottled on
//     the caller's goroutine before the store accepts any work: the pages
//     redo dirtied are written back and fsynced and the control file's redo
//     position moves to the recovered end, so the next recovery replays only
//     the WAL appended after this open. It is skipped when the log ended
//     with the CHECKPOINT record recovery started from
//     (recovery.PagedOutcome.EndsAtCheckpoint): that tail is bounded by one
//     checkpoint and does not grow across reopens. A failure fails Open.
//     If it fails before wal.Writer.MarkCheckpoint, the previous redo
//     position stays in force. If it fails in or after MarkCheckpoint,
//     either position may be in force, and each has a complete checkpoint
//     behind it. Either way the store recovers from the WAL.
//
// A store whose log holds no frame (just created, nothing logged) runs no
// recovery: its data files are its whole state, and the system trees absent
// from them are created.
//
// Page reads at open are bounded by the WAL tail and metadata (D29): page 0
// and 1 of each file, the root-directory pages, the pages the tail touches
// and one space-map page per group.
func Assemble(ctx context.Context, dir string, opts *Options) (*Components, error) {
	o, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	c := &Components{Dir: dir, WALPath: filepath.Join(dir, WALFileName), commitHooks: o.CommitHooks, ended: make(chan struct{})}
	if err := c.assemble(ctx, &o); err != nil {
		if o.MemoryBudgetBytes > 0 && errors.Is(err, memtrack.ErrPoolExhausted) {
			err = fmt.Errorf("paged: the memory budget is too small to open the store: raise MemoryBudgetBytes (%d), of which the page cache takes %d and the WAL buffer %d: %w",
				o.MemoryBudgetBytes, o.PageCacheBytes, o.WALBufferBytes, err)
		}
		return nil, errors.Join(err, c.release())
	}
	return c, nil
}

// add records the release of a component just built.
func (c *Components) add(f func() error) { c.built = append(c.built, f) }

// release runs every recorded release backwards and returns their errors.
func (c *Components) release() error {
	var errs []error
	for i := len(c.built) - 1; i >= 0; i-- {
		errs = append(errs, c.built[i]())
	}
	c.built = nil
	return errors.Join(errs...)
}

// account returns a new metadata account of the store's budget.
func (c *Components) account(name string) (*memtrack.Account, error) {
	a, err := c.Budget.Account(name)
	if err != nil {
		return nil, fmt.Errorf("paged: memory account %s: %w", name, err)
	}
	return a, nil
}

// assemble is the body of [Assemble], in dependency order.
func (c *Components) assemble(ctx context.Context, o *Options) error {
	var err error
	if c.Budget, err = memtrack.NewBudget(o.MemoryBudgetBytes, o.PageCacheBytes); err != nil {
		return fmt.Errorf("paged: memory budget: %w", err)
	}
	ctl, lock, err := c.readControl(o)
	if err != nil {
		return err
	}
	defer lock.Unlock() // the WAL writer has taken it over once it is open

	// The data files are checked before the log is opened, which may truncate its tail:
	// an open that refuses the store writes nothing (format §15.7).
	fsys := o.FS
	if fsys == nil {
		osfs := pagefile.NewOSFS(nil)
		fsys = osfs
		if o.NoSync {
			fsys = noSyncDataFS{inner: osfs}
		}
	}
	if c.Files, err = pagefile.OpenAll(c.Dir, pagefile.OpenOptions{FS: fsys, IOMode: *o.IOMode, StoreID: ctl.StoreID, Weight: o.Weight, Codecs: o.Codecs}); err != nil {
		return fmt.Errorf("paged: open data files: %w", err)
	}
	c.add(c.Files.Close)
	copied := ""
	if !o.NoSync && !o.AssertNotCopied {
		copied = c.copyReason(&ctl)
	}
	if copied != "" {
		if err := c.checkNames(fsys); err != nil {
			return err
		}
	}
	bad, err := c.openWAL(ctx, o, &ctl, lock, copied)
	if err != nil {
		return err
	}
	if copied == "" { // a copy keeps its mark until its control file is published, at the end
		if err := c.Files.RemoveLeftover(); err != nil {
			return fmt.Errorf("paged: %w", err)
		}
	}
	c.spill = newSpillFS(fsys, c.Files.Dir())

	c.Clock = &mvcc.Clock{}
	c.Horizon = &mvcc.Horizon{}
	cache, err := NewCache(&CacheConfig{
		Files: c.Files, WAL: c.WAL, Budget: c.Budget, Account: "pagecache.metadata",
		PageCacheBytes: o.PageCacheBytes, EvictionReserve: o.EvictionReserve, WriteBackWorkers: o.WriteBackWorkers,
		Horizon: c.Horizon, Clock: c.Clock, Label: o.Label,
	})
	if err != nil {
		return err
	}
	c.add(func() error { return cache.Close(context.Background()) })
	c.Arena, c.Frames, c.Pages, c.Evictor, c.Pager, c.Logger = cache.Arena, cache.Frames, cache.Pages, cache.Evictor, cache.Pager, cache.Logger
	c.Allocs, c.Reclaimer, c.Directory, c.Forest, c.Dyn, c.Chains = cache.Allocs, cache.Reclaimer, cache.Directory, cache.Forest, cache.Dyn, cache.Chains

	if c.ATT, err = checkpoint.NewATT(0); err != nil {
		return fmt.Errorf("paged: active-transaction table: %w", err)
	}
	c.Waits = &mvcc.WaitTable{}
	// A log without any frame has nothing to redo: the data files are the
	// whole state (a just-created store), and absent system trees may be
	// created. Otherwise nothing is written before recovery has run, and
	// recovery builds the transaction tables once it knows the undo streams
	// the store still uses (rmp #3740).
	if c.WAL.InsertPos() == 0 {
		if _, err := c.openCounts(ctx, true); err != nil {
			return err
		}
		if err := c.assembleTx(o, o.Streams); err != nil {
			return err
		}
	} else if err := c.recover(ctx, o); err != nil {
		return err
	}
	// Redo had to rebuild every page that the copy had torn: the pager refuses the others.
	for _, b := range bad {
		var page [pagefile.PageSize / 8]uint64
		if err := c.Pager.ReadPage(ctx, b.Kind, b.Page, &page); err != nil {
			return fmt.Errorf("paged: %s was copied while the store was open, and the log does not repair it: %w", c.Dir, err)
		}
	}
	if copied != "" {
		if c.Recovery != nil {
			c.Recovery.CopyCheck = copied
		}
		if err := c.WAL.RenewLineage(); err != nil {
			return fmt.Errorf("paged: %w", err)
		}
	}
	if err := c.assembleRecords(ctx, o); err != nil {
		return err
	}
	if err := c.assembleServices(ctx, o); err != nil {
		return err
	}
	if err := c.endOfRecoveryCheckpoint(ctx, copied != ""); err != nil {
		return err
	}
	if copied != "" {
		if err := c.Files.RemoveLeftover(); err != nil {
			return fmt.Errorf("paged: %w", err)
		}
	}
	return nil
}

// endOfRecoveryCheckpoint runs step 6 of the open protocol ([Assemble]): one
// checkpoint after a recovery whose log did not end with the CHECKPOINT
// record it started from. The first open of a copy always runs it: it records the identity
// of the copy, so that the next open does not read every page again.
func (c *Components) endOfRecoveryCheckpoint(ctx context.Context, copied bool) error {
	if !copied && (c.Recovery == nil || c.Recovery.EndsAtCheckpoint) {
		return nil
	}
	if err := c.Checkpoint.RunOnce(ctx); err != nil {
		return fmt.Errorf("paged: end-of-recovery checkpoint of %s: %w", c.Dir, err)
	}
	return nil
}

// readControl takes the lock of the store, which only the operating system's files have,
// and reads and checks the control file.
func (c *Components) readControl(o *Options) (ctl wal.Control, lock *wal.DirLock, err error) {
	if o.WALFS == nil && !o.NoSync {
		// Looked at first, so that nothing is created where there is no store.
		if _, ok, err := wal.ReadControl(c.WALPath); err != nil {
			return ctl, nil, fmt.Errorf("paged: read WAL control file: %w", err)
		} else if !ok {
			return ctl, nil, fmt.Errorf("%w: %s", ErrNotCommitted, c.Dir)
		}
		if lock, err = wal.LockDir(c.WALPath); err != nil {
			return ctl, nil, fmt.Errorf("paged: open %s: %w", c.Dir, err)
		}
		defer func() {
			if err != nil {
				lock.Unlock()
			}
		}()
	}
	var ok bool
	if o.WALFS != nil {
		c.walLog = walLogFS{fsys: o.WALFS}
		ctl, ok, err = wal.ReadControlFS(c.walLog, c.WALPath)
	} else {
		ctl, ok, err = wal.ReadControl(c.WALPath)
	}
	switch {
	case err != nil:
		return ctl, lock, fmt.Errorf("paged: read WAL control file: %w", err)
	case !ok:
		return ctl, lock, fmt.Errorf("%w: %s", ErrNotCommitted, c.Dir)
	case ctl.Version != wal.ControlVersionPaged:
		return ctl, lock, fmt.Errorf("%w: %s holds a control file of version %d", ErrNotCommitted, c.Dir, ctl.Version)
	}
	return ctl, lock, nil
}

// openWAL charges the WAL buffer to the budget and opens the paged WAL writer of the
// store ctl describes, which takes lock over. It writes nothing before the data files, the
// log and, when copied says why the directory is a copy, every page have been checked. bad
// are the pages with a wrong checksum that redo must rebuild.
func (c *Components) openWAL(ctx context.Context, o *Options, ctl *wal.Control, lock *wal.DirLock, copied string) (bad []pagefile.PageRef, err error) {
	proved, by, err := c.Files.CheckStamps(ctl.Lineage, ctl.CheckpointSeq, ctl.CheckpointRedoPos)
	if err != nil {
		return nil, fmt.Errorf("paged: open %s: %w", c.Dir, err)
	}
	wacct, err := c.account("wal.buffer")
	if err != nil {
		return nil, err
	}
	// Charged to an in-memory graph too, which has no buffer: the budget that it needs stays as
	// it is documented (Options.MemoryBudgetBytes).
	bufBytes := o.WALBufferBytes
	if err := wacct.Reserve(bufBytes); err != nil {
		return nil, fmt.Errorf("paged: WAL buffer: %w", err)
	}
	c.add(func() error { wacct.Release(bufBytes); return nil })
	walOpts := wal.Options{
		FrameVersion: wal.PagedVersion, StoreID: ctl.StoreID, RefuseUncleanTail: true,
		BufferBytes: bufBytes, SyncLatency: o.SyncLatency, Lock: lock,
		Copied: copied != "",
		// A mark says that the creation, or the copy, may not have seen its control file
		// durable. That of a copy made by hand is a new file already, except where files
		// have no identity and every open sees a copy.
		RenewControl: (copied == "" || copied == wal.CopyNoIdentity) && c.Files.Unfinished(),
		DurableHint:  int64(proved), DurableHintBy: "the checkpoint stamp of " + by.String(),
		BeforeWrite: func(end int64) error {
			if copied == "" {
				return c.syncMovedNames(c.Files.FS())
			}
			metrics.IncCounter("store.open.copy_check", 1)
			var err error
			bad, err = c.Files.ScanCopy(ctx, uint64(end), func(n uint64) { metrics.IncCounter("store.open.copy_check.pages", n) })
			if err != nil {
				return err
			}
			if err := c.secureCopy(ctx, c.Files.FS(), copied, end); err != nil {
				return err
			}
			return c.syncLink(c.Files.FS())
		},
	}
	switch {
	case o.WALFS != nil:
		c.WAL, err = wal.OpenFSCtx(ctx, o.WALFS, c.WALPath, walOpts)
	case o.NoSync:
		c.WAL, err = wal.OpenFSCtx(ctx, noSyncWALFS{drops: o.inMemory}, c.WALPath, walOpts)
	default:
		c.WAL, err = wal.OpenCtx(ctx, c.WALPath, walOpts)
	}
	if err != nil {
		return nil, fmt.Errorf("paged: open WAL: %w", err)
	}
	c.add(func() error {
		if err := c.WAL.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			return err
		}
		return nil
	})
	return bad, nil
}

// copyReason says why the directory is a copy of the store that wrote it, or "".
func (c *Components) copyReason(ctl *wal.Control) string {
	fsys := c.walLog
	if fsys == nil {
		fsys = osControlFS{}
	}
	return wal.CopyReason(fsys, c.WALPath, ctl)
}

// assembleTx builds the transaction tables over streams undo streams (at
// least o.Streams): the commit-status table, which hands only o.Streams of
// them to new transactions, the undo store and the rollback pool (its
// goroutines labelled store=o.Label), whose router is filled once the record
// stores exist. A store reopened with fewer streams than its losers and
// unpurged history occupy covers those streams too (rmp #3740).
func (c *Components) assembleTx(o *Options, streams int) error {
	acct, err := c.account("mvcc.commit_status")
	if err != nil {
		return err
	}
	if c.Status, err = mvcc.NewCommitStatus(mvcc.CommitStatusConfig{Streams: max(streams, o.Streams), Serve: o.Streams, Account: acct}); err != nil {
		return fmt.Errorf("paged: commit-status table: %w", err)
	}
	c.add(func() error { c.Status.Close(); return nil })
	c.admit = newAdmission(admissionLimit(c.Status.Serving(), budgetShared(c.Budget)))
	c.admit.ended = c.ended
	uacct, err := c.account("undo.streams")
	if err != nil {
		return err
	}
	if c.Undo, err = undo.New(&undo.Config{
		Arena: c.Arena, Frames: c.Frames, Pager: c.Pager, Logger: c.Logger, WAL: c.WAL,
		Alloc: c.Allocs[pagefile.FileKindUndo], Acct: uacct, Streams: c.Status.Streams(), ATT: c.activeTxs(),
		MaxTxUndoBytes: o.MaxTxUndoBytes, UndoSpaceLimit: o.UndoSpaceLimit,
	}); err != nil {
		return fmt.Errorf("paged: undo store: %w", err)
	}
	c.add(func() error { c.Undo.Close(); return nil })
	c.router = &record.RollbackRouter{}
	var restorer undo.Restorer = c.router
	if h := c.commitHooks; h != nil && h.BeforeUndo != nil {
		restorer = hookedRestorer{restorer, h.BeforeUndo}
	}
	if c.Rollback, err = undo.NewRollbackPool(&undo.RollbackConfig{Store: c.Undo, Status: c.Status, Clock: c.Clock, Restorer: restorer, Label: o.Label}); err != nil {
		return fmt.Errorf("paged: rollback pool: %w", err)
	}
	c.add(func() error { c.Rollback.Close(); return nil })
	return nil
}

// openCounts opens the COUNTS tree and builds c.Counts over it. A fresh store
// (no WAL frame) creates the tree when absent; a committed store only opens
// it, never creates it: every committed store holds its system trees in its
// data files (the creation of a store writes and checkpoints them before its
// commit point), so its absence is corruption. For a committed store it runs
// after redo, as recovery's [recovery.PagedConfig.OpenCounts].
func (c *Components) openCounts(ctx context.Context, fresh bool) (*count.Counts, error) {
	var (
		countsTree *btree.Tree
		err        error
	)
	if fresh {
		countsTree, err = openSystemTree(ctx, c.Directory, btree.TreeCounts)
	} else if countsTree, err = c.Directory.Open(ctx, btree.TreeCounts); errors.Is(err, btree.ErrTreeNotFound) {
		err = fmt.Errorf("%w: committed store without its COUNTS tree: %w", pagefile.ErrCorrupt, err)
	}
	if err != nil {
		return nil, fmt.Errorf("paged: counts tree: %w", err)
	}
	cacct, err := c.account("count.deltas")
	if err != nil {
		return nil, err
	}
	if c.Counts, err = count.NewCounts(count.CountsConfig{Tree: countsTree, Logger: c.Logger, WAL: c.WAL, Clock: c.Clock, Horizon: c.Horizon, Account: cacct}); err != nil {
		return nil, fmt.Errorf("paged: count store: %w", err)
	}
	return c.Counts, nil
}

// recover runs the paged recovery (format §15.7 steps 3–7a) over the cache,
// with the statistics cleanup between the completion of the tree releases
// and the queueing of the RETIRED pages. Its outcome must be clean: the WAL
// writer already refused a log that does not end cleanly, so an unclean
// outcome here is reported the same way.
func (c *Components) recover(ctx context.Context, o *Options) error {
	racct, err := c.account("recovery")
	if err != nil {
		return err
	}
	out, err := recovery.RecoverPaged(ctx, &recovery.PagedConfig{
		WALPath: c.WALPath, LogFS: c.walLog, Pager: c.Pager, Frames: c.Frames, Arena: c.Arena,
		Clock: c.Clock, ATT: c.activeTxs(),
		TxTables: func(_ context.Context, streams int) (*mvcc.CommitStatus, *undo.RollbackPool, error) {
			if err := c.assembleTx(o, streams); err != nil {
				return nil, nil, err
			}
			return c.Status, c.Rollback, nil
		},
		OpenCounts: func(ctx context.Context) (*count.Counts, error) { return c.openCounts(ctx, false) },
		Directory:  c.Directory, Reclaimer: c.Reclaimer, Acct: racct,
		BeforeReclaim: c.recoverStats, Allocators: c.Allocs[:],
	})
	if err != nil {
		return fmt.Errorf("paged: recover %s: %w", c.Dir, err)
	}
	if !out.IsClean() {
		return fmt.Errorf("paged: recover %s: %w", c.Dir, &wal.UncleanTailError{Err: out.TailErr})
	}
	if out.TailErr == nil {
		// The WAL writer opened first and truncated a benign torn final
		// frame, so the scan found a clean end: the outcome reports the
		// discarded tail, as PagedOutcome.TailErr documents.
		out.TailErr = c.WAL.DiscardedTail()
	}
	if out.DiscardedTail = c.WAL.Discarded(); out.DiscardedTail != nil {
		metrics.IncCounterContext(ctx, "store.recovery.paged.tail_discarded", 1)
	}
	c.Recovery = out
	return nil
}

// recoverStats builds the statistics store over the redone pages and retires
// the generations a crash left behind (record.StatsStore.Recover).
func (c *Components) recoverStats(ctx context.Context) error {
	if err := c.buildStats(ctx); err != nil {
		return err
	}
	if err := c.Stats.Recover(ctx); err != nil {
		return fmt.Errorf("paged: statistics cleanup: %w", err)
	}
	return nil
}

// buildStats builds the statistics store unless recovery already did.
func (c *Components) buildStats(ctx context.Context) error {
	if c.Stats != nil {
		return nil
	}
	var err error
	if c.Stats, err = record.NewStatsStore(ctx, &record.StatsStoreConfig{
		Dir: c.Directory, Chains: c.Chains, Pager: c.Pager, Frames: c.Frames, Arena: c.Arena,
		Logger: c.Logger, WAL: c.WAL, Reclaimer: c.Reclaimer, Horizon: c.Horizon, Clock: c.Clock,
	}); err != nil {
		return fmt.Errorf("paged: statistics store: %w", err)
	}
	return nil
}

// assembleRecords builds the id allocators, the record stores, the indexes
// and the kernel over the recovered pages.
func (c *Components) assembleRecords(ctx context.Context, o *Options) error {
	if err := c.assembleIDs(ctx, o); err != nil {
		return err
	}
	weight := c.Files.Weight()
	var err error
	if c.Nodes, err = record.NewNodeStore(record.NodeStoreConfig{Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, WAL: c.WAL, Dyn: c.Dyn, EntryBytes: record.EntryBytesFor(weight)}); err != nil {
		return fmt.Errorf("paged: node store: %w", err)
	}
	if c.Rels, err = record.NewRelStore(record.RelStoreConfig{Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, WAL: c.WAL, Dyn: c.Dyn, Weight: weight}); err != nil {
		return fmt.Errorf("paged: relationship store: %w", err)
	}
	if c.Dense, err = record.NewDenseStore(record.DenseStoreConfig{Forest: c.Forest, Nodes: c.Nodes, Undo: c.Undo, Status: c.Status, WAL: c.WAL}); err != nil {
		return fmt.Errorf("paged: dense store: %w", err)
	}
	if c.RelWriter, err = record.NewRelWriter(c.Rels, c.Dense); err != nil {
		return fmt.Errorf("paged: relationship writer: %w", err)
	}
	if c.Vis, err = record.NewVisibility(record.VisibilityConfig{Status: c.Status, Undo: c.Undo, Horizon: c.Horizon, Nodes: c.Nodes, Rels: c.Rels, Dense: c.Dense, Chains: c.Chains}); err != nil {
		return fmt.Errorf("paged: visibility: %w", err)
	}
	tacct, err := c.account("record.tokens")
	if err != nil {
		return err
	}
	if c.Tokens, err = record.NewTokenStore(ctx, record.TokenStoreConfig{
		Dir: c.Directory, Chains: c.Chains, Pager: c.Pager, Frames: c.Frames, Arena: c.Arena,
		Logger: c.Logger, WAL: c.WAL, Acct: tacct, WeightCopy: weight.Copy,
	}); err != nil {
		return fmt.Errorf("paged: token store: %w", err)
	}
	c.add(func() error { c.Tokens.Close(); return nil })
	if c.Schema, err = record.NewSchemaStore(ctx, record.SchemaStoreConfig{
		Dir: c.Directory, Chains: c.Chains, Undo: c.Undo, Status: c.Status,
		Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, WAL: c.WAL,
	}); err != nil {
		return fmt.Errorf("paged: schema store: %w", err)
	}
	if c.SynthKeys, err = record.NewSynthKeyCounter(ctx, record.SynthKeyCounterConfig{
		Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, WAL: c.WAL,
	}); err != nil {
		return fmt.Errorf("paged: synthetic-key counter: %w", err)
	}
	// The kernel hands it to its scans, which hint only once it is started (rmp #4227).
	if c.Prefetch, err = pagecache.NewPrefetcher(&pagecache.PrefetcherConfig{Pager: c.Pager, Workers: o.PrefetchWorkers, QueueLen: o.PrefetchQueueLen, Label: o.Label}); err != nil {
		return fmt.Errorf("paged: prefetcher: %w", err)
	}
	c.add(func() error { c.Prefetch.Close(); return nil })
	return c.assembleIndexes(ctx)
}

// assembleIDs builds the free-id trees, the id log and the dense id
// allocators, restoring each high-water from its file's meta page as
// recovery left it (format §5.4, §15.7).
func (c *Components) assembleIDs(ctx context.Context, o *Options) error {
	freeNodes, err := openSystemTree(ctx, c.Directory, btree.TreeFreeNodeIDs)
	if err != nil {
		return fmt.Errorf("paged: free node-id tree: %w", err)
	}
	freeRels, err := openSystemTree(ctx, c.Directory, btree.TreeFreeRelIDs)
	if err != nil {
		return fmt.Errorf("paged: free relationship-id tree: %w", err)
	}
	if c.FreeIDs, err = record.NewFreeIDs(record.FreeIDsConfig{Nodes: freeNodes, Rels: freeRels, Logger: c.Logger, WAL: c.WAL}); err != nil {
		return fmt.Errorf("paged: free ids: %w", err)
	}
	if c.IDLog, err = record.NewIDLog(record.IDLogConfig{Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, WAL: c.WAL, Free: c.FreeIDs}); err != nil {
		return fmt.Errorf("paged: id log: %w", err)
	}
	for _, kind := range [2]pagefile.IDKind{pagefile.IDNode, pagefile.IDRel} {
		hw, err := c.metaSlot(ctx, kind.FileKind(), pagefile.MetaSlotIDHighWater)
		if err != nil {
			return err
		}
		a, err := pagefile.NewIDAllocator(pagefile.IDAllocatorConfig{Kind: kind, Log: c.IDLog, HighWater: hw, Streams: o.Streams})
		if err != nil {
			return fmt.Errorf("paged: %s id allocator: %w", kind, err)
		}
		if kind == pagefile.IDNode {
			c.NodeIDs = a
		} else {
			c.RelIDs = a
		}
	}
	return nil
}

// metaSlot reads one slot of data file k's meta page through the page cache.
func (c *Components) metaSlot(ctx context.Context, k pagefile.FileKind, slot int) (uint64, error) {
	word, ok := pagefile.MetaSlotWord(slot)
	if !ok {
		return 0, fmt.Errorf("paged: meta slot %d out of range", slot)
	}
	var page [pagefile.PageSize / 8]uint64
	if err := c.Pager.ReadPage(ctx, k, pagefile.MetaPageNo, &page); err != nil {
		return 0, fmt.Errorf("paged: read %s meta page: %w", k, err)
	}
	return page[word], nil
}

// assembleIndexes builds the purge chain, the user-key store, the indexes,
// constraints, statistics and the kernel, and completes the rollback router.
func (c *Components) assembleIndexes(ctx context.Context) error {
	relTarget, err := c.Rels.PurgeTarget(c.Chains, c.Dense)
	if err != nil {
		return fmt.Errorf("paged: relationship purge target: %w", err)
	}
	schemaPurger, err := record.NewSchemaPurger(c.Schema, c.Directory, c.Status, nil)
	if err != nil {
		return fmt.Errorf("paged: schema purger: %w", err)
	}
	slots, err := record.NewSlotPurger(record.SlotPurgerConfig{Nodes: c.Nodes, Chains: c.Chains, Free: c.FreeIDs, Undo: c.Undo, Rels: relTarget, Next: schemaPurger, Status: c.Status, Reclaim: c.Reclaimer})
	if err != nil {
		return fmt.Errorf("paged: slot purger: %w", err)
	}
	c.slotPurger, c.schemaPurger = slots, schemaPurger
	densePurger, err := record.NewDensePurger(c.Dense, slots)
	if err != nil {
		return fmt.Errorf("paged: dense purger: %w", err)
	}
	if c.UserKeys, err = record.NewUserKeyStore(ctx, &record.UserKeyStoreConfig{
		Dir: c.Directory, Chains: c.Chains, Visibility: c.Vis, IDs: c.NodeIDs, Nodes: c.Nodes,
		PropsAlloc: c.Allocs[pagefile.FileKindProps], Pager: c.Pager, Frames: c.Frames,
		Arena: c.Arena, Logger: c.Logger, WAL: c.WAL, Next: densePurger,
	}); err != nil {
		return fmt.Errorf("paged: user-key store: %w", err)
	}
	if c.Indexes, err = index.New(ctx, index.Config{
		Dir: c.Directory, Logger: c.Logger, WAL: c.WAL, Undo: c.Undo, Vis: c.Vis,
		Status: c.Status, Clock: c.Clock, Horizon: c.Horizon,
		Nodes: c.Nodes, Rels: c.Rels, Chains: c.Chains,
	}); err != nil {
		return fmt.Errorf("paged: indexes: %w", err)
	}
	if c.Constraints, err = index.NewConstraints(index.ConstraintsConfig{Indexes: c.Indexes, Status: c.Status}); err != nil {
		return fmt.Errorf("paged: constraints: %w", err)
	}
	if err := c.buildStats(ctx); err != nil {
		return err
	}
	if c.Kernel, err = kernel.New(&kernel.Config{
		Vis: c.Vis, Nodes: c.Nodes, Rels: c.Rels, Dense: c.Dense, Chains: c.Chains,
		NodeIDs: c.NodeIDs, RelIDs: c.RelIDs, FreeIDs: c.FreeIDs, Indexes: c.Indexes, Counts: c.Counts,
		Pager: c.Pager, Evictor: c.Evictor, Prefetcher: c.Prefetch,
	}); err != nil {
		return fmt.Errorf("paged: kernel: %w", err)
	}
	purge, err := index.NewPurger(c.Indexes, c.UserKeys)
	if err != nil {
		return fmt.Errorf("paged: index purger: %w", err)
	}
	// The rollback pool was built before recovery with this router; it runs
	// no rollback before Start, which follows this assignment.
	*c.router = record.RollbackRouter{
		Nodes: c.Nodes, Rels: c.Rels, Dense: c.Dense, Schema: c.Schema,
		UserKeys: c.UserKeys, Chains: c.Chains, Index: c.Indexes, Undone: c.Indexes,
	}
	c.purgeActions = purge
	return nil
}

// assembleServices builds the background services: retention, purge,
// checkpointer and the metrics publisher. None is started. The
// checkpointer becomes the WAL's truncation hook (wal.Writer.Truncate writes
// a CHECKPOINT record through it).
func (c *Components) assembleServices(_ context.Context, o *Options) error {
	var err error
	if c.Retention, err = undo.NewRetention(&undo.RetentionConfig{Store: c.Undo, Horizon: c.Horizon, Clock: c.Clock, Bytes: o.UndoRetentionBytes}); err != nil {
		return fmt.Errorf("paged: undo retention: %w", err)
	}
	if c.Checkpoint, err = checkpoint.NewPaged(&checkpoint.PagedConfig{
		WAL: c.WAL, Pager: c.Pager, Frames: c.Frames, Status: c.Status, Clock: c.Clock,
		ATT: c.ATT, Counts: countFolder{c.Counts}, MaxAge: o.CheckpointInterval, WALBytes: o.CheckpointWALBytes,
		RateBytesPerSec: o.CheckpointRateBytesPerSec, Label: o.Label, Stamp: c.Files.WriteStamp,
	}); err != nil {
		return fmt.Errorf("paged: checkpointer: %w", err)
	}
	c.add(func() error { c.Checkpoint.Stop(); return nil })
	if err := c.WAL.SetCheckpointHook(func() error { return c.Checkpoint.RunOnce(context.Background()) }); err != nil {
		return fmt.Errorf("paged: WAL checkpoint hook: %w", err)
	}
	c.add(func() error { return c.WAL.SetCheckpointHook(nil) })
	if err := c.finishPurge(o); err != nil {
		return err
	}
	return c.assembleMetrics(o)
}

// assembleMetrics builds the page cache's metrics exporter and the publisher
// that runs it with the page logger's and the budget's publications.
func (c *Components) assembleMetrics(o *Options) error {
	var err error
	if c.Exporter, err = pagecache.NewMetricsExporter(c.Pager, c.Evictor, c.Prefetch); err != nil {
		return fmt.Errorf("paged: page-cache metrics: %w", err)
	}
	c.Writes = new(mvcc.WriteCounters)
	exp, logger, budget, writes, admit, wlog := c.Exporter, c.Logger, c.Budget, c.Writes, c.admit, c.WAL
	if c.Publisher, err = metrics.NewPublisher(&metrics.PublisherConfig{
		Sources: []func(){
			func() { exp.Publish() },
			func() { logger.Publish() },
			c.publishUndoGauges,
			wlog.PublishAppendCounters, // the WAL append path's counters (D658)
			budget.Publish,
			func() {
				w := writes.Load()
				publishWriteCounts(&w)
			},
			admit.publish,
		},
		Label: o.Label,
	}); err != nil {
		return fmt.Errorf("paged: metrics publisher: %w", err)
	}
	c.add(func() error { c.Publisher.Close(); return nil })
	return nil
}

// finishPurge builds the purger over the record purger chain, with the id
// allocators and the page reclaimer as its hooks, and o's pass bounds.
func (c *Components) finishPurge(o *Options) error {
	ring, err := pagecache.NewRing(&pagecache.RingConfig{Pager: c.Pager, Evictor: c.Evictor, Strategy: pagecache.Vacuum})
	if err != nil {
		return fmt.Errorf("paged: purge ring: %w", err)
	}
	pacct, err := c.account("undo.purge")
	if err != nil {
		ring.Close()
		return err
	}
	if c.Purger, err = undo.NewPurger(&undo.PurgeConfig{
		Store: c.Undo, Status: c.Status, Horizon: c.Horizon, Clock: c.Clock, Ring: ring,
		Actions:   c.purgeActions,
		Hooks:     []undo.PurgeHook{undo.IDReleaseHook{Nodes: c.NodeIDs, Rels: c.RelIDs}, c.Reclaimer},
		AfterPass: c.schemaPurger.AfterPass,
		Retention: c.Retention, Acct: pacct, MaxTxs: o.PurgeMaxTxs, MaxRecords: o.PurgeMaxRecords,
		Label: o.Label,
	}); err != nil {
		ring.Close() // the purger owns the ring only once it is built
		return fmt.Errorf("paged: purger: %w", err)
	}
	c.add(func() error { c.Purger.Close(); return nil })
	return nil
}

// CacheConfig configures [NewCache]. It is a plain value; NewCache does not
// retain it.
type CacheConfig struct {
	// Files are the store's open data files; WAL its paged WAL writer.
	Files *pagefile.DataFiles
	WAL   *wal.Writer
	// Budget is the store's memory budget; Account names the metadata
	// account the frame table, page table, evictor and pager are charged to.
	Budget  *memtrack.Budget
	Account string
	// PageCacheBytes is the arena size, rounded down to whole frames.
	PageCacheBytes int64
	// EvictionReserve is the evictor's free-frame reserve; 0 selects the
	// page cache's default.
	EvictionReserve int
	// WriteBackWorkers is the evictor's write-back goroutine count; 0
	// selects pagecache.DefaultWriteBackWorkers.
	WriteBackWorkers int
	// Horizon and Clock are the store's reader horizon and MVCC clock, which
	// the page reclaimer stamps retired pages with.
	Horizon *mvcc.Horizon
	Clock   *mvcc.Clock
	// Label names the store in the pprof labels of the evictor's, the
	// write-back workers' and the page reclaimer's goroutines ("store");
	// empty selects "paged".
	Label string
}

// Cache is the page cache of a paged store and the page-level services built
// directly over it: the arena, frame and page tables, the evictor and the
// pager (wired NewEvictor → NewPager → Evictor.Start, format §15.8), the page
// logger, the page allocator of every file with a space map, the page
// reclaimer, the root directory and dense forest of the B+trees, and the
// chain store. It is the one assembly of these components, shared by
// [Assemble] and the bulk builder (store/bulk), whose page writes go through
// the same cache.
//
// Every component is safe for concurrent use as its own package documents.
// The evictor's goroutines run from NewCache to [Cache.Close]; the page
// reclaimer's worker is started by the owner ([record.PageReclaimer.Start]).
type Cache struct {
	Arena     *pagecache.Arena
	Frames    *pagecache.FrameTable
	Pages     *pagecache.PageTable
	Evictor   *pagecache.Evictor
	Pager     *pagecache.Pager
	Logger    *pagecache.PageLogger
	Allocs    [7]*pagefile.Allocator
	Reclaimer *record.PageReclaimer
	Directory *btree.Directory
	Forest    *btree.Forest
	Dyn       *record.DynStore
	Chains    *record.ChainStore

	closeOnce sync.Once
	closeErr  error
}

// NewCache builds the page cache over cfg's data files and WAL. On failure
// every component built so far is released.
func NewCache(cfg *CacheConfig) (*Cache, error) {
	if cfg == nil || cfg.Files == nil || cfg.WAL == nil || cfg.Budget == nil || cfg.Horizon == nil || cfg.Clock == nil {
		return nil, fmt.Errorf("%w: page cache needs data files, WAL, budget, horizon and clock", ErrInvalidOptions)
	}
	c := &Cache{}
	if err := c.build(cfg); err != nil {
		return nil, errors.Join(err, c.Close(context.Background()))
	}
	return c, nil
}

// build is the body of [NewCache].
func (c *Cache) build(cfg *CacheConfig) error {
	var err error
	if c.Arena, err = pagecache.NewArena(cfg.PageCacheBytes, pagefile.PageSize); err != nil {
		return fmt.Errorf("paged: page-cache arena: %w", err)
	}
	acct, err := cfg.Budget.Account(cfg.Account)
	if err != nil {
		return fmt.Errorf("paged: memory account %s: %w", cfg.Account, err)
	}
	if c.Frames, err = pagecache.NewFrameTable(c.Arena.NumFrames(), acct); err != nil {
		return fmt.Errorf("paged: frame table: %w", err)
	}
	if c.Pages, err = pagecache.NewPageTable(len(c.Allocs), acct); err != nil {
		return fmt.Errorf("paged: page table: %w", err)
	}
	if c.Evictor, err = pagecache.NewEvictor(&pagecache.EvictorConfig{Frames: c.Frames, Pages: c.Pages, Reserve: cfg.EvictionReserve, WriteBackWorkers: cfg.WriteBackWorkers, Acct: acct, Label: cfg.Label}); err != nil {
		return fmt.Errorf("paged: evictor: %w", err)
	}
	kinds := pagefile.FileKinds()
	files := make(map[pagefile.FileKind]pagefile.File, len(kinds))
	for _, k := range kinds {
		files[k] = cfg.Files.File(k)
	}
	if c.Pager, err = pagecache.NewPager(&pagecache.PagerConfig{
		Arena: c.Arena, Frames: c.Frames, Pages: c.Pages, Files: files,
		Source: c.Evictor, WAL: cfg.WAL, Acct: acct, StoreID: cfg.WAL.StoreID(),
	}); err != nil {
		return fmt.Errorf("paged: pager: %w", err)
	}
	if err := c.Evictor.Start(c.Pager); err != nil {
		return fmt.Errorf("paged: start evictor: %w", err)
	}
	if c.Logger, err = pagecache.NewPageLogger(c.Arena, c.Frames, cfg.WAL); err != nil {
		return fmt.Errorf("paged: page logger: %w", err)
	}
	c.Logger.StopPagerOnPanic(c.Pager) // D658: no unlogged change is ever written back
	inits, err := record.NewPageInit(record.PageInitConfig{Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, WAL: cfg.WAL})
	if err != nil {
		return fmt.Errorf("paged: page initialiser: %w", err)
	}
	for _, k := range kinds {
		if !k.HasSpaceMap() {
			continue
		}
		a, aerr := pagefile.NewAllocator(pagefile.AllocatorConfig{
			Kind: k, File: cfg.Files.File(k), Pages: c.Pager,
			InitGroup: func(ctx context.Context, g uint64) error { return inits.InitGroup(ctx, k, g) },
		})
		if aerr != nil {
			return fmt.Errorf("paged: %s allocator: %w", k, aerr)
		}
		c.Allocs[k] = a
	}
	if c.Reclaimer, err = record.NewPageReclaimer(&record.PageReclaimerConfig{
		Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, WAL: cfg.WAL,
		Allocators: []*pagefile.Allocator{c.Allocs[pagefile.FileKindIndex], c.Allocs[pagefile.FileKindDense], c.Allocs[pagefile.FileKindProps]},
		Horizon:    cfg.Horizon, Clock: cfg.Clock, Label: cfg.Label,
	}); err != nil {
		return fmt.Errorf("paged: page reclaimer: %w", err)
	}
	bt := btree.Config{Pager: c.Pager, Arena: c.Arena, Frames: c.Frames, Logger: c.Logger, WAL: cfg.WAL, Reclaim: c.Reclaimer}
	bt.Alloc = c.Allocs[pagefile.FileKindIndex]
	if c.Directory, err = btree.NewDirectory(bt); err != nil {
		return fmt.Errorf("paged: root directory: %w", err)
	}
	bt.Alloc = c.Allocs[pagefile.FileKindDense]
	if c.Forest, err = btree.NewForest(bt, btree.DenseDescriptor(cfg.Files.Weight().Copy)); err != nil {
		return fmt.Errorf("paged: dense forest: %w", err)
	}
	if c.Dyn, err = record.NewDynStore(record.DynStoreConfig{Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, Alloc: c.Allocs[pagefile.FileKindProps]}); err != nil {
		return fmt.Errorf("paged: dynamic store: %w", err)
	}
	if c.Chains, err = record.NewChainStore(record.ChainStoreConfig{
		Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger,
		Alloc: c.Allocs[pagefile.FileKindProps], WAL: cfg.WAL,
		// Stores pack chain remainders into dynamic runs (task 3524, D629).
		Dyn: c.Dyn, Pack: true,
	}); err != nil {
		return fmt.Errorf("paged: chain store: %w", err)
	}
	return nil
}

// Close stops the page reclaimer (its final pass may free queued pages
// through the WAL, which must still be open), then the evictor, and releases
// the pager, the page and frame tables and the arena, in that order: the
// evictor stops before the pager's I/O buffers are released and before the
// caller closes the WAL (format §15.8). It writes back no page: a caller that
// needs the cache durable runs a checkpoint first. Close is idempotent; ctx
// bounds the reclaimer's final pass.
func (c *Cache) Close(ctx context.Context) error {
	c.closeOnce.Do(func() {
		var errs []error
		if c.Reclaimer != nil {
			errs = append(errs, c.Reclaimer.Close(ctx))
		}
		if c.Evictor != nil {
			c.Evictor.Close()
		}
		if c.Pager != nil {
			errs = append(errs, c.Pager.Close())
		}
		if c.Pages != nil {
			c.Pages.Close()
		}
		if c.Frames != nil {
			c.Frames.Close()
		}
		switch {
		case c.Arena == nil:
		case c.Frames == nil: // the cache was not built to its end
			errs = append(errs, c.Arena.Close())
		default:
			// A reader or a writer that did not end in time may still run.
			errs = append(errs, c.Arena.Retire(c.Frames))
		}
		c.closeErr = errors.Join(errs...)
	})
	return c.closeErr
}

// Start loads the schema registries — every committed constraint
// (index.Constraints.Load) and every committed property index
// (index.Indexes.Register) — and starts the background services: page
// reclaimer, purge, rollback pool (which then rolls back the losers recovery
// queued; it may link undo pages, which purge must have counted before),
// prefetcher (after the evictor, which runs since Assemble),
// checkpointer and metrics publisher. It runs once, after the recovery
// [Assemble] ran (format §15.7) and before the first transaction; ctx bounds
// the schema reads only, the goroutines live until [Components.Close]. When
// the schema load fails nothing has started, and Close then releases the
// components without a final checkpoint, as after a failed Assemble.
func (c *Components) Start(ctx context.Context) error {
	if c.closing.Load() {
		return ErrClosed
	}
	if !c.started.CompareAndSwap(false, true) {
		return nil
	}
	if err := c.loadSchema(ctx); err != nil {
		// Nothing has started: Close releases the components as after a
		// failed Assemble (no final checkpoint, no page write-back) instead
		// of running the shutdown of a started engine, whose stop function
		// does not exist yet (task 3480: a nil dereference in Close).
		c.started.Store(false)
		return err
	}
	c.life, c.stop = context.WithCancel(context.WithoutCancel(ctx))
	steps := []struct {
		name  string
		start func(context.Context) error
	}{
		{"page reclaimer", c.Reclaimer.Start},
		// Purge reads the undo streams and counts their pages before its Start
		// returns. The rollback of a loser may link an undo page (rmp #3972), so
		// the pool starts after that.
		{"purge", c.Purger.Start},
		{"rollback pool", c.Rollback.Start},
		{"prefetcher", c.Prefetch.Start},
		{"checkpointer", c.Checkpoint.Start},
	}
	for _, s := range steps {
		if err := s.start(c.life); err != nil {
			return fmt.Errorf("paged: start %s: %w", s.name, err)
		}
		if c.onStart != nil {
			c.onStart(s.name)
		}
	}
	if err := c.Publisher.Start(); err != nil {
		return fmt.Errorf("paged: start metrics publisher: %w", err)
	}
	return nil
}

// loadSchema registers the committed constraints and property indexes. A
// POPULATING property index — the definition of a CREATE never acknowledged
// — and the backing index of a POPULATING UNIQUE constraint are registered
// populating (index.Indexes.RegisterPopulating): writers maintain them,
// readers do not seek them, until [Graph.DropUnacknowledgedSchema] drops
// them before the open returns (resume.go, rmp #3752). The backing indexes are
// registered before [index.Constraints.Load], whose Register then returns
// them unchanged. A FAILED definition registers nothing.
func (c *Components) loadSchema(ctx context.Context) error {
	for def, err := range c.Schema.All(ctx) {
		if err != nil {
			return fmt.Errorf("paged: read schema: %w", err)
		}
		switch def.State {
		case record.SchemaFailed:
			continue
		case record.SchemaPopulating:
			if def.Kind == record.SchemaConstraint || (def.Kind == record.SchemaIndex && needsTree(&def)) {
				c.populating = append(c.populating, populatingDef{id: def.ID})
			}
			if !needsTree(&def) {
				continue
			}
			pd, ok := treeDefOf(&def)
			if !ok {
				continue
			}
			if _, err := c.Indexes.RegisterPopulating(ctx, pd); err != nil {
				return fmt.Errorf("paged: register populating index of %q: %w", def.Name, err)
			}
		default:
			if err := registerIndex(ctx, c.Indexes, def); err != nil {
				return err
			}
		}
	}
	if err := c.Constraints.Load(ctx, c.Schema); err != nil {
		return fmt.Errorf("paged: load constraints: %w", err)
	}
	return nil
}

// hookedRestorer is a [undo.Restorer] with the test seam [commithold.Hooks.BeforeUndo].
type hookedRestorer struct {
	undo.Restorer
	before func(*undo.Record) error
}

func (r hookedRestorer) Restore(ctx context.Context, rec *undo.Record, lg *undo.CLRLogger) error {
	if err := r.before(rec); err != nil {
		return err
	}
	return r.Restorer.Restore(ctx, rec, lg)
}

// registerIndex registers def's property index when def is a property index
// with a backing tree; any other definition is ignored.
func registerIndex(ctx context.Context, x *index.Indexes, def record.SchemaDef) error {
	pd, ok := propDefOf(def)
	if !ok {
		return nil
	}
	if _, err := x.Register(ctx, pd); err != nil {
		return fmt.Errorf("paged: register index %q: %w", def.Name, err)
	}
	return nil
}

// propDefOf maps a schema definition to the property-index definition its
// backing tree serves; ok is false for a definition without one.
func propDefOf(def record.SchemaDef) (index.PropDef, bool) {
	if def.Kind != record.SchemaIndex || def.TreeID == 0 || def.PropKeyID == record.NoPropKey || def.TokenID == 0 {
		return index.PropDef{}, false
	}
	e := index.EntityNode
	if def.Entity != record.SchemaNodes {
		e = index.EntityRel
	}
	return index.PropDef{TreeID: def.TreeID, Token: def.TokenID, PropKey: def.PropKeyID, Entity: e}, true
}

// countFolder adapts the durable count store to the checkpointer's fold step
// (format §15.3 step 3): upTo is the visible frontier after the checkpoint's
// barrier, which is what [count.Counts.Fold] takes.
type countFolder struct{ c *count.Counts }

// FoldCounts implements checkpoint.CountFolder: it folds the deltas up to
// upTo, then trims the RAM delta log of the deltas no snapshot still needs
// (format §15.9).
func (f countFolder) FoldCounts(ctx context.Context, upTo uint64) error {
	if err := f.c.Fold(ctx, upTo); err != nil {
		return err
	}
	return f.c.Trim(ctx)
}

// openSystemTree returns system tree id of dir, creating it the first time a
// store opens it; a concurrent creation is tolerated.
func openSystemTree(ctx context.Context, dir *btree.Directory, id uint32) (*btree.Tree, error) {
	t, err := dir.Open(ctx, id)
	if err == nil {
		return t, nil
	}
	if !errors.Is(err, btree.ErrTreeNotFound) {
		return nil, err
	}
	d, ok := btree.SystemDescriptor(id)
	if !ok {
		return nil, fmt.Errorf("paged: tree %d is not a system tree", id)
	}
	if err := dir.Create(ctx, id, d); err != nil && !errors.Is(err, btree.ErrTreeExists) {
		return nil, err
	}
	return dir.Open(ctx, id)
}

// Closing reports whether Close has begun; the graph refuses new work then.
func (c *Components) Closing() bool { return c.closing.Load() }

// closeDrainTime bounds the purge at the close of a store. A session shorter than this
// leaves less history than that much purge removes; in a longer one the purge worker
// has had time for the most of it.
const closeDrainTime = time.Second

// Close shuts the store down in the order of format §15.8: refuse new work; stop a
// running backup; wait, bounded by ctx — or by [DefaultCloseQuiesceWait] when ctx has no
// deadline — until no reader or writer remains registered; stop the
// metrics publisher and the prefetcher; let purge finish, for at most
// [closeDrainTime]; stop purge and the rollback pool (pending
// rollbacks stay ABORTING for the next open); return the id allocators'
// unused extents; stop the page reclaimer; run the final checkpoint, unless nothing has
// changed since the last one ([checkpoint.Paged.Close]); then
// stop the evictor and close the pager, the arena, the data files and the
// WAL. A store that was never started (Assemble's caller failed before
// [Components.Start], for example after a recovery error) runs no final
// checkpoint and writes no page back, and neither does an in-memory store, whose directory is
// deleted last. Close is idempotent; a second call returns the first one's
// result.
func (c *Components) Close(ctx context.Context) error {
	c.closeOnce.Do(func() { c.closeErr = c.doClose(ctx) })
	return c.closeErr
}

// doClose is the body of [Components.Close].
func (c *Components) doClose(ctx context.Context) error {
	c.closing.Store(true)
	var errs []error
	qctx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		wait := DefaultCloseQuiesceWait
		if c.quiesceWait > 0 {
			wait = c.quiesceWait
		}
		qctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	if err := c.backup.stop(qctx); err != nil {
		errs = append(errs, err)
	}
	if err := c.awaitQuiescent(qctx); err != nil {
		errs = append(errs, err)
	}
	if c.ended != nil { // nil in components assembled by hand
		close(c.ended)
	}
	if c.started.Load() {
		c.Publisher.Close()
		c.Prefetch.Close()
		if c.tempDir == "" { // the files of an in-memory store are deleted
			dctx, cancel := context.WithTimeout(ctx, closeDrainTime)
			c.Purger.Drain(dctx)
			cancel()
		}
		c.Purger.Close()
		c.Rollback.Close()
		for _, a := range [2]*pagefile.IDAllocator{c.NodeIDs, c.RelIDs} {
			if err := a.Close(ctx); err != nil {
				errs = append(errs, fmt.Errorf("paged: return id extents: %w", err))
			}
		}
		if err := c.Reclaimer.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("paged: stop page reclaimer: %w", err))
		}
		if c.tempDir != "" { // as above: nothing reads what a checkpoint would write
			c.Checkpoint.Stop()
			if err := c.Pager.Err(); err != nil {
				errs = append(errs, fmt.Errorf("paged: the store had stopped: %w", err))
			}
		} else if err := c.Checkpoint.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("paged: final checkpoint: %w", err))
		}
		c.stop()
	}
	errs = append(errs, c.release())
	if c.Exporter != nil {
		// The final publication ran while the evictor and the prefetcher
		// still ran (§15.8): publish their goroutine gauges again now that
		// both have stopped, so the gauges read zero after Close.
		c.Exporter.PublishGoroutines()
	}
	if c.admit != nil {
		// Every transaction has ended (§15.8 step 2): publish the
		// admission gauges again so in-use and waiting read zero after Close.
		c.admit.publish()
	}
	if err := removeTempDir(c.tempDir); err != nil {
		errs = append(errs, fmt.Errorf("paged: remove in-memory directory: %w", err))
	}
	_ = c.tempLock.Close() // releases a lock; nil on a store without one
	return errors.Join(errs...)
}

// awaitQuiescent waits until no reader or writer is registered with the
// horizon (§15.8 step 2), bounded by ctx.
func (c *Components) awaitQuiescent(ctx context.Context) error {
	t := time.NewTicker(closeWaitPoll)
	defer t.Stop()
	for c.Horizon.Active() != 0 || c.Horizon.Unregistered() != 0 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrTransactionsRemain, ctx.Err())
		case <-t.C:
		}
	}
	return nil
}

// runStore returns where c's index builds spill their runs: the data
// filesystem when it implements pagefile.DirFS, else the operating system,
// in the data-file directory.
func (c *Components) runStore() runStore {
	if c.spill != nil {
		return c.spill
	}
	return osRuns{parent: c.Files.Dir()}
}
