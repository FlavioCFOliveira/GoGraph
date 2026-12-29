package paged

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// openGraph3583 opens an in-memory store closed with t.
func openGraph3583(tb testing.TB) *Graph[int, int64] {
	tb.Helper()
	g, err := OpenInMemory(context.Background(), Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, nil)
	if err != nil {
		tb.Fatalf("open: %v", err)
	}
	tb.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			tb.Errorf("close: %v", err)
		}
	})
	return g
}

// scans3583 returns what both ways of a build's scan give for pd at s: the
// scan of every entity, the scan of the token index in one call, and that scan
// in calls of limit carriers.
func scans3583(tb testing.TB, g *Graph[int, int64], pd index.PropDef, s mvcc.Snapshot, from, to uint64, limit int) (all, carriers, batched string) {
	tb.Helper()
	ctx := context.Background()
	var out []string
	add := func(id uint64, v value.PropertyValue) error {
		out = append(out, fmt.Sprintf("%d=%v", id, v))
		return nil
	}
	take := func(err error) string {
		tb.Helper()
		if err != nil {
			tb.Fatalf("scan: %v", err)
		}
		r := fmt.Sprint(out)
		out = nil
		return r
	}
	all = take(g.scanEntities(ctx, pd, s, from, to, add))
	next, err := g.scanCarriers(ctx, pd, s, from, to, 0, add)
	if carriers = take(err); next != to {
		tb.Fatalf("a scan without a limit resumes at %d, want %d", next, to)
	}
	hw := to
	if hw == 0 {
		hw = max(g.c.Kernel.NodeIDHighWater(), g.c.RelIDs.HighWater())
	}
	for from < hw {
		next, err := g.scanCarriers(ctx, pd, s, from, hw, limit, add)
		if err != nil || next <= from || next > hw {
			tb.Fatalf("a batch from %d to %d resumes at %d, %v", from, hw, next, err)
		}
		from = next
	}
	return all, carriers, take(nil)
}

