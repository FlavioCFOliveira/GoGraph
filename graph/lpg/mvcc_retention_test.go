package lpg

// mvcc_retention_test.go — the retention budget bounds the versions a long-running
// revocable reader retains, and a revoked reader never returns a wrong result
// (rmp #3141).

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// retentionSlack is how far above the budget the estimate may be observed at an
// instant: the versions writers may produce between the pass that sees the
// excess and the pass that frees it are bounded by the ceiling wait, plus one
// threshold charged while that pass runs — the same instantaneous allowance
// [TestMVCCBound_SustainedWritesStayFlat] grants the record count — weighted by
// the largest per-record estimate.
const retentionSlack = int64(reclaimDebtCeiling+reclaimThreshold) * retainedBytesAdj

// waitRevoked polls until the revocable snapshot s has been revoked.
func waitRevoked(t *testing.T, g *Graph[string, float64], s *Snapshot) {
	t.Helper()
	deadline := time.Now().Add(settleTimeout)
	for g.CheckSnapshot(s) == nil {
		if time.Now().After(deadline) {
			st := g.MVCCStats()
			t.Fatalf("snapshot not revoked within %v: retained %d B against a budget of %d, revoked %d, held by plain %d",
				settleTimeout, st.RetainedBytes, st.RetentionBudget, st.SnapshotsRevoked, st.RetentionHeldByPlainReader)
		}
		time.Sleep(200 * time.Microsecond)
	}
}

// TestRetention_ReaderHeldAcross1e5WritesStaysUnderBudget is the acceptance test:
// a revocable reader held open across 1e5 writes, on one hub and across the graph,
// keeps the retained estimate within the budget, and is revoked.
//
// Without the budget the same workloads retain 11-26 MB (comment 1732); with a
// 2 MiB budget the peak must stay within the budget plus [retentionSlack].
func TestRetention_ReaderHeldAcross1e5WritesStaysUnderBudget(t *testing.T) {
	const writes = 100_000
	const budget = 2 << 20
	for _, scen := range []string{"hub-property", "hub-adjacency", "graph-property"} {
		t.Run(scen, func(t *testing.T) {
			g := mvccGraph(t)
			g.SetMVCCRetentionBudget(budget)
			keys := make([]string, writes+1)
			for i := range keys {
				keys[i] = fmt.Sprintf("n%d", i)
				if err := g.AddNode(keys[i]); err != nil {
					t.Fatal(err)
				}
			}
			if err := g.SetNodeProperty(keys[0], "w", Int64Value(-1)); err != nil {
				t.Fatal(err)
			}
			g.ReclaimNow()
			snap := g.BeginReadRevocable()
			defer g.EndRead(snap)

			var peak int64
			for i := 0; i < writes; i++ {
				var err error
				switch scen {
				case "hub-property":
					err = g.SetNodeProperty(keys[0], "w", Int64Value(int64(i)))
				case "hub-adjacency":
					err = g.AddEdge(keys[0], keys[i+1], 1)
				case "graph-property":
					err = g.SetNodeProperty(keys[i+1], "w", Int64Value(int64(i)))
				}
				if err != nil {
					t.Fatalf("write %d: %v", i, err)
				}
				if b := g.RetainedVersionBytes(); b > peak {
					peak = b
				}
			}
			if limit := int64(budget) + retentionSlack; peak > limit {
				t.Fatalf("peak retained estimate %d B over %d writes exceeds budget+slack %d B", peak, writes, limit)
			}
			if err := g.CheckSnapshot(snap); !errors.Is(err, ErrSnapshotTooOld) {
				t.Fatalf("CheckSnapshot after %d writes over a %d B budget = %v, want ErrSnapshotTooOld", writes, budget, err)
			}
			st := g.MVCCStats()
			if st.SnapshotsRevoked < 1 {
				t.Fatalf("SnapshotsRevoked = %d, want >= 1", st.SnapshotsRevoked)
			}
			if st.WatermarkRegressions != 0 || st.HorizonStaleLeaves != 0 {
				t.Fatalf("invariant detectors fired: regressions %d, stale leaves %d", st.WatermarkRegressions, st.HorizonStaleLeaves)
			}
			t.Logf("%s: peak %d B, budget %d B, slack %d B, revoked %d", scen, peak, budget, retentionSlack, st.SnapshotsRevoked)
		})
	}
}

