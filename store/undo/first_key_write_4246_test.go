package undo_test

// first_key_write_4246_test.go — a user key as the first write of a transaction, with free and with crowded undo space
// (rmp #4223, #4224, #4246). The key is looked up before the transaction has an undo stream. When the stream
// is not to be had at once, the lookup is given up and done again ([record.InternDeferred]). Layer: short.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

type fkTx = paged.Tx[string, float64]

// fkLong is a key that lies in a chain and not in the tree of the keys.
var fkLong = strings.Repeat("k", record.MaxUserKeyShortBytes+1)

// fkNode commits a node, with key as its stored key unless it is empty, and returns its id and its key.
func fkNode(t *testing.T, g *ffGraph, key string) (id uint64, name string) {
	t.Helper()
	ctx := t.Context()
	if err := g.Update(ctx, func(tx *fkTx) (err error) {
		if key != "" {
			name = key
			id, _, err = tx.MergeNode(ctx, key)
			return err
		}
		if id, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		var ok bool
		if name, ok, err = tx.NodeKey(ctx, id); err == nil && !ok {
			err = fmt.Errorf("node %d has no key", id)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id, name
}

// fkGraph returns the node of each key in g, after a check that each key names the node it was read from.
func fkGraph(t *testing.T, g *ffGraph) map[string]uint64 {
	t.Helper()
	ctx := t.Context()
	v, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	rv, ok := v.(*paged.ReadView[string, float64])
	if !ok {
		t.Fatalf("the view is a %T", v)
	}
	n, err := rv.Order(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]uint64{}
	for id, key := range rv.Nodes(ctx) {
		if got, ok, err := rv.NodeIDOf(ctx, key); err != nil || !ok || got != id {
			t.Errorf("the key %.60q of node %d names node %d (%v, %v)", key, id, got, ok, err)
		}
		keys[key] = uint64(id)
	}
	if err := rv.Err(); err != nil {
		t.Fatal(err)
	}
	if uint64(len(keys)) != n {
		t.Errorf("%d keys for %d nodes", len(keys), n)
	}
	return keys
}

// TestKeyAsFirstWrite_4246: eight transactions add the same key at once, each as its first write. One makes the node and all others find
// it: for a new key, a deleted one and one with the text of a derived key. A transaction that does so and
// is rolled back leaves nothing.
func TestKeyAsFirstWrite_4246(t *testing.T) {
	testfw.Begin(t)
	const writers, streams = 8, 8
	future := func(t *testing.T, g *ffGraph) string {
		_, key := fkNode(t, g, "")
		d, ok := synthkey.ParseDerived(key)
		if !ok {
			t.Fatalf("%q is not a derived key", key)
		}
		d.ID, d.Epoch = g.Components().NodeIDs.HighWater()+100, 1
		return d.String()
	}
	remove := func(t *testing.T, g *ffGraph, id uint64) {
		t.Helper()
		if err := g.Update(t.Context(), func(tx *fkTx) error { return tx.DeleteNode(t.Context(), id) }); err != nil {
			t.Fatal(err)
		}
	}
	deleted := func(key func(t *testing.T, g *ffGraph) string) func(t *testing.T, g *ffGraph) string {
		return func(t *testing.T, g *ffGraph) string {
			id, name := fkNode(t, g, key(t, g))
			remove(t, g, id)
			return name
		}
	}
	text := func(s string) func(*testing.T, *ffGraph) string {
		return func(*testing.T, *ffGraph) string { return s }
	}
	keys := []struct {
		name string
		key  func(t *testing.T, g *ffGraph) string // prepares the graph and returns the key to add
	}{
		{"new", text("new")},
		{"new long", text(fkLong + "new")},
		{"deleted", deleted(text("deleted"))},
		{"deleted long", deleted(text(fkLong + "deleted"))},
		{"derived key of a node to come", future},
		{"derived key of a deleted node", deleted(text(""))},
		{"deleted with the text of a derived key", deleted(future)},
	}
	for _, crowded := range []bool{false, true} {
		for _, k := range keys {
			t.Run(fmt.Sprintf("crowded=%t/%s", crowded, k.name), func(t *testing.T) {
				ctx := t.Context()
				g := pi4182Open(t, streams)
				c := g.Components()
				filler, _ := fkNode(t, g, "")
				ffAwaitPurged(t, g)
				// Purge stands still, so the deleted node is still there.
				goOn := make(chan struct{})
				undo.SetPurgeLoadFault(c.Purger, func(uint64) error { <-goOn; return nil })
				defer func() {
					undo.SetPurgeLoadFault(c.Purger, nil)
					close(goOn)
				}()
				key := k.key(t, g)
				if crowded {
					for i := 0; !c.Undo.Crowded(); i++ {
						if i == streams*mvcc.CommitRingSlots {
							t.Fatal("the undo space does not become crowded")
						}
						if err := g.Update(ctx, func(tx *fkTx) error {
							return tx.SetNodeProperty(ctx, filler, "p", lpg.Int64Value(int64(i)))
						}); err != nil {
							t.Fatal(err)
						}
					}
				}
				before := fkGraph(t, g)
				if _, there := before[key]; there {
					t.Fatalf("the key %.60q is there", key)
				}

				waits := c.Undo.SpaceStats().PaceWaits
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				_, created, err := tx.MergeNode(ctx, key)
				if err := errors.Join(err, tx.Rollback(ctx)); err != nil || !created {
					t.Fatalf("the transaction to be rolled back: created %t, %v", created, err)
				}
				if waited := c.Undo.SpaceStats().PaceWaits != waits; waited != crowded {
					t.Fatalf("the first write waited for purge: %t, want %t", waited, crowded)
				}
				if after := fkGraph(t, g); len(after) != len(before) {
					t.Fatalf("a transaction that was rolled back left a node: %d nodes, want %d", len(after), len(before))
				}

				var (
					wg      sync.WaitGroup
					ids     [writers]uint64
					creates [writers]bool
				)
				start := make(chan struct{})
				for w := range writers {
					wg.Go(func() {
						<-start
						if err := g.Update(ctx, func(tx *fkTx) (err error) {
							ids[w], creates[w], err = tx.MergeNode(ctx, key)
							return err
						}); err != nil {
							t.Errorf("writer %d: %v", w, err)
						}
					})
				}
				close(start)
				wg.Wait()
				after := fkGraph(t, g)
				id, there := after[key]
				if !there || len(after) != len(before)+1 {
					t.Fatalf("the graph has %d nodes, the key names one: %t; want %d and true", len(after), there, len(before)+1)
				}
				n := 0
				for w := range writers {
					if creates[w] {
						n++
					}
					if ids[w] != id {
						t.Errorf("writer %d was given node %d, want %d", w, ids[w], id)
					}
				}
				if n != 1 {
					t.Errorf("%d writers created the node, want 1", n)
				}
			})
		}
	}
}

// fkOp is what one transaction did to one key: at the snapshot start the key named the node was, and from the commit at
// ts on it names the node now. A transaction that changed nothing has the ts 0.
type fkOp struct {
	key       string
	start, ts uint64
	was, now  uint64 // 0 for none
}

// TestKeysAsFirstWritesUnderLoad_4246: writers add, look up and delete stored and derived keys, each key as the first write of its
// transaction, and roll some back. What each saw is what the commits before its snapshot made, no commit
// came between the snapshot and the commit of one that changed the key, and the graph at the
// end holds what the commits made.
func TestKeysAsFirstWritesUnderLoad_4246(t *testing.T) {
	env := testfw.Begin(t)
	for _, crowded := range []bool{false, true} {
		t.Run(fmt.Sprintf("crowded=%t", crowded), func(t *testing.T) { fkLoad(t, env, crowded) })
	}
}

func fkLoad(t *testing.T, env *testfw.Env, crowded bool) {
	const writers, streams, rounds = 8, 2, 120
	ctx := t.Context()
	g := pi4182Open(t, streams)
	c := g.Components()
	if crowded { // purge is slower than the writers
		undo.SetPurgeLoadFault(c.Purger, func(uint64) error { time.Sleep(time.Millisecond); return nil })
		defer undo.SetPurgeLoadFault(c.Purger, nil)
	}
	_, first := fkNode(t, g, "")
	shape, _ := synthkey.ParseDerived(first)
	var (
		mu   sync.Mutex
		ops  = []fkOp{{key: first, ts: 1, now: fkGraph(t, g)[first]}}
		pool = []string{first, "a", "b", "c", fkLong}
	)
	errUndo := errors.New("roll back")
	waits := c.Undo.SpaceStats().PaceWaits
	var wg sync.WaitGroup
	for range writers {
		r := env.Fork()
		wg.Go(func() {
			for range rounds {
				var op fkOp
				var key string
				kind, undone := r.IntN(8), r.IntN(8) == 0
				mu.Lock()
				key = pool[len(pool)-1-r.IntN(min(len(pool), 12))] // the newest: those that others use now
				if r.IntN(2) == 0 {
					key = pool[r.IntN(5)]
				}
				mu.Unlock()
				if kind == 0 { // the key of a node to come
					d := shape
					d.ID, d.Epoch = c.NodeIDs.HighWater()+r.Uint64N(record.NodeSlotsPerPage), 1+r.Uint32N(2)
					key = d.String()
				}
				ts, err := g.UpdateTS(ctx, func(tx *fkTx) error {
					op = fkOp{key: key, start: tx.Snapshot().StartTS}
					switch kind {
					case 1, 2: // a node without a stored key
						id, err := tx.CreateNode(ctx, nil, nil)
						if err != nil {
							return err
						}
						op.now = id
						if op.key, _, err = tx.NodeKey(ctx, id); err != nil {
							return err
						}
					case 3, 4:
						id, ok, err := tx.NodeID(ctx, key)
						if err != nil || !ok {
							return err
						}
						op.was = id
						if err := tx.DeleteNode(ctx, id); err != nil {
							return err
						}
					default:
						id, created, err := tx.MergeNode(ctx, key)
						if err != nil {
							return err
						}
						op.now = id
						if !created {
							op.was = id
						}
					}
					if undone {
						return errUndo
					}
					return nil
				})
				switch {
				case errors.Is(err, mvcc.ErrSerializationConflict):
					continue
				case errors.Is(err, errUndo):
					op.now = op.was // what it saw counts all the same
				case err != nil:
					t.Error(err)
					return
				case (ts != 0) != (op.was != op.now):
					t.Errorf("%.60q went from node %d to %d with the commit timestamp %d", op.key, op.was, op.now, ts)
				}
				op.ts = ts
				mu.Lock()
				ops = append(ops, op)
				if !slices.Contains(pool, op.key) {
					pool = append(pool, op.key)
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if waits = c.Undo.SpaceStats().PaceWaits - waits; crowded && waits == 0 {
		t.Error("no writer waited for purge: the test shows nothing of crowded undo space")
	}

	history := map[string][]fkOp{} // the commits that changed each key, in their order
	slices.SortFunc(ops, func(a, b fkOp) int { return int(a.ts) - int(b.ts) })
	for _, op := range ops {
		if op.was != op.now {
			history[op.key] = append(history[op.key], op)
		}
	}
	for _, op := range ops {
		seen := uint64(0)
		for _, h := range history[op.key] {
			if h.ts <= op.start {
				seen = h.now
			} else if op.was != op.now && h.ts < op.ts {
				t.Errorf("%.60q: the commit at %d of a transaction that began at %d came after that at %d", op.key, op.ts, op.start, h.ts)
			}
		}
		if seen != op.was {
			t.Errorf("%.60q: a transaction that began at %d saw node %d, want %d", op.key, op.start, op.was, seen)
		}
	}
	got := fkGraph(t, g)
	n, deletes, derived := 0, 0, 0
	for key, h := range history {
		want := h[len(h)-1].now
		if got[key] != want {
			t.Errorf("%.60q names node %d at the end, want %d", key, got[key], want)
		}
		if want != 0 {
			n++
		}
		if len(h) > 1 {
			deletes++
			if strings.HasPrefix(key, first[:8]) {
				derived++
			}
		}
	}
	if len(got) != n {
		t.Errorf("%d nodes at the end, want %d", len(got), n)
	}
	t.Logf("%d transactions, %d keys, %d deleted at some time, %d of them derived; %d waits for purge", len(ops), len(history), deletes, derived, waits)
	if deletes == 0 || derived == 0 {
		t.Error("no key was deleted: the test shows nothing")
	}
}
