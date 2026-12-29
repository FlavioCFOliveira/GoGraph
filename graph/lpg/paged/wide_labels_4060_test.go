package paged_test

// Label counters of nodes with many labels (rmp #4060). D and T leave a node with more than
// count.WideLabels labels out, and a counter that misses one declines. Every exact answer is
// compared with a scan at the same snapshot that shares no code with the counters.
//
// Layer: short; soak runs longer workloads.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pool4060 is the number of labels the tests draw from; types4060 that of types. A few nodes
// get many4060 labels.
const (
	pool4060  = 36
	many4060  = 1000
	types4060 = 2
)

func label4060(i int) string { return fmt.Sprintf("L%02d", i) }

func labels4060(from, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = label4060(from + i)
	}
	return out
}

// truth4060 is what a scan of one snapshot counts for the labels of interest.
type truth4060 struct {
	nodes, wide map[uint32]int64 // per label; count.AnyLabel for all
	rels        map[[3]uint32]int64
}

func scan4060(ctx context.Context, g *paged.Graph[int, int64], s mvcc.Snapshot, of []uint32) (*truth4060, error) {
	k := g.Components().Kernel
	tr := &truth4060{nodes: map[uint32]int64{}, wide: map[uint32]int64{}, rels: map[[3]uint32]int64{}}
	labels := map[uint64][]uint32{}
	nc := k.NodeCursor()
	defer nc.Close()
	for nc.Scan(ctx, s, 0, 0); nc.Next(); {
		ls, err := nc.Labels(nil)
		if err != nil {
			return nil, err
		}
		wide := len(ls) > 32
		ls = slices.DeleteFunc(ls, func(l uint32) bool { return !slices.Contains(of, l) })
		labels[nc.ID()] = append(ls, count.AnyLabel)
		for _, l := range labels[nc.ID()] {
			tr.nodes[l]++
			if wide {
				tr.wide[l]++
			}
		}
	}
	if err := nc.Err(); err != nil {
		return nil, err
	}
	rc := k.RelCursor()
	defer rc.Close()
	for rc.Scan(ctx, s, 0, 0); rc.Next(); {
		for _, t := range []uint32{rc.Type(), count.AnyType} {
			for _, a := range labels[rc.Source()] {
				for _, b := range labels[rc.Target()] {
					tr.rels[[3]uint32{a, t, b}]++
				}
			}
		}
	}
	return tr, rc.Err()
}

// tokens4060 returns the ids of the labels and types in use, with the wildcard of each.
func tokens4060(ctx context.Context, g *paged.Graph[int, int64]) (labels, types []uint32, err error) {
	labels, types = []uint32{count.AnyLabel}, []uint32{count.AnyType}
	for _, i := range []int{0, 1, 2, 3, 30, 31, 32, 33, 34, 35, 36, many4060 - 1} {
		id, ok, err := g.Components().Tokens.Lookup(ctx, record.TokenLabel, label4060(i))
		if err != nil {
			return nil, nil, err
		}
		if ok {
			labels = append(labels, id)
		}
	}
	for i := range types4060 {
		id, ok, err := g.Components().Tokens.Lookup(ctx, record.TokenRelType, fmt.Sprintf("T%d", i))
		if err != nil {
			return nil, nil, err
		}
		if ok {
			types = append(types, id)
		}
	}
	return labels, types, nil
}

// answers4060 counts the answers a comparison saw.
type answers4060 struct{ exact, declined atomic.Int64 }

// check4060 compares the counters at s, own's changes included, with a scan. A counter may
// decline only when a wide node carries one of its labels.
func check4060(ctx context.Context, g *paged.Graph[int, int64], s mvcc.Snapshot, own *count.TxDeltas, n *answers4060) error {
	labels, types, err := tokens4060(ctx, g)
	if err != nil {
		return err
	}
	tr, err := scan4060(ctx, g, s, labels)
	if err != nil {
		return err
	}
	cc := g.Components().Kernel.Counts(s, own)
	for _, a := range labels {
		if got, exact, err := cc.Nodes(ctx, a); err != nil || !exact || got != tr.nodes[a] {
			return fmt.Errorf("nodes of label %d at %d: %d, %v, %v, want %d", a, s.StartTS, got, exact, err, tr.nodes[a]) //nolint:errorlint // err is nil when only the count is wrong
		}
		if got, exact, err := cc.Count(ctx, count.WideKey(a)); err != nil || !exact || got != tr.wide[a] {
			return fmt.Errorf("wide nodes of label %d at %d: %d, %v, %v, want %d", a, s.StartTS, got, exact, err, tr.wide[a]) //nolint:errorlint // err is nil when only the count is wrong
		}
		for _, b := range labels {
			wide := a != count.AnyLabel && tr.wide[a] > 0 || b != count.AnyLabel && tr.wide[b] > 0
			for _, t := range types {
				got, exact, err := cc.Relationships(ctx, a, t, b)
				want := tr.rels[[3]uint32{a, t, b}]
				if err != nil || exact == wide || exact && got != want {
					return fmt.Errorf("relationships (%d)-[%d]->(%d) at %d: %d, %v, %v, want %d; wide %v", a, t, b, s.StartTS, got, exact, err, want, wide) //nolint:errorlint // err is nil when only the count is wrong
				}
				if exact {
					n.exact.Add(1)
				} else {
					n.declined.Add(1)
				}
			}
		}
	}
	return nil
}

