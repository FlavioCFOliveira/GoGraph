package paged

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/admitseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/commitfate"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Tx is one storage transaction of the paged engine: a snapshot registered in
// the horizon, the claim state of first-updater-wins, a write sequence (cid) per
// statement, and — from its first change on — a txid and an undo stream.
// Every write stamps the newest version of a record in place with the txid
// (D1a) and appends the previous version to the undo stream; [Tx.Commit]
// publishes them all at once (format §15.4) and [Tx.Rollback] undoes them
// (format §15.5).
//
// # Boundary with store/txn (task 3445)
//
// Tx owns the storage-level transaction: claims, stamped writes, undo, the
// commit record, the durability wait and publication. store/txn keeps its
// public Op-buffering API and applies the buffer through a Tx at commit.
//
// # Statements
//
// Writes carry the transaction's current cid; [Tx.NextStatement] advances it.
// A statement's reads ([Tx.View]) see the transaction's writes of earlier
// statements only (gap analysis §13.7); the direct reads of this type
// ([Tx.NodeID], [Tx.Snapshot]) see every own write.
//
// # End
//
// Commit or Rollback ends a Tx, and it is never used for another transaction: a second
// Commit or Rollback returns [ErrTxDone] and does nothing, so `defer tx.Rollback(ctx)` after
// [Graph.Begin] is safe. Every other method that can fail returns ErrTxDone too, and the views,
// snapshots and kernel cursors taken from it read nothing any more.
//
// A Tx is owned by one goroutine; only its view's seam methods may be called
// by the goroutines of its statement.
type Tx[N comparable, W any] struct {
	g *Graph[N, W]
	// txWork is the working memory, taken from the graph's pool for the life of the
	// transaction and nil once it has ended. The Tx itself is never pooled: the caller still
	// holds it (rmp #4079).
	*txWork[N, W]

	startTS uint64
	txid    atomic.Uint64
	cid     atomic.Uint32
	// done is set when the transaction ends. The snapshots of the transaction are bound to
	// it (mvcc.Snapshot.WithEnd).
	done atomic.Bool
	// readErr is the first read failure recorded by the transaction's views;
	// the transaction cannot commit once it is set.
	readErr atomic.Pointer[error]
	// doom is the conflict that doomed the transaction, once it has ended.
	doom *mvcc.Conflict
	// fate is what [Tx.CommitState] returns, and commitTS the timestamp of the commit.
	fate     error
	commitTS uint64
	// readTS is, for a transaction that ended without a change ([Tx.endEmpty]), the newest
	// commit it may have read.
	readTS uint64
}

// txWork is the state and the working memory of one transaction at a time.
type txWork[N comparable, W any] struct {
	flags     uint64
	inherited mvcc.WaitQueue
	entered   bool
	// began reports that the transaction has called a write, whether or not that changed
	// anything ([Tx.prepareWrite]).
	began bool
	// keepQ, when set ([Graph.UpdateTS] for a writer woken by a hand-off),
	// receives the wait queue the transaction holds if it does not commit,
	// instead of handing it on (task 3550): the writer keeps its place.
	keepQ *mvcc.WaitQueue
	slot  int

	info *mvcc.CommitInfo
	utx  *undo.Tx

	claimant mvcc.Claimant
	claims   *record.Claims
	// denseSeen is what the transaction knows of the nodes with a dense adjacency it wrote to.
	denseSeen record.DenseSeen
	// deltas are the count deltas; deltasLent reports that a caller got them
	// ([Tx.CountDeltas]) and may still hold them when the transaction has ended.
	deltas     *count.TxDeltas
	deltasLent atomic.Bool
	// creads is the read set of the count deltas, re-checked at commit
	// (countreads.go, D593).
	creads   countReads
	prepared bool
	// writeErr is the first write failure that left a part of its change in
	// the transaction; settled is utx.Writes() at the end of the last write
	// that left none ([Tx.endWrite]).
	writeErr error
	settled  uint64

	// admitted reports that the transaction holds a slot of the write
	// admission ([admission]), returned when it ends.
	admitted bool
	// pastLimit exempts the undo of the transaction from the space limit
	// (undo.Store.BeginPastLimit); set by the function of [Graph.Update] before
	// its first write, for a transaction that takes back a failed CREATE.
	pastLimit bool

	// The record working buffers (NodeBuffer, NodeWrite, RelChange, …) are
	// not held here: each record operation takes them from the graph's
	// budget-charged pools for its duration (workbufs.go, task 3522).
	ukw record.UserKeyWrite
	iw  index.Writer

	scratch    scratch
	spill      txSpill[N, W] // spiller's value; zero outside a use
	walDeltas  []wal.CountDelta
	schema     []schemaChange
	createdIDs []uint64
	written    writtenSet
	// tokens reports that the transaction asked for a token that did not exist. Its record is
	// in the log without an undo record, so [undo.Tx.Writes] does not count it ([Tx.empty]).
	tokens bool
	// lastKey is the user key resolved last, encoded, and lastNode its node ([Tx.cachedNode]).
	lastKey  []byte
	lastNode uint64
	keyKnown bool
}

// newTxWork returns the working memory of a transaction of g.
func newTxWork[N comparable, W any](g *Graph[N, W]) *txWork[N, W] {
	t := &txWork[N, W]{deltas: new(count.TxDeltas)}
	t.claims = record.NewClaims(&t.claimant, g.c.Dense)
	t.scratch.init()
	return t
}

// start begins the transaction: register the snapshot (register before
// reading the clock, mvcc.Horizon.EnterHolding), reset the claim state, cid 1.
func (t *Tx[N, W]) start(flags uint64, inherited mvcc.WaitQueue) {
	t.flags, t.inherited, t.entered, t.keepQ = flags, inherited, false, nil
	t.slot = t.g.c.Horizon.EnterHolding()
	t.startTS = t.g.c.Clock.ReadTS()
	t.g.c.Horizon.Publish(t.slot, t.startTS)
	t.claimant.Reset(t.g.c.Status, t.startTS)
	t.claims.Reset(&t.claimant)
	t.cid.Store(1)
	t.info, t.utx, t.prepared, t.pastLimit = nil, nil, false, false
	t.began, t.tokens, t.keyKnown = false, false, false
	t.ukw = record.UserKeyWrite{Claims: &t.claimant, Starter: (*keyStarter[N, W])(t)}
	t.writeErr, t.settled = nil, 0
	t.deltas.Reset()
	t.g.c.Counts.Bind(t.deltas)
	t.creads.reset()
	t.schema = t.schema[:0]
	t.createdIDs = t.createdIDs[:0]
	t.written.reset(t.g.c.Constraints.Generation())
}

