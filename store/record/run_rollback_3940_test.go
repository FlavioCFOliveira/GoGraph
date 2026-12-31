package record_test

import (
	"bytes"
	"context"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Regression tests of rmp #3940. A node body in a dynamic run may be rewritten
// in place, and the rollback of that write restores the node's slot bit for
// bit. A reader that copied the run in between took the rolled-back body for
// the committed one: it reported a valid page as corrupt when the lengths
// differed, and returned uncommitted data when they did not. The same holds
// for the run of an older version once the write that replaced the version is
// rolled back and a later write rewrites the run.
//
// Every test forces the interleaving on the reader's own goroutine through the
// run-copy hook, so the schedule is fixed. A test does not depend on which run
// copy of an operation matters: it repeats the operation on a new node and
// disturbs its first copy, then its second, until the operation makes no more.

type (
	graph3940 = paged.Graph[int, float64]
	tx3940    = paged.Tx[int, float64]
)

// maxCopies3940 bounds the run copies one operation is expected to make.
const maxCopies3940 = 64

// Property values whose bodies are held in a run: committed and rolledBack
// have one length, shorter another that needs no new run.
var (
	committed3940  = strings.Repeat("a", 200)
	rolledBack3940 = strings.Repeat("b", 200)
	shorter3940    = strings.Repeat("b", 170)
)

// disturbCopy3940 installs before and after around run copy k (from 0) of node
// id, on the goroutine that makes the copy, and sets fired when it is reached.
func disturbCopy3940(nodes *record.NodeStore, k int, fired *atomic.Bool, id uint64, before, after func()) {
	copies, busy := 0, false
	record.SetOnRunCopy(nodes, func(got uint64, copied bool) {
		if got != id || busy {
			return
		}
		busy = true // before and after read the node themselves
		defer func() { busy = false }()
		switch {
		case !copied && copies == k:
			fired.Store(true)
			before()
		case copied && copies == k:
			after()
		}
		if copied {
			copies++
		}
	})
}

// eachRunCopy calls op with a new disturbance for the first, second, …
// run copy of an operation, until one does not fire. op prepares its node,
// arms the disturbance and runs the operation.
func eachRunCopy(t *testing.T, g *graph3940, op func(arm func(id uint64, before, after func()))) {
	t.Helper()
	nodes := g.Components().Nodes
	t.Cleanup(func() { record.SetOnRunCopy(nodes, nil) })
	for k := range maxCopies3940 {
		var fired atomic.Bool
		op(func(id uint64, before, after func()) { disturbCopy3940(nodes, k, &fired, id, before, after) })
		record.SetOnRunCopy(nodes, nil)
		if t.Failed() {
			t.Fatalf("run copy %d disturbed", k)
		}
		if !fired.Load() {
			if k == 0 {
				t.Fatal("the operation copied no run")
			}
			return
		}
	}
	t.Fatalf("the operation copied the run more than %d times", maxCopies3940)
}

// open3940 opens a store whose background purge is held off by a pinned
// snapshot, so that only the test's goroutine reads its nodes.
func open3940(t *testing.T) *graph3940 {
	t.Helper()
	g := openDense(t, denseModes[0])
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	return g
}

// must3940 fails the test on err.
func must3940(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// commit3940 runs fn in a transaction and commits it.
func commit3940(ctx context.Context, t *testing.T, g *graph3940, fn func(tx *tx3940) error) uint64 {
	t.Helper()
	ts, err := g.UpdateTS(ctx, fn)
	must3940(t, err)
	return ts
}

// begin3940 starts a transaction, runs fn in it and leaves it in flight.
func begin3940(ctx context.Context, t *testing.T, g *graph3940, fn func(tx *tx3940) error) *tx3940 {
	t.Helper()
	tx, err := g.Begin(ctx)
	must3940(t, err)
	must3940(t, fn(tx))
	return tx
}

// node3940 commits a node with label L and property p, its body in a run.
func node3940(ctx context.Context, t *testing.T, g *graph3940, extra ...paged.Property) (id uint64) {
	t.Helper()
	commit3940(ctx, t, g, func(tx *tx3940) (err error) {
		props := append([]paged.Property{{Key: "p", Value: value.StringValue(committed3940)}}, extra...)
		id, err = tx.CreateNode(ctx, []string{"L"}, props)
		return err
	})
	return id
}

// set3940 returns a write of the string property key of node id.
func set3940(ctx context.Context, id uint64, key, v string) func(*tx3940) error {
	return func(tx *tx3940) error { return tx.SetNodeProperty(ctx, id, key, value.StringValue(v)) }
}

// run3940 returns the run of the newest version of node id; 0 when the body is
// in the slot.
func run3940(ctx context.Context, t *testing.T, g *graph3940, id uint64) record.PagePtr {
	t.Helper()
	rec, err := g.Components().Nodes.Read(ctx, id, new(record.NodeBuffer))
	must3940(t, err)
	return rec.Slot.DynRef
}

// moved3940 is begin3940 for a single write fn of node id that moves its body
// out of its run: the committed version then still names that run, and its
// before-image carries no copy of the body.
func moved3940(ctx context.Context, t *testing.T, g *graph3940, id uint64, fn func(*tx3940) error) *tx3940 {
	t.Helper()
	before := run3940(ctx, t, g, id)
	tx := begin3940(ctx, t, g, fn)
	if before.IsNull() || run3940(ctx, t, g, id) == before {
		t.Fatalf("node %d: the body did not move out of a run", id)
	}
	return tx
}

// relabel3940 replaces label L of node id by M: a body of the same length.
func relabel3940(ctx context.Context, id uint64) func(*tx3940) error {
	return func(tx *tx3940) error {
		if _, err := tx.RemoveLabel(ctx, id, "L"); err != nil {
			return err
		}
		_, err := tx.AddLabel(ctx, id, "M")
		return err
	}
}

// labelToken3940 returns the token id of a label.
func labelToken3940(ctx context.Context, t *testing.T, g *graph3940, name string) uint32 {
	t.Helper()
	id, ok, err := g.TokenIDs().Label(ctx, name)
	if err != nil || !ok {
		t.Fatalf("label %s: %v, %v", name, ok, err)
	}
	return uint32(id) + 1 // lpg ids are token ids − 1
}

// checkNode3940 reads node id at s through the visibility layer, its body and
// its labels, and checks that it is the committed version.
func checkNode3940(ctx context.Context, t *testing.T, g *graph3940, id uint64, v *paged.ReadView[int, float64], label uint32) {
	t.Helper()
	view, ok, err := g.Components().Vis.Node(ctx, id, v.Snapshot(), new(record.VisBuffer))
	if err != nil || !ok {
		t.Errorf("Node: exists %t, %v", ok, err)
		return
	}
	body, err := view.Parse(g.Components().Nodes.EntryBytes())
	if err != nil {
		t.Errorf("Node: %v", err)
		return
	}
	if !bytes.Contains(body.PropBlock(), []byte(committed3940)) {
		t.Errorf("Node returned a body without the committed value of p: %q", body.PropBlock())
	}
	if got := body.AppendLabels(nil); !slices.Equal(got, []uint32{label}) {
		t.Errorf("Node returned labels %v, want [%d]", got, label)
	}
}

func checkLabels3940(ctx context.Context, t *testing.T, g *graph3940, id uint64, v *paged.ReadView[int, float64], label uint32) {
	t.Helper()
	l, ok, err := g.Components().Vis.NodeLabels(ctx, id, v.Snapshot(), new(record.VisBuffer))
	if err != nil || !ok {
		t.Errorf("NodeLabels: exists %t, %v", ok, err)
		return
	}
	if has, _ := l.Has(label); !has || l.Count() != 1 {
		t.Errorf("NodeLabels returned %d labels, label %d among them: %t; want it alone", l.Count(), label, has)
	}
}

// inPlace3940 are writes that rewrite the run of a node3940 node in place.
var inPlace3940 = []struct {
	name  string
	write func(ctx context.Context, id uint64) func(*tx3940) error
}{
	{"equal length", func(ctx context.Context, id uint64) func(*tx3940) error { return set3940(ctx, id, "p", rolledBack3940) }},
	{"other length", func(ctx context.Context, id uint64) func(*tx3940) error { return set3940(ctx, id, "p", shorter3940) }},
	{"labels", relabel3940},
}

// TestReadDuringRolledBackRewrite: a run copied between a write in place and
// its rollback is not taken for the committed body, by a reader or by a writer
// that builds the next version on it.
func TestReadDuringRolledBackRewrite(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	node3940(ctx, t, g)
	commit3940(ctx, t, g, relabel3940(ctx, node3940(ctx, t, g))) // creates token M
	label := labelToken3940(ctx, t, g, "L")
	for _, w := range inPlace3940 {
		// disturb arms a rolled-back write around the copy.
		disturb := func(arm func(uint64, func(), func()), id uint64) {
			var tx *tx3940
			arm(id, func() { tx = begin3940(ctx, t, g, w.write(ctx, id)) }, func() { must3940(t, tx.Rollback(ctx)) })
		}
		for name, check := range map[string]func(context.Context, *testing.T, *graph3940, uint64, *paged.ReadView[int, float64], uint32){
			"node": checkNode3940, "node labels": checkLabels3940,
		} {
			t.Run(w.name+"/"+name, func(t *testing.T) {
				eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
					id := node3940(ctx, t, g)
					s := g.BeginRead()
					defer g.EndRead(s)
					disturb(arm, id)
					check(ctx, t, g, id, g.PagedView(s).(*paged.ReadView[int, float64]), label)
				})
			})
		}
		t.Run(w.name+"/writer", func(t *testing.T) {
			eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
				id := node3940(ctx, t, g)
				disturb(arm, id)
				_, err := g.UpdateTS(ctx, set3940(ctx, id, "q", "x"))
				record.SetOnRunCopy(g.Components().Nodes, nil)
				if err != nil {
					t.Errorf("write: %v", err)
					return
				}
				s := g.BeginRead()
				defer g.EndRead(s)
				checkNode3940(ctx, t, g, id, g.PagedView(s).(*paged.ReadView[int, float64]), label)
			})
		})
	}
}

