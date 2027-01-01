package paged

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commitfate"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Errors of the store-backed graph.
var (
	// ErrInvalidConfig reports a [Config] the store refuses: a missing user-key
	// codec, or a weight codec that disagrees with the store's weight
	// encoding.
	ErrInvalidConfig = errors.New("paged: invalid graph configuration")
	// ErrNodeNotFound reports a node id that does not exist at the
	// transaction's snapshot.
	ErrNodeNotFound = errors.New("paged: node not found")
	// ErrNodeDeleted reports a write to a node whose deletion the transaction
	// sees: its own, or one committed before its snapshot. It wraps
	// [ErrNodeNotFound]. A deletion the snapshot does not see is a
	// serialization conflict instead.
	ErrNodeDeleted = fmt.Errorf("%w: deleted", ErrNodeNotFound)
	// ErrRelNotFound reports a relationship id that does not exist at the
	// transaction's snapshot.
	ErrRelNotFound = errors.New("paged: relationship not found")
	// ErrNodeHasRelationships reports a node delete refused because the node
	// still has relationships (DETACH is [Tx.DetachDeleteNode]).
	ErrNodeHasRelationships = errors.New("paged: node still has relationships")
	// ErrTxDone reports a use of a transaction after Commit or Rollback.
	ErrTxDone = errors.New("paged: transaction already ended")
	// ErrReadFailed reports a commit refused because a read of the
	// transaction failed (PagedReadFailed): the transaction fails closed.
	ErrReadFailed = errors.New("paged: a read of the transaction failed; it cannot commit")
	// ErrWriteFailed reports a write or a commit refused because an earlier
	// write of the transaction failed after it had logged a part of its
	// change. The transaction can only roll back; [Tx.CommitTS] does so. It
	// wraps the error of the failed write. A write refused before it logged
	// anything does not cause it.
	ErrWriteFailed = errors.New("paged: a write of the transaction failed half-way; it cannot commit")
	// ErrCommitted is wrapped by an error met after the transaction was committed: its writes are
	// stored and stay. Whoever repeats them writes them twice (rmp #4147).
	ErrCommitted = commitfate.ErrCommitted
	// ErrCommitUnknown is wrapped by the error of a commit whose record was written and not
	// confirmed: the store has stopped, and only the next open finds out whether the transaction
	// is committed. Read what it wrote before you repeat it (rmp #4147).
	ErrCommitUnknown = commitfate.ErrUnknown
	// ErrNotKeyed reports a GraphV2 read of a node that has no user key.
	ErrNotKeyed = errors.New("paged: node has no user key")
	// ErrTxTooLarge reports a write or a commit refused because the transaction
	// changes more than [github.com/FlavioCFOliveira/GoGraph/graph/index/count.MaxTxDeltas] (524,288) distinct counters: the
	// node count of each label, the relationship count of each type, the
	// relationship counts of each label and pair of labels with each type, and
	// the degrees of each dense node. A COMMIT record carries 32 bytes for each. The
	// write that crosses the limit fails before memory is taken for it, the
	// transaction can only roll back, and the store stays usable. Smaller
	// transactions do the same work: delete relationships before their nodes, and
	// in parts. The error wraps [github.com/FlavioCFOliveira/GoGraph/graph/index/count.ErrTooManyDeltas].
	ErrTxTooLarge = errors.New("paged: transaction too large")
)

// DefaultRelType is the relationship type of the edges graph.GraphV2's
// AddEdge creates, which carry no type: the empty name, as in the in-memory
// engine.
const DefaultRelType = ""

// Config configures the store-backed graph of node key type N and weight
// type W. It is a plain value; [New] does not retain it.
type Config[N comparable, W any] struct {
	// Codec encodes the user keys of type N (the user-key store, D23);
	// required.
	Codec codec.Codec[N]
	// WeightCodec encodes edge weights of type W; nil for a weightless store.
	// It must match the store's weight encoding (fixed at creation).
	WeightCodec codec.WeightCodec[W]
	// Weightless declares a weightless graph; it must agree with a nil
	// WeightCodec.
	Weightless bool
}

