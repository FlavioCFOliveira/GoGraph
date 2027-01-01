package record_test

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Dense adjacency over a whole paged engine (sprint 382 task 3477, proving
// task 3422): the sparse → dense move at T(t), canonical emission order,
// degree deltas, the old snapshot's inline block, the dense insert versus
// node delete conflict, and the purge's DropEmpty of an emptied sub-tree.
// The engine is the in-memory paged store (D3a, graph/lpg/paged), whose
// temporary directory follows TMPDIR (the RAM drive in targeted runs).

// TestMain verifies that the paged engine's goroutines all end.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// denseMode is one store configuration.
type denseMode struct {
	name     string
	copyMode record.WeightCopy
}

var denseModes = []denseMode{
	{"weight-copy", record.WeightCopyOn},
	{"no-weight-copy", record.WeightCopyOff},
}

// fixedFloat is a fixed-width (8-byte) float64 weight codec: it implements
// record.FixedWidther, so the store records a fixed encoding and may copy
// weights into adjacency entries (D18). The built-in txn codecs do not.
type fixedFloat struct{}

func (fixedFloat) Encode(buf []byte, w float64) ([]byte, error) {
	return binary.LittleEndian.AppendUint64(buf, math.Float64bits(w)), nil
}

func (fixedFloat) Decode(buf []byte) (float64, []byte, error) {
	if len(buf) < 8 {
		return 0, nil, errors.New("fixedFloat: short buffer")
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(buf)), buf[8:], nil
}

func (fixedFloat) FixedWidth() int { return 8 }

var _ record.FixedWidther = fixedFloat{}

// openDense opens an in-memory weighted store and closes it with t.
func openDense(t *testing.T, m denseMode) *paged.Graph[int, float64] {
	t.Helper()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), WeightCodec: fixedFloat{}}
	g, err := paged.OpenInMemory(context.Background(), cfg, &paged.Options{WeightCopy: m.copyMode, PageCacheBytes: 8 << 20})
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

// storeID returns the store id of user key k.
func storeID(ctx context.Context, t *testing.T, g *paged.Graph[int, float64], k int) uint64 {
	t.Helper()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a read-only transaction: nothing to undo, the error is irrelevant
	id, ok, err := tx.NodeID(ctx, k)
	if err != nil || !ok {
		t.Fatalf("node %d: %v, %v", k, ok, err)
	}
	return id
}

// relTypeID returns the token id of the default relationship type.
func relTypeID(ctx context.Context, t *testing.T, g *paged.Graph[int, float64]) uint32 {
	t.Helper()
	id, ok, err := g.TokenIDs().RelType(ctx, paged.DefaultRelType)
	if err != nil || !ok {
		t.Fatalf("default relationship type: %v, %v", ok, err)
	}
	return uint32(id) + 1 // lpg ids are token ids − 1
}

