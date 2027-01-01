package lpg_test

// add_node_with_4251_test.go — WriteView.AddNodeWith (rmp #4251). What a refusal and an interruption leave behind is in
// half_write_4102_test.go. Layer: short.

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// addWhole4251 calls AddNodeWith and fails the test unless it reports created.
func addWhole4251(t *testing.T, w view4102, key string, labels []string, props []lpg.Property, created bool) {
	t.Helper()
	got, err := w.AddNodeWith(key, labels, props)
	if err != nil || got != created {
		t.Fatalf("AddNodeWith(%q) = %v, %v; want %v", key, got, err, created)
	}
}

// TestAddNodeWithEqualsTheSingleCalls_4251: the call gives the node that AddNode, SetNodeLabel and SetNodeProperty give, over an
// explicit transaction, which sees it at once, and over an implicit one.
func TestAddNodeWithEqualsTheSingleCalls_4251(t *testing.T) {
	testfw.Begin(t)
	labels := []string{"L", "M", "L"}
	props := []lpg.Property{{Key: "p", Value: lpg.Int64Value(1)}, {Key: "q", Value: lpg.StringValue("x")}, {Key: "p", Value: lpg.Int64Value(2)}}
	single := openStore4102(t, 0)
	single.must(single.g.ApplyVersioned(func(tx lpg.WriteTx) error {
		w := single.g.Writer(tx)
		errs := make([]error, 0, 2+len(labels)+len(props))
		errs = append(errs, w.AddNode("new"), w.AddNode("bare"))
		for _, l := range labels {
			errs = append(errs, w.SetNodeLabel("new", l))
		}
		for _, p := range props {
			errs = append(errs, w.SetNodeProperty("new", p.Key, p.Value))
		}
		return errors.Join(errs...)
	}))
	want := single.state()

	explicit := openStore4102(t, 0)
	explicit.must(explicit.g.ApplyVersioned(func(tx lpg.WriteTx) error {
		w := explicit.g.Writer(tx)
		addWhole4251(t, w, "new", labels, props, true)
		addWhole4251(t, w, "new", []string{"Other"}, nil, false) // the transaction sees its node
		addWhole4251(t, w, "bare", nil, nil, true)
		return nil
	}))
	if got := explicit.state(); got != want {
		t.Errorf("explicit transaction: the store has\n%s\nwant\n%s", got, want)
	}

	implicit := openStore4102(t, 0)
	w := implicit.g.Writer(lpg.WriteTx{})
	addWhole4251(t, w, "new", labels, props, true)
	addWhole4251(t, w, "bare", nil, nil, true)
	if got := implicit.state(); got != want {
		t.Errorf("implicit transactions: the store has\n%s\nwant\n%s", got, want)
	}

	// A node that has the key stays as it is, as with AddNode.
	addWhole4251(t, w, "new", []string{"Other"}, []lpg.Property{{Key: "p", Value: lpg.Int64Value(9)}}, false)
	if got := implicit.state(); got != want {
		t.Errorf("an existing key: the store has\n%s\nwant\n%s", got, want)
	}
	// After its delete the key is free again, and nothing of the old node comes back.
	implicit.must(implicit.g.RemoveNode("new"))
	addWhole4251(t, w, "new", nil, nil, true)
	if l, p := implicit.g.NodeLabels("new"), implicit.g.NodeProperties("new"); len(l)+len(p) != 0 {
		t.Errorf("the node created again has the labels %v and the properties %v", l, p)
	}
}

