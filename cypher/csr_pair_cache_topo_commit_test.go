package cypher

// csr_pair_cache_topo_commit_test.go — reuse of the CSR pair across snapshot
// instants, keyed on the publish-ordered topology version (rmp #3167).
//
// The pair cache used to require the reader's start instant to match exactly,
// so every commit — including a commit that changed only a property — forced
// an O(V+E) rebuild on the next read. It now serves a pair built at S1 to a
// reader at S2 when no topology commit lies between them
// ([csrPairKey.servesAcross]). These tests pin both halves of that contract:
// reuse where it is sound, and refusal where it is not — above all in the
// window where a topology write has been APPLIED (moving the eager epoch) but
// not yet PUBLISHED, which an epoch-only key cannot see.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// topoCommitFixture returns a graph holding one hub 'a' with five outgoing
// arcs to 'b0'..'b4', written through the direct API.
func topoCommitFixture(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < 5; i++ {
		if err := g.AddEdge("a", fmt.Sprintf("b%d", i), 0); err != nil {
			t.Fatalf("AddEdge: %v", err)
		}
	}
	return g
}

// cachedAt opens a snapshot, serves the pair for it from cache, and releases
// the snapshot. It also returns the snapshot's start instant.
func cachedAt(t *testing.T, g *lpg.Graph[string, float64], cache *csrPairCache) (*csr.CSR[float64], uint64) {
	t.Helper()
	snap := g.BeginRead()
	if snap == nil {
		t.Fatal("BeginRead returned nil: MVCC is disarmed, so this test proves nothing")
	}
	defer g.EndRead(snap)
	fwd, _ := csrPairCached(cache, g.ReadAt(snap))
	return fwd, snap.StartTS()
}

// TestCSRPairCache_TopologyNeutralCommitReusesPair: a commit that changes only
// a property moves the start instant of the next reader but not the topology,
// so the next reader is served the SAME pair.
func TestCSRPairCache_TopologyNeutralCommitReusesPair(t *testing.T) {
	t.Parallel()
	g := topoCommitFixture(t)
	cache := newCSRPairCache()

	first, s1 := cachedAt(t, g, cache)
	topo := g.TopoCommitTS()
	if err := g.SetNodeProperty("a", "p", lpg.Int64Value(1)); err != nil {
		t.Fatalf("SetNodeProperty: %v", err)
	}
	if err := g.SetNodeLabel("b0", "L"); err != nil {
		t.Fatalf("SetNodeLabel: %v", err)
	}
	second, s2 := cachedAt(t, g, cache)

	if s2 <= s1 {
		t.Fatalf("second reader at %d, first at %d: the neutral commits did not move the instant, "+
			"so this test proves nothing", s2, s1)
	}
	if got := g.TopoCommitTS(); got != topo {
		t.Errorf("TopoCommitTS moved from %d to %d on label/property-only commits", topo, got)
	}
	if second != first {
		t.Errorf("a topology-neutral commit invalidated the pair: second reader got a rebuilt pair")
	}
	if got := second.Size(); got != 5 {
		t.Errorf("pair has %d arcs, want 5", got)
	}
}

// TestCSRPairCache_TopologyCommitInvalidatesPair: a committed arc must be in
// the pair every later reader is served.
func TestCSRPairCache_TopologyCommitInvalidatesPair(t *testing.T) {
	t.Parallel()
	g := topoCommitFixture(t)
	cache := newCSRPairCache()

	first, _ := cachedAt(t, g, cache)
	if err := g.AddEdge("a", "bx", 0); err != nil {
		t.Fatalf("AddEdge: %v", err)
	}
	second, s2 := cachedAt(t, g, cache)

	if got := g.TopoCommitTS(); got == 0 || got > s2 {
		t.Errorf("TopoCommitTS = %d after a topology commit visible at %d", got, s2)
	}
	if second == first {
		t.Fatal("a topology commit did not invalidate the pair")
	}
	if got := second.Size(); got != 6 {
		t.Errorf("pair has %d arcs, want 6: a committed arc is invisible", got)
	}
}

// TestCSRPairCache_ApplyBeforePublishWindow is the hazard the publish-ordered
// version exists for, made deterministic.
//
// A writer APPLIES an arc — the eager epoch moves — and is held before it
// publishes. A reader that starts in that window builds a pair WITHOUT the arc
// and files it under the already-moved epoch. Publication does not move the
// epoch again, so a reader that starts after the commit is visible holds the
// same epoch: only the topology version, recorded before publication, tells
// the two apart.
func TestCSRPairCache_ApplyBeforePublishWindow(t *testing.T) {
	t.Parallel()
	g := topoCommitFixture(t)
	cache := newCSRPairCache()

	applied := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- g.ApplyVersioned(func(tx lpg.WriteTx) error {
			if err := g.Writer(tx).AddEdge("a", "b0", 0); err != nil {
				return err
			}
			close(applied)
			<-release
			return nil
		})
	}()
	<-applied

	inWindow, _ := cachedAt(t, g, cache)
	epochInWindow := g.TopoGeneration()
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("ApplyVersioned: %v", err)
	}
	if got := g.TopoGeneration(); got != epochInWindow {
		t.Fatalf("publication moved the eager epoch (%d -> %d): the window this test "+
			"targets does not exist on this build, so it proves nothing", epochInWindow, got)
	}
	after, _ := cachedAt(t, g, cache)

	if got := inWindow.Size(); got != 5 {
		t.Errorf("reader inside the window got %d arcs, want 5: it saw an unpublished arc", got)
	}
	if got := after.Size(); got != 6 {
		t.Errorf("reader after publication got %d arcs, want 6: it was served the pair built "+
			"before the commit published, so a committed arc is invisible", got)
	}
}