// TestOlderVersionRewrittenAfterRollback: a reader walks from an in-flight
// version, whose write moved the body to a new run, to the committed one. The
// writer rolls back and another rewrites the committed version's run in place
// before the reader copies it.
func TestOlderVersionRewrittenAfterRollback(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	commit3940(ctx, t, g, relabel3940(ctx, node3940(ctx, t, g)))
	label := labelToken3940(ctx, t, g, "L")
	for _, w := range inPlace3940 {
		for name, check := range map[string]func(context.Context, *testing.T, *graph3940, uint64, *paged.ReadView[int, float64], uint32){
			"node": checkNode3940, "node labels": checkLabels3940,
		} {
			t.Run(w.name+"/"+name, func(t *testing.T) {
				eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
					id := node3940(ctx, t, g)
					s := g.BeginRead()
					defer g.EndRead(s)
					inFlight := moved3940(ctx, t, g, id, set3940(ctx, id, "grow", strings.Repeat("c", 900)))
					arm(id, func() {
						must3940(t, inFlight.Rollback(ctx))
						inFlight = begin3940(ctx, t, g, w.write(ctx, id))
					}, func() {})
					check(ctx, t, g, id, g.PagedView(s).(*paged.ReadView[int, float64]), label)
					record.SetOnRunCopy(g.Components().Nodes, nil)
					must3940(t, inFlight.Rollback(ctx))
				})
			})
		}
	}
}

