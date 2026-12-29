package count

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Bounds of the durable count store's RAM state (docs/storage-format-v1.md
// §15.9). UNMEASURED: to be confirmed by the benchmark tasks.
const (
	// CountDeltaLogMaxEntries bounds the RAM delta log of one counter: the
	// committed deltas kept to answer older snapshots exactly. When a counter
	// reaches it, its oldest deltas at or below the visible frontier are folded
	// into the RAM base, raising the counter's exact floor, and a snapshot older
	// than that floor declines to the exact path (§15.9). Deltas above the
	// visible frontier are never trimmed; they are bounded by the commits in
	// flight.
	CountDeltaLogMaxEntries = countStripes * stripeMaxEntries

	// countStripes is the number of per-stream stripes of one counter (3390
	// C16: deltas are published into striped cells, per writer stream). A
	// stripe is allocated on its first delta, so a cold counter holds one.
	countStripes = 8
	// stripeMaxEntries is the per-stripe share of CountDeltaLogMaxEntries.
	stripeMaxEntries = 1024
	// chunkEntries is the number of deltas of one log chunk. The first two
	// chunks of a stripe are smaller: most counters see a few deltas between
	// checkpoints, and a transaction can change hundreds of thousands of them
	// (rmp #4060).
	chunkEntries       = 64
	firstChunkEntries  = 2
	secondChunkEntries = 8
	// countShards is the number of shards of the counter index.
	countShards = 64

	// Memory charged to the account, approximating the Go heap each object
	// holds (memtrack's bound is approximate by design): a chunk is its entry
	// array plus its header ([chunk.bytes]); a stripe is its struct plus its first view; a cell
	// is its struct plus its map entry.
	chunkHeaderBytes = 48
	entryBytes       = 16
	chunkBytes       = chunkEntries*entryBytes + chunkHeaderBytes
	stripeBytes      = 128
	cellBytes        = 320
	// newCounterCharge is what the first delta of a counter allocates: a cell,
	// a stripe and a first chunk.
	newCounterCharge = cellBytes + stripeBytes + firstChunkEntries*entryBytes + chunkHeaderBytes
	// fullChunkCharges is the number of deltas of one transaction for which
	// [Counts.Prepare] also reserves a full chunk. A transaction that changes
	// more counters than that rarely meets more full stripes; [Counts.Apply]
	// reserves the rest or records it as overdraft.
	fullChunkCharges = 64

	// countValueBytes is the COUNTS value: count u64, lastChangeTS u64.
	countValueBytes = 16
	// foldCredits is the WAL credit of one COUNT_FOLD record: one leaf block,
	// image included, bounded by a WRITE record (§14.7).
	foldCredits = wal.MaxWriteRecordBytes + wal.PagedHeaderSize
)

// ErrInvalidCountsConfig reports a [CountsConfig] that misses a dependency or
// names a tree that is not the COUNTS tree.
var ErrInvalidCountsConfig = errors.New("count: invalid durable count store configuration")

// ErrCountInvariant reports a fold that would store a negative count: the sum
// of committed deltas at a consistent frontier is below zero, which only a
// defect or a corrupt store produces. It wraps pagefile.ErrCorrupt (fail-stop,
// §17).
var ErrCountInvariant = fmt.Errorf("%w: count store: negative folded count", pagefile.ErrCorrupt)

// errEvicted is the internal retry signal of an operation that reached a cell
// after its eviction.
var errEvicted = errors.New("count: cell evicted")

// corrupt returns a corruption error of the count store (§17).
func corrupt(format string, args ...any) error {
	return fmt.Errorf("%w: count store: %s", pagefile.ErrCorrupt, fmt.Sprintf(format, args...))
}

// logEntry is one committed delta of a counter.
type logEntry struct {
	ts    uint64
	delta int64
}

// chunk is a fixed block of a stripe's delta log. Entries [0, n) are
// immutable once n covers them: the writer stores the entry, then n, so a
// reader that loads n reads only published entries. sum and maxTS are the
// writer's bookkeeping, read and written only under the stripe's mutex.
type chunk struct {
	n     atomic.Int32
	sum   int64
	maxTS uint64
	e     []logEntry // of fixed length, in the same allocation
}

