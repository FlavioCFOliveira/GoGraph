package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Free-id trees and the durable side of the dense id allocators (sprint 382
// task 3436; docs/storage-format-v1.md §5.2, §5.4, §12.9, §15.6; decision D5b).
//
// FREE_NODE_IDS (tree 10) and FREE_REL_IDS (tree 11) are FIXED WORDS trees,
// key `id >> 6` (one u64 word), value a u64 bitset whose bit `id & 63` is set
// when the id is free. An entry whose bitset is zero is deleted, so every
// entry has a set bit. Three writers change an entry:
//
//   - purge sets a bit in the PURGE REMOVE record that clears the record's
//     slot ([SlotPurger]), once the deleting transaction's commit timestamp
//     is at or below the horizon;
//   - allocation clears bits in a redo-only SYS ID_TAKE record
//     ([IDLog.TakeFree]) before it hands the ids out;
//   - Close and migration set the bits of ids that were never live in SYS
//     ID_RETURN records ([IDLog.ReturnFree]).
//
// The B+tree offers no compare-and-swap write, so each read-modify-write of an
// entry runs under one of freeIDStripes mutexes per id kind, chosen by the
// entry key, held from the read of the entry until its record is logged. No
// page latch is held when a stripe is taken, so stripes never form a cycle
// with the latch order (§15.1), and a taker or returner takes its WAL credits
// after its stripe, so no stripe waiter holds credits. Returned never-live ids are logged as SYS
// ID_RETURN (sysKind 8; storage format amendment, sprint 382 DECISION 542,
// task 3436), distinct from ID_TAKE; redo is generic over the blocks.

// freeIDStripes is the number of entry mutexes per id kind.
const freeIDStripes = 64

// freeIDKeyBytes and freeIDValueBytes are the entry shape of a free-id tree
// (§12.1: FIXED WORDS, key 8, W 16).
const (
	freeIDKeyBytes   = 8
	freeIDValueBytes = 8
)

// freeIDRecordCredits bounds one single-block SYS or PURGE record of a
// free-id leaf: a full-page image or an op stream of at most one page, its
// block reference, the record header, a short main data and the frame header.
const freeIDRecordCredits = pagefile.PageSize + 64 + wal.BlockRefBytes + wal.RecordHeaderBytes + 16 + wal.HeaderSizeV2

// ErrFreeIDState reports a free-id change that contradicts the tree: a bit
// set for an id that is already free, or cleared for one that is not. It
// wraps [ErrCorrupt]: the never-duplicate invariant of the id allocators
// would otherwise be broken.
var ErrFreeIDState = fmt.Errorf("%w: free-id bitset contradicts the change", ErrCorrupt)

// FreeIDsConfig configures [NewFreeIDs]. Every field is required.
//
// A FreeIDsConfig is a plain value; NewFreeIDs keeps the pointers.
type FreeIDsConfig struct {
	// Nodes and Rels are the opened trees FREE_NODE_IDS and FREE_REL_IDS
	// (btree.Directory.Open of btree.TreeFreeNodeIDs and
	// btree.TreeFreeRelIDs).
	Nodes, Rels *btree.Tree
	// Logger appends the records of the leaf changes.
	Logger *pagecache.PageLogger
	// WAL supplies the credits of each record, taken while no latch is held
	// (§15.1, 3390 C8).
	WAL *wal.Writer
}

// FreeIDs reads and changes the free-id trees (§12.9). It is the single
// writer path of the trees: every entry change goes through it, under the
// entry's stripe mutex.
//
// FreeIDs is safe for concurrent use by any number of goroutines. Writers of
// distinct entries share no lock unless their entries map to the same of the
// 64 stripes of their id kind.
type FreeIDs struct {
	trees   [2]*btree.Tree
	logger  *pagecache.PageLogger
	wal     *wal.Writer
	stripes [2][freeIDStripes]sync.Mutex
	loggers sync.Pool // *freeIDRecord

	taken, returned, released atomic.Uint64
}

// NewFreeIDs returns the free-id tree access over cfg. It fails with an
// error wrapping [ErrInvalidConfig] when a field is missing or a tree does
// not have the free-id shape.
func NewFreeIDs(cfg FreeIDsConfig) (*FreeIDs, error) {
	if cfg.Nodes == nil || cfg.Rels == nil || cfg.Logger == nil || cfg.WAL == nil {
		return nil, fmt.Errorf("%w: free-id trees need both trees, a page logger and a WAL writer", ErrInvalidConfig)
	}
	want, _ := btree.SystemDescriptor(btree.TreeFreeNodeIDs)
	if cfg.Nodes.Descriptor() != want || cfg.Rels.Descriptor() != want {
		return nil, fmt.Errorf("%w: free-id tree shape %+v", ErrInvalidConfig, cfg.Nodes.Descriptor())
	}
	f := &FreeIDs{trees: [2]*btree.Tree{cfg.Nodes, cfg.Rels}, logger: cfg.Logger, wal: cfg.WAL}
	f.loggers.New = func() any { return new(freeIDRecord) }
	return f, nil
}

// kindIndex maps an id kind to its tree and stripe set.
func kindIndex(k pagefile.IDKind) (int, error) {
	switch k {
	case pagefile.IDNode:
		return 0, nil
	case pagefile.IDRel:
		return 1, nil
	}
	return 0, fmt.Errorf("%w: id kind %d", ErrInvalidConfig, k)
}

// lockEntry takes the stripe of entry of kind index ki and returns its unlock.
func (f *FreeIDs) lockEntry(ki int, entry uint64) *sync.Mutex {
	mu := &f.stripes[ki][entry%freeIDStripes]
	mu.Lock()
	return mu
}

// freeIDKey encodes entry as a FIXED WORDS key.
func freeIDKey(dst *[freeIDKeyBytes]byte, entry uint64) []byte {
	binary.LittleEndian.PutUint64(dst[:], entry)
	return dst[:]
}

// bitset reads entry's bitset (0 when absent). The caller holds the entry's
// stripe, so the value stays current until it logs its change.
func (f *FreeIDs) bitset(ctx context.Context, ki int, entry uint64) (uint64, bool, error) {
	var kb [freeIDKeyBytes]byte
	var vb [freeIDValueBytes]byte
	v, _, found, err := f.trees[ki].Get(ctx, freeIDKey(&kb, entry), vb[:0])
	if err != nil || !found {
		return 0, false, err
	}
	if len(v) != freeIDValueBytes {
		return 0, false, corrupt("free-id entry value is not one word")
	}
	set := binary.LittleEndian.Uint64(v)
	if set == 0 {
		return 0, false, corrupt("free-id entry with an empty bitset")
	}
	return set, true, nil
}

// write stores entry's new bitset (old, present) as the leaf change logged
// by lg: Insert when absent, Delete when it becomes zero, else Update. A merge
// error after a logged delete is returned: the change itself is durable.
func (f *FreeIDs) write(ctx context.Context, ki int, entry, old, next uint64, present bool, lg btree.Logger) error {
	var kb [freeIDKeyBytes]byte
	var vb [freeIDValueBytes]byte
	key := freeIDKey(&kb, entry)
	binary.LittleEndian.PutUint64(vb[:], next)
	t := f.trees[ki]
	switch {
	case next == old && present:
		return nil
	case next == 0:
		if !present {
			return nil
		}
		found, err := t.Delete(ctx, key, lg)
		if err == nil && !found {
			return corrupt("free-id entry vanished under its stripe")
		}
		return err
	case !present:
		return t.Insert(ctx, btree.Entry{Key: key, Value: vb[:]}, lg)
	}
	return t.Update(ctx, btree.Entry{Key: key, Value: vb[:]}, lg)
}

// freeIDRecord is the pooled logger of one single-block free-id record and
// its WAL credits.
type freeIDRecord struct {
	lg      btree.RecordLogger
	credits wal.Credits
}

// sysLogger returns a pooled single-block SYS logger of kind kind (ID_TAKE or
// ID_RETURN) holding credits for one record, taken now while the caller holds
// no latch. done must be called with it.
func (f *FreeIDs) sysLogger(ctx context.Context, kind wal.SysKind) (*freeIDRecord, error) {
	r, _ := f.loggers.Get().(*freeIDRecord)
	if r == nil {
		r = new(freeIDRecord)
	}
	if err := f.wal.AcquireCredits(ctx, &r.credits, freeIDRecordCredits); err != nil {
		f.loggers.Put(r)
		return nil, fmt.Errorf("record: free-id record credits: %w", err)
	}
	lg := &r.lg
	lg.Logger, lg.Credits, lg.TxID, lg.Type, lg.LSN = f.logger, &r.credits, 0, wal.RecSys, 0
	lg.Main = wal.AppendSysMain(lg.Main[:0], kind, nil)
	return r, nil
}

// done releases r's credits and returns it to the pool.
func (f *FreeIDs) done(r *freeIDRecord) {
	f.wal.ReleaseCredits(&r.credits)
	r.lg.Credits = nil
	f.loggers.Put(r)
}

// Take implements [IDLog.TakeFree] for kind; see pagefile.IDLog.
func (f *FreeIDs) Take(ctx context.Context, kind pagefile.IDKind, fromEntry uint64, maxIDs int, dst []uint64) ([]uint64, uint64, bool, error) {
	ki, err := kindIndex(kind)
	if err != nil {
		return dst, 0, false, err
	}
	if maxIDs < 1 || maxIDs > pagefile.FreeIDBits {
		return dst, 0, false, fmt.Errorf("%w: take of %d ids", ErrInvalidConfig, maxIDs)
	}
	from := fromEntry
	maxEntry := kind.MaxID() >> 6
	for from <= maxEntry {
		if err := ctx.Err(); err != nil {
			return dst, 0, false, err
		}
		entry, ok, err := f.firstEntry(ctx, ki, from)
		if err != nil || !ok {
			return dst, 0, false, err
		}
		ids, next, took, err := f.takeEntry(ctx, ki, entry, maxIDs, dst)
		if err != nil {
			return dst, 0, false, err
		}
		if took {
			return ids, next, true, nil
		}
		// Another taker emptied the entry between the seek and the stripe.
		from = entry + 1
	}
	return dst, 0, false, nil
}

// firstEntry returns the first entry key at or above from.
func (f *FreeIDs) firstEntry(ctx context.Context, ki int, from uint64) (uint64, bool, error) {
	var kb [freeIDKeyBytes]byte
	c := f.trees[ki].Seek(ctx, freeIDKey(&kb, from), nil)
	defer c.Close()
	if !c.Next() {
		return 0, false, c.Err()
	}
	if len(c.Key()) != freeIDKeyBytes {
		return 0, false, corrupt("free-id entry key is not one word")
	}
	return binary.LittleEndian.Uint64(c.Key()), true, nil
}

// FreeWord is one entry of a free-id tree: bit b of Bits is set when the id
// Entry<<6 | b is free (§12.9). It is a plain value.
type FreeWord struct {
	Entry, Bits uint64
}

// Words reads the entries of kind at or above entry from, ascending, into dst and
// returns how many there were; fewer than len(dst) means that there are no more.
//
// An id is free only when no snapshot can see a record under it: purge sets the bit
// once the delete is at or below the oldest snapshot, or for a rolled-back create, and
// an allocation clears it, durably, before the id is handed out. So a snapshot taken
// before the call sees no record under an id that Words reports free, whatever other
// transactions do meanwhile.
func (f *FreeIDs) Words(ctx context.Context, kind pagefile.IDKind, from uint64, dst []FreeWord) (int, error) {
	ki, err := kindIndex(kind)
	if err != nil {
		return 0, err
	}
	var kb [freeIDKeyBytes]byte
	c := f.trees[ki].Seek(ctx, freeIDKey(&kb, from), nil)
	defer c.Close()
	n := 0
	for n < len(dst) && c.Next() {
		if len(c.Key()) != freeIDKeyBytes || len(c.Value()) != freeIDValueBytes {
			return n, corrupt("free-id entry is not one key and one value word")
		}
		dst[n] = FreeWord{Entry: binary.LittleEndian.Uint64(c.Key()), Bits: binary.LittleEndian.Uint64(c.Value())}
		n++
	}
	return n, c.Err()
}

// takeEntry clears up to maxIDs lowest set bits of entry in one SYS ID_TAKE
// record and appends their ids to dst. took is false when the entry is empty
// by now.
func (f *FreeIDs) takeEntry(ctx context.Context, ki int, entry uint64, maxIDs int, dst []uint64) ([]uint64, uint64, bool, error) {
	// The stripe before the credits: no taker waits for a stripe while it
	// holds credits (the stripe/credit inversion of sprint 382 task 3484,
	// FINDINGs 5344 and 5362).
	mu := f.lockEntry(ki, entry)
	defer mu.Unlock()
	r, err := f.sysLogger(ctx, wal.SysIDTake)
	if err != nil {
		return dst, 0, false, err
	}
	defer f.done(r)
	set, present, err := f.bitset(ctx, ki, entry)
	if err != nil || !present {
		return dst, 0, false, err
	}
	take := set
	for n := bits.OnesCount64(take); n > maxIDs; n-- {
		take &^= 1 << (63 - bits.LeadingZeros64(take))
	}
	next := set &^ take
	if err := f.write(ctx, ki, entry, set, next, true, &r.lg); err != nil {
		return dst, 0, false, fmt.Errorf("record: take free ids of entry %d: %w", entry, err)
	}
	for m := take; m != 0; m &= m - 1 {
		dst = append(dst, entry<<6|uint64(bits.TrailingZeros64(m))) //nolint:gosec // G115: a bit index, 0..63
	}
	f.taken.Add(uint64(bits.OnesCount64(take))) //nolint:gosec // G115: a population count, 0..64
	if next != 0 {
		return dst, entry, true, nil
	}
	return dst, entry + 1, true, nil
}

// Return implements [IDLog.ReturnFree] for kind: ids, ascending, are set
// free, one SYS record per entry. A bit already set is [ErrFreeIDState].
func (f *FreeIDs) Return(ctx context.Context, kind pagefile.IDKind, ids []uint64) error {
	ki, err := kindIndex(kind)
	if err != nil {
		return err
	}
	maxID := kind.MaxID()
	for i, id := range ids {
		if id > maxID || (i > 0 && id <= ids[i-1]) {
			return fmt.Errorf("%w: returned %s ids not strictly ascending or out of range", ErrInvalidConfig, kind)
		}
	}
	for i := 0; i < len(ids); {
		entry := ids[i] >> 6
		var add uint64
		j := i
		for ; j < len(ids) && ids[j]>>6 == entry; j++ {
			add |= 1 << (ids[j] & 63)
		}
		if err := f.returnEntry(ctx, ki, entry, add); err != nil {
			return err
		}
		i = j
	}
	return nil
}

// returnEntry sets the bits add of entry in one SYS ID_RETURN record.
func (f *FreeIDs) returnEntry(ctx context.Context, ki int, entry, add uint64) error {
	mu := f.lockEntry(ki, entry) // before the credits, as in takeEntry
	defer mu.Unlock()
	r, err := f.sysLogger(ctx, wal.SysIDReturn)
	if err != nil {
		return err
	}
	defer f.done(r)
	set, present, err := f.bitset(ctx, ki, entry)
	if err != nil {
		return err
	}
	if set&add != 0 {
		return fmt.Errorf("%w: entry %d returns ids already free", ErrFreeIDState, entry)
	}
	if err := f.write(ctx, ki, entry, set, set|add, present, &r.lg); err != nil {
		return fmt.Errorf("record: return free ids of entry %d: %w", entry, err)
	}
	f.returned.Add(uint64(bits.OnesCount64(add))) //nolint:gosec // G115: a population count, 0..64
	return nil
}

// errNoFreeBit is the signal of a release whose bit is already set: the
// release was logged before (purge re-run after a crash).
var errNoFreeBit = errors.New("record: free bit already set")

// releaseNested sets the free bit of id inside a composite record: under the
// entry's stripe it reads the bitset and writes the new one through lg,
// whose LogLeaf builds and logs the whole record (the leaf change is its
// first block, §15.1: B+tree pages are latched before data pages). It returns
// errNoFreeBit, changing nothing, when the bit is already set.
func (f *FreeIDs) releaseNested(ctx context.Context, kind pagefile.IDKind, id uint64, lg btree.Logger) error {
	ki, err := kindIndex(kind)
	if err != nil {
		return err
	}
	if id > kind.MaxID() {
		return fmt.Errorf("%w: %s id %d out of range", ErrInvalidConfig, kind, id)
	}
	entry, bit := id>>6, uint64(1)<<(id&63)
	mu := f.lockEntry(ki, entry)
	defer mu.Unlock()
	set, present, err := f.bitset(ctx, ki, entry)
	if err != nil {
		return err
	}
	if set&bit != 0 {
		return errNoFreeBit
	}
	if err := f.write(ctx, ki, entry, set, set|bit, present, lg); err != nil {
		return err
	}
	f.released.Add(1)
	return nil
}

// IsFree reports whether id's free bit is set.
func (f *FreeIDs) IsFree(ctx context.Context, kind pagefile.IDKind, id uint64) (bool, error) {
	ki, err := kindIndex(kind)
	if err != nil {
		return false, err
	}
	set, _, err := f.bitset(ctx, ki, id>>6)
	return set&(1<<(id&63)) != 0, err
}

// FreeIDStats is a point-in-time view of [FreeIDs]. It is a plain value.
type FreeIDStats struct {
	// Taken counts ids cleared by ID_TAKE; Returned ids set by ReturnFree;
	// Released ids set by purge.
	Taken, Returned, Released uint64
}

// Stats returns the counters of f. It takes no lock.
func (f *FreeIDs) Stats() FreeIDStats {
	return FreeIDStats{Taken: f.taken.Load(), Returned: f.returned.Load(), Released: f.released.Load()}
}

// IDLogConfig configures [NewIDLog]. Every field is required.
//
// An IDLogConfig is a plain value; NewIDLog keeps the pointers.
type IDLogConfig struct {
	// Pager, Frames and Arena reach the meta pages of nodes.bin and
	// rels.bin.
	Pager  *pagecache.Pager
	Frames *pagecache.FrameTable
	Arena  *pagecache.Arena
	// Logger appends the META_SET records.
	Logger *pagecache.PageLogger
	// WAL supplies the credits of each record.
	WAL *wal.Writer
	// Free is the free-id tree access.
	Free *FreeIDs
}

// IDLog is the engine-layer implementation of [pagefile.IDLog]: the WAL
// records behind the dense id allocators of nodes and relationships (format
// §5.2, §5.4, §12.9; task 3416).
//
// IDLog is safe for concurrent use by any number of goroutines: high-water
// raises serialise on the meta page's exclusive latch, free-id changes on
// their entry's stripe ([FreeIDs]).
type IDLog struct {
	io     frameIO
	logger *pagecache.PageLogger
	wal    *wal.Writer
	free   *FreeIDs
	pool   sync.Pool // *metaScratch

	raises atomic.Uint64
}

// metaScratch is the per-call memory of one META_SET record.
type metaScratch struct {
	log     pagecache.LogBuffer
	ops     wal.OpBuffer
	main    []byte
	credits wal.Credits
	changes [1]pagecache.PageChange
}

// NewIDLog returns the id log over cfg. It fails with an error wrapping
// [ErrInvalidConfig] when a field is missing.
func NewIDLog(cfg IDLogConfig) (*IDLog, error) {
	if cfg.Pager == nil || cfg.Frames == nil || cfg.Arena == nil || cfg.Logger == nil || cfg.WAL == nil || cfg.Free == nil {
		return nil, fmt.Errorf("%w: id log needs a pager, frame table, arena, page logger, WAL writer and free-id trees", ErrInvalidConfig)
	}
	if cfg.Arena.PageSize() != pagefile.PageSize {
		return nil, fmt.Errorf("%w: arena page size %d is not %d", ErrInvalidConfig, cfg.Arena.PageSize(), pagefile.PageSize)
	}
	l := &IDLog{
		io:     frameIO{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena},
		logger: cfg.Logger,
		wal:    cfg.WAL,
		free:   cfg.Free,
	}
	l.pool.New = func() any { return new(metaScratch) }
	return l, nil
}

// RaiseHighWater implements [pagefile.IDLog]: meta slot idHighWater of kind's
// file becomes max(slot, hw) in one SYS META_SET record, under the meta
// page's exclusive latch. No record is appended when the slot is already at
// or above hw.
func (l *IDLog) RaiseHighWater(ctx context.Context, kind pagefile.IDKind, hw uint64) error {
	if !kind.Valid() {
		return fmt.Errorf("%w: id kind %d", ErrInvalidConfig, kind)
	}
	word, ok := pagefile.MetaSlotWord(pagefile.MetaSlotIDHighWater)
	if !ok {
		return fmt.Errorf("%w: meta slot %d", ErrInvalidConfig, pagefile.MetaSlotIDHighWater)
	}
	sc, _ := l.pool.Get().(*metaScratch)
	if sc == nil {
		sc = new(metaScratch)
	}
	defer l.pool.Put(sc)
	if err := l.wal.AcquireCredits(ctx, &sc.credits, freeIDRecordCredits); err != nil {
		return fmt.Errorf("record: high-water record credits: %w", err)
	}
	defer l.wal.ReleaseCredits(&sc.credits)

	fk := kind.FileKind()
	f, err := l.io.latchX(ctx, fk, pagefile.MetaPageNo)
	if err != nil {
		return err
	}
	defer l.io.frames.ExclusiveRelease(f)
	w := l.io.arena.Words(f)
	var hw4 [4]uint64
	for i := range hw4 {
		hw4[i] = atomic.LoadUint64(&w[i])
	}
	if h := pagefile.HeaderFromWords(hw4); h.Type != pagefile.PageTypeMeta {
		return &pagefile.CorruptError{File: fk, Page: pagefile.MetaPageNo, Reason: "meta page has another page type"}
	}
	if atomic.LoadUint64(&w[word]) >= hw {
		return nil
	}
	l.logger.BeginChange(f)
	atomic.StoreUint64(&w[word], hw)
	sc.ops.Reset()
	sc.ops.MetaSet(pagefile.MetaSlotIDHighWater, hw)
	ops, err := sc.ops.Bytes()
	if err != nil {
		return err
	}
	sc.main = wal.AppendSysMain(sc.main[:0], wal.SysMetaSet, nil)
	sc.changes[0] = pagecache.PageChange{Frame: f, Ops: ops}
	rec := pagecache.PageRecord{Type: wal.RecSys, Main: sc.main, Changes: sc.changes[:]}
	if _, err := l.logger.LogWith(&sc.credits, &sc.log, &rec); err != nil {
		// The frame holds a change the log does not: fail-stop, as
		// pagecache.PageLogger.Log requires.
		return fmt.Errorf("record: log %s high-water %d: %w", kind, hw, err)
	}
	l.raises.Add(1)
	return nil
}

// TakeFree implements [pagefile.IDLog].
func (l *IDLog) TakeFree(ctx context.Context, kind pagefile.IDKind, fromEntry uint64, maxIDs int, dst []uint64) ([]uint64, uint64, bool, error) {
	return l.free.Take(ctx, kind, fromEntry, maxIDs, dst)
}

// ReturnFree implements [pagefile.IDLog].
func (l *IDLog) ReturnFree(ctx context.Context, kind pagefile.IDKind, ids []uint64) error {
	return l.free.Return(ctx, kind, ids)
}

// Raises returns the number of META_SET records appended.
func (l *IDLog) Raises() uint64 { return l.raises.Load() }

var _ pagefile.IDLog = (*IDLog)(nil)
