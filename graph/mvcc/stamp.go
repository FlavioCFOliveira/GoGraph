package mvcc

// stamp.go — the write stamp (rmp #2288, made per-transaction by rmp #2301): the
// ONE commit record a transaction's versions share, allocated only if the
// transaction actually versions something.
//
// # Why it is shared across packages
//
// A transaction's changes land in two packages that cannot import each other:
// node labels and node properties in lpg, topology — and, inside the same
// immutable entry, per-slot relationship types and columnar edge properties —
// in adjlist. All of them must become visible at ONE instant, so all of them
// must point at one record, so the holder of that record cannot live in either.
//
// # Why the state is per-TRANSACTION and the stamp is only a slot
//
// Until rmp #2301 the record, the version count and the pending transaction id
// were fields ON the [WriteStamp], one set per graph, and its method Begin, since
// removed, said so in its own doc: "the caller must be the only writer for the window's
// duration … so Begin never overwrites a live record". Audit finding E3
// (docs/audit-mvcc-sole-cc-2026-08-02.md §6.1) is what that costs the moment two
// writers overlap, and it is not a data race — every field is atomic — it is
// SILENT DATA LOSS:
//
//	writer A  Begin  → info = armedPending(A)
//	writer B  Begin  → info = armedPending(B)      A's window is gone
//	writer A  End    → takes B's record, or nil
//
// A's versions keep A's transaction id forever. No reader can ever see them, no
// reclaimer can ever free them, and nothing reports it. Pinned by
// TestWriteStamp_TwoTransactionsDoNotShareState.
//
// So the state moved onto [TxState], one per transaction, and [WriteStamp] kept
// exactly two things: the CLOCK, and one atomic slot naming the transaction
// currently stamping. The slot is REPLACED, never mutated, so N writers each
// mutate only their own [TxState].
//
// The slot still exists because a write that carries no transaction has to
// resolve one somehow: the public Go-API mutators are per-operation atomic
// rather than transactional, and adjlist reaches the record through this type
// without being able to see lpg's transaction. A write that DOES carry its
// transaction never consults the slot — it is handed [TxState] directly — which
// is why conflict detection is threaded rather than looked up (see
// graph/lpg/mvcc_writectx.go for the false conflict that taught us the
// difference).
//
// # Why the allocation is lazy
//
// The obvious shape allocates the record when the transaction opens. That put
// one allocation on the previous engine's empty write bracket, which had been allocation-free
// and is guarded by a test that says so — and it charged that allocation to
// applies that version nothing at all, which is every read-only bracket and
// every write that changes no value.
//
// So the record is allocated by the FIRST version that needs it and by nothing
// else. On the armed path a version pays one atomic pointer load to find a
// record that already exists; a transaction that creates no version pays one
// atomic store to arm and one to disarm, and allocates nothing.
//
// # Why a CAS rather than a mutex
//
// Two callers can reach one [TxState]: its owner, and an unsynchronised
// public-API mutator that found the same transaction through the slot. The
// compare-and-swap makes the loser lose a candidate allocation instead of losing
// a record.
//
// # Why one field carries three states
//
// The obvious shape is a bool for "armed" beside a pointer for the record, and
// it cost 4.6 ns on that write bracket — a bracket that had been
// 9.6 ns, so a 48 % regression on an apply that versions nothing at all.
// Five atomic read-modify-writes per bracket is what that buys.
//
// Folding both into the pointer removes three of them: [armedPending] is a
// sentinel that means "a transaction is open and has not needed a record yet",
// so arming is one store, retracting is one swap, and stamping is one load on
// the path where the record already exists.
//
// It also closes a hazard that only appears once [TxState] is recycled. A
// version that reaches a transaction which has ALREADY been retracted must not
// be stamped with its record: the record's commit timestamp is in the past, so
// the version would become visible to readers whose snapshot predates the write
// — a stale snapshot observing a later write. Retract stores nil, so a late
// [TxState.Ensure] sees "no window" and its caller falls back to an untransacted
// timestamp of its own. Getting the version stamped LATER than it happened is
// safe; getting it stamped EARLIER is not.

import (
	"sync"
	"sync/atomic"
)