// newChunk returns an empty chunk of chunkEntries entries.
func newChunk() *chunk {
	b := new(struct {
		c chunk
		e [chunkEntries]logEntry
	})
	b.c.e = b.e[:]
	return &b.c
}

// newFirstChunk returns an empty chunk of firstChunkEntries entries.
func newFirstChunk() *chunk {
	b := new(struct {
		c chunk
		e [firstChunkEntries]logEntry
	})
	b.c.e = b.e[:]
	return &b.c
}

// newSecondChunk returns an empty chunk of secondChunkEntries entries.
func newSecondChunk() *chunk {
	b := new(struct {
		c chunk
		e [secondChunkEntries]logEntry
	})
	b.c.e = b.e[:]
	return &b.c
}

// bytes returns what c charges to the account.
func (c *chunk) bytes() int64 { return int64(len(c.e))*entryBytes + chunkHeaderBytes }

// stripeView is an immutable state of a stripe: base is the sum of every delta
// dropped from the log, floor the largest commit ts among them, chunks the log
// still held. A reader that loads one view and sums base plus the entries with
// ts <= s gets the stripe's value at s, provided s >= floor.
type stripeView struct {
	chunks []*chunk
	base   int64
	floor  uint64
}

// stripe is one writer-stream share of a counter's RAM log.
type stripe struct {
	view atomic.Pointer[stripeView]
	mu   sync.Mutex
	// tail is the chunk appends go to (nil: allocate one); live counts the
	// entries of view.chunks; small counts the smaller chunks the stripe has had,
	// up to two; evicted marks a stripe of an evicted cell. All four are
	// guarded by mu.
	tail    *chunk
	live    int
	small   uint8
	evicted bool
}

// diskState is a cell's view of its COUNTS entry.
type diskState struct {
	// base is the entry's count when the cell loaded it: the part of the
	// counter's history that is not in the cell's RAM log. floor is the
	// entry's lastChangeTS at that moment; a snapshot older than it cannot be
	// answered exactly.
	base  int64
	floor uint64
	// count and last are the entry as the latest fold left it; present
	// reports whether the entry exists in the tree.
	count   int64
	last    uint64
	present bool
}

// cell is the RAM state of one counter. Its value at snapshot s is
// disk.base + Σ stripes (view.base + Σ log entries with ts <= s); folding
// changes the disk entry but never that sum, because the cell's RAM log holds
// every delta published since the cell was created and disk.base none of them.
type cell struct {
	key     Key
	stripes [countStripes]atomic.Pointer[stripe]
	disk    atomic.Pointer[diskState]
	evicted atomic.Bool
	// mu guards stripe creation and eviction; loadMu guards loading disk,
	// folding and folded. Lock order: shard, mu, loadMu, stripe mutexes.
	mu     sync.Mutex
	loadMu sync.Mutex
	// folded is the RAM-relative value (Σ view.base + Σ entries) the disk
	// entry already includes.
	folded int64
}

// countShard is one shard of the counter index. m is read under mu's shared
// hold and changed under its exclusive hold.
type countShard struct {
	m  map[Key]*cell
	_  [cacheLine - 8]byte
	mu rbMutex
}

// CountsConfig configures a [Counts]. It is a plain value; [NewCounts] retains
// the objects it names, which it uses but does not own.
type CountsConfig struct {
	// Tree is the COUNTS system tree of index.bin (tree id 8, §12.1).
	Tree *btree.Tree
	// Logger appends the SYS COUNT_FOLD records of [Counts.Fold].
	Logger *pagecache.PageLogger
	// WAL is the paged write-ahead log Logger appends to; a fold takes its
	// WAL credits from it before it latches a page (§15.1).
	WAL *wal.Writer
	// Clock supplies the visible frontier and Horizon the oldest active
	// snapshot; together they decide which deltas the RAM log may drop.
	Clock   *mvcc.Clock
	Horizon *mvcc.Horizon
	// Account is the count store's memory account in the store's shared
	// budget (D17a): the RAM delta log and its cells are charged to it.
	Account *memtrack.Account
}

