package migrate_test

import (
	"fmt"
	"iter"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate/legacylog"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

type op4068 = txn.Op[string, float64]

// history4068 writes a random history of the previous engine as the operations of its log, and
// keeps in m what the store holds after it.
type history4068 struct {
	t   *testing.T
	r   *rand.Rand
	m   *model
	old *oldTx
	ops []op4068
	n   int // the next relationship and value
}

func (h *history4068) add(op *op4068) { h.ops = append(h.ops, *op) }

// step adds the operations of one statement. It names a unique value only when no node has it,
// so every state between two operations keeps the constraint.
func (h *history4068) step() {
	h.n++
	key := fmt.Sprint("n", h.r.IntN(5))
	prop := fmt.Sprint("p", h.r.IntN(4))
	val := lpg.Int64Value(int64(h.n))
	node, live := h.m.nodes[key]
	rels := slices.Sorted(maps.Keys(h.m.rels))
	switch c := h.r.IntN(20); {
	case !live && c < 12:
		h.add(&op4068{Kind: txn.OpAddNode, Src: key})
		h.old.node(key, nil, nil)
	case !live && c > 16: // a removal does not create it
		h.add(&op4068{Kind: txn.OpDelNodeProperty, Src: key, Key: prop})
	case !live: // the operation of a value creates the node too
		h.add(&op4068{Kind: txn.OpSetNodeProperty, Src: key, Key: prop, Value: val})
		h.old.node(key, nil, map[string]lpg.PropertyValue{prop: val})
	case c < 6:
		h.add(&op4068{Kind: txn.OpSetNodeProperty, Src: key, Key: prop, Value: val})
		h.old.setNodeProp(key, prop, val)
	case c < 8:
		h.add(&op4068{Kind: txn.OpDelNodeProperty, Src: key, Key: prop})
		h.old.delNodeProp(key, prop)
	case c < 11: // take a unique value, from its owner when it has one
		mail := lpg.Int64Value(int64(h.r.IntN(2)))
		for k, n := range h.m.nodes {
			if n.props["mail"] == mail && k != key {
				if h.r.IntN(3) == 0 && !h.used(k) {
					h.add(&op4068{Kind: txn.OpRemoveNode, Src: k})
					h.old.delNode(k)
				} else if h.r.IntN(2) == 0 && n.labels["Person"] {
					h.add(&op4068{Kind: txn.OpRemoveNodeLabel, Src: k, Label: "Person"})
					h.old.removeLabel(k, "Person")
				} else {
					h.add(&op4068{Kind: txn.OpDelNodeProperty, Src: k, Key: "mail"})
					h.old.delNodeProp(k, "mail")
				}
			}
		}
		h.add(&op4068{Kind: txn.OpSetNodeProperty, Src: key, Key: "mail", Value: mail})
		h.old.setNodeProp(key, "mail", mail)
	case c < 13: // the label with the constraint, when the value is free
		for k, n := range h.m.nodes {
			if v, ok := node.props["mail"]; ok && k != key && n.props["mail"] == v {
				return
			}
		}
		h.add(&op4068{Kind: txn.OpSetNodeLabel, Src: key, Label: "Person"})
		h.old.addLabel(key, "Person")
	case c < 14:
		if !h.used(key) {
			h.add(&op4068{Kind: txn.OpRemoveNode, Src: key})
			h.old.delNode(key)
		}
	case c < 16 || len(rels) == 0:
		dst := slices.Sorted(maps.Keys(h.m.nodes))[h.r.IntN(len(h.m.nodes))]
		name := fmt.Sprint("r", h.n)
		h.old.rel(name, key, dst, 1, []string{"T"}, map[string]lpg.PropertyValue{prop: val})
		handle := h.m.rels[name].handle
		h.add(&op4068{Kind: txn.OpAddEdgeH, Src: key, Dst: dst, Weight: 1, Handle: handle})
		set := op4068{Kind: txn.OpSetEdgePropertyByHandle, Src: key, Dst: dst, Handle: handle, Key: prop, Value: val}
		typ := op4068{Kind: txn.OpSetEdgeLabelByHandle, Src: key, Dst: dst, Handle: handle, Label: "T"}
		h.ops = append(h.ops, typ, set)
	case c == 16 && len(rels) > 0: // the removal of a relationship by the pair of others: the old engine logged it and removed nothing
		r := h.m.rels[rels[h.r.IntN(len(rels))]]
		if src, dst := fmt.Sprint("n", h.r.IntN(6)), fmt.Sprint("n", h.r.IntN(6)); src != r.src || dst != r.dst {
			h.add(&op4068{Kind: txn.OpRemoveEdgeByHandle, Src: src, Dst: dst, Handle: r.handle})
		}
	default:
		name := rels[h.r.IntN(len(rels))]
		r := h.m.rels[name]
		op := op4068{Src: r.src, Dst: r.dst, Handle: r.handle, Key: prop}
		switch {
		case c < 18:
			op.Kind, op.Value = txn.OpSetEdgePropertyByHandle, val
			h.old.setRelProp(name, prop, val)
		case c < 19:
			op.Kind = txn.OpDelEdgePropertyByHandle
			h.old.delRelProp(name, prop)
		default:
			h.add(&op4068{Kind: txn.OpRemoveEdgeByHandle, Src: r.src, Dst: r.dst, Handle: r.handle})
			h.old.delRel(name)
			// An operation on a relationship that is gone changes nothing.
			op.Kind, op.Value = txn.OpSetEdgePropertyByHandle, val
		}
		h.add(&op)
	}
}

// used reports whether node key has a relationship.
func (h *history4068) used(key string) bool {
	for _, r := range h.m.rels {
		if r.src == key || r.dst == key {
			return true
		}
	}
	return false
}

// build4068 returns the directory of a new store without data, as the migration builds it.
func build4068(t *testing.T, idx []bulk.IndexDef, cons []bulk.ConstraintDef) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "s")
	var none iter.Seq2[*bulk.Node, error] = func(func(*bulk.Node, error) bool) {}
	if _, err := bulk.Build(t.Context(), dir, &bulk.Input{Nodes: none, Indexes: idx, Constraints: cons}, bulk.BuildOptions{
		Codecs: pagefile.CodecNames{Key: codec.Name(txn.NewStringCodec()), Weight: codec.Name(txn.NewFloat64WeightCodec())}, Weight: pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 8, Copy: true},
		MemoryBytes: 2 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes,
	}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestReplayKeepsTheOldOrder: whatever the size of a window, the replay of a random history