// StartTS returns the transaction's snapshot timestamp.
func (t *Tx[N, W]) StartTS() uint64 { return t.startTS }

// AdvanceSnapshot moves the snapshot of a bounded transaction (one run by
// [Graph.Update]) to the latest published commit, and reports whether it
// moved: the statement-level snapshot of a READ COMMITTED writer (sprint
// decision D574). Reads after the call see every commit published before it;
// write-write checks after it refuse only versions committed after the new
// snapshot or still in flight. The records the transaction already wrote keep
// their claims, and the horizon stays at the instant the transaction began,
// which still protects every version a read at the new snapshot needs.
//
// The caller must not carry a value read before the call into a write after
// it: anything it read earlier may have changed. A bounded transaction whose
// writes depend only on what each statement reads (store/txn/pagedcommit,
// whose op buffer reads nothing of its own) calls it between statements, so
// a commit landing between two statements is no longer a write-write
// conflict that ends the whole attempt.
//
// It returns [ErrTxDone] after the transaction ended and an error wrapping
// [ErrInvalidConfig] for a transaction that is not bounded: an explicit
// transaction keeps one snapshot (snapshot isolation, first updater wins).
func (t *Tx[N, W]) AdvanceSnapshot() (bool, error) {
	if t.done.Load() {
		return false, ErrTxDone
	}
	if t.flags&mvcc.BoundedTxBit == 0 {
		return false, fmt.Errorf("%w: only a bounded transaction advances its snapshot", ErrInvalidConfig)
	}
	ts := t.g.c.Clock.ReadTS()
	if ts <= t.startTS {
		return false, nil
	}
	t.startTS = ts
	t.keyKnown = false // another transaction may have deleted the node
	t.claimant.Advance(ts)
	return true, nil
}

// TxID returns the transaction's txid, or 0 before its first change.
func (t *Tx[N, W]) TxID() uint64 { return t.txid.Load() }

// CID returns the current statement's write sequence.
func (t *Tx[N, W]) CID() uint32 { return t.cid.Load() }

// NextStatement starts the transaction's next statement: its writes carry a
// new cid, and its view sees every write of the statements before it. It
// returns the new cid.
func (t *Tx[N, W]) NextStatement() uint32 { return t.cid.Add(1) }

// Snapshot returns the snapshot the transaction's own direct reads use: its
// start, its txid and every own write.
func (t *Tx[N, W]) Snapshot() mvcc.Snapshot {
	return mvcc.Snapshot{StartTS: t.startTS, TxID: t.txid.Load(), CID: mvcc.AllOwnWrites}.WithEnd(&t.done)
}

// statementSnapshot is the snapshot of the current statement's reads: own
// writes of earlier statements only.
func (t *Tx[N, W]) statementSnapshot() mvcc.Snapshot {
	return mvcc.Snapshot{StartTS: t.startTS, TxID: t.txid.Load(), CID: t.cid.Load()}.WithEnd(&t.done)
}

// CountDeltas returns the transaction's uncommitted count deltas, or nil when
// it has none or has ended. They are empty once the transaction has ended.
func (t *Tx[N, W]) CountDeltas() *count.TxDeltas {
	if t.done.Load() || t.deltas.Empty() {
		return nil
	}
	if !t.deltasLent.Load() {
		t.deltasLent.Store(true) // the goroutines of a statement ask for them together
	}
	return t.deltas
}

// Doomed returns the conflict that doomed the transaction, or nil.
func (t *Tx[N, W]) Doomed() *mvcc.Conflict {
	if t.done.Load() {
		return t.doom
	}
	return t.claimant.Doomed()
}

// View returns the read view of the transaction's current statement: the
// Cypher paged read seam over the transaction's snapshot and cid. It stays
// valid until the transaction ends.
func (t *Tx[N, W]) View() *ReadView[N, W] {
	return &ReadView[N, W]{g: t.g, tx: t, slot: -1}
}

// recordReadFailure records the first read failure of the transaction.
func (t *Tx[N, W]) recordReadFailure(err error) {
	if err != nil {
		t.readErr.CompareAndSwap(nil, &err)
	}
}

// ReadFailure returns the first read failure recorded by the transaction's
// views, or nil.
func (t *Tx[N, W]) ReadFailure() error {
	if p := t.readErr.Load(); p != nil {
		return *p
	}
	return nil
}

// endWrite ends a write of the transaction: every exported write defers it,
// directly, on its named error result. A write that fails, or panics, after it
// logged a change leaves a part of its change behind, which must never commit
// (rmp #3968): its error is kept, later writes are refused with it and
// [Tx.CommitTS] rolls back. One that fails before it logged anything leaves the
// transaction usable. A doomed transaction keeps its conflict instead. It also
// stops the store on a store-level failure ([Graph.stopIfFatal], D606).
//
// Exported writes do not call each other: the inner one would settle a part of
// the outer one.
func (t *Tx[N, W]) endWrite(errp *error) { //nolint:gocritic // ptrToRefParam: a deferred call sets the named result
	r := recover()
	err := *errp
	if t.done.Load() { // it ended before the write, which did nothing
		if r != nil {
			panic(r)
		}
		*errp = ErrTxDone
		return
	}
	if r != nil {
		err = fmt.Errorf("panic in a write: %v", r)
	}
	if err == nil {
		err = t.deltasErr()
	}
	if t.utx != nil {
		switch n := t.utx.Writes(); {
		case err == nil:
			t.settled = n
		case n != t.settled:
			t.failWrite(err)
		}
	}
	if r != nil {
		panic(r)
	}
	*errp = t.g.stopIfFatal(err)
}

// deltasErr returns why the transaction's count deltas refused one, or nil. The
// counters are then short of a change, so the transaction cannot commit.
func (t *Tx[N, W]) deltasErr() error {
	err := t.deltas.Err()
	if errors.Is(err, count.ErrTooManyDeltas) {
		return fmt.Errorf("%w: %w", ErrTxTooLarge, err)
	}
	return err
}