// CountsStats is a point-in-time utilisation sample of a [Counts]. It is a
// plain value, safe for concurrent use.
type CountsStats struct {
	// Cells is the number of counters held in RAM.
	Cells int64
	// Bytes is the memory charged to the account.
	Bytes int64
	// Declines counts reads that declined to the exact path.
	Declines uint64
	// Folds counts counter entries written by folds.
	Folds uint64
	// Evictions counts cells dropped from RAM after a complete fold.
	Evictions uint64
	// ForcedTrims counts trims that dropped deltas above the oldest active
	// snapshot because a counter reached CountDeltaLogMaxEntries.
	ForcedTrims uint64
	// Overdraft is the memory in use that the account refused (bytes a
	// publication needed beyond its prepared reservation).
	Overdraft int64
}

// Counts is the durable count store of the paged engine (task 3442, decisions
// D24, 3394 c4296/c4297, docs/storage-format-v1.md §12.7, §15.3, §15.7,
// §15.9): node, node-by-label, E, D, T, WIDE and dense DEGREE counters, each stored
// in the COUNTS B+tree as (count, lastChangeTS).
//
// # Protocol
//
//   - A transaction aggregates its changes in a [TxDeltas]. Before its COMMIT
//     record is appended, [Counts.Prepare] reserves the memory its publication
//     may need; the COMMIT record carries the deltas ([TxDeltas.AppendWAL]);
//     after the append and before the commit is published ([mvcc.Clock]
//     PublishCommit), [Counts.Apply] publishes them into the RAM log, which
//     cannot fail. A transaction that does not commit after Prepare calls
//     [Counts.Abandon].
//   - [Counts.Count] answers a counter at a snapshot exactly or declines:
//     count(s) = disk base + Σ RAM deltas with commit ts <= s, plus the
//     reader's own deltas. It declines only when the log was trimmed above s
//     (a snapshot older than the counter's exact floor), or for a D or T
//     counter of a label that a wide node carries (§12.7), and the caller then
//     takes the exact path (scan with visibility) (D24, §15.9).
//   - The checkpoint calls [Counts.Fold] after its barrier (§15.3 step 3):
//     every counter with unfolded deltas gets its entry rewritten in one SYS
//     COUNT_FOLD record, lastChangeTS being the largest commit ts folded into
//     it. [Counts.Trim] then drops the deltas no active snapshot needs and
//     evicts fully folded counters from RAM.
//   - Recovery calls [Counts.Replay] for every COMMIT record after redo (§15.7
//     step 6): a delta enters RAM iff its commit ts > the entry's
//     lastChangeTS, which makes replay exact once per counter even after a
//     crash in the middle of a fold.
//
// # Concurrency
//
// Counts is safe for concurrent use by any number of goroutines. Reads take no
// lock on the counter they read: they load immutable stripe views and the
// published length of each log chunk. Publication appends under the mutex of
// one of countStripes stripes per counter, chosen by the writer's undo stream,
// so concurrent committers of a hot counter spread over the stripes and
// nothing is latched in a write's critical section (3390 C16). The counter
// index is sharded, and its shared hold is striped per P. Fold and Trim
// serialise with each other; they hold a counter's stripe mutexes only to
// drop chunks or evict it. A dropped chunk is reused for a later append only
// after a grace period in which every reader that could hold it has finished
// (durable_reclaim.go); readers register in per-P slots and never wait.
// Counts spawns no goroutine.
type Counts struct {
	shards [countShards]countShard
	tokens sync.Pool
	// rcl reuses the chunks trims drop once no reader can hold them
	// (durable_reclaim.go).
	rcl *chunkReclaimer

	tree    *btree.Tree
	logger  *pagecache.PageLogger
	wal     *wal.Writer
	clock   *mvcc.Clock
	horizon *mvcc.Horizon
	acct    *memtrack.Account

	// maint serialises Fold and Trim and guards the buffers below.
	maint    sync.Mutex
	rec      btree.RecordLogger
	cellsBuf []*cell

	// wide is what is known of the WIDE counters ([Counts.narrowAt]).
	wide atomic.Uint32

	cells       atomic.Int64
	debt        atomic.Int64
	declines    atomic.Uint64
	folds       atomic.Uint64
	evictions   atomic.Uint64
	forcedTrims atomic.Uint64
}

