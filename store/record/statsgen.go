package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Persisted planner statistics by generation swap (sprint 382 task 3443,
// sprint DECISION 545; docs/storage-format-v1.md §5.2, §10.3, §12.1, §12.8,
// §14.5, §15.7).
//
// A statistics set is the bundles of one generation: the STATS entries (tree
// id 9) keyed generation u64 BE ‖ labelID u32 BE ‖ propKeyID u32 BE. index.bin
// meta slot 5 names the current generation (0: nothing persisted). A refresh
// writes a whole new set under generation G+1 beside the current one, with
// redo-only SYS records only, then publishes it with ONE SYS META_SET record
// (G → G+1): before that record is durable a crash leaves G current, after it
// G+1. The replaced generation is then retired. Readers always see exactly one
// complete generation.
//
// Bundles above the inline bound are system chains of props.bin (SYS
// OVF_WRITE, no CHAINALLOC undo) owned by statsChainOwner(generation).
// props.bin meta slot 0 (statsPendingChain) names the head of the chain being
// written: each OVF_WRITE of a statistics chain moves it in the same record as
// the page's INIT and MAP_SET, and the SYS STATS_PUT record that inserts the
// referencing entry clears it in the same record as the leaf change. So every
// statistics chain page is, at every durable point, reachable from the slot or
// from a STATS entry, and nothing a crash interrupts is leaked.
//
// Retiring a non-current generation entry: its chain pages are marked RETIRED
// (SYS PAGE_RETIRE on props.bin SPACE_MAP pages, idempotent), then the entry
// is deleted (SYS STATS_PUT), then the pages go to the reclaimer, which frees
// them (RETIRED → FREE, SYS PAGE_FREE) once no registered reader began before
// their retirement. A RETIRED page keeps its content until it is freed.

// Statistics store constants.
const (
	// StatsKeyBytes is a STATS key: generation u64 BE, labelID u32 BE,
	// propKeyID u32 BE (§12.1).
	StatsKeyBytes = 16
	// StatsInlineMaxBytes is the largest bundle stored inline in its STATS
	// entry: BTreeMaxEntryBytes less the 8-byte entry header and the key
	// (§11.3, §12.8). A longer bundle is a VAL_CHAIN.
	StatsInlineMaxBytes = btree.MaxEntryBytes - 8 - StatsKeyBytes
	// MaxStatsGeneration is the largest generation id: the chain owner
	// keeps it below bit 56, clear of statsChainOwnerBit.
	MaxStatsGeneration = 1<<56 - 1
	// statsMetaSlotGeneration is the index.bin meta slot of the current
	// generation (§5.2).
	statsMetaSlotGeneration = 5
	// statsMetaSlotPending is the props.bin meta slot naming the head page of
	// the statistics chain being written, 0 when none (§5.2).
	statsMetaSlotPending = 0
	// statsChainOwnerBit marks the owner of a statistics chain (§10.3): no
	// other chain owner sets bit 61 (node and relationship ids are below
	// 2^56, tokens use kind<<32, schema 1<<40, user keys 1<<62).
	statsChainOwnerBit = 1 << 61
	// statsCleanupBatch bounds the entries one cleanup step reads before it
	// retires them.
	statsCleanupBatch = 128
	// statsRetireBatch bounds the pages one SYS PAGE_RETIRE record marks.
	statsRetireBatch = reclaimBatch
)

// Errors of the statistics store.
var (
	// ErrStatsSuperseded reports a [StatsStore.Read] during which a refresh
	// published a new generation: what was read may be incomplete, and the
	// caller discards it and reads again.
	ErrStatsSuperseded = errors.New("record: statistics generation replaced during the read")
	// ErrStatsCleanup reports a [StatsStore.Replace] that published its new
	// generation but could not retire the replaced one; the next Replace or
	// Recover retires it. The replacement itself is committed.
	ErrStatsCleanup = errors.New("record: statistics replaced, retirement of the old generation incomplete")
	// ErrStatsBundleBound reports a bundle above the caller's size bound.
	ErrStatsBundleBound = errors.New("record: statistics bundle exceeds its bound")
	// ErrStatsGenerationSpace reports a store whose generation id reached
	// [MaxStatsGeneration].
	ErrStatsGenerationSpace = errors.New("record: statistics generation ids exhausted")
)

// StatsBundle is one persisted statistics bundle: the encoded bundle v1
// (§12.8) of the (Label, Prop) pair. Data is borrowed: it is valid only for
// the call it is passed to.
//
// A StatsBundle is a plain value; it is not safe for concurrent mutation.
type StatsBundle struct {
	Data  []byte
	Label uint32
	Prop  uint32
}

// StatsStoreConfig configures [NewStatsStore]. Every field is required.
//
// A StatsStoreConfig is a plain value; NewStatsStore keeps the pointers, not
// the struct.
type StatsStoreConfig struct {
	// Dir is the B+tree directory of index.bin (tree STATS, created on first
	// open).
	Dir *btree.Directory
	// Chains writes and reads the bundles' chains (props.bin); its allocator
	// allocates them.
	Chains *ChainStore
	// Pager, Frames, Arena and Logger are the page cache serving index.bin
	// and props.bin.
	Pager  *pagecache.Pager
	Frames *pagecache.FrameTable
	Arena  *pagecache.Arena
	Logger *pagecache.PageLogger
	// WAL supplies every record's credits.
	WAL *wal.Writer
	// Reclaimer frees retired chain pages; it must hold the props.bin
	// allocator (a [PageReclaimer] configured with it).
	Reclaimer btree.Reclaimer
	// Horizon and Clock register readers, so a retired page is not freed
	// under a [StatsStore.Read].
	Horizon *mvcc.Horizon
	Clock   *mvcc.Clock
}

// StatsStore persists the planner statistics of one paged store by
// generation swap (see statsgen.go).
//
// StatsStore is safe for concurrent use by any number of goroutines.
// [StatsStore.Read] takes no lock: it registers in the horizon and detects a
// concurrent publication. [StatsStore.Replace] and [StatsStore.Recover]
// serialise on an internal semaphore whose wait honours ctx. The store
// assumes it is the only writer of the STATS tree, index.bin meta slot 5 and
// props.bin meta slot 0. It spawns no goroutine.
type StatsStore struct {
	env     sysEnv
	tree    *btree.Tree
	chains  *ChainStore
	reclaim btree.Reclaimer
	horizon *mvcc.Horizon
	clock   *mvcc.Clock
	sem     chan struct{} // capacity 1: serialises Replace and Recover
}

// NewStatsStore returns the statistics store over cfg, opening (creating it
// on first use) the STATS tree. It reads no bundle. It fails with an error
// wrapping [ErrInvalidConfig] for a nil cfg or a missing field.
func NewStatsStore(ctx context.Context, cfg *StatsStoreConfig) (*StatsStore, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil statistics store configuration", ErrInvalidConfig)
	}
	env := sysEnv{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena, logger: cfg.Logger, wal: cfg.WAL}
	if err := env.validate("statistics store"); err != nil {
		return nil, err
	}
	if cfg.Dir == nil || cfg.Chains == nil || cfg.Reclaimer == nil || cfg.Horizon == nil || cfg.Clock == nil {
		return nil, fmt.Errorf("%w: statistics store needs a B+tree directory, chain store, reclaimer, horizon and clock", ErrInvalidConfig)
	}
	tree, err := sysOpenTree(ctx, cfg.Dir, btree.TreeStats)
	if err != nil {
		return nil, err
	}
	return &StatsStore{
		env:     env,
		tree:    tree,
		chains:  cfg.Chains,
		reclaim: cfg.Reclaimer,
		horizon: cfg.Horizon,
		clock:   cfg.Clock,
		sem:     make(chan struct{}, 1),
	}, nil
}