// armedPending marks an open transaction that has not yet created a version.
//
// It is a distinct address and never a real commit record: nothing reads its
// timestamp, and [TxState.Ensure] replaces it with a genuine record the moment
// one is needed. Its only job is to let one atomic pointer carry the three
// states an open transaction moves through — closed, open-and-empty,
// open-with-a-record.
var armedPending = &CommitInfo{}

// TxState is ONE write transaction's stamping state: the commit record its
// versions share, and how many of them there are.
//
// It belongs to the transaction, not to the graph. Two concurrent writers hold
// two distinct values and neither can observe the other's — which is the whole
// point of rmp #2301 and what a per-graph field could not give.
//
// The zero value is not armed. Arm it with [TxState.Arm], hand it to
// [WriteStamp.Publish] so untransacted writes can find it, and close it with
// [WriteStamp.End] or [TxState.Retract].
//
// Safe for concurrent use.
type TxState struct {
	// info carries three states in one atomic word: nil for no open
	// transaction, [armedPending] for one that has created no version yet, and
	// anything else for the record its versions share. See the file comment for
	// what the alternative measured, and for why a retracted window must read as
	// "no window" rather than as its own past record.
	info atomic.Pointer[CommitInfo]
	// count is how many versions have been stamped with the current record, so
	// the owner can charge exactly that much to a reclamation budget without
	// sampling a counter before and after. It is touched only once a record
	// exists, so info and count are never inconsistent.
	count atomic.Int64
	// txID is the transaction's identity, which the record allocated by the
	// first version will carry.
	//
	// It is set by [TxState.Arm] rather than with the record because the WRITER
	// needs its own identity BEFORE it writes anything: it reads through a
	// snapshot carrying that id, and the ts == txID branch of [Visible] is what
	// lets it see its own uncommitted versions and nobody else's (rmp #2299).
	// A lazily-minted id would not exist yet at the moment the read view is
	// built, and a read view built with the wrong id sees none of its own work.
	//
	// The ALLOCATION stays lazy — that is the property the file comment defends
	// and it is untouched. Arming costs one atomic store.
	//
	// Atomic because a recycled [TxState] is armed again while an unsynchronised
	// public-API mutator may still be reading the one it found a moment ago
	// through the slot; -race is rmp #2301's acceptance instrument and a plain
	// field reports there.
	txID atomic.Uint64
	// adj is the transaction's ADJACENCY WRITE SET: the node id of every
	// adjacency entry on which it created a version (rmp #2965). An abort
	// withdraws exactly those entries, under only their shards' locks, and an
	// abort that wrote no adjacency skips the adjacency entirely. It survives
	// [TxState.Retract], because the abort runs after the retraction, and is
	// emptied by the next [TxState.Arm]. writeSetMu orders the transaction's own
	// writers, which may run on several shards at once.
	writeSetMu sync.Mutex
	adj        []uint64
	// side is the transaction's write set in every versioned store OTHER than
	// the adjacency entries: one [SideWrite] per version it created there, in
	// write order, duplicates included. An abort withdraws exactly those
	// objects, so its cost is proportional to the transaction's own writes and
	// not to the number of objects in the graph that carry history (ACID audit
	// round 6, finding M1). Guarded by writeSetMu, survives [TxState.Retract], and is
	// emptied by the next [TxState.Arm]. A transaction that writes no such store
	// leaves it nil and allocates nothing for it.
	side []SideWrite
	// sideBuf is side's initial backing array, so a transaction that writes a
	// handful of side-store objects — the common statement — enters them without
	// allocating.
	sideBuf [sideInline]SideWrite
	// touched is a caller-defined bit mask of the stores the transaction wrote
	// to ([TxState.Touch]), so an abort can skip the withdrawal scans of the
	// stores it never touched. Emptied by [TxState.Arm].
	touched atomic.Uint32
}

// TouchedAmbient is the [TxState.Touch] bit [WriteStamp.Stamp] sets on a
// transaction whose record an untransacted writer adopted through the ambient
// slot. Such a version is in none of the transaction's write sets, so a caller
// that withdraws an aborted transaction by its write sets must instead scan
// every store when the bit is set. Callers define every other bit of the mask
// and must not use this one.
//
// For use by graph/lpg and graph/adjlist; not part of the stable API.
const TouchedAmbient uint32 = 1 << 31