// NewCounts returns the durable count store over cfg. It fails with
// ErrInvalidCountsConfig when a dependency is missing or cfg.Tree does not
// have the COUNTS shape (FIXED WORDS, key 24, entry 40).
func NewCounts(cfg CountsConfig) (*Counts, error) {
	if cfg.Tree == nil || cfg.Logger == nil || cfg.WAL == nil || cfg.Clock == nil || cfg.Horizon == nil || cfg.Account == nil {
		return nil, fmt.Errorf("%w: a dependency is nil", ErrInvalidCountsConfig)
	}
	want, _ := btree.SystemDescriptor(btree.TreeCounts)
	if cfg.Tree.Descriptor() != want {
		return nil, fmt.Errorf("%w: tree shape %+v is not the COUNTS shape %+v", ErrInvalidCountsConfig, cfg.Tree.Descriptor(), want)
	}
	c := &Counts{
		tree:    cfg.Tree,
		logger:  cfg.Logger,
		wal:     cfg.WAL,
		clock:   cfg.Clock,
		horizon: cfg.Horizon,
		acct:    cfg.Account,
	}
	c.tokens.New = func() any { return new(rbToken) }
	// One shared-hold slot per schedulable core, as Store does (New).
	slots := max(runtime.GOMAXPROCS(0), 1)
	for i := range c.shards {
		c.shards[i].m = make(map[Key]*cell)
		c.shards[i].mu = newRBMutex(slots, &c.tokens)
	}
	c.rcl = newChunkReclaimer(slots, &c.tokens)
	c.rec = btree.RecordLogger{
		Logger: cfg.Logger,
		Main:   wal.AppendSysMain(nil, wal.SysCountFold, nil),
		Type:   wal.RecSys,
	}
	return c, nil
}

// shardOf returns the index shard of k.
func (c *Counts) shardOf(k Key) *countShard {
	h := k[0]*0x9E3779B97F4A7C15 ^ k[1]*0xC2B2AE3D27D4EB4F ^ k[2]*0x165667B19E3779F9
	h ^= h >> 29
	return &c.shards[h&(countShards-1)]
}

// lookup returns k's cell, or nil.
func (c *Counts) lookup(k Key) *cell {
	cl, _ := c.lookupHint(k)
	return cl
}

// lookupHint is lookup that also returns the per-P slot the shard's shared
// hold used, or -1 when it took the fallback: a slot hint for
// [chunkReclaimer.pinAt] that spares a second token draw.
func (c *Counts) lookupHint(k Key) (*cell, int) {
	sh := c.shardOf(k)
	slot := sh.mu.rlock()
	cl := sh.m[k]
	sh.mu.runlock(slot)
	return cl, slot
}

// cellFor returns k's cell, creating it when absent; created reports a
// creation.
func (c *Counts) cellFor(k Key) (cl *cell, created bool) {
	if found := c.lookup(k); found != nil {
		return found, false
	}
	sh := c.shardOf(k)
	sh.mu.lock()
	if cl = sh.m[k]; cl == nil {
		cl = &cell{key: k}
		sh.m[k] = cl
		created = true
		c.cells.Add(1)
	}
	sh.mu.unlock()
	return cl, created
}

// stripeFor returns stripe i of cl, creating it when absent, and the bytes a
// creation charged; nil when cl was evicted.
func (cl *cell) stripeFor(i int) (*stripe, int64) {
	if st := cl.stripes[i].Load(); st != nil {
		return st, 0
	}
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if cl.evicted.Load() {
		return nil, 0
	}
	if st := cl.stripes[i].Load(); st != nil {
		return st, 0
	}
	st := new(stripe)
	st.view.Store(new(stripeView))
	cl.stripes[i].Store(st)
	return st, stripeBytes
}

// trimLimit returns the largest commit ts the RAM log may drop without
// declining any registered snapshot (the oldest active snapshot, capped at
// the visible frontier), and the visible frontier itself.
func (c *Counts) trimLimit() (limit, frontier uint64) {
	frontier = c.clock.ReadTS()
	return min(c.horizon.Oldest(frontier), frontier), frontier
}