// Graph is the store-backed graph of the paged engine: the storage backend of
// an lpg.Graph (lpg.NewWithBackend). It implements graph.GraphV2 over
// store/kernel, the snapshot lifecycle of that lpg.Graph, and the write
// transactions ([Graph.Begin], [Graph.Update]).
//
// Graph is safe for concurrent use by any number of goroutines. The write
// transactions alive at once are bounded by the write admission (admission.go,
// task 3522): writers past the limit wait in arrival order, bounded by their
// context. It must not be copied.
type Graph[N comparable, W any] struct {
	c    *Components
	keys *record.UserKeys[N]
	// validator is the installed schema validator (validate.go), nil when none.
	validator atomic.Pointer[validatorHolder]
	kcodec    codec.Codec[N]
	wcodec    codec.WeightCodec[W]
	weight    pagefile.WeightEncoding

	// counters counts write outcomes; each doomed transaction counts its
	// conflict once (Claimant.Doomed). It is the components' Writes, which
	// their metrics publisher exports (D575).
	counters *mvcc.WriteCounters
	// failed is the fail-stop cause once a store-level failure was met — a
	// commit's durability, a write's stopped page cache or undo store, or the
	// page cache's own fail-stop ([Graph.failStopCause]); every later operation
	// refuses with it.
	failed atomic.Pointer[error]
	// acked is what [Graph.LastAcknowledged] returns.
	acked atomic.Uint64
	// committed is the newest commit of this open that is durable, noted before it is
	// published: a snapshot that shows a commit finds it, or a newer one, here.
	committed atomic.Uint64

	// building lists the property indexes whose build has begun and that
	// are not yet registered (indexbuild.go): an immutable slice replaced
	// under buildMu, read by writers with one atomic load (nil when no build
	// runs). It holds at most one entry per [Graph.PopulateIndex] in
	// progress.
	building atomic.Pointer[[]index.PropDef]
	buildMu  sync.Mutex

	// entering holds the ids of the definitions on their way into the registries:
	// noted before anybody else can drop them ([Graph.enter]), taken out when they are
	// registered ([Graph.register]) or dropped ([Graph.unregister]). It has an entry per
	// CREATE in progress. enterMu guards it, and orders the registrations and removals.
	enterMu  sync.Mutex
	entering map[uint32]struct{}

	// schemaGen counts the committed transactions that changed a schema
	// definition ([Graph.SchemaGeneration]).
	schemaGen atomic.Uint64
	// unacked lists the POPULATING definitions of a CREATE that was never
	// acknowledged: those the open found, and those a failed CREATE could not
	// drop. [Graph.DropUnacknowledgedSchema] drops them; guarded by unackedMu.
	// unackedTurn holds a token for the one call that drops them at a time; a waiter ends
	// with its context.
	unackedMu   sync.Mutex
	unacked     []populatingDef
	unackedTurn chan struct{}
	// defineTurn holds a token for the one CREATE at a time that looks for a definition of the same
	// name and commits its own; it is not held while the index is built or the data checked.
	defineTurn chan struct{}
	// statsAcct is the store's one planner-statistics memory account
	// ([Graph.PlannerStatsAccount]), created once.
	statsAcctOnce sync.Once
	statsAcct     *memtrack.Account
	statsAcctErr  error

	// synthBlocks holds one synthetic-key value block per undo stream
	// (synthblocks.go, D599), indexed by stream.
	synthBlocks []synthBlock

	// admit bounds the bounded transactions alive at once to the number of
	// undo streams (admission.go, task 3522); work holds the budget-charged
	// pools of their record working buffers (workbufs.go).
	admit *admission
	work  workBuffers

	txPool    sync.Pool // *txWork[N, W]
	closeOnce sync.Once
	closeErr  error
}

// lpg.Graph's backend contract, and the session frontier capability.
var (
	_ Backend[string, float64] = (*Graph[string, float64])(nil)
	_ BackendFrontier          = (*Graph[string, float64])(nil)
	_ BackendRevocation        = (*Graph[string, float64])(nil)
	_ BackendValidation        = (*Graph[string, float64])(nil)
)

// New builds the store-backed graph over the started components c. The
// graph owns c from then on: [Graph.Close] closes it. New does not block: the
// unacknowledged POPULATING definitions c's open found are dropped by
// [Graph.DropUnacknowledgedSchema], which a caller that opened a committed
// store calls before the graph serves any statement (rmp #3752). A store
// created by the open (OpenInMemory) has none.
func New[N comparable, W any](c *Components, cfg Config[N, W]) (*Graph[N, W], error) {
	if c == nil || cfg.Codec == nil {
		return nil, fmt.Errorf("%w: components and user-key codec are required", ErrInvalidConfig)
	}
	weight := c.Files.Weight()
	switch {
	case cfg.WeightCodec == nil && weight.Kind != pagefile.WeightNone:
		return nil, fmt.Errorf("%w: the store has weights but no weight codec was given", ErrInvalidConfig)
	case cfg.WeightCodec != nil && weight.Kind == pagefile.WeightNone:
		return nil, fmt.Errorf("%w: the store is weightless but a weight codec was given", ErrInvalidConfig)
	case cfg.Weightless != (cfg.WeightCodec == nil):
		return nil, fmt.Errorf("%w: Weightless must equal a nil weight codec", ErrInvalidConfig)
	}
	keys, err := record.NewUserKeys[N](c.UserKeys, cfg.Codec)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	if c.Writes == nil {
		// Components assembled without metrics still count write outcomes.
		c.Writes = new(mvcc.WriteCounters)
	}
	var workAcct *memtrack.Account
	if c.Budget != nil {
		if workAcct, err = c.account(txBuffersAccount); err != nil {
			return nil, err
		}
	}
	g := &Graph[N, W]{
		c:        c,
		keys:     keys,
		kcodec:   cfg.Codec,
		wcodec:   cfg.WeightCodec,
		weight:   weight,
		counters: c.Writes,
		// One block per undo stream: a writer transaction always holds one.
		synthBlocks: make([]synthBlock, c.Status.Streams()),
		work:        newWorkBuffers(workAcct),
	}
	g.admit = c.admit
	if g.admit == nil {
		// Components assembled outside Assemble carry no gate.
		g.admit = newAdmission(admissionLimit(c.Status.Serving(), budgetShared(c.Budget)))
	}
	g.txPool.New = func() any { return newTxWork(g) }
	g.unacked, c.populating = c.populating, nil
	g.unackedTurn = make(chan struct{}, 1)
	g.defineTurn = make(chan struct{}, 1)
	g.acked.Store(c.Clock.ReadTS())
	return g, nil
}

