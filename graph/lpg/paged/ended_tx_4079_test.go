package paged_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

type tx4079 = *paged.Tx[string, int64]

// val4079 is the property v = i.
func val4079(i int64) []paged.Property {
	return []paged.Property{{Key: "v", Value: lpg.Int64Value(i)}}
}

// changed4079 returns the number of counters tx changed.
func changed4079(tx tx4079) int {
	if d := tx.CountDeltas(); d != nil {
		return d.Len()
	}
	return 0
}

// ends4079 are the ways to end a transaction.
var ends4079 = []struct {
	name string
	end  func(context.Context, tx4079) error
}{
	{"Commit", func(ctx context.Context, tx tx4079) error { return tx.Commit(ctx) }},
	{"CommitTS", func(ctx context.Context, tx tx4079) error { _, err := tx.CommitTS(ctx); return err }},
	{"Rollback", func(ctx context.Context, tx tx4079) error { return tx.Rollback(ctx) }},
}

// TestEndedTx_SecondEndTouchesNoOther: a transaction that is ended again, as a deferred
// Rollback does, at any moment of another one, returns ErrTxDone and leaves the other alone,
// also after a crash (rmp #4079).
func TestEndedTx_SecondEndTouchesNoOther(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	want := map[string]bool{} // node key: must it exist
	n := 0
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	create := func(tx tx4079, exists bool) {
		t.Helper()
		n++
		key := fmt.Sprint("n", n)
		_, _, err := tx.CreateKeyedNode(ctx, key, nil, val4079(int64(n)))
		must(err)
		want[key] = exists
	}
	begin := func() tx4079 {
		t.Helper()
		tx, err := g.Begin(ctx)
		must(err)
		return tx
	}
	for _, first := range ends4079 {
		for _, second := range ends4079 {
			for _, wrote := range []bool{true, false} { // a transaction that only read has less to end
				for moment := range 4 {
					name := fmt.Sprintf("%s then %s, wrote %t, moment %d", first.name, second.name, wrote, moment)
					a := begin()
					if wrote {
						create(a, first.name != "Rollback")
					}
					must(first.end(ctx, a))
					again := func(at int) {
						t.Helper()
						if at != moment {
							return
						}
						if err := second.end(ctx, a); !errors.Is(err, paged.ErrTxDone) {
							t.Errorf("%s: %v, want ErrTxDone", name, err)
						}
					}
					b := begin()
					again(0)
					create(b, true)
					again(1)
					c := begin() // got the object of b, had a's second end returned it
					create(c, false)
					b.NextStatement()
					create(b, true)
					again(2)
					must(b.MarkCommitting())
					again(3)
					if err := b.Commit(ctx); err != nil {
						t.Fatalf("%s: the other transaction does not commit: %v", name, err)
					}
					if err := c.Rollback(ctx); err != nil {
						t.Fatalf("%s: the third transaction does not roll back: %v", name, err)
					}
				}
			}
		}
	}
	check := func(when string) {
		t.Helper()
		snap := s.Graph().BeginRead()
		defer s.Graph().EndRead(snap)
		v := s.Graph().PagedView(snap).(*paged.ReadView[string, int64])
		wrong := 0
		for key, exists := range want {
			_, ok, err := v.NodeIDOf(ctx, key)
			must(err)
			if ok != exists {
				wrong++
			}
		}
		if wrong > 0 {
			t.Errorf("%s: %d of %d nodes are there and should not be, or are lost", when, wrong, len(want))
		}
	}
	check("before the crash")
	s.Crash(storetest.CrashProcess)
	must(s.Reopen(ctx))
	check("after the crash")
	must(s.Close(ctx))
}

