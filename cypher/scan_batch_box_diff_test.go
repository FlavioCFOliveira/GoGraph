package cypher

// scan_batch_box_diff_test.go — rmp #2211: queries whose rows come from batch-
// boxed scan NodeIDs return the same answers an independent oracle computes from
// the graph directly, including rows retained past their batch (collect, sort,
// aggregation), int/float comparison and NULL handling.
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestScanBatchBoxing_Differential(t *testing.T) {
	const pad, n = 300, 600 // pad pushes every :P id past the 0..255 static range
	g := lpg.New[string, float64](adjlist.Config{})
	for i := range pad {
		if err := g.AddNode(fmt.Sprintf("pad%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	ids := make([]int64, n)
	for i := range n {
		k := fmt.Sprintf("p%d", i)
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeLabel(k, "P"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(k, "v", lpg.Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
		id, _ := g.AdjList().Mapper().Lookup(k)
		ids[i] = int64(id)
	}
	eng := NewEngine(g)

	run := func(q string) [][]expr.Value {
		t.Helper()
		r, err := eng.Run(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var out [][]expr.Value
		for r.Next() {
			row := make([]expr.Value, len(r.Columns()))
			for c := range row {
				row[c] = r.ValueAt(c)
			}
			out = append(out, row)
		}
		if err := r.Err(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		_ = r.Close()
		return out
	}
	scalar := func(q string) expr.Value {
		t.Helper()
		rows := run(q)
		if len(rows) != 1 || len(rows[0]) != 1 {
			t.Fatalf("%s: want one value, got %v", q, rows)
		}
		return rows[0][0]
	}

	var sumIDs, sumMod3 [3]int64
	var total int64
	for i, id := range ids {
		total += id
		sumIDs[i%3] += id
		sumMod3[i%3]++
	}
	sortedDesc := slices.Clone(ids)
	slices.Sort(sortedDesc)
	slices.Reverse(sortedDesc)

	// collect: every id retained in one list.
	lv, ok := scalar(`MATCH (n:P) RETURN collect(id(n))`).(expr.ListValue)
	if !ok || len(lv) != n {
		t.Fatalf("collect(id(n)) = %v", lv)
	}
	got := make([]int64, n)
	for i, v := range lv {
		got[i] = int64(v.(expr.IntegerValue))
	}
	slices.Sort(got)
	want := slices.Clone(ids)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Error("collect(id(n)) does not hold exactly the :P ids")
	}

	// sort: every row retained until the sort emits.
	rows := run(`MATCH (n:P) RETURN id(n) AS i ORDER BY i DESC`)
	if len(rows) != n {
		t.Fatalf("ORDER BY returned %d rows", len(rows))
	}
	for i, r := range rows {
		if r[0] != expr.Value(expr.IntegerValue(sortedDesc[i])) {
			t.Fatalf("ORDER BY row %d = %v, want %d", i, r[0], sortedDesc[i])
		}
	}

	// aggregation: grouped sums of ids and counts.
	for _, r := range run(`MATCH (n:P) RETURN n.v % 3 AS g, count(*) AS c, sum(id(n)) AS s`) {
		gi := int64(r[0].(expr.IntegerValue))
		if r[1] != expr.Value(expr.IntegerValue(sumMod3[gi])) || r[2] != expr.Value(expr.IntegerValue(sumIDs[gi])) {
			t.Errorf("group %d = (%v, %v), want (%d, %d)", gi, r[1], r[2], sumMod3[gi], sumIDs[gi])
		}
	}
	// retained node values, re-read after the collect.
	if v := scalar(`MATCH (n:P) WITH collect(n) AS ns UNWIND ns AS m RETURN sum(id(m))`); v != expr.Value(expr.IntegerValue(total)) {
		t.Errorf("sum over collected nodes = %v, want %d", v, total)
	}
	// int/float cross-type comparison.
	if v := scalar(`MATCH (n:P) WHERE id(n) = toFloat(id(n)) RETURN count(*)`); v != expr.Value(expr.IntegerValue(n)) {
		t.Errorf("id(n) = toFloat(id(n)) held for %v rows, want %d", v, n)
	}
	half := float64(ids[n/2]) + 0.5
	wantBelow := int64(0)
	for _, id := range ids {
		if float64(id) < half {
			wantBelow++
		}
	}
	if v := scalar(fmt.Sprintf(`MATCH (n:P) WHERE id(n) < %v RETURN count(*)`, half)); v != expr.Value(expr.IntegerValue(wantBelow)) {
		t.Errorf("id(n) < %v held for %v rows, want %d", half, v, wantBelow)
	}
	// NULL: a missing property compared with an id is NULL, never true.
	if v := scalar(`MATCH (n:P) WHERE n.missing = id(n) OR n.missing <> id(n) RETURN count(*)`); v != expr.Value(expr.IntegerValue(0)) {
		t.Errorf("NULL comparison held for %v rows, want 0", v)
	}
	if v := scalar(`MATCH (n:P) RETURN count(n.missing)`); v != expr.Value(expr.IntegerValue(0)) {
		t.Errorf("count(n.missing) = %v, want 0", v)
	}
}
