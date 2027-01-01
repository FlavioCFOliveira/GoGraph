package index_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// schemaEntity is the schema form of ent.
func schemaEntity(ent index.Entity) record.SchemaEntity {
	if ent == index.EntityRel {
		return record.SchemaRelationships
	}
	return record.SchemaNodes
}

// holders returns the entities of kind ent that carry token at s with their
// integer value of key, read record by record.
func holders(ctx context.Context, g *graphT, s mvcc.Snapshot, ent index.Entity, token, key uint32) (map[uint64]int64, error) {
	out := map[uint64]int64{}
	k := g.Kernel()
	pc := k.PropertyCursor()
	defer pc.Close()
	take := func(id uint64) error {
		found, err := pc.Find(key)
		if err != nil || !found {
			return err
		}
		v, err := pc.Value()
		out[id], _ = v.Int64()
		return err
	}
	if ent == index.EntityRel {
		rc := k.RelCursor()
		defer rc.Close()
		for rc.Scan(ctx, s, 0, 0); rc.Next(); {
			if rc.Type() != token {
				continue
			}
			if err := errors.Join(rc.Properties(pc), take(rc.ID())); err != nil {
				return nil, err
			}
		}
		return out, rc.Err()
	}
	nc := k.NodeCursor()
	defer nc.Close()
	for nc.Scan(ctx, s, 0, 0); nc.Next(); {
		has, err := nc.HasLabel(token)
		if err != nil {
			return nil, err
		}
		if !has {
			continue
		}
		if err := errors.Join(nc.Properties(pc), take(nc.ID())); err != nil {
			return nil, err
		}
	}
	return out, nc.Err()
}

// requireIndexHolds checks that the index on (token, key) of kind ent returns
// exactly the entities that hold the key at the newest snapshot.
func requireIndexHolds(ctx context.Context, t testing.TB, g *graphT, ent index.Entity, token, key uint32) int {
	t.Helper()
	rv, done := readView(t, g)
	defer done()
	s := rv.Snapshot()
	idx, ok := g.Kernel().FindIndex(s, ent, token, key)
	if !ok {
		t.Fatal("the index is not usable")
	}
	want, err := holders(ctx, g, s, ent, token, key)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uint64]int64{}
	sc := g.Kernel().IndexSeekCursor()
	defer sc.Close()
	for sc.SeekRange(ctx, s, idx, &index.Bound{Value: value.Int64Value(math.MinInt64)}, nil); sc.Next(); {
		got[sc.ID()] = want[sc.ID()]
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("the index returns %d entities, want the %d that hold the property", len(got), len(want))
	}
	return len(want)
}

// loadCarriers creates nodes nodes and as many self-loops, each with a distinct
// value of v; the ones pick selects carry X, the others Y. It returns their ids.
func loadCarriers(ctx context.Context, t testing.TB, g *graphT, nodes int, pick func(i int) bool) (nodeIDs, relIDs []uint64) {
	t.Helper()
	const batch = 500
	for from := 0; from < nodes; from += batch {
		var ns, rs []uint64
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			ns, rs = ns[:0], rs[:0]
			for i := from; i < min(from+batch, nodes); i++ {
				name := "Y"
				if pick(i) {
					name = "X"
				}
				v := []paged.Property{{Key: "v", Value: value.Int64Value(int64(i))}}
				n, err := tx.CreateNode(ctx, []string{name}, v)
				if err != nil {
					return err
				}
				rel, err := tx.CreateRel(ctx, n, n, name, 1, v)
				if err != nil {
					return err
				}
				ns, rs = append(ns, n), append(rs, rel)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		nodeIDs, relIDs = append(nodeIDs, ns...), append(relIDs, rs...)
	}
	return nodeIDs, relIDs
}

// Building an index, or validating a UNIQUE constraint, over a few carriers of
// a label or relationship type does not read the rest of the store (rmp #3583).
func TestIndexBuildReadsCarriers_3583(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	const entities, carriers = 4000, 5
	loadCarriers(ctx, t, g, entities, func(i int) bool { return i%(entities/carriers) == 7 })
	awaitPurge(ctx, t, g)
	tokens := func(ent index.Entity) (uint32, uint32) {
		kind := record.TokenLabel
		if ent == index.EntityRel {
			kind = record.TokenRelType
		}
		tok, _ := tokenID(ctx, t, g, kind, "X")
		key, _ := tokenID(ctx, t, g, record.TokenPropKey, "v")
		return tok, key
	}
	for _, ent := range []index.Entity{index.EntityNode, index.EntityRel} {
		for _, unique := range []bool{false, true} {
			name := fmt.Sprintf("x_%d_%v", ent, unique)
			pager := g.Components().Pager
			before := pager.Stats()
			var id uint32
			var err error
			if unique {
				id, err = g.CreateConstraint(ctx, paged.ConstraintSpec{Name: name, Token: "X", PropKey: "v", Entity: schemaEntity(ent), Kind: index.ConstraintUnique})
			} else {
				id, err = g.CreateIndex(ctx, paged.IndexSpec{Name: name, Token: "X", PropKey: "v", Entity: schemaEntity(ent), Kind: 2})
			}
			after := pager.Stats()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			// Reading every entity takes at least one access for each.
			if n := after.Hits + after.Faults - before.Hits - before.Faults; n >= entities/2 {
				t.Errorf("%s: building over %d of %d entities made %d page accesses", name, carriers, entities, n)
			}
			tok, key := tokens(ent)
			if n := requireIndexHolds(ctx, t, g, ent, tok, key); n != carriers {
				t.Errorf("%s: the index holds %d entities, want %d", name, n, carriers)
			}
			if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return tx.DropSchema(ctx, id) }); err != nil {
				t.Fatal(err)
			}
		}
	}
	closeStore(ctx, t, s)
}

