package undo

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime/pprof"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Crashpoints of purge (internal/crashpoint; crash battery, sprint 382 task
// 3480). No-ops without the gograph_crashinject build tag.
const (
	// CrashpointRecordPurged is hit after the RecordPurger finished one
	// record's data-side work and its id, if any, was released, before the
	// stream head moves past the record.
	CrashpointRecordPurged = "undo.purge.record-purged"
	// CrashpointAdvanceLogged is hit after a PURGE ADVANCE record moved a
	// stream head and freed its pages.
	CrashpointAdvanceLogged = "undo.purge.advance-logged"
)

// purge.go — undo purge, the successor of the current engine's vacuum (sprint
// 382 task 3428; docs/storage-format-v1.md §13.2, §14.5 PURGE, §15.6; undo
// design N2 §3.2, §4; 3390 C5, C10, C13; decisions D5b, D9a).
//
// # Order and condition
//
// Every undo stream is a commit-ordered history list: a stream is held by one
// writer at a time and the next holder allocates its commit timestamp after
// the previous one published (undo design §3.2). The stream directory entry's
// head names the oldest unpurged TXHDR (§13.2). Purge keeps a min-heap of the
// streams whose head transaction has ended, keyed by
//
//   - the commit timestamp of a COMMITTED head,
//   - freeTS+1 of a ROLLED_BACK head (its entry is ABORTED(freeTS)), so the
//     test below is mvcc.AbortedEntryReclaimable's (3390 C10),
//   - for a head whose entry is absent from the commit-status table — a
//     transaction of a previous incarnation (no snapshot survives a restart,
//     undo design §6.4) — the commit timestamp its TXHDR holds, 0 for a
//     ROLLED_BACK one. That timestamp is at or below the clock floor restored
//     at open, so such a head precedes every head of this incarnation. The
//     refresh bounds it by the visible frontier at that moment
//     (mvcc.Clock.ReadTS), which is never below that floor: a timestamp above
//     it is corruption and fail-stops the store (rmp #3768). A
//     head this process already forgot is done (already purged, awaiting its
//     ADVANCE) and keyed 0.
//
// A pass samples the visible frontier, then the horizon
// (mvcc.Horizon.Oldest(frontier): the fallback is sampled first, as the
// horizon's contract requires), and purges heap tops while key ≤ horizon; a
// head absent from the table is visible to every snapshot and is purged
// whatever its key. So committed transactions are purged in commit order
// across all streams, after a restart too: the data-side purgers rely on it
// (store/index.Purger and the superseded walk of store/record.SlotPurger
// reach an earlier transaction's version only through the newer versions of
// the same chain, which a later transaction's purge cuts or clears). Keyed 0,
// the heads of a previous incarnation were drained stream by stream; a delete
// purged before an earlier label removal of the same node cleared its slot,
// and the removal's purge then found nothing to reach and left the label's
// token-index bit for ever (rmp #3755). An
// undo record of T is needed only by snapshots that began before T committed,
// so T is purged when T.commitTS ≤ horizon (format §15.6).
//
// # Steps for one transaction T (undo design §4.2)
//
//  1. Walk T's records forward from its TXHDR. The records are copied out
//     through the purge's Vacuum ring (pagecache.Vacuum: purge does not flush
//     the shared cache); no undo latch is held while the data side latches a
//     data page (3390 C5). See "The image of a page".
//  2. Hand every record that needs data-side work to the [RecordPurger]: an
//     UPDATE with FlagPurgeAction of a COMMITTED T (tombstone removal, id
//     release, overflow-chain free, stale index entries — one PURGE REMOVE
//     record guarded by "the record still carries T's version", so a re-run
//     after a crash is idempotent), or an UPDATE with FlagInserted on a node
//     or relationship of a ROLLED_BACK T (the id returns to the free set,
//     D5b), or an IDXINS or IDXBIT record of a ROLLED_BACK T (the index
//     purger re-checks a no-flip record's entry, rmp #3739). A committed T without TXHDR HAS_PURGE_WORK is skipped page by
//     page (firstTxHdrOff).
//  3. Forget T in the commit-status table (mvcc.CommitStatus.Forget); its
//     stamps then resolve as absent — committed and visible to every snapshot,
//     which is true since T.commitTS ≤ horizon.
//  4. Advance the directory head past T and free the undo pages wholly before
//     the new head (one PURGE ADVANCE record: directory PUT + MAP_SET FREE).
//     A T without purge work only moves the head in memory: see the next section.
//
// # A run of transactions without purge work (rmp #4221)
//
// Most transactions leave purge nothing to do but step 3. For those it reads no page, because each
// transaction hands purge what the pages would say (note.go), and it logs no record of
// their own: it moves purgeStream.head in memory, and at the end of the pass one PURGE ADVANCE record
// moves the heads of all such streams in one directory page ([Purger.logHeads]). A record is a list of
// changes to pages, so this one needs no other format: its block of the directory page has one
// change for each entry. A head that has left its page is logged with the frees of the
// pages behind it, as one record for the stream ([Purger.freeChunk]).
//
// The head in the directory (purgeStream.dirHead) is then behind for a while, and a crash can leave it
// behind for good. That is sound:
//
//   - the transactions between the two heads are committed and have no HAS_PURGE_WORK. An open purges
//     them again: it hands out no record of them, follows no link, and reads the pages from the
//     head in the directory on;
//   - those pages are all there. No page of the stream is freed but in a record that moves the
//     head in the directory past it, or when the advance of that very head is deferred:
//     [purgeStream.freeLimit] is the head in the directory;
//   - a T with purge work, or one that was rolled back, still has its own record at once, before
//     purge takes the next transaction, and it moves the head past the run before T too. So the
//     rule of rmp #4111 below holds as before: it is about transactions whose records an open would hand
//     out.
//
// # Bounded ADVANCE records and leftover pages
//
// One ADVANCE record moves the head and frees at most advanceMaxPages pages,
// in ascending page sequence, starting at the oldest page not yet freed, with
// at most two distinct space-map pages, so the record fits the WAL credits of
// one own record (ownRecordCredits: three blocks, each at most one page image).
// The pages of a larger transaction are freed by further ADVANCE records that
// move only the free-from page. Every ADVANCE sets the directory entry's
// free-from page (§13.2 word 3, D614) to the oldest page it leaves allocated,
// in the same record as the MAP_SET FREE of the pages before it: redo restores
// both or neither, so after a crash the entry names exactly the pages still to
// free — none freed twice, none leaked — and [Purger.Start] reads one page
// header to resume, however many pages a lagging purge left.
//
// An entry written before the free-from page existed holds 0 there. For such
// a stream Start falls back to the walk backward from the head page through
// prevPage links while each page is ALLOCATED in the space map, belongs to the
// stream and carries the expected sequence; a freed page reallocated since
// breaks the chain at the first check that fails. The stream's next ADVANCE
// writes the free-from page, so the walk runs until purge first frees pages
// of that stream.
//
// # Head positions
//
// When T is the newest transaction of its stream, the new head is the
// position where the next TXHDR will be appended (§13.2): the end of T's last
// record, or offset 64 of a page already linked after it. An end at the very
// end of a full page has no valid pointer form (offset > PageSize−16); the
// advance is then deferred until the next transaction links its page (T is
// already forgotten and its data-side work done; only the head waits).
//
// While the advance is deferred, purge frees T's pages before the page T ends
// at, by ADVANCE records that do not move the head (D646). The free-from page
// then follows the head's page: the head names a purged TXHDR whose page may
// be freed and reused, so purge never reads it again, and the stream holds one
// live page instead of every page of T. Without these frees, a store whose
// live undo space reached its limit on such a stream admitted no writer — none
// could link the page the advance waits for — for ever (task 3532 FINDING).
// [Purger.Start] recognises the state by a free-from page whose sequence
// exceeds the head's page sequence: it reads neither the head's page nor T's
// records, and resumes the walk at the free-from page.
//
// # A purged transaction is not walked again (rmp #4111)
//
// The rule: no page of undo.bin is used again while a walk that an open can begin
// may still reach it. The walk of a committed T reaches the undo of the transactions
// that wrote the same entities later (internal/versionpath): their back-links lead
// down to T, and purge leaves a link in place where it had nothing to free. Those
// transactions are purged after T, and their pages are then freed and used again. So
// that T is purged must be durable before purge takes the next transaction.
//
// The ADVANCE that moves the head past T says it. While the advance is deferred, a
// PURGE ADVANCE record that clears HAS_PURGE_WORK in T's TXHDR does ([Purger.logPurged]):
// after an open the walk then looks for T's end and hands out no record. It is logged
// before anything else of the deferral, so its log position is below that of every
// page freed later. A crash that loses it loses those frees too, and T is walked
// through undo that is still there. The flag of a rolled-back T is not used: its walk
// is repeated after an open, follows no link into undo that may be purged, and finds its
// work done.
//
// The code before this rule did not log the record, and what it left on disk looks as a T
// that was never purged. So a T that was committed before the open is walked with
// [Store.ReadLive], which checks a link before it uses it. Purge goes in commit order: above
// an unpurged T every version is of an unpurged transaction, and a link that leads to no
// live record proves that T is purged ([Purger.purgedBefore]). The rest of T is then
// skipped, and T is marked.
//
// The walk of such a T does no harm before it meets that link, even when a page used
// again holds a record that fits. Every link it follows was written after the newest cut
// of the chain, and a page used again holds what was written later still, so each record
// of the entity that it can meet is newer than the cut. A record that names R of T is
// therefore the one that replaced T's version, in a chain that no purge has cut: nothing
// that the two versions name has been freed.
//
// # The image of a page (rmp #4182)
//
// Purge reads undo records in a private image of one page. The image grows with the walk, by
// [imgChunk] bytes or one record, and later transactions of the same page go on in it, so the
// bytes of a page are copied about once. That is right because an undo page only grows
// until it is freed, with three exceptions:
//
//   - the TXHDR of a transaction changes when it ends: [Purger.refresh] copies it again;
//   - purge cuts back-links ([Store.CutBackLink]): [Purger.takeCuts] cuts them in the image too;
//   - purge clears a flag of a TXHDR ([Purger.logPurged]) and drops the image.
//
// Only purge frees undo pages. It drops the image when it frees its page, and at the beginning
// of each pass.
//
// # Goroutine
//
// One purge worker per store (3390 C13), labelled gograph=undo-purge and
// store=<PurgeConfig.Label>, started by [Purger.Start] and stopped by
// [Purger.Close] or its context. wake.go says when it runs. A pass is bounded by
// [PurgeConfig.MaxTxs] transactions and [PurgeConfig.MaxRecords] records; a
// transaction larger than the record budget is resumed at the next pass.

// Purge bounds and defaults.
const (
	// DefaultPurgeMaxTxs bounds the transactions one pass purges (InnoDB
	// innodb_purge_batch_size insight, undo design §4.1).
	DefaultPurgeMaxTxs = 256
	// DefaultPurgeMaxRecords bounds the undo records one pass visits.
	DefaultPurgeMaxRecords = 16384
	// MaxPurgeHooks bounds the subscribers of one purge.
	MaxPurgeHooks = 8
	// advanceMaxPages bounds the undo pages one PURGE ADVANCE record frees.
	advanceMaxPages = 64
	// advanceMaxMaps bounds the distinct space-map pages of one ADVANCE.
	advanceMaxMaps = 2
	// advanceBodyBytes is the PURGE ADVANCE body: stream u16, reserved u16,
	// freed u32, newHead u64, newHeadSeq u64.
	advanceBodyBytes = 24
	// purgeMinBackoff and purgeMaxBackoff bound the wait after a pass that left work: from the
	// first, doubled, after a busy latch, and the second where another goroutine must act first.
	purgeMinBackoff = time.Millisecond
	purgeMaxBackoff = 100 * time.Millisecond
	// imgChunk is how many bytes of a page purge copies at a time, unless a record is longer.
	imgChunk = 1024
	// purgeStreamBytes is the RAM charged per stream of purge state.
	purgeStreamBytes = 160
)

// Errors of purge.
var (
	// ErrPurgeConfig reports a [PurgeConfig] purge cannot run with.
	ErrPurgeConfig = errors.New("undo: invalid purge configuration")
	// ErrPurgeClosed reports a call after [Purger.Close].
	ErrPurgeClosed = fmt.Errorf("undo: purge closed: %w", pagefile.ErrStoreClosed)
	// ErrPurgeFailed is the fail-stop state of purge: a data-side action or a
	// structural check failed. [Purger.Err] wraps it with the cause; the
	// worker has stopped, so undo space is no longer reclaimed and writers
	// eventually receive [ErrUndoSpace].
	ErrPurgeFailed = errors.New("undo: purge failed; purge stopped")
)

// PurgeTx describes the transaction a [RecordPurger] call purges.
//
// A PurgeTx is a plain value and safe for concurrent use.
type PurgeTx struct {
	// TxID is the transaction id (with its flag bits, as its TXHDR holds it).
	TxID uint64
	// CommitTS is the commit timestamp of a COMMITTED transaction; 0 for a
	// ROLLED_BACK one.
	CommitTS uint64
	// State is TxCommitted or TxRolledBack.
	State TxState
	// Earlier reports that the transaction ended before the store was opened. An
	// earlier process may have purged it already (rmp #4111): its version chains must
	// be read with [Store.ReadLive].
	Earlier bool
	// Horizon is a lower bound of every snapshot a reader may still hold:
	// the highest horizon any purge pass of this process has used, and at
	// least the visible frontier at [Purger.Start]. No transaction with a
	// commit timestamp above it has been purged (rmp #3739).
	Horizon uint64
}

// ReleasedID names an id a [RecordPurger] returned to its free set (the free
// bit set in its PURGE REMOVE record). A zero Kind means none.
//
// A ReleasedID is a plain value and safe for concurrent use.
type ReleasedID struct {
	Kind pagefile.IDKind
	ID   uint64
}