// statsChainOwner returns the owner of the chains of generation gen.
func statsChainOwner(gen uint64) uint64 { return statsChainOwnerBit | gen }

// statsKey returns the STATS key of (gen, label, prop).
func statsKey(gen uint64, label, prop uint32) [StatsKeyBytes]byte {
	var k [StatsKeyBytes]byte
	binary.BigEndian.PutUint64(k[0:8], gen)
	binary.BigEndian.PutUint32(k[8:12], label)
	binary.BigEndian.PutUint32(k[12:16], prop)
	return k
}

// statsCorrupt returns the corruption error of a STATS entry.
func statsCorrupt(reason string) error {
	return &pagefile.CorruptError{File: pagefile.FileKindIndex, Reason: "STATS: " + reason}
}

// Generation returns the current generation id (0: nothing persisted). It
// reads index.bin's meta page.
func (s *StatsStore) Generation(ctx context.Context) (uint64, error) {
	var v [1]uint64
	if err := s.env.readMetaSlots(ctx, []int{statsMetaSlotGeneration}, v[:]); err != nil {
		return 0, err
	}
	if v[0] > MaxStatsGeneration {
		return 0, sysMetaCorrupt("statistics generation above its range")
	}
	return v[0], nil
}

// Read calls yield with every bundle of the current generation in ascending
// (label, prop) order; it stops at, and returns, yield's first error. A bundle
// whose encoded size exceeds maxBytes fails the read with an error wrapping
// [ErrStatsBundleBound], before its chain is read. When a refresh publishes a
// new generation during the read, Read returns an error wrapping
// [ErrStatsSuperseded] after its last yield: the bundles yielded may then be
// incomplete and the caller reads again.
//
// Read reads the STATS entries of one generation and their chains and nothing
// else. It registers in the horizon for its duration, so no page retired
// during it is freed before it returns; it takes no lock and never blocks a
// writer. Errors also include corruption (pagefile.ErrCorrupt), page-cache
// errors and ctx's error.
func (s *StatsStore) Read(ctx context.Context, maxBytes uint64, yield func(StatsBundle) error) error {
	// Register before reading the clock (mvcc.Horizon.EnterHolding): the
	// reclaimer then frees no page retired after this reader began.
	slot := s.horizon.EnterHolding()
	s.horizon.Publish(slot, s.clock.ReadTS())
	defer s.horizon.Leave(slot)
	gen, err := s.Generation(ctx)
	if err != nil {
		return err
	}
	if gen == 0 {
		return nil
	}
	lo, hi := statsKey(gen, 0, 0), statsKey(gen+1, 0, 0)
	cur := s.tree.Seek(ctx, lo[:], hi[:])
	defer cur.Close()
	owner := statsChainOwner(gen)
	var buf []byte
	for cur.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		k := cur.Key()
		if len(k) != StatsKeyBytes {
			return statsCorrupt("key of the wrong length")
		}
		b := StatsBundle{Label: binary.BigEndian.Uint32(k[8:12]), Prop: binary.BigEndian.Uint32(k[12:16])}
		v := cur.Value()
		switch cur.Flags() {
		case 0:
			if len(v) == 0 || len(v) > StatsInlineMaxBytes {
				return statsCorrupt("inline bundle length out of range")
			}
			if uint64(len(v)) > maxBytes {
				return fmt.Errorf("%w: bundle of %d bytes", ErrStatsBundleBound, len(v))
			}
			b.Data = v
		case btree.FlagValueChain:
			if len(v) != ChainRefBytes {
				return statsCorrupt("chain reference of the wrong length")
			}
			ref, err := DecodeChainRef(v)
			if err != nil {
				return err
			}
			if ref.Total <= StatsInlineMaxBytes {
				return statsCorrupt("chained bundle short enough to be inline")
			}
			if ref.Total > maxBytes {
				return fmt.Errorf("%w: bundle of %d bytes", ErrStatsBundleBound, ref.Total)
			}
			if buf, err = s.chains.ReadChain(ctx, ref, owner, buf[:0]); err != nil {
				return err
			}
			b.Data = buf
		default:
			return statsCorrupt("entry flags not 0 or VAL_CHAIN")
		}
		if err := yield(b); err != nil {
			return err
		}
	}
	if err := cur.Err(); err != nil {
		return err
	}
	now, err := s.Generation(ctx)
	if err != nil {
		return err
	}
	if now != gen {
		return fmt.Errorf("%w: generation %d became %d", ErrStatsSuperseded, gen, now)
	}
	return nil
}