// TestDensePlacementRewrittenAfterRollback: a relationship of a dense type is
// created at a node whose newest version is another writer's; the placement
// reads the committed version that writer replaced.
func TestDensePlacementRewrittenAfterRollback(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	hub := node3940(ctx, t, g)
	commit3940(ctx, t, g, func(tx *tx3940) error {
		for range threshold(g) + 1 {
			spoke, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			if _, err := tx.CreateRel(ctx, hub, spoke, "T", 1, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if !hasSubtree(ctx, t, g, hub) {
		t.Fatal("the hub is not dense")
	}
	// The hub keeps the long run that held its inline adjacency. Move its body
	// into the slot and back, to a run of its present length.
	commit3940(ctx, t, g, func(tx *tx3940) error { _, err := tx.RemoveNodeProperty(ctx, hub, "p"); return err })
	if !run3940(ctx, t, g, hub).IsNull() {
		t.Fatal("the hub's body did not move into its slot")
	}
	commit3940(ctx, t, g, set3940(ctx, hub, "p", committed3940))
	eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
		inFlight := moved3940(ctx, t, g, hub, set3940(ctx, hub, "grow", strings.Repeat("c", 900)))
		creator := begin3940(ctx, t, g, func(*tx3940) error { return nil })
		arm(hub, func() {
			must3940(t, inFlight.Rollback(ctx))
			inFlight = begin3940(ctx, t, g, set3940(ctx, hub, "p", shorter3940))
		}, func() {})
		spoke, err := creator.CreateNode(ctx, nil, nil)
		must3940(t, err)
		if _, err := creator.CreateRel(ctx, hub, spoke, "T", 1, nil); err != nil {
			t.Errorf("CreateRel: %v", err)
		}
		record.SetOnRunCopy(g.Components().Nodes, nil)
		must3940(t, creator.Rollback(ctx))
		must3940(t, inFlight.Rollback(ctx))
	})
}

// noPurge3940 ends the record purger chain of the index purger under test.
type noPurge3940 struct{}

func (noPurge3940) PurgeRecord(context.Context, undo.PurgeTx, *undo.Record) (undo.ReleasedID, error) {
	return undo.ReleasedID{}, nil
}

// superseded3940 commits write, an update of node id, and returns its
// transaction and its UPDATE undo record as purge sees them. The update is not
// the newest write when purge runs: the test puts an in-flight one over it.
func superseded3940(ctx context.Context, t *testing.T, g *graph3940, id uint64, write func(*tx3940) error) (undo.PurgeTx, undo.Record) {
	t.Helper()
	ts := commit3940(ctx, t, g, write)
	c := g.Components()
	nr, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
	must3940(t, err)
	var rb undo.ReadBuffer
	r, err := c.Undo.Read(ctx, nr.Slot.Header.UndoPtr, undo.Expect{Kind: undo.KindUpdate, TargetKind: undo.TargetNode, TargetID: id}, &rb)
	must3940(t, err)
	rec := r
	rec.Image, rec.Key = slices.Clone(r.Image), slices.Clone(r.Key) // r aliases rb
	return undo.PurgeTx{TxID: rec.TxID, CommitTS: ts, State: undo.TxCommitted}, rec
}

// edge3940 returns a value of p for which a node's body is in a run with one
// label and in the slot without labels: removing the label then moves the body
// in one write.
func edge3940(ctx context.Context, t *testing.T, g *graph3940) string {
	t.Helper()
	for n := range 128 {
		v := strings.Repeat("a", n)
		var with, without uint64
		commit3940(ctx, t, g, func(tx *tx3940) (err error) {
			props := []paged.Property{{Key: "p", Value: value.StringValue(v)}}
			if with, err = tx.CreateNode(ctx, []string{"L"}, props); err != nil {
				return err
			}
			without, err = tx.CreateNode(ctx, nil, props)
			return err
		})
		if !run3940(ctx, t, g, with).IsNull() {
			if !run3940(ctx, t, g, without).IsNull() {
				break
			}
			return v
		}
	}
	t.Fatal("no body length is in a run with a label and in the slot without")
	return ""
}

// purge3940 purges the superseded update of a node while a write that moved
// the body away is rolled back and another rewrites the run in place.
type purge3940 struct {
	name       string
	purger     undo.RecordPurger
	superseded func(id uint64) func(*tx3940) error // the committed update purge handles
	moves      func(id uint64) func(*tx3940) error // the write in flight over it
	rewrites   func(id uint64) func(*tx3940) error // the write in place after its rollback
	// recheck, when set, replaces the record purge handles: the re-check of a
	// rolled-back index insert.
	recheck func(id uint64) (undo.PurgeTx, undo.Record)
	check   func(t *testing.T, id uint64)
}

// TestPurgeOfVersionRewrittenAfterRollback: purge of a version looks for what
// the next version still references. That version's run is rewritten in place
// before purge reads it, by a write that is rolled back later. Purge must
// neither fail nor remove an index entry, or free a value, that the version
// still needs.
func TestPurgeOfVersionRewrittenAfterRollback(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	c := g.Components()
	node3940(ctx, t, g)
	label := labelToken3940(ctx, t, g, "L")
	edge := edge3940(ctx, t, g)
	big := strings.Repeat("e", 3*record.BigValueBytes)
	ip, err := index.NewPurger(c.Indexes, noPurge3940{})
	must3940(t, err)
	rp, err := record.NewSlotPurger(record.SlotPurgerConfig{
		Nodes: c.Nodes, Chains: c.Chains, Free: c.FreeIDs, Undo: c.Undo, Status: c.Status,
	})
	must3940(t, err)

	entry := purge3940{
		name: "index entry", purger: ip,
		superseded: func(id uint64) func(*tx3940) error {
			return func(tx *tx3940) error {
				if _, err := tx.RemoveNodeProperty(ctx, id, "big"); err != nil {
					return err
				}
				return set3940(ctx, id, "p", edge)(tx)
			}
		},
		moves: func(id uint64) func(*tx3940) error {
			return func(tx *tx3940) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err }
		},
		rewrites: func(id uint64) func(*tx3940) error {
			return func(tx *tx3940) error {
				if err := set3940(ctx, id, "p", edge+"12345678")(tx); err != nil {
					return err
				}
				_, err := tx.RemoveLabel(ctx, id, "L")
				return err
			}
		},
		check: func(t *testing.T, id uint64) {
			s := g.BeginRead()
			defer g.EndRead(s)
			cur := c.Indexes.Labels().Scan(ctx, label, id, id+1, g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot())
			defer cur.Close()
			if !cur.Next() {
				t.Errorf("node %d is gone from the label index (%v)", id, cur.Err())
			}
		},
	}
	recheck := entry
	recheck.name = "index entry re-check"
	recheck.recheck = func(id uint64) (undo.PurgeTx, undo.Record) {
		// The no-flip IDXBIT record of label L of node id (store/index
		// logNoFlipBit), as a rolled-back AddLabel leaves it.
		return undo.PurgeTx{State: undo.TxRolledBack}, undo.Record{
			Kind: undo.KindIndexBit, TreeID: btree.TreeLabelIndex,
			KeyWords: [2]uint64{uint64(label)<<32 | 1, id >> 6}, Bit: uint8(id & 63),
		}
	}

	for _, tc := range []purge3940{entry, recheck, {
		name: "overflow chain", purger: rp,
		superseded: func(id uint64) func(*tx3940) error { return set3940(ctx, id, "q", strings.Repeat("d", 400)) },
		moves:      func(id uint64) func(*tx3940) error { return set3940(ctx, id, "grow", strings.Repeat("c", 900)) },
		// The chain reference of big is replaced by bytes of the same length,
		// so that the body differs only in what it references.
		rewrites: func(id uint64) func(*tx3940) error {
			return set3940(ctx, id, "big", strings.Repeat("f", 3*record.BigValueBytes))
		},
		check: func(t *testing.T, id uint64) {
			s := g.BeginRead()
			defer g.EndRead(s)
			v, ok, err := g.PagedView(s).(*paged.ReadView[int, float64]).NodePropertyOf(ctx, graph.NodeID(id), "big")
			if err != nil || !ok {
				t.Errorf("value of node %d after purge: exists %t, %v", id, ok, err)
			} else if got, _ := v.String(); got != big {
				t.Errorf("value of node %d changed by purge: %d bytes, want %d", id, len(got), len(big))
			}
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
				id := node3940(ctx, t, g, paged.Property{Key: "big", Value: value.StringValue(big)})
				ptx, rec := superseded3940(ctx, t, g, id, tc.superseded(id))
				if tc.recheck != nil {
					ptx, rec = tc.recheck(id)
				}
				inFlight := moved3940(ctx, t, g, id, tc.moves(id))
				arm(id, func() {
					must3940(t, inFlight.Rollback(ctx))
					inFlight = begin3940(ctx, t, g, tc.rewrites(id))
				}, func() {})
				if _, err := tc.purger.PurgeRecord(ctx, ptx, &rec); err != nil {
					t.Errorf("purge: %v", err)
				}
				record.SetOnRunCopy(c.Nodes, nil)
				must3940(t, inFlight.Rollback(ctx))
				tc.check(t, id)
			})
		})
	}
}

