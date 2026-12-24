package model

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// uniqueOn is the node UNIQUE constraint on :label(uk).
func uniqueOn(label string) paged.ConstraintSpec {
	return paged.ConstraintSpec{Name: "u" + label, Token: label, PropKey: "uk", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}
}

func ukProp(v int64) []paged.Property {
	return []paged.Property{{Key: "uk", Value: value.Int64Value(v)}}
}

// TestModel_Semantics checks each write rule of the model against the paged.Tx
// godoc, on a base of nodes 1 (:A, uk=1), 2 (:A) and 3 (keyed "k"), a
// relationship 10 from 1 to 2, and a UNIQUE constraint on :A(uk).
func TestModel_Semantics(t *testing.T) {
	testfw.Begin(t)
	base := func(t *testing.T) *mgraph {
		t.Helper()
		m := New[string, int64]()
		tx := m.Begin()
		must(t, tx.CreateNode(1, []string{"A"}, ukProp(1)))
		must(t, tx.CreateNode(2, []string{"A"}, nil))
		if _, _, err := tx.CreateKeyedNode(3, "k", nil, nil); err != nil {
			t.Fatal(err)
		}
		must(t, tx.CreateRel(10, 1, 2, "T", 5, nil))
		tx.Commit()
		if _, err := m.CreateConstraint(uniqueOn("A")); err != nil {
			t.Fatal(err)
		}
		return m
	}
	cases := []struct {
		name    string
		run     func(tx *Tx[string, int64]) error
		wantErr error // nil: success
	}{
		{"delete node with relationship", func(tx *Tx[string, int64]) error { return tx.DeleteNode(1) }, paged.ErrNodeHasRelationships},
		{"delete node without relationship", func(tx *Tx[string, int64]) error { return tx.DeleteNode(3) }, nil},
		{"delete missing node", func(tx *Tx[string, int64]) error { return tx.DeleteNode(99) }, paged.ErrNodeNotFound},
		{"detach delete removes relationships", func(tx *Tx[string, int64]) error {
			if err := tx.DetachDeleteNode(2); err != nil {
				return err
			}
			return tx.DeleteRel(10) // already gone
		}, paged.ErrRelNotFound},
		{"rel to missing endpoint", func(tx *Tx[string, int64]) error { return tx.CreateRel(11, 1, 99, "T", 0, nil) }, paged.ErrNodeNotFound},
		{"set property of missing rel", func(tx *Tx[string, int64]) error { return tx.SetRelProperty(99, "p", value.Int64Value(1)) }, paged.ErrRelNotFound},
		{"unique violated by set", func(tx *Tx[string, int64]) error { return tx.SetNodeProperty(2, "uk", value.Int64Value(1)) }, index.ErrConstraintViolation},
		{"unique violated across numeric kinds", func(tx *Tx[string, int64]) error {
			return tx.SetNodeProperty(2, "uk", value.Float64Value(1))
		}, index.ErrConstraintViolation},
		{"unique set to own value", func(tx *Tx[string, int64]) error { return tx.SetNodeProperty(1, "uk", value.Int64Value(1)) }, nil},
		{"unique violated by create", func(tx *Tx[string, int64]) error { return tx.CreateNode(4, []string{"A"}, ukProp(1)) }, index.ErrConstraintViolation},
		{"unique violated by add label", func(tx *Tx[string, int64]) error {
			if err := tx.CreateNode(4, nil, ukProp(1)); err != nil {
				return err
			}
			_, err := tx.AddLabel(4, "A")
			return err
		}, index.ErrConstraintViolation},
		{"unique ignores other labels", func(tx *Tx[string, int64]) error { return tx.CreateNode(4, []string{"B"}, ukProp(1)) }, nil},
		{"unique value released in tx", func(tx *Tx[string, int64]) error {
			if _, err := tx.RemoveNodeProperty(1, "uk"); err != nil {
				return err
			}
			return tx.SetNodeProperty(2, "uk", value.Int64Value(1))
		}, nil},
		{"engine reuses a live id", func(tx *Tx[string, int64]) error { return tx.CreateNode(2, nil, nil) }, ErrIDInUse},
		{"keyed create of a live key writes nothing", func(tx *Tx[string, int64]) error {
			id, created, err := tx.CreateKeyedNode(4, "k", []string{"A"}, ukProp(1))
			if err != nil || created || id != 3 {
				return errors.New("want node 3, not created")
			}
			if n := tx.st.nodes[3]; len(n.labels) != 0 {
				return errors.New("live key's node changed")
			}
			return nil
		}, nil},
		{"merge of a live key", func(tx *Tx[string, int64]) error {
			if id, created, err := tx.MergeNode(4, "k"); err != nil || created || id != 3 {
				return errors.New("want node 3, not created")
			}
			return nil
		}, nil},
		{"key released by delete", func(tx *Tx[string, int64]) error {
			if err := tx.DeleteNode(3); err != nil {
				return err
			}
			if id, created, err := tx.MergeNode(3, "k"); err != nil || !created || id != 3 {
				return errors.New("want node 3 revived")
			}
			return nil
		}, nil},
		{"change flags", func(tx *Tx[string, int64]) error {
			if ok, _ := tx.AddLabel(1, "A"); ok {
				return errors.New("AddLabel of a carried label reported true")
			}
			if ok, _ := tx.RemoveLabel(1, "Z"); ok {
				return errors.New("RemoveLabel of a missing label reported true")
			}
			if ok, _ := tx.RemoveNodeProperty(2, "zz"); ok {
				return errors.New("RemoveNodeProperty of a missing key reported true")
			}
			if ok, _ := tx.RemoveRelProperty(10, "zz"); ok {
				return errors.New("RemoveRelProperty of a missing key reported true")
			}
			return nil
		}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			m := base(t)
			tx := m.Begin()
			err := tc.run(tx)
			tx.Rollback()
			switch {
			case tc.wantErr == nil && err != nil:
				t.Fatalf("err = %v, want success", err)
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestModel_Versions checks that a committed version is immutable under
// later transactions, that Rollback discards, and that a failing UNIQUE
// constraint declares nothing.
func TestModel_Versions(t *testing.T) {
	testfw.Begin(t)
	m := New[string, int64]()
	tx := m.Begin()
	must(t, tx.CreateNode(1, []string{"A"}, ukProp(7)))
	must(t, tx.CreateNode(2, []string{"A"}, ukProp(7)))
	must(t, tx.CreateRel(5, 1, 2, "T", 3, []paged.Property{{Key: "p", Value: value.StringValue("x")}}))
	v1 := tx.Commit()

	tx = m.Begin()
	must(t, tx.SetNodeProperty(1, "uk", value.Int64Value(8)))
	must(t, tx.SetRelWeight(5, 9))
	must(t, tx.SetRelProperty(5, "p", value.StringValue("y")))
	if _, err := tx.AddLabel(2, "B"); err != nil {
		t.Fatal(err)
	}
	v2 := tx.Commit()

	tx = m.Begin()
	must(t, tx.DetachDeleteNode(1))
	tx.Rollback()

	old, _ := m.At(v1)
	n1, _ := old.Node(1)
	n2, _ := old.Node(2)
	r5, _ := old.Rel(5)
	if uk, _ := n1.Props["uk"].Int64(); uk != 7 || len(n2.Labels) != 1 || r5.Weight != 3 {
		t.Fatalf("version %d changed by a later commit: node1 uk=%d node2 labels=%v rel weight=%d", v1, uk, n2.Labels, r5.Weight)
	}
	if s, _ := r5.Props["p"].String(); s != "x" {
		t.Fatalf("version %d rel property changed to %q", v1, s)
	}
	cur, _ := m.At(m.Version())
	if cur.Version() != v2 || cur.Order() != 2 || cur.Size() != 1 {
		t.Fatalf("rolled-back delete visible: version %d order %d size %d", cur.Version(), cur.Order(), cur.Size())
	}
	tx = m.Begin()
	must(t, tx.SetNodeProperty(2, "uk", value.Int64Value(8)))
	tx.Commit()
	if _, err := m.CreateConstraint(uniqueOn("A")); !errors.Is(err, index.ErrConstraintViolation) {
		t.Fatalf("CreateConstraint over duplicates: err = %v, want a constraint violation", err)
	}
	if v, _ := m.At(m.Version()); len(v.Constraints()) != 0 {
		t.Fatal("a failed CreateConstraint declared the constraint")
	}
	if _, ok := m.At(m.Version() + 1); ok {
		t.Fatal("At of a future version succeeded")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