// Replace replaces the persisted statistics set with bundles, in one
// generation swap: it first retires every generation but the current one (the
// leftovers of a failed or crashed refresh), writes every bundle under the
// next generation, publishes it with one SYS META_SET record, then retires the
// replaced generation. bundles must yield each (label, prop) pair at most once
// and each bundle non-empty; its first error stops the write.
//
// Atomicity: a failure or crash before the META_SET record leaves the previous
// set current and the partial new one reclaimable (it is retired by the next
// Replace or Recover); once that record is durable the new set is current.
// Durability: Replace forces the WAL past the META_SET record before it
// retires the replaced generation, so a nil return or an error wrapping
// [ErrStatsCleanup] means the new set survives a crash. An error wrapping
// [ErrStatsCleanup] means the new set is current and only the retirement of
// the replaced one is pending. A failure of that WAL force poisons the log and
// stops the store: which set recovery finds current is then undetermined.
// Every other error leaves the previous set current.
//
// Replace spawns no goroutine; it waits on the store's semaphore and on WAL
// credits honouring ctx, and on one WAL group fsync that does not honour ctx
// (the published record cannot be withdrawn). It reads the STATS entries of the non-current
// generations and their chains, and writes one SYS record per inline bundle,
// one per chain page plus one per chained bundle, one META_SET, and per
// retired entry one PAGE_RETIRE per space-map page plus one delete.
func (s *StatsStore) Replace(ctx context.Context, bundles iter.Seq2[StatsBundle, error]) error {
	if err := s.acquire(ctx); err != nil {
		return err
	}
	defer s.release()
	cur, err := s.Generation(ctx)
	if err != nil {
		return err
	}
	if err := s.retireAllBut(ctx, cur); err != nil {
		return err
	}
	if cur == MaxStatsGeneration {
		return ErrStatsGenerationSpace
	}
	next := cur + 1
	var werr error
	for b, err := range bundles {
		if err != nil {
			werr = err
			break
		}
		if werr = ctx.Err(); werr != nil {
			break
		}
		if werr = s.put(ctx, next, b); werr != nil {
			break
		}
	}
	if werr == nil {
		werr = s.env.logMetaSet(ctx, statsMetaSlotGeneration, cur, next)
	}
	if werr != nil {
		// The partial generation is not current; retire it now when
		// possible, else the next Replace or Recover does.
		return errors.Join(werr, s.retireAllBut(ctx, cur))
	}
	// Force the log past the META_SET record before reporting success
	// (sprint DECISION 559): the records are redo-only and nothing else
	// forces them, so without this a crash after a successful return would
	// reopen with generation cur. InsertPos, read after the append, is at or
	// past the record's LSN, so SyncGroup's one group fsync covers it (and at
	// most later frames of concurrent appenders). SyncGroup does not take ctx
	// on purpose, as on the commit path: the record is in the log buffer and
	// cannot be withdrawn, so abandoning the wait would report a failure for
	// a generation that may still become durable. A failure poisons the
	// writer; the store fail-stops and recovery decides which generation is
	// current.
	if err := s.env.wal.SyncGroup(s.env.wal.InsertPos()); err != nil {
		return fmt.Errorf("record: statistics generation %d not durable: %w", next, err)
	}
	if err := s.retireAllBut(ctx, next); err != nil {
		return fmt.Errorf("%w: %w", ErrStatsCleanup, err)
	}
	return nil
}

