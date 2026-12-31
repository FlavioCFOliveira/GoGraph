package mvcc

// commitstatus.go — the commit-status table of the paged engine (sprint 382,
// rmp #3413, catalogue need N30).
//
// # Responsibility and boundaries
//
// The paged engine stamps every versioned record header with the writer's
// transaction id while it is in flight (storage format v1 §7.1). Pages are
// evictable and pointer-free, so the *CommitInfo the current engine keeps in
// each version cannot live there. This table is the RAM-only replacement: it
// maps a txid stamp to the transaction's state, and publishing a commit or an
// abort is one atomic store of one state word, so every stamp of the
// transaction flips together (undo design §3.1).
//
// It owns: the per-stream rings of entries, stream acquisition (which mints the
// txid, format §7.3), the per-stream txid sequences and their restart floor
// (invariant I5), the commit-ts index, and the memory those take, charged to a
// [memtrack.Account] at construction. It does not own: undo pages and the
// stream directory (store/undo), the WAL records that make each step durable,
// purge order and the horizon test of a committed entry (purge), waiting for a
// txid (the engine's wait table), or visibility itself ([Visible] and
// [Conflicts] are unchanged; the record-visibility layer resolves a stamp here
// first).
//
// # Structure (3390 C9, FINDING 4222 option d)
//
// One ring of [CommitRingSlots] entries per undo stream. A writing transaction
// holds one stream exclusively from its first write until its commit is
// published or its rollback ends, and its txid encodes the stream and a
// per-stream sequence, so its entry is ring[stream][seq mod CommitRingSlots].
// Purge frees entries in each stream's commit order, so a slot is free exactly
// when its previous occupant has been forgotten. An idle explicit transaction
// pins only its own stream.
//
// A slot is 16 bytes: a tag (the txid without flag bits; 0 = free) and a state
// word. Readers load the tag, the state, then the tag again, and accept the
// state only when both tag loads equal the key. Txids are never reused (I5), so
// a matching tag cannot belong to another transaction. Every field is atomic:
// plain loads inside such a read are torn on arm64.
//
// # The resolution rule (undo design §3.1, format §15.7)
//
// A txid stamp whose entry is absent denotes a committed transaction visible to
// every snapshot: committed entries are forgotten only after purge passed them
// (commit ts at or below the horizon; stamps need not be rewritten first — an
// absent entry is exactly "committed, visible to every snapshot"), aborted entries
// only after every registered reader began after the rollback ended (3390
// C10), and after a restart the table starts empty while recovery registers
// every loser as ABORTING before Open returns (DECISION 4303 on 3394). Stamps
// of the previous incarnation therefore resolve as absent — never as aborted
// for lack of a WAL commit record, which may lie before the redo point and be
// reclaimed.
//
// # Helped publication
//
// The [Clock]'s helped-publication protocol is unchanged. [CommitStatus.Begin]
// hands the transaction a fresh [CommitInfo]; the commit path registers it with
// [Clock.AllocateFor] exactly as today. While the entry is ACTIVE, [CommitStatus.Resolve]
// reads that record, so a helper that stamps it publishes the commit in the
// table at the same instant. The owner's [CommitStatus.Commit] stamps the same
// record (a no-op when a helper did) and then stores COMMITTED(ts).

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// Txid layout and table constants of storage format v1 (§2.1, §7.3).
const (
	// TxStreamBits is the width of the undo-stream field of a txid.
	TxStreamBits = 12
	// TxSeqBits is the width of the per-stream sequence field of a txid.
	TxSeqBits = 49
	// MaxUndoStreams is the number of undo streams the format addresses.
	MaxUndoStreams = 1 << TxStreamBits
	// DefaultUndoStreams is the default number of streams a table serves.
	DefaultUndoStreams = 1024
	// MaxTxSeq is the largest per-stream sequence; exhaustion is a typed error,
	// never a wrap (I5).
	MaxTxSeq uint64 = 1<<TxSeqBits - 1
	// CommitRingSlots is the number of entries in one stream's ring.
	CommitRingSlots = 256
	// FrozenTS is the commit timestamp of a version visible to every snapshot:
	// commit timestamps are minted from 1, so 0 is free (format §2.1).
	FrozenTS uint64 = 0

	txSeqShift = 0
	txStrShift = TxSeqBits
	txStrMask  = MaxUndoStreams - 1
	// txFlagBits are the flag bits a txid may carry; the table keys entries by
	// the txid with these masked off.
	txFlagBits = ImplicitTxBit | BoundedTxBit
	ringMask   = CommitRingSlots - 1
	ringShift  = 8 // log2(CommitRingSlots)

	// State word: the top two bits are the kind, the low 62 bits a timestamp.
	stKindShift = 62
	stTSMask    = 1<<stKindShift - 1
	stActive    = 0 << stKindShift
	stAborting  = 1 << stKindShift
	stAborted   = 2 << stKindShift
	stCommitted = 3 << stKindShift
	stKindMask  = 3 << stKindShift
	// stCommitting flags an ACTIVE entry whose owner has asked to commit
	// ([CommitStatus.MarkCommitting]); an ACTIVE state carries no timestamp,
	// so the bit is free there.
	stCommitting = 1 << (stKindShift - 1)
	maxStateTS   = stTSMask
	// wordStride is the distance between the first streams of two ownership
	// words, taken modulo 64 ([CommitStatus.tryBegin]). It is odd, so the first
	// streams of 64 words are all different modulo 64, and those of 8 words modulo 8.
	wordStride   = 17
	minWaitSleep = 20 * time.Microsecond
	maxWaitSleep = time.Millisecond
	spinYields   = 32
	// DefaultStreamAcquireWait bounds how long [CommitStatus.Begin] waits for a
	// stream, when every stream is busy or its next slot is occupied, while purge
	// frees no entry.
	DefaultStreamAcquireWait = 2 * time.Second
	// DefaultCommitSlotWait bounds how long [CommitStatus.AwaitCommitSlot] waits
	// for the commit-ts index slot of the next commit timestamp.
	DefaultCommitSlotWait = 10 * time.Millisecond
)

// TxStatus is the state of a transaction as the commit-status table resolves
// it.
type TxStatus uint8