// trimLocked drops the leading chunks of st whose deltas all have commit ts
// <= limit into the view's base, retires them to rcl, and returns the bytes
// freed. The caller holds st.mu. Only a prefix is dropped: chunks are in
// publication order, which follows commit order closely, so a chunk holding a
// newer delta delays the ones after it until a later trim.
func (st *stripe) trimLocked(limit uint64, rcl *chunkReclaimer) int64 {
	v := st.view.Load()
	base, floor := v.base, v.floor
	var freed int64
	i, dropped := 0, 0
	for i < len(v.chunks) {
		ch := v.chunks[i]
		if ch.maxTS > limit {
			break
		}
		base += ch.sum
		floor = max(floor, ch.maxTS)
		dropped += int(ch.n.Load())
		freed += ch.bytes()
		if ch == st.tail {
			st.tail = nil
		}
		i++
	}
	if i == 0 {
		return 0
	}
	st.view.Store(&stripeView{base: base, floor: floor, chunks: slices.Clone(v.chunks[i:])})
	// Retired only after the new view is published: the reclaimer's grace
	// period starts at the unlink (durable_reclaim.go).
	rcl.retire(v.chunks[:i])
	st.live -= dropped
	return freed
}

// append publishes one delta into st, whose mutex the caller holds, trimming
// the log first when its tail chunk is full. It returns the bytes allocated
// and the bytes freed.
func (c *Counts) appendLocked(st *stripe, ts uint64, delta int64) (charged, freed int64) {
	t := st.tail
	if t == nil || int(t.n.Load()) == len(t.e) {
		if t != nil {
			limit, frontier := c.trimLimit()
			freed += st.trimLocked(limit, c.rcl)
			if st.live >= stripeMaxEntries && frontier > limit {
				if f := st.trimLocked(frontier, c.rcl); f > 0 {
					freed += f
					c.forcedTrims.Add(1)
				}
			}
		}
		switch st.small {
		case 0:
			t = newFirstChunk()
			st.small++
		case 1:
			t = newSecondChunk()
			st.small++
		default:
			t = c.rcl.get()
		}
		charged += t.bytes()
		v := st.view.Load()
		chunks := make([]*chunk, len(v.chunks)+1)
		copy(chunks, v.chunks)
		chunks[len(v.chunks)] = t
		st.view.Store(&stripeView{base: v.base, floor: v.floor, chunks: chunks})
		st.tail = t
	}
	n := t.n.Load()
	t.e[n] = logEntry{ts: ts, delta: delta}
	t.sum += delta
	t.maxTS = max(t.maxTS, ts)
	t.n.Store(n + 1)
	st.live++
	return charged, freed
}

// release returns n bytes, settling any overdraft first.
func (c *Counts) release(n int64) {
	for n > 0 {
		d := c.debt.Load()
		if d <= 0 {
			break
		}
		p := min(d, n)
		if c.debt.CompareAndSwap(d, d-p) {
			n -= p
		}
	}
	if n > 0 {
		c.acct.Release(n)
	}
}

// Bind charges the memory of td to the count store's account from now on, until
// [TxDeltas.Reset]. td must be empty.
func (c *Counts) Bind(td *TxDeltas) { td.acct = c.acct }

// Prepare reserves, in the store's memory account, what publishing td can
// allocate. The transaction calls it before appending its COMMIT record, so
// that a refusal (memtrack.ErrPoolExhausted, wrapped) aborts it while nothing
// is durable. It returns td's own refusal ([TxDeltas.Err]) when it has one.
// Calling it again after td changed adjusts the reservation.
func (c *Counts) Prepare(td *TxDeltas) error {
	if err := td.Err(); err != nil {
		return err
	}
	n := int64(td.Len())
	need := n*newCounterCharge + min(n, fullChunkCharges)*chunkBytes
	switch {
	case need > td.reserved:
		if err := c.acct.Reserve(need - td.reserved); err != nil {
			return fmt.Errorf("count: reserving the count deltas of a commit: %w", err)
		}
	case need < td.reserved:
		c.release(td.reserved - need)
	}
	td.reserved = need
	return nil
}