// RecordPurger applies the data-record side of purge for one undo record
// (format §14.5 PURGE REMOVE, §15.6; undo design §4.2 step 3; D5b, D9a).
//
// Purge calls PurgeRecord on its worker goroutine, holding no latch, with the
// record copied out of its undo page (3390 C5), for:
//
//   - every UPDATE record with [FlagPurgeAction] of a COMMITTED transaction:
//     a delete stamp to remove, the stale index entries of the replaced
//     version, the overflow chain or run it no longer references, the id of a
//     deleted record to release;
//   - every UPDATE record with [FlagInserted] on a [TargetNode] or
//     [TargetRel] of a ROLLED_BACK transaction: the rollback cleared the
//     slot, and the id returns to its free set;
//   - every UPDATE record with [FlagInserted] on a [TargetDense] of a
//     ROLLED_BACK transaction: rollback removed the entry, and the sub-tree it
//     was in may be left empty;
//   - every UPDATE record with [FlagInserted] and an image on a
//     [TargetSchema] of a ROLLED_BACK transaction: the backing tree the image
//     names is released;
//   - every IDXINS and IDXBIT record of a ROLLED_BACK transaction: the index
//     purger re-checks the entry of a no-flip record, which rollback left
//     (store/index, rmp #3739), and ignores the others.
//
// The implementation X-latches the target page and checks the guard — for a
// committed transaction, the record's head still carries tx's version (stamp
// == tx.TxID or stamp == tx.CommitTS); for a rolled-back insert, the slot is
// free and the id's free bit is clear. When the guard holds it applies, in ONE
// WAL record of type PURGE, kind REMOVE, txid tx.TxID: the slot clear that
// keeps the id epoch (§7.5), the free-id bit (§12.9), the run and chain frees,
// and the removal of the stale index entries (D9a). When the guard fails it
// changes nothing, so purge re-run after a crash is idempotent. While it holds
// the target's latch it may rewrite a stamp txid → commit ts (§7.4).
//
// It returns the id whose free bit it set, if any; purge then notifies its
// [PurgeHook]s. rec's Key and Image alias purge's buffer and are valid only
// during the call.
//
// An error does not mean that nothing was logged: a purge that needs several
// WAL records (a chained user key freed batch by batch, with a resumable
// purge cursor in its KEY_BY_ID entry) may fail after some of them are
// durable. Purge retries the record from the start, so implementations must
// be idempotent and resumable: a retry finds the progress already logged and
// completes the rest. ctx's error, pagecache.ErrWouldBlock (a busy page
// latch; purge runs under pagecache.TryOnly, format §15.1) and an error that
// may pass ([pagecache.Transient]: no page frame, a full device, a failed read)
// make purge retry the record at its next pass; any other error fail-stops purge.
//
// An id that this call freed is returned also with an error: the retry finds it free.
//
// The data-side implementation belongs to the record and index layers (tasks
// 3436 slot free, epoch, chain and page frees; 3425 version guard; 3438 index
// entries). Implementations are called by one goroutine at a time.
type RecordPurger interface {
	PurgeRecord(ctx context.Context, tx PurgeTx, rec *Record) (ReleasedID, error)
}

// PurgeHook receives purge's notifications (task 3428: "purge horizon
// notifications consumed by id allocators, index removal and space
// reclamation"). It is called on the purge goroutine and must not block.
//
// Implementations are safe for concurrent use with their other users.
type PurgeHook interface {
	// IDReleased reports an id whose free bit a PURGE REMOVE record set.
	IDReleased(kind pagefile.IDKind, id uint64)
	// PurgedThrough reports that every transaction committed at or below
	// commitTS is purged: pages and chains its predecessors freed may be
	// reused (format §6, §15.6). It is called with increasing values.
	PurgedThrough(commitTS uint64)
}

// IDReleaseHook forwards released ids to the dense id allocators
// (pagefile.IDAllocator.Release, task 3416). A nil allocator ignores its kind.
//
// IDReleaseHook is safe for concurrent use: it only calls the allocators'
// concurrent-safe Release.
type IDReleaseHook struct {
	Nodes *pagefile.IDAllocator
	Rels  *pagefile.IDAllocator
}

// IDReleased implements [PurgeHook].
func (h IDReleaseHook) IDReleased(kind pagefile.IDKind, id uint64) {
	switch {
	case kind == pagefile.IDNode && h.Nodes != nil:
		h.Nodes.Release(id)
	case kind == pagefile.IDRel && h.Rels != nil:
		h.Rels.Release(id)
	}
}

// PurgedThrough implements [PurgeHook]; the id allocators need only the
// releases.
func (IDReleaseHook) PurgedThrough(uint64) {}

// PurgeConfig configures [NewPurger]. Purge uses, but does not own, every
// component it names except Ring, which it closes in [Purger.Close].
//
// A PurgeConfig is a plain value; NewPurger does not retain it.
type PurgeConfig struct {
	// Store is the undo store purged.
	Store *Store
	// Status is the commit-status table whose entries purge forgets.
	Status *mvcc.CommitStatus
	// Horizon and Clock give the purge horizon: Horizon.Oldest(Clock.ReadTS()).
	Horizon *mvcc.Horizon
	Clock   *mvcc.Clock
	// Ring is a pagecache.Vacuum ring purge reads undo history through;
	// purge owns it from NewPurger on.
	Ring *pagecache.Ring
	// Actions applies the data-record side.
	Actions RecordPurger
	// Hooks are notified of released ids and of the purged-through
	// timestamp; at most MaxPurgeHooks.
	Hooks []PurgeHook
	// AfterPass, when non-nil, is called on the purge goroutine at the end of every pass,
	// under pagecache.TryOnly, for work that a record purger put off; it reports whether it
	// did some. After a [pagecache.Transient] error it is called again 10 ms to 1 s later, and
	// purge goes on meanwhile; its other errors are treated as those of Actions.
	AfterPass func(ctx context.Context) (progress bool, err error)
	// Retention, when non-nil, is enforced after every pass (task 3429).
	Retention *Retention
	// Acct, when non-nil, is charged for purge's per-stream state.
	Acct *memtrack.Account
	// MaxTxs and MaxRecords bound one pass; 0 selects the defaults.
	MaxTxs, MaxRecords int
	// Label names the store in its goroutines' pprof labels ("store"), so
	// the goroutines of two stores in one process are told apart; empty
	// selects "paged".
	Label string
}

// Stream classes of purge state.
const (
	classIdle uint8 = iota // no ended transaction at the head
	classHeap              // ended head, in the heap
	// classPending: an ended head that waits for something the heap key does not say. When it
	// waits for the end of its own transaction (not done) every pass looks at it again; when
	// its advance waits for the next page (done), the next end of a transaction in the stream
	// marks it.
	classPending
)

// purgeStream is purge's RAM state of one undo stream. It is touched only by
// the purge goroutine (and by Start before the goroutine exists).
type purgeStream struct {
	head    Ptr    // where the oldest transaction that is not purged begins
	headSeq uint64 // pageSeq of head's page
	// dirHead and dirSeq are the head that the directory entry holds, as last read or logged. They
	// are behind head while the stream is in Purger.moved.
	dirHead  Ptr
	dirSeq   uint64
	freeFrom uint64 // oldest page not yet freed; head's page when none
	freeSeq  uint64
	// deferPage and deferSeq name the full page the purged head transaction
	// ends at while its advance is deferred: pages before it may be freed
	// although the head is not moved. 0 when no advance is deferred or the
	// end is not yet found again after an open.
	deferPage uint64
	deferSeq  uint64

	tx       Ptr // head transaction's TXHDR; 0 = none, or the head has moved past it
	txid     uint64
	gone     uint64 // the transaction purged last, for the record that moves the head
	notes    uint64 // the number of notes taken or passed over (note.go)
	commitTS uint64
	key      uint64
	walk     Ptr // resume position of the record walk; 0 = after the TXHDR
	end      Ptr // set when the walk found T's end
	endSeq   uint64
	state    TxState
	txFlags  uint8
	absent   bool // the entry is absent from the commit-status table
	done     bool // data-side work and Forget completed
	handed   bool // an earlier process purged it: no record is handed out ([Purger.purgedBefore])
	floor    bool // counted in Store.floorPages: no unpurged transaction (D652)
	noted    bool // every transaction from the head on has a note, or will have one when it ends
	class    uint8
	hpos     int32
}

// freeLimit returns the page before which the stream's pages may be freed, and
// its sequence: the page of a deferred advance, otherwise that of the head in the directory.
func (ps *purgeStream) freeLimit() (page, seq uint64) {
	if ps.deferPage != 0 {
		return ps.deferPage, ps.deferSeq
	}
	return ps.dirHead.Page(), ps.dirSeq
}

// Purger is the undo purge of one store: one worker goroutine walking the
// history lists in commit order up to the horizon (see purge.go).
//
// Purger is safe for concurrent use: [Purger.Notify], [Purger.Stats],
// [Purger.Err] and [Purger.PurgedThrough] may be called from any goroutine;
// [Purger.Start] and [Purger.Close] are serialised by an internal mutex. All
// purge state is owned by the worker goroutine.
type Purger struct {
	label   string // pprof "store" label
	s       *Store
	status  *mvcc.CommitStatus
	horizon *mvcc.Horizon
	clock   *mvcc.Clock
	ring    *pagecache.Ring
	actions RecordPurger
	hooks   []PurgeHook
	ret     *Retention
	// afterPass is PurgeConfig.AfterPass.
	afterPass func(ctx context.Context) (bool, error)
	// afterErr is the transient error of its last call, afterWait the wait after it and
	// afterDue its end; the last two belong to the purge goroutine.
	afterErr  atomic.Pointer[error]
	afterWait time.Duration
	afterDue  time.Time
	acct      *memtrack.Account
	acctB     int64
	maxTxs    int
	maxRecs   int

	streams []purgeStream
	heap    []int32
	// todo are the streams whose head a pass must read again, filed those with a class other
	// than idle, left those with pages to free before the free limit. A pass looks at these
	// alone, so its work does not grow with the streams that nobody uses.
	todo, filed, left streamSet
	// moved are the streams whose head has moved since it was logged ([Purger.logHeads]).
	moved streamSet

	// hw is the highest horizon a pass has used, at least the visible
	// frontier at Start: no reader is below it and no transaction committed
	// above it is purged (PurgeTx.Horizon). Purge goroutine only after Start.
	hw uint64

	// Worker scratch.
	img      [pagefile.PageSize / 8]uint64
	imgPage  uint64 // page held in img; 0 = none
	imgInfo  PageInfo
	imgFrom  int    // img holds the bytes [imgFrom, imgTo) of the page, below its lower
	imgTo    int    //
	imgCuts  uint64 // Store.cuts that img has taken in
	recBytes [MaxRecordBytes]byte
	hdr      [8]uint64
	ops      [1 + advanceMaxMaps]wal.OpBuffer
	main     []byte
	changes  []pagecache.PageChange
	prec     pagecache.PageRecord
	log      pagecache.LogBuffer
	credits  wal.Credits
	frees    [advanceMaxPages]freePage

	wake        chan struct{}
	wakePending atomic.Bool
	// stirs carries one word for each pass that something waits for one soon; stirred is set
	// from then until the next pass begins (wake.go).
	stirs   chan struct{}
	stirred atomic.Bool
	// unseen counts the transactions that ended since the last pass began, seenPages is the
	// number of undo pages held at the end of the last pass.
	unseen    atomic.Int64
	seenPages atomic.Int64
	// wakeBelow makes the end of a reader tell the worker when the reader started below it
	// ([Purger.ReaderEnded]). Written by the passes, and by [Purger.txEnded].
	wakeBelow atomic.Uint64
	// paced are the writers that wait for the pace of purge, waiting their number (pace.go).
	paced   pacedWriters
	waiting atomic.Int64
	// again reports that the last pass left something that no wake is sure to announce.
	again bool

	lifeMu  sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	done    chan struct{}

	failed        atomic.Pointer[error]
	retrying      atomic.Pointer[error] // the transient error of the last pass
	running       atomic.Bool
	purgedThrough atomic.Uint64
	// reached counts the passes that ran to their end: neither a busy latch nor an
	// error stopped them.
	reached atomic.Uint64
	history atomic.Int64
	// oldest is the timestamp of the oldest ended transaction not purged, 0 for none;
	// passFrom the frontier at the beginning of the pass that is on, 0 for none ([Purger.lagTS]).
	oldest, passFrom atomic.Uint64
	// heldTS is the start of the oldest snapshot that keeps purge from history,
	// heldSince the time in Unix nanoseconds at which a pass first met it; 0 when none
	// does. Written by the passes only.
	heldTS    atomic.Uint64
	heldSince atomic.Int64
	// aim is the horizon purge is on the way to, aimSince the time in Unix nanoseconds at
	// which it set out, isBehind whether it has not arrived. Written by the passes only.
	aim      atomic.Uint64
	aimSince atomic.Int64
	isBehind atomic.Bool

	starts, exits, passes, txs, recs, actionsN, ids, advances, pagesFreed, deferred, repeated, busy atomic.Uint64

	// passEnd is a test seam (export_test.go): when set, a pass calls it once its work is done,
	// before it says which readers it waits for. idle, when above 0, is the wait after a
	// pass that ran to its end, unless something wakes the worker. Unset outside tests.
	passEnd atomic.Pointer[func()]
	idle    atomic.Int64

	// looked is a test seam (export_test.go): when set, it is called for each look at the horizon
	// that [Purger.behind] takes. Nil outside tests.
	looked atomic.Pointer[func()]
	// loadFault is a test seam (export_test.go): when set, loadPage calls it
	// before copying a page and returns its error. Nil outside tests.
	loadFault atomic.Pointer[func(page uint64) error]
	// copied is a test seam (export_test.go): when set, it is called with the size in bytes of
	// each copy into img. Nil outside tests.
	copied atomic.Pointer[func(page uint64, bytes int)]
	// readyFault is a test seam (export_test.go): when set and it returns
	// true for a head transaction's txid, ready reports that head not yet
	// released, as between a commit's publication and its stream release.
	// Nil outside tests.
	readyFault atomic.Pointer[func(txid uint64) bool]
	// holdFrees is a test seam (export_test.go): when set and it returns true
	// for a stream, the pass skips that stream's leftover frees, as a purge
	// that lags behind its head advances. Nil outside tests.
	holdFrees atomic.Pointer[func(stream int) bool]
	// deferStep is a test seam (export_test.go): when set, it is called on the purge
	// goroutine, which holds no latch, when the advance of a purged transaction is
	// deferred, before (marked false) and after (true) the record that says so. It
	// returns whether to log the record. Nil outside tests.
	deferStep atomic.Pointer[func(marked bool) bool]
}

// syncFloor counts stream i in the store's idle-stream pages exactly while
// purge's view of it holds no unpurged transaction — no transaction at or
// after the head, or the head transaction purged (an advance pending or
// deferred) — and the stream has a page (space.go, D652). An unknown state (a
// failed refresh) is not counted: live space is then over-, never
// under-estimated.
func (p *Purger) syncFloor(i int, known bool) {
	ps := &p.streams[i]
	want := known && ps.head != 0 && (ps.tx == 0 || ps.done)
	if want == ps.floor {
		return
	}
	ps.floor = want
	if want {
		p.s.floorPages.Add(1)
	} else {
		p.s.floorPages.Add(-1)
	}
}

// headFreed reports whether frees under a deferred advance passed the head's
// page: the head's page is freed, and may be reused, so it must not be read.
func (ps *purgeStream) headFreed() bool { return ps.freeSeq > ps.headSeq }