const (
	// StatusAbsent means that the stamp has no entry. The transaction is committed and
	// visible to every snapshot; the returned timestamp is [FrozenTS].
	StatusAbsent TxStatus = iota
	// StatusActive means that the transaction is in flight. Its writes are visible only
	// to itself; conflicting writers wait on its txid.
	StatusActive
	// StatusAborting means that the transaction is being rolled back (at runtime or as a
	// recovery loser). Its writes are invisible; conflicting writers wait on it.
	StatusAborting
	// StatusAborted means that the rollback ended. The returned timestamp is the visible
	// frontier when it ended (freeTS).
	StatusAborted
	// StatusCommitted means that the transaction committed; the returned timestamp is its
	// commit timestamp. A stamp below [TxIDBase] resolves here directly.
	StatusCommitted
	// StatusInvalid means that the stamp names a txid that was never minted (a sequence
	// at or above its stream's next sequence, or sequence 0). It can only come
	// from a corrupt page; the caller fails stop.
	StatusInvalid
)

// String returns the status name.
func (s TxStatus) String() string {
	switch s {
	case StatusAbsent:
		return "absent"
	case StatusActive:
		return "active"
	case StatusAborting:
		return "aborting"
	case StatusAborted:
		return "aborted"
	case StatusCommitted:
		return "committed"
	case StatusInvalid:
		return "invalid"
	default:
		return fmt.Sprintf("TxStatus(%d)", uint8(s))
	}
}

// Errors returned by [CommitStatus].
var (
	// ErrNoUndoStream is returned by [CommitStatus.Begin] when no stream became
	// available and purge freed no entry for the table's acquisition bound: every
	// stream is held by a writing transaction, or its next ring slot still holds an
	// unpurged entry. Rings stay full for as long as the oldest snapshot keeps purge
	// from the entries: a retry succeeds once that reader or transaction ends.
	ErrNoUndoStream = errors.New("mvcc: no undo stream available: every stream is busy or its commit-status ring is full")
	// ErrTxIDExhausted is returned when a stream's 49-bit sequence is used up.
	ErrTxIDExhausted = errors.New("mvcc: transaction id sequence exhausted")
	// ErrUnknownTxID is returned when an operation names a txid that has no
	// entry in the state the operation requires.
	ErrUnknownTxID = errors.New("mvcc: transaction id has no commit-status entry in the required state")
	// ErrCommitStatusConfig is returned by [NewCommitStatus] for an invalid
	// configuration.
	ErrCommitStatusConfig = errors.New("mvcc: invalid commit-status table configuration")
	// ErrCommitStatusCorrupt is returned when recovery input contradicts the
	// table: a loser on a stream already owned, in a slot already occupied, or
	// on a stream outside the table.
	ErrCommitStatusCorrupt = errors.New("mvcc: commit-status table input is inconsistent")
)

// MakeTxID returns the txid of sequence seq on stream with flags (a subset of
// [ImplicitTxBit] | [BoundedTxBit]) set.
func MakeTxID(stream int, seq, flags uint64) uint64 {
	return TxIDBase | flags&txFlagBits | uint64(stream&txStrMask)<<txStrShift | seq&MaxTxSeq<<txSeqShift
}

// TxIDStream returns the undo stream encoded in txid.
func TxIDStream(txid uint64) int { return int(txid >> txStrShift & txStrMask) }

// TxIDSeq returns the per-stream sequence encoded in txid.
func TxIDSeq(txid uint64) uint64 { return txid >> txSeqShift & MaxTxSeq }

// txKey is txid without its flag bits: the key of the table.
func txKey(txid uint64) uint64 { return txid &^ txFlagBits }

// statusSlot is one ring entry: 16 bytes, format §2.1.
type statusSlot struct {
	tag   atomic.Uint64
	state atomic.Uint64
}

// commitIndexSlot maps a commit timestamp to its txid (undo design §2.4).
type commitIndexSlot struct {
	tag  atomic.Uint64
	txid atomic.Uint64
}

// streamState is the per-stream state, padded to a cache line so two streams'
// owners never share one.
type streamState struct {
	// next is the next sequence to mint (minted sequences are below it).
	next atomic.Uint64
	// owner is the key of the transaction holding the stream, 0 when free.
	owner atomic.Uint64
	// info is the owner's commit record while the owner holds the stream.
	info atomic.Pointer[CommitInfo]
	// waitsFor is the key of the committing transaction the owner is waiting
	// for ([Claimant.AwaitCommitting]), 0 when it waits for none.
	waitsFor atomic.Uint64
	_        [64 - 32]byte
}

// paddedWord is one word of the stream-ownership bitmap on its own cache line.
type paddedWord struct {
	bits atomic.Uint64
	_    [56]byte
}

// CommitStatusConfig configures [NewCommitStatus].
type CommitStatusConfig struct {
	// Streams is the number of undo streams the table covers,
	// 1..[MaxUndoStreams]; 0 selects [DefaultUndoStreams]. It sizes the
	// table: Streams × [CommitRingSlots] entries.
	Streams int
	// Serve is the number of streams, counted from stream 0, that
	// [CommitStatus.Begin] hands to new transactions, 1..Streams; 0 serves
	// every stream. It bounds the simultaneously writing transactions. A
	// table covers more streams than it serves when a store reopens with
	// fewer streams than its undo log still uses: the streams above Serve
	// only carry recovery losers and unpurged history (rmp #3740).
	Serve int
	// Account is the memory account the table charges (sprint 382 D17a); nil
	// charges nothing.
	Account *memtrack.Account
	// AcquireWait bounds [CommitStatus.Begin]'s wait for a stream, counted from the
	// last entry purge freed; 0 selects [DefaultStreamAcquireWait].
	AcquireWait time.Duration
	// CommitSlotWait bounds [CommitStatus.AwaitCommitSlot]; 0 selects
	// [DefaultCommitSlotWait].
	CommitSlotWait time.Duration
}