// Abandon returns the reservation of a transaction that called Prepare and
// does not commit.
func (c *Counts) Abandon(td *TxDeltas) {
	c.release(td.reserved)
	td.reserved = 0
}

// Apply publishes the deltas of a committed transaction: commitTS is its
// commit timestamp and stream its undo stream (mvcc.TxIDStream), which picks
// the stripe of every counter it touches. The caller runs it after the COMMIT
// record carrying td is appended and before the commit is published
// (Clock.PublishCommit), so every commit at or below the visible frontier is
// in RAM: [Counts.Count] and [Counts.Fold] rely on it. Apply never fails and
// never waits on I/O; it consumes the reservation of [Counts.Prepare], and
// what it needs beyond it is reserved or, if refused, recorded as overdraft
// (CountsStats.Overdraft) rather than lost.
func (c *Counts) Apply(stream int, commitTS uint64, td *TxDeltas) {
	if td.wide {
		c.wide.Store(wideSome)
	}
	si := int(uint(stream) % countStripes)
	var charged, freed int64
	for i := range td.entries {
		e := &td.entries[i]
		if e.delta == 0 {
			continue
		}
		for {
			cl, created := c.cellFor(e.key)
			if created {
				charged += cellBytes
			}
			st, sc := cl.stripeFor(si)
			charged += sc
			if st == nil {
				continue // evicted between lookup and stripe creation
			}
			st.mu.Lock()
			if st.evicted {
				st.mu.Unlock()
				continue
			}
			ch, fr := c.appendLocked(st, commitTS, e.delta)
			st.mu.Unlock()
			charged += ch
			freed += fr
			break
		}
	}
	if short := charged - td.reserved; short > 0 {
		if err := c.acct.Reserve(short); err != nil {
			// The commit is durable: its deltas must be kept. The bytes are
			// recorded as overdraft and settled by the next releases.
			c.debt.Add(short)
		}
	} else if short < 0 {
		c.release(-short)
	}
	td.reserved = 0
	if freed > 0 {
		c.release(freed)
	}
}

// decodeValue decodes a COUNTS value (§12.7).
func decodeValue(v []byte) (count int64, last uint64, err error) {
	if len(v) != countValueBytes {
		return 0, 0, corrupt("COUNTS value of %d bytes", len(v))
	}
	n := binary.LittleEndian.Uint64(v[0:8])
	last = binary.LittleEndian.Uint64(v[8:16])
	if n > math.MaxInt64 {
		return 0, 0, corrupt("COUNTS count %d exceeds the signed range", n)
	}
	if last >= mvcc.TxIDBase {
		return 0, 0, corrupt("COUNTS lastChangeTS %#x is not a commit timestamp", last)
	}
	return int64(n), last, nil
}

// readDisk reads k's COUNTS entry; an absent entry is a zero count.
func (c *Counts) readDisk(ctx context.Context, k Key) (diskState, error) {
	kb := k.Bytes()
	var buf [countValueBytes]byte
	v, _, found, err := c.tree.Get(ctx, kb[:], buf[:0])
	if err != nil {
		return diskState{}, fmt.Errorf("count: reading counter %x: %w", kb, err)
	}
	if !found {
		return diskState{}, nil
	}
	n, last, err := decodeValue(v)
	if err != nil {
		return diskState{}, err
	}
	return diskState{base: n, floor: last, count: n, last: last, present: true}, nil
}

// loadDiskLocked returns cl's disk state, reading it on first use. The caller
// holds cl.loadMu.
func (c *Counts) loadDiskLocked(ctx context.Context, cl *cell) (*diskState, error) {
	if cl.evicted.Load() {
		return nil, errEvicted
	}
	if ds := cl.disk.Load(); ds != nil {
		return ds, nil
	}
	ds, err := c.readDisk(ctx, cl.key)
	if err != nil {
		return nil, err
	}
	p := &ds
	cl.disk.Store(p)
	return p, nil
}

