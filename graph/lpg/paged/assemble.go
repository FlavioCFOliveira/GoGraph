package paged

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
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
	ErrClosed = errors.New("paged: store closed")
)

// closeWaitPoll is the interval at which Close re-checks that every reader
// and writer has left (§15.8 step 2).
const closeWaitPoll = time.Millisecond

// Components is one assembled paged store: every component of the paged
// engine, built over the store's data files and WAL by [Assemble]. Its fields
// are exported so that the store open path (task 3448) hands them to recovery
// (store/recovery.PagedConfig) between [Assemble] and [Components.Start]; they
// must not be replaced.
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

	Indexes     *index.Indexes
	Constraints *index.Constraints
	Counts      *count.Counts
	Kernel      *kernel.Kernel

	Rollback   *undo.RollbackPool
	Retention  *undo.Retention
	Purger     *undo.Purger
	Checkpoint *checkpoint.Paged

	// purgeActions is the record purger chain (index → user keys → dense →
	// slots → schema), kept between two assembly steps.
	purgeActions undo.RecordPurger
	// tempDir is the in-memory mode's directory, deleted by Close.
	tempDir string
	// life is the lifetime context of the background goroutines; stop
	// cancels it at Close.
	life context.Context //nolint:containedctx // the goroutines' lifetime, cancelled by Close
	stop context.CancelFunc

	started   atomic.Bool
	closing   atomic.Bool
	closeOnce sync.Once
	closeErr  error
	// built lists, in construction order, the release of every component
	// that needs one; Close and a failed Assemble run it backwards.
	built []func() error
}

