package mvcc

// commitstatus_test.go — the commit-status table, the stamp → timestamp
// mapping and the write claim of the paged engine (sprint 382 task 3474,
// proving tasks 3413 "Implement commit-status table", 3425 "Implement record
// visibility" and 3426 "Implement write claims and waits").

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newStatus returns a table of n streams with short acquisition bounds.
func newStatus(t *testing.T, n int) *CommitStatus {
	t.Helper()
	cs, err := NewCommitStatus(CommitStatusConfig{Streams: n, AcquireWait: 5 * time.Millisecond, CommitSlotWait: time.Millisecond})
	if err != nil {
		t.Fatalf("NewCommitStatus: %v", err)
	}
	t.Cleanup(cs.Close)
	return cs
}

// begin mints a txid with flags and fails the test on error.
func begin(t *testing.T, cs *CommitStatus, flags uint64) uint64 {
	t.Helper()
	txid, info, err := cs.Begin(context.Background(), flags)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if info == nil || info.TS() != txid {
		t.Fatalf("Begin returned record %v for txid %#x", info, txid)
	}
	return txid
}

// commit publishes txid at ts and releases its stream.
func commit(t *testing.T, cs *CommitStatus, txid, ts uint64) {
	t.Helper()
	if err := cs.Commit(txid, ts); err != nil {
		t.Fatalf("Commit(%#x, %d): %v", txid, ts, err)
	}
	if err := cs.Release(txid); err != nil {
		t.Fatalf("Release(%#x): %v", txid, err)
	}
}

func wantStatus(t *testing.T, cs *CommitStatus, stamp uint64, st TxStatus, ts uint64) {
	t.Helper()
	gst, gts := cs.Resolve(stamp)
	if gst != st || gts != ts {
		t.Fatalf("Resolve(%#x) = %v/%d, want %v/%d", stamp, gst, gts, st, ts)
	}
}

// TestCommitStatus_Lifecycle walks both legal paths of an entry — ACTIVE →
// COMMITTED → forgotten, and ACTIVE → ABORTING → ABORTED → forgotten — and
// every illegal transition out of each state.
func TestCommitStatus_Lifecycle(t *testing.T) {
	t.Parallel()
	t.Run("commit", func(t *testing.T) {
		t.Parallel()
		cs := newStatus(t, 4)
		tx := begin(t, cs, 0)
		wantStatus(t, cs, tx, StatusActive, 0)
		if err := cs.Release(tx); !errors.Is(err, ErrUnknownTxID) {
			t.Fatalf("Release of an ACTIVE entry = %v, want ErrUnknownTxID", err)
		}
		if err := cs.Forget(tx); !errors.Is(err, ErrUnknownTxID) {
			t.Fatalf("Forget of an ACTIVE entry = %v, want ErrUnknownTxID", err)
		}
		if err := cs.Commit(tx, 0); !errors.Is(err, ErrCommitStatusConfig) {
			t.Fatalf("Commit at ts 0 = %v, want ErrCommitStatusConfig", err)
		}
		if err := cs.Commit(tx, 7); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		wantStatus(t, cs, tx, StatusCommitted, 7)
		if err := cs.Forget(tx); !errors.Is(err, ErrUnknownTxID) {
			t.Fatalf("Forget before Release = %v, want ErrUnknownTxID (stream still held)", err)
		}
		if err := cs.MarkAborting(tx); !errors.Is(err, ErrUnknownTxID) {
			t.Fatalf("MarkAborting of a COMMITTED entry = %v, want ErrUnknownTxID", err)
		}
		if err := cs.Abort(tx, 9); !errors.Is(err, ErrUnknownTxID) {
			t.Fatalf("Abort of a COMMITTED entry = %v, want ErrUnknownTxID", err)
		}
		if err := cs.Release(tx); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if got, ok := cs.TxIDOf(7); !ok || !SameTx(got, tx) {
			t.Fatalf("TxIDOf(7) = %#x/%v, want %#x", got, ok, tx)
		}
		if err := cs.Forget(tx); err != nil {
			t.Fatalf("Forget: %v", err)
		}
		wantStatus(t, cs, tx, StatusAbsent, FrozenTS)
		if _, ok := cs.TxIDOf(7); ok {
			t.Fatal("TxIDOf(7) still answers after Forget")
		}
		if err := cs.Forget(tx); !errors.Is(err, ErrUnknownTxID) {
			t.Fatalf("second Forget = %v, want ErrUnknownTxID", err)
		}
	})
	t.Run("abort", func(t *testing.T) {
		t.Parallel()
		cs := newStatus(t, 4)
		tx := begin(t, cs, BoundedTxBit)
		if err := cs.MarkAborting(tx); err != nil {
			t.Fatalf("MarkAborting: %v", err)
		}
		wantStatus(t, cs, tx, StatusAborting, 0)
		if err := cs.MarkAborting(tx); !errors.Is(err, ErrUnknownTxID) {
			t.Fatalf("second MarkAborting = %v, want ErrUnknownTxID", err)
		}
		if err := cs.Commit(tx, 3); !errors.Is(err, ErrUnknownTxID) {
			t.Fatalf("Commit of an ABORTING entry = %v, want ErrUnknownTxID", err)
		}
		if err := cs.Abort(tx, 11); err != nil {
			t.Fatalf("Abort: %v", err)
		}
		wantStatus(t, cs, tx, StatusAborted, 11)
		if cs.Stats().StreamsHeld != 0 {
			t.Fatalf("Abort left %d streams held", cs.Stats().StreamsHeld)
		}
		if err := cs.Forget(tx); err != nil {
			t.Fatalf("Forget: %v", err)
		}
		wantStatus(t, cs, tx, StatusAbsent, FrozenTS)
	})
}

