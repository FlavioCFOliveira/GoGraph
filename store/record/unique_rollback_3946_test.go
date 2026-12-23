package record_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestUniqueCheckDuringRollback: a UNIQUE check reads the value that another
// transaction in flight has written, stored in an overflow chain, after that
// transaction's rollback freed the chain and another node took its pages. The
// value is free then: the check must let the write succeed, or report a
// conflict, never corruption. Every chain read of the check is preceded by the
// rollback in turn (rmp #3946).
func TestUniqueCheckDuringRollback(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openDense(t, denseModes[0])
	c := g.Components()
	for _, k := range []paged.ConstraintSpec{
		{Name: "n", Token: "L", PropKey: "u", Entity: record.SchemaNodes, Kind: index.ConstraintUnique},
		{Name: "r", Token: "T", PropKey: "u", Entity: record.SchemaRelationships, Kind: index.ConstraintUnique},
	} {
		if _, err := g.CreateConstraint(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []bool{false, true} {
		name := "node"
		if rel {
			name = "relationship"
		}
		t.Run(name, func(t *testing.T) {
			for k := 0; ; k++ {
				big := strings.Repeat(string(rune('a'+k%26)), 40<<10)
				// Each transaction has an end node of its own, so that only the
				// value can conflict.
				var ends [2]uint64
				commit3940(ctx, t, g, func(tx *tx3940) (err error) {
					for i := range ends {
						if ends[i], err = tx.CreateNode(ctx, nil, nil); err != nil {
							return err
						}
					}
					return nil
				})
				create := func(tx *tx3940, end uint64) (uint64, error) {
					props := []paged.Property{{Key: "u", Value: value.StringValue(big)}}
					if rel {
						return tx.CreateRel(ctx, end, end, "T", 1, props)
					}
					return tx.CreateNode(ctx, []string{"L"}, props)
				}
				var id uint64
				writer := begin3940(ctx, t, g, func(tx *tx3940) (err error) { id, err = create(tx, ends[0]); return err })
				checker, err := g.Begin(ctx)
				must3940(t, err)
				reads, fired := 0, false
				record.SetOnStep(c.Dyn, func(at record.Step, got uint64) {
					if at != record.StepChain || got != id || fired { // in this order: purge calls the seam for other ids
						return
					}
					reads++
					if reads <= k {
						return
					}
					fired = true
					must3940(t, writer.Rollback(ctx))
					commit3940(ctx, t, g, func(tx *tx3940) error { // takes the freed pages
						for range 4 {
							other := []paged.Property{{Key: "o", Value: value.StringValue(strings.Repeat("o", 40<<10))}}
							if _, err := tx.CreateNode(ctx, nil, other); err != nil {
								return err
							}
						}
						return nil
					})
				})
				_, err = create(checker, ends[1])
				record.SetOnStep(c.Dyn, nil)
				if fired && err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
					t.Errorf("rollback before chain read %d: %v", k, err)
				}
				if !fired && !errors.Is(err, mvcc.ErrSerializationConflict) {
					t.Errorf("the value of a transaction in flight: %v, want a conflict", err)
				}
				must3940(t, checker.Rollback(ctx))
				if !fired {
					must3940(t, writer.Rollback(ctx))
					if k == 0 {
						t.Error("the check read no chain")
					}
					return
				}
				if t.Failed() {
					return
				}
			}
		})
	}
}
