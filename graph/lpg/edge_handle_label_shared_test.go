package lpg

// edge_handle_label_shared_test.go — rmp #3292: the as-of readers of the
// per-handle relationship-type store share the shard lock.
//
// The CSR column build resolves every edge's type through
// [Graph.EdgeLabelsByHandleIDAsOf], once per edge, from many goroutines at once.
// It used to take the shard mutex EXCLUSIVELY, so concurrent builders walking
// edges in src order convoyed on the same shards (97% of mutex delay at 64
// workers in the mixed loadtest). The tests below pin the two halves of the
// fix: readers no longer exclude each other, and readers sharing the lock still
// see exactly what MVCC admits while a writer runs.

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// TestEdgeHandleLabelRead_ReadersShareShardLock holds the pair's shard lock
// SHARED and requires every as-of reader of the store to complete. Under the
// former exclusive mutex each of them blocks until the holder releases, so this
// fails (and the test does not compile against a sync.Mutex shard).
func TestEdgeHandleLabelRead_ReadersShareShardLock(t *testing.T) {
	t.Parallel()
	g, srcID, dstID, handle := slotGraph(t)
	if err := g.SetEdgeLabelByHandle("a", "b", handle, "KNOWS"); err != nil {
		t.Fatalf("SetEdgeLabelByHandle: %v", err)
	}
	lid, ok := g.reg.Lookup("KNOWS")
	if !ok {
		t.Fatal("KNOWS not interned")
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)

	sh := g.edgeHandleLabelShardFor(edgeKey{src: srcID, dst: dstID})
	sh.mu.RLock()
	defer sh.mu.RUnlock()

	type result struct {
		labels      []string
		has, known  bool
		hasRecord   bool
		recordNoSnp bool
	}
	done := make(chan result, 1)
	go func() {
		var r result
		r.labels = g.EdgeLabelsByHandleIDAsOf(srcID, dstID, handle, snap)
		r.has, r.known = g.edgeHandleHasLabelAsOf(srcID, dstID, handle, lid, snap)
		r.hasRecord = g.HasEdgeHandleLabelRecordByIDAsOf(srcID, dstID, handle, snap)
		r.recordNoSnp = g.HasEdgeHandleLabelRecordByIDAsOf(srcID, dstID, handle, nil)
		done <- r
	}()
	select {
	case r := <-done:
		if len(r.labels) != 1 || r.labels[0] != "KNOWS" {
			t.Errorf("EdgeLabelsByHandleIDAsOf = %v, want [KNOWS]", r.labels)
		}
		if !r.has || !r.known {
			t.Errorf("edgeHandleHasLabelAsOf = (%v, %v), want (true, true)", r.has, r.known)
		}
		if !r.hasRecord || !r.recordNoSnp {
			t.Errorf("HasEdgeHandleLabelRecordByIDAsOf = %v / nil snap %v, want true", r.hasRecord, r.recordNoSnp)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("as-of readers blocked behind a SHARED holder of the shard lock: " +
			"the per-handle label read is still exclusive (rmp #3292)")
	}
}

// TestEdgeHandleLabelRead_ConcurrentReadersSeeOnlyCommittedWholeWrites runs
// readers sharing the shard lock against a writer of the same pairs, under
// -race. Every pair lives in ONE shard, so readers and the writer contend on
// one lock. Each writer transaction adds TWO types to one instance; a reader
// must see both or neither (isolation, no torn transaction), never fewer than
// it saw before (monotone fresh snapshots), and a snapshot pinned before the
// writer started must keep returning exactly the original type.
func TestEdgeHandleLabelRead_ConcurrentReadersSeeOnlyCommittedWholeWrites(t *testing.T) {
	t.Parallel()
	const (
		pairs   = 4
		rounds  = 64 // writer transactions per pair
		readers = 8
	)
	g := New[string, float64](adjlist.Config{})
	srcs := make([]graph.NodeID, pairs)
	dsts := make([]graph.NodeID, pairs)
	hs := make([]uint64, pairs)
	srcName := func(i int) string { return "s" + strconv.Itoa(i) }
	dstName := func(i int) string { return "d" + strconv.Itoa(i) }
	// One source node for all pairs puts every pair in the same shard.
	for i := 0; i < pairs; i++ {
		h, err := g.AddEdgeH(srcName(0), dstName(i), 1)
		if err != nil {
			t.Fatalf("AddEdgeH: %v", err)
		}
		if err := g.SetEdgeLabelByHandle(srcName(0), dstName(i), h, "BASE"); err != nil {
			t.Fatalf("SetEdgeLabelByHandle: %v", err)
		}
		hs[i] = h
		srcs[i] = mvccNodeID(t, g, srcName(0))
		dsts[i] = mvccNodeID(t, g, dstName(i))
	}
	before := g.BeginRead()
	defer g.EndRead(before)

	stop := make(chan struct{})
	errs := make(chan string, readers)
	var wg sync.WaitGroup
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seen := make([]int, pairs)
			for iter := 0; ; iter++ {
				select {
				case <-stop:
					return
				default:
				}
				i := iter % pairs
				if got := g.EdgeLabelsByHandleIDAsOf(srcs[i], dsts[i], hs[i], before); len(got) != 1 || got[0] != "BASE" {
					errs <- "pinned pre-writer snapshot sees " + strconv.Quote(strings.Join(got, ","))
					return
				}
				s := g.BeginRead()
				got := g.EdgeLabelsByHandleIDAsOf(srcs[i], dsts[i], hs[i], s)
				rec := g.HasEdgeHandleLabelRecordByIDAsOf(srcs[i], dsts[i], hs[i], s)
				g.EndRead(s)
				if !rec {
					errs <- "fresh snapshot lost the record of pair " + strconv.Itoa(i)
					return
				}
				if (len(got)-1)%2 != 0 || !hasName(got, "BASE") {
					errs <- "torn or corrupt type set " + strconv.Quote(strings.Join(got, ","))
					return
				}
				n := (len(got) - 1) / 2
				for k := 0; k < n; k++ {
					if !hasName(got, "A"+strconv.Itoa(k)) || !hasName(got, "B"+strconv.Itoa(k)) {
						errs <- "non-prefix or torn type set " + strconv.Quote(strings.Join(got, ","))
						return
					}
				}
				if n < seen[i] {
					errs <- "fresh snapshot went backwards on pair " + strconv.Itoa(i)
					return
				}
				seen[i] = n
			}
		}()
	}

	var werr error
	for k := 0; k < rounds && werr == nil; k++ {
		for i := 0; i < pairs && werr == nil; i++ {
			werr = g.ApplyAtomicallyTx(func(tx WriteTx) error {
				if err := g.Writer(tx).SetEdgeLabelByHandle(srcName(0), dstName(i), hs[i], "A"+strconv.Itoa(k)); err != nil {
					return err
				}
				return g.Writer(tx).SetEdgeLabelByHandle(srcName(0), dstName(i), hs[i], "B"+strconv.Itoa(k))
			})
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	if werr != nil {
		t.Fatalf("writer: %v", werr)
	}
	for e := range errs {
		t.Error(e)
	}
	for i := 0; i < pairs; i++ {
		if got := g.EdgeLabelsByHandleID(srcs[i], dsts[i], hs[i]); len(got) != 1+2*rounds {
			t.Errorf("pair %d: final type count %d, want %d", i, len(got), 1+2*rounds)
		}
	}
}

// BenchmarkEdgeSideRead_LabelsByHandleAsOfParallel is the contention shape of
// the CSR column build: every goroutine resolves the per-handle type of the
// relationships of one hub source, in the same order, through one pinned
// snapshot. All of them live in ONE label shard, which is where concurrent
// builders walking edges in src order converge. Under the former exclusive
// shard mutex the goroutines convoy on that shard; with the shared lock they
// proceed together (rmp #3292).
func BenchmarkEdgeSideRead_LabelsByHandleAsOfParallel(b *testing.B) {
	const rels = 256
	g := New[string, float64](adjlist.Config{})
	hs := make([]uint64, rels)
	dsts := make([]graph.NodeID, rels)
	for i := range rels {
		d := "d" + strconv.Itoa(i)
		h, err := g.AddEdgeH("hub", d, 1)
		if err != nil {
			b.Fatalf("AddEdgeH: %v", err)
		}
		if err := g.SetEdgeLabelByHandle("hub", d, h, "KNOWS"); err != nil {
			b.Fatalf("SetEdgeLabelByHandle: %v", err)
		}
		hs[i] = h
		dsts[i], _ = g.adj.Mapper().Lookup(d)
	}
	src, _ := g.adj.Mapper().Lookup("hub")
	// Steady state, as in edgeSideFixture: the history is swept, so the read
	// measures the shard lock rather than a version walk.
	if err := g.ApplyAtomically(func() error { g.ReclaimNow(); return nil }); err != nil {
		b.Fatalf("ReclaimNow: %v", err)
	}
	if n := g.VersionCount(); n != 0 {
		b.Fatalf("fixture left %d live versions", n)
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		j := 0
		for pb.Next() {
			if out := g.EdgeLabelsByHandleIDAsOf(src, dsts[j], hs[j], snap); len(out) != 1 {
				b.Errorf("got %d labels, want 1", len(out))
				return
			}
			j++
			if j == rels {
				j = 0
			}
		}
	})
}