// TestCommitStatus_ResolutionRule pins the resolution of stamps without an
// entry (format §15.7): a minted, forgotten txid is committed and visible to
// every snapshot; a txid never minted — sequence 0, a sequence at or above its
// stream's next, a stream outside the table never raised — is invalid. Flag
// bits never change the entry a stamp resolves to.
func TestCommitStatus_ResolutionRule(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 2)
	tx := begin(t, cs, 0)
	cases := []struct {
		name  string
		stamp uint64
		st    TxStatus
		ts    uint64
	}{
		{"commit timestamp", 42, StatusCommitted, 42},
		{"frozen", FrozenTS, StatusCommitted, FrozenTS},
		{"AbortedTS", AbortedTS, StatusAborted, 0},
		{"own entry", tx, StatusActive, 0},
		{"own entry with flag bits", tx | ImplicitTxBit | BoundedTxBit, StatusActive, 0},
		{"sequence 0", MakeTxID(0, 0, 0), StatusInvalid, 0},
		{"sequence not yet minted", MakeTxID(TxIDStream(tx), TxIDSeq(tx)+1, 0), StatusInvalid, 0},
		{"stream outside the table", MakeTxID(7, 1, 0), StatusInvalid, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { wantStatus(t, cs, c.stamp, c.st, c.ts) })
	}
	if err := cs.RatchetTxIDTo(MakeTxID(7, 5, 0)); err != nil {
		t.Fatalf("RatchetTxIDTo: %v", err)
	}
	wantStatus(t, cs, MakeTxID(7, 5, 0), StatusAbsent, FrozenTS)
	wantStatus(t, cs, MakeTxID(7, 6, 0), StatusInvalid, 0)
}

