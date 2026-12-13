package pagedcommit_test

// mvcc_records_test.go — MVCC over records on the paged engine, end to end
// (sprint 382 task 3474): first-updater-wins and doom on stamped records
// (3426), FIFO hand-off of waiters (3426), abort through undo with one CLR per
// undo record (3427), commit publication after the WAL fsync (3445), purge
// only past the horizon (3428), id reuse with an epoch change (3436), deferred
// reuse of freed pages (3436), and concurrent DDL with data writes (coordinator
// note 4547 on 3474: schema writes latch the undo tail before the SCHEMA leaf).
// Store directories live in t.TempDir, which the test run places on the RAM
// drive (TMPDIR).

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

type pTx = paged.Tx[string, int64]

func iv(v int64) lpg.PropertyValue { return lpg.Int64Value(v) }

// update runs fn in a bounded write transaction and fails the test on error.
func update(t *testing.T, g *pGraph, fn func(tx *pTx) error) uint64 {
	t.Helper()
	ts, err := g.UpdateTS(t.Context(), fn)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	return ts
}

// begin starts an explicit transaction that the test ends; a failed test
// rolls it back so the store's Close does not wait for it.
func begin(t *testing.T, g *pGraph) *pTx {
	t.Helper()
	tx, err := g.Begin(t.Context())
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // no-op error once ended
	return tx
}

// propAt returns property key of node id at snap.
func propAt(t *testing.T, g *pGraph, snap mvcc.Snapshot, id uint64, key string) (lpg.PropertyValue, bool) {
	t.Helper()
	ctx := t.Context()
	kid, ok, err := g.Tokens().Lookup(ctx, record.TokenPropKey, key)
	if err != nil || !ok {
		t.Fatalf("token %q: %v (found %v)", key, err, ok)
	}
	pc := g.Kernel().PropertyCursor()
	defer pc.Close()
	if ok, err := pc.InitNode(ctx, snap, id); err != nil || !ok {
		t.Fatalf("node %d at %+v: exists %v, %v", id, snap, ok, err)
	}
	found, err := pc.Find(kid)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if !found {
		return lpg.PropertyValue{}, false
	}
	v, err := pc.Value()
	if err != nil {
		t.Fatalf("Value: %v", err)
	}
	return v, true
}

// readInt is intAt for goroutines other than the test's: it returns errors.
func readInt(ctx context.Context, g *pGraph, snap mvcc.Snapshot, id uint64, key string) (int64, error) {
	kid, ok, err := g.Tokens().Lookup(ctx, record.TokenPropKey, key)
	if err != nil || !ok {
		return 0, fmt.Errorf("token %q (found %v): %w", key, ok, err)
	}
	pc := g.Kernel().PropertyCursor()
	defer pc.Close()
	if ok, err := pc.InitNode(ctx, snap, id); err != nil || !ok {
		return 0, fmt.Errorf("node %d (exists %v): %w", id, ok, err)
	}
	if found, err := pc.Find(kid); err != nil || !found {
		return 0, fmt.Errorf("node %d property %s (found %v): %w", id, key, found, err)
	}
	v, ok := pc.Int64()
	if !ok {
		return 0, fmt.Errorf("node %d property %s is not an inline int64", id, key)
	}
	return v, nil
}

func intAt(t *testing.T, g *pGraph, snap mvcc.Snapshot, id uint64, key string) int64 {
	t.Helper()
	v, ok := propAt(t, g, snap, id, key)
	n, isInt := v.Int64()
	if !ok || !isInt {
		t.Fatalf("node %d has no int64 %s at %+v", id, key, snap)
	}
	return n
}

// newest is the snapshot of a reader starting now (no own transaction).
func newest(g *pGraph) mvcc.Snapshot {
	return mvcc.Snapshot{StartTS: g.Components().Clock.ReadTS(), CID: mvcc.AllOwnWrites}
}

// eventually polls cond, nudging purge, until it holds or 10 s pass.
func eventually(t *testing.T, g *pGraph, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if err := g.Components().Purger.Err(); err != nil {
			t.Fatalf("%s: purge failed: %v", what, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not reached in 10 s (purge %+v)", what, g.Components().Purger.Stats())
		}
		g.Components().Purger.Notify()
		time.Sleep(time.Millisecond)
	}
}