// OpenInMemory returns the in-memory mode of the paged engine (D3a): a fresh
// store in a private temporary directory, run with no fsync (opts.NoSync is
// forced; a nil opts selects every default; opts.WeightCopy selects the
// weight encoding, and invalid options are refused before any file is
// created), started, and deleted when the graph is closed. Nothing in it
// survives a crash or Close.
//
// Without a PageCacheBytes and a MemoryBudgetBytes the page cache may take a quarter of the
// host's memory, or of the container's limit, at least [DefaultPageCacheBytes] and at most
// 4 GiB (cachesize.go). What it cannot hold goes to the temporary directory.
//
// A process that is killed leaves its directory. OpenInMemory first removes the ones
// whose owner is proven gone by a lock the owner held (memdir.go): at most 16 for one
// call, of the same user and host. What it cannot remove is counted, not returned.
func OpenInMemory[N comparable, W any](ctx context.Context, cfg Config[N, W], opts *Options) (*Graph[N, W], error) {
	var enc record.WeightEncoder[W]
	if cfg.WeightCodec != nil {
		enc = cfg.WeightCodec
	}
	mode := record.WeightCopyDefault
	if opts != nil {
		if err := opts.Validate(); err != nil {
			return nil, err
		}
		mode = opts.WeightCopy
	}
	weight, err := record.DetectWeightEncoding[W](enc, mode)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	sweepMemDirs(ctx)
	var o Options
	if opts != nil {
		o = *opts
	}
	c, err := openInMemorySized(&o, func(cache int64) (*Components, error) {
		sized := o
		sized.PageCacheBytes = cache
		return assembleInMemory(ctx, weight, codecNames(cfg.Codec, cfg.WeightCodec), &sized)
	})
	if err != nil {
		return nil, err
	}
	if err := c.Start(ctx); err != nil {
		return nil, errors.Join(err, c.Close(context.WithoutCancel(ctx)))
	}
	g, err := New[N, W](c, cfg)
	if err != nil {
		return nil, errors.Join(err, c.Close(context.WithoutCancel(ctx)))
	}
	return g, nil
}

// assembleInMemory assembles a fresh no-sync store in a directory of its own, which the
// components own; on an error the directory is gone.
func assembleInMemory(ctx context.Context, weight pagefile.WeightEncoding, codecs pagefile.CodecNames, opts *Options) (*Components, error) {
	dir, lock, err := newMemDir()
	if err != nil {
		return nil, fmt.Errorf("paged: in-memory directory: %w", err)
	}
	var o Options
	if opts != nil {
		o = *opts
	}
	o.inMemory = true
	c, err := createAndAssemble(ctx, dir, weight, codecs, &o)
	if err != nil {
		err = errors.Join(err, removeTempDir(dir))
		_ = lock.Close() // releases a lock; nil where there is none
		return nil, err
	}
	c.tempDir, c.tempLock = dir, lock
	return c, nil
}

// codecNames returns the names that a store created with key and weight records. An
// interface that holds no weight codec gives an empty name.
func codecNames(key, weight any) pagefile.CodecNames {
	return pagefile.CodecNames{Key: codec.Name(key), Weight: codec.Name(weight)}
}

// createAndAssemble creates a fresh no-sync store in dir and assembles it.
// The WAL is opened first so that its control file mints the store id the
// data files carry; then the six files are created and the store assembled.
func createAndAssemble(ctx context.Context, dir string, weight pagefile.WeightEncoding, codecs pagefile.CodecNames, opts *Options) (*Components, error) {
	w, err := wal.OpenFSWithOptions(noSyncWALFS{}, filepath.Join(dir, WALFileName), wal.Options{FrameVersion: wal.PagedVersion})
	if err != nil {
		return nil, fmt.Errorf("paged: create WAL: %w", err)
	}
	storeID, lineage := w.StoreID(), w.Control().Lineage
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("paged: close WAL after creation: %w", err)
	}
	fsys := noSyncDataFS{inner: pagefile.NewOSFS(nil)}
	if err := pagefile.Create(dir, pagefile.CreateOptions{FS: fsys, StoreID: storeID, Lineage: lineage, Weight: weight, Codecs: codecs}); err != nil {
		return nil, fmt.Errorf("paged: create data files: %w", err)
	}
	var o Options
	if opts != nil {
		o = *opts
	}
	o.NoSync, o.FS, o.Weight = true, fsys, &weight
	return Assemble(ctx, dir, &o)
}

// Components returns the store's components.
func (g *Graph[N, W]) Components() *Components { return g.c }

// Kernel returns the store's storage cursor API.
func (g *Graph[N, W]) Kernel() *kernel.Kernel { return g.c.Kernel }

// Tokens returns the store's token store.
func (g *Graph[N, W]) Tokens() *record.TokenStore { return g.c.Tokens }

// Constraints returns the store's constraint registry, for the write paths
// that enforce constraints (tasks 3435, 3450).
func (g *Graph[N, W]) Constraints() *index.Constraints { return g.c.Constraints }