// TestCSRPairCache_StaleTopoBoundRefused is the interleaving the rmp #3167
// audit found, made deterministic: the topology bound a reader compares
// against must be read AFTER the entry it is compared with was filed.
//
//	writer T  applies an arc (epoch moves to E), held before it commits
//	reader A  draws S2 (T unpublished) and its key, then is held before the lookup
//	writer T  records T.ts and publishes                       S2 < T.ts
//	reader B  draws S1 >= T.ts, builds a pair WITH T's arc, files it at (E, S1)
//	reader A  looks up (E, S2)
//
// A bound A read before reaching the cache is at most S2, so it would admit
// B's pair and hand A an arc committed after its instant. Read under the cache
// mutex it is at least T.ts, and A builds its own pair.
func TestCSRPairCache_StaleTopoBoundRefused(t *testing.T) {
	t.Parallel()
	g := topoCommitFixture(t)
	cache := newCSRPairCache()

	// Hold reader A — the first lookup — between its key and the mutex.
	var first atomic.Bool
	aInWindow, aResume := make(chan struct{}), make(chan struct{})
	cache.beforeLookup = func() {
		if first.CompareAndSwap(false, true) {
			close(aInWindow)
			<-aResume
		}
	}

	applied, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- g.ApplyVersioned(func(tx lpg.WriteTx) error {
			if err := g.Writer(tx).AddEdge("a", "b0", 0); err != nil {
				return err
			}
			close(applied)
			<-release
			return nil
		})
	}()
	<-applied

	snapA := g.BeginRead()
	if snapA == nil {
		t.Fatal("BeginRead returned nil: MVCC is disarmed, so this test proves nothing")
	}
	defer g.EndRead(snapA)
	viewA := g.ReadAt(snapA)
	keyA := csrPairKey{epoch: viewA.TopoGeneration(), startTS: snapA.StartTS(), versioned: true}
	servedA := make(chan *csr.CSR[float64], 1)
	go func() {
		f, _ := csrPairCached(cache, viewA)
		servedA <- f
	}()
	<-aInWindow

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("ApplyVersioned: %v", err)
	}
	if got := g.TopoCommitTS(); got <= snapA.StartTS() {
		t.Fatalf("TopoCommitTS = %d after the commit, reader A at %d: the commit was not "+
			"recorded above A's instant, so this test proves nothing", got, snapA.StartTS())
	}

	snapB := g.BeginRead()
	viewB := g.ReadAt(snapB)
	keyB := csrPairKey{epoch: viewB.TopoGeneration(), startTS: snapB.StartTS(), versioned: true}
	builtB, _ := csrPairCached(cache, viewB)
	g.EndRead(snapB)
	if keyB.epoch != keyA.epoch || keyB.startTS <= keyA.startTS {
		t.Fatalf("reader B key %+v, reader A key %+v: want the same epoch and a later "+
			"instant, or the window this test targets does not exist", keyB, keyA)
	}
	if got := builtB.Size(); got != 6 {
		t.Fatalf("reader B got %d arcs, want 6: it does not see the committed arc", got)
	}

	close(aResume)
	got := <-servedA
	ref, _ := csrPairFromGraph(viewA)
	if got == builtB {
		t.Errorf("reader A at %d was served the pair reader B built at %d", keyA.startTS, keyB.startTS)
	}
	if got.Size() != ref.Size() || !slices.Equal(got.EdgesSlice(), ref.EdgesSlice()) {
		t.Errorf("reader A at %d served %d arcs, want %d: it sees an arc committed after its instant",
			keyA.startTS, got.Size(), ref.Size())
	}
}

// TestCSRPairCache_ConcurrentPublishAndRead races topology and neutral commits
// against cached reads, and checks every served pair against an uncached build
// at the same snapshot. A served pair that omits a committed arc, or carries an
// uncommitted one, differs from that reference.
func TestCSRPairCache_ConcurrentPublishAndRead(t *testing.T) {
	t.Parallel()
	g := topoCommitFixture(t)
	cache := newCSRPairCache()

	const (
		writers     = 2
		commitsEach = 60
		readers     = 4
	)
	var (
		wg   sync.WaitGroup
		stop = make(chan struct{})
		errs = make(chan error, writers+readers)
	)
	var writersWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			for i := 0; i < commitsEach; i++ {
				var err error
				if i%3 == 0 {
					err = g.AddEdge(fmt.Sprintf("w%d", w), fmt.Sprintf("x%d", i), 0)
				} else {
					err = g.SetNodeProperty("a", fmt.Sprintf("p%d", w), lpg.Int64Value(int64(i)))
				}
				if err != nil {
					errs <- fmt.Errorf("writer %d commit %d: %w", w, i, err)
					return
				}
			}
		}()
	}
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				snap := g.BeginRead()
				view := g.ReadAt(snap)
				served, _ := csrPairCached(cache, view)
				ref, _ := csrPairFromGraph(view)
				g.EndRead(snap)
				if served.Size() != ref.Size() ||
					!slices.Equal(served.EdgesSlice(), ref.EdgesSlice()) {
					errs <- fmt.Errorf("reader at %d served %d arcs, reference build has %d",
						snap.StartTS(), served.Size(), ref.Size())
					return
				}
			}
		}()
	}
	writersWG.Wait()
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