// failWrite records err as the write failure of the transaction, unless it has
// one or is doomed.
func (t *Tx[N, W]) failWrite(err error) {
	if t.writeErr == nil && t.claimant.Doomed() == nil {
		t.writeErr = fmt.Errorf("%w: %w", ErrWriteFailed, err)
	}
}

// writeFailure returns the error that refuses the commit of a transaction
// holding a part of a write, or nil. A change logged since the last write that
// ended belongs to one that did not end in [Tx.endWrite].
func (t *Tx[N, W]) writeFailure() error {
	if t.writeErr == nil && t.utx != nil && t.utx.Writes() != t.settled {
		return fmt.Errorf("%w: a write did not end", ErrWriteFailed)
	}
	return t.writeErr
}

// AddDegree implements record.DegreeDeltas: the dense degree counters of
// the transaction's adjacency writes. It does nothing once the transaction has ended.
func (t *Tx[N, W]) AddDegree(node uint64, relType uint32, d record.Dir, delta int64) {
	if t.done.Load() {
		return
	}
	t.deltas.Add(count.DegreeKey(node, relType, keyDir(d)), delta)
}

// keyDir maps an adjacency direction code to a count-key direction code.
func keyDir(d record.Dir) count.KeyDir {
	switch d {
	case record.DirLoop:
		return count.DirLoop
	case record.DirIn:
		return count.DirIn
	default:
		return count.DirOut
	}
}