// SynthKeys returns the store's durable synthetic-key high-water (D585).
func (g *Graph[N, W]) SynthKeys() *record.SynthKeyCounter { return g.c.SynthKeys }

// UserKeys returns the store's user-key map of N.
func (g *Graph[N, W]) UserKeys() *record.UserKeys[N] { return g.keys }

// WriteCounts returns the store's write-transaction counters.
func (g *Graph[N, W]) WriteCounts() mvcc.WriteCounts { return g.counters.Load() }

// SharedMemoryBudget implements Backend: the store's one budget (D17a).
func (g *Graph[N, W]) SharedMemoryBudget() *memtrack.Budget { return g.c.Budget }

// Close closes the store (format §15.8) and the store; it is
// [lpg.Graph.CloseCtx]'s backend half and is idempotent. It first waits for
// every reader and write transaction to end, bounded by ctx: a ctx without a
// deadline waits for an explicit transaction the caller never ends. When ctx
// ends first, Close still releases the store and returns an error wrapping
// [ErrTransactionsRemain] and ctx's error (with any later step's error); the
// transactions left open fail on their next use, and a repeated Close returns
// the same error.
func (g *Graph[N, W]) Close(ctx context.Context) error {
	g.closeOnce.Do(func() {
		g.closeErr = g.c.Close(ctx)
	})
	return g.closeErr
}

// usable reports the error a new transaction or read is refused with: the
// fail-stop cause ([Graph.failStopCause]), or [ErrClosed] once Close began. A
// store that stopped and was then closed reports both.
func (g *Graph[N, W]) usable() error {
	err := g.failStopCause()
	if !g.c.Closing() {
		return err
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrClosed, err)
	}
	return ErrClosed
}

// failStopCause returns the store's fail-stop cause, or nil while it runs: the
// graph's own cause ([Graph.failStop]), else the page cache's (rmp #3742). A
// page write-back that fails in the background — eviction or a checkpoint —
// fail-stops the Pager with no transaction involved; the first caller to see
// it records it as the graph's cause, so every later operation is refused
// with the same error, which wraps pagefile.ErrStoreUnavailable
// (pagecache.ErrFailed wraps it). Two atomic loads on the healthy path.
func (g *Graph[N, W]) failStopCause() error {
	if p := g.failed.Load(); p != nil {
		return *p
	}
	if err := g.c.Pager.Err(); err != nil {
		cause := err // declared here, so only a stopped store moves it to the heap
		g.failed.CompareAndSwap(nil, &cause)
		return *g.failed.Load()
	}
	return nil
}

// failStop records err as the store's fail-stop cause (the first one wins)
// and returns the error writes are refused with from now on.
func (g *Graph[N, W]) failStop(err error) error {
	stopped := fmt.Errorf("%w: %w", pagefile.ErrStoreUnavailable, err)
	g.failed.CompareAndSwap(nil, &stopped)
	return *g.failed.Load()
}

// readState is the backend state of an lpg snapshot opened by
// [Graph.BeginRead]: its horizon slot, released once, and the snapshot's one
// read view, which every [Graph.PagedView] of the snapshot returns (task
// 3458), so the snapshot's read failures and its revocation are shared by
// every statement reading through it.
//
// The view and the snapshot handed to the caller are fields, so one BeginRead
// is one allocation (rmp #3570). It is never reused: the caller and the
// statements may hold either for as long as they like, and an ended snapshot is
// recognised by its own released and closed marks.
type readState[N comparable, W any] struct {
	slot     int
	released atomic.Bool
	view     ReadView[N, W]
	snap     Snapshot
}

// SnapshotReader gives package lpg the view of the snapshot, so that a read at it needs no
// closure for [Graph.ReadData].
func (st *readState[N, W]) SnapshotReader() any { return &st.view }

// pin registers a reader in the horizon, then reads the visible frontier
// (register first: see mvcc.Horizon.EnterHolding), and returns its slot and
// snapshot. The snapshot is bound to the slot (mvcc.Snapshot.WithSlot), so a
// read that fails after the reader was revoked returns mvcc.ErrSnapshotTooOld
// instead of failing the undo store (task 3560).
func (g *Graph[N, W]) pin() (int, mvcc.Snapshot) {
	slot := g.c.Horizon.EnterHolding()
	ts := g.c.Clock.ReadTS()
	g.c.Horizon.Publish(slot, ts)
	return slot, mvcc.Snapshot{StartTS: ts}.WithSlot(slot)
}

// unpin releases a horizon slot and wakes purge if the slot's reader held it back.
func (g *Graph[N, W]) unpin(slot int) {
	startTS, _ := g.c.Horizon.SlotState(slot)
	g.unpinAt(slot, startTS)
}

// unpinAt is unpin for a caller that knows the start timestamp of the reader, the one that
// [Graph.pin] returned with the slot.
func (g *Graph[N, W]) unpinAt(slot int, startTS uint64) {
	g.c.Horizon.Leave(slot)
	g.c.Purger.ReaderEnded(startTS)
}

// BeginRead implements Backend: a snapshot of the newest committed state,
// registered in the horizon until [Graph.EndRead], with its one shared read
// view.
func (g *Graph[N, W]) BeginRead() *Snapshot {
	slot, s := g.pin()
	st := &readState[N, W]{slot: slot}
	st.view.g, st.view.snap, st.view.slot = g, s.WithEnd(&st.view.closed), slot
	st.snap = Snapshot{startTS: s.StartTS, state: st}
	return &st.snap
}