// TestAddNodeWithWritesOnce_4251 counts the undo records and the rewrites of one transaction: a node with labels and
// properties takes those of a bare node and one for each entry of the label index.
func TestAddNodeWithWritesOnce_4251(t *testing.T) {
	testfw.Begin(t)
	s := openStore4102(t, 0)
	one := lpg.Int64Value(1)
	// The names, and an entry of the index for each label.
	s.must(s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
		addWhole4251(t, s.g.Writer(tx), "first", []string{"A", "B"}, []lpg.Property{{Key: "p", Value: one}, {Key: "q", Value: one}}, true)
		return nil
	}))
	count := func(do func(w view4102) error) (records, rewrites uint64) {
		t.Helper()
		before := s.b.Components().Undo.Stats()
		s.must(s.g.ApplyVersioned(func(tx lpg.WriteTx) error { return do(s.g.Writer(tx)) }))
		after := s.b.Components().Undo.Stats()
		return after.Records - before.Records, after.Overwrites - before.Overwrites
	}
	bare, bareRewrites := count(func(w view4102) error { return w.AddNode("bare") })
	whole, wholeRewrites := count(func(w view4102) error {
		_, err := w.AddNodeWith("whole", []string{"A", "B"}, []lpg.Property{{Key: "p", Value: one}, {Key: "q", Value: one}})
		return err
	})
	single, singleRewrites := count(func(w view4102) error {
		return errors.Join(w.AddNode("single"), w.SetNodeLabel("single", "A"), w.SetNodeLabel("single", "B"),
			w.SetNodeProperty("single", "p", one), w.SetNodeProperty("single", "q", one))
	})
	if whole != bare+2 || bareRewrites != 0 || wholeRewrites != 0 {
		t.Errorf("the whole node took %d undo records and %d rewrites, a bare one %d and %d", whole, wholeRewrites, bare, bareRewrites)
	}
	if single+singleRewrites != whole+4 {
		t.Errorf("the single calls took %d undo records and %d rewrites; want one write more than the %d of the whole node for each of the 4 calls",
			single, singleRewrites, whole)
	}
}

// TestAddNodeWithConstraints_4251: a duplicate under a UNIQUE constraint is refused by the call and dooms the transaction. A
// missing property under a NOT NULL constraint is refused by the commit, and an ended transaction refuses the call.
func TestAddNodeWithConstraints_4251(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	s := openStore4102(t, 0)
	for _, c := range []paged.ConstraintSpec{
		{Name: "u", Token: "U", PropKey: "k", Entity: record.SchemaNodes, Kind: index.ConstraintUnique},
		{Name: "n", Token: "N", PropKey: "k", Entity: record.SchemaNodes, Kind: index.ConstraintNotNull},
	} {
		if _, err := s.b.CreateConstraint(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	key := []lpg.Property{{Key: "k", Value: lpg.Int64Value(7)}}
	addWhole4251(t, s.g.Writer(lpg.WriteTx{}), "holder", []string{"U", "N"}, key, true)
	before := s.state()

	tx := s.g.BeginVersionedTx()
	w := s.g.Writer(tx)
	addWhole4251(t, w, "other", nil, nil, true)
	created, err := w.AddNodeWith("twin", []string{"U"}, key)
	var ce *index.ConstraintError
	if !errors.As(err, &ce) || ce.Reason != index.ReasonDuplicate || created {
		t.Errorf("a duplicate value: created %v, %v; want an index.ConstraintError", created, err)
	}
	if err := w.AddNode("later"); !errors.Is(err, paged.ErrWriteFailed) {
		t.Errorf("the next write after the duplicate: %v, want paged.ErrWriteFailed", err)
	}
	s.g.EndVersionedTx(tx)
	if err := tx.Err(); !errors.As(err, &ce) {
		t.Errorf("the end after the duplicate: %v, want the error of the call", err)
	}
	if _, err := w.AddNodeWith("late", nil, nil); err == nil {
		t.Error("the call through an ended transaction is not refused")
	}

	err = s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
		addWhole4251(t, s.g.Writer(tx), "null", []string{"N"}, nil, true)
		return nil
	})
	if ce = nil; !errors.As(err, &ce) {
		t.Errorf("a missing value: the commit gives %v, want an index.ConstraintError", err)
	}
	if after := s.state(); after != before {
		t.Errorf("the store has\n%s\nwant\n%s", after, before)
	}
}