// Touch records, in the caller-defined mask, that the transaction wrote to the
// stores bits names.
//
// Safe for concurrent use.
//
// For use by graph/lpg and graph/adjlist; not part of the stable API.
func (st *TxState) Touch(bits uint32) {
	if st.touched.Load()&bits != bits {
		st.touched.Or(bits)
	}
}

// Touched returns the mask [TxState.Touch] built since the last [TxState.Arm].
//
// Safe for concurrent use: it is one atomic load.
//
// For use by graph/lpg and graph/adjlist; not part of the stable API.
func (st *TxState) Touched() uint32 { return st.touched.Load() }

// maxRetainedAdjWrites caps the write-set capacity a recycled [TxState] keeps,
// so one bulk transaction does not pin its whole write set in a pool for the
// life of the process.
const maxRetainedAdjWrites = 1024

// NoteAdjacency records that the transaction created a version on the
// adjacency entry of node id.
//
// Safe for concurrent use.
//
// For use by graph/lpg and graph/adjlist; not part of the stable API.
func (st *TxState) NoteAdjacency(id uint64) {
	st.writeSetMu.Lock()
	st.adj = append(st.adj, id)
	st.writeSetMu.Unlock()
}

// SideWrite names one versioned object a transaction wrote outside the
// adjacency entries. Store is a caller-defined store tag and A, B and C the
// object's key within that store, as the caller encodes it.
//
// It is a plain comparable value with no internal synchronisation; copies are
// independent.
//
// For use by graph/lpg and graph/adjlist; not part of the stable API.
type SideWrite struct {
	A, B, C uint64
	Store   uint8
}

// maxRetainedSideWrites caps the side write-set capacity a recycled [TxState]
// keeps, for the reason given on [maxRetainedAdjWrites].
const maxRetainedSideWrites = 1024

// sideInline is the capacity of [TxState.sideBuf].
const sideInline = 8

// NoteSide records that the transaction created a version on the object w
// names. An object equal to the last one recorded is not recorded again, so a
// run of writes to one object costs one entry.
//
// Safe for concurrent use.
//
// For use by graph/lpg and graph/adjlist; not part of the stable API.
func (st *TxState) NoteSide(w SideWrite) {
	st.writeSetMu.Lock()
	if n := len(st.side); n > 0 && st.side[n-1] == w {
		st.writeSetMu.Unlock()
		return
	}
	if st.side == nil {
		st.side = st.sideBuf[:0]
	}
	st.side = append(st.side, w)
	st.writeSetMu.Unlock()
}

// SideWrites returns the side write set [TxState.NoteSide] recorded since the
// last [TxState.Arm]. The slice is valid until that state is armed again, and
// the caller must not modify it.
//
// Safe for concurrent use with [TxState.NoteSide]: a concurrent append writes
// only past the returned slice's length.
//
// For use by graph/lpg and graph/adjlist; not part of the stable API.
func (st *TxState) SideWrites() []SideWrite {
	st.writeSetMu.Lock()
	defer st.writeSetMu.Unlock()
	return st.side
}

// AdjacencyWrites returns the adjacency write set [TxState.NoteAdjacency]
// recorded since the last [TxState.Arm]. The slice is valid until that state
// is armed again, and the caller must not modify it.
//
// Safe for concurrent use with [TxState.NoteAdjacency]: a concurrent append
// writes only past the returned slice's length.
//
// For use by graph/lpg and graph/adjlist; not part of the stable API.
func (st *TxState) AdjacencyWrites() []uint64 {
	st.writeSetMu.Lock()
	defer st.writeSetMu.Unlock()
	return st.adj
}

