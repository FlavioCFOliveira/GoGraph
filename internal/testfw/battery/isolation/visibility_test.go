package isolation_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// Visibility workload shape.
const (
	visCounters  = 6 // keys c<i> holding an increasing "cnt"
	visGroups    = 2 // groups of visGroupSize keys whose "bal" sum is constant
	visGroupSize = 4 // keys per group
	visGroupSum  = 1000
	visEdgeNodes = 4 // keys e<i> between which relationships are toggled
	visDeletable = 4 // keys d<i>, each deleted once
	visNever     = 3 // keys n<i>, never created
	visRelType   = "VIS"
)

// visRun is the shared state of the visibility workload: the engine and the
// committed model the writers publish to after each commit.
type visRun struct {
	g   *graphT
	ids map[string]uint64
	// committed[i] is the highest committed "cnt" of counter i.
	committed [visCounters]atomic.Int64
	// deleted[i] is set once the deletion of key d<i> committed.
	deleted [visDeletable]atomic.Bool
	// recent is the counter written last, for the reads biased to fresh keys.
	recent atomic.Int64
	// refused counts writers that gave up on a conflict or its wait budget.
	refused, reads atomic.Int64
}

func counterKey(i int) string  { return fmt.Sprintf("c%d", i) }
func groupKey(j, i int) string { return fmt.Sprintf("g%d-%d", j, i) }
func edgeKey(i int) string     { return fmt.Sprintf("e%d", i) }
func delKey(i int) string      { return fmt.Sprintf("d%d", i) }
func neverKey(i int) string    { return fmt.Sprintf("n%d", i) }