// Both ways of a build's scan give the same entities and values at every kind
// of snapshot, over random data whose token index holds stale entries (rmp
// #3583).
func TestBuildScan_TokenIndexGivesTheSameEntities_3583(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	g := openGraph3583(t)
	labels, types, keys := []string{"A", "B", "C"}, []string{"T", "U"}, []string{"p", "q"}
	nodes, rels := map[uint64]bool{}, map[uint64]bool{}
	pick := func(m map[uint64]bool) (uint64, bool) {
		ids := make([]uint64, 0, len(m))
		for id := range uint64(4096) { // ascending, so that the seed decides
			if m[id] {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return 0, false
		}
		return testfw.Pick(r, ids), true
	}
	props := func() []Property {
		var ps []Property
		for _, k := range keys {
			if r.IntN(3) > 0 {
				ps = append(ps, Property{Key: k, Value: value.Int64Value(r.Int64N(50))})
			}
		}
		return ps
	}
	write := func(tx *Tx[int, int64]) error {
		n, haveN := pick(nodes)
		rel, haveR := pick(rels)
		var err error
		switch op := r.IntN(12); {
		case op < 4 || !haveN:
			var ls []string
			for i, l := range labels { // A is common, C is rare
				if r.IntN(2+4*i) == 0 {
					ls = append(ls, l)
				}
			}
			if n, err = tx.CreateNode(ctx, ls, props()); err == nil {
				nodes[n] = true
			}
		case op < 7:
			m, _ := pick(nodes)
			if rel, err = tx.CreateRel(ctx, n, m, testfw.Pick(r, types), 1, props()); err == nil {
				rels[rel] = true
			}
		case op == 7:
			_, err = tx.AddLabel(ctx, n, testfw.Pick(r, labels))
		case op == 8:
			_, err = tx.RemoveLabel(ctx, n, testfw.Pick(r, labels))
		case op == 9:
			err = tx.SetNodeProperty(ctx, n, testfw.Pick(r, keys), value.Int64Value(r.Int64N(50)))
		case op == 10 && haveR:
			if err = tx.DeleteRel(ctx, rel); err == nil {
				delete(rels, rel)
			}
		default:
			if err = tx.DeleteNode(ctx, n); err == nil {
				delete(nodes, n)
			} else if errors.Is(err, ErrNodeHasRelationships) {
				err = nil
			}
		}
		return err
	}
	compared := 0
	check := func(s mvcc.Snapshot, when string) {
		t.Helper()
		for _, k := range keys {
			pk, ok, err := g.c.Tokens.Lookup(ctx, record.TokenPropKey, k)
			if err != nil {
				t.Fatal(err)
			}
			for i, name := range append(append([]string{}, labels...), types...) {
				kind, ent := record.TokenLabel, index.EntityNode
				if i >= len(labels) {
					kind, ent = record.TokenRelType, index.EntityRel
				}
				tok, tokOK, err := g.c.Tokens.Lookup(ctx, kind, name)
				if err != nil {
					t.Fatal(err)
				}
				if !ok || !tokOK {
					continue
				}
				pd := index.PropDef{Token: tok, PropKey: pk, Entity: ent}
				from, to := uint64(0), uint64(0)
				if r.IntN(2) == 0 {
					from = r.Uint64N(100)
					to = from + 1 + r.Uint64N(200)
				}
				all, carriers, batched := scans3583(t, g, pd, s, from, to, 1+r.IntN(5))
				if carriers != all || batched != all {
					t.Fatalf("%s: %s.%s in [%d, %d):\n every entity %s\n token index  %s\n in batches   %s", when, name, k, from, to, all, carriers, batched)
				}
				if all != "[]" {
					compared++
				}
			}
		}
	}
	for range testfw.AtLeast(r, 6) {
		slot, old := g.pin()
		for range 10 {
			savedN, savedR := maps.Clone(nodes), maps.Clone(rels)
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for range 1 + r.IntN(8) {
				if err := write(tx); err != nil {
					t.Fatalf("write: %v", err)
				}
			}
			if r.IntN(4) == 0 {
				check(tx.Snapshot(), "own uncommitted writes")
			}
			if r.IntN(3) == 0 {
				err, nodes, rels = tx.Rollback(ctx), savedN, savedR
			} else {
				err = tx.Commit(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		check(old, "old snapshot")
		g.unpin(slot)
		now, s := g.pin()
		check(s, "newest snapshot")
		g.unpin(now)
	}
	if compared == 0 {
		t.Fatal("every compared scan was empty")
	}
}

// A build reads through the token index when the carriers are at most one in
// tokenScanFactor of the entities, and through every entity otherwise (rmp
// #3583).
func TestBuildScan_ChoosesByCoverage_3583(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph3583(t)
	const total = 100
	for _, n := range []int{0, 1, total / tokenScanFactor, total/tokenScanFactor + 1, total} {
		for _, ent := range []index.Entity{index.EntityNode, index.EntityRel} {
			name, other := fmt.Sprintf("X%d", n), fmt.Sprintf("Y%d", n)
			var ids []uint64
			if err := g.Update(ctx, func(tx *Tx[int, int64]) error {
				ids = ids[:0]
				for i := range total {
					tok := other
					if i < n {
						tok = name
					}
					var id uint64
					var err error
					if ent == index.EntityNode {
						id, err = tx.CreateNode(ctx, []string{tok}, nil)
					} else {
						if i == 0 {
							if id, err = tx.CreateNode(ctx, nil, nil); err != nil {
								return err
							}
							ids = append(ids, id)
						}
						id, err = tx.CreateRel(ctx, ids[0], ids[0], tok, 1, nil)
					}
					if err != nil {
						return err
					}
					ids = append(ids, id)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			kind := record.TokenLabel
			if ent == index.EntityRel {
				kind = record.TokenRelType
			}
			tok, err := g.c.Tokens.Create(ctx, kind, name)
			if err != nil {
				t.Fatal(err)
			}
			got, err := g.byToken(ctx, index.PropDef{Token: tok, Entity: ent})
			if want := n <= total/tokenScanFactor; err != nil || got != want {
				t.Errorf("entity kind %d, %d of %d carriers: byToken = %v, %v; want %v", ent, n, total, got, err, want)
			}
			if err := g.Update(ctx, func(tx *Tx[int, int64]) error {
				if ent == index.EntityRel {
					return tx.DetachDeleteNode(ctx, ids[0])
				}
				for _, id := range ids {
					if err := tx.DeleteNode(ctx, id); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// BenchmarkBuildScan compares the two ways a build scans its entities, by the
// share of the entities that carry the token; pages/op is the page accesses of
// one scan. tokenScanFactor rests on it.
func BenchmarkBuildScan(b *testing.B) {
	const entities = 20000
	ctx := context.Background()
	for _, body := range []int{2, 12} { // properties: a body in the slot, and one out of it
		for _, pct := range []int{1, 25, 50, 75, 100} {
			g := openGraph3583(b)
			props := make([]Property, body)
			for done := 0; done < entities; {
				if err := g.Update(ctx, func(tx *Tx[int, int64]) error {
					for i := range 1000 {
						for k := range props {
							props[k] = Property{Key: fmt.Sprintf("k%d", k), Value: value.Int64Value(int64(done + i))}
						}
						name := "Y"
						if (done+i)*37%100 < pct {
							name = "X"
						}
						n, err := tx.CreateNode(ctx, []string{name}, props)
						if err != nil {
							return err
						}
						if _, err := tx.CreateRel(ctx, n, n, name, 1, props); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					b.Fatal(err)
				}
				done += 1000
			}
			pk, _, err := g.c.Tokens.Lookup(ctx, record.TokenPropKey, "k1")
			if err != nil {
				b.Fatal(err)
			}
			for _, ent := range []index.Entity{index.EntityNode, index.EntityRel} {
				kind, what := record.TokenLabel, "nodes"
				if ent == index.EntityRel {
					kind, what = record.TokenRelType, "rels"
				}
				tok, _, err := g.c.Tokens.Lookup(ctx, kind, "X")
				if err != nil {
					b.Fatal(err)
				}
				pd := index.PropDef{Token: tok, PropKey: pk, Entity: ent}
				nop := func(uint64, value.PropertyValue) error { return nil }
				for _, path := range []string{"token", "all"} {
					b.Run(fmt.Sprintf("%s/props=%d/carriers=%d%%/scan=%s", what, body, pct, path), func(b *testing.B) {
						slot, s := g.pin()
						defer g.unpin(slot)
						b.ReportAllocs()
						before := g.c.Pager.Stats()
						for b.Loop() {
							var err error
							if path == "token" {
								_, err = g.scanCarriers(ctx, pd, s, 0, 0, 0, nop)
							} else {
								err = g.scanEntities(ctx, pd, s, 0, 0, nop)
							}
							if err != nil {
								b.Fatal(err)
							}
						}
						after := g.c.Pager.Stats()
						b.ReportMetric(float64(after.Hits+after.Faults-before.Hits-before.Faults)/float64(b.N), "pages/op")
					})
				}
			}
		}
	}
}