// Recover retires every non-current generation and the pending chain a crash
// left behind. The engine calls it once at open, after recovery redo and
// btree.Directory.ResumeReleases and before PageReclaimer.Recover and
// PageReclaimer.Start: the RETIRED pages it walks are then still intact (the
// reclaimer frees nothing before Start), and PageReclaimer.Recover skips the
// pages Recover already handed over, which it would otherwise queue twice. It reads the meta
// slots, the STATS entries of non-current generations and their chains —
// nothing when the last refresh completed.
func (s *StatsStore) Recover(ctx context.Context) error {
	if err := s.acquire(ctx); err != nil {
		return err
	}
	defer s.release()
	cur, err := s.Generation(ctx)
	if err != nil {
		return err
	}
	return s.retireAllBut(ctx, cur)
}

// acquire takes the store's semaphore, honouring ctx.
func (s *StatsStore) acquire(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// release returns the semaphore.
func (s *StatsStore) release() { <-s.sem }

// put writes bundle b of generation gen: inline in its entry, or as a chain
// followed by the entry that references it.
func (s *StatsStore) put(ctx context.Context, gen uint64, b StatsBundle) error {
	n := len(b.Data)
	if n == 0 || uint64(n) > MaxValueBytes {
		return invalid("statistics bundle length out of range")
	}
	key := statsKey(gen, b.Label, b.Prop)
	var cr wal.Credits
	if n <= StatsInlineMaxBytes {
		if err := s.env.wal.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
			return err
		}
		defer s.env.wal.ReleaseCredits(&cr)
		lg := &btree.RecordLogger{Logger: s.env.logger, Credits: &cr, Main: wal.AppendSysMain(nil, wal.SysStatsPut, nil), Type: wal.RecSys}
		return s.insert(ctx, btree.Entry{Key: key[:], Value: b.Data}, lg)
	}
	ref, err := s.writeChain(ctx, gen, b.Data)
	if err != nil {
		return err
	}
	if err := s.env.wal.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
		return err
	}
	defer s.env.wal.ReleaseCredits(&cr)
	// Make props.bin's meta page resident while holding nothing (§15.1).
	if _, err := s.env.pager.Fault(ctx, pagefile.FileKindProps, pagefile.MetaPageNo); err != nil {
		return err
	}
	lg := &statsPutLog{
		ctx:     ctx,
		env:     &s.env,
		credits: &cr,
		head:    ref.Page(),
		main:    wal.AppendSysMain(nil, wal.SysStatsPut, nil),
	}
	val := AppendChainRef(make([]byte, 0, ChainRefBytes), ref)
	return s.insert(ctx, btree.Entry{Key: key[:], Value: val, Flags: btree.FlagValueChain}, lg)
}