// loadDisk returns cl's disk state, reading it on first use.
func (c *Counts) loadDisk(ctx context.Context, cl *cell) (*diskState, error) {
	if ds := cl.disk.Load(); ds != nil {
		return ds, nil
	}
	cl.loadMu.Lock()
	defer cl.loadMu.Unlock()
	return c.loadDiskLocked(ctx, cl)
}

// sumAt returns view v's value at snapshot s: base plus every published entry
// with commit ts <= s.
func sumAt(v *stripeView, s uint64) int64 {
	r := v.base
	for _, ch := range v.chunks {
		n := int(ch.n.Load())
		for i := range n {
			if e := &ch.e[i]; e.ts <= s {
				r += e.delta
			}
		}
	}
	return r
}

// sumStripes returns base plus every stripe's value of cl at snapshot s, or
// false when a stripe's log was trimmed above s. It pins the reclaimer for
// the whole read, on slot hint when it is one: no chunk of a view it loads is
// reused under it.
func (c *Counts) sumStripes(cl *cell, base int64, s uint64, hint int) (int64, bool) {
	p := c.rcl.pinAt(hint)
	defer c.rcl.unpin(p)
	r := base
	for i := range cl.stripes {
		st := cl.stripes[i].Load()
		if st == nil {
			continue
		}
		v := st.view.Load()
		if s < v.floor {
			return 0, false
		}
		r += sumAt(v, s)
	}
	return r, true
}

// Count returns counter k at the snapshot whose start timestamp is
// snapshotTS, plus own's delta of k (the reader transaction's uncommitted
// changes; nil for none), and true; or false when the count cannot be given
// exactly at that snapshot — its RAM log was trimmed above snapshotTS — and
// the caller must take the exact path (D24: counts are exact or nothing).
// A registered snapshot declines only after a forced trim
// (CountDeltaLogMaxEntries), or for a D or T counter of a label that a wide
// node carries at the snapshot, own's changes included: such a counter leaves
// the relationships of that node out (§12.7). Errors are page-cache and
// corruption errors of the COUNTS tree and ctx's error.
func (c *Counts) Count(ctx context.Context, k Key, snapshotTS uint64, own *TxDeltas) (int64, bool, error) {
	var labels []uint64
	switch k.Kind() {
	case CounterDegreeSum:
		labels = k[1:2]
	case CounterTriple:
		labels = k[1:3]
	default:
		return c.count(ctx, k, snapshotTS, own)
	}
	narrow, err := c.narrowAt(ctx, labels, snapshotTS, own)
	if err != nil {
		return 0, false, err
	}
	if !narrow {
		c.declines.Add(1)
		return 0, false, nil
	}
	return c.count(ctx, k, snapshotTS, own)
}

// What [Counts.wide] knows. It only ever moves away from wideUnknown, and from
// wideNone to wideSome.
const (
	wideUnknown uint32 = iota // nothing read or published since the store opened
	wideNone                  // no commit up to now made a wide node
	wideSome                  // there may be wide nodes: read the counters
)

// narrowAt reports that no wide node carries one of labels (label words of a
// [Key]) at snapshotTS, own's changes included. It is false when that cannot be
// told. In a store that never had a wide node it reads nothing but c.wide:
// [Counts.Apply] sets it before the commit of a wide node becomes visible.
func (c *Counts) narrowAt(ctx context.Context, labels []uint64, snapshotTS uint64, own *TxDeltas) (bool, error) {
	if c.wide.Load() == wideUnknown {
		// No delta of a WIDE counter was published or replayed, so the entry on
		// disk is the whole history. An Apply that runs meanwhile wins the swap.
		ds, err := c.readDisk(ctx, WideKey(AnyLabel))
		if err != nil {
			return false, err
		}
		state := wideNone
		if ds.present {
			state = wideSome
		}
		c.wide.CompareAndSwap(wideUnknown, state)
	}
	some := c.wide.Load() == wideSome
	if !some && (own == nil || !own.wide) {
		return true, nil
	}
	for _, l := range labels {
		k := Key{keyW0(CounterWide, 0, 0), l, 0}
		if !some {
			if own.Get(k) != 0 {
				return false, nil
			}
			continue
		}
		n, exact, err := c.count(ctx, k, snapshotTS, own)
		if err != nil || !exact || n != 0 {
			return false, err
		}
	}
	return true, nil
}