// setupVis creates every key of the workload in one transaction.
func setupVis(ctx context.Context, t *testing.T, r *rand.Rand, g *graphT) *visRun {
	t.Helper()
	v := &visRun{g: g, ids: map[string]uint64{}}
	err := g.Update(ctx, func(tx *txT) error {
		create := func(k, pk string, n int64) error {
			id, created, err := tx.CreateKeyedNode(ctx, k, nil, prop(pk, n))
			if err != nil || !created {
				return fmt.Errorf("create %q: created=%v: %w", k, created, err)
			}
			v.ids[k] = id
			return nil
		}
		for i := range visCounters {
			if err := create(counterKey(i), "cnt", 0); err != nil {
				return err
			}
		}
		for j := range visGroups {
			left := int64(visGroupSum)
			for i := range visGroupSize {
				n := left
				if i < visGroupSize-1 {
					n = int64(r.IntN(int(left) + 1))
				}
				left -= n
				if err := create(groupKey(j, i), "bal", n); err != nil {
					return err
				}
			}
		}
		for i := range visEdgeNodes {
			if err := create(edgeKey(i), "e", 0); err != nil {
				return err
			}
		}
		for i := range visDeletable {
			if err := create(delKey(i), "d", 0); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("set up the visibility keys: %v", err)
	}
	return v
}

// update runs fn in a bounded transaction; a refusal snapshot isolation allows
// is counted and reported as not committed.
func (v *visRun) update(ctx context.Context, fn func(tx *txT) error) (bool, error) {
	if err := v.g.Update(ctx, fn); err != nil {
		if retryable(err) {
			v.refused.Add(1)
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// txInt reads the int64 property key of key k inside tx.
func txInt(ctx context.Context, tx *txT, id uint64, key string) (int64, error) {
	n, ok, err := readInt(ctx, tx.View(), id, key)
	if err == nil && !ok {
		err = fmt.Errorf("node %d has no %q property", id, key)
	}
	return n, err
}

// increment adds one to a counter and publishes the committed value.
func (v *visRun) increment(ctx context.Context, r *rand.Rand) error {
	i := r.IntN(visCounters)
	id := v.ids[counterKey(i)]
	var next int64
	ok, err := v.update(ctx, func(tx *txT) error {
		n, err := txInt(ctx, tx, id, "cnt")
		if err != nil {
			return err
		}
		next = n + 1
		return tx.SetNodeProperty(ctx, id, "cnt", value.Int64Value(next))
	})
	if err != nil || !ok {
		return err
	}
	for {
		cur := v.committed[i].Load()
		if next <= cur || v.committed[i].CompareAndSwap(cur, next) {
			break
		}
	}
	v.recent.Store(int64(i))
	return nil
}

// transfer moves an amount between two keys of one group.
func (v *visRun) transfer(ctx context.Context, r *rand.Rand) error {
	j := r.IntN(visGroups)
	a, b := r.IntN(visGroupSize), r.IntN(visGroupSize-1)
	if b >= a {
		b++
	}
	ida, idb := v.ids[groupKey(j, a)], v.ids[groupKey(j, b)]
	amt := int64(testfw.IntBetween(r, 1, 50))
	_, err := v.update(ctx, func(tx *txT) error {
		na, err := txInt(ctx, tx, ida, "bal")
		if err != nil {
			return err
		}
		nb, err := txInt(ctx, tx, idb, "bal")
		if err != nil {
			return err
		}
		if err := tx.SetNodeProperty(ctx, ida, "bal", value.Int64Value(na-amt)); err != nil {
			return err
		}
		return tx.SetNodeProperty(ctx, idb, "bal", value.Int64Value(nb+amt))
	})
	return err
}

// toggle creates the relationship a->b when none exists, else deletes it.
func (v *visRun) toggle(ctx context.Context, r *rand.Rand) error {
	a, b := r.IntN(visEdgeNodes), r.IntN(visEdgeNodes-1)
	if b >= a {
		b++
	}
	ida, idb := v.ids[edgeKey(a)], v.ids[edgeKey(b)]
	_, err := v.update(ctx, func(tx *txT) error {
		rels, err := tx.View().RelsBetween(ctx, graph.NodeID(ida), graph.NodeID(idb))
		if err != nil {
			return err
		}
		if len(rels) == 0 {
			_, err := tx.CreateRel(ctx, ida, idb, visRelType, 0, nil)
			return err
		}
		for _, rel := range rels {
			if err := tx.DeleteRel(ctx, rel.Handle); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

// remove deletes a deletable key that is still live.
func (v *visRun) remove(ctx context.Context, r *rand.Rand) error {
	i := r.IntN(visDeletable)
	if v.deleted[i].Load() {
		return nil
	}
	k := delKey(i)
	ok, err := v.update(ctx, func(tx *txT) error {
		id, found, err := tx.NodeID(ctx, k)
		if err != nil || !found {
			return err
		}
		return tx.DetachDeleteNode(ctx, id)
	})
	if err == nil && ok {
		v.deleted[i].Store(true)
	}
	return err
}

// read captures committed expectations, opens a new snapshot and checks it:
// every counter at least its committed value, each group's sum, the two
// adjacency directions of every relationship, deleted keys absent, never
// created keys absent, and a repeated read unchanged.
func (v *visRun) read(ctx context.Context, r *rand.Rand) error {
	i := r.IntN(visCounters)
	if r.IntN(4) == 0 {
		i = int(v.recent.Load())
	}
	want := v.committed[i].Load()
	var gone [visDeletable]bool
	for d := range gone {
		gone[d] = v.deleted[d].Load()
	}
	s := v.g.BeginRead()
	defer v.g.EndRead(s)
	view, err := snapView(v.g, s)
	if err != nil {
		return err
	}
	v.reads.Add(1)
	cid := v.ids[counterKey(i)]
	got, ok, err := readInt(ctx, view, cid, "cnt")
	if err != nil {
		return err
	}
	if !ok || got < want {
		return fmt.Errorf("counter %d: a snapshot opened after commit %d was published reads %d (present=%t)", i, want, got, ok)
	}
	j := r.IntN(visGroups)
	var sum int64
	for k := range visGroupSize {
		n, ok, err := readInt(ctx, view, v.ids[groupKey(j, k)], "bal")
		if err != nil || !ok {
			return fmt.Errorf("group %d key %d: present=%t: %w", j, k, ok, err)
		}
		sum += n
	}
	if sum != visGroupSum {
		return fmt.Errorf("group %d sums to %d in one snapshot, want %d (a partial transfer is visible)", j, sum, visGroupSum)
	}
	if err := v.checkEdges(ctx, view); err != nil {
		return err
	}
	for d, del := range gone {
		_, found, err := view.NodeIDOf(ctx, delKey(d))
		if err != nil {
			return err
		}
		if del && found {
			return fmt.Errorf("key %s: deleted by a published commit, still found by a later snapshot", delKey(d))
		}
	}
	for n := range visNever {
		if _, found, err := view.NodeIDOf(ctx, neverKey(n)); err != nil || found {
			return fmt.Errorf("never-created key %s: found=%t: %w", neverKey(n), found, err)
		}
	}
	again, _, err := readInt(ctx, view, cid, "cnt")
	if err != nil {
		return err
	}
	if again != got {
		return fmt.Errorf("counter %d: read %d then %d in one snapshot", i, got, again)
	}
	return nil
}

// checkEdges requires every relationship among the edge nodes to appear in
// both adjacency directions of the snapshot, and nowhere else.
func (v *visRun) checkEdges(ctx context.Context, view *viewT) error {
	type pair struct{ src, dst graph.NodeID }
	out, in := map[pair]int{}, map[pair]int{}
	for i := range visEdgeNodes {
		id := graph.NodeID(v.ids[edgeKey(i)])
		from, err := view.RelsFrom(ctx, id)
		if err != nil {
			return err
		}
		for _, rel := range from {
			out[pair{rel.Source, rel.Target}]++
		}
		to, err := view.RelsTo(ctx, id)
		if err != nil {
			return err
		}
		for _, rel := range to {
			in[pair{rel.Source, rel.Target}]++
		}
	}
	for p, n := range out {
		if in[p] != n {
			return fmt.Errorf("relationship %d->%d: %d outgoing, %d incoming in one snapshot", p.src, p.dst, n, in[p])
		}
	}
	for p, n := range in {
		if out[p] != n {
			return fmt.Errorf("relationship %d->%d: %d incoming, %d outgoing in one snapshot", p.src, p.dst, n, out[p])
		}
	}
	return nil
}

// worker is the stress workload: half reads, half writes of the four kinds.
func (v *visRun) worker(ctx context.Context, gr *stress.Goroutine) error {
	r := gr.Rand
	for range gr.Ops {
		if stopping(ctx, gr) {
			return nil
		}
		var err error
		switch n := r.IntN(20); {
		case n < 10:
			err = v.read(ctx, r)
		case n < 14:
			err = v.increment(ctx, r)
		case n < 17:
			err = v.transfer(ctx, r)
		case n < 19:
			err = v.toggle(ctx, r)
		default:
			err = v.remove(ctx, r)
		}
		if err != nil {
			if stopping(ctx, gr) {
				return nil
			}
			return err
		}
	}
	return nil
}

// TestVisibility is the TestStressNRT analogue (see the package
// documentation for the checked properties).
func TestVisibility(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		s := storetest.Open[string, int64](t, env)
		v := setupVis(ctx, t, r, s.Graph())
		stress.Run(t, env, stress.Config{Workers: []stress.Worker{v.worker}, Ops: testfw.AtLeast(r, 160), Levels: stress.Levels(env)})
		if v.reads.Load() == 0 {
			t.Fatal("no read ran; the test checks nothing")
		}
		var commits int64
		for i := range v.committed {
			commits += v.committed[i].Load()
		}
		if commits == 0 {
			t.Fatal("no counter increment committed; the visibility check is vacuous")
		}
		t.Logf("reads %d, committed increments %d, refused writers %d", v.reads.Load(), commits, v.refused.Load())
		closeStore(ctx, t, s)
	})
}