// insert inserts e, mapping a duplicate key to an invalid-input error.
func (s *StatsStore) insert(ctx context.Context, e btree.Entry, lg btree.Logger) error {
	err := s.tree.Insert(ctx, e, lg)
	if errors.Is(err, btree.ErrKeyExists) {
		return invalid("statistics bundle of one (label, property) given twice")
	}
	return err
}

// statsPutLog is the [btree.Logger] of the SYS STATS_PUT record that inserts
// the entry of a chained bundle: the STATS leaf change, then props.bin meta
// slot 0 cleared from the chain's head page, in one record.
type statsPutLog struct {
	ctx     context.Context //nolint:containedctx // the btree.Logger callback carries the caller's ctx to the meta latch
	env     *sysEnv
	credits *wal.Credits
	main    []byte
	buf     pagecache.LogBuffer
	ops     wal.OpBuffer
	changes [2]pagecache.PageChange
	head    uint64
}

// HeldCredits implements [btree.CreditHolder].
func (l *statsPutLog) HeldCredits() *wal.Credits { return l.credits }

// LogLeaf implements [btree.Logger].
func (l *statsPutLog) LogLeaf(c pagecache.PageChange) error {
	me, mc, err := l.env.setMetaOf(l.ctx, pagefile.FileKindProps, statsMetaSlotPending, l.head, 0, &l.ops)
	if err != nil {
		return err
	}
	logged := false
	defer me.done(&logged)
	l.changes = [2]pagecache.PageChange{c, mc}
	rec := pagecache.PageRecord{Type: wal.RecSys, Main: l.main, Changes: l.changes[:]}
	_, err = l.env.logger.LogWith(l.credits, &l.buf, &rec)
	logged = err == nil
	l.changes = [2]pagecache.PageChange{}
	return err
}

// writeChain writes data as a system chain of generation gen, last page
// first, each page in one SYS OVF_WRITE record that also moves props.bin meta
// slot 0 to it (from 0 for the last page, then from the page written before),
// so the partial chain is reachable from the slot after every record.
func (s *StatsStore) writeChain(ctx context.Context, gen uint64, data []byte) (ChainRef, error) {
	total := uint64(len(data))
	owner := statsChainOwner(gen)
	cs := s.chains
	sc := cs.scratch()
	defer cs.pool.Put(sc)
	var meta wal.OpBuffer
	var next uint64
	for i := ChainPages(total); i > 0; i-- {
		start := (i - 1) * ChainPayloadBytes
		end := min(start+ChainPayloadBytes, total)
		var pageTotal uint64
		if i == 1 {
			pageTotal = total
		}
		payload := data[start:end]
		var cr wal.Credits
		if err := s.env.wal.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
			return ChainRef{}, err
		}
		// Make props.bin's meta page resident while holding nothing (§15.1).
		if _, err := s.env.pager.Fault(ctx, pagefile.FileKindProps, pagefile.MetaPageNo); err != nil {
			s.env.wal.ReleaseCredits(&cr)
			return ChainRef{}, err
		}
		prev := next
		page, err := cs.alloc.Alloc(ctx, 0, func(a pagefile.Allocation) error {
			return s.writeChainPage(ctx, sc, &meta, &cr, a, owner, prev, pageTotal, payload)
		})
		s.env.wal.ReleaseCredits(&cr)
		if err != nil {
			return ChainRef{}, err
		}
		next = page
	}
	ptr, ok := MakePagePtr(next, 0)
	if !ok {
		return ChainRef{}, chainCorrupt(next, "allocated page exceeds the PagePtr range")
	}
	return ChainRef{Ptr: ptr, Total: total}, nil
}

// writeChainPage is the allocator's apply step for one statistics chain
// page: bind and initialise the page, move props.bin meta slot 0 from next
// (the head written before; 0 for the first page written) to the page, mark
// the page ALLOCATED, and log the three in one SYS OVF_WRITE record. Latch
// order (§15.1): the new page, then the metadata pages ascending (meta page
// 1, then the SPACE_MAP page).
func (s *StatsStore) writeChainPage(ctx context.Context, sc *chainScratch, meta *wal.OpBuffer, cr *wal.Credits, a pagefile.Allocation, owner, next, total uint64, payload []byte) error {
	env := &s.env
	if _, err := env.pager.Fault(ctx, pagefile.FileKindProps, a.MapPage); err != nil {
		return err
	}
	f, err := env.pager.NewPage(ctx, pagefile.FileKindProps, a.Page)
	if err != nil {
		return err
	}
	defer env.frames.ExclusiveRelease(f)
	me, metaChange, err := env.setMetaOf(ctx, pagefile.FileKindProps, statsMetaSlotPending, next, a.Page, meta)
	if err != nil {
		return err
	}
	logged := false
	defer me.done(&logged)
	err = s.writeChainPageLocked(ctx, sc, cr, a, f, metaChange, owner, next, total, payload)
	logged = err == nil
	return err
}