// TestClaims_FirstUpdaterWinsAndDoom: on stamped records the first writer of
// a node wins; a second explicit writer is refused at once with a
// *mvcc.Conflict naming the holder (an explicit holder is never waited for),
// is doomed — every later write, even of an unclaimed node, returns that same
// conflict — and its commit fails leaving none of its writes. A relationship
// claims both endpoints when their adjacency is inline (D19), but an insert
// into a dense group does not claim the hub's record. A version committed
// after a writer's snapshot is refused with its commit timestamp.
func TestClaims_FirstUpdaterWinsAndDoom(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	g := e.g
	ctx := t.Context()
	var a, b, c, hub uint64
	update(t, g, func(tx *pTx) error {
		var err error
		for _, p := range []*uint64{&a, &b, &c, &hub} {
			if *p, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: iv(0)}}); err != nil {
				return err
			}
		}
		for range 300 { // the hub's D group is dense
			if _, err = tx.CreateRel(ctx, hub, c, "D", 1, nil); err != nil {
				return err
			}
		}
		return nil
	})

	t1, t2 := begin(t, g), begin(t, g)
	if err := t1.SetNodeProperty(ctx, a, "p", iv(1)); err != nil {
		t.Fatalf("t1 write: %v", err)
	}
	err := t2.SetNodeProperty(ctx, a, "p", iv(2))
	var conflict *mvcc.Conflict
	if !errors.As(err, &conflict) || !mvcc.SameTx(conflict.HeadTS, t1.TxID()) {
		t.Fatalf("t2 write over t1's in-flight version = %v, want *mvcc.Conflict naming %#x", err, t1.TxID())
	}
	if g.Components().Status.MayWait(conflict.HeadTS) {
		t.Fatal("an explicit in-flight holder may be waited out")
	}
	if err := t2.SetNodeProperty(ctx, b, "p", iv(2)); !errors.Is(err, mvcc.ErrSerializationConflict) || t2.Doomed() != conflict {
		t.Fatalf("doomed t2 writing an unclaimed node = %v (doom %v), want the first conflict", err, t2.Doomed())
	}
	if err := t2.Commit(ctx); !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("commit of a doomed transaction = %v, want a serialization conflict", err)
	}
	if err := t1.Commit(ctx); err != nil {
		t.Fatalf("t1 commit: %v", err)
	}
	if v := intAt(t, g, newest(g), a, "p"); v != 1 {
		t.Fatalf("a.p = %d, want t1's 1", v)
	}
	if v := intAt(t, g, newest(g), b, "p"); v != 0 {
		t.Fatalf("b.p = %d, want 0: the doomed transaction's write survived", v)
	}

	t.Run("relationship claims both inline endpoints", func(t *testing.T) {
		t3, t4 := begin(t, g), begin(t, g)
		if _, err := t3.CreateRel(ctx, a, b, "T", 1, nil); err != nil {
			t.Fatalf("t3 CreateRel: %v", err)
		}
		if err := t4.SetNodeProperty(ctx, b, "p", iv(4)); !errors.Is(err, mvcc.ErrSerializationConflict) {
			t.Fatalf("write of the target of an in-flight relationship = %v, want a conflict (D19)", err)
		}
		if err := t3.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := t4.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("dense insert does not claim the hub", func(t *testing.T) {
		t5, t6 := begin(t, g), begin(t, g)
		if _, err := t5.CreateRel(ctx, hub, b, "D", 1, nil); err != nil {
			t.Fatalf("t5 dense insert: %v", err)
		}
		if err := t6.SetNodeProperty(ctx, hub, "p", iv(6)); err != nil {
			t.Fatalf("hub write while a dense insert is in flight: %v", err)
		}
		if err := t5.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err := t6.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("committed after the snapshot", func(t *testing.T) {
		t7 := begin(t, g)
		ts := update(t, g, func(tx *pTx) error { return tx.SetNodeProperty(ctx, c, "p", iv(7)) })
		err := t7.SetNodeProperty(ctx, c, "p", iv(8))
		var cf *mvcc.Conflict
		if !errors.As(err, &cf) || cf.HeadTS != ts || g.Components().Status.MayWait(cf.HeadTS) {
			t.Fatalf("write over a version committed at %d after the snapshot = %v, want a conflict at %d that may not wait", ts, err, ts)
		}
		if err := t7.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

// TestUpdate_FIFOHandOff: bounded writers refused by an in-flight bounded
// holder park on it and run again one at a time in arrival order, none
// refused: the node's value records the order of their commits.
func TestUpdate_FIFOHandOff(t *testing.T) {
	t.Parallel()
	o := openDurable(t, filepath.Join(t.TempDir(), "db"), true)
	g := o.Paged()
	ctx := t.Context()
	var a uint64
	update(t, g, func(tx *pTx) error {
		var err error
		a, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: iv(0)}})
		return err
	})
	held, release := make(chan struct{}), make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		first := true
		holderDone <- g.Update(ctx, func(tx *pTx) error {
			if err := tx.SetNodeProperty(ctx, a, "p", iv(9)); err != nil {
				return err
			}
			if first {
				first = false
				close(held)
				<-release
			}
			return nil
		})
	}()
	<-held
	const waiters = 3
	var runs [waiters + 1]atomic.Int32
	done := make(chan error, waiters)
	for i := 1; i <= waiters; i++ {
		go func() {
			done <- g.Update(ctx, func(tx *pTx) error {
				runs[i].Add(1)
				v, err := readInt(ctx, g, tx.Snapshot(), a, "p")
				if err != nil {
					return err
				}
				return tx.SetNodeProperty(ctx, a, "p", iv(v*10+int64(i)))
			})
		}()
		// Arrival order: the next waiter starts once this one is parked.
		deadline := time.Now().Add(5 * time.Second)
		for runs[i].Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(100 * time.Microsecond)
		}
		time.Sleep(30 * time.Millisecond)
	}
	close(release)
	if err := <-holderDone; err != nil {
		t.Fatalf("holder: %v", err)
	}
	for range waiters {
		if err := <-done; err != nil {
			t.Fatalf("waiter refused instead of waiting: %v", err)
		}
	}
	if v := intAt(t, g, newest(g), a, "p"); v != 9123 {
		t.Fatalf("a.p = %d, want 9123: the waiters committed out of arrival order", v)
	}
	for i := 1; i <= waiters; i++ {
		if n := runs[i].Load(); n != 2 {
			t.Fatalf("waiter %d ran %d times, want 2 (refused once, then woken once)", i, n)
		}
	}
}

// TestRollback_OneCLRPerUndoRecord: an aborted transaction that wrote every
// record kind — node create, label, property, inline and dense
// relationships, relationship property and weight, a relationship delete, a
// detach delete — is undone through its undo chain: the WAL holds exactly one
// CLR of the transaction per WRITE record it logged, then one END; the pool
// counts as many steps as CLRs; and the committed state is unchanged.
func TestRollback_OneCLRPerUndoRecord(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "db")
	o := openDurable(t, dir, false)
	g := o.Paged()
	ctx := t.Context()
	var a, b, hub, r1 uint64
	update(t, g, func(tx *pTx) error {
		var err error
		for i, p := range []*uint64{&a, &b, &hub} {
			if *p, _, err = tx.CreateKeyedNode(ctx, []string{"a", "b", "hub"}[i], []string{"A"}, []paged.Property{{Key: "p", Value: iv(1)}}); err != nil {
				return err
			}
		}
		if r1, err = tx.CreateRel(ctx, a, b, "T", 5, []paged.Property{{Key: "p", Value: iv(1)}}); err != nil {
			return err
		}
		for range 300 {
			if _, err = tx.CreateRel(ctx, hub, b, "D", 1, nil); err != nil {
				return err
			}
		}
		return nil
	})
	before := readState(t, g)
	stats0 := g.Components().Rollback.Stats()

	tx := begin(t, g)
	steps := []struct {
		name string
		fn   func() error
	}{
		{"create node", func() error { _, err := tx.CreateNode(ctx, []string{"B"}, nil); return err }},
		{"add label", func() error { _, err := tx.AddLabel(ctx, a, "B"); return err }},
		{"set property", func() error { return tx.SetNodeProperty(ctx, a, "p", iv(2)) }},
		{"remove property", func() error { _, err := tx.RemoveNodeProperty(ctx, b, "p"); return err }},
		{"inline relationship", func() error { _, err := tx.CreateRel(ctx, b, a, "T", 1, nil); return err }},
		{"dense relationship", func() error { _, err := tx.CreateRel(ctx, hub, a, "D", 1, nil); return err }},
		{"relationship property", func() error { return tx.SetRelProperty(ctx, r1, "p", iv(9)) }},
		{"relationship weight", func() error { return tx.SetRelWeight(ctx, r1, 7) }},
		{"relationship delete", func() error { return tx.DeleteRel(ctx, r1) }},
		{"detach delete", func() error { return tx.DetachDeleteNode(ctx, b) }},
	}
	for _, s := range steps {
		if err := s.fn(); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
	}
	txid := tx.TxID()
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if st, _ := g.Components().Status.Resolve(txid); st != mvcc.StatusAborted && st != mvcc.StatusAbsent {
		t.Fatalf("status after Rollback = %v, want aborted", st)
	}
	stats := g.Components().Rollback.Stats()
	dSteps, dCLRs := stats.Steps-stats0.Steps, stats.CLRs-stats0.CLRs
	if dSteps == 0 || dSteps != dCLRs {
		t.Fatalf("rollback pool: %d steps, %d CLRs; want one CLR per step", dSteps, dCLRs)
	}
	sameLines(t, "state after rollback", before.lines, readState(t, g).lines)
	checkCounts(t, g, before)

	if err := o.WAL().Sync(); err != nil {
		t.Fatalf("WAL sync: %v", err)
	}
	var writes, clrs, ends uint64
	for _, r := range scanWAL(t, dir) {
		if !mvcc.SameTx(r.txid, txid) {
			continue
		}
		switch r.typ {
		case wal.RecWrite:
			if ends != 0 || clrs != 0 {
				t.Fatal("a WRITE of the transaction follows its rollback")
			}
			// A coalesced rewrite (D570) appends no undo record: rollback
			// has nothing to undo for it.
			if r.undo {
				writes++
			}
		case wal.RecCLR:
			clrs++
		case wal.RecEnd:
			ends++
		}
	}
	if writes == 0 || clrs != writes || clrs != dCLRs || ends != 1 {
		t.Fatalf("WAL of %#x: %d WRITE, %d CLR, %d END (pool counted %d CLRs); want one CLR per WRITE carrying an undo record and one END",
			txid, writes, clrs, ends, dCLRs)
	}
}