// leaves what the previous engine held: values set again, removed, nodes deleted and created
// again, unique values that pass from one node to another.
func TestReplayKeepsTheOldOrder(t *testing.T) {
	env := testfw.Begin(t)
	cons := []legacylog.ConstraintRecord{{Name: "mail", Label: "Person", Property: "mail", Kind: txn.ConstraintUnique}}
	for round := range 30 {
		r := env.Fork()
		withCons := round%3 > 0
		h := &history4068{t: t, r: r, m: newModel()}
		h.old = &oldTx{t: t, m: h.m}
		var defs []bulk.ConstraintDef
		h.old.index(txn.IndexKindHash, "Person", "p1", "person_p1")
		if withCons {
			h.old.constraint(txn.ConstraintUnique, "Person", "mail", "mail")
			defs = []bulk.ConstraintDef{{Name: "mail", Token: "Person", PropKey: "mail", Entity: index.EntityNode, Kind: index.ConstraintUnique}}
		}
		txns := make([][]op4068, 0, 60)
		for range 1 + r.IntN(60) {
			for range 1 + r.IntN(8) {
				h.step()
			}
			txns = append(txns, h.ops)
			h.ops = nil
		}
		window := []int{1, 1 + r.IntN(20_000), 0}[r.IntN(3)]
		dir := build4068(t, []bulk.IndexDef{{Name: "person_p1", Token: "Person", PropKey: "p1", Kind: bulk.IndexHash}}, defs)
		o := openMigrated(t, dir)
		var set []legacylog.ConstraintRecord
		if withCons {
			set = cons
		}
		err := migrate.ReplayOps(t.Context(), o.Paged(), set, txns, window)
		// Purge takes the index entries of what was replaced and removed. PurgedThrough may stay
		// behind when nothing is left to purge, so a whole pass after the last commit counts.
		c := o.Paged().Components()
		pass := c.Purger.Stats().Passes + 2
		for end := time.Now().Add(time.Minute); err == nil; time.Sleep(time.Millisecond) {
			c.Purger.Notify()
			st := c.Purger.Stats()
			if st.Passes >= pass && st.History == 0 {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("round %d: purge has not ended: %+v, read timestamp %d, %v", round, st, c.Clock.ReadTS(), c.Purger.Err())
			}
		}
		if cerr := o.CloseCtx(t.Context()); cerr != nil {
			t.Fatal(cerr)
		}
		if err != nil {
			t.Fatalf("round %d, window %d: %v", round, window, err)
		}
		if rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{CrossReferences: true}); err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
			t.Fatalf("round %d, window %d: %v, %v", round, window, rep, err)
		}
		assertMigrated(t, dir, h.m, false)
		if t.Failed() {
			t.Fatalf("round %d, window %d", round, window)
		}
	}
}

