package paged_test

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// rel4178 is a relationship of type R.
type rel4178 struct{ src, dst uint64 }

// awaitPurged4178 waits until purge has done all it can: it changes node pages too.
func awaitPurged4178(t *testing.T, g *paged.Graph[int, float64]) {
	t.Helper()
	p := g.Components().Purger
	start := p.Stats().Passes
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		p.Notify()
		if st := p.Stats(); st.History == 0 && st.Passes > start+2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("purge does not end: %+v", p.Stats())
		}
	}
}

// checkCounts4178 compares every D and T counter of the labels and type R with a scan of the graph,
// at the snapshot of tx, and returns the sum of the counters.
func checkCounts4178(t *testing.T, tx *paged.Tx[int, float64], g *paged.Graph[int, float64], labels []string, rels []rel4178) int64 {
	t.Helper()
	ctx := t.Context()
	token := func(kind record.TokenKind, name string) uint32 {
		id, ok, err := g.Tokens().Lookup(ctx, kind, name)
		if err != nil || !ok {
			t.Fatalf("token %s: %v %v", name, ok, err)
		}
		return id
	}
	rt := token(record.TokenRelType, "R")
	ids := make(map[string]uint32)
	for _, l := range labels {
		ids[l] = token(record.TokenLabel, l)
	}
	want := map[count.Key]int64{}
	for _, l := range labels {
		want[count.DegreeSumKey(ids[l], rt, count.DirOut)] = 0
		want[count.DegreeSumKey(ids[l], rt, count.DirIn)] = 0
		for _, m := range labels {
			want[count.TripleKey(ids[l], rt, ids[m])] = 0
		}
	}
	of := map[uint64][]string{}
	labelsOf := func(id uint64) []string {
		if ls, ok := of[id]; ok {
			return ls
		}
		ls, err := tx.View().NodeLabelsOf(ctx, graph.NodeID(id))
		if err != nil {
			t.Fatal(err)
		}
		ls = slices.DeleteFunc(ls, func(l string) bool { return !slices.Contains(labels, l) })
		of[id] = ls
		return ls
	}
	for _, r := range rels {
		for _, a := range labelsOf(r.src) {
			want[count.DegreeSumKey(ids[a], rt, count.DirOut)]++
			for _, b := range labelsOf(r.dst) {
				want[count.TripleKey(ids[a], rt, ids[b])]++
			}
		}
		for _, b := range labelsOf(r.dst) {
			want[count.DegreeSumKey(ids[b], rt, count.DirIn)]++
		}
	}
	sum := int64(0)
	for k, n := range want {
		got, exact, err := g.Components().Counts.Count(ctx, k, tx.StartTS(), tx.CountDeltas())
		if err != nil {
			t.Fatal(err)
		}
		if exact && got != n {
			t.Errorf("counter %v is %d at %d, the graph has %d", k, got, tx.StartTS(), n)
		}
		sum += n
	}
	return sum
}

// TestRelabelReadsANeighbourOnce_4178: a change of the labels of a node reads each neighbour once
// when nobody changes them, for a node with its relationships inside and apart, and for several
// relationships to one neighbour. A neighbour whose page changed is read again.
func TestRelabelReadsANeighbourOnce_4178(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	for _, n := range []int{1, 60, 600} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			g := openSkewGraph(t)
			defer func() {
				if err := g.Close(ctx); err != nil {
					t.Error(err)
				}
			}()
			reads := map[uint64]int{}
			paged.SetCountReadForTest(g.Components(), func(id uint64) { reads[id]++ }) // one goroutine writes
			var hub uint64
			var nbs []uint64
			var rels []rel4178
			if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) (err error) {
				nbs, rels = nbs[:0], rels[:0]
				if hub, err = tx.CreateNode(ctx, []string{"H"}, nil); err != nil {
					return err
				}
				for i := range n {
					nb, err := tx.CreateNode(ctx, []string{"N", fmt.Sprint("M", i%2)}, nil)
					if err != nil {
						return err
					}
					nbs = append(nbs, nb)
					for j := range 1 + i%3 {
						r := rel4178{hub, nb}
						if j == 1 {
							r = rel4178{nb, hub}
						}
						if _, err := tx.CreateRel(ctx, r.src, r.dst, "R", 0, nil); err != nil {
							return err
						}
						rels = append(rels, r)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			awaitPurged4178(t, g)
			clear(reads)
			relabel := func(meanwhile func()) {
				t.Helper()
				tx := beginOrFatal(t, g)
				if _, err := tx.AddLabel(ctx, hub, "L"); err != nil {
					t.Fatal(err)
				}
				if meanwhile != nil {
					meanwhile()
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			relabel(nil)
			total := 0
			for _, k := range reads {
				total += k
			}
			if total != n || len(reads) != n {
				t.Errorf("%d reads of %d neighbours, want one of each of the %d", total, len(reads), n)
			}
			check := func() {
				t.Helper()
				tx := beginOrFatal(t, g)
				defer func() { _ = tx.Rollback(ctx) }() // read only
				if checkCounts4178(t, tx, g, []string{"H", "L", "N", "M0"}, rels) == 0 {
					t.Error("no counter: the test shows nothing")
				}
			}
			check()

			// A neighbour gets a property, not a label, between the write and the commit.
			if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
				_, err := tx.RemoveLabel(ctx, hub, "L")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			awaitPurged4178(t, g)
			clear(reads)
			relabel(func() {
				if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
					return tx.SetNodeProperty(ctx, nbs[0], "p", lpg.Int64Value(1))
				}); err != nil {
					t.Fatal(err)
				}
			})
			if reads[nbs[0]] != 2 {
				t.Errorf("the neighbour that was written meanwhile was read %d times, want 2", reads[nbs[0]])
			}
			check()
		})
	}
}