// TestCommit_PublishedOnlyAfterFsync: the commit timestamp is allocated
// before the WAL fsync and published only after it. While a commit's fsync
// is held by a fixed 150 ms device latency, the clock has allocated a
// timestamp it has not published and no new reader sees the write; the
// first reader that sees it starts after the fsync returned.
func TestCommit_PublishedOnlyAfterFsync(t *testing.T) {
	t.Parallel()
	const latency = 150 * time.Millisecond
	dir := filepath.Join(t.TempDir(), "db")
	popts := pagedOptions()
	popts.SyncLatency = wal.NewSyncLatency(1, latency, latency)
	o, err := store.OpenPagedCtx(t.Context(), dir, store.Options[string, int64]{
		Codec: storeOptions().Codec, WeightCodec: storeOptions().WeightCodec,
	}, popts)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := o.CloseCtx(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	g := o.Paged()
	ctx := t.Context()
	var a uint64
	update(t, g, func(tx *pTx) error {
		var err error
		a, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: iv(0)}})
		return err
	})
	clock := g.Components().Clock
	start := time.Now()
	type res struct {
		ts  uint64
		err error
		at  time.Duration
	}
	done := make(chan res, 1)
	go func() {
		ts, err := g.UpdateTS(ctx, func(tx *pTx) error { return tx.SetNodeProperty(ctx, a, "p", iv(1)) })
		done <- res{ts, err, time.Since(start)}
	}()
	sawPending := false
	var seenAt time.Duration
	for seenAt == 0 {
		if clock.Allocated() > clock.ReadTS() {
			sawPending = true
		}
		s := newest(g)
		if intAt(t, g, s, a, "p") == 1 {
			seenAt = time.Since(start)
		}
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("commit: %v", r.err)
	}
	if !sawPending {
		t.Fatal("never observed an allocated, unpublished commit timestamp during the fsync")
	}
	if seenAt < latency {
		t.Fatalf("a reader saw the commit %v after it began, before its %v fsync could return", seenAt, latency)
	}
	if clock.ReadTS() < r.ts {
		t.Fatalf("frontier %d below the acknowledged commit %d", clock.ReadTS(), r.ts)
	}
}