// Arm opens st's stamping window for the transaction identified by txID, and
// reports whether it could be opened.
//
// It fails, returning false, when st still holds a record — which means it was
// retracted by nobody, or a late writer allocated one into it after its owner
// finished. Such a state must NOT be recycled: a version pointing at that
// record would publish with the wrong transaction. A caller reusing pooled
// state takes a fresh one instead.
//
// Arming allocates nothing; the record appears when the first version asks for
// it.
func (st *TxState) Arm(txID uint64) bool {
	if st.info.Load() != nil {
		return false
	}
	st.count.Store(0)
	st.txID.Store(txID)
	st.touched.Store(0)
	st.writeSetMu.Lock()
	if cap(st.adj) > maxRetainedAdjWrites {
		st.adj = nil
	} else {
		st.adj = st.adj[:0]
	}
	if cap(st.side) > maxRetainedSideWrites {
		st.side = st.sideBuf[:0]
	} else {
		st.side = st.side[:0]
	}
	st.writeSetMu.Unlock()
	st.info.Store(armedPending)
	return true
}

// TxID returns the identity of the transaction currently armed on st, or zero.
func (st *TxState) TxID() uint64 { return st.txID.Load() }

// Versions returns how many versions the open transaction has created so far:
// the count [TxState.Ensure] keeps, read without changing it. It is zero for a
// transaction that has versioned nothing and after [TxState.Retract].
//
// A caller samples it before and after one operation to learn whether that
// operation changed anything: on an armed graph every change is a version, so
// an unchanged count means the operation took no effect (rmp #2965, round 5).
//
// Safe for concurrent use: it is one atomic load.
//
// For use by graph/lpg and graph/adjlist; not part of the stable API.
func (st *TxState) Versions() int64 { return st.count.Load() }

// Reusable reports whether st can be armed for a new transaction — the test
// [TxState.Arm] makes, without arming.
//
// A recycling caller needs it separately because it must decide whether to keep
// a pooled value BEFORE it has a transaction id to arm with.
func (st *TxState) Reusable() bool { return st.info.Load() == nil }

// Retract closes st's window and returns the record its versions share, together
// with how many of them there are.
//
// A nil record means the transaction created no version, so there is nothing to
// publish and nothing to reclaim. The caller publishes the record — Retract
// deliberately does not, because only the caller knows whether the commit
// timestamp must be allocated before or after some other step.
func (st *TxState) Retract() (*CommitInfo, int64) {
	info := st.info.Swap(nil)
	if info == nil || info == armedPending {
		// No version was created, so no record was allocated and the counter was
		// never touched — nothing to reset and nothing to publish.
		return nil, 0
	}
	return info, st.count.Swap(0)
}

// Ensure returns the record the version being created right now must point at,
// allocating it if this is the first version of the transaction, and counts that
// version.
//
// It returns nil when st has no open window, which a caller must treat as "this
// write is not in a transaction" and stamp with a fresh commit timestamp of its
// own. See the file comment for why a retracted window may not answer with its
// own past record.
//
// Called once per version created, never on a read.
func (st *TxState) Ensure() *CommitInfo {
	info := st.info.Load()
	if info == nil {
		return nil
	}
	if info == armedPending {
		cand := NewCommitInfo(st.txID.Load())
		if st.info.CompareAndSwap(armedPending, cand) {
			info = cand
		} else if info = st.info.Load(); info == nil || info == armedPending {
			// The transaction closed underneath an unsynchronised caller, or
			// another caller is mid-CAS. Either way there is no record this
			// version may safely adopt.
			return nil
		}
	}
	st.count.Add(1)
	return info
}

// OpenRecord returns st's record WITHOUT allocating one and without counting a
// version, or nil when st has no open window or has not needed a record yet.
//
// It is [TxState.Ensure] for a caller that wants the record only as an IDENTITY
// — to ask "which transaction is writing?" rather than "give me something to
// stamp a version with". See [WriteStamp.OpenInfo].
func (st *TxState) OpenRecord() *CommitInfo {
	info := st.info.Load()
	if info == nil || info == armedPending {
		return nil
	}
	return info
}