// PurgeStats is a point-in-time view of purge. It is a plain value.
type PurgeStats struct {
	// Running reports whether the worker goroutine is alive; Starts and
	// Exits count its lifecycle.
	Running       bool
	Starts, Exits uint64
	// Passes counts passes; Transactions the transactions purged; Records
	// the undo records visited; Actions the RecordPurger calls; IDsReleased
	// the ids those released.
	Passes, Transactions, Records, Actions, IDsReleased uint64
	// Advances counts ADVANCE records; PagesFreed the undo pages they freed;
	// Deferred the head advances deferred at a full page.
	Advances, PagesFreed, Deferred uint64
	// Repeated counts the transactions met after an open that a process of a build from
	// before rmp #4111 had purged and not marked.
	Repeated uint64
	// Busy counts passes a busy page latch ended early (try-acquisition,
	// format §15.1); the pass resumes at its next run.
	Busy uint64
	// PurgedThrough is the purged-through commit timestamp.
	PurgedThrough uint64
	// History is the number of streams whose head transaction has ended and
	// is not yet purged, as the last pass counted them, and at least 1 while a
	// transaction has ended that no pass has looked at — not a purged one whose
	// head advance waits for the stream's next page (Deferred); LagTS is the visible frontier minus the oldest such
	// commit timestamp at the end of the last pass (purge lag, undo design
	// §7).
	History int
	LagTS   uint64
	// HeldFor is how long the oldest snapshot has kept purge from history that it
	// would free otherwise, 0 when none does. It counts from the pass that first met
	// the snapshot in its way, so a snapshot that nothing was committed after is not
	// counted. HeldCommits is the number of commits after that snapshot.
	HeldFor     time.Duration
	HeldCommits uint64
}

// freePage is one page an ADVANCE frees.
type freePage struct {
	page, next, txid uint64
	mapPage, group   uint64
	idx              uint32
}

// NewPurger returns the purge of cfg.Store. It validates the configuration,
// charges its per-stream state to cfg.Acct and registers itself with the store
// (so space pressure wakes it). It reads no page; [Purger.Start] does.
func NewPurger(cfg *PurgeConfig) (*Purger, error) {
	switch {
	case cfg == nil:
		return nil, fmt.Errorf("%w: nil configuration", ErrPurgeConfig)
	case cfg.Store == nil || cfg.Status == nil || cfg.Horizon == nil || cfg.Clock == nil || cfg.Ring == nil || cfg.Actions == nil:
		return nil, fmt.Errorf("%w: store, commit-status table, horizon, clock, ring and actions are required", ErrPurgeConfig)
	case cfg.Ring.Strategy() != pagecache.Vacuum:
		return nil, fmt.Errorf("%w: ring strategy %s, want %s", ErrPurgeConfig, cfg.Ring.Strategy(), pagecache.Vacuum)
	case cfg.Status.Streams() != cfg.Store.Streams():
		return nil, fmt.Errorf("%w: commit-status table serves %d streams, undo store %d", ErrPurgeConfig, cfg.Status.Streams(), cfg.Store.Streams())
	case len(cfg.Hooks) > MaxPurgeHooks:
		return nil, fmt.Errorf("%w: %d hooks, at most %d", ErrPurgeConfig, len(cfg.Hooks), MaxPurgeHooks)
	case cfg.MaxTxs < 0 || cfg.MaxRecords < 0:
		return nil, fmt.Errorf("%w: negative pass bound", ErrPurgeConfig)
	case cfg.Retention != nil && cfg.Retention.s != cfg.Store:
		return nil, fmt.Errorf("%w: retention of another store", ErrPurgeConfig)
	}
	for i, h := range cfg.Hooks {
		if h == nil {
			return nil, fmt.Errorf("%w: nil hook %d", ErrPurgeConfig, i)
		}
	}
	n := cfg.Store.Streams()
	p := &Purger{
		label:     storeLabel(cfg.Label),
		s:         cfg.Store,
		status:    cfg.Status,
		horizon:   cfg.Horizon,
		clock:     cfg.Clock,
		ring:      cfg.Ring,
		actions:   cfg.Actions,
		hooks:     append([]PurgeHook(nil), cfg.Hooks...),
		ret:       cfg.Retention,
		afterPass: cfg.AfterPass,
		acct:      cfg.Acct,
		maxTxs:    cfg.MaxTxs,
		maxRecs:   cfg.MaxRecords,
		wake:      make(chan struct{}, 1),
		stirs:     make(chan struct{}, 1),
	}
	if p.maxTxs == 0 {
		p.maxTxs = DefaultPurgeMaxTxs
	}
	if p.maxRecs == 0 {
		p.maxRecs = DefaultPurgeMaxRecords
	}
	need := int64(n) * purgeStreamBytes
	if p.acct != nil {
		if err := p.acct.Reserve(need); err != nil {
			return nil, fmt.Errorf("undo: purge state for %d streams: %w", n, err)
		}
		p.acctB = need
	}
	p.streams = make([]purgeStream, n)
	p.heap = make([]int32, 0, n)
	for i := range p.streams {
		p.streams[i].hpos = -1
	}
	if !cfg.Store.purger.CompareAndSwap(nil, p) {
		if p.acct != nil {
			p.acct.Release(need)
		}
		return nil, fmt.Errorf("%w: the store already has a purge", ErrPurgeConfig)
	}
	return p, nil
}

// Start loads every stream's purge state — its directory entry, its head
// transaction and the undo pages a crash left to free — adds the undo pages
// that survived the restart to the store's live count, and launches the worker
// goroutine (labelled gograph=undo-purge and store=<Label>), which runs until
// [Purger.Close] or ctx's cancellation.
//
// Start must run at open, after recovery and before the first transaction
// writes and the rollback pool starts (format §15.7), since both link undo
// pages: the live page count it adds would otherwise double count a page
// linked concurrently, and a stream that grows while it is read looks corrupt.
// Both are done when Start returns. It reads one directory entry per stream
// and, for every non-empty stream, its head and tail page (not the head's
// page when frees under a deferred advance passed it, D646) and, while purge
// has pages left to free, its free-from page and that page's space-map page:
// a bounded number of pages per stream, whatever purge left behind (D29,
// D614). A stream whose entry predates the free-from page is walked instead
// (see purge.go). It returns [ErrPurgeClosed] after Close and does nothing
// when already started.
func (p *Purger) Start(ctx context.Context) error {
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()
	if p.closed {
		return ErrPurgeClosed
	}
	if p.started {
		return nil
	}
	var live int64
	for i := range p.streams {
		n, err := p.load(ctx, i)
		if err != nil {
			return err
		}
		live += n
	}
	p.s.addLivePages(live)
	// Recovery has restored the clock: every snapshot taken from now on
	// starts at or above the frontier.
	p.hw = p.clock.ReadTS()
	lctx, cancel := context.WithCancel(ctx)
	p.started, p.cancel, p.done = true, cancel, make(chan struct{})
	done := p.done
	p.starts.Add(1)
	p.running.Store(true)
	go pprof.Do(lctx, pprof.Labels("gograph", "undo-purge", "store", p.label), func(ctx context.Context) {
		defer func() {
			p.running.Store(false)
			p.freePaced() // after that store: nobody enters any more (pace.go)
			p.exits.Add(1)
			close(done)
		}()
		p.runContained(ctx)
	})
	return nil
}

// errPurgePanic is the cause of a fail-stop raised by a panic on the purge
// goroutine ([Purger.runContained]).
var errPurgePanic = errors.New("undo: panic in the purge worker")

// runContained runs [Purger.run] on the purge goroutine, which the library
// owns. A panic (a pass calls the store's metrics backend) is recovered only
// to be reported, as CLAUDE.md allows (sprint 382 D653): it is logged and
// counted ([metrics.Contained], counter undo.purge.panics), the undo store
// fail-stops with the panic in its error — as a failed rollback job does —
// purge records the same cause in [Purger.Err], and the goroutine exits. The
// process does not crash; the next Open resumes purge from the TXHDRs.
// A runtime.Goexit is treated in the same way.
func (p *Purger) runContained(ctx context.Context) {
	returned := false
	defer func() {
		if r := metrics.Ended(recover(), returned); r != nil {
			err := metrics.Contained(r, "undo.purge.panics", errPurgePanic)
			_ = p.s.fail(err) // the store's fail-stop error is reported by every later call
			e := fmt.Errorf("%w: %w", ErrPurgeFailed, err)
			p.failed.CompareAndSwap(nil, &e)
		}
	}()
	p.run(ctx)
	returned = true
}

// Drain purges on the caller's goroutine until nothing is left that may be purged now,
// or ctx ends, or a pass fails; what it leaves, the next open purges. It stops the
// worker first. The store calls it at its close, when no reader or writer is left.
// While they write, purge often meets a latch they hold and waits, so a short session
// ends with most of its history; without the drain a store that is opened, written and
// closed again and again grew without bound (rmp #3998).
func (p *Purger) Drain(ctx context.Context) {
	p.lifeMu.Lock()
	started, cancel, done := p.started && !p.closed, p.cancel, p.done
	p.lifeMu.Unlock()
	if !started {
		return
	}
	cancel()
	<-done
	for ctx.Err() == nil && p.Err() == nil {
		progress, more, err := p.pass(ctx)
		switch {
		case errors.Is(err, pagecache.ErrWouldBlock): // a page being written back
			select {
			case <-ctx.Done():
			case <-time.After(purgeMinBackoff):
			}
		case err != nil || !progress && !more:
			return // an error stops nothing here: the next open purges the rest
		}
	}
}

// Close stops the worker and waits for it to exit (format §15.8: purge stops
// before the final checkpoint), closes the ring, releases the memory charge and
// unregisters from the store. A transaction purge was working on is resumed
// from its TXHDR at the next open; every step is idempotent. Close is
// idempotent.
func (p *Purger) Close() {
	p.lifeMu.Lock()
	if p.closed {
		p.lifeMu.Unlock()
		return
	}
	p.closed = true
	cancel, done := p.cancel, p.done
	p.lifeMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	p.ring.Close()
	// The worker has exited: nothing else touches the streams' state. With
	// no purge the idle-stream pages are counted live again.
	for i := range p.streams {
		if p.streams[i].floor {
			p.streams[i].floor = false
			p.s.floorPages.Add(-1)
		}
		p.s.streams[i].passed = p.streams[i].notes
	}
	p.s.purger.CompareAndSwap(p, nil)
	if p.acct != nil && p.acctB > 0 {
		p.acct.Release(p.acctB)
		p.acctB = 0
	}
}

// Notify wakes the worker for a pass at once. It never blocks: a wake already pending
// absorbs it. The store calls it under space pressure. The end of a transaction does not:
// see wake.go.
func (p *Purger) Notify() {
	if p.wakePending.CompareAndSwap(false, true) {
		select {
		case p.wake <- struct{}{}:
		default:
		}
	}
}

// ReaderEnded tells the worker when the reader that began at startTS, and has just left the
// horizon, may have kept a pass from history. The end of any other reader costs one atomic load:
// without history, readers come and go without a word. The worker runs at once when the
// reader held back much, or much has ended or grown since the last pass; otherwise soon
// ([Purger.stir]): the snapshot of a writer holds back what commits beside it, and a pass for each
// of those would be one for each commit.
//
// No word is lost. While a pass is on, and after one that an error or a busy latch stopped, the
// end of every reader tells the worker ([Purger.pass] sets wakeBelow to the greatest value before
// it reads the horizon). A pass that ran to its end sets it last, above the start of
// every reader that it found in the horizon and that holds anything back. So a reader that the pass
// saw, and that leaves after it, either finds the greatest value or the one the pass
// computed with that reader still there; and a reader that left before the pass read the horizon held
// nothing back.
//
// It is for the packages of the engine, not for programs that use a store.
func (p *Purger) ReaderEnded(startTS uint64) {
	if startTS >= p.wakeBelow.Load() {
		return
	}
	if p.unseen.Load() >= purgeWakeTxs || startTS+purgeWakeLag <= p.clock.ReadTS() || p.grown() || p.overPace() || p.s.halfFull() {
		p.Notify()
		return
	}
	p.stir()
}

// waitFor returns the timestamp below which a reader holds back a pass that read frontier and then
// horizon, and has just ended: 0 when no reader does. All that has ended up to frontier waits for
// the readers below it, not only as history: pages and trees are freed when the purged-through
// timestamp reaches theirs. What ends later wakes the worker itself.
func waitFor(horizon, frontier uint64) uint64 {
	switch {
	case horizon >= frontier:
		return 0
	case horizon == 0:
		return math.MaxUint64 // perhaps a reader that has not published its start yet
	}
	return frontier
}

// Err returns nil while purge is healthy, and its fail-stop error (wrapping
// [ErrPurgeFailed] and the cause) once it has stopped on a failure. A transient
// failure does not stop it ([Purger.Retrying]).
func (p *Purger) Err() error {
	if e := p.failed.Load(); e != nil {
		return *e
	}
	return nil
}

// Retrying returns the transient error that ended the last pass, or that of the last
// [PurgeConfig.AfterPass], or nil. Purge repeats what failed until it succeeds.
func (p *Purger) Retrying() error {
	if err := p.stalled(); err != nil {
		return err
	}
	if e := p.afterErr.Load(); e != nil {
		return *e
	}
	return nil
}

// stalled returns the transient error that ended the last pass, or nil. While there is one
// purge frees little or no history; after an error of AfterPass alone it goes on.
func (p *Purger) stalled() error {
	if e := p.retrying.Load(); e != nil {
		return *e
	}
	return nil
}

// callAfterPass calls AfterPass, unless it waits after an error. A transient error does not
// end the pass: one page that stays unreadable would hold up the purge of all history, and
// with it every writer (rmp #4168).
func (p *Purger) callAfterPass(ctx context.Context) (progress bool, err error) {
	if p.afterPass == nil || time.Now().Before(p.afterDue) {
		return false, nil
	}
	progress, err = p.afterPass(ctx)
	switch {
	case err == nil:
		p.afterErr.Store(nil)
		p.afterWait = 0
	case ctx.Err() == nil && pagecache.Transient(err):
		failed := err
		p.afterErr.Store(&failed)
		metrics.IncCounter("undo.purge.retries", 1)
		p.afterWait = min(max(2*p.afterWait, pagecache.RetryMinBackoff), pagecache.RetryMaxBackoff)
		p.afterDue = time.Now().Add(p.afterWait)
		err = nil
	}
	return progress, err
}

// PublishMetrics sets the gauges of the undo space, of the commit-status rings and of
// the snapshots that hold their entries. The metrics publisher calls it, so
// they move although purge does not (rmp #3948).
func (p *Purger) PublishMetrics() {
	metrics.SetGauge("undo.space.live_bytes", float64(p.s.LiveUndoBytes()))
	failing := 0.0
	if p.Err() != nil || p.Retrying() != nil {
		failing = 1
	}
	metrics.SetGauge("undo.purge.failing", failing)
	heldFor, heldCommits := p.held()
	metrics.SetGauge("undo.purge.held_seconds", heldFor.Seconds())
	metrics.SetGauge("undo.purge.held_commits", float64(heldCommits))
	metrics.SetGauge("lpg.mvcc.rings.entries", float64(p.status.Entries()))
	metrics.SetGauge("lpg.mvcc.rings.capacity", float64(p.ringEntries()))
	metrics.SetGauge("lpg.mvcc.snapshots.active", float64(p.horizon.Active()))
}

// PurgedThrough returns the purged-through commit timestamp: every
// transaction committed at or below it is purged.
func (p *Purger) PurgedThrough() uint64 { return p.purgedThrough.Load() }