// checkUsable refuses a write of an ended, doomed or failed transaction.
func (t *Tx[N, W]) checkUsable(ctx context.Context) error {
	if t.done.Load() {
		return ErrTxDone
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if d := t.claimant.Doomed(); d != nil {
		return d
	}
	if err := t.ReadFailure(); err != nil {
		return err
	}
	if t.writeErr != nil {
		return t.writeErr
	}
	return t.g.usable()
}

// abortEmpty ends txid, whose undo begin failed so that nothing was stamped,
// as an empty abort: the commit-status entry becomes ABORTED, which gives its
// stream back, and is removed; then the transaction leaves the wait table.
//
// Purge removes the entry of every other transaction, which it finds through the
// undo header (TXHDR). This one has none, so its entry would stay and block the
// stream for good once the stream came round to it (rmp #3973). No reader can miss
// the entry: no record and no index carries txid.
func (t *Tx[N, W]) abortEmpty(txid uint64) error {
	g := t.g
	err := g.c.Status.Abort(txid, g.c.Clock.ReadTS())
	if err == nil {
		err = g.c.Status.Forget(txid)
	}
	t.leaveRefused(txid)
	return err
}

func init() {
	admitseam.Register(func(ctx context.Context, tx any) error {
		t, ok := tx.(interface{ admitWriter(context.Context) error })
		if !ok {
			return fmt.Errorf("%w: %T is not a paged transaction", ErrInvalidConfig, tx)
		}
		return t.admitWriter(ctx)
	})
}

// admitWriter takes the write-admission slot of an explicit transaction, unless
// it holds one (a bounded transaction always does, [Graph.begin]). The slot is
// kept until the transaction ends (D618). The transaction's first write calls it;
// a caller that takes a lock of its own around its writes calls it before that
// lock, through internal/admitseam (rmp #4011).
func (t *Tx[N, W]) admitWriter(ctx context.Context) error {
	if t.done.Load() {
		return ErrTxDone
	}
	if t.admitted {
		return nil
	}
	if err := t.g.admit.acquire(ctx); err != nil {
		return err
	}
	t.admitted = true
	return nil
}

// # A write that changes nothing (rmp #4223)
//
// A write first calls [Tx.prepareWrite], and [Tx.beginWriter] only when it has found that it
// changes something. So a property set to the value it has, a label that the node has, or the merge
// of a node that is there takes no undo stream, no txid and no commit timestamp, and logs nothing.
//
// No conflict is lost by it. The write reads the newest version of its record and rules on it with
// its snapshot ([record.Claims]) before it compares anything, and that ruling does not use the txid but
// for the transaction's own versions, of which it has none yet. So a version of a transaction
// in flight, or committed after the snapshot, refuses the write whether or not the value
// is the same. A write that finds no change has never stamped the record, so what another transaction does to
// it later was never this one's to refuse. And a write that does change something rules once more
// under the page latch, by which it finds what happened while it waited for its undo stream.

// prepareWrite readies the transaction for a write: it checks that it can go on, admits it, and
// gives its working writes the statement's cid. It logs nothing.
func (t *Tx[N, W]) prepareWrite(ctx context.Context) error {
	if err := t.checkUsable(ctx); err != nil {
		return err
	}
	t.deltas.BindStatement(memtrack.FromContext(ctx))
	if t.utx == nil {
		if err := t.admitWriter(ctx); err != nil {
			return err
		}
	}
	t.began = true
	t.setCID()
	return nil
}

// ensureWriter readies the transaction for a write that is sure to change something: it is
// [Tx.prepareWrite] and [Tx.beginWriter].
func (t *Tx[N, W]) ensureWriter(ctx context.Context) error {
	if err := t.prepareWrite(ctx); err != nil {
		return err
	}
	return t.beginWriter(ctx)
}

// beginWriter makes the transaction a writer, unless it is one, before its first change: it mints
// the txid on an undo stream (mvcc.CommitStatus.Begin), enters the wait table when bounded
// (before the first stamp reaches a page), binds the claim state and starts the undo side, whose
// header is in the log before any other record of the transaction. It can wait for a stream and for
// purge, so the caller holds no latch and no lock.
func (t *Tx[N, W]) beginWriter(ctx context.Context) error {
	if t.utx != nil {
		return nil
	}
	_, err := t.startWriter(ctx, true)
	return err
}

// keyStarter is a Tx as the user-key store sees it ([record.UserKeyStarter]).
type keyStarter[N comparable, W any] Tx[N, W]

// StartWrite implements [record.UserKeyStarter].
func (k *keyStarter[N, W]) StartWrite(ctx context.Context) (bool, error) {
	return (*Tx[N, W])(k).startWriter(ctx, false)
}

// startWriter is the body of [Tx.beginWriter]. Without wait it returns false, with nothing done,
// when it would have to wait for another transaction or for purge.
func (t *Tx[N, W]) startWriter(ctx context.Context, wait bool) (bool, error) {
	g := t.g
	flags := t.flags & (mvcc.ImplicitTxBit | mvcc.BoundedTxBit)
	var (
		txid uint64
		info *mvcc.CommitInfo
		err  error
	)
	if wait {
		txid, info, err = g.c.Status.Begin(ctx, flags)
	} else {
		if !t.pastLimit && g.c.Undo.Crowded() {
			return false, nil
		}
		var ok bool
		txid, info, ok, err = g.c.Status.TryBegin(flags)
		if err == nil && !ok {
			return false, nil
		}
	}
	if errors.Is(err, mvcc.ErrNoUndoStream) {
		if cause := g.c.Rollback.Retrying(); cause != nil {
			// Rollbacks hold the streams, and wait for what this error names (rmp #4054).
			return false, fmt.Errorf("paged: begin write transaction: %w; rollbacks wait: %w%s", err, cause, g.c.heldText())
		}
		return false, fmt.Errorf("paged: begin write transaction: %w%s", err, g.c.heldText())
	}
	if err != nil {
		return false, fmt.Errorf("paged: begin write transaction: %w", err)
	}
	if t.flags&mvcc.BoundedTxBit != 0 {
		g.c.Waits.Enter(txid, t.inherited)
		t.inherited, t.entered = mvcc.WaitQueue{}, true
	}
	begun := false
	defer func() {
		if !begun {
			// The undo begin panicked (the store's metrics backend is called
			// on its path, sprint 382 D653): settled as its error below. The
			// panic propagates; an abort error is the store's own failure,
			// reported by its next use.
			_ = t.abortEmpty(txid)
		}
	}()
	begin := g.c.Undo.Begin
	switch {
	case t.pastLimit:
		begin = g.c.Undo.BeginPastLimit
	case !wait:
		begin = g.c.Undo.BeginAdmitted
	}
	utx, err := begin(ctx, txid)
	begun = true
	if err != nil {
		aerr := t.abortEmpty(txid)
		return false, g.stopIfFatal(errors.Join(fmt.Errorf("paged: begin undo stream: %w", err), aerr))
	}
	t.txid.Store(txid)
	t.info, t.utx = info, utx
	t.claimant.Bind(txid)
	g.counters.BeginWriter(txid)
	t.ukw.Tx, t.ukw.Chain, t.ukw.Hint = utx, utx.ChainUndo(), uint32(utx.Stream()) //nolint:gosec // G115: a stream is below undo.MaxStreams
	t.iw.Tx = utx
	t.setCID()
	return true, nil
}

// setCID stamps the current cid on the transaction's own working writes;
// the pooled record writes take it when an operation acquires them.
func (t *Tx[N, W]) setCID() {
	cid := t.cid.Load()
	t.ukw.CID, t.iw.CID = cid, cid
}

// getRelChange returns a pooled relationship change bound to the
// transaction's current statement, for one operation; putRelChange ends it.
func (t *Tx[N, W]) getRelChange() (*record.RelChange, bool) {
	rc, charged := t.g.work.relChanges.get()
	rc.Tx, rc.RelClaim, rc.NodeClaim, rc.Degrees = t.utx, t.claims.RelClaim(), t.claims.NodeClaim(), t
	rc.StartTS, rc.Seen, rc.Bufs, rc.CID = t.claimant.StartTS(), &t.denseSeen, lentVisBufs{t.g.work.visBufs}, t.cid.Load()
	return rc, charged
}

// putRelChange returns rc, taken by getRelChange, to the pool.
func (t *Tx[N, W]) putRelChange(rc *record.RelChange, charged bool) {
	rc.Tx, rc.RelClaim, rc.NodeClaim, rc.Degrees, rc.Seen, rc.Bufs = nil, nil, nil, nil, nil, nil
	t.g.work.relChanges.put(rc, charged)
}

// chainWrite names a chain written for record owner in this transaction, which is a writer.
func (t *Tx[N, W]) chainWrite(owner uint64) record.ChainWrite {
	return record.ChainWrite{Undo: t.utx.ChainUndo(), TxID: t.txid.Load(), Owner: owner, Hint: t.ukw.Hint}
}

// txSpill is the [record.Spiller] of a transaction. It makes the transaction a writer before the
// first chain it writes: a value too large to stay inline is a change always.
type txSpill[N comparable, W any] struct {
	record.ChainTx
	t     *Tx[N, W]
	owner uint64
}

// SpillValue implements [record.Spiller].
func (s *txSpill[N, W]) SpillValue(ctx context.Context, data []byte) (record.ChainRef, error) {
	if err := s.t.beginWriter(ctx); err != nil {
		return record.ChainRef{}, err
	}
	s.W = s.t.chainWrite(s.owner)
	return s.ChainTx.SpillValue(ctx, data)
}

// spiller returns the transaction's chain spiller for values owned by owner,
// valid until the next spiller call. A version written from scratch may take
// record.MaxPackedChains packed chains (keeps nil); one that keeps the
// out-of-line values of the block keeps takes what that block leaves
// (record.ChainTx.Keeps). It is a field of the pooled working memory rather
// than a composite literal: a &txSpill{} literal escapes through the
// record.Spiller interface and cost one allocation per property write
// (task 3527). finish clears it.
func (t *Tx[N, W]) spiller(owner uint64, keeps []byte) record.Spiller {
	t.spill = txSpill[N, W]{
		ChainTx: record.ChainTx{Store: t.g.c.Chains, Packs: record.MaxPackedChains, Keeps: keeps},
		t:       t, owner: owner,
	}
	return &t.spill
}

// leaveWaits removes a bounded transaction from the wait table, after its
// commit-status entry was published, and wakes the first writer waiting for
// it.
func (t *Tx[N, W]) leaveWaits(txid uint64) {
	if t.entered {
		t.g.c.Waits.Leave(txid)
		t.entered = false
	}
}

// leaveRefused is [Tx.leaveWaits] for a transaction that ends without
// committing. With keepQ set (a writer woken by a hand-off, task 3550) the
// entry's queue — the writers queued behind this one — is taken back into
// keepQ rather than woken: the writer runs again ahead of them.
func (t *Tx[N, W]) leaveRefused(txid uint64) {
	if t.keepQ == nil || !t.entered {
		t.leaveWaits(txid)
		return
	}
	*t.keepQ = t.keepQ.Concat(t.g.c.Waits.Take(txid))
	t.entered = false
}

// Commit commits the transaction (format §15.4): refuse when a read failed or
// a conflict doomed it (rolled back), reserve the count deltas, allocate the
// commit timestamp before the WAL force, append the COMMIT record carrying
// the deltas, wait for it to be durable (group commit), then publish —
// COMMITTED in the commit-status table, the deltas in the count store, the
// frontier — and release the stream. A transaction that wrote nothing only
// releases its snapshot, and so does one whose writes changed nothing: it has no undo
// stream and no record in the log. One that became a writer and changed nothing all the
// same ends without a COMMIT record and without a wait for the disk ([Tx.empty]). A store
// that has fail-stopped refuses the commit with its fail-stop error and rolls the transaction back. A transaction with
// a write that failed half-way is rolled back and refused with
// [ErrWriteFailed], and one whose final state violates a schema constraint in
// force with an *index.ConstraintError. A durability
// failure fail-stops the store: the commit is neither published nor rolled
// back, its error wraps [ErrCommitUnknown], and every later operation is refused
// with an error wrapping pagefile.ErrStoreUnavailable. The error of a failure
// after the COMMIT record is durable wraps [ErrCommitted]. After any other error
// nothing of the transaction is stored. The context is not observed once the COMMIT
// record is being written, which for a record of many count deltas is a write of
// up to 16 MiB.
//
// The transaction ends whatever Commit returns; a second call returns [ErrTxDone].
// [Tx.CommitTS] is Commit reporting the commit timestamp. Like it, Commit returns only once the
// commit is visible to every new snapshot.
func (t *Tx[N, W]) Commit(ctx context.Context) error {
	_, err := t.CommitTS(ctx)
	return err
}

// CommitState says what a panic out of [Tx.CommitTS], or behind it, leaves: an error matching
// [ErrCommitted] when the transaction is committed, one matching [ErrCommitUnknown] when that is not
// known, and nil when nothing of it is stored. Call it once the transaction has ended, on the
// goroutine that ended it.
func (t *Tx[N, W]) CommitState() error { return t.fate }

// ended notes the fate of a transaction that is, or may be, committed and returns err, the error
// met then, wrapped in it.
func (t *Tx[N, W]) ended(fate, err error) error {
	t.fate = fate
	if err == nil {
		return nil
	}
	return fmt.Errorf("paged: %w: %w", fate, err)
}

// MarkCommitting records that the caller has decided to commit the
// transaction (sprint 382 D651): from now on it runs no caller code, only
// [Tx.Commit] or [Tx.Rollback]. A UNIQUE insert of another transaction that
// this one blocks then waits for it to end instead of being refused with a
// serialization conflict, and reports the violation when it committed.
// [Tx.CommitTS] marks it, before it checks the constraints. It is idempotent, a no-op for a
// transaction that changed nothing, and returns [ErrTxDone] for one that has ended.
func (t *Tx[N, W]) MarkCommitting() error {
	if t.done.Load() {
		return ErrTxDone
	}
	if t.utx == nil {
		return nil
	}
	return t.g.c.Status.MarkCommitting(t.txid.Load())
}

// CommitTS is [Tx.Commit] returning the transaction's commit timestamp: the
// instant a session records (lpg.Session). It is 0 when the
// transaction changed nothing (it published no instant) and when the commit
// failed. Once the commit is published the timestamp is non-zero, even when
// a schema change the transaction carried then fails to apply: that error is
// returned with the timestamp, because the commit stands.
//
// # It returns only once the commit is visible (rmp #4148)
//
// Whoever learns of a commit may begin a transaction next, or tell somebody else, and that one must
// see it. The frontier of the snapshots is contiguous: while an earlier commit is on its way to the
// disk, it stays below this one. So CommitTS waits for that, also behind an error or a panic that
// follows the commit, as [Graph.UpdateTS] does (sprint decision D577, rmp #4002). By then the
// transaction has ended and holds nothing: no snapshot, no admission slot, no claim, no stream, no
// latch. ctx does not end the wait, because its error would say that a committed transaction failed.
//
// The wait ends. It is for the commits with a lower timestamp, a finite number. Between its timestamp
// and its end a commit waits for no snapshot, no other transaction and no lock that a reader holds: it
// logs one record, waits for the fsync of its group, and publishes. The one code of the host that runs
// there is the metrics backend. One that blocks holds up this commit and all later ones, and one that
// commits through the same graph waits for itself, so a backend must do neither.
// Every way out ends the timestamp: it is published on success, also when a schema change behind it
// fails, and abandoned when the record cannot be logged, when the fsync fails or Close has shut the
// log, and when the publication fails. A panic, and a hook or a metrics backend that ends the
// goroutine with runtime.Goexit, count as the failure or the success at the same step (D653).
//
// The transaction ends whatever CommitTS returns.
//
// A panic raised while CommitTS runs — the store's metrics backend is called
// inside the commit path — is recovered, settled as the error at the same
// step would be, and then re-raised to the caller (sprint 382 D653, the paged
// analogue of rmp #2727): before the commit timestamp is allocated the
// transaction is rolled back; once its COMMIT record is durable the commit is
// published exactly as on success, so it stays visible with its index and
// count effects and the writer is released; while the record's durability is
// unknown the store fail-stops, as on a failed group commit. No panic leaves
// the timestamp unfinished, which would park every later commit and Close.
// The end of the goroutine by runtime.Goexit is settled in the same way.
func (t *Tx[N, W]) CommitTS(ctx context.Context) (uint64, error) {
	defer t.awaitVisible(ctx) // after the end of the transaction, and also when commit panics
	return t.commit(ctx)
}

// awaitVisible waits, after the end of the transaction, until its commit is visible, if it has one,
// and notes it as acknowledged. For a transaction that ended without a change it does the same with
// the newest commit it may have read: a bookmark taken next is then as new as what it read.
func (t *Tx[N, W]) awaitVisible(ctx context.Context) {
	ts := t.readTS
	if t.fate == ErrCommitted { //nolint:errorlint // fate is one of two values
		ts = t.commitTS
	}
	if ts == 0 {
		return
	}
	c := t.g.c.Clock
	_ = c.AwaitVisible(context.WithoutCancel(ctx), ts) // it fails only with its context
	t.g.acknowledged(ts)
}

// commit is [Tx.CommitTS] without the wait, for [Graph.UpdateTS], which first retires the hand-off
// token of its writer.
func (t *Tx[N, W]) commit(ctx context.Context) (uint64, error) {
	if t.done.Load() {
		return 0, ErrTxDone
	}
	defer t.finish()
	var (
		stage = commitChecking
		ts    uint64
		lsn   int64
	)
	defer func() {
		if stage == commitPublished {
			return // nothing left to settle; a panic propagates unchanged
		}
		r := recover()
		if r == nil && stage == commitChecking && t.utx == nil {
			return // a normal return: it left no undo stream, or gave it to the rollback
		}
		// A panic, or the end of the goroutine (runtime.Goexit), which recover does not report:
		// from commitLogging on, a normal return sets commitPublished first.
		t.settlePanickedCommit(ctx, stage, ts, lsn)
		if r != nil {
			panic(r)
		}
	}()
	if err := t.ReadFailure(); err != nil {
		return 0, errors.Join(fmt.Errorf("%w: %w", ErrReadFailed, err), t.rollback(context.WithoutCancel(ctx)))
	}
	if d := t.claimant.Doomed(); d != nil {
		return 0, errors.Join(d, t.rollback(context.WithoutCancel(ctx)))
	}
	if err := t.writeFailure(); err != nil {
		return 0, errors.Join(err, t.rollback(context.WithoutCancel(ctx)))
	}
	if t.utx == nil && !t.began {
		return 0, nil
	}
	// A store that fail-stopped since the transaction began (a background
	// page write-back failed, rmp #3742) acknowledges no further commit.
	if err := t.g.failStopCause(); err != nil {
		return 0, errors.Join(err, t.rollback(context.WithoutCancel(ctx)))
	}
	if t.utx == nil {
		t.endUnchanged()
		return 0, nil
	}
	if t.empty() {
		return 0, t.endEmpty(ctx)
	}
	if err := t.MarkCommitting(); err != nil {
		return 0, errors.Join(err, t.rollback(context.WithoutCancel(ctx)))
	}
	if err := t.checkConstraints(ctx); err != nil {
		// The check reads the store, so it can also meet a failure that stops it.
		return 0, t.g.stopIfFatal(errors.Join(err, t.rollback(context.WithoutCancel(ctx))))
	}
	// The labels and adjacency the count deltas were computed from must
	// still hold (D593): refused with a serialization conflict otherwise.
	if err := t.validateCountReads(ctx); err != nil {
		return 0, errors.Join(err, t.rollback(context.WithoutCancel(ctx)))
	}
	g := t.g
	txid := t.txid.Load()
	if err := t.deltasErr(); err != nil {
		return 0, errors.Join(err, t.rollback(context.WithoutCancel(ctx)))
	}
	if err := g.c.Counts.Prepare(t.deltas); err != nil {
		return 0, errors.Join(err, t.rollback(context.WithoutCancel(ctx)))
	}
	t.prepared = true
	if err := g.c.Status.AwaitCommitSlot(ctx, g.c.Clock); err != nil {
		return 0, errors.Join(err, t.rollback(context.WithoutCancel(ctx)))
	}
	ts = g.c.Clock.AllocateFor(t.info, false)
	stage = commitLogging
	t.commitTS = ts
	t.walDeltas = t.walDeltas[:0]
	if !g.InMemory() { // the record carries them for recovery only
		t.walDeltas = t.deltas.AppendWAL(t.walDeltas)
	}
	var err error
	lsn, err = t.utx.LogCommit(ctx, ts, t.walDeltas)
	if cap(t.walDeltas)*32 > maxRetainedScratch { // 32 B each
		t.walDeltas = nil // it must not stay with the pooled transaction
	}
	if err != nil {
		stage = commitPublished // settled here; a later panic has nothing to settle
		g.c.Clock.AbandonCommit(t.info, ts)
		err = g.stopIfFatal(errors.Join(err, t.rollback(context.WithoutCancel(ctx))))
		if errors.Is(err, pagefile.ErrStoreUnavailable) {
			// The log failed under the record. It should not hold a whole one, but nobody has read it.
			return 0, t.ended(ErrCommitUnknown, err)
		}
		return 0, err
	}
	stage = commitSyncing
	if err := g.logDurable(lsn); err != nil {
		stage = commitPublished
		t.abandonUndurable(ts)
		return 0, t.ended(ErrCommitUnknown, storeerr.Map(g.failStop(fmt.Errorf("commit record not durable: %w", err))))
	}
	stage = commitDurable
	if h := g.c.commitHooks; h != nil && h.AfterDurable != nil {
		h.AfterDurable(txid, ts) // test seam (D591); nil in production
	}
	stage = commitPublishing
	if err := t.publishCommit(txid, ts); err != nil {
		stage = commitPublished
		return 0, t.ended(ErrCommitted, err)
	}
	stage = commitPublished
	t.fate = ErrCommitted
	if h := g.c.commitHooks; h != nil && h.AfterPublish != nil {
		h.AfterPublish(txid, ts) // test seam (rmp #3962); nil in production
	}
	return ts, t.ended(ErrCommitted, t.applySchema(ctx, ts))
}

// endUnchanged ends a transaction whose writes changed nothing, so that it never became a writer: it has
// nothing in the log and nothing to undo. For its counters it has committed.
func (t *Tx[N, W]) endUnchanged() {
	t.began = false
	t.g.counters.Commit(uint64(t.slot)) //nolint:gosec // G115: a slot number, which only chooses a stripe
	// Every commit that the snapshot shows was noted here before it was published.
	t.readTS = t.g.committed.Load()
}

// empty reports whether the transaction, which is a writer, changed nothing that outlives
// it: a write that was refused after it had begun, for example. What a transaction can change is:
//
//   - records, user keys, index entries, schema definitions, value chains and the pages and trees
//     they name: each has an undo record, or rewrites a version of the same statement, and
//     [undo.Tx.Writes] counts both;
//   - tokens (labels, relationship types, property keys): a system record without undo, which is
//     never taken back and which nothing forces to the disk before the next commit;
//   - counters: they follow the record writes;
//   - registries of indexes and constraints: they follow the schema definitions.
//
// The counters and the definitions are asked for all the same. An id that was allocated and not used
// is not a change: an open finds it free, whether the transaction commits or not.
func (t *Tx[N, W]) empty() bool {
	return t.utx.Writes() == 0 && !t.tokens && t.deltas.Empty() && len(t.schema) == 0
}

// endEmpty ends a transaction that is [Tx.empty] as a commit that has nothing to say: an END record
// closes its undo header, which nobody waits for. A crash that loses it leaves a transaction without
// writes, which the next open rolls back.
//
// Nothing the transaction read needs a wait either. A commit is published only after its record is
// durable ([Tx.commit]), so all that a snapshot shows is on the disk already.
func (t *Tx[N, W]) endEmpty(ctx context.Context) error {
	g, txid, utx := t.g, t.txid.Load(), t.utx
	t.utx, t.began = nil, false
	ended := false
	// Deferred for the reason given in rollback. For its counters and its waiters a
	// transaction that ends here has committed.
	defer func() {
		if ended {
			t.leaveWaits(txid)
			g.counters.Commit(txid)
		} else {
			t.leaveRefused(txid)
			g.counters.Abort(txid)
		}
		g.counters.EndWriter(txid)
	}()
	if err := g.c.Rollback.Rollback(context.WithoutCancel(ctx), utx); err != nil {
		if errors.Is(err, undo.ErrTxState) {
			utx.Release() // as in rollback
			return g.failStop(err)
		}
		return g.stopIfFatal(err)
	}
	ended = true
	// Every commit that the snapshot shows was noted here before it was published.
	t.readTS = g.committed.Load()
	return nil
}

// logDurable makes the log durable up to lsn, the end of a COMMIT record. In the in-memory mode
// ([Graph.InMemory]) nothing can read the log after a crash, so it waits for nothing (rmp #4176). There
// is no log then (rmp #4188), unless a test gave a filesystem for it ([Options.WALFS]): that one goes to
// its file when its buffer is full or a page is written back, and a commit after a failure of that
// write fails as one whose own write fails. A store on a directory that is kept
// always waits, with [Options.NoSync] too: somebody may open that directory again.
func (g *Graph[N, W]) logDurable(lsn int64) error {
	if g.InMemory() {
		return g.c.WAL.Poisoned()
	}
	return g.c.WAL.SyncGroup(lsn)
}

// Stages of [Tx.CommitTS], for settling a panic raised inside it (D653).
const (
	commitChecking   = iota // before the commit timestamp: nothing logged
	commitLogging           // timestamp allocated, COMMIT record being logged
	commitSyncing           // COMMIT record logged, group commit running
	commitDurable           // COMMIT record durable, not yet published
	commitPublishing        // publication under way
	commitPublished         // published, or settled by an error return
)

// abandonUndurable finishes the commit timestamp ts unpublished and releases
// the reserved count deltas: the commit's COMMIT record was logged but its
// durability failed or is unknown, so the commit is neither published nor
// rolled back and the caller fail-stops the store.
func (t *Tx[N, W]) abandonUndurable(ts uint64) {
	t.g.c.Clock.AbandonCommit(t.info, ts)
	t.g.c.Counts.Abandon(t.deltas)
	t.prepared = false
}

// publishCommit publishes the durable commit of transaction txid at ts
// (format §15.4): COMMITTED in the commit-status table, the count deltas in
// the count store, the clock's frontier; then it releases the undo stream,
// the waiters it blocked and the writer. A failure fail-stops the store. The
// indexes and constraints the transaction drops leave the registries first
// ([Tx.unapplyDrops]).
func (t *Tx[N, W]) publishCommit(txid, ts uint64) error {
	g := t.g
	t.enterCreated()
	t.unapplyDrops()
	if err := g.c.Status.Commit(txid, ts); err != nil {
		g.c.Clock.AbandonCommit(t.info, ts) // else every later commit would wait for ever (rmp #4148)
		return g.failStop(fmt.Errorf("publish commit: %w", err))
	}
	g.c.Counts.Apply(t.utx.Stream(), ts, t.deltas)
	t.prepared = false
	raise(&g.committed, ts) // before the publication ([Tx.endEmpty])
	g.c.Clock.PublishCommit(t.info, ts)
	t.utx.Release()
	t.utx = nil
	rerr := g.c.Status.Release(txid)
	t.leaveWaits(txid)
	g.counters.Commit(txid)
	g.counters.EndWriter(txid)
	if rerr != nil {
		return g.failStop(fmt.Errorf("release stream: %w", rerr))
	}
	return nil
}

// settlePanickedCommit settles a commit that a panic interrupted at stage
// (D653), as the error return at that step would: the caller re-raises the
// panic. Before the timestamp, the transaction rolls back. While the COMMIT
// record is being logged, or while the group commit runs and the record is not
// yet durable, its fate is unknown — it may become durable with a later round
// — so the commit is neither published nor rolled back and the store
// fail-stops, as on a failed group commit. A durable record (the panic struck
// after the fsync, as a metrics backend called by the group commit's leader
// can) is published exactly as on success, with its schema changes. A panic
// inside the publication itself breaks an internal invariant: the store
// fail-stops.
func (t *Tx[N, W]) settlePanickedCommit(ctx context.Context, stage int, ts uint64, lsn int64) {
	g := t.g
	ctx = context.WithoutCancel(ctx)
	if stage == commitSyncing && lsn <= g.c.WAL.DurablePos() {
		stage = commitDurable
	}
	switch stage {
	case commitChecking:
		_ = t.rollback(ctx) // the panic is re-raised; a fatal rollback error fail-stopped the store
	case commitLogging, commitSyncing:
		t.fate = ErrCommitUnknown
		t.abandonUndurable(ts)
		_ = g.failStop(errors.New("paged: panic while the COMMIT record's durability was unknown")) // recorded as the store's fail-stop cause
	case commitDurable:
		t.fate = ErrCommitted
		if err := t.publishCommit(t.txid.Load(), ts); err == nil {
			_ = t.applySchema(ctx, ts) // the panic is re-raised; the commit stands as on an applySchema error
		}
	case commitPublishing:
		t.fate = ErrCommitted
		// The timestamp must end, or every later commit would wait for ever (rmp #4148). It
		// changes nothing when the panic came behind the publication.
		g.c.Clock.AbandonCommit(t.info, ts)
		_ = g.failStop(errors.New("paged: panic while publishing a durable commit")) // recorded as the store's fail-stop cause
	}
}

// InsertUnique inserts (v, id) into the backing index of UNIQUE constraint k
// as a write of this transaction: index.Constraints.InsertUnique with the
// transaction's index writer and claimant, which only the transaction holds
// (task 3441). It makes the transaction a writer first, because the insert
// is stamped with its txid. The caller writes the entity's record before it
// (the write-before-index protocol). A null v is not constrained. A
// duplicate committed or written by this transaction is an
// index.ConstraintError (ReasonDuplicate); one held by a transaction still in
// flight is a *mvcc.Conflict, which [Graph.Update] waits out and re-runs.
//
// A refused insert leaves the record the caller wrote before it without its
// entry, so the transaction can no longer commit ([ErrWriteFailed]), whether or
// not the insert logged anything.
func (t *Tx[N, W]) InsertUnique(ctx context.Context, k *index.Constraint, v value.PropertyValue, id uint64) (err error) {
	defer t.endWrite(&err)
	defer func() {
		if err != nil && !t.done.Load() {
			t.failWrite(err)
		}
	}()
	if err := t.ensureWriter(ctx); err != nil {
		return err
	}
	return t.withKeys(ctx, t.g.c.Constraints.InsertUnique(ctx, k, &t.iw, &t.claimant, v, id))
}

// Rollback aborts the transaction (format §15.5): its writes are undone by
// the undo rollback pool — the commit-status entry goes ABORTING, every undo
// record becomes a CLR, END closes it, the entry becomes ABORTED — and the
// waiters it blocked are released. When ctx ends first the rest of the
// rollback is finished by the background pool and Rollback returns ctx's
// error; the transaction stays invisible throughout. The transaction ends
// whatever Rollback returns. Once it has ended, by Commit too, Rollback returns
// [ErrTxDone] and does nothing.
func (t *Tx[N, W]) Rollback(ctx context.Context) error {
	if t.done.Load() {
		return ErrTxDone
	}
	defer t.finish()
	return t.rollback(ctx)
}

// rollback is the body of [Tx.Rollback], also run by a failed Commit.
func (t *Tx[N, W]) rollback(ctx context.Context) error {
	g := t.g
	if t.prepared {
		g.c.Counts.Abandon(t.deltas)
		t.prepared = false
	}
	if d := t.claimant.Doomed(); d != nil {
		g.counters.Conflict(mvcc.ConflictStoreIndex(d.Store))
	}
	if t.utx == nil {
		if t.began { // refused, or given up, before it changed anything
			t.began = false
			g.counters.Abort(uint64(t.slot)) //nolint:gosec // G115: a slot number, which only chooses a stripe
		}
		return nil
	}
	txid := t.txid.Load()
	utx := t.utx
	t.utx, t.began = nil, false
	// Deferred, so a panic raised inside the undo rollback (its steps call
	// the store's metrics backend) still releases the waiters and the
	// writer; the undo pool finishes that rollback (sprint 382 D653).
	defer func() {
		t.leaveRefused(txid)
		g.counters.Abort(txid)
		g.counters.EndWriter(txid)
	}()
	err := g.c.Rollback.Rollback(ctx, utx)
	if errors.Is(err, undo.ErrTxState) {
		// The undo side was not rolled back (an applied, unlogged record:
		// the store has failed). Release it; the store refuses further work.
		utx.Release()
		return g.failStop(err)
	}
	return g.stopIfFatal(err)
}

// stopIfFatal fail-stops the store ([Graph.failStop]) when err reports a
// store-level failure — a poisoned WAL (wal.ErrDurabilityFailed), a stopped
// page cache (pagefile.ErrStoreUnavailable) or a failed undo store
// (undo.ErrFailed) — and returns the error every later operation is refused
// with, which wraps pagefile.ErrStoreUnavailable. Any other error (nil, a
// context end, a conflict, a transient exhaustion, a full data device) is
// returned unchanged: it does not stop the store. The error of a layer that
// Close shut down is made to match [ErrClosed], and so is a want of undo streams
// or undo space once Close began. Every exported write
// operation of a [Tx] ends in it ([Tx.endWrite], D606), so the
// first store-level failure a write meets stops the store at that operation.
func (g *Graph[N, W]) stopIfFatal(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, wal.ErrDurabilityFailed) || errors.Is(err, pagefile.ErrStoreUnavailable) || errors.Is(err, undo.ErrFailed) {
		// The cause of the stop is that of every later refusal too, and tells no fate. This error
		// keeps the one it had (rmp #4159).
		return commitfate.Keep(err, storeerr.Map(g.failStop(commitfate.Without(err))))
	}
	if (errors.Is(err, mvcc.ErrNoUndoStream) || errors.Is(err, undo.ErrUndoSpace)) && g.c.Closing() && !errors.Is(err, ErrClosed) {
		// Rollback and purge have stopped, so what the write waited for comes back
		// no more.
		return fmt.Errorf("%w: %w", ErrClosed, err)
	}
	return storeerr.Map(err)
}