// CommitStatusStats is a point-in-time view of a table's utilisation.
type CommitStatusStats struct {
	// Streams is the number of streams served; Capacity the number of entries.
	Streams, Capacity int
	// Entries is the number of entries in use: the transactions in flight and those
	// that ended and are not purged yet ([CommitStatus.Entries]).
	Entries int
	// Serving is the number of streams [CommitStatus.Begin] hands out; Ready the
	// number of those that it could hand out now: free, with a free next entry.
	Serving, Ready int
	// StreamsHeld is the number of streams currently held.
	StreamsHeld int
	// Bytes is the memory charged to the account.
	Bytes int64
	// AcquireWaits counts Begin calls that had to wait for a stream;
	// AcquireFailures those that gave up with [ErrNoUndoStream] or a context
	// error.
	AcquireWaits, AcquireFailures uint64
	// CommitSlotWaits counts AwaitCommitSlot calls that waited;
	// CommitIndexOverwrites counts commits whose commit-ts index slot still held
	// an older entry and was overwritten.
	CommitSlotWaits, CommitIndexOverwrites uint64
}

// CommitStatus is the commit-status table of the paged engine: txid stamp →
// ACTIVE, ABORTING, ABORTED(freeTS) or COMMITTED(ts). See the file comment of
// commitstatus.go for its structure and resolution rule.
//
// CommitStatus is safe for concurrent use by any number of goroutines.
// [CommitStatus.Resolve], [CommitStatus.TxIDOf], [CommitStatus.HighWater] and
// [CommitStatus.Stats] take no lock and write nothing. Each entry has one writer
// at a time: its transaction ([CommitStatus.Commit], [CommitStatus.MarkAborting],
// [CommitStatus.Abort], [CommitStatus.Release]; the rollback pool for a
// recovery loser), then purge ([CommitStatus.Forget]; the transaction itself
// when it ends before it has an undo header). [CommitStatus.RestoreFloor] and
// [CommitStatus.RegisterLoser] are recovery operations, called during open
// before any reader or writer runs.
type CommitStatus struct {
	nstreams int
	// serve is the number of streams Begin hands out (≤ nstreams).
	serve     int
	ring      []statusSlot
	index     []commitIndexSlot
	indexMask uint64
	streams   []streamState
	// extraNext holds the next sequence of streams the format addresses but
	// this table does not serve, so their high-waters survive into the next
	// checkpoint (a later open may serve them again). Written only by recovery.
	extraNext []atomic.Uint64
	owned     []paddedWord

	account    *memtrack.Account
	bytes      int64
	closed     atomic.Bool
	acqWait    time.Duration
	commitWait time.Duration

	// exhausted counts streams whose sequence is used up; they stay marked
	// owned for the life of the table.
	exhausted atomic.Int64

	acquireWaits, acquireFailures   atomic.Uint64
	commitSlotWaits, indexOverwrite atomic.Uint64

	// turn is the waiting writers' turnstile (capacity 1): the writer that
	// holds it is the only one retrying acquisition, and the others are
	// queued on it in arrival order (a blocked channel send is served first in,
	// first out). queued counts the writers waiting or holding it; while it is
	// non-zero a newcomer queues instead of taking the fast path, so a
	// released stream goes to the oldest waiter (task 3488).
	turn   chan struct{}
	queued atomic.Int64

	// inserted and removed count the entries that entered and left the rings: the
	// difference is the occupancy, and a removal is the progress a waiting writer
	// looks at (rmp #3959). Each has a cache line of its own: the writers write one,
	// purge the other.
	_        [cacheLine]byte
	inserted atomic.Uint64
	_        [cacheLine - 8]byte
	removed  atomic.Uint64
	_        [cacheLine - 8]byte
}

// NewCommitStatus returns a table configured by cfg, with its memory charged to
// cfg.Account. Every stream's sequence starts at 1; recovery raises it with
// [CommitStatus.RestoreFloor] before the table is used.
func NewCommitStatus(cfg CommitStatusConfig) (*CommitStatus, error) {
	n := cfg.Streams
	if n == 0 {
		n = DefaultUndoStreams
	}
	if n < 1 || n > MaxUndoStreams {
		return nil, fmt.Errorf("%w: streams %d outside 1..%d", ErrCommitStatusConfig, cfg.Streams, MaxUndoStreams)
	}
	serve := cfg.Serve
	if serve == 0 {
		serve = n
	}
	if serve < 1 || serve > n {
		return nil, fmt.Errorf("%w: served streams %d outside 1..%d", ErrCommitStatusConfig, cfg.Serve, n)
	}
	if cfg.AcquireWait < 0 || cfg.CommitSlotWait < 0 {
		return nil, fmt.Errorf("%w: negative wait bound", ErrCommitStatusConfig)
	}
	entries := n * CommitRingSlots
	// The commit-ts index has as many slots as the rings have entries, rounded
	// up to a power of two: committed unpurged entries never exceed that.
	idx := 1 << bits.Len(uint(entries-1))
	words := (n + 63) / 64
	bytes := int64(entries)*int64(unsafe.Sizeof(statusSlot{})) +
		int64(idx)*int64(unsafe.Sizeof(commitIndexSlot{})) +
		int64(n)*int64(unsafe.Sizeof(streamState{})+unsafe.Sizeof(CommitInfo{})) +
		int64(MaxUndoStreams-n)*8 +
		int64(words)*int64(unsafe.Sizeof(paddedWord{}))
	if cfg.Account != nil {
		if err := cfg.Account.Reserve(bytes); err != nil {
			return nil, fmt.Errorf("mvcc: commit-status table of %d streams (%d bytes): %w", n, bytes, err)
		}
	}
	t := &CommitStatus{
		nstreams:   n,
		serve:      serve,
		ring:       make([]statusSlot, entries),
		index:      make([]commitIndexSlot, idx),
		indexMask:  uint64(idx - 1),
		streams:    make([]streamState, n),
		extraNext:  make([]atomic.Uint64, MaxUndoStreams-n),
		owned:      make([]paddedWord, words),
		account:    cfg.Account,
		bytes:      bytes,
		acqWait:    cfg.AcquireWait,
		commitWait: cfg.CommitSlotWait,
		turn:       make(chan struct{}, 1),
	}
	if t.acqWait == 0 {
		t.acqWait = DefaultStreamAcquireWait
	}
	if t.commitWait == 0 {
		t.commitWait = DefaultCommitSlotWait
	}
	for i := range t.streams {
		t.streams[i].next.Store(1)
	}
	for i := range t.extraNext {
		t.extraNext[i].Store(1)
	}
	return t, nil
}

// Close returns the table's memory to its account. The table must not be used
// afterwards. Close is idempotent.
func (t *CommitStatus) Close() {
	if t.closed.CompareAndSwap(false, true) && t.account != nil {
		t.account.Release(t.bytes)
	}
}

