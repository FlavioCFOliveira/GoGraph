package exec_test

import (
	"context"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// relCell returns a random row cell holding relationships, in every form a row
// carries one, and the ids it holds.
func relCell(r *rand.Rand, idSpace, maxHops int) (expr.Value, []uint64) {
	id := func() uint64 { return uint64(r.IntN(idSpace)) }
	switch r.IntN(6) {
	case 0:
		return expr.Null, nil
	case 1:
		x := id()
		return expr.IntegerValue(x), []uint64{x}
	case 2:
		x := id()
		return expr.RelationshipValue{ID: x}, []uint64{x}
	case 3:
		x := id()
		return expr.NewLazyRelationshipValue(x, "T", expr.RelSource{}, nil), []uint64{x}
	case 4: // a projected list of relationship values
		var l expr.ListValue
		var ids []uint64
		for range r.IntN(maxHops + 1) {
			x := id()
			l, ids = append(l, expr.RelationshipValue{ID: x}), append(ids, x)
		}
		return l, ids
	default: // the hop list of a variable-length expansion: src, (rel, dst, dir)…
		l := expr.ListValue{expr.IntegerValue(id())}
		var ids []uint64
		for range r.IntN(maxHops + 1) {
			x := id()
			// The node id and the direction must not be read as relationships.
			l, ids = append(l, expr.IntegerValue(x), expr.IntegerValue(id()), expr.IntegerValue(0)), append(ids, x)
		}
		return l, ids
	}
}

// TestRelUniquenessFilter compares the filter with the definition — keep a row
// when no id is on both sides — over random rows of every cell form, short lists
// and lists long enough for the sorted comparison.
func TestRelUniquenessFilter(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	outer, inner := []int{0, 2}, []int{1, 3, 9} // 9 lies beyond the row
	n := testfw.AtLeast(r, 400)
	rows := make([]exec.Row, 0, n)
	var want []int
	for i := range n {
		space, hops := 8, 3
		if i%4 == 0 {
			space, hops = 4000, 40
		}
		row := make(exec.Row, 5)
		var ids [4][]uint64
		for c := range ids {
			row[c], ids[c] = relCell(r, space, hops)
		}
		row[4] = expr.StringValue("tail")
		rows = append(rows, row)
		seen := map[uint64]bool{}
		for _, id := range append(ids[0], ids[2]...) {
			seen[id] = true
		}
		keep := true
		for _, id := range append(ids[1], ids[3]...) {
			keep = keep && !seen[id]
		}
		if keep {
			want = append(want, i)
		}
	}
	if len(want) == 0 || len(want) == len(rows) {
		t.Fatalf("the workload keeps %d of %d rows; it must do both", len(want), len(rows))
	}
	f := exec.NewRelUniquenessFilter(newSliceOperator(rows...), outer, inner)
	if err := f.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	var got []exec.Row
	for {
		var row exec.Row
		ok, err := f.Next(&row)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		got = append(got, row)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("the filter kept %d rows, want %d", len(got), len(want))
	}
	for i, w := range want {
		if &got[i][0] != &rows[w][0] {
			t.Fatalf("kept row %d is not input row %d", i, w)
		}
	}
}