// EndRead implements Backend. A snapshot not opened by BeginRead is
// ignored; a second EndRead of one snapshot releases nothing. The snapshot's
// view refuses every read from then on (graph.ErrViewClosed), so a late read
// can never consult a horizon slot another reader has taken since.
func (g *Graph[N, W]) EndRead(s *Snapshot) {
	st, ok := s.BackendState().(*readState[N, W])
	if !ok || !st.released.CompareAndSwap(false, true) {
		return
	}
	st.view.closed.Store(true)
	g.unpinAt(st.slot, st.snap.startTS)
}

// MarkRevocable implements BackendRevocation: it opts the reader of s, a
// snapshot opened by [Graph.BeginRead], in to revocation (see
// [ReadView.MarkRevocable]). Any other snapshot is ignored. It must be called
// by the snapshot's owner before the snapshot is shared.
func (g *Graph[N, W]) MarkRevocable(s *Snapshot) {
	if st, ok := s.BackendState().(*readState[N, W]); ok {
		st.view.MarkRevocable()
	}
}

// CheckSnapshot implements BackendRevocation: mvcc.ErrSnapshotTooOld when
// the revocable reader of s has been revoked (recorded as the read failure of
// s's view as well), nil otherwise and for a snapshot not opened by
// [Graph.BeginRead]. One atomic load.
func (g *Graph[N, W]) CheckSnapshot(s *Snapshot) error {
	if st, ok := s.BackendState().(*readState[N, W]); ok {
		return st.view.checkRevoked()
	}
	return nil
}

// PagedView implements Backend: the read view of s. For a snapshot opened
// by [Graph.BeginRead] it is the snapshot's one shared view (its lifetime is
// s's). For another non-nil snapshot (one built by NewSnapshot
// elsewhere) it is a fresh view at s's instant that owns no horizon slot and
// detects no revocation: its reader must hold the instant registered by
// other means. For a nil s it returns nil: a view of "the newest state" would
// read unregistered in the horizon, which purge may overtake, so the callers
// that hold only the graph keep their old-engine path until they carry a
// snapshot (NOTE on task 3434 for task 3450).
func (g *Graph[N, W]) PagedView(s *Snapshot) any {
	if s == nil {
		return nil
	}
	if st, ok := s.BackendState().(*readState[N, W]); ok {
		return &st.view
	}
	return &ReadView[N, W]{g: g, snap: mvcc.Snapshot{StartTS: s.StartTS()}, slot: -1}
}

// View implements graph.GraphV2: a view pinned at the newest committed state,
// released by its Close.
func (g *Graph[N, W]) View(ctx context.Context) (graph.View[N, W], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := g.usable(); err != nil {
		return nil, err
	}
	slot, s := g.pin()
	v := &ReadView[N, W]{g: g, slot: slot, owns: true}
	v.snap = s.WithEnd(&v.closed)
	return v, nil
}

// withRead runs fn on a view pinned for its duration.
func (g *Graph[N, W]) withRead(ctx context.Context, fn func(v *ReadView[N, W]) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.usable(); err != nil {
		return err
	}
	slot, s := g.pin()
	defer g.unpinAt(slot, s.StartTS)
	return fn(&ReadView[N, W]{g: g, snap: s, slot: -1})
}

// Order implements graph.GraphV2: the number of nodes at the newest committed
// state.
func (g *Graph[N, W]) Order(ctx context.Context) (n uint64, err error) {
	err = g.withRead(ctx, func(v *ReadView[N, W]) error {
		n, err = v.Order(ctx)
		return err
	})
	return n, err
}

// Size implements graph.GraphV2: the number of relationships at the newest
// committed state.
func (g *Graph[N, W]) Size(ctx context.Context) (n uint64, err error) {
	err = g.withRead(ctx, func(v *ReadView[N, W]) error {
		n, err = v.Size(ctx)
		return err
	})
	return n, err
}

// HasEdge implements graph.GraphV2: whether a relationship from src to dst
// exists at the newest committed state.
func (g *Graph[N, W]) HasEdge(ctx context.Context, src, dst N) (ok bool, err error) {
	err = g.withRead(ctx, func(v *ReadView[N, W]) error {
		ok, err = v.HasEdge(ctx, src, dst)
		return err
	})
	return ok, err
}

// AddNode implements graph.GraphV2: it creates the node keyed n when no node
// has that key, as one implicit single write ([Graph.implicitWrite]).
func (g *Graph[N, W]) AddNode(n N) error {
	ctx := context.Background()
	return g.implicitWrite(ctx, func(tx *Tx[N, W]) error {
		_, _, err := tx.MergeNode(ctx, n)
		return err
	})
}

// AddEdge implements graph.GraphV2: it creates both endpoints when missing
// and a relationship of [DefaultRelType] from src to dst with weight w, as
// one implicit single write ([Graph.implicitWrite]). Parallel relationships
// are allowed.
func (g *Graph[N, W]) AddEdge(src, dst N, w W) error {
	ctx := context.Background()
	return g.implicitWrite(ctx, func(tx *Tx[N, W]) error {
		s, _, err := tx.MergeNode(ctx, src)
		if err != nil {
			return err
		}
		d, _, err := tx.MergeNode(ctx, dst)
		if err != nil {
			return err
		}
		_, err = tx.CreateRel(ctx, s, d, DefaultRelType, w, nil)
		return err
	})
}