// TestConcurrentRelabelsKeepTheCounters_4178: goroutines relabel the nodes of a small graph, so both ends
// of a relationship often change at once. At every snapshot looked at, and at the end, each D
// and T counter is that of a scan.
func TestConcurrentRelabelsKeepTheCounters_4178(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	g := openSkewGraph(t)
	labels := []string{"A", "B", "C"}
	r := env.Rand()
	var ids []uint64
	var rels []rel4178
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		ids, rels = ids[:0], rels[:0]
		for i := range 24 {
			id, err := tx.CreateNode(ctx, labels[:i%4], nil)
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		for range 80 {
			e := rel4178{ids[r.IntN(len(ids))], ids[r.IntN(len(ids))]}
			if _, err := tx.CreateRel(ctx, e.src, e.dst, "R", 0, nil); err != nil {
				return err
			}
			rels = append(rels, e)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const writers, writes = 6, 120
	type op struct {
		id    uint64
		label string
		add   bool
		prop  bool
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	committed, refused := 0, 0
	for range writers {
		ops := make([]op, writes)
		for i := range ops {
			ops[i] = op{ids[r.IntN(len(ids))], labels[r.IntN(len(labels))], r.IntN(2) == 0, r.IntN(5) == 0}
		}
		wg.Go(func() {
			for i := 0; i+1 < len(ops); i += 2 {
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				for _, o := range ops[i : i+2] {
					switch {
					case o.prop:
						err = tx.SetNodeProperty(ctx, o.id, "p", lpg.StringValue(o.label))
					case o.add:
						_, err = tx.AddLabel(ctx, o.id, o.label)
					default:
						_, err = tx.RemoveLabel(ctx, o.id, o.label)
					}
					if err != nil {
						break
					}
				}
				if err == nil {
					err = tx.Commit(ctx)
				} else {
					_ = tx.Rollback(ctx) // err is ruled on below
				}
				mu.Lock()
				if err == nil {
					committed++
				} else {
					refused++
				}
				mu.Unlock()
				if err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
					t.Error(err)
					return
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for looking := true; looking; {
		select {
		case <-done:
			looking = false
		default:
		}
		tx := beginOrFatal(t, g)
		checkCounts4178(t, tx, g, labels, rels)
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d commits, %d refused", committed, refused)
	if committed < writers*writes/20 {
		t.Errorf("only %d commits", committed)
	}
	if t.Failed() {
		return
	}
	if err := g.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestRelabelBetweenReadAndInsert_4178: a node with its relationships in a tree of their own gets another
// label, committed, after a transaction read its labels for a new relationship and before it
// writes that relationship. Nothing but the check of the reads at commit can see it: the insert claims no
// node, and the relabel met no relationship. The transaction is refused.
func TestRelabelBetweenReadAndInsert_4178(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openSkewGraph(t)
	defer func() {
		if err := g.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	var atRead func(id uint64)
	paged.SetCountReadForTest(g.Components(), func(id uint64) {
		if f := atRead; f != nil {
			f(id)
		}
	})
	hub, last := openDenseHub(t, g)
	awaitPurged4178(t, g)
	tx := beginOrFatal(t, g)
	done := false
	atRead = func(id uint64) {
		if id != last {
			return
		}
		atRead = nil
		if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error { _, err := tx.AddLabel(ctx, hub, "Late"); return err }); err != nil {
			t.Error(err)
		}
		done = true
	}
	_, err := tx.CreateRel(ctx, hub, last, "R", 0, nil)
	if err == nil {
		err = tx.Commit(ctx)
	} else {
		_ = tx.Rollback(ctx) // err is ruled on below
	}
	if !done {
		t.Fatal("the second node was not read: the relabel never came between")
	}
	if !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("the transaction ended with %v, want a serialization conflict", err)
	}
}
