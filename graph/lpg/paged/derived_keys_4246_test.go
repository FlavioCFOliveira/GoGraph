package paged_test

// derived_keys_4246_test.go — the keys of nodes without a stored key (rmp #4246,
// docs/design-derived-node-keys.md): each names one node, never two, whatever is deleted, reused or stored
// meanwhile. Layer: short.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

type (
	graph4246 = paged.Graph[string, int64]
	tx4246    = paged.Tx[string, int64]
)

// options4246 are small options with the given number of undo streams. With one stream a free id is
// used again by the next creation.
func options4246(streams int) *paged.Options {
	o := smallPaged()
	o.Streams = streams
	return o
}

// memory4246 opens a graph with string keys in memory.
func memory4246(t *testing.T, streams int) *graph4246 {
	t.Helper()
	g, err := paged.OpenInMemory(t.Context(), paged.Config[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()}, options4246(streams))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// durable4246 opens the store in dir, which it creates when there is none, and returns its graph and the call that closes it.
func durable4246(t *testing.T, dir string) (*graph4246, func()) {
	t.Helper()
	o, err := store.OpenPaged(dir, store.Options[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()}, options4246(1))
	if err != nil {
		t.Fatal(err)
	}
	return o.Paged(), func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := o.CloseCtx(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// update4246 runs fn in a committed transaction.
func update4246(t *testing.T, g *graph4246, fn func(ctx context.Context, tx *tx4246) error) {
	t.Helper()
	ctx := t.Context()
	if err := g.Update(ctx, func(tx *tx4246) error { return fn(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
}

// create4246 commits a node without a stored key and returns its id and its key.
func create4246(t *testing.T, g *graph4246) (id uint64, key string) {
	t.Helper()
	update4246(t, g, func(ctx context.Context, tx *tx4246) (err error) {
		var ok bool
		if id, err = tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
			return err
		}
		if key, ok, err = tx.NodeKey(ctx, id); err == nil && !ok {
			err = fmt.Errorf("node %d has no key", id)
		}
		return err
	})
	return id, key
}

// createMany4246 commits n nodes without a stored key in one transaction and returns their ids.
func createMany4246(t *testing.T, g *graph4246, n int) (ids []uint64) {
	t.Helper()
	update4246(t, g, func(ctx context.Context, tx *tx4246) error {
		ids = ids[:0]
		for range n {
			id, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	return ids
}

// view4246 opens a view of the newest state, closed with the test at the latest.
func view4246(t *testing.T, g *graph4246) *paged.ReadView[string, int64] {
	t.Helper()
	v, err := g.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Close)
	rv, ok := v.(*paged.ReadView[string, int64])
	if !ok {
		t.Fatalf("the view is a %T", v)
	}
	return rv
}

// names4246 checks that key names node id in v, and no node when id is 0.
func names4246(t *testing.T, v *paged.ReadView[string, int64], what, key string, id uint64) {
	t.Helper()
	got, ok, err := v.NodeIDOf(t.Context(), key)
	if err != nil || ok != (id != 0) || uint64(got) != id {
		t.Fatalf("%s: %q names node %d (%v, %v), want %d", what, key, got, ok, err, id)
	}
	if id == 0 {
		return
	}
	if back, ok, err := v.NodeKeyOf(t.Context(), graph.NodeID(id)); err != nil || !ok || back != key {
		t.Fatalf("%s: node %d has the key %q (%v, %v), want %q", what, id, back, ok, err, key)
	}
}

// consistent4246 checks that every node of g has a key that names it, and no other node has the same. It returns
// the ids of the nodes without a stored key.
func consistent4246(t *testing.T, g *graph4246) (unkeyed []uint64) {
	t.Helper()
	ctx := t.Context()
	v := view4246(t, g)
	defer v.Close()
	n, err := v.Order(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]uint64{}
	for id, key := range v.Nodes(ctx) {
		if other, twice := seen[key]; twice {
			t.Fatalf("nodes %d and %d have the key %q", other, id, key)
		}
		seen[key] = uint64(id)
		names4246(t, v, "a node of the graph", key, uint64(id))
		if d, ok := synthkey.ParseDerived(key); ok && d.ID == uint64(id) {
			unkeyed = append(unkeyed, uint64(id))
		}
	}
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
	if uint64(len(seen)) != n {
		t.Fatalf("%d of %d nodes have a key", len(seen), n)
	}
	return unkeyed
}

// entries4246 returns the numbers of entries of the trees ID_BY_KEY and KEY_BY_ID.
func entries4246(t *testing.T, g *graph4246) (n [2]int) {
	t.Helper()
	for i, id := range []uint32{btree.TreeIDByKey, btree.TreeKeyByID} {
		tree, err := g.Components().Directory.Open(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		c := tree.Seek(t.Context(), nil, nil)
		for c.Next() {
			n[i]++
		}
		err = c.Err()
		c.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	return n
}

// TestDerivedKeyNamesOneLife_4246 follows the key of a node through its creation, its delete and the use of its id by
// another node.
func TestDerivedKeyNamesOneLife_4246(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := memory4246(t, 1)

	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, err := tx.CreateNode(ctx, []string{"L"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	key, ok, err := tx.NodeKey(ctx, id)
	if d, derived := synthkey.ParseDerived(key); err != nil || !ok || !derived || d.ID != id {
		t.Fatalf("the key of node %d is %q (%v, %v)", id, key, ok, err)
	}
	if got, ok, err := tx.NodeID(ctx, key); err != nil || !ok || got != id {
		t.Fatalf("the creator finds node %d by its key (%v, %v), want %d", got, ok, err, id)
	}
	names4246(t, view4246(t, g), "before the commit", key, 0)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	old := view4246(t, g)
	names4246(t, old, "after the commit", key, id)
	update4246(t, g, func(ctx context.Context, tx *tx4246) error { return tx.DeleteNode(ctx, id) })
	names4246(t, view4246(t, g), "after the delete", key, 0)
	names4246(t, old, "for a reader before the delete", key, id)
	old.Close()

	// The views opened above end the wait for purge only when they are closed.
	g2 := memory4246(t, 1)
	first, stale := create4246(t, g2)
	update4246(t, g2, func(ctx context.Context, tx *tx4246) error { return tx.DeleteNode(ctx, first) })
	waitFreeBit(ctx, t, g2.Components(), first, true)
	again, fresh := create4246(t, g2)
	if again != first {
		t.Fatalf("the creation took id %d and not the free id %d", again, first)
	}
	if fresh == stale {
		t.Fatalf("two nodes were given the key %q", fresh)
	}
	v := view4246(t, g2)
	names4246(t, v, "the key of the node before", stale, 0)
	names4246(t, v, "the key of the node after", fresh, again)
	if n := entries4246(t, g2); n != [2]int{} {
		t.Errorf("%v entries in the trees of the keys, want none", n)
	}
}

// TestDerivedKeyGivenToANewNode_4246: adding the key of a live node gives the node and stores nothing. Adding that of
// a deleted node stores it for a new one.
func TestDerivedKeyGivenToANewNode_4246(t *testing.T) {
	testfw.Begin(t)
	g := memory4246(t, 1)
	id, key := create4246(t, g)
	merge := func() (got uint64, created bool) {
		update4246(t, g, func(ctx context.Context, tx *tx4246) (err error) {
			got, created, err = tx.MergeNode(ctx, key)
			return err
		})
		return got, created
	}
	if got, created := merge(); created || got != id {
		t.Fatalf("adding the key of node %d gives node %d, created %v", id, got, created)
	}
	if n := entries4246(t, g); n != [2]int{} {
		t.Fatalf("%v entries in the trees of the keys, want none", n)
	}
	old := view4246(t, g) // holds the purge, so the first node is still there
	update4246(t, g, func(ctx context.Context, tx *tx4246) error { return tx.DeleteNode(ctx, id) })
	next, created := merge()
	if !created || next == id {
		t.Fatalf("adding the key of the deleted node %d gives node %d, created %v", id, next, created)
	}
	names4246(t, view4246(t, g), "the new node", key, next)
	names4246(t, old, "for a reader before the delete", key, id)

	// Within one transaction, and taken back with it.
	ctx := t.Context()
	other, otherKey := create4246(t, g)
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.DeleteNode(ctx, other); err != nil {
		t.Fatal(err)
	}
	if got, created, err := tx.MergeNode(ctx, otherKey); err != nil || !created || got == other {
		t.Fatalf("delete and add in one transaction: node %d, created %v, %v", got, created, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	names4246(t, view4246(t, g), "after the rollback", otherKey, other)
	consistent4246(t, g)
}

// TestStoredKeysOfLivesToCome_4246: a store may hold keys that its own nodes would derive later, such as those of a file
// that a copy of the store was exported to. No node is then given one of them, also after an open.
func TestStoredKeysOfLivesToCome_4246(t *testing.T) {
	testfw.Begin(t)
	const ahead, stored, created = 60, 40, 200
	dir := filepath.Join(t.TempDir(), "s")
	g, closeStore := durable4246(t, dir)
	first, key := create4246(t, g)
	d, _ := synthkey.ParseDerived(key)
	reserved := map[uint64]bool{}
	add := func(from uint64) {
		update4246(t, g, func(ctx context.Context, tx *tx4246) error {
			for i := range uint64(stored) {
				d.ID, d.Epoch = from+i, 1
				reserved[d.ID] = true
				if _, created, err := tx.MergeNode(ctx, d.String()); err != nil || !created {
					return fmt.Errorf("add %q: created %v, %w", d.String(), created, err)
				}
			}
			return nil
		})
	}
	check := func(when string) {
		t.Helper()
		createMany4246(t, g, created)
		unkeyed := consistent4246(t, g)
		for _, id := range unkeyed {
			if reserved[id] {
				t.Errorf("%s: node %d was created although its key is stored", when, id)
			}
		}
		if highest := slices.Max(unkeyed); highest < first+ahead+stored {
			t.Errorf("%s: the ids end at %d and never reached the stored keys", when, highest)
		}
	}
	add(first + ahead)
	check("after the keys were stored")
	last := g.Components().NodeIDs.HighWater()
	add(last + ahead)
	closeStore()
	g, closeStore = durable4246(t, dir)
	for range 2 { // the ids of an extent that was left are free again
		check("after an open")
	}
	closeStore()
}

// TestDerivedKeyConflicts_4246: a transaction that needs a key whose node another transaction is creating or deleting conflicts,
// and one of two that make the node and store its key at the same time does. A mere change of the node is no conflict.
func TestDerivedKeyConflicts_4246(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := memory4246(t, 16) // each open writer holds a stream
	begin := func() *tx4246 {
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // those that end earlier refuse it
		return tx
	}
	conflicts := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, mvcc.ErrSerializationConflict) {
			t.Errorf("%s: %v, want a serialization conflict", what, err)
		}
	}

	creator, reader := begin(), begin()
	id, err := creator.CreateNode(ctx, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := creator.NodeKey(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = begin().MergeNode(ctx, key)
	conflicts("adding the key of a node that is being created", err)
	if err := creator.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, err = reader.MergeNode(ctx, key)
	conflicts("adding the key of a node created since", err)

	changer := begin()
	if err := changer.SetNodeProperty(ctx, id, "p", value.Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	if got, created, err := begin().MergeNode(ctx, key); err != nil || created || got != id {
		t.Errorf("adding the key of a node that is being changed gives node %d, created %v, %v; want %d", got, created, err, id)
	}
	if err := changer.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	deleter := begin()
	if err := deleter.DeleteNode(ctx, id); err != nil {
		t.Fatal(err)
	}
	_, _, err = begin().MergeNode(ctx, key)
	conflicts("adding the key of a node that is being deleted", err)

	// The key of a node is stored between the choice of its id and its record.
	late := begin()
	next, err := paged.AllocateUnkeyedForTest(ctx, late)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := synthkey.ParseDerived(key)
	life, _, err := g.Components().Nodes.Epoch(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	d.ID, d.Epoch = next, record.NextEpoch(life.Epoch)
	update4246(t, g, func(ctx context.Context, tx *tx4246) error {
		_, created, err := tx.MergeNode(ctx, d.String())
		if err == nil && !created {
			err = errors.New("the key was there")
		}
		return err
	})
	conflicts("creating a node whose key was stored meanwhile", paged.WriteUnkeyedForTest(ctx, late, next))
	if err := late.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	consistent4246(t, g)
}

// TestDerivedKeysUnderLoad_4246: writers create and delete nodes while others store the keys that the next nodes would
// derive. At the end every node has a key that names it alone.
func TestDerivedKeysUnderLoad_4246(t *testing.T) {
	env := testfw.Begin(t)
	const writers, rounds = 4, 60
	g := memory4246(t, 4)
	_, key := create4246(t, g)
	d, _ := synthkey.ParseDerived(key)
	var wg sync.WaitGroup
	for w := range writers {
		r := env.Fork()
		wg.Go(func() {
			ctx := context.Background()
			var mine []uint64
			for range rounds {
				var id uint64
				err := g.Update(ctx, func(tx *tx4246) (err error) {
					id = 0 // this may be another attempt
					switch {
					case w%2 == 1:
						next := d
						next.ID = g.Components().NodeIDs.HighWater() + r.Uint64N(3*record.NodeSlotsPerPage) - record.NodeSlotsPerPage
						next.Epoch = 1 + r.Uint32N(2)
						_, _, err = tx.MergeNode(ctx, next.String())
						return err
					case len(mine) > 0 && r.IntN(3) == 0:
						return tx.DeleteNode(ctx, mine[len(mine)-1])
					}
					for range 1 + r.IntN(8) {
						if id, err = tx.CreateNode(ctx, nil, nil); err != nil {
							return err
						}
					}
					return nil
				})
				switch {
				case err != nil && !errors.Is(err, mvcc.ErrSerializationConflict):
					t.Error(err)
					return
				case err != nil:
				case id != 0:
					mine = append(mine, id)
				case w%2 == 0:
					mine = mine[:len(mine)-1]
				}
			}
		})
	}
	wg.Wait()
	if len(consistent4246(t, g)) == 0 {
		t.Error("the graph has no node without a stored key")
	}
}

// TestLastEpochEndsAnID_4246: purge does not free a node id whose epochs are used up, neither after a delete nor after a
// rolled-back creation, so no later node has the same id and epoch.
func TestLastEpochEndsAnID_4246(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "s")
	g, closeStore := durable4246(t, dir)
	ids := createMany4246(t, g, 2)
	update4246(t, g, func(ctx context.Context, tx *tx4246) error {
		return errors.Join(tx.DeleteNode(ctx, ids[0]), tx.DeleteNode(ctx, ids[1]))
	})
	for _, id := range ids {
		waitFreeBit(ctx, t, g.Components(), id, true)
	}
	storeID := g.Components().WAL.StoreID()
	closeStore()

	// The free slots as they are after millions of lives. The life of the first is the last; that of the other is the
	// last but one, and purge of its rollback takes the last.
	epochs := []uint32{record.MaxEpoch - 1, record.MaxEpoch - 2}
	path := filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindNodes.String())
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		pg, slot, _ := record.NodeLocation(id)
		p := (*[pagefile.PageSize]byte)(b[pg*pagefile.PageSize:])
		word := p[record.NodeSlotOffset(slot)+16:]
		if w := binary.LittleEndian.Uint64(word); w != 1<<40 {
			t.Fatalf("word 2 of the free slot of node %d is %#x, want the epoch 1 alone", id, w)
		}
		binary.LittleEndian.PutUint64(word, uint64(epochs[i])<<40)
		pagefile.SetCRC(p, pg, pagefile.FileKindNodes, pagefile.SeedOf(storeID))
	}
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}

	g, closeStore = durable4246(t, dir)
	defer func() { closeStore() }() //nolint:gocritic // deferUnlambda: closeStore changes below
	c := g.Components()
	ended := func(id uint64) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			c.Purger.Notify()
			life, inUse, err := c.Nodes.Epoch(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if !inUse && life.Epoch == record.MaxEpoch {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("purge has not come to node %d: %+v, in use %v", id, life, inUse)
			}
		}
		if free, err := c.FreeIDs.IsFree(ctx, pagefile.IDNode, id); err != nil || free {
			t.Errorf("node id %d is free (%v), want it out of use", id, err)
		}
	}
	id, _ := create4246(t, g)
	if id != ids[0] {
		t.Fatalf("the creation took id %d, want the free id %d", id, ids[0])
	}
	update4246(t, g, func(ctx context.Context, tx *tx4246) error { return tx.DeleteNode(ctx, id) })
	ended(ids[0])

	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if id, err = tx.CreateNode(ctx, nil, nil); err != nil || id != ids[1] {
		t.Fatalf("the creation took id %d (%v), want the free id %d", id, err, ids[1])
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	ended(ids[1])

	closeStore()
	g, closeStore = durable4246(t, dir)
	for _, id := range createMany4246(t, g, 2*record.NodeSlotsPerPage) {
		if slices.Contains(ids, id) {
			t.Fatalf("node id %d is used again after its last epoch", id)
		}
	}
	consistent4246(t, g)
}