// work4060 makes one random change. nodes are the ids that may exist; it returns them with
// what it created. A refusal with a conflict is the caller's.
func work4060(ctx context.Context, r *rand.Rand, tx *paged.Tx[int, int64], nodes []uint64) ([]uint64, error) {
	pick := func() uint64 { return nodes[r.IntN(len(nodes))] }
	gone := func(err error) error { // the node or relationship is not there: nothing changed
		if errors.Is(err, paged.ErrNodeNotFound) || errors.Is(err, paged.ErrRelNotFound) {
			return nil
		}
		return err
	}
	switch op := r.IntN(12); {
	case len(nodes) < 4 || op == 0:
		n := testfw.Pick(r, []int{0, 1, 3, 31, 32, 33, pool4060, many4060})
		id, err := tx.CreateNode(ctx, labels4060(r.IntN(max(pool4060-n, 0)+1), n), nil)
		return append(nodes, id), err
	case op < 5:
		_, err := tx.CreateRel(ctx, pick(), pick(), fmt.Sprintf("T%d", r.IntN(types4060)), 1, nil)
		return nodes, gone(err)
	case op < 7: // to and over the limit in one step
		n := testfw.Pick(r, []int{2, 31, 33, pool4060})
		_, err := tx.AddLabels(ctx, pick(), labels4060(r.IntN(pool4060-n+1), n))
		return nodes, gone(err)
	case op < 9:
		_, err := tx.AddLabel(ctx, pick(), label4060(r.IntN(pool4060)))
		return nodes, gone(err)
	case op < 11:
		id, from := pick(), r.IntN(pool4060)
		if r.IntN(2) == 0 { // to and under the limit in one step
			n := testfw.Pick(r, []int{2, 6, 33, pool4060})
			_, err := tx.RemoveLabels(ctx, id, labels4060(r.IntN(pool4060-n+1), n))
			return nodes, gone(err)
		}
		for i := range testfw.Pick(r, []int{1, 2, 6}) {
			if _, err := tx.RemoveLabel(ctx, id, label4060((from+i)%pool4060)); err != nil {
				return nodes, gone(err)
			}
		}
		return nodes, nil
	default:
		return nodes, gone(tx.DetachDeleteNode(ctx, pick()))
	}
}

// narrow4060 takes labels from node id until it is narrow, or deletes it when it has very many.
func narrow4060(ctx context.Context, tx *paged.Tx[int, int64], id uint64) error {
	nc := tx.View().PagedKernel().NodeCursor()
	defer nc.Close()
	ok, err := nc.Single(ctx, tx.Snapshot(), id)
	switch {
	case err != nil || !ok || nc.LabelCount() <= 32:
		return err
	case nc.LabelCount() > pool4060:
		return tx.DetachDeleteNode(ctx, id)
	}
	for i := range 4 {
		if _, err := tx.RemoveLabel(ctx, id, label4060(10+i)); err != nil {
			return err
		}
	}
	return nil
}