// TestPurge_OnlyPastTheHorizon: purge keeps a committed transaction's undo
// and commit-status entry while a reader that began before its commit is
// registered — the reader keeps its before-image — and purges it, forgetting
// the entry, once that reader ends.
func TestPurge_OnlyPastTheHorizon(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	g := e.g
	ctx := t.Context()
	c := g.Components()
	var a uint64
	update(t, g, func(tx *pTx) error {
		var err error
		a, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: iv(1)}})
		return err
	})
	reader := begin(t, g)
	rs := reader.Snapshot()
	var txid uint64
	ts := update(t, g, func(tx *pTx) error {
		err := tx.SetNodeProperty(ctx, a, "p", iv(2))
		txid = tx.TxID()
		return err
	})
	for range 20 { // purge passes while the reader holds the horizon
		c.Purger.Notify()
		time.Sleep(time.Millisecond)
	}
	if st, got := c.Status.Resolve(txid); st != mvcc.StatusCommitted || got != ts {
		t.Fatalf("entry under an older reader = %v/%d, want committed/%d", st, got, ts)
	}
	if pt := c.Purger.PurgedThrough(); pt >= ts {
		t.Fatalf("purged through %d while a reader older than %d is registered", pt, ts)
	}
	if v := intAt(t, g, rs, a, "p"); v != 1 {
		t.Fatalf("old reader sees p=%d, want its before-image 1", v)
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, g, "purge past the commit", func() bool {
		st, _ := c.Status.Resolve(txid)
		return st == mvcc.StatusAbsent && c.Purger.PurgedThrough() >= ts
	})
	if v := intAt(t, g, newest(g), a, "p"); v != 2 {
		t.Fatalf("after purge p=%d, want 2", v)
	}
}