// writeChainPageLocked finishes writeChainPage under the new page's and the
// meta page's exclusive latches; on error nothing was logged.
func (s *StatsStore) writeChainPageLocked(ctx context.Context, sc *chainScratch, cr *wal.Credits, a pagefile.Allocation, f uint32, metaChange pagecache.PageChange, owner, next, total uint64, payload []byte) error {
	env := &s.env
	mf, err := env.latchX(ctx, pagefile.FileKindProps, a.MapPage)
	if err != nil {
		return err
	}
	defer env.frames.ExclusiveRelease(mf)
	word, shift, ok := pagefile.SpaceMapField(a.PageInGroup)
	if !ok {
		return chainCorrupt(a.MapPage, "space-map field out of range")
	}
	mwords := env.arena.Words(mf)
	mw := atomic.LoadUint64(&mwords[word])
	if pagefile.SpaceCodeAt(mw, shift) != pagefile.SpaceFree {
		return chainCorrupt(a.MapPage, "allocated chain page is not FREE in the space map")
	}
	lower := encodeChainPage(sc, owner, next, total, payload)
	ops := &sc.ops
	ops[0].Reset()
	ops[0].Init(uint8(pagefile.PageTypeOverflow), owner, sc.page[pagefile.PageHeaderBytes:ChainHeaderBytes+len(payload)])
	ops[0].Hdr(lower, pagefile.PageSize, 0)
	chainOps, err := ops[0].Bytes()
	if err != nil {
		return err
	}
	ops[1].Reset()
	ops[1].MapSet(a.PageInGroup, uint8(pagefile.SpaceAllocated))
	mapOps, err := ops[1].Bytes()
	if err != nil {
		return err
	}

	// Apply: the chain page with atomic word stores (§1.3), then the
	// space-map field (its header words first when the page is still zero).
	env.logger.BeginChange(f)
	env.arena.StoreWords(f, 0, sc.words[:])
	env.logger.BeginChange(mf)
	var hw [4]uint64
	for i := range hw {
		hw[i] = atomic.LoadUint64(&mwords[i])
	}
	fresh := pagefile.HeaderFromWords(hw).Type == pagefile.PageTypeNone
	if fresh {
		h := pagefile.SpaceMapHeader(a.Group).Words()
		env.arena.StoreWords(mf, 1, h[1:])
	}
	atomic.StoreUint64(&mwords[word], pagefile.WithSpaceCode(mw, shift, pagefile.SpaceAllocated))

	sc.main = wal.AppendSysMain(sc.main[:0], wal.SysOvfWrite, nil)
	changes := sc.changes[:3]
	changes[0] = pagecache.PageChange{Frame: f, Ops: chainOps, WillInit: true}
	changes[1] = metaChange
	changes[2] = pagecache.PageChange{Frame: mf, Ops: mapOps}
	rec := pagecache.PageRecord{Type: wal.RecSys, Main: sc.main, Changes: changes}
	if _, err := env.logger.LogWith(cr, &sc.log, &rec); err != nil {
		// Restore the map frame to its logged state (the chain page is
		// unreachable: the allocator drops its reservation).
		atomic.StoreUint64(&mwords[word], mw)
		if fresh {
			env.arena.StoreWords(mf, 1, hw[1:])
		}
		return err
	}
	return nil
}

// retireAllBut retires the pending chain and every STATS entry whose
// generation is not keep. The caller holds the semaphore.
func (s *StatsStore) retireAllBut(ctx context.Context, keep uint64) error {
	if err := s.retirePending(ctx, keep); err != nil {
		return err
	}
	lo := statsKey(keep, 0, 0)
	if err := s.retireRange(ctx, keep, nil, lo[:]); err != nil {
		return err
	}
	if keep == MaxStatsGeneration {
		return nil
	}
	hi := statsKey(keep+1, 0, 0)
	return s.retireRange(ctx, keep, hi[:], nil)
}

// statsDoomed is one entry of a non-current generation read by a cleanup
// step.
type statsDoomed struct {
	ref     ChainRef
	key     [StatsKeyBytes]byte
	chained bool
}