// Stats returns a point-in-time view of purge. It takes no lock.
func (p *Purger) Stats() PurgeStats {
	heldFor, heldCommits := p.held()
	unseen := p.unseen.Load() // before the history: a pass sets that first ([Purger.takeEnds])
	history := p.history.Load()
	if unseen > 0 {
		history = max(history, 1)
	}
	return PurgeStats{
		Running:       p.running.Load(),
		Starts:        p.starts.Load(),
		Exits:         p.exits.Load(),
		Passes:        p.passes.Load(),
		Transactions:  p.txs.Load(),
		Records:       p.recs.Load(),
		Actions:       p.actionsN.Load(),
		IDsReleased:   p.ids.Load(),
		Advances:      p.advances.Load(),
		PagesFreed:    p.pagesFreed.Load(),
		Deferred:      p.deferred.Load(),
		Repeated:      p.repeated.Load(),
		Busy:          p.busy.Load(),
		PurgedThrough: p.purgedThrough.Load(),
		History:       int(history),
		LagTS:         p.lagTS(),
		HeldFor:       heldFor,
		HeldCommits:   heldCommits,
	}
}

// noteOldest sets the lag at the beginning of a pass and after each transaction, as a pass can
// take long (rmp #4064).
func (p *Purger) noteOldest() {
	oldest := uint64(0)
	if len(p.heap) > 0 {
		oldest = p.streams[p.heap[0]].key
		p.history.Store(max(p.history.Load(), 1)) // counted at the end of the pass
	}
	p.oldest.Store(oldest)
}

// lagTS is the age of the oldest ended transaction that is not purged, in commit timestamps. What
// was committed since a pass that is on began, the pass has not seen.
func (p *Purger) lagTS() uint64 {
	oldest, frontier := p.oldest.Load(), p.clock.ReadTS()
	if oldest == 0 {
		oldest = p.passFrom.Load()
	}
	if oldest == 0 {
		return 0
	}
	return max(frontier, oldest) - oldest
}

// noteHeld records whether a snapshot keeps the pass that computed horizon from
// history. A horizon of 0 is also that of a reader about to publish its start, for an
// instant: it does not end the record of an older snapshot.
func (p *Purger) noteHeld(horizon, frontier uint64) {
	switch {
	case horizon >= frontier:
		p.heldSince.Store(0)
	case p.heldSince.Load() == 0 || horizon != p.heldTS.Load() && horizon != 0:
		p.heldTS.Store(horizon)
		p.heldSince.Store(time.Now().UnixNano())
	}
}

// held returns [PurgeStats.HeldFor] and [PurgeStats.HeldCommits].
func (p *Purger) held() (time.Duration, uint64) {
	since := p.heldSince.Load()
	if since == 0 {
		return 0, 0
	}
	frontier, ts := p.clock.ReadTS(), p.heldTS.Load()
	return max(time.Since(time.Unix(0, since)), 0), max(frontier, ts) - ts
}

// behindAfter is the time purge may take to come to a horizon before it counts as behind.
const behindAfter = time.Minute

// noteBehind follows how long purge takes to come to a horizon. The aim is a horizon; when no
// transaction committed at or below it is left, the present horizon is the next aim. oldest is the
// commit timestamp of the oldest transaction left, 0 for none.
func (p *Purger) noteBehind(horizon, oldest uint64) {
	if oldest == 0 || oldest > p.aim.Load() {
		p.aim.Store(horizon)
		p.aimSince.Store(time.Now().UnixNano())
	}
	p.isBehind.Store(oldest != 0 && oldest <= p.aim.Load())
}

// Behind returns an error when purge has needed more than a minute for the history that no
// snapshot held back a minute ago: it is slower than the writers, or a transaction is very
// large. It takes no lock.
func (p *Purger) Behind() error {
	d := time.Since(time.Unix(0, p.aimSince.Load()))
	if !p.isBehind.Load() || d <= behindAfter || !p.running.Load() {
		return nil
	}
	return fmt.Errorf("behind for %v: history that no snapshot holds is not purged yet, the oldest of it %d commits old", d.Round(time.Second), p.lagTS())
}

// heldText is held for the text of an error, empty when no snapshot holds purge.
func (p *Purger) heldText() string {
	d, n := p.held()
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("; the oldest snapshot has held purge back for %v (%d commits)", d.Round(time.Millisecond), n)
}

// ringEntries is the number of commit-status entries of the streams writers use.
func (p *Purger) ringEntries() int { return p.status.Serving() * mvcc.CommitRingSlots }

// ringsHalfFull reports whether half of the commit-status entries are in use: new
// writers then wait for a purge that is behind ([Store.pace]). A few atomic loads.
func (p *Purger) ringsHalfFull() bool { return p.status.Entries() >= p.ringEntries()/2 }

// ringsNearlyFull reports whether three quarters of the entries are in use: the oldest
// revocable reader is then revoked ([Retention]). The rest lasts until it is gone.
func (p *Purger) ringsNearlyFull() bool { return p.status.Entries() >= p.ringEntries()/4*3 }

// overPace reports whether there is so much history that new writers wait for a purge
// that is behind.
func (p *Purger) overPace() bool { return p.ret != nil && p.ret.Over() || p.ringsHalfFull() }

// failWith records the first fail-stop cause.
func (p *Purger) failWith(cause error) error {
	e := fmt.Errorf("%w: %w", ErrPurgeFailed, cause)
	p.failed.CompareAndSwap(nil, &e)
	metrics.IncCounter("undo.purge.failures", 1)
	return p.Err()
}

