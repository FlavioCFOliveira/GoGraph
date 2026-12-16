package index_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Token index over a whole paged engine (sprint 382 task 3477, proving task
// 3437): (token, id>>6) → 64-bit candidate bitsets set by writers, cleared
// by rollback (Indexes.UndoBit) or purge, and every scan rechecked against
// the reader's snapshot (D9a). The engine is the in-memory paged store (D3a),
// whose temporary directory follows TMPDIR (the RAM drive in targeted runs).

// TestMain verifies that the paged engine's goroutines all end.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type graphT = paged.Graph[int, float64]

// openGraph opens an in-memory weightless store and closes it with t.
func openGraph(t *testing.T) *graphT {
	t.Helper()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}
	g, err := paged.OpenInMemory(context.Background(), cfg, &paged.Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// labelToken returns the token id of label name.
func labelToken(ctx context.Context, t *testing.T, g *graphT, name string) uint32 {
	t.Helper()
	id, ok, err := g.TokenIDs().Label(ctx, name)
	if err != nil || !ok {
		t.Fatalf("label %s: %v, %v", name, ok, err)
	}
	return uint32(id) + 1 // lpg ids are token ids − 1
}

// view opens a read view; its snapshot is what scans recheck against.
func view(ctx context.Context, t *testing.T, g *graphT) *paged.ReadView[int, float64] {
	t.Helper()
	v, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return v.(*paged.ReadView[int, float64])
}

// scan returns the ids ti returns for token in [from, to) at s.
func scan(ctx context.Context, t *testing.T, ti *index.TokenIndex, token uint32, from, to uint64, s mvcc.Snapshot) []uint64 {
	t.Helper()
	c := ti.Scan(ctx, token, from, to, s)
	defer c.Close()
	var out []uint64
	for c.Next() {
		out = append(out, c.ID())
	}
	if err := c.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// sortedKeys returns the keys of m set to true, ascending.
func sortedKeys(m map[uint64]bool) []uint64 {
	var out []uint64
	for id, ok := range m {
		if ok {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// bitOf reads the raw candidate bit of (token, id) from the LABEL_INDEX tree.
func bitOf(ctx context.Context, t *testing.T, g *graphT, token uint32, id uint64) bool {
	t.Helper()
	tr, err := g.Components().Directory.Open(ctx, btree.TreeLabelIndex)
	if err != nil {
		t.Fatal(err)
	}
	var kb [16]byte
	v, _, found, err := tr.Get(ctx, index.TokenKey(&kb, token, id), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return false
	}
	var bits uint64
	for i := range 8 {
		bits |= uint64(v[i]) << (8 * i)
	}
	return bits&(1<<(id&63)) != 0
}

// createNodes creates n unlabelled nodes and returns their ids.
func createNodes(ctx context.Context, t *testing.T, g *graphT, n int) []uint64 {
	t.Helper()
	var ids []uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		ids = ids[:0]
		for range n {
			id, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestTokenIndexScanMatchesModel labels a seeded random subset of 300 nodes
// with L and another with M over several transactions, then removes L from
// some: full and bounded scans equal the model sets; a view opened before the
// removals still scans the old set (recheck at its snapshot, the stale bits
// being only candidates).
func TestTokenIndexScanMatchesModel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := openGraph(t)
	ids := createNodes(ctx, t, g, 300)
	rng := rand.New(rand.NewPCG(3477, 3437)) //nolint:gosec // G404: a reproducible workload, not a secret
	model := map[string]map[uint64]bool{"L": {}, "M": {}}
	for batch := 0; batch < len(ids); batch += 50 {
		if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			for _, id := range ids[batch : batch+50] {
				for _, l := range []string{"L", "M"} {
					if rng.IntN(3) == 0 {
						if _, err := tx.AddLabel(ctx, id, l); err != nil {
							return err
						}
						model[l][id] = true
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	x := g.Components().Indexes.Labels()
	lt, mt := labelToken(ctx, t, g, "L"), labelToken(ctx, t, g, "M")
	old := view(ctx, t, g)
	defer old.Close()
	oldL := sortedKeys(model["L"])
	for _, tc := range []struct {
		tok  uint32
		name string
		from uint64
		to   uint64
	}{{lt, "L", 0, 0}, {mt, "M", 0, 0}, {lt, "L", ids[37], ids[201]}, {mt, "M", ids[64], ids[128]}, {lt, "L", ids[299] + 1, 0}} {
		var want []uint64
		for _, id := range sortedKeys(model[tc.name]) {
			if id >= tc.from && (tc.to == 0 || id < tc.to) {
				want = append(want, id)
			}
		}
		if got := scan(ctx, t, x, tc.tok, tc.from, tc.to, old.Snapshot()); !slices.Equal(got, want) {
			t.Fatalf("scan %s [%d, %d): %v, want %v", tc.name, tc.from, tc.to, got, want)
		}
	}
	// Remove L from every other carrier; add it to some non-carriers.
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		for i, id := range oldL {
			if i%2 == 0 {
				if _, err := tx.RemoveLabel(ctx, id, "L"); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	newL := map[uint64]bool{}
	for i, id := range oldL {
		newL[id] = i%2 == 1
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		for _, id := range ids[:40] {
			if !model["L"][id] {
				if _, err := tx.AddLabel(ctx, id, "L"); err != nil {
					return err
				}
				newL[id] = true
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := scan(ctx, t, x, lt, 0, 0, old.Snapshot()); !slices.Equal(got, oldL) {
		t.Fatalf("old snapshot scans %d carriers, want its %d", len(got), len(oldL))
	}
	cur := view(ctx, t, g)
	defer cur.Close()
	if got, want := scan(ctx, t, x, lt, 0, 0, cur.Snapshot()), sortedKeys(newL); !slices.Equal(got, want) {
		t.Fatalf("new snapshot scans %v, want %v", got, want)
	}
}

// TestTokenIndexUndoBitOnRollback adds L to nodes no committed version
// carries, then rolls the transaction back: no snapshot sees them, and the
// rollback clears the candidate bits it set (Indexes.UndoBit) — while a bit
// another committed node already held in the same bitset stays set.
func TestTokenIndexUndoBitOnRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := openGraph(t)
	ids := createNodes(ctx, t, g, 70)
	keep := ids[0]
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.AddLabel(ctx, keep, "L")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lt := labelToken(ctx, t, g, "L")
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rolled := ids[1:20]
	for _, id := range rolled {
		if _, err := tx.AddLabel(ctx, id, "L"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range rolled {
		if !bitOf(ctx, t, g, lt, id) {
			t.Fatalf("node %d: candidate bit not set by the writer", id)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for _, id := range rolled {
		for bitOf(ctx, t, g, lt, id) {
			if time.Now().After(deadline) {
				t.Fatalf("node %d: candidate bit still set after the rollback", id)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if !bitOf(ctx, t, g, lt, keep) {
		t.Fatal("the rollback cleared a bit a committed node holds")
	}
	v := view(ctx, t, g)
	defer v.Close()
	if got := scan(ctx, t, g.Components().Indexes.Labels(), lt, 0, 0, v.Snapshot()); !slices.Equal(got, []uint64{keep}) {
		t.Fatalf("scan after the rollback: %v, want [%d]", got, keep)
	}
}

// TestTokenIndexConcurrentAdds has 16 writers label interleaved nodes (ids
// sharing every 64-id bitset) at once: the read-modify-write of each bitset
// serialises on its stripe, so no bit is lost.
func TestTokenIndexConcurrentAdds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	g := openGraph(t)
	ids := createNodes(ctx, t, g, 512)
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.AddLabel(ctx, ids[0], "L") // intern the label first
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const writers = 16
	errs := make(chan error, writers)
	for w := range writers {
		go func() {
			for i := w; i < len(ids); i += writers {
				for {
					err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
						_, err := tx.AddLabel(ctx, ids[i], "L")
						return err
					})
					if errors.Is(err, mvcc.ErrSerializationConflict) {
						continue
					}
					if err != nil {
						errs <- err
						return
					}
					break
				}
			}
			errs <- nil
		}()
	}
	for range writers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	lt := labelToken(ctx, t, g, "L")
	for _, id := range ids {
		if !bitOf(ctx, t, g, lt, id) {
			t.Fatalf("node %d: candidate bit lost", id)
		}
	}
	v := view(ctx, t, g)
	defer v.Close()
	if got := scan(ctx, t, g.Components().Indexes.Labels(), lt, 0, 0, v.Snapshot()); !slices.Equal(got, ids) {
		t.Fatalf("scan returned %d nodes, want %d", len(got), len(ids))
	}
}

// TestRelTypeIndexScan creates relationships of two types: the relationship
// type index scans each type's relationship ids, rechecked at the snapshot.
func TestRelTypeIndexScan(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := openGraph(t)
	want := map[string][]uint64{}
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		want = map[string][]uint64{}
		a, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		for i := range 150 {
			b, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			typ := []string{"X", "Y"}[i%2]
			r, err := tx.CreateRel(ctx, a, b, typ, 0, nil)
			if err != nil {
				return err
			}
			want[typ] = append(want[typ], r)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	v := view(ctx, t, g)
	defer v.Close()
	for typ, rels := range want {
		lid, ok, err := g.TokenIDs().RelType(ctx, typ)
		if err != nil || !ok {
			t.Fatal(err)
		}
		slices.Sort(rels)
		if got := scan(ctx, t, g.Components().Indexes.RelTypes(), uint32(lid)+1, 0, 0, v.Snapshot()); !slices.Equal(got, rels) {
			t.Fatalf("type %s: scan %v, want %v", typ, got, rels)
		}
	}
}