// retireRange retires every STATS entry in [lo, hi), in steps of at most
// statsCleanupBatch entries read through a cursor closed before they are
// retired.
func (s *StatsStore) retireRange(ctx context.Context, keep uint64, lo, hi []byte) error {
	batch := make([]statsDoomed, 0, statsCleanupBatch)
	var pages []uint64
	for {
		batch = batch[:0]
		cur := s.tree.Seek(ctx, lo, hi)
		for len(batch) < statsCleanupBatch && cur.Next() {
			k := cur.Key()
			if len(k) != StatsKeyBytes {
				cur.Close()
				return statsCorrupt("key of the wrong length")
			}
			var d statsDoomed
			copy(d.key[:], k)
			if binary.BigEndian.Uint64(k[0:8]) == keep {
				cur.Close()
				return statsCorrupt("cleanup range holds the kept generation")
			}
			switch cur.Flags() {
			case 0:
			case btree.FlagValueChain:
				ref, err := DecodeChainRef(cur.Value())
				if err != nil {
					cur.Close()
					return err
				}
				d.ref, d.chained = ref, true
			default:
				cur.Close()
				return statsCorrupt("entry flags not 0 or VAL_CHAIN")
			}
			batch = append(batch, d)
		}
		err := cur.Err()
		cur.Close()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for i := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if pages, err = s.retireEntry(ctx, &batch[i], pages[:0]); err != nil {
				return err
			}
		}
	}
}

// retireEntry retires one entry: its chain pages RETIRED, the entry deleted,
// then the pages handed to the reclaimer. pages is scratch.
func (s *StatsStore) retireEntry(ctx context.Context, d *statsDoomed, pages []uint64) ([]uint64, error) {
	if d.chained {
		gen := binary.BigEndian.Uint64(d.key[0:8])
		if gen > MaxStatsGeneration {
			return pages, statsCorrupt("generation above its range")
		}
		err := s.chains.WalkChain(ctx, d.ref, statsChainOwner(gen), func(p uint64) bool {
			pages = append(pages, p)
			return true
		})
		if err != nil {
			return pages, err
		}
		if err := s.retirePages(ctx, pages); err != nil {
			return pages, err
		}
	}
	var cr wal.Credits
	if err := s.env.wal.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
		return pages, err
	}
	lg := &btree.RecordLogger{Logger: s.env.logger, Credits: &cr, Main: wal.AppendSysMain(nil, wal.SysStatsPut, nil), Type: wal.RecSys}
	found, err := s.tree.Delete(ctx, d.key[:], lg)
	s.env.wal.ReleaseCredits(&cr)
	if err != nil {
		return pages, err
	}
	if !found {
		return pages, statsCorrupt("entry vanished during its retirement")
	}
	if len(pages) > 0 {
		s.reclaim.Retire(pagefile.FileKindProps, pages)
	}
	return pages, nil
}

// retirePending retires the chain props.bin meta slot 0 names, if any: its
// pages RETIRED, the slot cleared, then the pages handed to the reclaimer.
func (s *StatsStore) retirePending(ctx context.Context, keep uint64) error {
	var v [1]uint64
	if err := s.env.readMetaSlotsOf(ctx, pagefile.FileKindProps, []int{statsMetaSlotPending}, v[:]); err != nil {
		return err
	}
	head := v[0]
	if head == 0 {
		return nil
	}
	pages, err := s.walkPending(ctx, head, keep)
	if err != nil {
		return err
	}
	if err := s.retirePages(ctx, pages); err != nil {
		return err
	}
	if err := s.env.logMetaSetOf(ctx, pagefile.FileKindProps, statsMetaSlotPending, head, 0); err != nil {
		return err
	}
	s.reclaim.Retire(pagefile.FileKindProps, pages)
	return nil
}

// walkPending returns the pages of the partial chain starting at head: a
// suffix of a statistics chain, written last page first, so every page links
// to one already written and the last has nextPage 0. Each page must be an
// overflow page owned by a statistics chain of a generation other than keep,
// the same for every page; its hole must match a payload of at most one page.
// The walk is bounded by the file's extent and by the longest chain, which
// also ends a cyclic chain.
func (s *StatsStore) walkPending(ctx context.Context, head, keep uint64) ([]uint64, error) {
	cs := s.chains
	sc := cs.scratch()
	defer cs.pool.Put(sc)
	extent := cs.alloc.Extent()
	limit := min(extent, ChainPages(MaxValueBytes))
	var pages []uint64
	var owner uint64
	for page := head; page != 0; {
		if uint64(len(pages)) >= limit {
			return nil, chainCorrupt(head, "pending statistics chain longer than its bound")
		}
		if page >= extent || pagefile.IsReservedPage(pagefile.FileKindProps, page) {
			return nil, chainCorrupt(page, "pending statistics chain link outside the chain pages of props.bin")
		}
		if err := s.env.pager.ReadPage(ctx, pagefile.FileKindProps, page, &sc.words); err != nil {
			return nil, err
		}
		h := pagefile.HeaderFromWords([4]uint64(sc.words[:4]))
		switch {
		case h.Type != pagefile.PageTypeOverflow || h.FormatVersion != pagefile.PageFormatVersion:
			return nil, chainCorrupt(page, "pending statistics chain link to a page that is not an overflow page")
		case h.Owner&^uint64(MaxStatsGeneration) != statsChainOwnerBit || h.Owner == statsChainOwner(keep):
			return nil, chainCorrupt(page, "pending statistics chain page not owned by a non-current generation")
		case len(pages) > 0 && h.Owner != owner:
			return nil, chainCorrupt(page, "pending statistics chain pages of two generations")
		case int(h.Lower) < ChainHeaderBytes || int(h.Lower) > pagefile.PageSize || h.Upper != pagefile.PageSize || h.ItemCount != 0:
			return nil, chainCorrupt(page, "pending statistics chain page hole out of range")
		}
		owner = h.Owner
		pages = append(pages, page) // a cycle is caught by the length bound
		page = sc.words[chainNextOff/8]
	}
	return pages, nil
}