// A UNIQUE constraint over a few carriers is refused exactly when two of them
// hold one value: a node that no longer carries the label, whose write was
// rolled back, or that lost the value does not count (rmp #3583).
func TestUniqueBuildSeesTheSameRows_3583(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	const entities = 400
	ids, _ := loadCarriers(ctx, t, g, entities, func(i int) bool { return i%8 == 0 }) // 50 carriers
	carrier := func() int { return 8 * r.IntN(entities/8) }
	spec := paged.ConstraintSpec{Name: "u", Token: "X", PropKey: "v", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}
	refused := 0
	for round := range testfw.AtLeast(r, 24) {
		a, b := carrier(), carrier()
		for a == b {
			b = carrier()
		}
		plain := a + 1 // a node without the label
		dup := value.Int64Value(int64(a))
		var change func(tx *paged.Tx[string, int64]) error
		want, rollback := false, false
		switch round % 6 {
		case 0: // two carriers with one value
			want = true
			change = func(tx *paged.Tx[string, int64]) error { return tx.SetNodeProperty(ctx, ids[b], "v", dup) }
		case 1: // likewise, rolled back
			rollback = true
			change = func(tx *paged.Tx[string, int64]) error { return tx.SetNodeProperty(ctx, ids[b], "v", dup) }
		case 2: // a node without the label repeats the value
			change = func(tx *paged.Tx[string, int64]) error { return tx.SetNodeProperty(ctx, ids[plain], "v", dup) }
		case 3: // it gains the label
			want = true
			change = func(tx *paged.Tx[string, int64]) error {
				_, err := tx.AddLabel(ctx, ids[plain], "X")
				return errors.Join(err, tx.SetNodeProperty(ctx, ids[plain], "v", dup))
			}
		case 4: // the second carrier loses the label in the same transaction
			change = func(tx *paged.Tx[string, int64]) error {
				_, err := tx.RemoveLabel(ctx, ids[b], "X")
				return errors.Join(err, tx.SetNodeProperty(ctx, ids[b], "v", dup))
			}
		default: // it loses the value
			change = func(tx *paged.Tx[string, int64]) error {
				_, err := tx.RemoveNodeProperty(ctx, ids[a], "v")
				return errors.Join(err, tx.SetNodeProperty(ctx, ids[b], "v", dup))
			}
		}
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := change(tx); err != nil {
			t.Fatal(err)
		}
		if rollback {
			err = tx.Rollback(ctx)
		} else {
			err = tx.Commit(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		id, err := g.CreateConstraint(ctx, spec)
		switch {
		case want && !errors.Is(err, index.ErrConstraintViolation):
			t.Fatalf("round %d (case %d): CreateConstraint = %v, want a violation", round, round%6, err)
		case !want && err != nil:
			t.Fatalf("round %d (case %d): CreateConstraint: %v", round, round%6, err)
		case want:
			refused++
			requireNoConstraint(ctx, t, g, &spec)
		default:
			if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return tx.DropSchema(ctx, id) }); err != nil {
				t.Fatal(err)
			}
		}
		// Back to one value per node and the label on every eighth.
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			for _, i := range []int{a, b, plain} {
				if err := tx.SetNodeProperty(ctx, ids[i], "v", value.Int64Value(int64(i))); err != nil {
					return err
				}
				var err error
				if i == plain {
					_, err = tx.RemoveLabel(ctx, ids[i], "X")
				} else {
					_, err = tx.AddLabel(ctx, ids[i], "X")
				}
				if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if refused == 0 {
		t.Fatal("no round had a violation")
	}
	closeStore(ctx, t, s)
}

// An index, or a UNIQUE constraint, built while writers give and take the label,
// create, change and delete holds exactly the entities that hold the property
// (rmp #3583). The store's epilogue checks the stored entries too.
func TestIndexBuildBesideLabelWriters_3583(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	const entities, writers = 3600, 3
	nodes, rels := loadCarriers(ctx, t, g, entities, func(i int) bool { return i%3 == 0 }) // more than one batch
	var (
		wg     sync.WaitGroup
		stop   = make(chan struct{})
		writes atomic.Int64
		fresh  atomic.Int64 // values never repeat, so UNIQUE holds
	)
	fresh.Store(entities)
	for w := range writers {
		wr := env.Fork()
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := churn(ctx, g, wr, nodes, rels, w, writers, &fresh); err != nil {
					t.Errorf("writer %d: %v", w, err)
					return
				}
				writes.Add(1)
			}
		})
	}
	during := int64(0)
	rounds := testfw.AtLeast(r, 6)
	for round := range rounds {
		name := fmt.Sprintf("x%d", round)
		ent := index.EntityNode
		if round%2 == 1 {
			ent = index.EntityRel
		}
		before := writes.Load()
		var id uint32
		var err error
		if r.IntN(2) == 0 {
			id, err = g.CreateConstraint(ctx, paged.ConstraintSpec{Name: name, Token: "X", PropKey: "v", Entity: schemaEntity(ent), Kind: index.ConstraintUnique})
		} else {
			id, err = g.CreateIndex(ctx, paged.IndexSpec{Name: name, Token: "X", PropKey: "v", Entity: schemaEntity(ent), Kind: 2})
		}
		if err != nil {
			t.Errorf("round %d: %v", round, err)
			break
		}
		during += writes.Load() - before
		kind := record.TokenLabel
		if ent == index.EntityRel {
			kind = record.TokenRelType
		}
		tok, _ := tokenID(ctx, t, g, kind, "X")
		key, _ := tokenID(ctx, t, g, record.TokenPropKey, "v")
		requireIndexHolds(ctx, t, g, ent, tok, key)
		if round >= rounds-2 {
			continue // left to the epilogue's check of the stored entries
		}
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return tx.DropSchema(ctx, id) }); err != nil {
			t.Errorf("drop: %v", err)
			break
		}
	}
	close(stop)
	wg.Wait()
	if during == 0 {
		t.Error("no write committed while an index was built")
	}
	closeStore(ctx, t, s)
}