// TestReadBoundedUnderRolledBackRewrites: when every optimistic attempt of a
// read is hit, the read ends with the committed body all the same, copied
// under the node page's shared latch.
func TestReadBoundedUnderRolledBackRewrites(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	id := node3940(ctx, t, g)
	nodes := g.Components().Nodes
	const optimistic = 4 // attempts before the latched copy
	copies, busy := 0, false
	var tx *tx3940
	record.SetOnRunCopy(nodes, func(got uint64, copied bool) {
		switch {
		case got != id || busy:
			return
		case copied:
			copies++
		}
		if copies > optimistic || !copied && copies == optimistic {
			return // latched: a write would wait for this goroutine
		}
		busy = true
		defer func() { busy = false }()
		if copied {
			must3940(t, tx.Rollback(ctx))
		} else {
			tx = begin3940(ctx, t, g, set3940(ctx, id, "p", rolledBack3940))
		}
	})
	t.Cleanup(func() { record.SetOnRunCopy(nodes, nil) })
	rec, err := nodes.Read(ctx, id, new(record.NodeBuffer))
	must3940(t, err)
	if copies != optimistic+1 {
		t.Errorf("the read copied the run %d times, want %d", copies, optimistic+1)
	}
	if !bytes.Contains(rec.Body, []byte(committed3940)) {
		t.Error("the read returned a body without the committed value")
	}
}