// retirePages marks pages of props.bin RETIRED in SYS PAGE_RETIRE records,
// one per space-map page and at most statsRetireBatch pages each; a page
// already RETIRED is skipped (a retirement a crash interrupted), any state
// but ALLOCATED or RETIRED is corruption.
func (s *StatsStore) retirePages(ctx context.Context, pages []uint64) error {
	sorted := slices.Clone(pages)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	for i := 0; i < len(sorted); {
		_, mp, _, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, sorted[i])
		if !ok {
			return chainCorrupt(sorted[i], "chain page outside the space map")
		}
		j := i + 1
		for j < len(sorted) && j-i < statsRetireBatch {
			if _, m, _, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, sorted[j]); m != mp {
				break
			}
			j++
		}
		if err := s.retireGroup(ctx, mp, sorted[i:j]); err != nil {
			return err
		}
		i = j
	}
	return nil
}

// retireGroup marks pages, all on SPACE_MAP page mp, RETIRED in one SYS
// PAGE_RETIRE record: credits first, then the map page's exclusive latch,
// every field checked before any change.
func (s *StatsStore) retireGroup(ctx context.Context, mp uint64, pages []uint64) error {
	env := &s.env
	var cr wal.Credits
	if err := env.wal.AcquireCredits(ctx, &cr, pageFreeCredits); err != nil {
		return err
	}
	defer env.wal.ReleaseCredits(&cr)
	mf, err := env.latchX(ctx, pagefile.FileKindProps, mp)
	if err != nil {
		return err
	}
	defer env.frames.ExclusiveRelease(mf)
	w := env.arena.Words(mf)
	change := pages[:0:0]
	for i, p := range pages {
		g, _, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, p)
		if i == 0 {
			if err := checkMapHeader(w, pagefile.FileKindProps, mp, g); err != nil {
				return err
			}
		}
		word, shift, ok := pagefile.SpaceMapField(idx)
		if !ok {
			return chainCorrupt(mp, "space-map field out of range")
		}
		switch pagefile.SpaceCodeAt(atomic.LoadUint64(&w[word]), shift) {
		case pagefile.SpaceAllocated:
			change = append(change, p)
		case pagefile.SpaceRetired:
		default:
			return chainCorrupt(p, "statistics chain page is not ALLOCATED in the space map")
		}
	}
	if len(change) == 0 {
		return nil
	}
	var ops wal.OpBuffer
	type saved struct {
		word int
		old  uint64
	}
	undo := make([]saved, 0, len(change))
	env.logger.BeginChange(mf)
	for _, p := range change {
		_, _, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, p)
		word, shift, _ := pagefile.SpaceMapField(idx)
		old := atomic.LoadUint64(&w[word])
		undo = append(undo, saved{word: word, old: old})
		atomic.StoreUint64(&w[word], pagefile.WithSpaceCode(old, shift, pagefile.SpaceRetired))
		ops.MapSet(idx, uint8(pagefile.SpaceRetired))
	}
	restore := func() {
		for i := len(undo) - 1; i >= 0; i-- {
			atomic.StoreUint64(&w[undo[i].word], undo[i].old)
		}
	}
	b, err := ops.Bytes()
	if err != nil {
		restore()
		return err
	}
	changes := [1]pagecache.PageChange{{Frame: mf, Ops: b}}
	rec := pagecache.PageRecord{Type: wal.RecSys, Main: wal.AppendSysMain(nil, wal.SysPageRetire, nil), Changes: changes[:]}
	var buf pagecache.LogBuffer
	if _, err := env.logger.LogWith(&cr, &buf, &rec); err != nil {
		restore()
		return fmt.Errorf("record: log statistics page retirement: %w", err)
	}
	return nil
}