// Assemble builds every component of the committed paged store in dir (data
// files under dir/pages, WAL at dir/[WALFileName]) and returns them unstarted:
// no background goroutine runs except the evictor's, which recovery needs.
// A nil opts selects every default.
// The caller runs recovery (store/recovery.RecoverPaged) when the store may
// hold a WAL tail, then [Components.Start]; a freshly created store needs no
// recovery. On failure every component built so far is released.
//
// Page reads at assembly are bounded by metadata: page 0 of each file, the
// meta pages of nodes.bin and rels.bin and the root-directory pages of
// index.bin (D29).
func Assemble(ctx context.Context, dir string, opts *Options) (*Components, error) {
	o, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	c := &Components{Dir: dir, WALPath: filepath.Join(dir, WALFileName)}
	if err := c.assemble(ctx, &o); err != nil {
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

	// WAL first: its control file names the store id every data file carries.
	walOpts := wal.Options{FrameVersion: wal.PagedVersion}
	if o.NoSync {
		c.WAL, err = wal.OpenFSWithOptions(noSyncWALFS{}, c.WALPath, walOpts)
	} else {
		c.WAL, err = wal.OpenWithOptions(c.WALPath, walOpts)
	}
	if err != nil {
		return fmt.Errorf("paged: open WAL: %w", err)
	}
	c.add(c.WAL.Close)

	fsys := o.FS
	if fsys == nil {
		osfs := pagefile.NewOSFS(nil)
		fsys = osfs
		if o.NoSync {
			fsys = noSyncDataFS{inner: osfs}
		}
	}
	if c.Files, err = pagefile.OpenAll(c.Dir, pagefile.OpenOptions{FS: fsys, IOMode: o.IOMode, StoreID: c.WAL.StoreID(), Weight: o.Weight}); err != nil {
		return fmt.Errorf("paged: open data files: %w", err)
	}
	c.add(c.Files.Close)

	if err := c.assembleCache(o); err != nil {
		return err
	}
	if err := c.assembleTx(o); err != nil {
		return err
	}
	if err := c.assembleRecords(ctx, o); err != nil {
		return err
	}
	return c.assembleServices(ctx, o)
}

// assembleCache builds the page cache: arena, frame and page tables, evictor,
// pager, page logger, and the page allocators.
func (c *Components) assembleCache(o *Options) error {
	var err error
	if c.Arena, err = pagecache.NewArena(o.PageCacheBytes, pagefile.PageSize); err != nil {
		return fmt.Errorf("paged: page-cache arena: %w", err)
	}
	c.add(c.Arena.Close)
	acct, err := c.account("pagecache.metadata")
	if err != nil {
		return err
	}
	if c.Frames, err = pagecache.NewFrameTable(c.Arena.NumFrames(), acct); err != nil {
		return fmt.Errorf("paged: frame table: %w", err)
	}
	if c.Pages, err = pagecache.NewPageTable(len(c.Allocs), acct); err != nil {
		return fmt.Errorf("paged: page table: %w", err)
	}
	if c.Evictor, err = pagecache.NewEvictor(&pagecache.EvictorConfig{Frames: c.Frames, Pages: c.Pages, Reserve: o.EvictionReserve, Acct: acct}); err != nil {
		return fmt.Errorf("paged: evictor: %w", err)
	}
	c.add(func() error { c.Evictor.Close(); return nil })
	kinds := pagefile.FileKinds()
	files := make(map[pagefile.FileKind]pagefile.File, len(kinds))
	for _, k := range kinds {
		files[k] = c.Files.File(k)
	}
	if c.Pager, err = pagecache.NewPager(&pagecache.PagerConfig{
		Arena: c.Arena, Frames: c.Frames, Pages: c.Pages, Files: files,
		Source: c.Evictor, WAL: c.WAL, Acct: acct,
	}); err != nil {
		return fmt.Errorf("paged: pager: %w", err)
	}
	c.add(c.Pager.Close)
	if err := c.Evictor.Start(c.Pager); err != nil {
		return fmt.Errorf("paged: start evictor: %w", err)
	}
	if c.Logger, err = pagecache.NewPageLogger(c.Arena, c.Frames, c.WAL); err != nil {
		return fmt.Errorf("paged: page logger: %w", err)
	}
	for _, k := range pagefile.FileKinds() {
		if !k.HasSpaceMap() {
			continue
		}
		a, aerr := pagefile.NewAllocator(pagefile.AllocatorConfig{Kind: k, File: c.Files.File(k), Pages: c.Pager})
		if aerr != nil {
			return fmt.Errorf("paged: %s allocator: %w", k, aerr)
		}
		c.Allocs[k] = a
	}
	return nil
}

// assembleTx builds the transaction machinery: commit-status table, clock,
// horizon, wait table, active-transaction table and undo store.
func (c *Components) assembleTx(o *Options) error {
	acct, err := c.account("mvcc.commit_status")
	if err != nil {
		return err
	}
	if c.Status, err = mvcc.NewCommitStatus(mvcc.CommitStatusConfig{Streams: o.Streams, Account: acct}); err != nil {
		return fmt.Errorf("paged: commit-status table: %w", err)
	}
	c.add(func() error { c.Status.Close(); return nil })
	c.Clock = &mvcc.Clock{}
	c.Horizon = &mvcc.Horizon{}
	c.Waits = &mvcc.WaitTable{}
	if c.ATT, err = checkpoint.NewATT(0); err != nil {
		return fmt.Errorf("paged: active-transaction table: %w", err)
	}
	uacct, err := c.account("undo.streams")
	if err != nil {
		return err
	}
	if c.Undo, err = undo.New(&undo.Config{
		Arena: c.Arena, Frames: c.Frames, Pager: c.Pager, Logger: c.Logger, WAL: c.WAL,
		Alloc: c.Allocs[pagefile.FileKindUndo], Acct: uacct, Streams: c.Status.Streams(), ATT: c.ATT,
	}); err != nil {
		return fmt.Errorf("paged: undo store: %w", err)
	}
	c.add(func() error { c.Undo.Close(); return nil })
	return nil
}

// assembleRecords builds the trees and record stores, the id allocators, the
// indexes, the count store and the kernel.
func (c *Components) assembleRecords(ctx context.Context, o *Options) error {
	var err error
	c.Reclaimer, err = record.NewPageReclaimer(&record.PageReclaimerConfig{
		Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, WAL: c.WAL,
		Allocators: []*pagefile.Allocator{c.Allocs[pagefile.FileKindIndex], c.Allocs[pagefile.FileKindDense], c.Allocs[pagefile.FileKindProps]},
		Horizon:    c.Horizon, Clock: c.Clock,
	})
	if err != nil {
		return fmt.Errorf("paged: page reclaimer: %w", err)
	}
	c.add(func() error { return c.Reclaimer.Close(context.Background()) })
	bt := btree.Config{Pager: c.Pager, Arena: c.Arena, Frames: c.Frames, Logger: c.Logger, WAL: c.WAL, Reclaim: c.Reclaimer}
	bt.Alloc = c.Allocs[pagefile.FileKindIndex]
	if c.Directory, err = btree.NewDirectory(bt); err != nil {
		return fmt.Errorf("paged: root directory: %w", err)
	}
	weight := c.Files.Weight()
	bt.Alloc = c.Allocs[pagefile.FileKindDense]
	if c.Forest, err = btree.NewForest(bt, btree.DenseDescriptor(weight.Copy)); err != nil {
		return fmt.Errorf("paged: dense forest: %w", err)
	}

	if err := c.assembleIDs(ctx, o); err != nil {
		return err
	}

	propsAlloc := c.Allocs[pagefile.FileKindProps]
	if c.Dyn, err = record.NewDynStore(record.DynStoreConfig{Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, Alloc: propsAlloc}); err != nil {
		return fmt.Errorf("paged: dynamic store: %w", err)
	}
	if c.Chains, err = record.NewChainStore(record.ChainStoreConfig{Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, Alloc: propsAlloc, WAL: c.WAL}); err != nil {
		return fmt.Errorf("paged: chain store: %w", err)
	}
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
	if c.Vis, err = record.NewVisibility(record.VisibilityConfig{Status: c.Status, Undo: c.Undo, Nodes: c.Nodes, Rels: c.Rels, Dense: c.Dense, Chains: c.Chains}); err != nil {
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
	return c.assembleIndexes(ctx)
}

// assembleIDs builds the free-id trees, the id log and the dense id
// allocators, restoring each high-water from its file's meta page.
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
// constraints, counts, statistics and the kernel.
func (c *Components) assembleIndexes(ctx context.Context) error {
	relTarget, err := c.Rels.PurgeTarget(c.Chains, c.Dense)
	if err != nil {
		return fmt.Errorf("paged: relationship purge target: %w", err)
	}
	schemaPurger, err := record.NewSchemaPurger(c.Schema, c.Directory, nil)
	if err != nil {
		return fmt.Errorf("paged: schema purger: %w", err)
	}
	slots, err := record.NewSlotPurger(record.SlotPurgerConfig{Nodes: c.Nodes, Chains: c.Chains, Free: c.FreeIDs, Undo: c.Undo, Rels: relTarget, Next: schemaPurger, Status: c.Status})
	if err != nil {
		return fmt.Errorf("paged: slot purger: %w", err)
	}
	densePurger, err := record.NewDensePurger(c.Dense, slots)
	if err != nil {
		return fmt.Errorf("paged: dense purger: %w", err)
	}
	if c.UserKeys, err = record.NewUserKeyStore(ctx, &record.UserKeyStoreConfig{
		Dir: c.Directory, Chains: c.Chains, Visibility: c.Vis, IDs: c.NodeIDs,
		PropsAlloc: c.Allocs[pagefile.FileKindProps], Pager: c.Pager, Frames: c.Frames,
		Arena: c.Arena, Logger: c.Logger, WAL: c.WAL, Next: densePurger,
	}); err != nil {
		return fmt.Errorf("paged: user-key store: %w", err)
	}
	if c.Indexes, err = index.New(ctx, index.Config{
		Dir: c.Directory, Logger: c.Logger, WAL: c.WAL, Undo: c.Undo, Vis: c.Vis,
		Nodes: c.Nodes, Rels: c.Rels, Chains: c.Chains,
	}); err != nil {
		return fmt.Errorf("paged: indexes: %w", err)
	}
	if c.Constraints, err = index.NewConstraints(index.ConstraintsConfig{Indexes: c.Indexes, Status: c.Status}); err != nil {
		return fmt.Errorf("paged: constraints: %w", err)
	}
	countsTree, err := openSystemTree(ctx, c.Directory, btree.TreeCounts)
	if err != nil {
		return fmt.Errorf("paged: counts tree: %w", err)
	}
	cacct, err := c.account("count.deltas")
	if err != nil {
		return err
	}
	if c.Counts, err = count.NewCounts(count.CountsConfig{Tree: countsTree, Logger: c.Logger, WAL: c.WAL, Clock: c.Clock, Horizon: c.Horizon, Account: cacct}); err != nil {
		return fmt.Errorf("paged: count store: %w", err)
	}
	if c.Stats, err = record.NewStatsStore(ctx, &record.StatsStoreConfig{
		Dir: c.Directory, Chains: c.Chains, Pager: c.Pager, Frames: c.Frames, Arena: c.Arena,
		Logger: c.Logger, WAL: c.WAL, Reclaimer: c.Reclaimer, Horizon: c.Horizon, Clock: c.Clock,
	}); err != nil {
		return fmt.Errorf("paged: statistics store: %w", err)
	}
	if c.Kernel, err = kernel.New(&kernel.Config{
		Vis: c.Vis, Nodes: c.Nodes, Rels: c.Rels, Dense: c.Dense, Chains: c.Chains,
		NodeIDs: c.NodeIDs, RelIDs: c.RelIDs, Indexes: c.Indexes, Counts: c.Counts,
		Pager: c.Pager, Evictor: c.Evictor,
	}); err != nil {
		return fmt.Errorf("paged: kernel: %w", err)
	}
	purge, err := index.NewPurger(c.Indexes, c.UserKeys)
	if err != nil {
		return fmt.Errorf("paged: index purger: %w", err)
	}
	return c.assemblePurge(purge)
}

// assembleServices builds the background services: rollback pool, retention,
// purge, prefetcher and checkpointer. None is started.
func (c *Components) assembleServices(_ context.Context, o *Options) error {
	var err error
	if c.Retention, err = undo.NewRetention(&undo.RetentionConfig{Store: c.Undo, Horizon: c.Horizon, Clock: c.Clock, Bytes: o.UndoRetentionBytes}); err != nil {
		return fmt.Errorf("paged: undo retention: %w", err)
	}
	if c.Prefetch, err = pagecache.NewPrefetcher(&pagecache.PrefetcherConfig{Pager: c.Pager}); err != nil {
		return fmt.Errorf("paged: prefetcher: %w", err)
	}
	c.add(func() error { c.Prefetch.Close(); return nil })
	if c.Checkpoint, err = checkpoint.NewPaged(&checkpoint.PagedConfig{
		WAL: c.WAL, Pager: c.Pager, Frames: c.Frames, Status: c.Status, Clock: c.Clock,
		ATT: c.ATT, Counts: countFolder{c.Counts}, MaxAge: o.CheckpointInterval, WALBytes: o.CheckpointWALBytes,
		RateBytesPerSec: o.CheckpointRateBytesPerSec, Label: o.Label,
	}); err != nil {
		return fmt.Errorf("paged: checkpointer: %w", err)
	}
	c.add(func() error { c.Checkpoint.Stop(); return nil })
	return c.finishPurge()
}

// assemblePurge keeps the record purger chain and builds the rollback pool,
// whose restorer routes every undo record to its store.
func (c *Components) assemblePurge(actions undo.RecordPurger) error {
	router := &record.RollbackRouter{
		Nodes: c.Nodes, Rels: c.Rels, Dense: c.Dense, Schema: c.Schema,
		UserKeys: c.UserKeys, Chains: c.Chains, Index: c.Indexes,
	}
	var err error
	if c.Rollback, err = undo.NewRollbackPool(&undo.RollbackConfig{Store: c.Undo, Status: c.Status, Clock: c.Clock, Restorer: router}); err != nil {
		return fmt.Errorf("paged: rollback pool: %w", err)
	}
	c.add(func() error { c.Rollback.Close(); return nil })
	c.purgeActions = actions
	return nil
}

// finishPurge builds the purger over the record purger chain, with the id
// allocators and the page reclaimer as its hooks.
func (c *Components) finishPurge() error {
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
		Retention: c.Retention, Acct: pacct,
	}); err != nil {
		ring.Close() // the purger owns the ring only once it is built
		return fmt.Errorf("paged: purger: %w", err)
	}
	c.add(func() error { c.Purger.Close(); return nil })
	return nil
}