// TestLabelListDuringRolledBackRewrite: label lists of one and of two labels
// fill the same bytes, so a rolled-back AddLabel or RemoveLabel leaves a run of
// the committed length. Read with the committed label count it was reported as
// "id list padding not zero" and "id list not strictly ascending".
func TestLabelListDuringRolledBackRewrite(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	add := func(id uint64) func(*tx3940) error {
		return func(tx *tx3940) error { _, err := tx.AddLabel(ctx, id, "M"); return err }
	}
	remove := func(id uint64) func(*tx3940) error {
		return func(tx *tx3940) error { _, err := tx.RemoveLabel(ctx, id, "M"); return err }
	}
	for _, tc := range []struct {
		name   string
		labels int // of the committed node
		write  func(id uint64) func(*tx3940) error
	}{{"add", 1, add}, {"remove", 2, remove}} {
		for _, read := range []string{"node", "node labels"} {
			t.Run(tc.name+"/"+read, func(t *testing.T) {
				eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
					id := node3940(ctx, t, g)
					if tc.labels == 2 {
						commit3940(ctx, t, g, add(id))
					}
					s := g.BeginRead()
					defer g.EndRead(s)
					snap := g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot()
					var tx *tx3940
					arm(id, func() { tx = begin3940(ctx, t, g, tc.write(id)) }, func() { must3940(t, tx.Rollback(ctx)) })
					c, n := g.Components(), 0
					var err error
					if read == "node" {
						var view *record.NodeView
						if view, _, err = c.Vis.Node(ctx, id, snap, new(record.VisBuffer)); err == nil {
							var body record.NodeBody
							body, err = view.Parse(c.Nodes.EntryBytes())
							n = body.LabelCount()
						}
					} else {
						var l record.NodeLabels
						l, _, err = c.Vis.NodeLabels(ctx, id, snap, new(record.VisBuffer))
						n = l.Count()
					}
					if err != nil || n != tc.labels {
						t.Errorf("read %d labels, %v; want %d", n, err, tc.labels)
					}
				})
			})
		}
	}
}

