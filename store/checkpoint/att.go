package checkpoint

import (
	"errors"
	"fmt"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Active-transaction table of the paged engine (sprint 382 task 3446;
// docs/storage-format-v1.md §14.6, §15.3 step 4, §15.7 step 3; spike 3390 C5,
// C6; undo NOTE 4462 on task 3414).
//
// The ATT lists every transaction that has begun and not ended, with the heads
// of its undo chain, so that recovery can roll back the losers without scanning
// the WAL below the checkpoint's redo point. It is RAM only; the fuzzy
// checkpoint copies it into its CHECKPOINT record.
//
// A transaction owns an undo stream from its first write to its release, and
// its txid encodes that stream (mvcc.TxIDStream), so a stream holds at most
// one ACTIVE or ABORTING transaction at a time. The table is therefore a fixed
// array indexed by stream — no map, no allocation per transaction, a bound
// equal to the stream count — split into shards (stream mod shard count), each
// with its own latch.
//
// Latch protocol (3390 C6): a writer takes its transaction's shard latch after
// its page and undo latches and before its WAL reservation (latch order C5),
// holds it across the WAL append, records the new chain head with
// [ATTShard.Set] (or removes the entry with [ATTShard.Clear] when the
// transaction ends), and releases it. The checkpoint captures a shard under the
// same latch, reading the WAL insert position as the shard's capture position:
// a record appended before the capture starts below that position and its
// effect is in the captured entry; a record appended after starts at or above
// it, and recovery applies it on top of the entry (§15.7 step 3). The append
// under the latch is O(1) and never does I/O (3390 C6), so the latch is a leaf
// held for a bounded number of instructions. The one exception is a COMMIT
// record above half of the WAL buffer: its append writes the record, up to
// 16 MiB, to the log under the latch. That write waits for no latch, so the
// order holds; the other streams of the shard, and a capture, wait for it.

// DefaultATTShards is the shard count of an [ATT] when [NewATT] is given 0.
// Sixty-four shards keep 1 024 concurrent writers at 16 per latch on average,
// with one 64-byte latch line each.
const DefaultATTShards = 64

// maxATTShards bounds the shard count: the CHECKPOINT record stores it as a
// u16 (§14.6), and a shard with no stream would be dead weight.
const maxATTShards = mvcc.MaxUndoStreams

// ErrATTConflict is returned by [ATTShard.Set] when the entry's stream already
// holds a different transaction: two live transactions on one stream violate
// the stream-ownership invariant, a caller bug the table refuses to hide.
var ErrATTConflict = errors.New("checkpoint: ATT stream already holds another transaction")

// ErrATTInvalid is returned by [ATTShard.Set] for an entry the CHECKPOINT
// record could not carry (txid 0, unknown state) or whose stream is not served
// by the shard the caller latched.
var ErrATTInvalid = errors.New("checkpoint: invalid ATT entry")

// attShard is one shard: its latch and the entries of its streams. The latch
// sits on its own cache line so that writers on different shards never share
// one.
type attShard struct {
	mu sync.Mutex
	_  [56]byte
}

// ATT is the active-transaction table of the paged engine.
//
// ATT is safe for concurrent use by any number of goroutines: every entry is
// read and written only under its shard's latch ([ATT.Latch]), and
// [ATT.Capture] takes each shard latch in turn, never two at once.
type ATT struct {
	shards  []attShard
	entries []wal.ATTEntry // indexed by stream; TxID 0 = empty
	n       int            // shard count
}

// ATTShard is a latched shard of an [ATT], returned by [ATT.Latch]. Its
// methods may be called only by the goroutine that latched it, between
// [ATT.Latch] and [ATTShard.Unlock].
type ATTShard struct {
	att   *ATT
	index int
}

// NewATT returns an empty table with shards shards (0 selects
// [DefaultATTShards]). It returns an error wrapping [ErrATTInvalid] when shards
// is negative or above the stream count.
func NewATT(shards int) (*ATT, error) {
	if shards == 0 {
		shards = DefaultATTShards
	}
	if shards < 0 || shards > maxATTShards {
		return nil, fmt.Errorf("%w: %d shards, want 1..%d", ErrATTInvalid, shards, maxATTShards)
	}
	return &ATT{
		shards:  make([]attShard, shards),
		entries: make([]wal.ATTEntry, mvcc.MaxUndoStreams),
		n:       shards,
	}, nil
}

// Shards returns the table's shard count.
func (a *ATT) Shards() int { return a.n }

// Latch locks the shard serving txid's stream and returns it. The caller holds
// it across the WAL append that changes the transaction's undo chain and
// releases it with [ATTShard.Unlock]. It blocks only behind another holder of
// the same shard, which holds it for a bounded section, free of I/O except for
// the append of a very large COMMIT record (see the file comment).
func (a *ATT) Latch(txid uint64) ATTShard {
	i := mvcc.TxIDStream(txid) % a.n
	a.shards[i].mu.Lock()
	return ATTShard{att: a, index: i}
}

// Set records e as the entry of e.TxID's stream: the transaction's TXHDR
// pointer, its newest undo record, its next record to undo after its last CLR
// (0 = none) and its state. The entry's Shard field is ignored (the capture
// sets it). It returns an error wrapping [ErrATTInvalid] for txid 0, an
// unknown state, or a stream this shard does not serve, and [ErrATTConflict]
// when the stream holds another transaction.
func (s ATTShard) Set(e wal.ATTEntry) error {
	if e.TxID == 0 || (e.State != wal.ATTActive && e.State != wal.ATTAborting) {
		return fmt.Errorf("%w: txid %#x state %d", ErrATTInvalid, e.TxID, e.State)
	}
	stream := mvcc.TxIDStream(e.TxID)
	if stream%s.att.n != s.index {
		return fmt.Errorf("%w: txid %#x (stream %d) not served by shard %d", ErrATTInvalid, e.TxID, stream, s.index)
	}
	slot := &s.att.entries[stream]
	if slot.TxID != 0 && slot.TxID != e.TxID {
		return fmt.Errorf("%w: stream %d holds %#x, set %#x", ErrATTConflict, stream, slot.TxID, e.TxID)
	}
	e.Shard = 0
	*slot = e
	return nil
}

// Clear removes txid's entry, when present: the transaction has ended
// (COMMIT or END appended under this latch). Clearing an absent or replaced
// entry does nothing.
func (s ATTShard) Clear(txid uint64) {
	stream := mvcc.TxIDStream(txid)
	if stream%s.att.n != s.index {
		return
	}
	if slot := &s.att.entries[stream]; slot.TxID == txid {
		*slot = wal.ATTEntry{}
	}
}

// Unlock releases the shard. The ATTShard must not be used afterwards.
func (s ATTShard) Unlock() {
	s.att.shards[s.index].mu.Unlock()
}

// LockTx locks the shard serving txid's stream: [ATT.Latch] in the form the
// undo store consumes through its ActiveTxTable interface (store/undo cannot
// name this package's ATTShard; the txid selects the shard again in every
// call, so no handle is boxed or allocated). The caller follows the latch
// protocol of the file comment and releases with [ATT.UnlockTx].
func (a *ATT) LockTx(txid uint64) {
	a.shards[mvcc.TxIDStream(txid)%a.n].mu.Lock()
}

// UnlockTx releases the shard LockTx(txid) locked.
func (a *ATT) UnlockTx(txid uint64) {
	a.shards[mvcc.TxIDStream(txid)%a.n].mu.Unlock()
}

// SetLocked is [ATTShard.Set] for a caller holding LockTx(e.TxID).
func (a *ATT) SetLocked(e wal.ATTEntry) error {
	return ATTShard{att: a, index: mvcc.TxIDStream(e.TxID) % a.n}.Set(e)
}

// ClearLocked is [ATTShard.Clear] for a caller holding LockTx(txid).
func (a *ATT) ClearLocked(txid uint64) {
	ATTShard{att: a, index: mvcc.TxIDStream(txid) % a.n}.Clear(txid)
}

// Capture appends every entry to dst and, per shard, the capture position to
// pos (pos[i] for shard i), and returns both extended slices. Each shard is
// captured under its latch, and insertPos — the WAL insert position — is read
// inside that latch, so the shard's entries reflect exactly the records that
// start below its capture position (see the file comment). The caller reads
// its redo point before calling Capture, so every capture position is at or
// above it. Each appended entry has its Shard field set.
func (a *ATT) Capture(dst []wal.ATTEntry, pos []uint64, insertPos func() int64) ([]wal.ATTEntry, []uint64) {
	for i := range a.n {
		sh := &a.shards[i]
		sh.mu.Lock()
		p := insertPos()
		for stream := i; stream < len(a.entries); stream += a.n {
			if e := a.entries[stream]; e.TxID != 0 {
				e.Shard = uint16(i) // i < a.n <= maxATTShards (4 096)
				dst = append(dst, e)
			}
		}
		sh.mu.Unlock()
		if p < 0 {
			p = 0
		}
		pos = append(pos, uint64(p))
	}
	return dst, pos
}