// TestRetention_RevokedReaderGetsErrorNeverWrongResult checks the two halves of
// the contract on one reader: before revocation its reads are exact and validate;
// after it, validation fails, so the newer value its truncated chain now yields is
// never accepted.
func TestRetention_RevokedReaderGetsErrorNeverWrongResult(t *testing.T) {
	g := mvccGraph(t)
	if err := g.AddNode("a"); err != nil {
		t.Fatal(err)
	}
	if err := g.SetNodeProperty("a", "w", Int64Value(0)); err != nil {
		t.Fatal(err)
	}
	snap := g.BeginReadRevocable()
	defer g.EndRead(snap)
	v := g.ReadAt(snap)

	for i := 1; i <= reclaimThreshold; i++ {
		if err := g.SetNodeProperty("a", "w", Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := v.GetNodeProperty("a", "w")
	if err := g.CheckSnapshot(snap); err != nil {
		t.Fatalf("revoked under the default budget: %v", err)
	}
	if n, _ := got.Int64(); n != 0 {
		t.Fatalf("validated read = %d, want the snapshot's 0", n)
	}
	if g.MVCCStats().SnapshotsRevoked != 0 {
		t.Fatal("a reader within the budget was revoked")
	}

	g.SetMVCCRetentionBudget(1)
	// One more threshold of writes sends the budget signal.
	for i := 0; i < reclaimThreshold; i++ {
		if err := g.SetNodeProperty("a", "w", Int64Value(int64(reclaimThreshold+1+i))); err != nil {
			t.Fatal(err)
		}
	}
	waitRevoked(t, g, snap)
	// The chain behind the snapshot may now be freed: whatever the read returns,
	// the validation after it must refuse it.
	g.ReclaimNow()
	_, _ = v.GetNodeProperty("a", "w")
	if err := g.CheckSnapshot(snap); !errors.Is(err, ErrSnapshotTooOld) {
		t.Fatalf("CheckSnapshot on a revoked snapshot = %v, want ErrSnapshotTooOld", err)
	}
}

// TestRetention_PlainReaderIsNeverRevoked checks the documented limit: a plain
// reader keeps exact reads and the estimate stays above the budget while it is the
// oldest, and the stats say so.
func TestRetention_PlainReaderIsNeverRevoked(t *testing.T) {
	g := mvccGraph(t)
	if err := g.AddNode("a"); err != nil {
		t.Fatal(err)
	}
	if err := g.SetNodeProperty("a", "w", Int64Value(0)); err != nil {
		t.Fatal(err)
	}
	g.SetMVCCRetentionBudget(1)
	plain := g.BeginRead()
	defer g.EndRead(plain)
	rev := g.BeginReadRevocable()
	defer g.EndRead(rev)
	for i := 1; i <= 2*reclaimThreshold; i++ {
		if err := g.SetNodeProperty("a", "w", Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(settleTimeout)
	for g.MVCCStats().RetentionHeldByPlainReader == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("RetentionHeldByPlainReader stayed 0: %+v", g.MVCCStats())
		}
		time.Sleep(200 * time.Microsecond)
	}
	if err := g.CheckSnapshot(plain); err != nil {
		t.Fatalf("a plain snapshot reported %v", err)
	}
	if got, _ := g.ReadAt(plain).GetNodeProperty("a", "w"); got.mustInt64ForTest() != 0 {
		t.Fatalf("plain reader read %v, want its snapshot's 0", got)
	}
	// The revocable reader shares the plain reader's instant (both began before the
	// writes), so revoking it would free nothing and it is left alone.
	if err := g.CheckSnapshot(rev); err != nil {
		t.Fatalf("a revocable reader no older than a plain one was revoked: %v", err)
	}
}

// TestRetention_RevokedWriteTxAborts checks the write side: once a revocable
// transaction's snapshot is revoked, its Err reports ErrSnapshotTooOld, its writes
// are refused, and ending it publishes nothing.
func TestRetention_RevokedWriteTxAborts(t *testing.T) {
	g := mvccGraph(t)
	for _, k := range []string{"a", "b"} {
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
	}
	tx := g.BeginVersionedTx()
	g.MarkTxRevocable(tx)
	g.SetMVCCRetentionBudget(1)
	for i := 0; i < 2*reclaimThreshold; i++ {
		if err := g.SetNodeProperty("a", "w", Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(settleTimeout)
	for !errors.Is(tx.Err(), ErrSnapshotTooOld) {
		if time.Now().After(deadline) {
			t.Fatalf("write transaction not revoked: Err=%v stats %+v", tx.Err(), g.MVCCStats())
		}
		time.Sleep(200 * time.Microsecond)
	}
	werr := g.Writer(tx).SetNodeProperty("b", "x", Int64Value(1))
	g.EndVersionedTx(tx)
	if werr == nil {
		if _, ok := g.GetNodeProperty("b", "x"); ok {
			t.Fatal("a revoked transaction's write was published")
		}
	} else if !errors.Is(werr, ErrSnapshotTooOld) {
		t.Fatalf("write through a revoked transaction = %v, want ErrSnapshotTooOld", werr)
	}
	if _, ok := g.GetNodeProperty("b", "x"); ok {
		t.Fatal("a revoked transaction's write is visible after its end")
	}
}

// TestRetention_ConcurrentReadersSeeConsistentSnapshotOrError runs writers that
// keep two properties equal against revocable readers under a small budget; run
// under -race. A reader whose validation passes must have seen equal values, read
// twice, at its own instant; a revoked one must report ErrSnapshotTooOld. Readers
// that finish within the budget validate.
func TestRetention_ConcurrentReadersSeeConsistentSnapshotOrError(t *testing.T) {
	g := mvccGraph(t)
	if err := g.AddNode("a"); err != nil {
		t.Fatal(err)
	}
	set := func(i int64) error {
		return g.ApplyAtomicallyTx(func(tx WriteTx) error {
			if err := g.Writer(tx).SetNodeProperty("a", "x", Int64Value(i)); err != nil {
				return err
			}
			return g.Writer(tx).SetNodeProperty("a", "y", Int64Value(i))
		})
	}
	if err := set(0); err != nil {
		t.Fatal(err)
	}
	g.SetMVCCRetentionBudget(64 << 10)

	const readers, rounds = 4, 40
	stop := make(chan struct{})
	var writes atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := int64(1); ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := set(i); err != nil {
				t.Errorf("writer: %v", err)
				return
			}
			writes.Add(1)
		}
	}()
	var validated, revoked atomic.Int64
	var rwg sync.WaitGroup
	for r := 0; r < readers; r++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for i := 0; i < rounds; i++ {
				snap := g.BeginReadRevocable()
				v := g.ReadAt(snap)
				x1, _ := v.GetNodeProperty("a", "x")
				// Hold the snapshot across a stretch of writes.
				for start := writes.Load(); writes.Load()-start < 512; {
					time.Sleep(50 * time.Microsecond)
				}
				y, _ := v.GetNodeProperty("a", "y")
				x2, _ := v.GetNodeProperty("a", "x")
				err := g.CheckSnapshot(snap)
				g.EndRead(snap)
				switch {
				case err == nil:
					validated.Add(1)
					if x1.mustInt64ForTest() != y.mustInt64ForTest() || x1.mustInt64ForTest() != x2.mustInt64ForTest() {
						t.Errorf("validated snapshot read x=%d y=%d x=%d: torn or non-repeatable", x1.mustInt64ForTest(), y.mustInt64ForTest(), x2.mustInt64ForTest())
					}
				case errors.Is(err, ErrSnapshotTooOld):
					revoked.Add(1)
				default:
					t.Errorf("CheckSnapshot: %v", err)
				}
			}
		}()
	}
	rwg.Wait()
	close(stop)
	wg.Wait()
	if validated.Load()+revoked.Load() != readers*rounds {
		t.Fatalf("validated %d + revoked %d != %d", validated.Load(), revoked.Load(), readers*rounds)
	}
	st := g.MVCCStats()
	if st.WatermarkRegressions != 0 || st.HorizonStaleLeaves != 0 {
		t.Fatalf("invariant detectors fired: regressions %d, stale leaves %d", st.WatermarkRegressions, st.HorizonStaleLeaves)
	}
	t.Logf("validated %d, revoked %d, writes %d, revocations %d", validated.Load(), revoked.Load(), writes.Load(), st.SnapshotsRevoked)
}

// mustInt64ForTest returns p's int64, or -1 when p is not an int64.
func (p PropertyValue) mustInt64ForTest() int64 {
	n, ok := p.Int64()
	if !ok {
		return -1
	}
	return n
}