// TestIndexPurgeKeepsEntryOfRolledBackRewrite: the index purger looks for a
// version that still has the value of an entry. A write that is rolled back
// replaces the indexed property, in place, by another of the same length, so
// that nothing but the run's bytes tells the two bodies apart. Purge must not
// take the entry of the live value for a stale one.
func TestIndexPurgeKeepsEntryOfRolledBackRewrite(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openDense(t, denseModes[0])
	c := g.Components()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{
		Name: "ix", Token: "L", PropKey: "a", Entity: record.SchemaNodes, Kind: 2, // btree
	}); err != nil {
		t.Fatal(err)
	}
	label := labelToken3940(ctx, t, g, "L")
	ixs := c.Indexes.Indexed(index.EntityNode, label)
	if len(ixs) != 1 {
		t.Fatalf("%d indexes on label L, want 1", len(ixs))
	}
	held := g.BeginRead() // holds the background purge off; after the index build, which waits for older snapshots
	t.Cleanup(func() { g.EndRead(held) })
	p, err := index.NewPurger(c.Indexes, noPurge3940{})
	must3940(t, err)

	remove := func(id uint64, keys ...string) func(*tx3940) error {
		return func(tx *tx3940) error {
			for _, k := range keys {
				if _, err := tx.RemoveNodeProperty(ctx, id, k); err != nil {
					return err
				}
			}
			return nil
		}
	}
	live := value.StringValue(strings.Repeat("v", 100))
	// replace rewrites a node's run in place: the same length without a.
	replace := func(id uint64) func(*tx3940) error {
		return func(tx *tx3940) error {
			if err := tx.SetNodeProperty(ctx, id, "b", live); err != nil {
				return err
			}
			return remove(id, "a")(tx)
		}
	}
	for _, inFlight := range []bool{false, true} {
		name := "newest version"
		if inFlight {
			name = "older version"
		}
		t.Run(name, func(t *testing.T) {
			eachRunCopy(t, g, func(arm func(uint64, func(), func())) {
				id := node3940(ctx, t, g, paged.Property{Key: "a", Value: live})
				ptx, rec := superseded3940(ctx, t, g, id, remove(id, "p"))
				var tx *tx3940
				before := func() { tx = begin3940(ctx, t, g, replace(id)) }
				after := func() { must3940(t, tx.Rollback(ctx)); tx = nil }
				if inFlight {
					// Without a the body fits the slot: one write moves it.
					tx = moved3940(ctx, t, g, id, remove(id, "a"))
					before = func() {
						must3940(t, tx.Rollback(ctx))
						tx = begin3940(ctx, t, g, replace(id))
					}
					after = func() {}
				}
				arm(id, before, after)
				if _, err := p.PurgeRecord(ctx, ptx, &rec); err != nil {
					t.Errorf("purge: %v", err)
				}
				record.SetOnRunCopy(c.Nodes, nil)
				if tx != nil {
					must3940(t, tx.Rollback(ctx))
				}
				s := g.BeginRead()
				defer g.EndRead(s)
				cur, err := ixs[0].SeekEqual(ctx, live, g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot())
				must3940(t, err)
				defer cur.Close()
				found := false
				for cur.Next() {
					found = found || cur.ID() == id
				}
				if err := cur.Err(); err != nil || !found {
					t.Errorf("the index lost node %d and its committed value (%v)", id, err)
				}
			})
		})
	}
}