// run is the worker loop.
func (p *Purger) run(ctx context.Context) {
	backoff, retry := purgeMinBackoff, pagecache.RetryMinBackoff
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	for {
		start := time.Now()
		_, more, err := p.pass(ctx)
		metrics.ObserveLatency("undo.purge.pass", time.Since(start))
		busy := errors.Is(err, pagecache.ErrWouldBlock)
		if busy {
			// A page latch was busy: the pass stopped holding nothing, at a
			// position it resumes from (format §15.1 try-acquisition).
			p.busy.Add(1)
			more, err = false, nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !pagecache.Transient(err) {
				_ = p.failWith(err) // reported by Err and the failure counter
				// Without purge the undo space fills up. The writes then fail with
				// the cause, now, and not with ErrUndoSpace later (rmp #3948).
				_ = p.s.fail(err)
				return
			}
			// The pass stopped where the next one goes on, as after a busy latch.
			p.retrying.Store(&err)
			p.freePaced() // nobody waits for a purge that fails
			metrics.IncCounter("undo.purge.retries", 1)
			timer.Reset(retry) // commits do not cut the wait short
			retry = min(2*retry, pagecache.RetryMaxBackoff)
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			continue
		}
		p.retrying.Store(nil)
		p.freePaced()
		retry = pagecache.RetryMinBackoff
		if more {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		if busy {
			backoff = min(2*backoff, purgeMaxBackoff)
		} else {
			backoff = purgeMinBackoff
		}
		if !p.await(ctx, timer, p.waitAfter(busy, backoff)) {
			return
		}
	}
}

// pass runs one purge pass. progress reports that something was purged or
// freed; more that a bound stopped the pass with work left.
//
// The pass runs under pagecache.TryOnly: purge is a background path, so every
// page latch it takes — its own and those of the RecordPurger and the B+trees
// it calls — is try-acquired (format §15.1; task 3436 DECISION 4660). A busy
// latch ends the pass with pagecache.ErrWouldBlock, nothing held and every
// stream at a position it resumes from.
//
// Every head the pass finishes is counted when it finishes, and the pass's
// metric deltas are reported on every return: a pass that ends early on an
// error (a busy latch included) has still purged the heads it finished before
// the error, and the next pass does not purge them again.
func (p *Purger) pass(ctx context.Context) (progress, more bool, err error) {
	ctx = pagecache.TryOnly(ctx)
	p.passes.Add(1)
	if err := p.s.Err(); err != nil {
		return false, false, err
	}
	defer func() { p.seenPages.Store(p.s.livePages.Load()) }()
	p.takeEnds()
	p.wakeBelow.Store(math.MaxUint64) // before the horizon is read ([Purger.ReaderEnded])
	frontier := p.clock.ReadTS()
	horizon := p.horizon.Oldest(frontier)
	p.noteHeld(horizon, frontier)
	p.passFrom.Store(frontier)
	defer p.passFrom.Store(0)
	p.hw = max(p.hw, horizon)
	p.imgPage = 0 // pages may have been freed and reused since the last pass
	p.imgCuts = p.s.cuts.Load()

	// What the last pass did not come to log. First, so that passes that end early again and again
	// do not keep the pages behind these heads.
	if err := p.logHeads(ctx); err != nil {
		return false, false, err
	}

	// After the frontier: a transaction at or below it marked its stream before it was published.
	p.s.ended.moveTo(&p.todo)
	for i := range p.todo.all {
		if err := p.refresh(ctx, i); err != nil {
			return progress, false, err
		}
	}

	budget := p.maxRecs
	txs := 0
	recs0, actions0, ids0 := p.recs.Load(), p.actionsN.Load(), p.ids.Load()
	defer func() {
		if txs > 0 {
			metrics.IncCounter("undo.purge.transactions", uint64(txs))
		}
		if d := p.recs.Load() - recs0; d > 0 {
			metrics.IncCounter("undo.purge.records", d)
		}
		if d := p.actionsN.Load() - actions0; d > 0 {
			metrics.IncCounter("undo.purge.actions", d)
		}
		if d := p.ids.Load() - ids0; d > 0 {
			metrics.IncCounter("undo.purge.ids_released", d)
		}
	}()
	p.noteOldest()
	blocked := false // a head that is due could not be purged yet
	for txs < p.maxTxs && budget > 0 {
		if err := ctx.Err(); err != nil {
			return progress, false, err
		}
		if len(p.heap) == 0 {
			break
		}
		i := int(p.heap[0])
		ps := &p.streams[i]
		if ps.key > horizon && !ps.absent && !p.abortedReclaimable(ps, frontier) {
			break
		}
		if !ps.done && !p.ready(i) {
			if ps.state == TxCommitted {
				// Commit order: a committed head that has not yet released
				// its stream (published, not released) blocks every later
				// commit. Later transactions' versions sit above its own in
				// the same version chains; purging them first would free
				// their undo pages while a newer version still links to
				// them, and this head's superseded walk would follow that
				// link into a freed page (task 3474 FINDING).
				blocked = true
				break
			}
			// A rolled-back one is passed over; its undo is still history that no
			// reader holds.
			blocked = true
			p.heapRemove(i)
			p.setClass(i, classPending)
			p.todo.set(i)
			continue
		}
		fin, worked, err := p.purgeHead(ctx, i, &budget)
		p.noteLeft(i)
		if err != nil {
			return progress, false, err
		}
		if !fin {
			more = budget <= 0
			if !more {
				// Deferred advance: the stream waits for its next page.
				p.heapRemove(i)
				p.setClass(i, classPending)
			}
			// A re-deferred advance that freed nothing is no progress: the
			// worker backs off instead of spinning until the page is linked.
			progress = progress || worked
			continue
		}
		txs++
		p.txs.Add(1) // counted now: a later error in this pass must not lose it
		progress = true
		p.heapRemove(i)
		if err := p.refresh(ctx, i); err != nil {
			return progress, false, err
		}
		p.noteOldest()
	}
	if txs >= p.maxTxs || budget <= 0 {
		more = true // also when the last head took the rest of the budget exactly
	}

	if err := p.logHeads(ctx); err != nil {
		return progress, false, err
	}

	// Leftover frees of earlier advances, within what is left of the budget.
	for i := range p.left.all {
		if budget <= 0 {
			more = true
			break
		}
		if f := p.holdFrees.Load(); f != nil && (*f)(i) {
			continue
		}
		n, err := p.freeChunk(ctx, i, 0, 0)
		p.noteLeft(i)
		if err != nil {
			return progress, false, err
		}
		budget -= n
		if n > 0 {
			progress = true
			more = more || p.left.has(i) // one record frees a part of them
		}
	}

	p.publish(ctx, horizon)
	p.reached.Add(1)
	did, err := p.callAfterPass(ctx)
	if progress = progress || did; err != nil {
		return progress, false, err
	}
	// A reader is revoked for the history it holds, so only once the history
	// it does not hold is gone: a pass that a bound or an unreleased head
	// stopped has not purged all the horizon allows (rmp #3906).
	if p.ret != nil && !more && !blocked && p.ret.enforce(horizon, p.ringsNearlyFull()) {
		more = true
	}
	if f := p.passEnd.Load(); f != nil {
		(*f)()
	}
	p.wakeBelow.Store(waitFor(horizon, frontier))
	if p.unseen.Load() >= purgeWakeTxs {
		more = true // they may have set wakeBelow before the line above did
	}
	// What a later pass must look for itself. A reader in the way (horizon below the frontier)
	// counts: not every user of the horizon reports its end ([Purger.ReaderEnded]). An ended
	// head that is still in the heap is work left, whatever kept the pass from it.
	p.again = horizon < frontier || len(p.heap) > 0 || blocked ||
		!p.todo.empty() || !p.left.empty() || p.afterWait > 0 ||
		p.ret != nil && (p.ret.Over() || p.ringsNearlyFull())
	return progress, more, nil
}

// setClass files stream i under class c.
func (p *Purger) setClass(i int, c uint8) {
	p.streams[i].class = c
	if c == classIdle {
		p.filed.clear(i)
	} else {
		p.filed.set(i)
	}
}

// noteLeft notes whether stream i has pages to free before its free limit.
func (p *Purger) noteLeft(i int) {
	ps := &p.streams[i]
	if lp, ls := ps.freeLimit(); ps.freeFrom != 0 && ps.freeFrom != lp && ps.freeSeq < ls {
		p.left.set(i)
	} else {
		p.left.clear(i)
	}
}

// behind reports whether history that no reader needs is still to be purged: some
// transaction committed at or below the horizon may be unpurged. It is false while a
// reader holds the horizon and purge has reached it. O(active readers).
func (p *Purger) behind() bool {
	if !p.running.Load() || p.retrying.Load() != nil {
		return false
	}
	if f := p.looked.Load(); f != nil {
		(*f)()
	}
	frontier := p.clock.ReadTS() // before the horizon, as [mvcc.Horizon.Oldest] requires
	return p.purgedThrough.Load() < p.horizon.Oldest(frontier)
}

// abortedReclaimable reports whether the rolled-back head of ps may be purged
// although its key exceeds the horizon: no reader is registered at all (3390
// C10's second branch).
//
// A rolled-back head reclaimed so is purged above the pass's horizon: the
// horizon sampled again here, a valid bound of every reader too, raises the
// high-water handed to the record purgers (PurgeTx.Horizon), so it is not
// older than the decision it backs.
func (p *Purger) abortedReclaimable(ps *purgeStream, frontier uint64) bool {
	if ps.state != TxRolledBack || ps.absent || ps.key == 0 ||
		!mvcc.AbortedEntryReclaimable(p.horizon, ps.key-1, frontier) {
		return false
	}
	p.hw = max(p.hw, p.horizon.Oldest(frontier))
	return true
}

// ready reports whether the ended head transaction of stream i has given up
// its stream in both the undo store and the commit-status table and is in the
// state its TXHDR says; otherwise its purge would race its own release.
func (p *Purger) ready(i int) bool {
	ps := &p.streams[i]
	if ps.absent {
		return true
	}
	if f := p.readyFault.Load(); f != nil && (*f)(ps.txid) {
		return false
	}
	if p.s.streams[i].owner.Load() == ps.txid || p.status.Info(ps.txid) != nil {
		return false
	}
	st, ts := p.status.Resolve(ps.txid)
	switch ps.state {
	case TxCommitted:
		return st == mvcc.StatusCommitted && ts == ps.commitTS
	case TxRolledBack:
		return st == mvcc.StatusAborted
	}
	return false
}

// publish computes the purged-through timestamp and the lag, and notifies the
// hooks when the purged-through timestamp advanced.
//
// Every transaction not yet purged has a commit timestamp above the result:
// the horizon bounds what this pass could purge; a committed head bounds its
// stream (later transactions of a stream commit later); a rolled-back head
// with entry ABORTED(freeTS) bounds its stream by freeTS (its successors
// allocated their timestamps after the rollback ended); a head whose
// successors' bound is unknown — a rolled-back head of a previous incarnation,
// a purged head whose advance is deferred — holds the value where it is.
func (p *Purger) publish(ctx context.Context, horizon uint64) {
	through := horizon
	oldest := uint64(0)
	history := 0
	hold := false
	for i := range p.filed.all {
		ps := &p.streams[i]
		// A purged head stays filed while its advance is deferred, until the
		// stream's next transaction: it is no history left to purge (rmp #3954).
		if !ps.done {
			history++
		}
		switch {
		case ps.done && ps.class == classPending:
			// Its advance waits for the next page of the stream. A transaction that comes
			// after the head marks the stream before its commit is visible, and this pass took
			// the marks after it read the frontier: without a mark each such transaction commits
			// above the horizon. If none comes, nothing else may wait for it.
		case ps.done && ps.state == TxCommitted:
			through = min(through, ps.commitTS)
		case ps.done || ps.absent && ps.state == TxRolledBack:
			hold = true
		case ps.state == TxCommitted:
			through = min(through, ps.commitTS-1)
			if oldest == 0 || ps.commitTS < oldest {
				oldest = ps.commitTS
			}
		case ps.class == classHeap && ps.key > 0:
			through = min(through, ps.key-1)
		case ps.class == classPending && ps.state == TxRolledBack:
			// Rollback ending: the stream is still held, so no successor
			// exists to bound.
		default:
			hold = true
		}
	}
	p.history.Store(int64(history))
	p.noteBehind(horizon, oldest)
	p.oldest.Store(oldest)
	metrics.SetGaugeContext(ctx, "undo.purge.history", float64(history))
	metrics.SetGaugeContext(ctx, "undo.purge.lag_ts", float64(p.lagTS()))
	metrics.SetGaugeContext(ctx, "undo.space.live_bytes", float64(p.s.LiveUndoBytes()))
	if hold {
		return
	}
	for {
		cur := p.purgedThrough.Load()
		if through <= cur {
			return
		}
		if p.purgedThrough.CompareAndSwap(cur, through) {
			break
		}
	}
	for _, h := range p.hooks {
		h.PurgedThrough(through)
	}
}

// load reads stream i's directory entry, finds the undo pages purge left to
// free (from the entry's free-from page, or by the walk of an entry that
// predates it), resolves the head transaction, and returns the stream's live
// undo pages (free-from page through tail).
func (p *Purger) load(ctx context.Context, i int) (int64, error) {
	s, ps := p.s, &p.streams[i]
	e, err := p.readDirEntry(ctx, i)
	if err != nil {
		return 0, err
	}
	*ps = purgeStream{hpos: -1, notes: s.streams[i].passed}
	defer p.noteLeft(i)
	if e.TailPage == 0 {
		ps.noted = true // it has no history of an earlier process
		return 0, nil
	}
	if err := s.checkPage(e.TailPage); err != nil {
		return 0, s.fail(err)
	}
	if err := s.checkPtr(e.Head); err != nil {
		return 0, s.fail(err)
	}
	tail, err := p.pageHeader(ctx, e.TailPage, i)
	if err != nil {
		return 0, err
	}
	if tail.Next != 0 || tail.Seq < e.HeadPageSeq {
		return 0, s.fail(corruptPage(e.TailPage, "undo directory tail is not the stream's tail"))
	}
	headPage := e.Head.Page()
	var fp PageInfo
	if e.FreeFrom != 0 && e.FreeFrom != headPage {
		if fp, err = p.freeFromPage(ctx, i, e.FreeFrom, e.HeadPageSeq, e.TailPage, tail); err != nil {
			return 0, err
		}
		if fp.Seq > e.HeadPageSeq {
			// Frees under a deferred advance passed the head's page (D646):
			// the head transaction is purged and its page may be reused, so
			// neither is read. The walk resumes at the free-from page; the
			// pages from there hold only the head transaction's records, which
			// it skips, up to the end where the advance waits. Its TXHDR is
			// one of them when the head's page had no room for it: a head at
			// the end of a page names the transaction that begins the next one
			// (rmp #4111).
			ps.head, ps.headSeq = e.Head, e.HeadPageSeq
			ps.dirHead, ps.dirSeq = e.Head, e.HeadPageSeq
			ps.freeFrom, ps.freeSeq = e.FreeFrom, fp.Seq
			ps.tx, ps.walk, ps.done, ps.absent = e.Head, MakePtr(e.FreeFrom, PageHeaderBytes), true, true
			if fp.FirstTxHdrOff == PageHeaderBytes {
				ps.walk = MakePtr(e.FreeFrom, PageHeaderBytes+TxHdrBytes)
			}
			if err := p.refresh(ctx, i); err != nil {
				return 0, err
			}
			return int64(tail.Seq - fp.Seq + 1), nil //nolint:gosec // G115: bounded by the file's extent.
		}
	}
	hp, err := p.pageHeader(ctx, headPage, i)
	if err != nil {
		return 0, err
	}
	if hp.Seq != e.HeadPageSeq {
		return 0, s.fail(corruptPage(headPage, "undo directory head or tail disagrees with its pages"))
	}
	ps.head, ps.headSeq = e.Head, e.HeadPageSeq
	ps.dirHead, ps.dirSeq = e.Head, e.HeadPageSeq
	ps.freeFrom, ps.freeSeq = headPage, hp.Seq
	live := int64(tail.Seq - hp.Seq + 1) //nolint:gosec // G115: bounded by the file's extent.
	if e.FreeFrom != 0 {
		if e.FreeFrom != headPage {
			ps.freeFrom, ps.freeSeq = e.FreeFrom, fp.Seq
			live += int64(hp.Seq - fp.Seq) //nolint:gosec // G115: fp.Seq < hp.Seq, checked.
		}
		if err := p.refresh(ctx, i); err != nil {
			return 0, err
		}
		return live, nil
	}

	// An entry written before the free-from page existed (word 3 is 0): walk
	// back from the head page while each page is still ALLOCATED, of this
	// stream, and chained with the expected sequence.
	succ, succSeq, prev := headPage, hp.Seq, hp.Prev
	for steps := uint64(0); prev != 0; steps++ {
		if steps > s.alloc.Extent() {
			return 0, s.fail(corruptPage(succ, "undo page chain does not terminate"))
		}
		if prev == succ || pagefile.IsReservedPage(pagefile.FileKindUndo, prev) || prev >= s.alloc.Extent() {
			break
		}
		code, err := p.spaceCode(ctx, prev)
		if err != nil {
			return 0, err
		}
		if code != pagefile.SpaceAllocated {
			break
		}
		if err := p.copy(ctx, prev, 0, nil, &p.hdr, false); err != nil {
			return 0, err
		}
		if p.hdr == ([8]uint64{}) {
			break
		}
		pi := DecodePageInfo(&p.hdr)
		if pi.Validate(prev) != nil || pi.Stream != uint32(i) || pi.Next != succ || pi.Seq+1 != succSeq { //nolint:gosec // G115: i < MaxStreams.
			break
		}
		ps.freeFrom, ps.freeSeq = prev, pi.Seq
		live++
		succ, succSeq, prev = prev, pi.Seq, pi.Prev
	}
	if err := p.refresh(ctx, i); err != nil {
		return 0, err
	}
	return live, nil
}

// freeFromPage reads and checks the free-from page of stream i, whose head
// page has sequence headSeq and whose tail page tailPage has header tail: an
// undo page of the stream, ALLOCATED in the space map, with either a sequence
// below headSeq and a successor, or — frees under a deferred advance passed
// the head's page (D646) — a sequence above headSeq, no greater than the
// tail's, and a successor unless it is the tail page. A failed check is
// corruption: the free-from page and the frees before it are logged in one
// record.
func (p *Purger) freeFromPage(ctx context.Context, i int, page, headSeq, tailPage uint64, tail PageInfo) (PageInfo, error) {
	s := p.s
	if err := s.checkPage(page); err != nil {
		return PageInfo{}, s.fail(err)
	}
	code, err := p.spaceCode(ctx, page)
	if err != nil {
		return PageInfo{}, err
	}
	if code != pagefile.SpaceAllocated {
		return PageInfo{}, s.fail(corruptPage(page, "undo free-from page is not ALLOCATED in the space map"))
	}
	fp, err := p.pageHeader(ctx, page, i)
	if err != nil {
		return PageInfo{}, err
	}
	switch {
	case fp.Seq < headSeq:
		if fp.Next == 0 {
			return PageInfo{}, s.fail(corruptPage(page, "undo free-from page before the directory head has no successor"))
		}
	case fp.Seq == headSeq || fp.Seq > tail.Seq || fp.Seq < tail.Seq && fp.Next == 0 || fp.Seq == tail.Seq && page != tailPage:
		return PageInfo{}, s.fail(corruptPage(page, "undo free-from page is neither before the directory head nor in the chain to the tail"))
	}
	return fp, nil
}

// readDirEntry copies and decodes stream i's directory entry.
func (p *Purger) readDirEntry(ctx context.Context, i int) (DirEntry, error) {
	return p.s.readDirEntry(ctx, i, &p.hdr)
}

// readDirEntry copies and decodes stream i's directory entry; hdr is scratch.
func (s *Store) readDirEntry(ctx context.Context, i int, hdr *[8]uint64) (DirEntry, error) {
	dirPage, dirOff := DirLocation(i)
	var w [4]uint64
	if err := s.copyWords(ctx, dirPage, dirOff/8, w[:], hdr); err != nil {
		return DirEntry{}, err
	}
	hw := [4]uint64{hdr[0], hdr[1], hdr[2], hdr[3]}
	if h := pagefile.HeaderFromWords(hw); h.Type != pagefile.PageTypeUndoDirectory || h.Owner != dirPage-DirFirstPage {
		return DirEntry{}, s.fail(corruptPage(dirPage, "undo directory page has a wrong type or owner"))
	}
	e, err := DecodeDirEntry(w, dirPage)
	if err != nil {
		return DirEntry{}, s.fail(err)
	}
	return e, nil
}

// pageHeader copies and validates the header of undo page page of stream i.
func (p *Purger) pageHeader(ctx context.Context, page uint64, i int) (PageInfo, error) {
	if err := p.copy(ctx, page, 0, nil, &p.hdr, true); err != nil {
		return PageInfo{}, err
	}
	pi, err := pageInfo(&p.hdr, page)
	if err != nil {
		return PageInfo{}, p.s.fail(err)
	}
	if pi.Stream != uint32(i) { //nolint:gosec // G115: i < MaxStreams.
		return PageInfo{}, p.s.fail(corruptPage(page, "undo page belongs to another stream"))
	}
	return pi, nil
}

// spaceCode returns the space-map code of undo page page.
func (p *Purger) spaceCode(ctx context.Context, page uint64) (pagefile.SpaceCode, error) {
	return p.s.spaceCode(ctx, page, &p.hdr)
}

// spaceCode returns the space-map code of undo page page; hdr is scratch.
func (s *Store) spaceCode(ctx context.Context, page uint64, hdr *[8]uint64) (pagefile.SpaceCode, error) {
	g, mapPage, idx, ok := pagefile.SpaceMapLocate(pagefile.FileKindUndo, page)
	word, shift, ok2 := pagefile.SpaceMapField(idx)
	if !ok || !ok2 {
		return 0, s.fail(corruptPage(page, "undo page outside the space map"))
	}
	var w [1]uint64
	if err := s.copyWords(ctx, mapPage, word, w[:], hdr); err != nil {
		return 0, err
	}
	hw := [4]uint64{hdr[0], hdr[1], hdr[2], hdr[3]}
	if h := pagefile.HeaderFromWords(hw); h.Type != pagefile.PageTypeSpaceMap || h.Owner != g {
		return 0, s.fail(corruptPage(mapPage, "space-map page has a wrong type or owner"))
	}
	return pagefile.SpaceCodeAt(w[0], shift), nil
}

// copy copies, as one consistent image, the eight header words of undo.bin page
// page into hdr and len(dst) words from word first into dst, faulting through
// purge's ring when viaRing (history pages) and through the pager otherwise:
// optimistic sections first, the shared latch after optimisticRetries attempts
// (format §1.3, 3390 C4).
func (p *Purger) copy(ctx context.Context, page uint64, first int, dst []uint64, hdr *[8]uint64, viaRing bool) error {
	s := p.s
	if !viaRing {
		return s.copyWords(ctx, page, first, dst, hdr)
	}
	b := pagecache.MakeBinding(undoFile, page)
	for attempt := 0; ; attempt++ {
		f, err := p.ring.Fault(ctx, pagefile.FileKindUndo, page)
		if err != nil {
			return err
		}
		if attempt < optimisticRetries {
			if v, ok := s.frames.OptimisticBegin(f, b); ok {
				s.arena.CopyWords(f, 0, hdr[:])
				if len(dst) > 0 {
					s.arena.CopyWords(f, first, dst)
				}
				if s.frames.Validate(f, v) {
					return nil
				}
			}
			if err := s.frames.WaitUnlockedBound(ctx, f, b); err != nil {
				return err
			}
			continue
		}
		ok, err := s.frames.SharedAcquireBound(ctx, f, b)
		if err != nil {
			return err
		}
		if ok {
			s.arena.CopyWords(f, 0, hdr[:])
			if len(dst) > 0 {
				s.arena.CopyWords(f, first, dst)
			}
			s.frames.SharedRelease(f)
			return nil
		}
		attempt = -1
	}
}

// loadPage makes p.img the image of undo page page of stream i, holding at least the TXHDR
// that may be at byte offset from, and returns the page's header. When the image is of that page
// already it is returned as it is, unless fresh asks for the present header and that TXHDR.
func (p *Purger) loadPage(ctx context.Context, page uint64, i int, fresh bool, from int) (*PageInfo, error) {
	same := p.imgPage == page
	if same && !fresh {
		return &p.imgInfo, nil
	}
	end := from + imgChunk
	if same = same && p.imgFrom <= from && from <= p.imgTo; same && p.imgTo-from >= TxHdrBytes {
		end = from + TxHdrBytes // what follows it is in the image
	}
	end = min(end, pagefile.PageSize)
	old := p.imgInfo
	pi, err := p.copyImage(ctx, page, i, from, end)
	if err != nil {
		return nil, err
	}
	lower := int(pi.Header.Lower)
	if same {
		if pi.Seq != old.Seq || lower < p.imgTo {
			return nil, p.s.fail(corruptPage(page, "undo page shrank or changed its place in the stream"))
		}
		p.imgTo = max(p.imgTo, min(end, lower))
	} else {
		p.imgFrom, p.imgTo = from, max(from, min(end, lower))
	}
	p.imgPage, p.imgInfo = page, pi
	return &p.imgInfo, nil
}

// copyImage copies the bytes [from, end) of undo page page into p.img, which holds no page after
// it, and returns the page's header, validated.
func (p *Purger) copyImage(ctx context.Context, page uint64, i, from, end int) (PageInfo, error) {
	p.imgPage = 0
	if err := p.s.checkPage(page); err != nil {
		return PageInfo{}, p.s.fail(err)
	}
	if f := p.loadFault.Load(); f != nil {
		if err := (*f)(page); err != nil {
			return PageInfo{}, err
		}
	}
	if f := p.copied.Load(); f != nil {
		(*f)(page, end-from)
	}
	if err := p.copy(ctx, page, from/8, p.img[from/8:end/8], &p.hdr, true); err != nil {
		return PageInfo{}, err
	}
	pi, err := pageInfo(&p.hdr, page)
	if err != nil {
		return PageInfo{}, p.s.fail(err)
	}
	if pi.Stream != uint32(i) { //nolint:gosec // G115: i < MaxStreams.
		return PageInfo{}, p.s.fail(corruptPage(page, "undo page belongs to another stream"))
	}
	return pi, nil
}

// extend makes p.img hold the bytes [off, end) of its page, which lie below the lower of
// p.imgInfo. The header stays the one that loadPage returned: what was appended since is not seen.
func (p *Purger) extend(ctx context.Context, off, end int) error {
	from := off
	if p.imgFrom <= off && off <= p.imgTo {
		if end <= p.imgTo {
			return nil
		}
		from = p.imgTo
	}
	page, info := p.imgPage, p.imgInfo
	to := min(max(end, from+imgChunk), int(info.Header.Lower))
	pi, err := p.copyImage(ctx, page, int(info.Stream), from, to)
	if err != nil {
		return err
	}
	if pi.Seq != info.Seq || pi.Header.Lower < info.Header.Lower {
		return p.s.fail(corruptPage(page, "undo page shrank or changed its place in the stream"))
	}
	if from == off {
		p.imgFrom = off
	}
	p.imgPage, p.imgTo = page, to
	return nil
}

// takeCuts applies to p.img the back-link that the last PurgeRecord cut, if any: the image must
// not name a record whose transaction is purged.
func (p *Purger) takeCuts() {
	n := p.s.cuts.Load()
	if n == p.imgCuts {
		return
	}
	at := Ptr(p.s.lastCut.Load())
	if off := int(at.Offset()) + backLinkOff; n != p.imgCuts+1 {
		p.imgPage = 0 // more than one: copy the page again
	} else if at.Page() == p.imgPage && off < p.imgTo {
		p.img[off/8] = 0
	}
	p.imgCuts = n
}

// frameAt validates the record frame at byte offset off of p.img (whose lower
// is lower) and returns its size and kind. The image holds the whole record then.
func (p *Purger) frameAt(ctx context.Context, page uint64, off, lower int) (int, Kind, error) {
	if lower-off < FrameBytes {
		return 0, 0, p.s.fail(corruptPage(page, "undo record frame out of range"))
	}
	if err := p.extend(ctx, off, off+FrameBytes); err != nil {
		return 0, 0, err
	}
	w := p.img[off/8]
	n := int(w >> 32)
	if (w>>16)&0xFFFF != 0 || n < FrameBytes || n%8 != 0 || n > lower-off {
		return 0, 0, p.s.fail(corruptPage(page, "undo record frame out of range"))
	}
	if err := p.extend(ctx, off, off+n); err != nil {
		return 0, 0, err
	}
	if p.img[(off+n)/8-1] != uint64(n) {
		return 0, 0, p.s.fail(corruptPage(page, "undo record frame out of range"))
	}
	return n, Kind(w), nil //nolint:gosec // G115: kind byte extraction by design.
}

// decodeAt decodes the n-byte record at off of p.img, read from stream i, into
// a Record whose Key and Image alias p.recBytes.
func (p *Purger) decodeAt(page uint64, off, n, i int) (Record, error) {
	b := p.recBytes[:n]
	for k := range n / 8 {
		binary.LittleEndian.PutUint64(b[8*k:], p.img[off/8+k])
	}
	r, err := decodeRecord(b, MakePtr(page, uint16(off)), uint32(i)) //nolint:gosec // G115: off < PageSize, i < MaxStreams.
	if err != nil {
		return Record{}, p.s.fail(err)
	}
	return r, nil
}

// refresh resolves stream i's head transaction and files the stream: idle (no
// ended transaction at the head), in the heap, or pending.
//
// The transactions of this process each leave a note (note.go), and refresh takes those in
// turn ([Purger.refreshNoted]). It reads the undo pages for the transactions of an earlier process, which
// come first in their stream, and for those that a deferred advance leaves at the head.
//
// A refresh that fails — a busy page latch under pagecache.TryOnly, most
// often — files the stream pending and keeps it in todo, so the next pass refreshes it
// again without a mark. Left idle, a stream whose ended head was out of the
// heap would stay out until its next commit while later commits of other
// streams were purged: their undo pages freed under version chains the
// skipped head's purge still walks (fail-stop "undo record size out of
// range", task 3428 FINDING on TestBackend_ConcurrentCommits).
func (p *Purger) refresh(ctx context.Context, i int) (err error) {
	ps := &p.streams[i]
	defer func() {
		if err != nil {
			p.setClass(i, classPending)
		}
		if ps.class == classPending {
			p.todo.set(i)
		} else {
			p.todo.clear(i)
		}
		p.noteLeft(i)
		p.syncFloor(i, err == nil)
	}()
	if ps.hpos >= 0 {
		p.heapRemove(i)
	}
	p.setClass(i, classIdle)
	if ps.headFreed() {
		// The head transaction is purged and its page freed under a deferred
		// advance (D646): the head's page must not be read. The walk resumes
		// from the deferred end, or from the free-from page after an open.
		if !ps.done {
			return p.s.fail(corruptPtr(ps.head, "undo pages freed past the head of an unpurged transaction"))
		}
		ps.key = 0
		p.setClass(i, classHeap)
		p.heapPush(i)
		return nil
	}
	if ps.head == 0 {
		// An empty stream gains a head only through its first UNDO_PAGE_INIT.
		e, err := p.readDirEntry(ctx, i)
		if err != nil || e.TailPage == 0 {
			return err
		}
		hp, err := p.pageHeader(ctx, e.Head.Page(), i)
		if err != nil {
			return err
		}
		ps.head, ps.headSeq = e.Head, e.HeadPageSeq
		ps.dirHead, ps.dirSeq = e.Head, e.HeadPageSeq
		ps.freeFrom, ps.freeSeq = e.Head.Page(), hp.Seq
	}
	if ps.noted && p.s.streams[i].unnoted.Load() {
		ps.noted = false // for good: the pages say the same
	}
	if ps.noted && ps.deferPage == 0 {
		return p.refreshNoted(i)
	}
	page, off := ps.head.Page(), int(ps.head.Offset())
	pi, err := p.loadPage(ctx, page, i, true, off)
	if err != nil {
		return err
	}
	lower := int(pi.Header.Lower)
	hdrPage, hdrOff := page, off
	switch {
	case off > lower:
		return p.s.fail(corruptPtr(ps.head, "undo directory head beyond its page's appended bytes"))
	case off == lower:
		if pi.Next == 0 {
			ps.tx, ps.noted = 0, true // whatever comes is of this process
			return nil
		}
		next := pi.Next
		np, err := p.nextPage(ctx, next, pi.Seq, page, i)
		if err != nil {
			return err
		}
		if np.Header.Lower == PageHeaderBytes {
			ps.tx, ps.noted = 0, true
			return nil
		}
		hdrPage, hdrOff = next, PageHeaderBytes
	}
	ip, err := p.loadPage(ctx, hdrPage, i, false, hdrOff)
	if err != nil {
		return err
	}
	n, kind, err := p.frameAt(ctx, hdrPage, hdrOff, int(ip.Header.Lower))
	if err != nil {
		return err
	}
	if kind != KindTxHdr {
		return p.s.fail(corruptPtr(ps.head, "undo directory head does not denote a TXHDR"))
	}
	r, err := p.decodeAt(hdrPage, hdrOff, n, i)
	if err != nil {
		return err
	}
	ptr := MakePtr(hdrPage, uint16(hdrOff))
	if ps.tx != ptr || ps.txid != r.TxID {
		ps.tx, ps.txid, ps.walk, ps.end, ps.endSeq, ps.done, ps.handed = ptr, r.TxID, 0, 0, 0, false, false
		ps.deferPage, ps.deferSeq = 0, 0
	}
	ps.state, ps.commitTS, ps.txFlags = r.State, r.CommitTS, r.TxFlags
	if r.State == TxActive {
		ps.noted = true // it ends in this process, and so does every later one
		return nil
	}
	if n := p.nextNote(i); n != nil && n.txid == r.TxID {
		ps.notes++ // the first one of this process: from the next on, the notes do
		ps.noted = true
	}
	return p.file(i)
}

// file files stream i, whose head transaction has ended and is described in its state, by the
// transaction's commit-status entry.
func (p *Purger) file(i int) error {
	ps := &p.streams[i]
	st, ts := p.status.Resolve(ps.txid)
	ps.absent = st == mvcc.StatusAbsent
	switch {
	case ps.done:
		ps.key = 0
	case ps.absent:
		// Visible to every snapshot, but purged in commit order still (see
		// the file comment, rmp #3755): the TXHDR's commit timestamp.
		ps.key = 0
		if ps.state == TxCommitted {
			// A head this process forgot is done (above), so an absent one
			// committed in a previous incarnation, whose COMMIT recovery
			// replayed: the clock floor restored at open is at or above it,
			// and the visible frontier read now is never below that floor.
			// One above the frontier would sort after every live head and
			// starve its stream (rmp #3768). The clock, not p.hw: load
			// refreshes before Start sets p.hw.
			if ps.commitTS > p.clock.ReadTS() {
				return p.s.fail(corruptPtr(ps.tx, "absent TXHDR committed above the clock floor"))
			}
			ps.key = ps.commitTS
		}
	case ps.state == TxCommitted && st == mvcc.StatusCommitted:
		if ts != ps.commitTS {
			return p.s.fail(corruptPtr(ps.tx, "committed TXHDR disagrees with the commit-status table"))
		}
		ps.key = ps.commitTS
	case ps.state == TxCommitted && st == mvcc.StatusActive:
		ps.key = ps.commitTS
		p.setClass(i, classPending) // COMMIT logged, not yet published
		return nil
	case ps.state == TxRolledBack && st == mvcc.StatusAborted:
		ps.key = ts + 1
	case ps.state == TxRolledBack && (st == mvcc.StatusAborting || st == mvcc.StatusActive):
		p.setClass(i, classPending) // END logged, entry not yet ABORTED
		return nil
	default:
		return p.s.fail(corruptPtr(ps.tx, "ended TXHDR disagrees with the commit-status table"))
	}
	p.setClass(i, classHeap)
	p.heapPush(i)
	return nil
}

// nextPage copies next, the page after page (whose sequence is seq), into
// p.img and checks the chain link.
func (p *Purger) nextPage(ctx context.Context, next, seq, page uint64, i int) (PageInfo, error) {
	np, err := p.loadPage(ctx, next, i, true, PageHeaderBytes)
	if err != nil {
		return PageInfo{}, err
	}
	if np.Prev != page || np.Seq != seq+1 {
		return PageInfo{}, p.s.fail(corruptPage(next, "undo page chain is inconsistent"))
	}
	return *np, nil
}

// purgeHead purges the head transaction of stream i: the record walk (resumed
// where a previous pass stopped), Forget, and the head advance with the first
// chunk of page frees. fin is false when the record budget ran out or the
// advance had to be deferred. worked reports that the call walked records,
// forgot the transaction or freed pages; a deferred advance re-checked with
// nothing to free is not work.
func (p *Purger) purgeHead(ctx context.Context, i int, budget *int) (fin, worked bool, err error) {
	ps := &p.streams[i]
	worked = !ps.done
	if ps.end == 0 {
		if ps.walk == 0 && ps.noted {
			// Nothing has read the page for this transaction. An image of it that purge holds may
			// end before the transaction begins.
			if _, err := p.loadPage(ctx, ps.tx.Page(), i, true, int(ps.tx.Offset())); err != nil {
				return false, worked, err
			}
		}
		found, err := p.walk(ctx, i, budget)
		if err != nil || !found {
			return false, worked, err
		}
	}
	if !ps.done {
		p.passNote(i)
		if !ps.absent {
			if err := p.status.Forget(ps.txid); err != nil {
				return false, worked, p.failWith(fmt.Errorf("forget %#x: %w", ps.txid, err))
			}
		}
		ps.done, ps.gone = true, ps.txid
		p.syncFloor(i, true)
	}
	if !ps.end.shapeOK() && ps.noted {
		// The page was full when the transaction ended. The next one, if it has ended, says
		// where it began: at the beginning of the page linked after it.
		if n := p.nextNote(i); n != nil && n.hdr.Offset() == PageHeaderBytes {
			ps.end, ps.endSeq = n.hdr, ps.endSeq+1
		}
	}
	if !ps.end.shapeOK() {
		// The stream ends at the end of a full page: the head has no valid
		// pointer until the next page is linked. The pages before that page
		// are freed now, the head staying where it is (D646): admission may
		// be waiting for exactly that space, and only a new writer links the
		// page the advance waits for. An open that finds pages freed so takes the head
		// in the directory for this transaction ([Purger.load]), so that head comes here first.
		if p.moved.has(i) {
			if err := p.logHead(ctx, i); err != nil {
				return false, worked, err
			}
		}
		if err := p.logPurged(ctx, i); err != nil {
			return false, worked, err // the transaction stays the next one: nothing is purged before
		}
		p.deferred.Add(1)
		ps.deferPage, ps.deferSeq = ps.end.Page(), ps.endSeq
		ps.end, ps.walk = 0, MakePtr(ps.end.Page(), ps.end.Offset())
		if f := p.holdFrees.Load(); f != nil && (*f)(i) {
			return false, worked, nil
		}
		n, err := p.freeChunk(ctx, i, 0, 0)
		if err != nil {
			return false, worked, err
		}
		*budget -= n
		return false, worked || n > 0, nil
	}
	*budget--
	if ps.state == TxCommitted && ps.txFlags&TxFlagHasPurgeWork == 0 && ps.deferPage == 0 {
		// See the file comment, "A run of transactions without purge work".
		ps.head, ps.headSeq, ps.tx = ps.end, ps.endSeq, 0
		p.moved.set(i)
		return true, true, nil
	}
	if _, err := p.freeChunk(ctx, i, ps.end, ps.endSeq); err != nil {
		return false, worked, err // ps.tx stays: the head is not past the transaction yet
	}
	ps.tx = 0
	return true, true, nil
}

// logHead logs where the head of stream i has moved to, with the first pages behind it.
func (p *Purger) logHead(ctx context.Context, i int) error {
	ps := &p.streams[i]
	_, err := p.freeChunk(ctx, i, ps.head, ps.headSeq)
	p.noteLeft(i)
	return err
}

// logHeads logs the heads that have moved in memory only: one record for each stream whose head has
// left its page, which also frees pages behind it, and one for all others whose entries lie in one
// directory page. A busy latch leaves the rest in Purger.moved, for the next pass.
func (p *Purger) logHeads(ctx context.Context) error {
	for i := range p.moved.all {
		if ps := &p.streams[i]; ps.freeFrom == ps.head.Page() {
			continue // no page is behind the head
		}
		if err := p.logHead(ctx, i); err != nil {
			return err
		}
	}
	for !p.moved.empty() {
		if err := p.logHeadsOfPage(ctx); err != nil {
			return err
		}
	}
	return nil
}

// logHeadsOfPage logs one PURGE ADVANCE record with the heads of the streams in Purger.moved whose
// entries lie in the directory page of the first of them, under the exclusive latch of that page. None of these
// streams has a page to free. The body of the record is empty: the change of each entry says all.
func (p *Purger) logHeadsOfPage(ctx context.Context) error {
	s := p.s
	dirPage := uint64(0)
	for i := range p.moved.all {
		dirPage, _ = DirLocation(i)
		break
	}
	if err := s.wal.AcquireCredits(ctx, &p.credits, ownRecordCredits-p.credits.Bytes()); err != nil {
		return err
	}
	defer s.wal.ReleaseCredits(&p.credits)
	f, err := s.latchX(ctx, dirPage)
	if err != nil {
		return err
	}
	defer s.frames.ExclusiveRelease(f)
	if h := pagefile.HeaderFromWords(s.loadWords(f, 0)); h.Type != pagefile.PageTypeUndoDirectory || h.Owner != dirPage-DirFirstPage {
		return s.fail(corruptPage(dirPage, "undo directory page has a wrong type or owner"))
	}
	// Every entry is checked before the first is changed.
	o := &p.ops[0]
	s.logger.ResetOps(o)
	txid := uint64(0)
	for i := range p.moved.all {
		page, off := DirLocation(i)
		if page != dirPage {
			break // the streams ascend, and so do their entries
		}
		ps := &p.streams[i]
		e, err := DecodeDirEntry(s.loadWords(f, off/8), dirPage)
		if err == nil {
			err = p.checkDirEntry(&e, ps, dirPage)
		}
		if err != nil {
			return s.fail(err)
		}
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], uint64(ps.head))
		o.Put(uint16(off), b[:]) //nolint:gosec // G115: off < PageSize.
		if e.FreeFrom == 0 {     // an entry from before the field existed (D614)
			binary.LittleEndian.PutUint64(b[:], ps.freeFrom)
			o.Put(uint16(off+24), b[:]) //nolint:gosec // G115: off+24 < PageSize.
		}
		if txid == 0 {
			txid = ps.gone
		}
	}
	ob, err := o.Bytes()
	if err != nil {
		return err
	}
	s.logger.BeginChange(f)
	w := s.arena.Words(f)
	for i := range p.moved.all {
		page, off := DirLocation(i)
		if page != dirPage {
			break
		}
		ps := &p.streams[i]
		atomic.StoreUint64(&w[off/8], uint64(ps.head))
		atomic.StoreUint64(&w[off/8+3], ps.freeFrom) // as it is, but for the entry named above
		ps.dirHead, ps.dirSeq = ps.head, ps.headSeq
		p.moved.clear(i)
	}
	p.main = wal.AppendPurgeMain(p.main[:0], wal.PurgeAdvance, nil)
	p.changes = append(p.changes[:0], pagecache.PageChange{Ops: ob, Frame: f})
	p.prec = pagecache.PageRecord{Main: p.main, Changes: p.changes, TxID: txid, Type: wal.RecPurge}
	_, err = s.logger.LogWith(&p.credits, &p.log, &p.prec)
	clear(p.changes)
	if err != nil {
		return s.fail(fmt.Errorf("log PURGE ADVANCE of the heads in undo directory page %d: %w", dirPage, err))
	}
	p.advances.Add(1)
	crashpoint.Breakpoint(CrashpointAdvanceLogged)
	return nil
}