// WriteStamp resolves how the version records a write creates are timestamped
// when the write does not carry its own transaction.
//
// Between [WriteStamp.Publish] and [WriteStamp.End] it names the open
// transaction's [TxState], and every version resolved through it takes that
// transaction's shared record. Outside that window each version takes a fresh
// commit timestamp of its own, which is the correct reading of a direct mutation
// made outside any transaction: it is committed the instant it is made.
//
// The zero value has no clock and stamps everything zero — visible to every
// reader — which is what an unversioned store wants. Attach a clock with
// [WriteStamp.SetClock].
//
// Safe for concurrent use.
type WriteStamp struct {
	clock *Clock
	// cur names the transaction currently stamping, or nil. A SLOT, not state:
	// it is replaced by [WriteStamp.Publish] and [WriteStamp.End] and never
	// mutated, so two concurrent writers cannot corrupt each other's record or
	// version count. See the file comment for what the per-graph shape lost.
	cur atomic.Pointer[TxState]
	// untracked counts versions stamped with NO transaction open — a direct
	// Go-API mutation. Those have no End to charge them to a reclamation budget,
	// and without this they accumulate forever: a caller that never opens a
	// transaction would leak one record per modification for the life of the
	// process. See [WriteStamp.TakeUntracked].
	//
	// It stays on the stamp rather than moving to [TxState] because it is
	// precisely the count of versions that belong to NO transaction, and it is
	// correct under any number of concurrent writers: an atomic counter with one
	// consumer.
	untracked atomic.Int64
	// ambient counts versions that resolved their transaction THROUGH THE SLOT
	// rather than carrying it — the resolution rmp #2320 removed from the Cypher
	// and store write paths, and the one that split a statement across two commit
	// records once two brackets could overlap.
	//
	// It is the acceptance instrument for that removal: a path that carries its
	// transaction leaves this counter untouched, so a test can assert ZERO rather
	// than inspect chains to infer it. See [WriteStamp.TakeAmbient].
	//
	// It costs one atomic add on the ambient branch and NOTHING on the threaded
	// one, because the threaded path never enters that branch — the write resolves
	// its record from the [Tx] it carries and never calls [WriteStamp.Stamp] at
	// all. So the instrument is free exactly where the hot path is.
	ambient atomic.Int64
}

// SetClock attaches the clock that mints commit timestamps.
//
// Must be called before any write and never concurrently with another
// operation.
//
// Not safe for concurrent use.
func (w *WriteStamp) SetClock(c *Clock) { w.clock = c }

// Clock returns the attached clock, or nil.
func (w *WriteStamp) Clock() *Clock { return w.clock }

// Publish names st as the transaction that untransacted writes resolve to.
//
// st must already be armed ([TxState.Arm]); arming and publishing are separate
// so neither has a failure mode a caller can ignore — Arm can refuse a recycled
// state, and a Publish that armed internally would either swallow that or leave
// the caller to unpick a half-opened window.
//
// It allocates nothing. The caller owns st and must close the window with
// exactly one [WriteStamp.End].
//
// Concurrent Publish calls are ordinary since rmp #2320. Each writer arms its OWN
// state, so no record and no count is lost; the slot names whichever arrived last,
// and that is the only thing the slot has ever promised — a write that needs its own
// transaction must CARRY it rather than look it up, which is what [Tx] is for.
func (w *WriteStamp) Publish(st *TxState) { w.cur.Store(st) }

// End closes the window this stamp names and returns the record the
// transaction's versions share, together with how many of them there are.
//
// See [TxState.Retract], which does the work; End additionally clears the slot,
// so an untransacted write arriving afterwards is stamped as what it is.
//
// It is correct ONLY while at most one transaction is open at a time, because it
// closes whichever transaction the slot happens to name rather than the caller's
// own. A caller that can overlap another writer must use [WriteStamp.EndFor];
// see it for what the difference costs.
func (w *WriteStamp) End() (*CommitInfo, int64) {
	st := w.cur.Swap(nil)
	if st == nil {
		return nil, 0
	}
	return st.Retract()
}

