package storecheck

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestInstantPairIsAViolation: two values of one instant with different offsets under a
// UNIQUE constraint are an error of the store, which the finding explains (rmp #4025). A
// harmless finding would hide a failure of the constraint from every test that ends with a
// check of its store.
func TestInstantPairIsAViolation(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	b := simBackend(t, env)
	o := openStore(t, env, b)
	g := o.Paged()
	con, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "u", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintUnique})
	if err != nil {
		t.Fatal(err)
	}
	// Out of force, the constraint lets the pair in; its index is maintained.
	c := g.Components()
	c.Constraints.Remove(con)
	for _, offset := range []int32{0, 3600} {
		v := lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDateTime, Offset: offset})
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			_, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: v}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	closeStore(t, o)
	rep := check(t, b.input(), LevelCrossRef)
	if rep.OK() || len(rep.Findings) != 1 {
		t.Fatalf("want one violation:\n%s", rep)
	}
	f := rep.Findings[0]
	if f.Kind != KindConstraint || !strings.Contains(f.Detail, "1970-01-01T00:00Z") || !strings.Contains(f.Detail, "1970-01-01T01:00+01:00") {
		t.Errorf("finding %s, want a %s that names both offsets", f.String(), KindConstraint)
	}
}