// TestIDReuse_EpochChangesPastHorizon: a deleted node's id is not handed out
// again while a reader that may still see the old life is registered; once
// purge has passed the delete it is, with the slot's epoch advanced
// (record.NextEpoch), so an (id, epoch) key of the old life never names the
// new one.
func TestIDReuse_EpochChangesPastHorizon(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	g := e.g
	ctx := t.Context()
	c := g.Components()
	create := func() uint64 {
		var id uint64
		update(t, g, func(tx *pTx) error {
			var err error
			id, err = tx.CreateNode(ctx, nil, nil)
			return err
		})
		return id
	}
	x := create()
	old, ok, err := c.Nodes.Epoch(ctx, x)
	if err != nil || !ok {
		t.Fatalf("Epoch(%d): %v, %v", x, ok, err)
	}
	reader := begin(t, g)
	var del uint64
	update(t, g, func(tx *pTx) error {
		err := tx.DeleteNode(ctx, x)
		del = tx.TxID()
		return err
	})
	for range 3 {
		if y := create(); y == x {
			t.Fatalf("id %d reused while a reader older than its delete is registered", x)
		}
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, g, "purge of the delete", func() bool {
		st, _ := c.Status.Resolve(del)
		return st == mvcc.StatusAbsent
	})
	var z uint64
	for range 8 {
		if z = create(); z == x {
			break
		}
	}
	if z != x {
		t.Fatalf("id %d never reused after purge passed its delete", x)
	}
	cur, ok, err := c.Nodes.Epoch(ctx, x)
	if err != nil || !ok {
		t.Fatalf("Epoch(%d) after reuse: %v, %v", x, ok, err)
	}
	if cur.Epoch != record.NextEpoch(old.Epoch) || cur == old {
		t.Fatalf("epoch after reuse %d, before %d: want NextEpoch", cur.Epoch, old.Epoch)
	}
}