// RemoveEdge implements graph.GraphV2: it deletes one relationship from src
// to dst — the first in traversal order — when one exists, as one implicit
// single write ([Graph.implicitWrite]); it is a no-op otherwise.
func (g *Graph[N, W]) RemoveEdge(src, dst N) error {
	ctx := context.Background()
	return g.implicitWrite(ctx, func(tx *Tx[N, W]) error {
		s, ok, err := tx.NodeID(ctx, src)
		if err != nil || !ok {
			return err
		}
		d, ok, err := tx.NodeID(ctx, dst)
		if err != nil || !ok {
			return err
		}
		rel, found, err := tx.firstRel(ctx, s, d)
		if err != nil || !found {
			return err
		}
		return tx.DeleteRel(ctx, rel)
	})
}

// implicitWrite runs fn as [Graph.Update] does and runs it again on a fresh
// snapshot, paced by [mvcc.WaitTable.Backoff], when Update returns a
// serialization conflict the record layer reports without an
// [mvcc.Conflict], which Update cannot wait out: the dense adjacency store's
// when a node's adjacency kept changing form through all its retry attempts.
// Update itself re-runs at once a version committed after the attempt's
// snapshot, keeping the writer's place, and waits out an in-flight writer
// (tasks 3550, 3553), so an [mvcc.Conflict] it returns is final: a refusal by
// an explicit transaction still in flight, returned at once. It stops when fn
// commits or fails otherwise, when ctx ends, or once [mvcc.DefaultWaitBudget]
// has passed since the first attempt, returning the last refusal wrapped in
// [mvcc.ErrWaitBudgetExceeded] (the store is saturated on the objects fn
// writes; a caller asserting on outcomes must expect it under contention).
// The graph.GraphV2 writes use it: like the old engine's direct writes, a
// single write the caller cannot re-run itself does not surface a conflict a
// fresh snapshot cures (sprint decision 557, task 3477 NOTE 5115). Explicit
// transactions ([Graph.Begin]) are unchanged.
func (g *Graph[N, W]) implicitWrite(ctx context.Context, fn func(tx *Tx[N, W]) error) error {
	deadline := time.Now().Add(mvcc.DefaultWaitBudget)
	for attempt := 0; ; attempt++ {
		err := g.Update(ctx, fn)
		if err == nil || !errors.Is(err, mvcc.ErrSerializationConflict) || errors.Is(err, mvcc.ErrWaitBudgetExceeded) {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("%w: %w", mvcc.ErrWaitBudgetExceeded, err)
		}
		if c := (*mvcc.Conflict)(nil); errors.As(err, &c) {
			return err // final: Update already re-ran or waited out what it could
		}
		if berr := g.c.Waits.Backoff(ctx, attempt); berr != nil {
			return errors.Join(err, berr)
		}
	}
}

// Begin starts an explicit write transaction: its snapshot is taken now and
// it writes until [Tx.Commit] or [Tx.Rollback], one of which the caller must call. A
// further call does nothing, so `defer tx.Rollback(ctx)` is a safe way to end it on every path. A writer it blocks is refused at once rather than parked
// (mvcc.CommitStatus.MayWait): an explicit transaction may run caller code
// across round-trips.
//
// Begin itself never waits for write admission; the transaction's first write
// takes a slot (admission.go, D618), waiting in arrival order while the
// admission limit of write transactions is alive, bounded by that write's
// context, and keeps it until Commit or Rollback. A read-only transaction
// takes none. Once no write transaction has ended for [DefaultAdmissionWait] the
// write is refused with [ErrNoWriteSlot]; the transaction can go on.
func (g *Graph[N, W]) Begin(ctx context.Context) (*Tx[N, W], error) {
	return g.begin(ctx, 0, mvcc.WaitQueue{})
}

// budgetShared returns the shared part of b, 0 for none.
func budgetShared(b *memtrack.Budget) int64 {
	if b == nil {
		return 0
	}
	return b.Shared()
}

// begin starts a transaction, on pooled working memory, with txid flags and the
// wait queue it inherited. A bounded transaction is admitted first
// ([admission]): it waits, in arrival order and bounded by ctx and
// [DefaultAdmissionWait], while the
// admission limit of write transactions is alive, so that excess writers hold
// no transaction and no statement memory while they wait. An explicit
// transaction is admitted at its first write instead ([Tx.prepareWrite],
// D618): it may stay read-only and may be held across round-trips.
func (g *Graph[N, W]) begin(ctx context.Context, flags uint64, inherited mvcc.WaitQueue) (*Tx[N, W], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := g.usable(); err != nil {
		return nil, err
	}
	bounded := flags&mvcc.BoundedTxBit != 0
	if bounded {
		if err := g.admit.acquire(ctx); err != nil {
			return nil, err
		}
	}
	w, ok := g.txPool.Get().(*txWork[N, W])
	if !ok {
		w = newTxWork(g)
	}
	t := &Tx[N, W]{g: g, txWork: w}
	t.admitted = bounded
	t.start(flags, inherited)
	return t, nil
}