// TestStampTS_VisibilityAndConflictTable is the (snapshot, txid, cid) table
// of the record-visibility rule: Sees and StampConflicts for every state a
// stamp can be in, against one reader. Own versions are visible iff their
// cid is below the reader's captured cid, and never conflict; every other
// stamp is mapped into the timestamp space of Visible and Conflicts.
func TestStampTS_VisibilityAndConflictTable(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 8)
	own := begin(t, cs, 0)
	active := begin(t, cs, 0)
	aborting := begin(t, cs, ImplicitTxBit)
	if err := cs.MarkAborting(aborting); err != nil {
		t.Fatal(err)
	}
	aborted := begin(t, cs, 0)
	if err := cs.Abort(aborted, 4); err != nil {
		t.Fatal(err)
	}
	early := begin(t, cs, 0)
	commit(t, cs, early, 5)
	late := begin(t, cs, 0)
	commit(t, cs, late, 11)
	forgotten := begin(t, cs, 0)
	commit(t, cs, forgotten, 3)
	if err := cs.Forget(forgotten); err != nil {
		t.Fatal(err)
	}
	invalid := MakeTxID(TxIDStream(own), TxIDSeq(own)+100, 0)

	snap := Snapshot{StartTS: 10, TxID: own, CID: 3}
	cases := []struct {
		name     string
		stamp    uint64
		cid      uint32
		snap     Snapshot
		visible  bool
		conflict bool
	}{
		{"committed before start", 5, 0, snap, true, false},
		{"committed at start", 10, 0, snap, true, false},
		{"committed after start", 11, 0, snap, false, true},
		{"frozen", FrozenTS, 0, snap, true, false},
		{"txid committed before start", early, 0, snap, true, false},
		{"txid committed after start", late, 0, snap, false, true},
		{"txid forgotten", forgotten, 0, snap, true, false},
		{"other active", active, 0, snap, false, true},
		{"other aborting", aborting, 0, snap, false, true},
		{"other aborted", aborted, 0, snap, false, true},
		{"own below captured cid", own, 2, snap, true, false},
		{"own at captured cid", own, 3, snap, false, false},
		{"own above captured cid", own, 9, snap, false, false},
		{"own with flag bits", own | BoundedTxBit, 1, snap, true, false},
		{"own under AllOwnWrites", own, 1 << 30, Snapshot{StartTS: 10, TxID: own, CID: AllOwnWrites}, true, false},
		{"txid of a reader that never wrote", own, 1, Snapshot{StartTS: 10}, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vis, err := cs.Sees(c.snap, c.stamp, c.cid)
			if err != nil {
				t.Fatalf("Sees: %v", err)
			}
			if vis != c.visible {
				t.Errorf("Sees = %v, want %v", vis, c.visible)
			}
			con, err := cs.StampConflicts(c.snap, c.stamp)
			if err != nil {
				t.Fatalf("StampConflicts: %v", err)
			}
			if con != c.conflict {
				t.Errorf("StampConflicts = %v, want %v", con, c.conflict)
			}
		})
	}
	t.Run("never minted", func(t *testing.T) {
		if _, err := cs.Sees(snap, invalid, 0); !errors.Is(err, ErrInvalidStamp) {
			t.Fatalf("Sees(invalid) = %v, want ErrInvalidStamp", err)
		}
		if _, err := cs.StampConflicts(snap, invalid); !errors.Is(err, ErrInvalidStamp) {
			t.Fatalf("StampConflicts(invalid) = %v, want ErrInvalidStamp", err)
		}
	})
}

// TestClaimant_FirstUpdaterWinsAndDoom: a write over another transaction's
// in-flight or later-committed version is refused with a *Conflict naming
// that writer, the refusal dooms the transaction, and every later check —
// even over a version it could otherwise write — returns that first
// conflict. Own versions and versions committed at or before the snapshot
// are writable. A corrupt stamp is an error that does not doom.
func TestClaimant_FirstUpdaterWinsAndDoom(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 4)
	holder := begin(t, cs, ImplicitTxBit)
	later := begin(t, cs, 0)
	commit(t, cs, later, 20)
	var c Claimant
	c.Reset(cs, 10)
	own := begin(t, cs, 0)
	c.Bind(own)

	for _, ok := range []uint64{5, 10, FrozenTS, own} {
		if err := c.Check(StoreNodeLabels, ok); err != nil {
			t.Fatalf("Check(%#x) = %v, want nil", ok, err)
		}
	}
	if err := c.Check(StoreNodeLabels, MakeTxID(TxIDStream(own), TxIDSeq(own)+50, 0)); !errors.Is(err, ErrInvalidStamp) {
		t.Fatalf("Check(corrupt) = %v, want ErrInvalidStamp", err)
	}
	if c.Doomed() != nil {
		t.Fatal("a corrupt stamp doomed the transaction")
	}

	err := c.Check(StoreNodeProperties, holder)
	var first *Conflict
	if !errors.As(err, &first) || !errors.Is(err, ErrSerializationConflict) {
		t.Fatalf("Check(in-flight holder) = %v, want *Conflict", err)
	}
	if first.HeadTS != holder || first.Store != StoreNodeProperties || first.TxID != own || first.StartTS != 10 {
		t.Fatalf("conflict = %+v, want head %#x store %q tx %#x start 10", first, holder, StoreNodeProperties, own)
	}
	if !first.ConcurrentWriter() || !cs.MayWait(first.HeadTS) {
		t.Fatalf("conflict on an implicit in-flight writer: ConcurrentWriter %v MayWait %v, want true/true",
			first.ConcurrentWriter(), cs.MayWait(first.HeadTS))
	}
	// Doomed: a writable version and a different conflict both return the
	// first conflict.
	for _, stamp := range []uint64{5, later} {
		var got *Conflict
		if err := c.Check(StoreAdjacency, stamp); !errors.As(err, &got) || got != first {
			t.Fatalf("doomed Check(%#x) = %v, want the first conflict %v", stamp, err, first)
		}
	}
	if got := c.Doomed(); got != first || !errors.Is(c.Err(), first) {
		t.Fatal("Err/Doomed do not return the first conflict")
	}

	// A version committed after the snapshot is a serialization failure no
	// wait can cure.
	var c2 Claimant
	c2.Reset(cs, 10)
	err = c2.Check(StoreNodeLabels, later)
	var lc *Conflict
	if !errors.As(err, &lc) || lc.HeadTS != 20 || cs.MayWait(lc.HeadTS) {
		t.Fatalf("Check(committed after snapshot) = %v (MayWait %v), want conflict at 20 that may not wait", err, lc != nil && cs.MayWait(lc.HeadTS))
	}
}

