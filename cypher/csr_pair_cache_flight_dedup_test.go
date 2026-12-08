package cypher

// csr_pair_cache_flight_dedup_test.go — concurrent cache misses at one
// snapshot state build the CSR pair and its relationship-type column ONCE
// (rmp #3287).
//
// Before the fix every reader that missed built its own O(V+E) pair and
// column, which the mixed load test measured as read latency growing from
// milliseconds at one worker to hundreds of milliseconds at 64 and more. This
// test uses only seams that predate the fix, so it runs against the old cache
// and fails there.
//
// Layer: short.

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// flightFixture returns a graph of n nodes on a ring of :R arcs — large
// enough that one build outlasts the lookups the other readers make.
func flightFixture(t *testing.T, n int) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < n; i++ {
		if err := g.AddEdgeLabeled(fmt.Sprintf("n%d", i), fmt.Sprintf("n%d", (i+1)%n), 0, "R"); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
	}
	return g
}

// ptrOf identifies a CSR by address, so tests can tell a shared pair from
// an equal one built separately.
func ptrOf(c *csr.CSR[float64]) uintptr { return reflect.ValueOf(c).Pointer() }

// TestCSRPairCache_ConcurrentMissesBuildOnce: readers that all miss at the
// same snapshot instant, released together, run ONE pair build and ONE column
// build between them, and every reader receives that pair.
//
// Not parallel: it reads the process-global build counters, which a parallel
// test in this package would move.
func TestCSRPairCache_ConcurrentMissesBuildOnce(t *testing.T) {
	defer goleak.VerifyNone(t)
	const readers = 16
	g := flightFixture(t, 4096)

	// Every reader opens its snapshot before any of them looks up, and no
	// commit lands in between, so all of them ask for the same key.
	snaps := make([]*lpg.Snapshot, readers)
	for i := range snaps {
		if snaps[i] = g.BeginRead(); snaps[i] == nil {
			t.Fatal("BeginRead returned nil: MVCC is disarmed, so this test proves nothing")
		}
	}
	defer func() {
		for _, s := range snaps {
			g.EndRead(s)
		}
	}()
	for _, s := range snaps[1:] {
		if s.StartTS() != snaps[0].StartTS() {
			t.Fatalf("readers drew different instants (%d, %d): the key is not shared", snaps[0].StartTS(), s.StartTS())
		}
	}

	cache := newCSRPairCache()
	// Hold every reader at the lookup until all of them have reached it, so
	// they miss together rather than one after another.
	var arrived sync.WaitGroup
	arrived.Add(readers)
	cache.beforeLookup = func() {
		arrived.Done()
		arrived.Wait()
	}
	bopts := &buildOpts{csrPairCache: cache}

	pairsBefore := csrPairUncachedBuildCount.Load()
	colsBefore := slotTypeResolveCount.Load()
	type result struct {
		fwd, rev uintptr
		col      bool
	}
	results := make([]result, readers)
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			f, r, c := csrPairAndColumnCachedFor(bopts, g.ReadAt(snaps[i]))
			results[i] = result{fwd: ptrOf(f), rev: ptrOf(r), col: c != nil}
		}(i)
	}
	wg.Wait()

	if got := csrPairUncachedBuildCount.Load() - pairsBefore; got != 1 {
		t.Errorf("%d concurrent misses at one key ran %d pair builds, want 1", readers, got)
	}
	if got := slotTypeResolveCount.Load() - colsBefore; got != 1 {
		t.Errorf("%d concurrent misses at one key ran %d column builds, want 1", readers, got)
	}
	for i, r := range results {
		if r.fwd != results[0].fwd || r.rev != results[0].rev || !r.col {
			t.Errorf("reader %d was not served the shared pair and column: %+v vs %+v", i, r, results[0])
		}
	}
}