// TestBeforeImageDuringRolledBackRewrite: a write builds its before-image from
// the version it has read. When that read took a rolled-back body for the
// committed one, the write's own rollback stored it as the committed version,
// permanently. The write reads the body once: until rmp #4225 it read it again for
// the before-image. Each run copy of the write is disturbed in a subtest of its
// own, and one more is looked for, so that a read added later is seen here.
func TestBeforeImageDuringRolledBackRewrite(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	nodes := g.Components().Nodes
	t.Cleanup(func() { record.SetOnRunCopy(nodes, nil) })
	commit3940(ctx, t, g, relabel3940(ctx, node3940(ctx, t, g)))
	label := labelToken3940(ctx, t, g, "L")
	addLabel := func(ctx context.Context, id uint64) func(*tx3940) error {
		return func(tx *tx3940) error { _, err := tx.AddLabel(ctx, id, "M"); return err }
	}
	const copies = 1
	reached := [copies + 1]int{}
	for k := range reached {
		for name, write := range map[string]func(context.Context, uint64) func(*tx3940) error{
			"value": inPlace3940[0].write, "label": addLabel,
		} {
			t.Run(name+"/copy "+strconv.Itoa(k), func(t *testing.T) {
				id := node3940(ctx, t, g)
				var other *tx3940
				var fired atomic.Bool
				tx := begin3940(ctx, t, g, func(*tx3940) error { return nil })
				disturbCopy3940(nodes, k, &fired, id,
					func() { other = begin3940(ctx, t, g, write(ctx, id)) },
					func() { must3940(t, other.Rollback(ctx)) })
				err := set3940(ctx, id, "p", strings.Repeat("w", 200))(tx)
				record.SetOnRunCopy(nodes, nil)
				if err != nil {
					t.Errorf("write: %v", err)
				}
				if fired.Load() {
					reached[k]++
				}
				must3940(t, tx.Rollback(ctx))
				// Nothing else runs now: the node must be the committed one.
				s := g.BeginRead()
				defer g.EndRead(s)
				checkNode3940(ctx, t, g, id, g.PagedView(s).(*paged.ReadView[int, float64]), label)
			})
		}
	}
	if want := [copies + 1]int{2, 0}; reached != want {
		t.Errorf("writes disturbed at each run copy: %v, want %v", reached, want)
	}
}