// finish releases the snapshot, hands an unused inherited wait queue on —
// or moves it into keepQ, whose owner hands it on or enters its next attempt
// with it — returns the admission slot and returns the working memory to the
// pool. The Tx keeps what its methods answer after the end.
func (t *Tx[N, W]) finish() {
	t.doom = t.claimant.Doomed()
	t.done.Store(true) // before the horizon lets go of what the snapshots read
	if t.keepQ != nil {
		*t.keepQ = t.keepQ.Concat(t.inherited)
		t.keepQ = nil
	} else {
		t.g.c.Waits.HandOff(t.inherited)
	}
	t.inherited = mvcc.WaitQueue{}
	t.g.unpin(t.slot)
	if t.admitted {
		t.admitted = false
		t.g.admit.release()
	}
	t.scratch.trim()
	if cap(t.lastKey) > maxRetainedScratch {
		t.lastKey = nil
	}
	t.written.release()
	t.deltas.Reset()
	if t.deltasLent.Load() {
		t.deltasLent.Store(false)
		t.deltas = new(count.TxDeltas) // the caller may still read the old ones
	}
	t.denseSeen.Reset()
	t.spill = txSpill[N, W]{}
	t.ukw = record.UserKeyWrite{} // it names the transaction
	w := t.txWork
	t.txWork = nil
	t.g.txPool.Put(w)
}

// CreatedNodes appends the ids of the nodes the transaction created to dst; an ended
// transaction appends nothing.
func (t *Tx[N, W]) CreatedNodes(dst []uint64) []uint64 {
	if t.done.Load() {
		return dst
	}
	return append(dst, t.createdIDs...)
}
