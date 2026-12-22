//go:build !race

package cypher_test

// abort_release_3119_heap_test.go — the two live-heap gates of rmp #3119 and
// #3120, and the helpers they share with refill_3121_test.go. The defect, the
// bound and the invariants are described in abort_release_3119_test.go.
//
// Layer: short, uninstrumented build only (`//go:build !race`). The gates read
// the live heap, which the race detector distorts, and they draw at least
// minIssued node ids: about 1,200 ids a second under -race on the paged engine,
// so each gate took about 100 s under -race against about 1.5 s without it
// (rmp #3597). The Makefile's test-uninstrumented phase runs this package
// without the race detector on every `make ci`, so both gates still gate every
// push. The race detector's view of the release path is kept by
// TestAbortReleaseLeavesConcurrentCommitsIntact_3119, which stays in the race
// build.

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

const (
	// minIssued is how many ids the cut statement must draw before the gate
	// judges it: enough that the defect's retention (≥ 100 B per id) is far above
	// heapSlack.
	minIssued = 50_000
	// bytesPerIssuedID is the heap the gate tolerates per id the cut statement
	// drew; see the file comment.
	bytesPerIssuedID = 8
	// heapSlack is the fixed heap the gate tolerates; see the file comment.
	heapSlack = 2 << 20
	// releaseWait bounds the wait for the background purge; see [assertReleased].
	releaseWait = 20 * time.Second
)

// streamingCreate creates 600³ nodes one row at a time: no gate lets it finish.
// Its rows come from UNWIND, not from MATCH (a), (b), (c), the statement the
// defects were reported on: a MATCH of what the statement creates materialises
// its rows first (clause-at-a-time evaluation, rmp #3732) and would stop at the
// Eager cap before it drew an id.
const streamingCreate = `UNWIND range(1, 600) AS a UNWIND range(1, 600) AS b UNWIND range(1, 600) AS c CREATE ()`

// liveHeap returns the live heap after two full collections, so objects freed
// by the first (finalizers, sync.Pool victims) are gone too.
func liveHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// cutUntilIssued runs cut — a statement that must end on its context's deadline
// — under deadlines doubling from 50 ms until the statements have drawn at least
// atLeast node ids from g's store, and returns how many they drew.
func cutUntilIssued(t *testing.T, g *lpg.Graph[string, float64], atLeast uint64, cut func(context.Context) error) uint64 {
	t.Helper()
	issued0 := issuedIDs(t, g)
	for d := 50 * time.Millisecond; ; d *= 2 {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		err := cut(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("the cut statement ended with %v, want the deadline", err)
		}
		issued := issuedIDs(t, g) - issued0
		if issued >= atLeast {
			return issued
		}
		if d > 30*time.Second {
			t.Fatalf("only %d ids drawn within %v; the gate needs %d", issued, d, atLeast)
		}
	}
}

// assertReleased checks the two invariants every gate in this file shares: the
// graph holds exactly the committed nodes, and the live heap grew by no more
// than bound since before.
//
// The heap is read until it is within bound, for at most releaseWait. The store
// purges what a rollback left behind in the background, and a pass keeps the set of
// what it has visited until it ends: about 1 MB for 80,000 ids, and more on a host
// that gives the purge little time. Read once, the gate counted a pass still under way
// as a leak now and then. Memory that is leaked stays however long the gate waits.
func assertReleased(t *testing.T, eng *cypher.Engine, g *lpg.Graph[string, float64], committed int, before, bound, issued uint64) {
	t.Helper()
	after := liveHeap()
	for end := time.Now().Add(releaseWait); after > before+bound && time.Now().Before(end); after = liveHeap() {
		time.Sleep(50 * time.Millisecond)
	}
	if got := keyedNodes(t, g); got != committed {
		t.Errorf("graph holds %d keyed nodes, want the %d committed nodes", got, committed)
	}
	if got := countNodes3119(t, eng); got != int64(committed) {
		t.Errorf("count(n) = %d, want %d", got, committed)
	}
	grew := int64(after) - int64(before)
	t.Logf("issued %d ids; live heap %d -> %d bytes (%+d), bound %d", issued, before, after, grew, bound)
	if grew > int64(bound) {
		t.Errorf("live heap grew by %d bytes over %d issued ids (%.2f B/id), bound %d", grew, issued, float64(grew)/float64(issued), bound)
	}
}

// TestCutCartesianCreateLeavesNoMemory_3119 is the reporter's reproduction at
// minimum cost; see the file comment for the bound.
func TestCutCartesianCreateLeavesNoMemory_3119(t *testing.T) {
	// Not parallel: the gate reads the process heap.
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	const committed = 600
	mustRun3119(t, eng, `UNWIND range(1, 600) AS i CREATE (:N {i: i})`, nil)

	before := liveHeap()
	issued := cutUntilIssued(t, g, minIssued, func(ctx context.Context) error {
		return runExpectFailure(ctx, t, eng, streamingCreate)
	})
	assertReleased(t, eng, g, committed, before, uint64(heapSlack)+bytesPerIssuedID*issued, issued)
}

// TestExplicitTxRollbackLeavesNoMemory_3119 is the gate for an EXPLICIT
// transaction: the Cartesian CREATE runs inside a transaction opened with a
// deadline, the deadline cuts it, and the transaction is rolled back as a
// whole. The same two invariants and bound as the autocommit gate apply. A
// second transaction that creates nodes successfully and is then rolled back
// must release them too.
func TestExplicitTxRollbackLeavesNoMemory_3119(t *testing.T) {
	// Not parallel: the gate reads the process heap.
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	const committed = 600
	mustRun3119(t, eng, `UNWIND range(1, 600) AS i CREATE (:N {i: i})`, nil)

	before := liveHeap()
	issued := cutUntilIssued(t, g, minIssued, func(ctx context.Context) error {
		tx, err := eng.BeginTx(ctx)
		if err != nil {
			return err
		}
		res, err := tx.Exec(streamingCreate, nil)
		if err == nil {
			err = res.Err()
			_ = res.Close()
		}
		if rerr := tx.Rollback(); rerr != nil {
			t.Fatalf("Rollback: %v", rerr)
		}
		return err
	})
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	res, err := tx.Exec(`UNWIND range(1, 2000) AS i CREATE (:Gone {i: i})`, nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	_ = res.Close()
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	assertReleased(t, eng, g, committed, before, uint64(heapSlack)+bytesPerIssuedID*(issued+2000), issued+2000)
}