// checkDirEntry checks that directory entry e is that of a stream with the state ps.
func (p *Purger) checkDirEntry(e *DirEntry, ps *purgeStream, dirPage uint64) error {
	if e.TailPage == 0 || e.Head != ps.dirHead || e.FreeFrom != 0 && e.FreeFrom != ps.freeFrom {
		return corruptPage(dirPage, "directory head or free-from page disagrees with purge's state")
	}
	return nil
}

// walk visits the records of stream i's head transaction from ps.walk until the
// next TXHDR or the stream's end, handing the records that need data-side work
// to the RecordPurger. It sets ps.end/ps.endSeq and returns true when it found
// the end; false when the budget ran out (ps.walk holds the resume position) or
// the end is a full page's end not yet followed by a page (ps.end is then that
// position, which fails shapeOK).
//
// Every return with an error leaves ps.walk at the first record not yet
// handed to the RecordPurger (the failing record itself when its purge
// failed), so the next pass never hands a record twice. A record handed twice
// is not harmless at runtime: the guard of a rolled-back insert (slot free,
// free bit clear) also holds once an allocator has taken the released id and
// not yet written its slot, and the second release would hand the id out
// twice (task 3498 FINDING; a busy page latch under pagecache.TryOnly made
// this routine).
func (p *Purger) walk(ctx context.Context, i int, budget *int) (found bool, err error) {
	ps := &p.streams[i]
	tx := PurgeTx{TxID: ps.txid, State: ps.state, Earlier: ps.absent, Horizon: p.hw}
	if ps.state == TxCommitted {
		tx.CommitTS = ps.commitTS
	}
	// A purged transaction (a deferred advance re-checked, or the stream of
	// an open whose head's page was freed, D646) needs only its end found:
	// its records were handed already and must not be handed again.
	needRecords := !ps.done && !ps.handed && (ps.state == TxRolledBack || ps.txFlags&TxFlagHasPurgeWork != 0)
	pos := ps.walk
	if pos == 0 {
		pos = MakePtr(ps.tx.Page(), ps.tx.Offset()+TxHdrBytes)
	}
	defer func() {
		if err != nil {
			ps.walk = pos
		}
	}()
	refreshed := false
	for {
		if *budget <= 0 {
			ps.walk = pos
			return false, nil
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		page, off := pos.Page(), int(pos.Offset())
		pi, err := p.loadPage(ctx, page, i, false, off)
		if err != nil {
			return false, err
		}
		lower := int(pi.Header.Lower)
		if off < lower {
			if !needRecords && off == PageHeaderBytes {
				// Skip a page of T without decoding its records: its first
				// TXHDR, if any, is the next transaction's.
				if pi.FirstTxHdrOff != 0 {
					pos = MakePtr(page, pi.FirstTxHdrOff)
				} else {
					pos = MakePtr(page, uint16(lower)) //nolint:gosec // G115: lower <= PageSize.
				}
				off = int(pos.Offset())
				*budget-- // a skipped page costs one unit of the pass budget
				if off == lower {
					continue
				}
			}
			n, kind, err := p.frameAt(ctx, page, off, lower)
			if err != nil {
				return false, err
			}
			if kind == KindTxHdr {
				ps.end, ps.endSeq = MakePtr(page, uint16(off)), pi.Seq //nolint:gosec // G115: off < PageSize.
				return true, nil
			}
			if needRecords && (kind == KindUpdate || tx.State == TxRolledBack && (kind == KindIndexInsert || kind == KindIndexBit)) {
				err := p.visit(ctx, i, tx, page, off, n)
				if errors.Is(err, ErrDeadLink) {
					err = p.purgedBefore(ctx, i, err)
					needRecords = false
				}
				if err != nil {
					return false, err
				}
			}
			p.recs.Add(1)
			*budget--
			pos = MakePtr(page, uint16(off+n)) //nolint:gosec // G115: off+n <= lower <= PageSize.
			continue
		}
		if off > lower {
			return false, p.s.fail(corruptPtr(pos, "undo walk position beyond the page's appended bytes"))
		}
		if pi.Next == 0 {
			if !refreshed {
				// The tail may have grown since the copy.
				refreshed = true
				if _, err := p.loadPage(ctx, page, i, true, off); err != nil {
					return false, err
				}
				continue
			}
			ps.end, ps.endSeq = MakePtr(page, uint16(off)), pi.Seq //nolint:gosec // G115: off <= PageSize.
			ps.walk = pos
			return true, nil
		}
		next := pi.Next
		np, err := p.nextPage(ctx, next, pi.Seq, page, i)
		if err != nil {
			return false, err
		}
		if np.Header.Lower == PageHeaderBytes {
			// The next page is linked for a TXHDR not yet appended.
			ps.end, ps.endSeq = MakePtr(next, PageHeaderBytes), np.Seq
			return true, nil
		}
		pos = MakePtr(next, PageHeaderBytes)
		refreshed = false
	}
}

// rolledBackInsertWork reports whether r, an INSERTED UPDATE record of a
// rolled-back transaction, left work that rollback did not do.
func rolledBackInsertWork(r *Record) bool {
	switch r.TargetKind {
	case TargetNode, TargetRel:
		return true // the id returns to its free set
	case TargetDense:
		// The insert may have created the node's sub-tree, in a redo-only
		// record: rollback removed the entry only (rmp #3965).
		return true
	case TargetSchema:
		// A schema CREATE whose record carries the created value named a
		// backing tree, which only purge frees (§12.3, §15.6; DECISION 548,
		// task 3436).
		return len(r.Image) != 0
	}
	return false
}

// visit decodes the UPDATE record at off of p.img — or the IDXINS or IDXBIT
// record of a rolled-back transaction — and hands it to the RecordPurger when
// it needs data-side work.
func (p *Purger) visit(ctx context.Context, i int, tx PurgeTx, page uint64, off, n int) error {
	// Kind and flags bytes without decoding: bits 0–7 and 8–15 of the frame
	// word.
	kind := Kind(p.img[off/8])        //nolint:gosec // G115: field extraction by design.
	flags := Flags(p.img[off/8] >> 8) //nolint:gosec // G115: field extraction by design.
	switch tx.State {
	case TxCommitted:
		if flags&FlagPurgeAction == 0 {
			return nil
		}
	case TxRolledBack:
		if kind == KindUpdate && flags&FlagInserted == 0 {
			return nil
		}
	default:
		return nil
	}
	r, err := p.decodeAt(page, off, n, i)
	if err != nil {
		return err
	}
	if r.TxID != tx.TxID {
		return p.s.fail(corruptPtr(r.Ptr, "undo record owner is not the purged transaction"))
	}
	r.PageSeq = p.imgInfo.Seq
	if tx.State == TxRolledBack && r.Kind == KindUpdate && !rolledBackInsertWork(&r) {
		return nil
	}
	rel, err := p.actions.PurgeRecord(ctx, tx, &r)
	p.takeCuts()
	if rel.Kind.Valid() { // also with an error: the retry finds the id free and does not name it again
		p.ids.Add(1)
		for _, h := range p.hooks {
			h.IDReleased(rel.Kind, rel.ID)
		}
	}
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, pagecache.ErrWouldBlock) || pagecache.Transient(err) {
			return err // retried at the next pass, from this record
		}
		if tx.Earlier && tx.State == TxCommitted && errors.Is(err, ErrDeadLink) {
			return err // the caller rules on it
		}
		return p.failWith(fmt.Errorf("purge record %#x of %#x: %w", uint64(r.Ptr), tx.TxID, err))
	}
	p.actionsN.Add(1)
	crashpoint.Breakpoint(CrashpointRecordPurged)
	return nil
}