// EndFor closes the window of the transaction the CALLER owns and returns the
// record its versions share, together with how many of them there are. It clears
// the slot only if it still names st, so a writer that published later keeps its
// own window open.
//
// # Why this exists and [WriteStamp.End] is not enough
//
// End takes whichever transaction the slot names. While the visibility barrier
// admitted one writer at a time that was always the caller's own, and rmp #2301
// left it that way on purpose: the slot's contract was only ever "whichever
// arrived last". rmp #2304 lets two write brackets overlap, and then End is
// audit finding E3 in its last remaining form — the same silent loss the state
// moved onto [TxState] to prevent, one level up:
//
//	writer A  Publish(&A.tx)
//	writer B  Publish(&B.tx)          the slot now names B
//	writer A  End                     retracts B: takes B's record and count
//	writer B  End                     the slot is nil — retracts nothing
//
// A publishes B's record at A's commit timestamp, so B's writes become visible
// at the wrong instant and B's own versions keep an in-flight transaction id for
// ever: invisible to every reader, unreclaimable by every reclaimer. And, as
// with E3, every field involved is atomic, so -race is silent on it.
//
// Clearing the slot conditionally is the second half. An unconditional clear
// would leave an overlapping writer's untransacted writes — every write the
// Cypher engine makes resolves the transaction through this slot — stamped as
// though no transaction were open, so one statement's mutations would take a
// fresh timestamp each and stop being atomically visible.
//
// Pinned by TestWriteStamp_EndForClosesOnlyItsOwnTransaction.
func (w *WriteStamp) EndFor(st *TxState) (*CommitInfo, int64) {
	if st == nil {
		return nil, 0
	}
	// Retract BEFORE clearing the slot. A late untransacted write that finds st
	// through the slot in between reads a retracted window, which [TxState.Ensure]
	// reports as "no window", and falls back to a fresh timestamp of its own —
	// stamped later than it happened, which is the safe direction (see the file
	// comment). The reverse order would leave a window nobody owns.
	info, count := st.Retract()
	w.cur.CompareAndSwap(st, nil)
	return info, count
}

// Stamp returns how the version being created right now records its
// visibility: the open transaction's shared record, or nil with a fresh commit
// timestamp when no transaction is open.
//
// It is the AMBIENT resolution — it answers with whichever transaction the slot
// names, which is the caller's own only while at most one write bracket is open
// at a time. A write that can overlap another writer must carry its transaction
// and call [Tx.Record] instead; see [Tx] for what adopting a concurrent
// transaction's record measured. Every resolution through here is counted, so
// that separation is testable rather than asserted ([WriteStamp.TakeAmbient]).
//
// Called once per version created, never on a read.
func (w *WriteStamp) Stamp() (*CommitInfo, uint64) {
	if st := w.cur.Load(); st != nil {
		// The writer that adopts st's record carries no handle on st, so it
		// cannot enter the version in st's write sets: st's abort must fall
		// back to scanning every store, and st's commit must record itself as
		// a topology commit (see [TouchedAmbient]).
		//
		// The bit is set BEFORE Ensure, never after (rmp #3167 audit). The
		// owner reads it only after [TxState.Retract], and Retract's swap and
		// Ensure's load of the record are sequentially consistent atomics on
		// the same word: if Ensure adopts the record, its load precedes the
		// swap, so this Touch precedes the owner's read and the owner sees the
		// bit. Set after Ensure, the owner could retract, read no bit, and
		// publish without recording the adopted version. When Ensure finds no
		// window the bit is set needlessly, which only costs a conservative
		// record or a wider abort scan; [TxState.Arm] clears it.
		st.Touch(TouchedAmbient)
		if info := st.Ensure(); info != nil {
			w.ambient.Add(1)
			return info, 0
		}
	}
	return w.UntransactedStamp()
}

// UntransactedStamp returns a fresh commit timestamp for a version that belongs
// to no transaction, BYPASSING the slot entirely.
//
// Two callers need it. A write that carries no transaction at all and never had
// one — [WriteStamp.Stamp]'s fallback. And a write that DOES carry a transaction
// whose window has since been retracted: it must not fall back to the ambient
// slot, because the slot may name a live concurrent transaction and adopting
// that record is precisely the defect rmp #2320 removed.
//
// The timestamp is published immediately, because an untransacted write is
// committed the instant it is made: there is no record for a reader to find in
// flight.
func (w *WriteStamp) UntransactedStamp() (*CommitInfo, uint64) {
	if w.clock == nil {
		return nil, 0
	}
	w.untracked.Add(1)
	ts := w.clock.NextCommitTS()
	// Recorded as a topology commit BEFORE it is published, whichever store the
	// version belongs to: an untransacted write is visible the instant it is
	// published, and nothing here says whether it changed topology, so it is
	// counted as one. Over-recording only costs a cache reuse; under-recording
	// would let a cached projection omit a visible arc (rmp #3167).
	w.clock.NoteTopologyCommit(ts)
	w.clock.PublishCommitTS(ts)
	return nil, ts
}