// TestFreedPages_NotReusedUnderOlderSnapshot: pages freed by an overwritten
// overflow chain and by emptying a dense sub-tree are not handed out again
// while a reader older than the free is open: that reader still reads the
// old value and the old relationships exactly, after other transactions
// allocated many new pages of the same files. Once it ends, purge frees them
// and new chains reuse them (the props file stops growing).
func TestFreedPages_NotReusedUnderOlderSnapshot(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	g := e.g
	ctx := t.Context()
	c := g.Components()
	big := func(ch byte) lpg.PropertyValue { return lpg.StringValue(strings.Repeat(string(ch), 40000)) }
	var n, hub, other, hub2 uint64
	update(t, g, func(tx *pTx) error {
		var err error
		if n, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "s", Value: big('a')}}); err != nil {
			return err
		}
		if hub, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		if hub2, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		if other, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		for range 600 {
			if _, err = tx.CreateRel(ctx, hub, other, "D", 1, nil); err != nil {
				return err
			}
		}
		return nil
	})
	reader := begin(t, g)
	rs := reader.Snapshot()
	update(t, g, func(tx *pTx) error { return tx.SetNodeProperty(ctx, n, "s", big('b')) })
	update(t, g, func(tx *pTx) error { return tx.DetachDeleteNode(ctx, hub) })
	for i := range 6 { // allocate new chain and dense pages
		update(t, g, func(tx *pTx) error {
			if _, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "s", Value: big(byte('c' + i))}}); err != nil {
				return err
			}
			for range 200 {
				if _, err := tx.CreateRel(ctx, hub2, other, "D", 1, nil); err != nil {
					return err
				}
			}
			return nil
		})
		c.Purger.Notify()
	}
	if v, ok := propAt(t, g, rs, n, "s"); !ok || !sameString(v, big('a')) {
		t.Fatal("the old reader's overflow value changed: a freed chain page was reused under it")
	}
	tc := g.Kernel().RelTraversalCursor()
	got := 0
	tc.Init(ctx, rs, hub, record.Outgoing, nil)
	for tc.Next() {
		if tc.Other() != other {
			t.Fatalf("old reader's hub entry names %d, want %d", tc.Other(), other)
		}
		got++
	}
	err := tc.Err()
	tc.Close()
	if err != nil || got != 600 {
		t.Fatalf("old reader traversed %d hub relationships (%v), want 600", got, err)
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, g, "purge of every commit", func() bool {
		return c.Purger.PurgedThrough() >= c.Clock.ReadTS()
	})
	// Overwrite the value repeatedly, letting purge pass each overwrite: with
	// the freed chain pages reused, the props file does not grow. Without
	// reuse, cycles × 3 chain pages exceed the file's initial extent (512
	// pages), so the check can fail.
	props := c.Allocs[pagefile.FileKindProps]
	extent := props.Extent()
	const cycles = 200
	for i := range cycles {
		update(t, g, func(tx *pTx) error { return tx.SetNodeProperty(ctx, n, "s", big(byte('p'+i))) })
		eventually(t, g, "purge of the overwrite", func() bool {
			return c.Purger.PurgedThrough() >= c.Clock.ReadTS()
		})
	}
	grown := props.Extent() - extent
	t.Logf("props extent %d → %d pages over %d overwrites of a %d-byte value", extent, extent+grown, cycles, 40000)
	if grown > 4 {
		t.Fatalf("props file grew by %d pages over %d purged overwrites: the freed chain pages were not reused", grown, cycles)
	}
}

func sameString(v, w lpg.PropertyValue) bool {
	a, ok1 := v.String()
	b, ok2 := w.String()
	return ok1 && ok2 && a == b
}

