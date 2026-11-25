package lpg

// edge_handle_not_found_test.go — a live by-handle write to a handle no slot of
// the pair carries is refused with ErrEdgeHandleNotFound and stores nothing
// (rmp #3137, user decision of 2026-11-24). Before the refusal such a write
// returned nil: the property write was dropped in silence and the type write
// left an orphan record keyed by a handle no relationship carries.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// notFoundFixture is a graph with two parallel relationships a->b (h1 typed
// T with w=1, h2 with w=2), one relationship c->d (hc), and a removed
// relationship a->b (hr).
type notFoundFixture struct {
	g              *Graph[string, float64]
	h1, h2, hc, hr uint64
}

func newNotFoundFixture(t *testing.T) notFoundFixture {
	t.Helper()
	g := New[string, float64](adjlist.Config{})
	var f notFoundFixture
	f.g = g
	var err error
	for _, p := range []struct {
		src, dst string
		h        *uint64
	}{{"a", "b", &f.h1}, {"a", "b", &f.h2}, {"c", "d", &f.hc}, {"a", "b", &f.hr}} {
		if *p.h, err = g.AddEdgeH(p.src, p.dst, 1); err != nil {
			t.Fatalf("AddEdgeH: %v", err)
		}
	}
	if err := g.SetEdgeLabelByHandle("a", "b", f.h1, "T"); err != nil {
		t.Fatal(err)
	}
	if err := g.SetEdgePropertyByHandle("a", "b", f.h1, "w", Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	if err := g.SetEdgePropertyByHandle("a", "b", f.h2, "w", Int64Value(2)); err != nil {
		t.Fatal(err)
	}
	if err := g.SetEdgePropertyByHandle("a", "b", f.hr, "w", Int64Value(3)); err != nil {
		t.Fatal(err)
	}
	if removed, err := g.RemoveEdgeByHandle("a", "b", f.hr); err != nil || !removed {
		t.Fatalf("RemoveEdgeByHandle = %v, %v", removed, err)
	}
	return f
}

// missingHandle is never minted by the fixture.
const missingHandle = uint64(1) << 40

// dump renders every by-handle read the refused writes could have changed: the
// types and properties of every handle the cases name, on every pair they name,
// the presence of a type record, and the per-pair property view.
func (f notFoundFixture) dump() string {
	var b strings.Builder
	handles := []uint64{0, f.h1, f.h2, f.hc, f.hr, missingHandle}
	for _, p := range [][2]string{{"a", "b"}, {"b", "a"}, {"c", "d"}, {"a", "zz"}} {
		for _, h := range handles {
			labels := f.g.EdgeLabelsByHandle(p[0], p[1], h)
			sort.Strings(labels)
			props := f.g.EdgePropertiesByHandle(p[0], p[1], h)
			keys := make([]string, 0, len(props))
			for k, v := range props {
				keys = append(keys, fmt.Sprintf("%s=%v", k, v))
			}
			sort.Strings(keys)
			rec := false
			if s, ok := f.g.AdjList().Mapper().Lookup(p[0]); ok {
				if d, ok := f.g.AdjList().Mapper().Lookup(p[1]); ok {
					rec = f.g.HasEdgeHandleLabelRecordByID(s, d, h)
				}
			}
			fmt.Fprintf(&b, "%s->%s h%d labels=%v props=%v record=%v\n", p[0], p[1], h, labels, keys, rec)
		}
		fmt.Fprintf(&b, "%s->%s pair=%v\n", p[0], p[1], f.g.EdgeProperties(p[0], p[1]))
	}
	return b.String()
}

// notFoundTarget is one (src, dst, handle) that no slot carries.
type notFoundTarget struct {
	name     string
	src, dst string
	handle   func(notFoundFixture) uint64
}

var notFoundTargets = []notFoundTarget{
	{"zero handle", "a", "b", func(notFoundFixture) uint64 { return 0 }},
	{"never minted", "a", "b", func(notFoundFixture) uint64 { return missingHandle }},
	{"handle of another pair", "a", "b", func(f notFoundFixture) uint64 { return f.hc }},
	{"removed relationship", "a", "b", func(f notFoundFixture) uint64 { return f.hr }},
	{"reverse direction", "b", "a", func(f notFoundFixture) uint64 { return f.h1 }},
	{"unknown endpoint", "a", "zz", func(f notFoundFixture) uint64 { return f.h1 }},
}

// notFoundOp is one live by-handle write through a WriteView.
type notFoundOp struct {
	name string
	run  func(w WriteView[string, float64], src, dst string, h uint64) error
}

var notFoundOps = []notFoundOp{
	{"SetEdgePropertyByHandle", func(w WriteView[string, float64], s, d string, h uint64) error {
		return w.SetEdgePropertyByHandle(s, d, h, "w", Int64Value(99))
	}},
	{"SetEdgePropertyByHandle(new key)", func(w WriteView[string, float64], s, d string, h uint64) error {
		return w.SetEdgePropertyByHandle(s, d, h, "fresh", Int64Value(99))
	}},
	{"DelEdgePropertyByHandle", func(w WriteView[string, float64], s, d string, h uint64) error {
		return w.DelEdgePropertyByHandle(s, d, h, "w")
	}},
	{"DelEdgePropertyByHandle(never-interned key)", func(w WriteView[string, float64], s, d string, h uint64) error {
		return w.DelEdgePropertyByHandle(s, d, h, "never-interned")
	}},
	{"SetEdgeLabelByHandle", func(w WriteView[string, float64], s, d string, h uint64) error {
		return w.SetEdgeLabelByHandle(s, d, h, "U")
	}},
	{"RemoveEdgeInstanceByHandle", func(w WriteView[string, float64], s, d string, h uint64) error {
		return w.RemoveEdgeInstanceByHandle(s, d, h)
	}},
}

// TestByHandleWrite_MissingHandleRefused drives every live by-handle write, as
// a direct write and inside a durable-commit transaction, at every kind of handle no
// slot carries, and requires ErrEdgeHandleNotFound and an unchanged graph.
func TestByHandleWrite_MissingHandleRefused(t *testing.T) {
	for _, tg := range notFoundTargets {
		for _, op := range notFoundOps {
			t.Run(tg.name+"/"+op.name+"/direct", func(t *testing.T) {
				f := newNotFoundFixture(t)
				before := f.dump()
				err := op.run(f.g.Writer(WriteTx{}), tg.src, tg.dst, tg.handle(f))
				if !errors.Is(err, ErrEdgeHandleNotFound) {
					t.Fatalf("err = %v, want ErrEdgeHandleNotFound", err)
				}
				if got := f.dump(); got != before {
					t.Fatalf("the refused write changed the graph\n--- before ---\n%s--- after ---\n%s", before, got)
				}
			})
			t.Run(tg.name+"/"+op.name+"/transaction", func(t *testing.T) {
				f := newNotFoundFixture(t)
				before := f.dump()
				var opErr error
				// The bracket of a durable store commit: an apply error aborts the
				// transaction (see [Graph.ApplyDurable]).
				err := f.g.ApplyDurable(context.Background(), func(tx WriteTx) error {
					w := f.g.Writer(tx)
					// A write that applies, then the refused one: the transaction
					// returns the refusal, so neither may remain.
					if err := w.SetEdgePropertyByHandle("a", "b", f.h2, "w", Int64Value(20)); err != nil {
						return err
					}
					opErr = op.run(w, tg.src, tg.dst, tg.handle(f))
					return opErr
				}, func() error { t.Error("durable step ran after a refused apply"); return nil })
				if !errors.Is(opErr, ErrEdgeHandleNotFound) || !errors.Is(err, ErrEdgeHandleNotFound) {
					t.Fatalf("op err = %v, transaction err = %v, want ErrEdgeHandleNotFound for both", opErr, err)
				}
				if got := f.dump(); got != before {
					t.Fatalf("the aborted transaction left an effect\n--- before ---\n%s--- after ---\n%s", before, got)
				}
			})
		}
	}
}

// TestByHandleWrite_MissingHandleRefused_Graph covers the Graph-level forms,
// natural-key and NodeID-keyed, which run as direct writes of their own.
func TestByHandleWrite_MissingHandleRefused_Graph(t *testing.T) {
	f := newNotFoundFixture(t)
	g := f.g
	before := f.dump()
	aID, _ := g.AdjList().Mapper().Lookup("a")
	bID, _ := g.AdjList().Mapper().Lookup("b")
	calls := map[string]func() error{
		"SetEdgePropertyByHandle":    func() error { return g.SetEdgePropertyByHandle("a", "b", f.hc, "w", Int64Value(9)) },
		"DelEdgePropertyByHandle":    func() error { return g.DelEdgePropertyByHandle("a", "b", f.hr, "w") },
		"SetEdgeLabelByHandle":       func() error { return g.SetEdgeLabelByHandle("a", "b", missingHandle, "U") },
		"RemoveEdgeInstanceByHandle": func() error { return g.RemoveEdgeInstanceByHandle("b", "a", f.h1) },
		"SetEdgePropertyByHandleID":  func() error { return g.SetEdgePropertyByHandleID(aID, bID, f.hr, "w", Int64Value(9)) },
		"DelEdgePropertyByHandleID":  func() error { return g.DelEdgePropertyByHandleID(aID, bID, missingHandle, "w") },
		"SetEdgeLabelByHandleID":     func() error { return g.SetEdgeLabelByHandleID(aID, bID, f.hc, "U") },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrEdgeHandleNotFound) {
			t.Errorf("%s: err = %v, want ErrEdgeHandleNotFound", name, err)
		}
	}
	if got := f.dump(); got != before {
		t.Fatalf("a refused write changed the graph\n--- before ---\n%s--- after ---\n%s", before, got)
	}
	// The same writes on a handle a slot carries apply.
	if err := g.SetEdgePropertyByHandle("a", "b", f.h2, "w", Int64Value(22)); err != nil {
		t.Fatalf("write to a present handle: %v", err)
	}
	if err := g.DelEdgePropertyByHandle("a", "b", f.h2, "absent-key"); err != nil {
		t.Fatalf("removal of an absent key on a present handle: %v", err)
	}
	if err := g.RemoveEdgeInstanceByHandle("a", "b", f.h1); err != nil {
		t.Fatalf("instance removal on a present handle: %v", err)
	}
}