// TestEndedTx_EveryMethod: every method of an ended transaction that can fail returns
// ErrTxDone while another transaction runs, the others answer for their own transaction, and
// the other transaction commits what it wrote and nothing else.
func TestEndedTx_EveryMethod(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openKeyed(t)
	var node, rel uint64
	if err := g.Update(ctx, func(tx tx4079) (err error) {
		if node, _, err = tx.CreateKeyedNode(ctx, "seed", []string{"L"}, val4079(1)); err != nil {
			return err
		}
		rel, err = tx.CreateRel(ctx, node, node, "R", 0, val4079(1))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	con := &index.Constraint{}
	two := lpg.Int64Value(2)
	fails := map[string]func(tx tx4079) error{
		"AddLabel":        func(tx tx4079) error { _, err := tx.AddLabel(ctx, node, "X"); return err },
		"AddLabels":       func(tx tx4079) error { _, err := tx.AddLabels(ctx, node, []string{"X", "Y"}); return err },
		"RemoveLabel":     func(tx tx4079) error { _, err := tx.RemoveLabel(ctx, node, "L"); return err },
		"RemoveLabels":    func(tx tx4079) error { _, err := tx.RemoveLabels(ctx, node, []string{"L"}); return err },
		"AdvanceSnapshot": func(tx tx4079) error { _, err := tx.AdvanceSnapshot(); return err },
		"Commit":          func(tx tx4079) error { return tx.Commit(ctx) },
		"CommitTS":        func(tx tx4079) error { _, err := tx.CommitTS(ctx); return err },
		"Rollback":        func(tx tx4079) error { return tx.Rollback(ctx) },
		"MarkCommitting":  func(tx tx4079) error { return tx.MarkCommitting() },
		"CreateKeyedNode": func(tx tx4079) error { _, _, err := tx.CreateKeyedNode(ctx, "x", nil, nil); return err },
		"CreateNode":      func(tx tx4079) error { _, err := tx.CreateNode(ctx, []string{"L"}, val4079(2)); return err },
		"CreateRel":       func(tx tx4079) error { _, err := tx.CreateRel(ctx, node, node, "R", 0, val4079(2)); return err },
		"CreateSchema": func(tx tx4079) error {
			_, err := tx.CreateSchema(ctx, record.SchemaDef{Name: "i", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2, TokenID: 1, PropKeyID: 1})
			return err
		},
		"DropSchema":       func(tx tx4079) error { return tx.DropSchema(ctx, 1) },
		"SetSchemaState":   func(tx tx4079) error { return tx.SetSchemaState(ctx, 1, record.SchemaOnline) },
		"SchemaTree":       func(tx tx4079) error { _, _, err := tx.SchemaTree(ctx, 1); return err },
		"DeleteNode":       func(tx tx4079) error { return tx.DeleteNode(ctx, node) },
		"DetachDeleteNode": func(tx tx4079) error { return tx.DetachDeleteNode(ctx, node) },
		"DeleteRel":        func(tx tx4079) error { return tx.DeleteRel(ctx, rel) },
		"EditNodeProperties": func(tx tx4079) error {
			_, _, err := tx.EditNodeProperties(ctx, node, paged.PropEdit{Set: val4079(2)})
			return err
		},
		"EditRelProperties": func(tx tx4079) error {
			_, _, err := tx.EditRelProperties(ctx, rel, paged.PropEdit{Set: val4079(2)})
			return err
		},
		"SetNodeProperties":  func(tx tx4079) error { return tx.SetNodeProperties(ctx, node, val4079(2)) },
		"SetRelProperties":   func(tx tx4079) error { return tx.SetRelProperties(ctx, rel, val4079(2)) },
		"SetNodeProperty":    func(tx tx4079) error { return tx.SetNodeProperty(ctx, node, "v", two) },
		"SetRelProperty":     func(tx tx4079) error { return tx.SetRelProperty(ctx, rel, "v", two) },
		"RemoveNodeProperty": func(tx tx4079) error { _, err := tx.RemoveNodeProperty(ctx, node, "v"); return err },
		"RemoveRelProperty":  func(tx tx4079) error { _, err := tx.RemoveRelProperty(ctx, rel, "v"); return err },
		"SetRelWeight":       func(tx tx4079) error { return tx.SetRelWeight(ctx, rel, 2) },
		"InsertUnique":       func(tx tx4079) error { return tx.InsertUnique(ctx, con, two, node) },
		"MergeNode":          func(tx tx4079) error { _, _, err := tx.MergeNode(ctx, "x"); return err },
		"NodeID":             func(tx tx4079) error { _, _, err := tx.NodeID(ctx, "other"); return err },
		"NodeKey":            func(tx tx4079) error { _, _, err := tx.NodeKey(ctx, node); return err },
		"ValidateNode":       func(tx tx4079) error { return tx.ValidateNode(ctx, node) },
		"NextSynthKeyValue":  func(tx tx4079) error { _, err := tx.NextSynthKeyValue(ctx, new(lpg.KeySequence)); return err },
	}
	// The methods without an error answer what they did when the transaction ended.
	type answers struct {
		start, id uint64
		cid       uint32
		snap      mvcc.Snapshot
		created   int
		doomed    *mvcc.Conflict
		deltas    int
		failure   error
		fate      error
	}
	ask := func(tx tx4079) answers {
		return answers{tx.StartTS(), tx.TxID(), tx.CID(), tx.Snapshot(), len(tx.CreatedNodes(nil)), tx.Doomed(), changed4079(tx), tx.ReadFailure(), tx.CommitState()}
	}
	silent := []string{"StartTS", "TxID", "CID", "Snapshot", "CreatedNodes", "Doomed", "CountDeltas", "ReadFailure", "CommitState", "NextStatement", "AddDegree", "View"}
	typ := reflect.TypeFor[tx4079]()
	for i := range typ.NumMethod() {
		name := typ.Method(i).Name
		listed := fails[name] != nil
		for _, s := range silent {
			listed = listed || s == name
		}
		if !listed {
			t.Errorf("the test does not know the method %s", name)
		}
	}
	for _, end := range ends4079 {
		for name, call := range fails {
			a, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.CreateNode(ctx, nil, nil); err != nil {
				t.Fatal(err)
			}
			id, start, cid := a.TxID(), a.StartTS(), a.CID()
			if err := end.end(ctx, a); err != nil {
				t.Fatal(err)
			}
			b, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := b.CreateKeyedNode(ctx, "other", []string{"M"}, nil); err != nil {
				t.Fatal(err)
			}
			b.NextStatement()
			before := changed4079(b)
			if err := call(a); !errors.Is(err, paged.ErrTxDone) {
				t.Errorf("%s after %s: %v, want ErrTxDone", name, end.name, err)
			}
			got := ask(a)
			if got.id != id || got.start != start || got.cid != cid || got.snap.TxID != id || got.created > 1 || got.doomed != nil || got.deltas != 0 || got.failure != nil {
				t.Errorf("after %s and %s the ended transaction answers %+v, was txid %#x, start %d, cid %d", end.name, name, got, id, start, cid)
			}
			a.NextStatement()
			a.AddDegree(node, 1, record.DirOut, 1)
			if b.CID() != 2 || changed4079(b) != before {
				t.Errorf("%s: the ended transaction changed the running one", name)
			}
			if err := b.Rollback(ctx); err != nil {
				t.Fatalf("%s after %s: the running transaction: %v", name, end.name, err)
			}
		}
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	v := g.PagedView(snap).(*paged.ReadView[string, int64])
	if p, ok, err := v.NodePropertyOf(ctx, graph.NodeID(node), "v"); err != nil || !ok || p != lpg.Int64Value(1) {
		t.Errorf("the seed node has v = %v, %t, %v", p, ok, err)
	}
	if l, err := v.NodeLabelsOf(ctx, graph.NodeID(node)); err != nil || fmt.Sprint(l) != "[L]" {
		t.Errorf("the seed node has the labels %v, %v", l, err)
	}
}

// TestEndedTx_ViewAndCursors: what was taken from a transaction before it ended, or is
// taken after, reads nothing once it has ended, above all not what another one has not
// committed.
func TestEndedTx_ViewAndCursors(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openKeyed(t)
	if err := g.Update(ctx, func(tx tx4079) error {
		for i := range 5 {
			id, _, err := tx.CreateKeyedNode(ctx, fmt.Sprint("n", i), []string{"L"}, val4079(int64(i)))
			if err != nil {
				return err
			}
			if _, err := tx.CreateRel(ctx, id, id, "R", 0, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	label, _, err := g.Tokens().Lookup(ctx, record.TokenLabel, "L")
	if err != nil {
		t.Fatal(err)
	}
	// A node whose labels and one of whose values are not in its record.
	labels := make([]string, 300)
	for i := range labels {
		labels[i] = fmt.Sprint("M", i)
	}
	var long uint64
	if err := g.Update(ctx, func(tx tx4079) (err error) {
		long, err = tx.CreateNode(ctx, labels, []paged.Property{{Key: "long", Value: lpg.StringValue(strings.Repeat("x", 100_000))}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, end := range ends4079 {
		a, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		kept := a.View()
		k, s := kept.PagedKernel(), kept.PagedSnapshot()
		nodes, moved := k.NodeCursor(), k.NodeCursor()
		rels, trav, scan := k.RelCursor(), k.RelTraversalCursor(), k.LabelScanCursor()
		nodes.Scan(ctx, s, 0, 0)
		moved.Scan(ctx, s, 0, 0)
		if !moved.Next() {
			t.Fatal("no node")
		}
		rels.Scan(ctx, s, 0, 0)
		trav.Init(ctx, s, moved.ID(), record.Both, nil)
		scan.InitLabel(ctx, s, label, 0, 0)
		on, prop, other := k.NodeCursor(), k.PropertyCursor(), k.PropertyCursor()
		if ok, err := on.Single(ctx, s, long); err != nil || !ok {
			t.Fatalf("the long node: %t, %v", ok, err)
		}
		if err := on.Properties(prop); err != nil || !prop.Next() || !prop.OutOfLine() {
			t.Fatalf("the long value: %v", err)
		}
		if err := end.end(ctx, a); err != nil {
			t.Fatal(err)
		}
		b, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := b.CreateKeyedNode(ctx, "secret", []string{"L"}, nil); err != nil {
			t.Fatal(err)
		}
		b.NextStatement()
		// Cursors that stand on the node: what they have not read is gone.
		if _, err := prop.Value(); !errors.Is(err, graph.ErrViewClosed) {
			t.Errorf("%s: a long value is read after the end: %v", end.name, err)
		}
		if _, err := on.Labels(nil); !errors.Is(err, graph.ErrViewClosed) {
			t.Errorf("%s: chained labels are read after the end: %v", end.name, err)
		}
		if err := on.Properties(other); !errors.Is(err, graph.ErrViewClosed) {
			t.Errorf("%s: properties are read after the end: %v", end.name, err)
		}
		on.Close()
		prop.Close()
		other.Close()
		for name, v := range map[string]*paged.ReadView[string, int64]{"kept": kept, "taken after the end": a.View()} {
			if _, ok, err := v.NodeIDOf(ctx, "secret"); ok || !errors.Is(err, paged.ErrTxDone) || !errors.Is(err, graph.ErrViewClosed) {
				t.Errorf("%s, a view %s: found %t, %v, want ErrTxDone", end.name, name, ok, err)
			}
			if _, err := v.Order(ctx); !errors.Is(err, paged.ErrTxDone) {
				t.Errorf("%s, a view %s: Order: %v, want ErrTxDone", end.name, name, err)
			}
			for range v.Nodes(ctx) {
				t.Errorf("%s, a view %s yields a node", end.name, name)
			}
			if !errors.Is(v.Err(), paged.ErrTxDone) {
				t.Errorf("%s, a view %s: Err: %v, want ErrTxDone", end.name, name, v.Err())
			}
			if v.PagedCountDeltas() != nil || v.PagedSnapshot().TxID == b.TxID() {
				t.Errorf("%s, a view %s sees the running transaction", end.name, name)
			}
			_, err := k.NodeExists(ctx, v.PagedSnapshot(), 0)
			if !errors.Is(err, graph.ErrViewClosed) {
				t.Errorf("%s, a view %s: NodeExists at its snapshot: %v", end.name, name, err)
			}
		}
		for _, c := range []struct {
			name string
			next func() bool
			err  func() error
			end  func()
		}{
			{"node scan", nodes.Next, nodes.Err, nodes.Close},
			{"node scan under way", moved.Next, moved.Err, moved.Close},
			{"relationship scan", rels.Next, rels.Err, rels.Close},
			{"traversal", trav.Next, trav.Err, trav.Close},
			{"label scan", scan.Next, scan.Err, scan.Close},
		} {
			if c.next() || !errors.Is(c.err(), graph.ErrViewClosed) {
				t.Errorf("%s: a %s of the ended transaction goes on: %v", end.name, c.name, c.err())
			}
			c.end()
		}
		if err := b.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// TestClosedView_PositionedCursor: a cursor that stands on a node at the snapshot of a view
// reads no value from a chain once the view is closed.
func TestClosedView_PositionedCursor(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openKeyed(t)
	var node, rel uint64
	long := []paged.Property{{Key: "long", Value: lpg.StringValue(strings.Repeat("x", 100_000))}}
	if err := g.Update(ctx, func(tx tx4079) (err error) {
		if node, err = tx.CreateNode(ctx, nil, long); err != nil {
			return err
		}
		rel, err = tx.CreateRel(ctx, node, node, "R", 0, long)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for name, position := range map[string]func(*kernel.PropertyCursor, mvcc.Snapshot) (bool, error){
		"node":         func(pc *kernel.PropertyCursor, s mvcc.Snapshot) (bool, error) { return pc.InitNode(ctx, s, node) },
		"relationship": func(pc *kernel.PropertyCursor, s mvcc.Snapshot) (bool, error) { return pc.InitRel(ctx, s, rel) },
	} {
		v, err := g.View(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pc := g.Kernel().PropertyCursor()
		if ok, err := position(pc, v.(*paged.ReadView[string, int64]).Snapshot()); err != nil || !ok || !pc.Next() {
			t.Fatalf("%s: %t, %v", name, ok, err)
		}
		v.Close()
		if _, err := pc.Value(); !errors.Is(err, graph.ErrViewClosed) {
			t.Errorf("%s: a long value is read after the view closed: %v", name, err)
		}
		pc.Close()
	}
	var zero kernel.NodeCursor
	zero.Close() // holds nothing
}

// cursor4079 is any cursor over ids. The functions call the methods of the cursor: a method
// value would keep the state the cursor had when it was taken.
type cursor4079 struct {
	next  func() bool
	id    func() uint64
	err   func() error
	close func()
}

// TestClosedCursor_SecondCloseTouchesNoOther: a cursor closed twice, as a deferred Close does,
// leaves the cursor of another reader alone, and a closed cursor reads nothing.
func TestClosedCursor_SecondCloseTouchesNoOther(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openKeyed(t)
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "i", Token: "L", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	const n = 5
	var ids, rels []uint64
	if err := g.Update(ctx, func(tx tx4079) error {
		ids, rels = nil, nil
		for i := range n {
			id, _, err := tx.CreateKeyedNode(ctx, fmt.Sprint("n", i), []string{"L"}, val4079(int64(i)))
			if err != nil {
				return err
			}
			rel, err := tx.CreateRel(ctx, id, id, "R", 0, nil)
			if err != nil {
				return err
			}
			ids, rels = append(ids, id), append(rels, rel)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	s := g.PagedView(snap).(*paged.ReadView[string, int64]).Snapshot()
	k := g.Kernel()
	token := func(kind record.TokenKind, name string) uint32 {
		id, ok, err := g.Tokens().Lookup(ctx, kind, name)
		if err != nil || !ok {
			t.Fatalf("token %s: %t, %v", name, ok, err)
		}
		return id
	}
	label, relType := token(record.TokenLabel, "L"), token(record.TokenRelType, "R")
	idx, ok := k.FindIndex(s, index.EntityNode, label, token(record.TokenPropKey, "v"))
	if !ok {
		t.Fatal("no index")
	}
	seek := func(from int) *index.Bound { return &index.Bound{Value: lpg.Int64Value(int64(from))} }
	// Each opens a cursor over the entities from number from on, with their ids.
	for _, c := range []struct {
		name string
		want []uint64
		open func(from int) cursor4079
	}{
		{"kernel node", ids, func(from int) cursor4079 {
			c := k.NodeCursor()
			c.Scan(ctx, s, ids[from], 0)
			return cursor4079{func() bool { return c.Next() }, func() uint64 { return c.ID() }, func() error { return c.Err() }, c.Close}
		}},
		{"kernel relationship", rels, func(from int) cursor4079 {
			c := k.RelCursor()
			c.Scan(ctx, s, rels[from], 0)
			return cursor4079{func() bool { return c.Next() }, func() uint64 { return c.ID() }, func() error { return c.Err() }, c.Close}
		}},
		{"kernel label scan", ids, func(from int) cursor4079 {
			c := k.LabelScanCursor()
			c.InitLabel(ctx, s, label, ids[from], 0)
			return cursor4079{func() bool { return c.Next() }, func() uint64 { return c.ID() }, func() error { return c.Err() }, c.Close}
		}},
		{"kernel index seek", ids, func(from int) cursor4079 {
			c := k.IndexSeekCursor()
			c.SeekRange(ctx, s, idx, seek(from), nil)
			return cursor4079{func() bool { return c.Next() }, func() uint64 { return c.ID() }, func() error { return c.Err() }, c.Close}
		}},
		{"kernel traversal", rels[:1], func(from int) cursor4079 {
			c := k.RelTraversalCursor()
			c.Init(ctx, s, ids[from], record.Outgoing, []uint32{relType})
			return cursor4079{func() bool { return c.Next() }, func() uint64 { return c.RelID() }, func() error { return c.Err() }, c.Close}
		}},
		{"kernel property", []uint64{0}, func(from int) cursor4079 {
			c := k.PropertyCursor()
			if ok, err := c.InitNode(ctx, s, ids[from]); err != nil || !ok {
				t.Fatalf("InitNode: %t, %v", ok, err)
			}
			return cursor4079{func() bool { return c.Next() }, func() uint64 { v, _ := c.Int64(); return uint64(v) }, func() error { return c.Err() }, c.Close}
		}},
		{"index token", ids, func(from int) cursor4079 {
			c := g.Components().Indexes.Labels().Scan(ctx, label, ids[from], 0, s)
			return cursor4079{func() bool { return c.Next() }, func() uint64 { return c.ID() }, func() error { return c.Err() }, c.Close}
		}},
		{"index property", ids, func(from int) cursor4079 {
			c, err := idx.SeekRange(ctx, seek(from), nil, s)
			if err != nil {
				t.Fatal(err)
			}
			return cursor4079{func() bool { return c.Next() }, func() uint64 { return c.ID() }, func() error { return c.Err() }, c.Close}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for round := range 8 {
				twice := func(x cursor4079) {
					defer func() { _ = recover() }() // the invariant build refuses a second Close
					x.close()
				}
				first := c.open(0)
				first.close()
				second := c.open(0)
				var got []uint64
				if second.next() {
					got = append(got, second.id())
				}
				twice(first)
				third := c.open(n - 1) // got the state of second, had the second Close returned it
				for second.next() {
					got = append(got, second.id())
				}
				if err := second.err(); err != nil || fmt.Sprint(got) != fmt.Sprint(c.want) {
					t.Fatalf("round %d: another reader finds %v, %v, want %v", round, got, err, c.want)
				}
				second.close()
				if !third.next() {
					t.Fatalf("round %d: the third reader finds nothing: %v", round, third.err())
				}
				third.close()
				func() {
					defer func() { _ = recover() }()
					if first.next() || first.err() == nil {
						t.Errorf("a closed cursor reads on, or does not say that it is closed")
					}
				}()
			}
		})
	}
}