// Update runs fn in a bounded write transaction and commits it, re-running
// fn when the transaction was refused by a writer it may wait out (the write
// loop of task 3426): end the attempt; when mvcc.CommitStatus.MayWait allows
// it, wait for the blocker (mvcc.WaitTable.Wait) — or pace with Backoff for a
// version being withdrawn — and run again; when the refusal is a version
// committed after the attempt's snapshot, run again at once, keeping the
// writer's place ([Graph.UpdateTS], tasks 3550, 3553); all within
// mvcc.DefaultWaitBudget, after which the refusal is returned wrapped in
// mvcc.ErrWaitBudgetExceeded. Any
// other error of fn or of the commit is returned after the rollback. A panic of
// fn rolls the transaction back and goes on to the caller. fn must
// not use tx after it returns and must be safe to run more than once.
//
// A commit is returned only once it is visible to new snapshots — once every
// commit below its timestamp has been published too ([Graph.AwaitVisible]) —
// so the caller's next operation sees it without waiting itself (sprint
// decision D577).
//
// Each attempt is admitted before its transaction is taken (admission.go,
// D613/D617): while the admission limit of write transactions is alive it
// waits, in arrival order, until a slot frees or ctx ends, and fails with
// [ErrNoWriteSlot] once no write transaction has ended for
// [DefaultAdmissionWait]. Once the attempt has committed ctx no longer matters: Update
// finishes the visibility wait and returns nil. An error that stands for a committed
// transaction wraps [ErrCommitted], such as that of a schema change that committed and
// could not be put in force ([Graph.UpdateTS] reports its timestamp), and one that may
// stand for one wraps [ErrCommitUnknown]. After every other error nothing is stored.
func (g *Graph[N, W]) Update(ctx context.Context, fn func(tx *Tx[N, W]) error) error {
	_, err := g.UpdateTS(ctx, fn)
	return err
}

// UpdateTS is [Graph.Update] returning the commit timestamp of the attempt
// that committed ([Tx.CommitTS]): 0 when that attempt wrote nothing or when
// an error is returned before any commit was published.
//
// A writer keeps its place until it commits or gives up (tasks 3550, 3553):
//
//   - refused by a version committed after its snapshot, it runs again at
//     once — it never retries blind after a backoff — holding a hand-off
//     token ([mvcc.WaitTable.HoldHandoff]) so that fresh writers defer to its
//     attempt for the adaptive limit ([mvcc.WaitTable.DeferLimit]);
//   - woken by a hand-off ([mvcc.WaitTable.HandOff]), it keeps that token and
//     the queue it inherited across such re-runs;
//   - refused by a writer still in flight, it retires its token and waits at
//     the head of that writer's queue ([mvcc.WaitTable.WaitAhead]).
//
// Every attempt run while holding a token is timed into the adaptive limit
// ([mvcc.WaitTable.ObserveHandoff]). Once mvcc.DefaultWaitBudget has passed,
// a refusal is returned wrapped in [mvcc.ErrWaitBudgetExceeded].
func (g *Graph[N, W]) UpdateTS(ctx context.Context, fn func(tx *Tx[N, W]) error) (uint64, error) {
	g.c.Waits.YieldToHandoffs()
	deadline := time.Now().Add(mvcc.DefaultWaitBudget)
	var (
		queue mvcc.WaitQueue // the writers queued behind this one, owned by it
		owed  bool           // it holds a hand-off token (mvcc.WaitTable.HandoffDone)
		ahead bool           // it keeps its place: woken, or refused (tasks 3550, 3553)
	)
	// On every return, panic included (a commit path calls the store's
	// metrics backend, D653): the queue is handed on and the token retired,
	// so no waiter is stranded and no later writer yields to a hand-off that
	// never comes.
	defer func() {
		g.c.Waits.HandOff(queue)
		if owed {
			g.c.Waits.HandoffDone()
		}
	}()
	for attempt := 0; ; attempt++ {
		// The attempt consumes the queue: it enters its bounded transaction
		// with it, which hands it on when it ends; an attempt of a writer
		// that keeps its place returns what it held into queue instead.
		in := queue
		queue = mvcc.WaitQueue{}
		var keep *mvcc.WaitQueue
		if ahead {
			keep = &queue
		}
		start := time.Now()
		ts, err := g.attempt(ctx, fn, in, keep)
		if owed {
			// The attempt fresh writers deferred to: its duration sets how
			// long they defer next time (task 3553).
			g.c.Waits.ObserveHandoff(time.Since(start))
		}
		if err == nil || ts != 0 {
			// Committed: a schema-apply error after the publish is returned
			// with the timestamp, never re-run. The commit is returned only
			// once a new snapshot sees it (D577).
			if ts != 0 {
				// ctx no longer counts: an error would tell the caller that a
				// committed transaction failed, and a retry would apply it
				// twice (rmp #4002). The wait ends once the earlier commits
				// have published or given up, which they do on their own.
				if werr := g.c.Clock.AwaitVisible(context.WithoutCancel(ctx), ts); werr != nil && err == nil {
					err = fmt.Errorf("paged: commit %d is durable but not yet visible: %w: %w", ts, ErrCommitted, werr)
				}
				g.acknowledged(ts)
			}
			return ts, err
		}
		var c *mvcc.Conflict
		if !errors.As(err, &c) {
			return 0, err
		}
		if !time.Now().Before(deadline) {
			return 0, fmt.Errorf("%w: %w", mvcc.ErrWaitBudgetExceeded, err)
		}
		if !g.c.Status.MayWait(c.HeadTS) {
			if g.ended(c.HeadTS) {
				// A version committed after this attempt's snapshot: the
				// writer runs again at once and keeps its place — its queue,
				// and a hand-off token fresh writers defer to (tasks 3550,
				// 3553).
				ahead = true
				if !owed {
					g.c.Waits.HoldHandoff()
					owed = true
				}
				continue
			}
			return 0, err // an explicit transaction still in flight
		}
		// Parked, the writer runs nothing: later writers need not defer to
		// it until a hand-off wakes it again.
		if owed {
			g.c.Waits.HandoffDone()
			owed = false
		}
		var (
			inherited   mvcc.WaitQueue
			retry, woke bool
			werr        error
		)
		if ahead {
			inherited, retry, woke, werr = g.c.Waits.WaitAhead(ctx, g.c.Status, c.HeadTS, deadline)
		} else {
			inherited, retry, woke, werr = g.c.Waits.Wait(ctx, g.c.Status, c.HeadTS, deadline)
		}
		queue = queue.Concat(inherited)
		if woke {
			owed, ahead = true, true
		}
		if werr != nil {
			return 0, werr
		}
		if !retry {
			if !time.Now().Before(deadline) {
				return 0, fmt.Errorf("%w: %w", mvcc.ErrWaitBudgetExceeded, err)
			}
			return 0, err // an explicit transaction still in flight
		}
		if c.HeadTS == mvcc.AbortedTS {
			if berr := g.c.Waits.Backoff(ctx, attempt); berr != nil {
				return 0, berr
			}
		}
	}
}