// TestWideLabels_RandomWork drives random changes, rollbacks, checkpoints, closes and
// crashes over nodes on both sides of the limit. The counters are compared inside each
// transaction, after it, and again at the old snapshots that are still open.
func TestWideLabels_RandomWork(t *testing.T) {
	env := testfw.Begin(t)
	ctx, r := t.Context(), env.Rand()
	s := storetest.Open[int, int64](t, env)
	txs := 40
	if testfw.Layer() >= testfw.Soak {
		txs = 600
	}
	var n answers4060
	var nodes []uint64
	old := make([]*paged.Tx[int, int64], 0, txs)
	drop := func() {
		for _, tx := range old {
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
		old = nil
	}
	crossed, crashes := 0, 0
	for i := range txs {
		g := s.Graph()
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		mine := slices.Clone(nodes)
		if r.IntN(3) == 0 { // a time without wide nodes, so that the counters answer
			for _, id := range nodes {
				if err := narrow4060(ctx, tx, id); err != nil {
					t.Fatal(err)
				}
			}
		}
		for range 1 + r.IntN(6) {
			if mine, err = work4060(ctx, r, tx, mine); err != nil {
				t.Fatalf("transaction %d: %v", i, err)
			}
		}
		if err := check4060(ctx, g, tx.Snapshot(), tx.CountDeltas(), &n); err != nil {
			t.Fatalf("in transaction %d: %v", i, err)
		}
		if tx.CountDeltas().Get(count.WideKey(count.AnyLabel)) != 0 {
			crossed++
		}
		if r.IntN(4) == 0 {
			err = tx.Rollback(ctx)
		} else if err = tx.Commit(ctx); err == nil {
			nodes = mine
		}
		if err != nil {
			t.Fatalf("end of transaction %d: %v", i, err)
		}
		rd, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		old = append(old, rd)
		if r.IntN(3) == 0 {
			if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
		}
		for _, rd := range old {
			if err := check4060(ctx, g, rd.Snapshot(), nil, &n); err != nil {
				t.Fatalf("after transaction %d: %v", i, err)
			}
		}
		if len(old) == 4 {
			drop()
		}
		if r.IntN(8) == 0 {
			drop()
			crashes++
			if r.IntN(3) == 0 {
				if err := s.Close(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				s.Crash(storetest.CrashProcess)
			}
			if err := s.Reopen(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	drop()
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if n.exact.Load() == 0 || n.declined.Load() == 0 || crossed == 0 || crashes == 0 {
		t.Errorf("%d exact answers, %d declined, %d crossings, %d reopens: a case is missing", n.exact.Load(), n.declined.Load(), crossed, crashes)
	}
	t.Logf("%d exact answers, %d declined, %d crossings, %d reopens", n.exact.Load(), n.declined.Load(), crossed, crashes)
}

// TestWideLabels_Concurrent: writers relabel and connect the same few nodes, one of them
// with a dense adjacency, while readers compare the counters with a scan of their snapshot.
func TestWideLabels_Concurrent(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	s := storetest.Open[int, int64](t, env)
	g := s.Graph()
	var nodes []uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		nodes = nodes[:0]
		for i := range 6 {
			id, err := tx.CreateNode(ctx, labels4060(i, 30), nil)
			if err != nil {
				return err
			}
			nodes = append(nodes, id)
		}
		for i := range 300 {
			if _, err := tx.CreateRel(ctx, nodes[0], nodes[1+i%5], "T0", 1, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	txs := 60
	if testfw.Layer() >= testfw.Soak {
		txs = 2000
	}
	var n answers4060
	var commits, conflicts atomic.Int64
	var writers, readers sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		r := env.Fork()
		writers.Go(func() {
			for range txs {
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				for range 2 {
					id, l := nodes[r.IntN(len(nodes))], r.IntN(pool4060)
					switch r.IntN(4) {
					case 0:
						_, err = tx.AddLabels(ctx, id, labels4060(l%4, 33))
					case 1:
						for i := 0; i < 8 && err == nil; i++ {
							_, err = tx.RemoveLabel(ctx, id, label4060((l+i)%pool4060))
						}
					default:
						_, err = tx.CreateRel(ctx, nodes[0], id, "T1", 1, nil)
					}
					if err != nil {
						break
					}
				}
				if err != nil {
					err = errors.Join(err, tx.Rollback(ctx))
				} else {
					err = tx.Commit(ctx)
				}
				switch {
				case err == nil:
					commits.Add(1)
				case errors.Is(err, mvcc.ErrSerializationConflict):
					conflicts.Add(1)
				default:
					t.Error(err)
					return
				}
			}
		})
	}
	for range 2 {
		readers.Go(func() {
			for {
				tx, err := g.Begin(ctx)
				if err == nil {
					err = errors.Join(check4060(ctx, g, tx.Snapshot(), nil, &n), tx.Rollback(ctx))
				}
				if err != nil {
					t.Error(err)
					return
				}
				select {
				case <-done:
					return
				default:
				}
			}
		})
	}
	writers.Wait()
	close(done)
	readers.Wait()
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if commits.Load() == 0 || n.declined.Load() == 0 || n.exact.Load() == 0 {
		t.Errorf("%d commits, %d exact answers, %d declined: a case is missing", commits.Load(), n.exact.Load(), n.declined.Load())
	}
	t.Logf("%d commits, %d conflicts, %d exact answers, %d declined", commits.Load(), conflicts.Load(), n.exact.Load(), n.declined.Load())
}

// TestWideLabels_CrossingAgainstCreate: one transaction takes a node over the limit, or back,
// while another connects the node. Exactly one of them commits, whatever the order, and the
// counters equal a scan before and after.
func TestWideLabels_CrossingAgainstCreate(t *testing.T) {
	testfw.Begin(t)
	for _, up := range []bool{true, false} {
		for _, dense := range []bool{false, true} {
			for _, createFirst := range []bool{false, true} {
				t.Run(fmt.Sprintf("up=%v/dense=%v/createFirst=%v", up, dense, createFirst), func(t *testing.T) {
					env := testfw.Begin(t)
					ctx := t.Context()
					s := storetest.Open[int, int64](t, env)
					g := s.Graph()
					from := 33
					if up {
						from = 32
					}
					var hub, leaf uint64
					if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
						if hub, err = tx.CreateNode(ctx, labels4060(0, from), nil); err != nil {
							return err
						}
						if leaf, err = tx.CreateNode(ctx, labels4060(30, 4), nil); err != nil {
							return err
						}
						for range map[bool]int{false: 1, true: 300}[dense] {
							if _, err = tx.CreateRel(ctx, hub, leaf, "T0", 1, nil); err != nil {
								return err
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					var n answers4060
					txs := [3]*paged.Tx[int, int64]{}
					for i := range txs {
						var err error
						if txs[i], err = g.Begin(ctx); err != nil {
							t.Fatal(err)
						}
					}
					relabel, create, old := txs[0], txs[1], txs[2]
					steps := []func() error{
						func() (err error) {
							if up {
								_, err = relabel.AddLabel(ctx, hub, label4060(33))
							} else {
								_, err = relabel.RemoveLabel(ctx, hub, label4060(0))
							}
							return err
						},
						func() error { _, err := create.CreateRel(ctx, hub, leaf, "T1", 1, nil); return err },
					}
					if createFirst {
						slices.Reverse(steps)
					}
					for _, step := range steps {
						if err := step(); err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
							t.Fatal(err)
						}
					}
					ok := 0
					for _, tx := range txs[:2] {
						switch err := tx.Commit(ctx); {
						case err == nil:
							ok++
						case !errors.Is(err, mvcc.ErrSerializationConflict):
							t.Fatal(err)
						}
					}
					if ok != 1 {
						t.Fatalf("%d of the two transactions committed, want 1", ok)
					}
					now, err := g.Begin(ctx)
					if err != nil {
						t.Fatal(err)
					}
					for _, tx := range []*paged.Tx[int, int64]{old, now} {
						if err := errors.Join(check4060(ctx, g, tx.Snapshot(), nil, &n), tx.Rollback(ctx)); err != nil {
							t.Error(err)
						}
					}
					if err := s.Close(ctx); err != nil {
						t.Error(err)
					}
				})
			}
		}
	}
}

// TestWideLabels_OnlyWideNodesTouchTheirCounters: the WIDE counters stay out of every write
// that leaves the nodes narrow, and a change of one label of a wide node touches that label.
func TestWideLabels_OnlyWideNodesTouchTheirCounters(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	pg, _ := openPanicFamily(t, nil)
	wide := func(tx *paged.Tx[int, int64]) (n int) {
		for _, d := range tx.CountDeltas().AppendWAL(nil) {
			if count.KeyFromBytes(d.Key).Kind() == count.CounterWide {
				n++
			}
		}
		return n
	}
	var id uint64
	for _, tc := range []struct {
		name string
		do   func(tx *paged.Tx[int, int64]) error
		want int
	}{
		{"create with 32", func(tx *paged.Tx[int, int64]) (err error) {
			id, err = tx.CreateNode(ctx, labels4060(0, 32), nil)
			return err
		}, 0},
		{"connect", func(tx *paged.Tx[int, int64]) error { _, err := tx.CreateRel(ctx, id, id, "T0", 1, nil); return err }, 0},
		{"to 33", func(tx *paged.Tx[int, int64]) error { _, err := tx.AddLabel(ctx, id, label4060(32)); return err }, 34},
		{"connect a wide node", func(tx *paged.Tx[int, int64]) error { _, err := tx.CreateRel(ctx, id, id, "T0", 1, nil); return err }, 0},
		{"to 34", func(tx *paged.Tx[int, int64]) error { _, err := tx.AddLabel(ctx, id, label4060(33)); return err }, 1},
		{"back to 32", func(tx *paged.Tx[int, int64]) error {
			for i := range 2 {
				if _, err := tx.RemoveLabel(ctx, id, label4060(i)); err != nil {
					return err
				}
			}
			return nil
		}, 35},
		{"delete", func(tx *paged.Tx[int, int64]) error { return tx.DetachDeleteNode(ctx, id) }, 0},
	} {
		got := 0
		if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			err := tc.do(tx)
			got = wide(tx)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: %d WIDE counters changed, want %d", tc.name, got, tc.want)
		}
	}
}