// TestReplayOfManyValuesIsLinear: twice the values of one entity in the old log take about twice
// the new log, whether one old transaction wrote them or each its own.
func TestReplayOfManyValuesIsLinear(t *testing.T) {
	testfw.Begin(t)
	const n = 1500
	written := func(n, perTx, nodes int, rel, remove bool) int64 {
		o := openMigrated(t, build4068(t, nil, nil))
		ops := []op4068{{Kind: txn.OpAddNode, Src: "a"}}
		if rel {
			ops = append(ops, op4068{Kind: txn.OpAddEdgeH, Src: "a", Dst: "b", Handle: 1})
		}
		txns := [][]op4068{ops}
		one := func(i int, del bool) op4068 {
			op := op4068{Src: string(rune('a' + i%nodes)), Key: fmt.Sprint("p", i), Kind: txn.OpSetNodeProperty, Value: lpg.Int64Value(int64(i))}
			if rel {
				op.Kind, op.Src, op.Dst, op.Handle = txn.OpSetEdgePropertyByHandle, "a", "b", 1
			}
			if del {
				op.Kind, op.Value = txn.OpDelNodeProperty, lpg.PropertyValue{}
				if rel {
					op.Kind = txn.OpDelEdgePropertyByHandle
				}
			}
			return op
		}
		all := make([]op4068, 0, 2*n)
		for i := range n {
			all = append(all, one(i, false))
		}
		if remove {
			for i := range n {
				all = append(all, one(i, true))
			}
		}
		txns = slices.AppendSeq(txns, slices.Chunk(all, perTx))
		if remove {
			// The values are in the store before their removals come.
			if err := migrate.ReplayOps(t.Context(), o.Paged(), nil, txns[:1+n/perTx], 0); err != nil {
				t.Fatal(err)
			}
			txns = txns[1+n/perTx:]
		}
		w := o.Paged().Components().WAL
		before := w.InsertPos()
		if err := migrate.ReplayOps(t.Context(), o.Paged(), nil, txns, 0); err != nil {
			t.Fatal(err)
		}
		wrote := w.InsertPos() - before
		if err := o.CloseCtx(t.Context()); err != nil {
			t.Fatal(err)
		}
		return wrote
	}
	for _, tc := range []struct {
		name        string
		perTx       int
		nodes       int
		rel, remove bool
	}{
		{"node, one transaction", 2 * n, 1, false, false},
		{"node, one transaction each", 1, 1, false, false},
		{"node, removals", 1, 1, false, true},
		{"two nodes in turn", 1, 2, false, false},
		{"relationship, one transaction", 2 * n, 1, true, false},
		{"relationship, one transaction each", 1, 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			small, large := written(n, tc.perTx, tc.nodes, tc.rel, tc.remove), written(2*n, tc.perTx, tc.nodes, tc.rel, tc.remove)
			if large > 3*small {
				t.Errorf("%d values: %d bytes of log; %d values: %d", n, small, 2*n, large)
			}
			t.Logf("%d and %d bytes", small, large)
		})
	}
}