// Streams returns the number of streams the table covers: every stream
// whose transactions it resolves, registers as losers and purges.
func (t *CommitStatus) Streams() int { return t.nstreams }

// Serving returns the number of streams, from stream 0, that
// [CommitStatus.Begin] hands to new transactions (≤ [CommitStatus.Streams]).
func (t *CommitStatus) Serving() int { return t.serve }

// slot returns the ring entry of key, whose stream must be served.
func (t *CommitStatus) slot(key uint64) *statusSlot {
	return &t.ring[TxIDStream(key)<<ringShift|int(TxIDSeq(key)&ringMask)]
}

// Entries returns the number of ring entries in use, out of [CommitRingSlots] for
// each stream: the transactions in flight and those that ended and are not purged
// yet. When no free stream has a free next entry, new writers wait in
// [CommitStatus.Begin]. Two atomic loads.
func (t *CommitStatus) Entries() int {
	removed := t.removed.Load() // first: an entry enters before it leaves
	return int(t.inserted.Load() - removed)
}

// Begin acquires an undo stream for a transaction making its first write,
// mints its txid on that stream with flags (a subset of [ImplicitTxBit] |
// [BoundedTxBit]) and inserts its entry as ACTIVE (invariant I1: the entry
// exists before the first stamp reaches a page). It returns the txid and the
// transaction's [CommitInfo], which the commit path registers with
// [Clock.AllocateFor].
//
// When every stream is held, or every free stream's next ring slot still holds
// an unpurged entry, Begin waits, for as long as purge goes on freeing entries, and
// returns [ErrNoUndoStream] once none has been freed for the table's acquisition
// bound, or the context's error when ctx ends. So a writer that is faster than purge
// is slowed down to its pace, and is refused only when purge cannot go on: it has
// failed, or a snapshot holds the entries. Begin is one
// of the two back-pressure points of the commit path (3390 C9); the caller holds
// no latch while it waits.
//
// Waiters are served first in, first out: while any writer waits, a newcomer
// queues behind it rather than taking a stream a waiter is due. A waiter's
// snapshot pins the commit-status entries of every rollback that ended after it
// began (3390 C10); a waiter overtaken by a stream of newer writers would pin the
// very ring slots it waits for until its bound expired (task 3488).
func (t *CommitStatus) Begin(ctx context.Context, flags uint64) (uint64, *CommitInfo, error) {
	if flags&^txFlagBits != 0 {
		return 0, nil, fmt.Errorf("%w: txid flags %#x", ErrCommitStatusConfig, flags)
	}
	if t.queued.Load() == 0 {
		if txid, info, ok, err := t.tryBegin(flags); ok || err != nil {
			return txid, info, err
		}
	}
	t.acquireWaits.Add(1)
	pw := t.newPurgeWait()
	t.queued.Add(1)
	defer t.queued.Add(-1)
	if err := t.takeTurn(ctx, &pw); err != nil {
		t.acquireFailures.Add(1)
		return 0, nil, err
	}
	defer func() { <-t.turn }()
	sleep := minWaitSleep
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			t.acquireFailures.Add(1)
			return 0, nil, err
		}
		if i < spinYields {
			runtime.Gosched()
		} else {
			left := pw.left()
			if left <= 0 {
				t.acquireFailures.Add(1)
				return 0, nil, ErrNoUndoStream
			}
			timer := time.NewTimer(min(sleep, left))
			select {
			case <-ctx.Done():
				timer.Stop()
				t.acquireFailures.Add(1)
				return 0, nil, ctx.Err()
			case <-timer.C:
			}
			sleep = min(2*sleep, maxWaitSleep)
		}
		if txid, info, ok, err := t.tryBegin(flags); ok || err != nil {
			return txid, info, err
		}
	}
}

// TryBegin is [CommitStatus.Begin] that does not wait: ok is false, and nothing has changed, when
// other writers wait for a stream or none is ready.
func (t *CommitStatus) TryBegin(flags uint64) (txid uint64, info *CommitInfo, ok bool, err error) {
	if flags&^txFlagBits != 0 {
		return 0, nil, false, fmt.Errorf("%w: txid flags %#x", ErrCommitStatusConfig, flags)
	}
	if t.queued.Load() != 0 {
		return 0, nil, false, nil
	}
	return t.tryBegin(flags)
}

// purgeWait is the bound of one writer's wait for purge: the acquisition bound,
// starting again whenever purge has freed an entry.
type purgeWait struct {
	t        *CommitStatus
	deadline time.Time
	removed  uint64
}

func (t *CommitStatus) newPurgeWait() purgeWait {
	return purgeWait{t: t, deadline: time.Now().Add(t.acqWait), removed: t.removed.Load()}
}

// left returns the time left to wait, at most 0 when purge has freed nothing for the
// whole bound.
func (w *purgeWait) left() time.Duration {
	now := time.Now()
	if n := w.t.removed.Load(); n != w.removed {
		w.removed, w.deadline = n, now.Add(w.t.acqWait)
	}
	return w.deadline.Sub(now)
}