// OpenInfo returns the record of the open transaction WITHOUT allocating one
// and without counting a version, or nil when no transaction is open or its
// record has not been allocated yet.
//
// It is [WriteStamp.Info] for a caller that wants the record only as an
// IDENTITY — to ask "which transaction is writing?" rather than "give me
// something to stamp a version with". The adjacency uses it to decide whether a
// shard's private slot-array builder belongs to the transaction now writing
// (rmp #2301); getting nil there is not a problem, it just means clone rather
// than mutate in place, which is what a transaction's first version would do
// anyway.
//
// The distinction matters because [WriteStamp.Stamp] and [WriteStamp.Info] both
// have side effects — they allocate the shared record on first use and add to
// the version count — and an identity check must have neither, or a write that
// records nothing would be charged a version and an untransacted write would be
// handed a commit timestamp it never uses.
func (w *WriteStamp) OpenInfo() *CommitInfo {
	st := w.cur.Load()
	if st == nil {
		return nil
	}
	return st.OpenRecord()
}

// OpenTxID returns the identity of the transaction currently open on this stamp,
// or zero when none is.
//
// It is [WriteStamp.OpenInfo] for a caller that wants only the transaction's
// IDENTITY and needs it to be stable from the transaction's FIRST write.
// OpenInfo cannot offer that: the commit record is allocated lazily by the first
// version that needs one, so a caller asking before then gets nil and a caller
// asking after gets a record — two different answers within one transaction.
//
// The id has no such gap. [TxState.Arm] stores it when the window opens, before
// any write can happen, which is what rmp #2299 minted it eagerly for. So a
// per-(shard, transaction) decision keyed on this is stable for the whole
// transaction, where the same decision keyed on the record is not.
//
// It allocates nothing and counts no version.
func (w *WriteStamp) OpenTxID() uint64 {
	st := w.cur.Load()
	if st == nil {
		return 0
	}
	return st.TxID()
}

// Armed reports whether a transaction is currently open on this stamp.
//
// The higher layer uses it to tell "I am inside the barrier" from "I am a bare
// mutator", because the two need different reclamation treatment: the first is
// swept when the transaction closes, the second has to arrange its own.
func (w *WriteStamp) Armed() bool { return w.cur.Load() != nil }

// TakeUntracked returns how many versions have been stamped outside any
// transaction since the last call, and resets the counter.
func (w *WriteStamp) TakeUntracked() int64 { return w.untracked.Swap(0) }

// TakeAmbient returns how many versions have resolved their transaction through
// this stamp's SLOT — rather than carrying it — since the last call, and resets
// the counter.
//
// A write path that carries its transaction must leave it at zero. That is the
// assertion rmp #2320's acceptance rests on, and it is a direct observation
// rather than an inference from chain shapes: a single ambient resolution inside
// a statement is enough to split that statement across two commit records once a
// second bracket is open.
//
// Reads and resets, so exactly one consumer may use it at a time.
func (w *WriteStamp) TakeAmbient() int64 { return w.ambient.Swap(0) }

// AmbientResolutions returns the running count without resetting it, for a
// caller that must observe the counter from two places — a gate that samples
// before and after a region rather than owning the counter outright.
func (w *WriteStamp) AmbientResolutions() int64 { return w.ambient.Load() }

// Info returns the record of the open transaction, allocating it if this is the
// first caller to need one, or nil when no transaction is open.
//
// It is [WriteStamp.Stamp] for a caller that only ever wants the record form —
// lpg's delta chains, which have no use for an inline timestamp when a
// transaction is open.
func (w *WriteStamp) Info() *CommitInfo {
	st := w.cur.Load()
	if st == nil {
		return nil
	}
	return st.Ensure()
}