// TestByHandleWrite_OwnCreationFound pins that the slot test reads the
// writer's own uncommitted creation: a relationship created and written in one
// transaction is found.
func TestByHandleWrite_OwnCreationFound(t *testing.T) {
	g := New[string, float64](adjlist.Config{})
	var h uint64
	if err := g.ApplyAtomicallyTx(func(tx WriteTx) error {
		w := g.Writer(tx)
		var err error
		if h, err = w.AddEdgeH("a", "b", 1); err != nil {
			return err
		}
		if err := w.SetEdgeLabelByHandle("a", "b", h, "T"); err != nil {
			return err
		}
		if err := w.SetEdgePropertyByHandle("a", "b", h, "k", Int64Value(1)); err != nil {
			return err
		}
		return w.DelEdgePropertyByHandle("a", "b", h, "absent")
	}); err != nil {
		t.Fatalf("create-and-write transaction: %v", err)
	}
	if v, ok := g.EdgePropertyByHandle("a", "b", h, "k"); !ok {
		t.Fatalf("property of the created relationship = %v, %v", v, ok)
	}
	if got := g.EdgeLabelsByHandle("a", "b", h); len(got) != 1 || got[0] != "T" {
		t.Fatalf("type of the created relationship = %v, want [T]", got)
	}
}