// takeTurn waits until the calling writer holds the turnstile, bounded by
// pw ([ErrNoUndoStream]) and ctx (its error).
func (t *CommitStatus) takeTurn(ctx context.Context, pw *purgeWait) error {
	select {
	case t.turn <- struct{}{}:
		return nil
	default:
	}
	timer := time.NewTimer(pw.left())
	defer timer.Stop()
	for {
		select {
		case t.turn <- struct{}{}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		left := pw.left()
		if left <= 0 {
			return ErrNoUndoStream
		}
		timer.Reset(left)
	}
}

// tryBegin makes one pass over the streams, starting at a random word so
// concurrent callers spread over the ownership words. ok reports success; err
// is set only when every stream's sequence is exhausted.
//
// In a word it takes the first free stream from a fixed position on, so writers use few
// streams again and again: each stream that was ever used keeps an undo page and a head
// that purge looks at (store/undo, space.go). The position differs from word to word,
// because the active-transaction table picks its lock by the stream modulo 64 and the count
// store by the stream modulo 8: with one position for all, a few writers met on the same
// locks (rmp #4181).
func (t *CommitStatus) tryBegin(flags uint64) (txid uint64, info *CommitInfo, ok bool, err error) {
	if t.exhausted.Load() >= int64(t.serve) {
		return 0, nil, false, ErrTxIDExhausted
	}
	words := (t.serve + 63) / 64
	start := rand.IntN(words) //nolint:gosec // G404: word choice for load spreading, not security
	for i := 0; i < words; i++ {
		w := (start + i) % words
		valid := ^uint64(0)
		if rem := t.serve - w*64; rem < 64 {
			valid = 1<<uint(rem) - 1
		}
		for {
			cur := t.owned[w].bits.Load()
			free := ^cur & valid
			if free == 0 {
				break
			}
			first := w * wordStride % 64
			b := (first + bits.TrailingZeros64(bits.RotateLeft64(free, -first))) % 64
			if !t.owned[w].bits.CompareAndSwap(cur, cur|1<<uint(b)) {
				continue
			}
			s := w*64 + b
			txid, info, res := t.mint(s, flags)
			if res == mintOK {
				return txid, info, true, nil
			}
			if res == mintExhausted {
				// The stream stays marked owned: its sequence is used up, and
				// handing it out again would only fail again.
				t.exhausted.Add(1)
				valid &^= 1 << uint(b)
				continue
			}
			// Next slot still occupied: give the stream back and skip it in
			// this pass.
			t.clearOwned(s)
			valid &^= 1 << uint(b)
		}
	}
	if t.exhausted.Load() >= int64(t.serve) {
		return 0, nil, false, ErrTxIDExhausted
	}
	return 0, nil, false, nil
}

type mintResult uint8

const (
	mintOK mintResult = iota
	mintSlotBusy
	mintExhausted
)

// mint assigns the next sequence of stream s, already marked owned by the
// caller, and inserts the ACTIVE entry.
func (t *CommitStatus) mint(s int, flags uint64) (uint64, *CommitInfo, mintResult) {
	st := &t.streams[s]
	for {
		seq := st.next.Load()
		if seq > MaxTxSeq {
			return 0, nil, mintExhausted
		}
		key := MakeTxID(s, seq, 0)
		sl := t.slot(key)
		if sl.tag.Load() != 0 {
			return 0, nil, mintSlotBusy
		}
		// Only a concurrent ratchet changes next while the stream is owned.
		if !st.next.CompareAndSwap(seq, seq+1) {
			continue
		}
		txid := key | flags
		info := NewCommitInfo(txid)
		st.owner.Store(key)
		st.info.Store(info)
		// State before tag: a reader accepts the state only under a matching
		// tag, so it never pairs this tag with the previous occupant's state.
		sl.state.Store(stActive)
		sl.tag.Store(key)
		t.inserted.Add(1)
		return txid, info, mintOK
	}
}

// clearOwned clears stream s's ownership bit.
func (t *CommitStatus) clearOwned(s int) {
	w := &t.owned[s/64].bits
	m := uint64(1) << uint(s%64)
	for {
		cur := w.Load()
		if w.CompareAndSwap(cur, cur&^m) {
			return
		}
	}
}

// entry returns the slot of txid when its tag matches, else nil.
func (t *CommitStatus) entry(txid uint64) (*statusSlot, uint64) {
	if txid < TxIDBase || txid == AbortedTS {
		return nil, 0
	}
	key := txKey(txid)
	if TxIDStream(key) >= t.nstreams {
		return nil, 0
	}
	sl := t.slot(key)
	if sl.tag.Load() != key {
		return nil, 0
	}
	return sl, key
}

// Resolve returns the state of the transaction that wrote stamp, and its
// timestamp: the commit timestamp for [StatusCommitted], freeTS for
// [StatusAborted], [FrozenTS] for [StatusAbsent], 0 otherwise. A stamp below
// [TxIDBase] is a commit timestamp and resolves to itself.
//
// Resolve is wait-free in the absence of state transitions and writes nothing;
// it allocates nothing.
func (t *CommitStatus) Resolve(stamp uint64) (TxStatus, uint64) {
	if stamp < TxIDBase {
		return StatusCommitted, stamp
	}
	if stamp == AbortedTS {
		return StatusAborted, 0
	}
	key := txKey(stamp)
	s := TxIDStream(key)
	if s >= t.nstreams {
		return t.absent(s, TxIDSeq(key))
	}
	sl := t.slot(key)
	for {
		if sl.tag.Load() != key {
			return t.absent(s, TxIDSeq(key))
		}
		st := sl.state.Load()
		status, ts := StatusActive, uint64(0)
		switch st & stKindMask {
		case stActive:
			// A helper may have stamped the record (helped publication). The
			// stream's record is ours only while our state is still ACTIVE: the
			// successor's record is installed after our state left ACTIVE, so
			// re-reading the state after the record's timestamp rules it out.
			if info := t.streams[s].info.Load(); info != nil {
				if v := info.ts.Load(); v < TxIDBase {
					status, ts = StatusCommitted, v
				}
			}
			if sl.state.Load() != st {
				continue
			}
		case stAborting:
			status = StatusAborting
		case stAborted:
			status, ts = StatusAborted, st&stTSMask
		default:
			status, ts = StatusCommitted, st&stTSMask
		}
		if sl.tag.Load() != key {
			// Forgotten between the loads: purge passed it.
			return t.absent(s, TxIDSeq(key))
		}
		return status, ts
	}
}

// absent classifies a stamp with no entry: purged (or of a previous
// incarnation) when its sequence was minted, invalid otherwise.
func (t *CommitStatus) absent(s int, seq uint64) (TxStatus, uint64) {
	if seq == 0 || seq >= t.nextOf(s) {
		return StatusInvalid, 0
	}
	return StatusAbsent, FrozenTS
}

// nextOf returns the next sequence of stream s.
func (t *CommitStatus) nextOf(s int) uint64 {
	if s < t.nstreams {
		return t.streams[s].next.Load()
	}
	return t.extraNext[s-t.nstreams].Load()
}

// AppendAborting appends to dst the txids of the transactions being rolled back
// ([StatusAborting]), at runtime or as recovery losers. A transaction whose rollback began
// before the call and has not ended is in it. A few atomic loads per stream.
func (t *CommitStatus) AppendAborting(dst []uint64) []uint64 {
	for s := range t.nstreams {
		key := t.streams[s].owner.Load()
		if key == 0 {
			continue
		}
		if st, _ := t.Resolve(key); st == StatusAborting {
			dst = append(dst, key)
		}
	}
	return dst
}

// Info returns the [CommitInfo] of txid while it holds its stream, or nil.
func (t *CommitStatus) Info(txid uint64) *CommitInfo {
	sl, key := t.entry(txid)
	if sl == nil {
		return nil
	}
	st := &t.streams[TxIDStream(key)]
	if st.owner.Load() != key {
		return nil
	}
	return st.info.Load()
}

// Commit publishes txid as committed at commitTS: it stamps the transaction's
// [CommitInfo] (a no-op when a [Clock] helper already did) and stores
// COMMITTED(commitTS) in its entry with one atomic store, then records the
// commit in the commit-ts index. The caller publishes the frontier
// ([Clock.PublishCommit]) next, then calls [CommitStatus.Release].
//
// Precondition (format §15.4): commitTS was allocated for this transaction and
// its COMMIT record is durable. The entry must be ACTIVE.
func (t *CommitStatus) Commit(txid, commitTS uint64) error {
	if commitTS == 0 || commitTS > maxStateTS {
		return fmt.Errorf("%w: commit timestamp %d outside 1..%d", ErrCommitStatusConfig, commitTS, uint64(maxStateTS))
	}
	sl, key := t.entry(txid)
	if sl == nil || sl.state.Load()&stKindMask != stActive {
		return fmt.Errorf("%w: commit of %#x", ErrUnknownTxID, txid)
	}
	st := &t.streams[TxIDStream(key)]
	if info := st.info.Load(); info != nil && st.owner.Load() == key {
		info.Commit(commitTS)
		if v := info.ts.Load(); v != commitTS {
			return fmt.Errorf("%w: commit of %#x at %d: record already stamped %d", ErrUnknownTxID, txid, commitTS, v)
		}
	}
	sl.state.Store(stCommitted | commitTS)
	ix := &t.index[commitTS&t.indexMask]
	if old := ix.tag.Load(); old != 0 && old != commitTS {
		t.indexOverwrite.Add(1)
	}
	ix.tag.Store(0)
	ix.txid.Store(key)
	ix.tag.Store(commitTS)
	return nil
}

// MarkAborting moves txid from ACTIVE (committing or not) to ABORTING: its
// rollback starts. Its writes stay invisible and conflicting writers keep
// waiting on it. A transaction whose [CommitInfo] was marked ready must not
// abort.
func (t *CommitStatus) MarkAborting(txid uint64) error {
	sl, _ := t.entry(txid)
	if sl == nil {
		return fmt.Errorf("%w: abort of %#x", ErrUnknownTxID, txid)
	}
	for {
		cur := sl.state.Load()
		if cur&stKindMask != stActive {
			return fmt.Errorf("%w: abort of %#x", ErrUnknownTxID, txid)
		}
		if sl.state.CompareAndSwap(cur, stAborting) {
			return nil
		}
	}
}

// MarkCommitting records that txid's owner has asked to commit (sprint 382
// D651): from now on it runs no caller code, only its commit-time checks and
// the commit sequence, and ends committed or rolled back. The entry stays
// ACTIVE — [CommitStatus.Resolve] and visibility are unchanged — and
// [CommitStatus.Committing] reports it, so a UNIQUE insert it blocks may wait
// for it ([Claimant.AwaitCommitting]). It is idempotent; the entry must be
// ACTIVE.
func (t *CommitStatus) MarkCommitting(txid uint64) error {
	sl, _ := t.entry(txid)
	if sl == nil {
		return fmt.Errorf("%w: commit of %#x", ErrUnknownTxID, txid)
	}
	for {
		cur := sl.state.Load()
		if cur&stKindMask != stActive {
			return fmt.Errorf("%w: commit of %#x", ErrUnknownTxID, txid)
		}
		if cur&stCommitting != 0 || sl.state.CompareAndSwap(cur, cur|stCommitting) {
			return nil
		}
	}
}

// Committing reports whether the transaction that wrote stamp is ACTIVE and
// marked committing ([CommitStatus.MarkCommitting]). It takes no lock and
// writes nothing.
func (t *CommitStatus) Committing(stamp uint64) bool {
	sl, key := t.entry(stamp)
	if sl == nil {
		return false
	}
	st := sl.state.Load()
	return st&stKindMask == stActive && st&stCommitting != 0 && sl.tag.Load() == key
}

// Abort records that txid's rollback ended (its END record is appended):
// the entry becomes ABORTED(freeTS), where freeTS is the visible frontier
// ([Clock.ReadTS]) read after the rollback ended, and the stream is released.
// The entry must be ACTIVE or ABORTING.
func (t *CommitStatus) Abort(txid, freeTS uint64) error {
	if freeTS > maxStateTS {
		return fmt.Errorf("%w: free timestamp %d above %d", ErrCommitStatusConfig, freeTS, uint64(maxStateTS))
	}
	sl, key := t.entry(txid)
	if sl == nil {
		return fmt.Errorf("%w: abort of %#x", ErrUnknownTxID, txid)
	}
	for {
		cur := sl.state.Load()
		k := cur & stKindMask
		if k != stActive && k != stAborting {
			return fmt.Errorf("%w: abort of %#x", ErrUnknownTxID, txid)
		}
		if sl.state.CompareAndSwap(cur, stAborted|freeTS) {
			break
		}
	}
	st := &t.streams[TxIDStream(key)]
	if info := st.info.Load(); info != nil && st.owner.Load() == key {
		info.Abort()
	}
	t.release(key)
	return nil
}

// Release gives up the stream of a committed txid, after its commit was
// published ([Clock.PublishCommit]): the next owner of the stream then
// allocates its commit timestamp after this one was published, so each stream
// stays a commit-ordered history list (undo design §3.2). The entry stays until
// [CommitStatus.Forget].
func (t *CommitStatus) Release(txid uint64) error {
	sl, key := t.entry(txid)
	if sl == nil || sl.state.Load()&stKindMask != stCommitted {
		return fmt.Errorf("%w: release of %#x", ErrUnknownTxID, txid)
	}
	if !t.release(key) {
		return fmt.Errorf("%w: release of %#x: stream not held", ErrUnknownTxID, txid)
	}
	return nil
}

// release frees key's stream if key holds it.
func (t *CommitStatus) release(key uint64) bool {
	s := TxIDStream(key)
	st := &t.streams[s]
	if !st.owner.CompareAndSwap(key, 0) {
		return false
	}
	st.info.Store(nil)
	t.clearOwned(s)
	return true
}

// Forget removes txid's entry. Purge calls it for a COMMITTED entry once the
// transaction is purged — its commit timestamp is at or below the horizon —
// and for an ABORTED entry once [AbortedEntryReclaimable] holds. A transaction
// that ends before it has an undo header, which purge would find it by, removes
// its own ABORTED entry at once: it stamped nothing (rmp #3973). Afterwards the
// txid resolves as [StatusAbsent]. Stamps need not be rewritten first: an
// absent txid resolves as committed and visible to every snapshot (the
// resolution rule above), which is exact once the commit timestamp is at or
// below the horizon; the rewrite stays an optional hint (format §7.4). The
// stream must have been released.
func (t *CommitStatus) Forget(txid uint64) error {
	sl, key := t.entry(txid)
	if sl == nil {
		return fmt.Errorf("%w: forget of %#x", ErrUnknownTxID, txid)
	}
	st := sl.state.Load()
	k := st & stKindMask
	if (k != stCommitted && k != stAborted) || t.streams[TxIDStream(key)].owner.Load() == key {
		return fmt.Errorf("%w: forget of %#x", ErrUnknownTxID, txid)
	}
	if !sl.tag.CompareAndSwap(key, 0) {
		return fmt.Errorf("%w: forget of %#x", ErrUnknownTxID, txid)
	}
	t.removed.Add(1)
	if k == stCommitted {
		ts := st & stTSMask
		ix := &t.index[ts&t.indexMask]
		if ix.txid.Load() == key {
			ix.tag.CompareAndSwap(ts, 0)
		}
	}
	return nil
}

// AbortedEntryReclaimable reports whether an ABORTED entry whose rollback ended
// at freeTS, and its undo, may be freed (3390 C10, format §15.6): only when
// every reader registered at the moment of the check began after the rollback
// ended — every registered reader started strictly after freeTS, or no reader
// is registered at all. frontier is the visible frontier ([Clock.ReadTS]) read
// by the caller before this call, which must start after the END record.
func AbortedEntryReclaimable(h *Horizon, freeTS, frontier uint64) bool {
	if h.Oldest(frontier) > freeTS {
		return true
	}
	return h.Active() == 0
}

// TxIDOf returns the txid that committed at commitTS while its entry is
// unpurged (undo design §2.4: the txid check of a rewritten stamp). ok is false
// when the index holds no entry for commitTS — purged, never indexed, or
// overwritten by a later commit — and the caller then has no txid to check.
func (t *CommitStatus) TxIDOf(commitTS uint64) (txid uint64, ok bool) {
	ix := &t.index[commitTS&t.indexMask]
	if commitTS == 0 || ix.tag.Load() != commitTS {
		return 0, false
	}
	txid = ix.txid.Load()
	if ix.tag.Load() != commitTS {
		return 0, false
	}
	return txid, true
}

// AwaitCommitSlot is the back-pressure point before commit-timestamp
// allocation (3390 C9): it waits, bounded by ctx and the table's commit-slot
// bound, until the commit-ts index slot of the next timestamp clock will
// allocate is free or holds an entry purge has passed.
//
// The wait is advisory and never fails the commit on its bound: the committer
// already holds a registered snapshot, which can hold back the horizon purge
// needs to free that slot, so an unbounded or failing wait could deadlock or
// starve commits. When the bound expires the commit proceeds and
// [CommitStatus.Commit] overwrites the index slot (counted in
// [CommitStatusStats.CommitIndexOverwrites]); only the §2.4 cross-check of the
// overwritten entry is lost. It returns ctx's error when ctx ends first.
func (t *CommitStatus) AwaitCommitSlot(ctx context.Context, clock *Clock) error {
	next := clock.Allocated() + 1
	if t.index[next&t.indexMask].tag.Load() == 0 {
		return nil
	}
	t.commitSlotWaits.Add(1)
	deadline := time.Now().Add(t.commitWait)
	sleep := minWaitSleep
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		next = clock.Allocated() + 1
		if t.index[next&t.indexMask].tag.Load() == 0 {
			return nil
		}
		if i < spinYields {
			runtime.Gosched()
			continue
		}
		now := time.Now()
		if !now.Before(deadline) {
			return nil
		}
		timer := time.NewTimer(min(sleep, deadline.Sub(now)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		sleep = min(2*sleep, maxWaitSleep)
	}
}

// RegisterLoser inserts a recovery loser — a transaction in the analysis
// pass's surviving ATT — as ABORTING, keeping its stream held until its
// background rollback calls [CommitStatus.Abort] (format §15.7 step 7,
// DECISION 4303 on 3394: every loser is in the table as ABORTING before Open
// returns). It also raises the stream's sequence above the loser's.
//
// Recovery calls it during open, before any reader or writer runs.
func (t *CommitStatus) RegisterLoser(txid uint64) error {
	if txid < TxIDBase || txid == AbortedTS {
		return fmt.Errorf("%w: loser %#x is not a txid", ErrCommitStatusCorrupt, txid)
	}
	key := txKey(txid)
	s, seq := TxIDStream(key), TxIDSeq(key)
	if s >= t.nstreams {
		return fmt.Errorf("%w: loser %#x on stream %d, table serves %d", ErrCommitStatusCorrupt, txid, s, t.nstreams)
	}
	if seq == 0 {
		return fmt.Errorf("%w: loser %#x has sequence 0", ErrCommitStatusCorrupt, txid)
	}
	st := &t.streams[s]
	if !st.owner.CompareAndSwap(0, key) {
		return fmt.Errorf("%w: loser %#x on stream %d already held by %#x", ErrCommitStatusCorrupt, txid, s, st.owner.Load())
	}
	sl := t.slot(key)
	if sl.tag.Load() != 0 {
		st.owner.Store(0)
		return fmt.Errorf("%w: loser %#x: ring slot holds %#x", ErrCommitStatusCorrupt, txid, sl.tag.Load())
	}
	ratchetSeq(&st.next, seq+1)
	w := &t.owned[s/64].bits
	m := uint64(1) << uint(s%64)
	for {
		cur := w.Load()
		if w.CompareAndSwap(cur, cur|m) {
			break
		}
	}
	sl.state.Store(stAborting)
	sl.tag.Store(key)
	t.inserted.Add(1)
	return nil
}

// RestoreFloor restores, at open, everything that must resume above its
// pre-restart value (rmp #3430, format §15.7 step 5): the clock's commit
// timestamp floor ([Clock.RatchetTo] with maxCommitTS, the CHECKPOINT record's
// value raised by every commit in the scanned WAL) and each stream's txid
// sequence (invariant I5), from hw[s], the highest sequence of stream s known
// to recovery (max of the CHECKPOINT high-water and the scanned WAL). hw may be
// shorter than [MaxUndoStreams]; missing streams keep their sequence. It only
// raises; it never lowers.
//
// Call it during open, before the clock or the table is used. Restart
// resolution of previous-incarnation stamps needs no further input: their
// entries are absent, which resolves to committed and visible to every
// snapshot, while the losers among them are registered by
// [CommitStatus.RegisterLoser].
func (t *CommitStatus) RestoreFloor(clock *Clock, maxCommitTS uint64, hw []uint64) error {
	if len(hw) > MaxUndoStreams {
		return fmt.Errorf("%w: %d stream high-waters, format addresses %d", ErrCommitStatusCorrupt, len(hw), MaxUndoStreams)
	}
	for s, v := range hw {
		if v > MaxTxSeq {
			return fmt.Errorf("%w: stream %d high-water %d above %d", ErrCommitStatusCorrupt, s, v, MaxTxSeq)
		}
	}
	if clock != nil {
		clock.RatchetTo(maxCommitTS)
	}
	for s, v := range hw {
		t.ratchetStream(s, v+1)
	}
	return nil
}

// RatchetTxIDTo raises the sequence of txid's stream above txid's sequence, so
// the stream never mints it again. Recovery calls it for txids met in the WAL
// scan when it does not fold them into [CommitStatus.RestoreFloor]'s
// high-waters. It never lowers a sequence.
func (t *CommitStatus) RatchetTxIDTo(txid uint64) error {
	if txid < TxIDBase || txid == AbortedTS {
		return fmt.Errorf("%w: %#x is not a txid", ErrCommitStatusCorrupt, txid)
	}
	key := txKey(txid)
	t.ratchetStream(TxIDStream(key), TxIDSeq(key)+1)
	return nil
}

// ratchetStream raises stream s's next sequence to at least next.
func (t *CommitStatus) ratchetStream(s int, next uint64) {
	if s < t.nstreams {
		ratchetSeq(&t.streams[s].next, next)
		return
	}
	ratchetSeq(&t.extraNext[s-t.nstreams], next)
}

// ratchetSeq raises v to at least floor.
func ratchetSeq(v *atomic.Uint64, floor uint64) {
	for {
		cur := v.Load()
		if cur >= floor || v.CompareAndSwap(cur, floor) {
			return
		}
	}
}

// HighWater appends to dst, for every stream the format addresses, the highest
// sequence minted so far (0 when none) and returns the extended slice: the
// per-stream txid high-water a CHECKPOINT record carries (format §14.6, I5).
//
// The checkpoint must capture it AFTER reading its redo point P0 (format
// §15.3 step 4): a sequence minted before the capture is covered by the
// high-water, and one minted after it has its TX_BEGIN record appended after
// P0, inside the WAL recovery scans. Capturing before reading P0 would leave a
// sequence minted in between, whose TX_BEGIN lands before P0, covered by
// neither.
func (t *CommitStatus) HighWater(dst []uint64) []uint64 {
	n := len(dst)
	dst = slices.Grow(dst, MaxUndoStreams)[:n+MaxUndoStreams]
	out := dst[n:]
	for s := range out {
		out[s] = t.nextOf(s) - 1
	}
	return dst
}

// Stats returns the table's utilisation.
func (t *CommitStatus) Stats() CommitStatusStats {
	held := 0
	for i := range t.owned {
		held += bits.OnesCount64(t.owned[i].bits.Load())
	}
	ready := 0
	for s := range t.serve {
		if t.owned[s/64].bits.Load()&(1<<uint(s%64)) != 0 {
			continue
		}
		if seq := t.streams[s].next.Load(); seq <= MaxTxSeq && t.slot(MakeTxID(s, seq, 0)).tag.Load() == 0 {
			ready++
		}
	}
	return CommitStatusStats{
		Streams:               t.nstreams,
		Capacity:              len(t.ring),
		Entries:               t.Entries(),
		Serving:               t.serve,
		Ready:                 ready,
		StreamsHeld:           held,
		Bytes:                 t.bytes,
		AcquireWaits:          t.acquireWaits.Load(),
		AcquireFailures:       t.acquireFailures.Load(),
		CommitSlotWaits:       t.commitSlotWaits.Load(),
		CommitIndexOverwrites: t.indexOverwrite.Load(),
	}
}

// setWaitsFor publishes that the owner of waiter's stream waits for the
// transaction head (0: for none). waiter must hold its stream.
func (t *CommitStatus) setWaitsFor(waiter, head uint64) {
	if s := TxIDStream(waiter); s < t.nstreams {
		t.streams[s].waitsFor.Store(txKey(head))
	}
}

// waitCycle reports whether following the published waits-for edges from
// head leads back to waiter: a cycle of committing transactions waiting for
// each other's UNIQUE entries. The caller has published its own edge first
// (setWaitsFor), so of the members of any cycle the last to publish sees
// every other edge here (sequentially consistent atomics). An edge read from
// a stream whose owner changed is ignored — that transaction ended — and a
// chain longer than the streams counts as a cycle, so the walk errs only
// towards refusing.
func (t *CommitStatus) waitCycle(waiter, head uint64) bool {
	me, cur := txKey(waiter), txKey(head)
	for range t.nstreams + 1 {
		if cur == me {
			return true
		}
		s := TxIDStream(cur)
		if cur < TxIDBase || s >= t.nstreams {
			return false
		}
		st := &t.streams[s]
		if st.owner.Load() != cur {
			return false
		}
		next := st.waitsFor.Load()
		if st.owner.Load() != cur || next == 0 {
			return false
		}
		cur = next
	}
	return true
}