// hasSubtree reports whether node has a dense sub-tree.
func hasSubtree(ctx context.Context, t *testing.T, g *paged.Graph[int, float64], node uint64) bool {
	t.Helper()
	var key [8]byte
	for i := range 8 {
		key[i] = byte(node >> (8 * i))
	}
	_, _, found, err := g.Components().Forest.RootLayer().Get(ctx, key[:], nil)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// denseEntries returns the newest dense entries of node, in emission order.
func denseEntries(ctx context.Context, t *testing.T, g *paged.Graph[int, float64], node uint64) []record.DenseEntry {
	t.Helper()
	c := g.Components().Dense.SeekAll(ctx, node, record.Both)
	defer c.Close()
	var out []record.DenseEntry
	for c.Next() {
		out = append(out, c.Entry())
	}
	if err := c.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// neighbours returns the sorted neighbour keys of k in a fresh view, or in v.
func neighbours(ctx context.Context, t *testing.T, g *paged.Graph[int, float64], k int) []int {
	t.Helper()
	v, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	return viewNeighbours(ctx, t, v.(*paged.ReadView[int, float64]), k)
}

func viewNeighbours(ctx context.Context, t *testing.T, v *paged.ReadView[int, float64], k int) []int {
	t.Helper()
	var out []int
	for n := range v.Neighbours(ctx, k) {
		out = append(out, n)
	}
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// threshold returns T(t) of the store's inline entries (§8.6).
func threshold(g *paged.Graph[int, float64]) int {
	return record.Threshold(record.EntryBytesFor(g.WeightEncoding()))
}

// TestDenseMoveAtThreshold adds relationships from one hub one at a time:
// the hub's group stays inline up to T(t) entries and moves to a dense
// sub-tree with the insert that crosses it. The dense entries are emitted in
// canonical order (type, dir, nbr, relID), carry the weight copy when the
// store copies weights, and the hub's OUT degree counter equals its entries.
func TestDenseMoveAtThreshold(t *testing.T) {
	for _, m := range denseModes {
		t.Run(m.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			g := openDense(t, m)
			const hub = 0
			if err := g.AddNode(hub); err != nil {
				t.Fatal(err)
			}
			hubID := storeID(ctx, t, g, hub)
			T := threshold(g)
			n := T + 3
			movedAt := 0
			for i := 1; i <= n; i++ {
				if err := g.AddEdge(hub, i, float64(10*i)); err != nil {
					t.Fatalf("edge %d: %v", i, err)
				}
				if movedAt == 0 && hasSubtree(ctx, t, g, hubID) {
					movedAt = i
				}
			}
			if movedAt != T+1 {
				t.Fatalf("moved to dense at %d relationships, want T(t)+1 = %d", movedAt, T+1)
			}
			ents := denseEntries(ctx, t, g, hubID)
			if len(ents) != n {
				t.Fatalf("%d dense entries, want %d", len(ents), n)
			}
			rt := relTypeID(ctx, t, g)
			want := make([]uint64, 0, n)
			for i := 1; i <= n; i++ {
				want = append(want, storeID(ctx, t, g, i))
			}
			slices.Sort(want)
			for i, e := range ents {
				if e.Deleted() || e.Key.Type != rt || e.Key.Dir != record.DirOut {
					t.Fatalf("entry %d: %+v", i, e)
				}
				if prev, cur := ents[max(i-1, 0)].Key.Words(), e.Key.Words(); i > 0 && slices.Compare(prev[:], cur[:]) >= 0 {
					t.Fatalf("entry %d %+v not after %+v: emission order broken", i, e.Key, ents[i-1].Key)
				}
				if e.Key.Nbr != want[i] {
					t.Fatalf("entry %d neighbour %d, want %d", i, e.Key.Nbr, want[i])
				}
			}
			copyOn := g.Components().Dense.WeightCopy()
			if copyOn != (m.copyMode == record.WeightCopyOn) {
				t.Fatalf("weight copy %v for mode %s", copyOn, m.name)
			}
			if copyOn {
				byNbr := map[uint64]float64{}
				for i := 1; i <= n; i++ {
					byNbr[storeID(ctx, t, g, i)] = float64(10 * i)
				}
				for _, e := range ents {
					// The copy word is the fixed-width encoding, zero-padded
					// to 8 bytes, in page (little-endian) byte order.
					b := binary.LittleEndian.AppendUint64(nil, e.Weight)
					w, _, err := fixedFloat{}.Decode(b)
					if err != nil || w != byNbr[e.Key.Nbr] {
						t.Fatalf("weight copy %#x (%v, %v) for neighbour %d, want %v", e.Weight, w, err, e.Key.Nbr, byNbr[e.Key.Nbr])
					}
				}
			}
			v, err := g.View(ctx)
			if err != nil {
				t.Fatal(err)
			}
			snap := v.(*paged.ReadView[int, float64]).Snapshot()
			out, _, err := g.Components().Counts.Count(ctx, count.DegreeKey(hubID, rt, count.DirOut), snap.StartTS, nil)
			v.Close()
			if err != nil {
				t.Fatal(err)
			}
			if out != int64(n) {
				t.Fatalf("OUT degree %d, want %d (moved group + dense inserts)", out, n)
			}
			if got := neighbours(ctx, t, g, hub); len(got) != n {
				t.Fatalf("hub has %d neighbours through the view, want %d", len(got), n)
			}
		})
	}
}

// TestDenseMoveKeepsOldSnapshot pins a view while the hub holds T(t)
// inline entries, then crosses the threshold: the old view still reads the
// T inline neighbours (the node's undo before-image), a new view reads T+1.
func TestDenseMoveKeepsOldSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := openDense(t, denseModes[0])
	const hub = 0
	T := threshold(g)
	for i := 1; i <= T; i++ {
		if err := g.AddEdge(hub, i, 1); err != nil {
			t.Fatal(err)
		}
	}
	hubID := storeID(ctx, t, g, hub)
	if hasSubtree(ctx, t, g, hubID) {
		t.Fatal("hub dense at T(t) entries")
	}
	old, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := g.AddEdge(hub, T+1, 1); err != nil {
		t.Fatal(err)
	}
	if !hasSubtree(ctx, t, g, hubID) {
		t.Fatal("hub not dense after T(t)+1 entries")
	}
	if got := viewNeighbours(ctx, t, old.(*paged.ReadView[int, float64]), hub); len(got) != T {
		t.Fatalf("old view reads %d neighbours, want %d", len(got), T)
	}
	if got := neighbours(ctx, t, g, hub); len(got) != T+1 {
		t.Fatalf("new view reads %d neighbours, want %d", len(got), T+1)
	}
}

// TestDenseInsertVersusNodeDelete runs a dense insert into a hub and the
// detach-delete of that hub in two concurrent transactions, in both orders.
// The dense insert claims no node header (§13.1), so the conflict is caught
// by the write-then-check protocol (3422 DECISION 4620): exactly one of the
// two commits, and the store never holds a relationship on a deleted node.
func TestDenseInsertVersusNodeDelete(t *testing.T) {
	for _, deleteFirst := range []bool{true, false} {
		name := "insert-first"
		if deleteFirst {
			name = "delete-first"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			g := openDense(t, denseModes[0])
			const hub, other = 0, 9999
			T := threshold(g)
			for i := 1; i <= T+2; i++ {
				if err := g.AddEdge(hub, i, 1); err != nil {
					t.Fatal(err)
				}
			}
			if err := g.AddNode(other); err != nil {
				t.Fatal(err)
			}
			hubID, otherID := storeID(ctx, t, g, hub), storeID(ctx, t, g, other)
			if !hasSubtree(ctx, t, g, hubID) {
				t.Fatal("hub not dense")
			}
			del, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			ins, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var delErr, insErr error
			if deleteFirst {
				delErr = del.DetachDeleteNode(ctx, hubID)
				_, insErr = ins.CreateRel(ctx, otherID, hubID, paged.DefaultRelType, 5, nil)
			} else {
				_, insErr = ins.CreateRel(ctx, otherID, hubID, paged.DefaultRelType, 5, nil)
				delErr = del.DetachDeleteNode(ctx, hubID)
			}
			finish := func(tx *paged.Tx[int, float64], opErr error) bool {
				if opErr != nil {
					if !errors.Is(opErr, mvcc.ErrSerializationConflict) {
						t.Fatalf("operation failed with %v, want a serialization conflict", opErr)
					}
					if err := tx.Rollback(ctx); err != nil {
						t.Fatal(err)
					}
					return false
				}
				if err := tx.Commit(ctx); err != nil {
					if !errors.Is(err, mvcc.ErrSerializationConflict) {
						t.Fatalf("commit: %v", err)
					}
					return false
				}
				return true
			}
			delOK := finish(del, delErr)
			insOK := finish(ins, insErr)
			if delOK == insOK {
				t.Fatalf("delete committed %v, insert committed %v: want exactly one", delOK, insOK)
			}
			v, err := g.View(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			has, err := v.HasEdge(ctx, other, hub)
			if err != nil {
				t.Fatal(err)
			}
			if has != insOK {
				t.Fatalf("edge %d→%d visible %v, insert committed %v", other, hub, has, insOK)
			}
			if delOK && len(viewNeighbours(ctx, t, v.(*paged.ReadView[int, float64]), other)) != 0 {
				t.Fatal("a relationship survives on the deleted hub")
			}
		})
	}
}

// TestDenseDropEmptyAfterPurge deletes every relationship of a dense hub: once
// purge passes the horizon it removes the dead dense entries and drops the
// emptied sub-tree (record.densepurge → btree.Forest.DropEmpty).
func TestDenseDropEmptyAfterPurge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := openDense(t, denseModes[0])
	const hub = 0
	T := threshold(g)
	var rels []uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		rels = rels[:0]
		h, _, err := tx.CreateKeyedNode(ctx, hub, nil, nil)
		if err != nil {
			return err
		}
		for i := 1; i <= 3*T; i++ {
			n, _, err := tx.CreateKeyedNode(ctx, i, nil, nil)
			if err != nil {
				return err
			}
			r, err := tx.CreateRel(ctx, h, n, paged.DefaultRelType, 1, nil)
			if err != nil {
				return err
			}
			rels = append(rels, r)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	hubID := storeID(ctx, t, g, hub)
	if !hasSubtree(ctx, t, g, hubID) {
		t.Fatal("hub not dense")
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		for _, r := range rels {
			if err := tx.DeleteRel(ctx, r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for hasSubtree(ctx, t, g, hubID) {
		if time.Now().After(deadline) {
			t.Fatalf("emptied sub-tree still present after 30 s (%d entries left)", len(denseEntries(ctx, t, g, hubID)))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := neighbours(ctx, t, g, hub); len(got) != 0 {
		t.Fatalf("hub keeps %d neighbours", len(got))
	}
}

// TestDenseEmissionOrderAndDirections builds a dense hub with two
// relationship types, outgoing, incoming and self-loop relationships: SeekAll
// emits every entry once in canonical (type, dir, nbr, relID) order; a typed
// directed cursor emits that type's entries of its direction plus its loops
// (§8.5); its per-direction degree counters match.
func TestDenseEmissionOrderAndDirections(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := openDense(t, denseModes[0])
	T := threshold(g)
	var hubID uint64
	type rel struct {
		typ       string
		out, loop bool
	}
	var rels []rel
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		rels = rels[:0]
		h, _, err := tx.CreateKeyedNode(ctx, 0, nil, nil)
		if err != nil {
			return err
		}
		hubID = h
		for i := 1; i <= 2*T+4; i++ { // T+2 of each type: both groups go dense
			n, _, err := tx.CreateKeyedNode(ctx, i, nil, nil)
			if err != nil {
				return err
			}
			typ := []string{"A", "B"}[i%2]
			src, dst := h, n
			if i%3 == 0 {
				src, dst = n, h
			}
			if _, err := tx.CreateRel(ctx, src, dst, typ, 1, nil); err != nil {
				return err
			}
			rels = append(rels, rel{typ: typ, out: src == h})
		}
		for range 3 {
			if _, err := tx.CreateRel(ctx, h, h, "A", 1, nil); err != nil {
				return err
			}
			rels = append(rels, rel{typ: "A", loop: true})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !hasSubtree(ctx, t, g, hubID) {
		t.Fatal("hub not dense")
	}
	all := denseEntries(ctx, t, g, hubID)
	if len(all) != len(rels) {
		t.Fatalf("SeekAll emitted %d entries, want %d (each relationship once)", len(all), len(rels))
	}
	for i := 1; i < len(all); i++ {
		if prev, cur := all[i-1].Key.Words(), all[i].Key.Words(); slices.Compare(prev[:], cur[:]) >= 0 {
			t.Fatalf("entry %d %+v not after %+v", i, all[i].Key, all[i-1].Key)
		}
	}
	tok := g.TokenIDs()
	for _, typ := range []string{"A", "B"} {
		lid, ok, err := tok.RelType(ctx, typ)
		if err != nil || !ok {
			t.Fatal(err)
		}
		rt := uint32(lid) + 1
		var out, in, loop int
		for _, r := range rels {
			switch {
			case r.typ != typ:
			case r.loop:
				loop++
			case r.out:
				out++
			default:
				in++
			}
		}
		for _, tc := range []struct {
			dir  record.Direction
			want int
		}{{record.Outgoing, out + loop}, {record.Incoming, in + loop}, {record.Both, out + in + loop}} {
			c := g.Components().Dense.Seek(ctx, hubID, rt, tc.dir)
			n := 0
			for c.Next() {
				e := c.Entry()
				if e.Key.Type != rt {
					t.Fatalf("type %s cursor emitted type %d", typ, e.Key.Type)
				}
				n++
			}
			err := c.Err()
			c.Close()
			if err != nil {
				t.Fatal(err)
			}
			if n != tc.want {
				t.Fatalf("type %s direction %d: %d entries, want %d", typ, tc.dir, n, tc.want)
			}
		}
		v, err := g.View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		snap := v.(*paged.ReadView[int, float64]).Snapshot()
		for _, d := range []struct {
			k    count.KeyDir
			want int
		}{{count.DirOut, out}, {count.DirIn, in}, {count.DirLoop, loop}} {
			got, _, err := g.Components().Counts.Count(ctx, count.DegreeKey(hubID, rt, d.k), snap.StartTS, nil)
			if err != nil {
				v.Close()
				t.Fatal(err)
			}
			if got != int64(d.want) {
				v.Close()
				t.Fatalf("type %s degree dir %d = %d, want %d", typ, d.k, got, d.want)
			}
		}
		v.Close()
	}
}

// TestDenseConcurrentCrossing has 16 writers add relationships to one hub at
// once, crossing T(t) concurrently: the move is performed once by the
// crossing transaction under the node claim, later inserts go dense without
// it. Every relationship ends as exactly one dense entry, and the degree
// counter equals their number.
func TestDenseConcurrentCrossing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	g := openDense(t, denseModes[1])
	const hub = 0
	if err := g.AddNode(hub); err != nil {
		t.Fatal(err)
	}
	T := threshold(g)
	const writers = 16
	per := max(4, T/4)
	var conflicts atomic.Int64
	errs := make(chan error, writers)
	for w := range writers {
		go func() {
			for i := range per {
				for {
					// Sparse inserts claim the hub's header (first updater
					// wins); a writer whose snapshot predates a committed
					// version of it is refused and runs again on a new one.
					err := g.AddEdge(hub, 1+w*per+i, 1)
					if errors.Is(err, mvcc.ErrSerializationConflict) {
						conflicts.Add(1)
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
	hubID := storeID(ctx, t, g, hub)
	n := writers * per
	if n <= T || !hasSubtree(ctx, t, g, hubID) {
		t.Fatalf("%d relationships (T(t) = %d) left the hub sparse", n, T)
	}
	ents := denseEntries(ctx, t, g, hubID)
	if len(ents) != n {
		t.Fatalf("%d dense entries, want %d", len(ents), n)
	}
	seen := map[uint64]bool{}
	for _, e := range ents {
		if seen[e.Key.RelID] || e.Deleted() {
			t.Fatalf("relationship %d duplicated or deleted", e.Key.RelID)
		}
		seen[e.Key.RelID] = true
	}
	v, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	got, _, err := g.Components().Counts.Count(ctx, count.DegreeKey(hubID, relTypeID(ctx, t, g), count.DirOut), v.(*paged.ReadView[int, float64]).Snapshot().StartTS, nil)
	if err != nil || got != int64(n) {
		t.Fatalf("OUT degree %d, %v; want %d", got, err, n)
	}
	t.Logf("%d relationships, %d writes refused by a serialization conflict and re-run", n, conflicts.Load())
}