// purgedBefore rules on a dead link that the walk of stream i's committed head transaction T
// met, T having ended before the open. When T's undo ends at the very end of a full page,
// an earlier process purged T and could not say so (see the file comment): no more records
// of T are handed out, and purgedBefore returns nil. In any other place purge has always
// moved the head past T, so the link is damaged, and purge stops with cause.
func (p *Purger) purgedBefore(ctx context.Context, i int, cause error) error {
	ps := &p.streams[i]
	full, err := p.endsFull(ctx, i)
	if err != nil {
		return err
	}
	if !full {
		return p.failWith(fmt.Errorf("purge of %#x: %w", ps.txid, cause))
	}
	ps.handed = true
	p.repeated.Add(1)
	return nil
}

// endsFull reports whether the undo of stream i's head transaction ends at the very end of
// a full page. It reads the pages of the transaction, but only the records of the first.
func (p *Purger) endsFull(ctx context.Context, i int) (bool, error) {
	ps := &p.streams[i]
	page := ps.tx.Page()
	pi, err := p.loadPage(ctx, page, i, true, int(ps.tx.Offset()))
	if err != nil {
		return false, err
	}
	for off, lower := int(ps.tx.Offset())+TxHdrBytes, int(pi.Header.Lower); off < lower; {
		n, kind, err := p.frameAt(ctx, page, off, lower)
		if err != nil {
			return false, err
		}
		if kind == KindTxHdr {
			return false, nil
		}
		off += n
	}
	for {
		full := int(pi.Header.Lower) > pagefile.PageSize-FrameBytes
		if pi.Next == 0 {
			return full, nil
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		next := pi.Next
		np, err := p.nextPage(ctx, next, pi.Seq, page, i)
		if err != nil {
			return false, err
		}
		switch {
		case np.Header.Lower == PageHeaderBytes || np.FirstTxHdrOff == PageHeaderBytes:
			return full, nil
		case np.FirstTxHdrOff != 0:
			return false, nil
		}
		page, pi = next, &np
	}
}

// logPurged makes it durable that stream i's head transaction, whose advance is deferred, is
// purged: one PURGE ADVANCE record that moves nothing and clears HAS_PURGE_WORK in the
// TXHDR, so that no open walks the transaction again (see the file comment). It does
// nothing when the flag is clear, for a rolled-back transaction, whose walk needs no undo
// but its own, and when the page of the TXHDR is freed, which says the same
// ([Purger.load]).
func (p *Purger) logPurged(ctx context.Context, i int) error {
	s, ps := p.s, &p.streams[i]
	if ps.state != TxCommitted || ps.txFlags&TxFlagHasPurgeWork == 0 || ps.headFreed() {
		return nil
	}
	step := p.deferStep.Load()
	if step != nil && !(*step)(false) {
		return nil
	}
	if err := s.wal.AcquireCredits(ctx, &p.credits, ownRecordCredits-p.credits.Bytes()); err != nil {
		return err
	}
	defer s.wal.ReleaseCredits(&p.credits)
	if err := p.logPurgedLatched(ctx, i); err != nil {
		return err
	}
	ps.txFlags &^= TxFlagHasPurgeWork
	p.advances.Add(1)
	if step != nil {
		(*step)(true)
	}
	return nil
}

// logPurgedLatched applies and logs the change of [Purger.logPurged] under the exclusive
// latch of the TXHDR's page.
func (p *Purger) logPurgedLatched(ctx context.Context, i int) error {
	s, ps := p.s, &p.streams[i]
	off := int(ps.tx.Offset())
	f, err := s.latchX(ctx, ps.tx.Page())
	if err != nil {
		return err
	}
	defer s.frames.ExclusiveRelease(f)
	w := s.arena.Words(f)[off/8 : (off+TxHdrBytes)/8]
	const work = uint64(TxFlagHasPurgeWork) << 8 // the flags follow the state byte
	old := atomic.LoadUint64(&w[4])
	if atomic.LoadUint64(&w[0]) != frameWord(KindTxHdr, 0, TxHdrBytes) || atomic.LoadUint64(&w[1]) != ps.txid ||
		atomic.LoadUint64(&w[2]) != ps.commitTS || old != uint64(TxCommitted)|work {
		return s.fail(corruptPtr(ps.tx, "TXHDR of a purged transaction changed"))
	}
	o := &p.ops[0]
	s.logger.ResetOps(o)
	o.Put(uint16(off+33), []byte{0}) //nolint:gosec // G115: off < PageSize - TxHdrBytes.
	ob, err := o.Bytes()
	if err != nil {
		return err
	}
	var body [advanceBodyBytes]byte
	binary.LittleEndian.PutUint16(body[0:], uint16(i)) //nolint:gosec // G115: i < MaxStreams.
	p.main = wal.AppendPurgeMain(p.main[:0], wal.PurgeAdvance, body[:])
	s.logger.BeginChange(f)
	atomic.StoreUint64(&w[4], old&^work)
	p.changes = append(p.changes[:0], pagecache.PageChange{Ops: ob, Frame: f})
	p.prec = pagecache.PageRecord{Main: p.main, Changes: p.changes, TxID: ps.txid, Type: wal.RecPurge}
	_, err = s.logger.LogWith(&p.credits, &p.log, &p.prec)
	clear(p.changes)
	p.imgPage = 0
	if err != nil {
		return s.fail(fmt.Errorf("log PURGE ADVANCE of stream %d: %w", i, err))
	}
	return nil
}

// freeChunk logs one PURGE ADVANCE record for stream i: when newHead is non-zero
// it moves the directory head there (its page's sequence newSeq), and it frees
// up to advanceMaxPages pages from ps.freeFrom, ascending, that lie wholly
// before the head page — before the page of a deferred advance when the head
// does not move and an advance is deferred (D646). It returns the number of
// pages freed.
func (p *Purger) freeChunk(ctx context.Context, i int, newHead Ptr, newSeq uint64) (int, error) {
	s, ps := p.s, &p.streams[i]
	headPage, headSeq := ps.freeLimit()
	if newHead != 0 {
		headPage, headSeq = newHead.Page(), newSeq
	}
	// Collect the pages to free: the chain from freeFrom up to the head page.
	n, maps := 0, [advanceMaxMaps]uint64{}
	nmaps := 0
	page, seq := ps.freeFrom, ps.freeSeq
	for n < advanceMaxPages && page != headPage {
		if seq >= headSeq {
			return 0, s.fail(corruptPage(page, "undo page chain passes the directory head"))
		}
		if err := s.checkPage(page); err != nil {
			return 0, s.fail(err)
		}
		var w [2]uint64 // first record's frame word and txid
		if err := p.copy(ctx, page, PageHeaderBytes/8, w[:], &p.hdr, true); err != nil {
			return 0, err
		}
		pi, err := pageInfo(&p.hdr, page)
		if err != nil {
			return 0, s.fail(err)
		}
		if pi.Stream != uint32(i) || pi.Seq != seq || pi.Next == 0 || pi.Header.Lower == PageHeaderBytes || w[1] < mvcc.TxIDBase { //nolint:gosec // G115: i < MaxStreams.
			return 0, s.fail(corruptPage(page, "undo page to free is not a full page of its stream"))
		}
		g, mapPage, idx, ok := pagefile.SpaceMapLocate(pagefile.FileKindUndo, page)
		if !ok {
			return 0, s.fail(corruptPage(page, "undo page outside the space map"))
		}
		if !slices.Contains(maps[:nmaps], mapPage) {
			if nmaps == advanceMaxMaps {
				break
			}
			maps[nmaps] = mapPage
			nmaps++
		}
		p.frees[n] = freePage{page: page, next: pi.Next, txid: w[1], mapPage: mapPage, group: g, idx: idx}
		n++
		page, seq = pi.Next, seq+1
	}
	if n == 0 && newHead == 0 {
		return 0, nil
	}
	txid := ps.gone // it is purged: a head moves past ended transactions only
	if newHead == 0 || txid == 0 {
		if n == 0 {
			// A head advance with no page to free, of a stream whose head
			// transaction is unknown (loaded with its page freed): the
			// free-from page cannot be the new head's page.
			return 0, s.fail(corruptPtr(newHead, "undo head advance of an unknown transaction frees no page"))
		}
		txid = p.frees[0].txid
	}
	// The free-from page after the record: the first page this chunk leaves
	// allocated.
	newFree := ps.freeFrom
	if n > 0 {
		newFree = page
	}
	if err := p.logAdvance(ctx, i, txid, newHead, newSeq, newFree, p.frees[:n], maps[:nmaps]); err != nil {
		return 0, err
	}
	for k := range n {
		// The map bit is FREE already (logged above); Free only lowers the
		// allocator's search hint, through a no-op apply.
		if err := s.alloc.Free(p.frees[k].page, func(pagefile.Allocation) error { return nil }); err != nil {
			return 0, s.fail(err)
		}
	}
	if n > 0 {
		ps.freeFrom, ps.freeSeq = page, seq
		s.addLivePages(-int64(n))
		p.pagesFreed.Add(uint64(n))
		metrics.IncCounter("undo.purge.pages_freed", uint64(n))
	}
	if newHead != 0 {
		ps.head, ps.headSeq = newHead, newSeq
		ps.dirHead, ps.dirSeq = newHead, newSeq
		p.moved.clear(i)
		ps.deferPage, ps.deferSeq = 0, 0
		if ps.freeFrom == ps.head.Page() {
			ps.freeSeq = newSeq
		}
	}
	p.advances.Add(1)
	return n, nil
}

// logAdvance applies and logs one PURGE ADVANCE record of stream i under the
// exclusive latches of the directory page and the space-map pages of frees,
// taken in ascending page order (format §15.1). The record sets the directory
// entry's free-from page to newFree and, when newHead is set, its head.
func (p *Purger) logAdvance(ctx context.Context, i int, txid uint64, newHead Ptr, newSeq, newFree uint64, frees []freePage, maps []uint64) error {
	if i < 0 || i >= MaxStreams {
		return fmt.Errorf("%w: undo stream %d out of range", ErrInvalidConfig, i)
	}
	s, ps := p.s, &p.streams[i]
	dirPage, dirOff := DirLocation(i)
	var pages [1 + advanceMaxMaps]uint64
	pages[0] = dirPage
	np := 1
	for _, m := range maps {
		pages[np] = m
		np++
	}
	for a := 1; a < np; a++ {
		for b := a; b > 0 && pages[b-1] > pages[b]; b-- {
			pages[b-1], pages[b] = pages[b], pages[b-1]
		}
	}
	for k := range np {
		if _, err := s.pager.Fault(ctx, pagefile.FileKindUndo, pages[k]); err != nil {
			return err
		}
	}
	if err := s.wal.AcquireCredits(ctx, &p.credits, ownRecordCredits-p.credits.Bytes()); err != nil {
		return err
	}
	defer s.wal.ReleaseCredits(&p.credits)

	var frames [1 + advanceMaxMaps]uint32
	held := 0
	defer func() {
		for k := held - 1; k >= 0; k-- {
			s.frames.ExclusiveRelease(frames[k])
		}
	}()
	for k := range np {
		f, err := s.latchX(ctx, pages[k])
		if err != nil {
			return err
		}
		frames[k] = f
		held++
	}
	frameOf := func(page uint64) uint32 {
		for k := range np {
			if pages[k] == page {
				return frames[k]
			}
		}
		return pagecache.UnmappedFrame
	}

	// Validate under the latches. A free-from page of 0 is an entry written
	// before the field existed (D614); this record sets it.
	df := frameOf(dirPage)
	if h := pagefile.HeaderFromWords(s.loadWords(df, 0)); h.Type != pagefile.PageTypeUndoDirectory || h.Owner != dirPage-DirFirstPage {
		return s.fail(corruptPage(dirPage, "undo directory page has a wrong type or owner"))
	}
	e, err := DecodeDirEntry(s.loadWords(df, dirOff/8), dirPage)
	if err == nil {
		err = p.checkDirEntry(&e, ps, dirPage)
	}
	if err != nil {
		return s.fail(err)
	}
	for _, fp := range frees {
		h := pagefile.HeaderFromWords(s.loadWords(frameOf(fp.mapPage), 0))
		if h.Type != pagefile.PageTypeSpaceMap || h.Owner != fp.group {
			return s.fail(corruptPage(fp.mapPage, "space-map page has a wrong type or owner"))
		}
	}
	for _, fp := range frees {
		mw := s.arena.Words(frameOf(fp.mapPage))
		word, shift, ok := pagefile.SpaceMapField(fp.idx)
		if !ok || pagefile.SpaceCodeAt(atomic.LoadUint64(&mw[word]), shift) != pagefile.SpaceAllocated {
			return s.fail(corruptPage(fp.mapPage, "undo page to free is not ALLOCATED in the space map"))
		}
	}

	// Op streams: the directory entry, then one stream per map page, in
	// latch (ascending page) order.
	p.changes = p.changes[:0]
	for k := range np {
		o := &p.ops[k]
		s.logger.ResetOps(o)
		if pages[k] == dirPage {
			var b [8]byte
			if newHead != 0 {
				binary.LittleEndian.PutUint64(b[:], uint64(newHead))
				o.Put(uint16(dirOff), b[:]) //nolint:gosec // G115: dirOff < PageSize.
				binary.LittleEndian.PutUint64(b[:], newSeq)
				o.Put(uint16(dirOff+16), b[:]) //nolint:gosec // G115: dirOff+16 < PageSize.
			}
			binary.LittleEndian.PutUint64(b[:], newFree)
			o.Put(uint16(dirOff+24), b[:]) //nolint:gosec // G115: dirOff+24 < PageSize.
			continue
		}
		for _, fp := range frees {
			if fp.mapPage == pages[k] {
				o.MapSet(fp.idx, uint8(pagefile.SpaceFree))
			}
		}
	}
	for k := range np {
		ob, err := p.ops[k].Bytes()
		if err != nil {
			return err
		}
		p.changes = append(p.changes, pagecache.PageChange{Ops: ob, Frame: frames[k]})
	}
	var body [advanceBodyBytes]byte
	binary.LittleEndian.PutUint16(body[0:], uint16(i))
	binary.LittleEndian.PutUint32(body[4:], uint32(len(frees))) //nolint:gosec // G115: len(frees) <= advanceMaxPages.
	binary.LittleEndian.PutUint64(body[8:], uint64(newHead))
	binary.LittleEndian.PutUint64(body[16:], newSeq)
	p.main = wal.AppendPurgeMain(p.main[:0], wal.PurgeAdvance, body[:])

	// Apply and log.
	for k := range np {
		s.logger.BeginChange(frames[k])
	}
	dw := s.arena.Words(df)
	if newHead != 0 {
		atomic.StoreUint64(&dw[dirOff/8], uint64(newHead))
		atomic.StoreUint64(&dw[dirOff/8+2], newSeq)
	}
	atomic.StoreUint64(&dw[dirOff/8+3], newFree)
	for _, fp := range frees {
		mw := s.arena.Words(frameOf(fp.mapPage))
		word, shift, _ := pagefile.SpaceMapField(fp.idx)
		cur := atomic.LoadUint64(&mw[word])
		atomic.StoreUint64(&mw[word], pagefile.WithSpaceCode(cur, shift, pagefile.SpaceFree))
	}
	p.prec = pagecache.PageRecord{Main: p.main, Changes: p.changes, TxID: txid, Type: wal.RecPurge}
	_, err = s.logger.LogWith(&p.credits, &p.log, &p.prec)
	clear(p.changes)
	if slices.ContainsFunc(frees, func(fp freePage) bool { return fp.page == p.imgPage }) {
		p.imgPage = 0
	}
	if err != nil {
		return s.fail(fmt.Errorf("log PURGE ADVANCE of stream %d: %w", i, err))
	}
	crashpoint.Breakpoint(CrashpointAdvanceLogged)
	return nil
}

// The heap of streams with an ended head transaction, keyed by ps.key (then
// stream index, for a total order).

func (p *Purger) less(a, b int32) bool {
	ka, kb := p.streams[a].key, p.streams[b].key
	return ka < kb || ka == kb && a < b
}

func (p *Purger) heapSwap(a, b int) {
	h := p.heap
	h[a], h[b] = h[b], h[a]
	p.streams[h[a]].hpos = int32(a) //nolint:gosec // G115: a < len(heap) <= MaxStreams.
	p.streams[h[b]].hpos = int32(b) //nolint:gosec // G115: b < len(heap) <= MaxStreams.
}

func (p *Purger) heapUp(k int) {
	for k > 0 {
		parent := (k - 1) / 2
		if !p.less(p.heap[k], p.heap[parent]) {
			return
		}
		p.heapSwap(k, parent)
		k = parent
	}
}

func (p *Purger) heapDown(k int) {
	n := len(p.heap)
	for {
		l := 2*k + 1
		if l >= n {
			return
		}
		m := l
		if r := l + 1; r < n && p.less(p.heap[r], p.heap[l]) {
			m = r
		}
		if !p.less(p.heap[m], p.heap[k]) {
			return
		}
		p.heapSwap(k, m)
		k = m
	}
}

func (p *Purger) heapPush(i int) {
	p.heap = append(p.heap, int32(i)) //nolint:gosec // G115: i < MaxStreams.
	k := len(p.heap) - 1
	p.streams[i].hpos = int32(k) //nolint:gosec // G115: k < MaxStreams.
	p.heapUp(k)
}

func (p *Purger) heapRemove(i int) {
	k := int(p.streams[i].hpos)
	if k < 0 {
		return
	}
	last := len(p.heap) - 1
	if k != last {
		p.heapSwap(k, last)
	}
	p.heap = p.heap[:last]
	p.streams[i].hpos = -1
	if k < last {
		p.heapDown(k)
		p.heapUp(k)
	}
}