// TestClaimant_ConcurrentDoomKeepsTheFirst: goroutines of one transaction
// that trip over different holders at once all receive the same conflict.
func TestClaimant_ConcurrentDoomKeepsTheFirst(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 16)
	var c Claimant
	c.Reset(cs, 1)
	c.Bind(begin(t, cs, 0))
	holders := make([]uint64, 8)
	for i := range holders {
		holders[i] = begin(t, cs, 0)
	}
	errs := make([]error, len(holders))
	var wg sync.WaitGroup
	for i, h := range holders {
		wg.Go(func() { errs[i] = c.Check(StoreNodeExistence, h) })
	}
	wg.Wait()
	d := c.Doomed()
	if d == nil {
		t.Fatal("not doomed")
	}
	for i, err := range errs {
		var got *Conflict
		if !errors.As(err, &got) || got != d {
			t.Fatalf("goroutine %d got %v, want the doom %v", i, err, d)
		}
	}
}

// TestCommitStatus_MayWait: only blockers that run no caller code before
// they end may be waited out.
func TestCommitStatus_MayWait(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 8)
	explicit := begin(t, cs, 0)
	implicit := begin(t, cs, ImplicitTxBit)
	bounded := begin(t, cs, BoundedTxBit)
	aborting := begin(t, cs, 0)
	if err := cs.MarkAborting(aborting); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		head uint64
		want bool
	}{
		{"explicit in flight", explicit, false},
		{"implicit in flight", implicit, true},
		{"bounded in flight", bounded, true},
		{"explicit rolling back", aborting, true},
		{"withdrawn version", AbortedTS, true},
		{"committed after snapshot", 99, false},
	}
	for _, c := range cases {
		if got := cs.MayWait(c.head); got != c.want {
			t.Errorf("%s: MayWait = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestCommitStatus_PublicationOrder is the atomic-visibility argument moved
// to the table (gap analysis §2.3): the commit path stores COMMITTED in the
// table before it moves the frontier, so a reader whose snapshot includes the
// commit timestamp always sees the transaction, and a reader that sees it
// never does so before the owner published it. Every stamp of the
// transaction resolves through one entry, so a reader resolving several of
// them sees all or none. Run with -race; the workload is the smallest that
// fails on a reordering (publish the frontier, then the table).
func TestCommitStatus_PublicationOrder(t *testing.T) {
	t.Parallel()
	const rounds, readers, stamps = 300, 4, 4
	cs := newStatus(t, 2)
	var clock Clock
	for r := 0; r < rounds; r++ {
		txid, info, err := cs.Begin(context.Background(), BoundedTxBit)
		if err != nil {
			t.Fatal(err)
		}
		var published atomic.Bool
		var cts atomic.Uint64
		var stop atomic.Bool
		var bad atomic.Value
		var wg sync.WaitGroup
		for range readers {
			wg.Go(func() {
				for !stop.Load() {
					start := clock.ReadTS()
					seen := 0
					for range stamps {
						vis, err := cs.Sees(Snapshot{StartTS: start}, txid, 1)
						if err != nil {
							bad.Store(err.Error())
							return
						}
						if vis {
							seen++
						}
					}
					if seen != 0 && seen != stamps {
						bad.Store("a reader saw part of the transaction")
						return
					}
					if seen == stamps && !published.Load() {
						bad.Store("a reader saw the transaction before its owner published it")
						return
					}
					if c := cts.Load(); seen == 0 && c != 0 && start >= c {
						// The frontier had reached the commit timestamp when
						// this snapshot was taken: the table must say COMMITTED.
						bad.Store("a snapshot at or above the commit timestamp missed the transaction")
						return
					}
				}
			})
		}
		ts := clock.AllocateFor(info, true)
		cts.Store(ts)
		published.Store(true)
		if err := cs.Commit(txid, ts); err != nil {
			t.Fatal(err)
		}
		clock.PublishCommit(info, ts)
		if err := cs.Release(txid); err != nil {
			t.Fatal(err)
		}
		// Let readers observe the published state for a moment.
		for i := 0; i < 50; i++ {
			if vis, _ := cs.Sees(Snapshot{StartTS: clock.ReadTS()}, txid, 1); !vis {
				t.Fatalf("round %d: snapshot at the published frontier does not see the commit", r)
			}
		}
		stop.Store(true)
		wg.Wait()
		if v := bad.Load(); v != nil {
			t.Fatalf("round %d: %s", r, v)
		}
		if err := cs.Forget(txid); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCommitStatus_BackPressure: a stream whose next ring slot still holds
// an unforgotten entry is not handed out (ErrNoUndoStream within the bound),
// Begin honours ctx, and forgetting the oldest entry frees the slot.
func TestCommitStatus_BackPressure(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 1)
	txs := make([]uint64, CommitRingSlots)
	for i := range txs {
		txs[i] = begin(t, cs, 0)
		commit(t, cs, txs[i], uint64(i+1))
	}
	if _, _, err := cs.Begin(context.Background(), 0); !errors.Is(err, ErrNoUndoStream) {
		t.Fatalf("Begin over a full ring = %v, want ErrNoUndoStream", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := cs.Begin(ctx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("Begin with a cancelled ctx = %v, want context.Canceled", err)
	}
	if err := cs.Forget(txs[0]); err != nil {
		t.Fatal(err)
	}
	next := begin(t, cs, 0)
	if TxIDSeq(next) != CommitRingSlots+1 {
		t.Fatalf("next txid sequence %d, want %d", TxIDSeq(next), CommitRingSlots+1)
	}
	if st := cs.Stats(); st.AcquireFailures != 2 || st.StreamsHeld != 1 {
		t.Fatalf("stats %+v, want 2 acquisition failures and 1 stream held", st)
	}
	if _, _, err := cs.Begin(context.Background(), 0); !errors.Is(err, ErrNoUndoStream) {
		t.Fatalf("Begin with every stream held = %v, want ErrNoUndoStream", err)
	}
}

// TestCommitStatus_RestartFloorAndLosers: after RestoreFloor the clock and
// every stream resume above their pre-restart values (I5), previous
// incarnation stamps resolve as committed-and-frozen, a recovery loser is
// ABORTING (waitable, its stream held) until its rollback ends, and the
// high-water reports what was minted.
func TestCommitStatus_RestartFloorAndLosers(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 2)
	var clock Clock
	hw := []uint64{40, 7}
	if err := cs.RestoreFloor(&clock, 100, hw); err != nil {
		t.Fatal(err)
	}
	if clock.ReadTS() != 100 || clock.Allocated() != 100 {
		t.Fatalf("clock ReadTS/Allocated = %d/%d, want 100/100", clock.ReadTS(), clock.Allocated())
	}
	old := MakeTxID(0, 40, 0)
	wantStatus(t, cs, old, StatusAbsent, FrozenTS)
	loser := MakeTxID(1, 9, BoundedTxBit)
	if err := cs.RegisterLoser(loser); err != nil {
		t.Fatal(err)
	}
	if err := cs.RegisterLoser(MakeTxID(1, 10, 0)); !errors.Is(err, ErrCommitStatusCorrupt) {
		t.Fatalf("second loser on a held stream = %v, want ErrCommitStatusCorrupt", err)
	}
	wantStatus(t, cs, loser, StatusAborting, 0)
	if !cs.MayWait(loser &^ BoundedTxBit) {
		t.Fatal("a recovery loser may not be waited out")
	}
	tx := begin(t, cs, 0) // stream 1 is held by the loser
	if TxIDStream(tx) != 0 || TxIDSeq(tx) != 41 {
		t.Fatalf("first txid after restart = stream %d seq %d, want stream 0 seq 41", TxIDStream(tx), TxIDSeq(tx))
	}
	if err := cs.Abort(loser, clock.ReadTS()); err != nil {
		t.Fatal(err)
	}
	got := cs.HighWater(nil)
	if got[0] != 41 || got[1] != 9 || got[2] != 0 {
		t.Fatalf("HighWater[0:3] = %v, want [41 9 0]", got[:3])
	}
	if err := cs.RestoreFloor(&clock, 50, []uint64{3}); err != nil {
		t.Fatal(err)
	}
	if clock.ReadTS() != 100 || cs.HighWater(nil)[0] != 41 {
		t.Fatal("RestoreFloor lowered a floor")
	}
}