// churn commits one random change of writer w's own nodes and relationships,
// those whose position is w modulo writers.
func churn(ctx context.Context, g *graphT, r *rand.Rand, nodes, rels []uint64, w, writers int, fresh *atomic.Int64) error {
	i := w + writers*r.IntN(len(nodes)/writers)
	op, abort := r.IntN(5), r.IntN(5) == 0
	errAbort := errors.New("rolled back on purpose")
	err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		n := nodes[i]
		v := []paged.Property{{Key: "v", Value: value.Int64Value(fresh.Add(1))}}
		var err error
		switch op {
		case 0:
			_, err = tx.AddLabel(ctx, n, "X")
		case 1:
			_, err = tx.RemoveLabel(ctx, n, "X")
		case 2:
			err = tx.SetNodeProperty(ctx, n, "v", v[0].Value)
		case 3:
			if _, err = tx.CreateNode(ctx, []string{"X"}, v); err == nil {
				_, err = tx.CreateRel(ctx, n, n, "X", 1, v)
			}
		default:
			if err = tx.DeleteRel(ctx, rels[i]); errors.Is(err, paged.ErrRelNotFound) {
				err = nil // deleted before
			}
		}
		if err == nil && abort {
			return errAbort
		}
		return err
	})
	if errors.Is(err, errAbort) {
		return nil
	}
	return err
}