// TestDDL_ConcurrentWithDataWrites: schema writes latch their undo tail
// before the SCHEMA leaf, the reverse of the data path's order (3418
// DECISION 4535). Index creation and drop, a transaction mixing a schema
// write with data writes (half rolled back), and plain data writers run
// concurrently — 8 goroutines, seeded fsync latency, purge running — and
// every one of them finishes inside its deadline; the final state agrees with
// the count store.
func TestDDL_ConcurrentWithDataWrites(t *testing.T) {
	t.Parallel()
	o := openDurable(t, filepath.Join(t.TempDir(), "db"), true)
	g := o.Paged()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	var ids []uint64
	update(t, g, func(tx *pTx) error {
		for i := range 16 {
			id, err := tx.CreateNode(ctx, []string{"P"}, []paged.Property{{Key: "k", Value: iv(int64(i))}})
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	label, _, err := g.Tokens().Lookup(ctx, record.TokenLabel, "P")
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := g.Tokens().Lookup(ctx, record.TokenPropKey, "k")
	if err != nil {
		t.Fatal(err)
	}
	tolerated := func(err error) bool {
		return err == nil || errors.Is(err, mvcc.ErrSerializationConflict) || errors.Is(err, errRolledBack)
	}
	errs := make(chan error, 8)
	var wg sync.WaitGroup
	for d := range 2 { // index create + drop
		wg.Go(func() {
			for i := range 6 {
				id, err := g.CreateIndex(ctx, paged.IndexSpec{Name: fmt.Sprintf("ix%d_%d", d, i), Token: "P", PropKey: "k", Entity: record.SchemaNodes, Kind: 2})
				if err != nil {
					errs <- fmt.Errorf("CreateIndex: %w", err)
					return
				}
				if err := g.Update(ctx, func(tx *pTx) error { return tx.DropSchema(ctx, id) }); err != nil {
					errs <- fmt.Errorf("DropSchema: %w", err)
					return
				}
			}
		})
	}
	wg.Go(func() { // schema write and data writes in one transaction
		for i := range 10 {
			err := g.Update(ctx, func(tx *pTx) error {
				if err := tx.SetNodeProperty(ctx, ids[i%len(ids)], "k", iv(int64(100+i))); err != nil {
					return err
				}
				if _, err := tx.CreateSchema(ctx, record.SchemaDef{
					Name: fmt.Sprintf("mixed%d", i), Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2,
					TokenID: label, PropKeyID: key, State: record.SchemaPopulating,
				}); err != nil {
					return err
				}
				if _, err := tx.CreateNode(ctx, []string{"P"}, []paged.Property{{Key: "k", Value: iv(int64(i))}}); err != nil {
					return err
				}
				if i%2 == 1 {
					return errRolledBack
				}
				return nil
			})
			if !tolerated(err) {
				errs <- fmt.Errorf("mixed DDL+data: %w", err)
				return
			}
		}
	})
	for w := range 5 { // data writers
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(w), 4547)) //nolint:gosec // G404: a seeded, reproducible workload, not a secret
			for range 40 {
				err := g.Update(ctx, func(tx *pTx) error {
					src := ids[r.IntN(len(ids))]
					if err := tx.SetNodeProperty(ctx, src, "k", iv(r.Int64N(1000))); err != nil {
						return err
					}
					n, err := tx.CreateNode(ctx, []string{"P"}, []paged.Property{{Key: "k", Value: iv(r.Int64N(1000))}})
					if err != nil {
						return err
					}
					_, err = tx.CreateRel(ctx, src, n, "R", 1, nil)
					return err
				})
				if !tolerated(err) {
					errs <- fmt.Errorf("data writer: %w", err)
					return
				}
			}
		})
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("DDL and data writers did not finish in 60 s: deadlock")
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("deadline reached: %v", err)
	}
	// The final state agrees with the count store.
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, newest(g), 0, 0)
	var nodes uint64
	for nc.Next() {
		nodes++
	}
	if err := nc.Err(); err != nil {
		t.Fatal(err)
	}
	order, err := g.Order(ctx)
	if err != nil || order != nodes {
		t.Fatalf("Order = %d (%v), scan = %d", order, err, nodes)
	}
}

var errRolledBack = errors.New("test: roll this transaction back")