// Start loads the schema registries — every committed constraint
// (index.Constraints.Load) and every committed property index
// (index.Indexes.Register) — and starts the background services: rollback
// pool, page reclaimer, purge, prefetcher and checkpointer. It runs once,
// after recovery (format §15.7) and before the first transaction; ctx bounds
// the schema reads only, the goroutines live until [Components.Close].
//
// The recovery-ordered steps of format §15.7 step 7a and NOTE 4838 —
// btree.Directory.ResumeReleases, StatsStore.Recover, PageReclaimer.Recover —
// belong to the open path that runs recovery (task 3448), before Start; a
// freshly created store has nothing to resume.
func (c *Components) Start(ctx context.Context) error {
	if c.closing.Load() {
		return ErrClosed
	}
	if !c.started.CompareAndSwap(false, true) {
		return nil
	}
	if err := c.loadSchema(ctx); err != nil {
		return err
	}
	c.life, c.stop = context.WithCancel(context.WithoutCancel(ctx))
	steps := []struct {
		name  string
		start func(context.Context) error
	}{
		{"rollback pool", c.Rollback.Start},
		{"page reclaimer", c.Reclaimer.Start},
		{"purge", c.Purger.Start},
		{"prefetcher", c.Prefetch.Start},
		{"checkpointer", c.Checkpoint.Start},
	}
	for _, s := range steps {
		if err := s.start(c.life); err != nil {
			return fmt.Errorf("paged: start %s: %w", s.name, err)
		}
	}
	return nil
}