// count is [Counts.Count] of a counter that is complete by itself.
func (c *Counts) count(ctx context.Context, k Key, snapshotTS uint64, own *TxDeltas) (int64, bool, error) {
	for {
		cl, hint := c.lookupHint(k)
		if cl == nil {
			// No RAM state: every published delta of k is folded on disk.
			// A fold racing this read can only have folded deltas newer than
			// snapshotTS, which raise lastChangeTS above it and decline.
			ds, err := c.readDisk(ctx, k)
			if err != nil {
				return 0, false, err
			}
			if snapshotTS < ds.last {
				c.declines.Add(1)
				return 0, false, nil
			}
			return ds.count + own.Get(k), true, nil
		}
		ds, err := c.loadDisk(ctx, cl)
		if errors.Is(err, errEvicted) {
			continue
		}
		if err != nil {
			return 0, false, err
		}
		if snapshotTS < ds.floor {
			c.declines.Add(1)
			return 0, false, nil
		}
		r, ok := c.sumStripes(cl, ds.base, snapshotTS, hint)
		if !ok {
			c.declines.Add(1)
			return 0, false, nil
		}
		return r + own.Get(k), true, nil
	}
}

// Replay applies the count deltas of one COMMIT record during recovery (§15.7
// step 6), after redo has brought the COUNTS tree to its pre-crash state:
// a delta enters RAM iff the record's commit ts is above its entry's
// lastChangeTS. Replayed deltas are added to the RAM base of their counter
// directly: after recovery no snapshot older than the largest replayed commit
// exists, so no log is needed. Replay runs on one goroutine before the store
// opens; it fails with a corruption error for an invalid timestamp or key,
// and with tree and ctx errors. The memory the account refuses is recorded as
// overdraft, as by [Counts.Apply].
func (c *Counts) Replay(ctx context.Context, v wal.CommitView) error {
	ts := v.CommitTS()
	if ts == mvcc.FrozenTS || ts >= mvcc.TxIDBase {
		return corrupt("COMMIT timestamp %#x out of range", ts)
	}
	for i := range v.DeltaCount() {
		d, _ := v.Delta(i)
		k := KeyFromBytes(d.Key)
		if !k.Valid() {
			return corrupt("COMMIT %d carries an invalid counter key %x", ts, d.Key)
		}
		if d.Delta == 0 {
			continue
		}
		if k.Kind() == CounterWide {
			c.wide.Store(wideSome)
		}
		if err := c.replayDelta(ctx, k, ts, d.Delta); err != nil {
			return err
		}
	}
	return nil
}

// replayDelta applies one recovered delta.
func (c *Counts) replayDelta(ctx context.Context, k Key, ts uint64, delta int64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		cl, created := c.cellFor(k)
		var charge int64
		if created {
			charge += cellBytes
		}
		ds, err := c.loadDisk(ctx, cl)
		if errors.Is(err, errEvicted) {
			continue
		}
		if err != nil {
			return err
		}
		if ts <= ds.last {
			return nil
		}
		st, sc := cl.stripeFor(0)
		if st == nil {
			continue
		}
		charge += sc
		if charge > 0 {
			if err := c.acct.Reserve(charge); err != nil {
				// As in Apply: the commit is durable, and the open must not depend on
				// the memory of its deltas (rmp #4057).
				c.debt.Add(charge)
			}
		}
		st.mu.Lock()
		v := st.view.Load()
		st.view.Store(&stripeView{base: v.base + delta, floor: max(v.floor, ts), chunks: v.chunks})
		st.mu.Unlock()
		return nil
	}
}

// Stats returns a utilisation sample.
func (c *Counts) Stats() CountsStats {
	return CountsStats{
		Cells:       c.cells.Load(),
		Bytes:       c.acct.Used(),
		Declines:    c.declines.Load(),
		Folds:       c.folds.Load(),
		Evictions:   c.evictions.Load(),
		ForcedTrims: c.forcedTrims.Load(),
		Overdraft:   c.debt.Load(),
	}
}
