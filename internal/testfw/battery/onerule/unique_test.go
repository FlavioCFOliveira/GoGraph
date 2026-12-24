package onerule_test

// UNIQUE through the storage engine: nodes and relationships, a constraint created over
// values that exist, and a store that an earlier version wrote.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	sindex "github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

type txT = paged.Tx[string, float64]

// carrier is a kind of entity that a UNIQUE constraint is on.
type carrier struct {
	name   string
	entity record.SchemaEntity
	create func(ctx context.Context, tx *txT, v lpg.PropertyValue) (uint64, error)
	remove func(ctx context.Context, tx *txT, id uint64) error
	touch  func(ctx context.Context, tx *txT, id uint64) error // changes another property
}

var carriers = []carrier{
	{
		"node", record.SchemaNodes,
		func(ctx context.Context, tx *txT, v lpg.PropertyValue) (uint64, error) {
			return tx.CreateNode(ctx, []string{"Q"}, []paged.Property{{Key: "p", Value: v}})
		},
		func(ctx context.Context, tx *txT, id uint64) error { return tx.DeleteNode(ctx, id) },
		func(ctx context.Context, tx *txT, id uint64) error {
			return tx.SetNodeProperty(ctx, id, "other", lpg.Int64Value(1))
		},
	},
	{
		"relationship", record.SchemaRelationships,
		func(ctx context.Context, tx *txT, v lpg.PropertyValue) (uint64, error) {
			n, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return 0, err
			}
			return tx.CreateRel(ctx, n, n, "Q", 1, []paged.Property{{Key: "p", Value: v}})
		},
		func(ctx context.Context, tx *txT, id uint64) error { return tx.DeleteRel(ctx, id) },
		func(ctx context.Context, tx *txT, id uint64) error {
			return tx.SetRelProperty(ctx, id, "other", lpg.Int64Value(1))
		},
	},
}

// storedValues returns the table as the store holds it.
func (b *bench) storedValues() []lpg.PropertyValue {
	b.t.Helper()
	out := make([]lpg.PropertyValue, len(b.vals))
	g := b.s.Graph()
	rows := b.must("UNWIND range(0, size($l) - 1) AS i CREATE (n:V {p: $l[i]}) RETURN id(n), i", params{"l": b.list})
	snap := g.BeginRead()
	defer g.EndRead(snap)
	view, _ := g.PagedView(snap).(*paged.ReadView[string, float64])
	for _, row := range rows {
		props, err := view.NodePropertiesOf(b.ctx, graph.NodeID(index(row[0])))
		if err != nil {
			b.t.Fatal(err)
		}
		out[index(row[1])] = props["p"]
	}
	return out
}

// severalForms returns the places of the values, numbers apart, that equal one written in
// another way.
func (b *bench) severalForms() []int {
	var out []int
	for i := range b.vals {
		for j := range b.vals {
			if i != j && b.eq[i][j] && table[i] != table[j] && b.vals[i].String() != b.vals[j].String() {
				if _, isNumber := number(b.vals[i]); !isNumber {
					out = append(out, i)
					break
				}
			}
		}
	}
	return out
}

// TestUniqueInTheStore asks for a sample of the values and for all that equal another one:
// a constraint refuses exactly the values that equal one it holds, whether they are written
// under it, or it is created over them, or an earlier version accepted them.
func TestUniqueInTheStore(t *testing.T) {
	b := open(t)
	defer b.summary()
	vals := b.storedValues()
	g := b.s.Graph()
	ctx := b.ctx
	several := b.severalForms()
	asked := slices.Concat(b.asked(), several)
	refused := func(err error) bool {
		var c *sindex.ConstraintError
		if err != nil && !errors.As(err, &c) {
			t.Fatal(err)
		}
		return err != nil
	}
	errUndo := errors.New("undo")
	for _, k := range carriers {
		spec := paged.ConstraintSpec{Name: "q " + k.name, Token: "Q", PropKey: "p", Entity: k.entity, Kind: sindex.ConstraintUnique}
		commit := func(is ...int) (ids []uint64) {
			t.Helper()
			if err := g.Update(ctx, func(tx *txT) error {
				ids = ids[:0]
				for _, i := range is {
					id, err := k.create(ctx, tx, vals[i])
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
		remove := func(ids []uint64) {
			t.Helper()
			if err := g.Update(ctx, func(tx *txT) error {
				for _, id := range ids {
					if err := k.remove(ctx, tx, id); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		// tryAll writes each value and rolls it back.
		tryAll := func(place string, i int) {
			t.Helper()
			for j := range vals {
				err := g.Update(ctx, func(tx *txT) error {
					if _, err := k.create(ctx, tx, vals[j]); err != nil {
						return err
					}
					return errUndo
				})
				if errors.Is(err, errUndo) {
					err = nil
				}
				if got, want := refused(err), equivalent(b.vals[i], b.vals[j]); got != want {
					b.disagree(place, i, j, fmt.Sprintf("refused: %t", got), want)
				}
			}
		}

		// The creation of a constraint over two values.
		for _, i := range asked {
			for n, j := range b.r.Perm(len(vals)) {
				same := equivalent(b.vals[i], b.vals[j])
				if !same && n > 3 {
					continue
				}
				ids := commit(i, j)
				con, err := g.CreateConstraint(ctx, spec)
				if got := refused(err); got != same {
					b.disagree("creation of UNIQUE, "+k.name, i, j, fmt.Sprintf("refused: %t", got), same)
				}
				if err == nil {
					if err := g.Update(ctx, func(tx *txT) error { return tx.DropSchema(ctx, con) }); err != nil {
						t.Fatal(err)
					}
				}
				remove(ids)
			}
		}

		con, err := g.CreateConstraint(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		c := g.Components()
		for _, i := range asked {
			ids := commit(i)
			tryAll("UNIQUE, "+k.name, i)
			remove(ids)

			// A store of an earlier version: the constraint accepted each way to write one
			// instant. Here it is out of force while they are written; its index is not.
			c.Constraints.Remove(con)
			var others []int
			for j := range vals {
				if j != i && equivalent(b.vals[i], b.vals[j]) {
					others = append(others, j)
				}
			}
			ids = commit(others...)
			if err := c.Constraints.Load(ctx, c.Schema); err != nil {
				t.Fatal(err)
			}
			if len(others) > 1 {
				// The members of a pair stay usable.
				if err := g.Update(ctx, func(tx *txT) error { return k.touch(ctx, tx, ids[0]) }); err != nil {
					t.Errorf("a change of another property of %s %d, one of a pair: %v", k.name, ids[0], err)
				}
			}
			if len(others) > 0 {
				tryAll("UNIQUE over an earlier store, "+k.name, i)
			}
			remove(ids)
		}

		// Such a pair stays: the check of the store at the end of the test takes it for no
		// damage.
		c.Constraints.Remove(con)
		commit(slices.Index(table, "datetime('2020-01-01T12:00:00Z')"), slices.Index(table, "datetime('2020-01-01T13:00:00+01:00')"))
		if err := c.Constraints.Load(ctx, c.Schema); err != nil {
			t.Fatal(err)
		}
	}
}