// ended reports whether the writer of stamp head has ended — a commit
// timestamp, or a transaction committed or aborted — so a refusal by its
// version is cured by a fresh snapshot rather than by a wait.
func (g *Graph[N, W]) ended(head uint64) bool {
	if head < mvcc.TxIDBase {
		return true
	}
	st, _ := g.c.Status.Resolve(head)
	return st == mvcc.StatusCommitted || st == mvcc.StatusAborted
}

// attempt runs fn once in a fresh bounded transaction and commits it, or
// rolls it back on fn's error or panic. It returns the commit timestamp
// ([Tx.CommitTS]). The transaction consumes inherited: it hands it on when
// it ends, or, with keep non-nil (a writer keeping its place, task 3550),
// moves into *keep the queue it holds when it does not commit.
func (g *Graph[N, W]) attempt(ctx context.Context, fn func(tx *Tx[N, W]) error, inherited mvcc.WaitQueue, keep *mvcc.WaitQueue) (uint64, error) {
	tx, err := g.begin(ctx, mvcc.ImplicitTxBit|mvcc.BoundedTxBit, inherited)
	if err != nil {
		if keep != nil {
			*keep = keep.Concat(inherited)
		} else {
			g.c.Waits.HandOff(inherited)
		}
		return 0, err
	}
	tx.keepQ = keep
	returned := false
	defer func() {
		if !returned {
			// fn panicked or ended the goroutine: nobody else holds tx. The
			// panic goes on to the caller (rmp #4012). A rollback error is the
			// store's own failure, reported by its next use.
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()
	err = fn(tx)
	returned = true
	if err != nil {
		return 0, g.stopIfFatal(errors.Join(err, tx.Rollback(context.WithoutCancel(ctx))))
	}
	settled := false
	defer func() {
		if !settled { // a panic behind the commit: the caller learns of the commit all the same
			tx.awaitVisible(ctx)
		}
	}()
	ts, err := tx.commit(ctx)
	settled = true
	if ts == 0 && err == nil {
		tx.awaitVisible(ctx) // it changed nothing: for what it read
	}
	return ts, err
}

// AwaitVisible blocks until every commit at or below ts is visible — until a
// snapshot taken next observes it — or until ctx finishes, and returns ctx's
// error then. A ts of 0, or one the frontier has passed, returns at once
// after one atomic load. It implements BackendFrontier: an lpg.Session
// over this graph waits here for its own commits (read-your-own-writes)
// before its next operation takes a snapshot.
//
// Safe for concurrent use.
func (g *Graph[N, W]) AwaitVisible(ctx context.Context, ts uint64) error {
	return g.c.Clock.AwaitVisible(ctx, ts)
}

// acknowledged notes the commit at ts, which is visible, for [Graph.LastAcknowledged].
func (g *Graph[N, W]) acknowledged(ts uint64) { raise(&g.acked, ts) }

// raise makes a at least ts.
func raise(a *atomic.Uint64, ts uint64) {
	for {
		cur := a.Load()
		if ts <= cur || a.CompareAndSwap(cur, ts) {
			return
		}
	}
}

// LastAcknowledged returns the timestamp of the newest commit whose caller was told of it, that a
// transaction which changed nothing may have read before it ended, or that the open found. It
// names a commit and no abandoned timestamp, so a later open of a durable store finds one at
// least as new. Safe for concurrent use.
func (g *Graph[N, W]) LastAcknowledged() uint64 { return g.acked.Load() }