// loadSchema registers the committed constraints and property indexes.
func (c *Components) loadSchema(ctx context.Context) error {
	if err := c.Constraints.Load(ctx, c.Schema); err != nil {
		return fmt.Errorf("paged: load constraints: %w", err)
	}
	for def, err := range c.Schema.All(ctx) {
		if err != nil {
			return fmt.Errorf("paged: read schema: %w", err)
		}
		if err := registerIndex(ctx, c.Indexes, def); err != nil {
			return err
		}
	}
	return nil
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

// FoldCounts implements checkpoint.CountFolder.
func (f countFolder) FoldCounts(ctx context.Context, upTo uint64) error { return f.c.Fold(ctx, upTo) }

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

// Close shuts the store down in the order of format §15.8: refuse new work;
// wait, bounded by ctx, until no reader or writer remains registered; stop the
// prefetcher, purge and the rollback pool (pending rollbacks stay ABORTING for
// the next open); return the id allocators' unused extents; stop the page
// reclaimer; run the final checkpoint; then stop the evictor and close the
// pager, the WAL, the data files and the arena. An in-memory store's
// directory is deleted last. Close is idempotent; a second call returns the
// first one's result.
func (c *Components) Close(ctx context.Context) error {
	c.closeOnce.Do(func() { c.closeErr = c.doClose(ctx) })
	return c.closeErr
}

// doClose is the body of [Components.Close].
func (c *Components) doClose(ctx context.Context) error {
	c.closing.Store(true)
	var errs []error
	if err := c.awaitQuiescent(ctx); err != nil {
		errs = append(errs, err)
	}
	if c.started.Load() {
		c.Prefetch.Close()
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
		if err := c.Checkpoint.Close(ctx); err != nil {
			errs = append(errs, fmt.Errorf("paged: final checkpoint: %w", err))
		}
		c.stop()
	}
	errs = append(errs, c.release())
	if err := removeTempDir(c.tempDir); err != nil {
		errs = append(errs, fmt.Errorf("paged: remove in-memory directory: %w", err))
	}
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
			return fmt.Errorf("paged: close while transactions remain: %w", ctx.Err())
		case <-t.C:
		}
	}
	return nil
}
