package cypher

// index_nested_loop_any_key_4216_test.go — a batch that looks nodes up by keys of any kind seeks
// the index once for each row, and never reads the label once for each row (rmp #4216).
//
// Layer: short.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// batch4216 returns the parameter $rows with n rows, whose id is the key of a node of
// [indexed4215].
func batch4216(n int) map[string]any {
	rows := make([]any, n)
	for i := range rows {
		rows[i] = map[string]any{"id": fmt.Sprintf("key-%d", 7*i)}
	}
	return map[string]any{"rows": rows}
}

// TestBatchSeeksStringKeys_4216 counts the nodes that a batch of string keys reads: one for each
// row, whatever the size of the label, in a statement that reads and in one that writes.
func TestBatchSeeksStringKeys_4216(t *testing.T) {
	testfw.Begin(t)
	const batch = 100
	reads := map[string]int64{}
	for _, size := range []int{1000, 20000} {
		e := indexed4215(t, size)
		c := countNodeReads(t, e)
		for _, q := range []string{
			"UNWIND $rows AS r MATCH (n:N {s: r.id}) RETURN n.v + 0 AS v",
			"UNWIND $rows AS r MATCH (n:N) WHERE n.s = r.id SET n.w = 1 RETURN n.w AS v",
		} {
			built := indexNestedLoopBuildCount.Load()
			c.reset()
			rows, err := drain4171(e.RunAny(t.Context(), q, batch4216(batch)))
			if err != nil || len(rows) != batch {
				t.Fatalf("%d nodes, %s: %d rows (%v)", size, q, len(rows), err)
			}
			if indexNestedLoopBuildCount.Load() == built {
				t.Fatalf("%d nodes, %s: no index nested-loop join", size, q)
			}
			// The seek hands each node on; a write moves the snapshot, so that the key of the
			// next row and the result read their nodes again.
			read := c.whole.Load()
			if first, ok := reads[q]; ok && read != first || read < batch || read > 4*batch {
				t.Errorf("%d nodes, %s: %d nodes read for %d rows, %d in the smaller label", size, q, read, batch, first)
			}
			reads[q] = read
		}
	}
}

// TestIndexNestedLoopJoin_AnyKind_4216 compares the join by the index with the hash join, row by
// row and in their order, for a property of each kind and of mixed kinds, with gaps; and pins
// where the join is not offered, as each of its rows would read the whole label.
func TestIndexNestedLoopJoin_AnyKind_4216(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const nodes = 300
	number := func(i int) string { return fmt.Sprint(i % 40) }
	text := func(i int) string { return fmt.Sprintf("'s%d'", i%40) }
	mixed := []string{"1", "1.0", "2.5", "'s1'", "true", "null", "9007199254740993", "9007199254740992.0", "0.0/0.0",
		"date('2020-01-01')", "datetime('2020-01-01T12:00Z')", "datetime('2020-01-01T13:00+01:00')", "['a']", "duration('P1D')"}
	list := func(i int) string { return fmt.Sprintf("[%d, 1.5]", i%40) }
	keys := append(slices.Clone(mixed), number(3), number(7), text(3), text(7), "3.0", "'none'", "[3, 1.5]", "{a: 1}", "[1, null]")
	for _, tc := range []struct {
		name  string
		index bool
		value func(i int) string // "null" leaves a gap
		seeks bool
	}{
		{"strings", true, text, true},
		{"integers", true, number, true},
		{"floats", true, func(i int) string { return fmt.Sprintf("%d.5", i%40) }, true},
		{"numbers with gaps", true, func(i int) string {
			if i%14 == 0 {
				return "null"
			}
			return number(i)
		}, true},
		{"numbers and strings", true, func(i int) string {
			if i%3 == 0 {
				return text(i)
			}
			return number(i)
		}, true},
		{"every kind", true, func(i int) string { return mixed[i%len(mixed)] }, true},
		{"dates", true, func(i int) string { return fmt.Sprintf("date('2020-01-%02d')", i%28+1) }, true},
		{"lists of numbers", true, list, false},
		{"no value", true, func(int) string { return "null" }, false},
		{"no index", false, text, false},
	} {
		e := NewEngine(lpgtest.StringFloat64(t))
		var q strings.Builder
		q.WriteString("CREATE (:Other)")
		for i := range nodes {
			fmt.Fprintf(&q, ", (:N {i: %d, p: %s})", i, tc.value(i))
		}
		setup := []string{q.String()}
		if tc.index {
			setup = append(setup, "CREATE INDEX FOR (n:N) ON (n.p)")
		}
		for _, q := range setup {
			if _, err := rows4171(t.Context(), e, q); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
		}
		for range 8 {
			ks := make([]string, 2+r.IntN(4))
			for i := range ks {
				ks[i] = "{k: " + keys[r.IntN(len(keys))] + "}"
			}
			q := "UNWIND [" + strings.Join(ks, ", ") + "] AS r MATCH (n:N {p: r.k}) RETURN n.i AS i, r.k AS k"
			built := indexNestedLoopBuildCount.Load()
			got := inljRun(t, e, q, nil)
			if seeks := indexNestedLoopBuildCount.Load() > built; seeks != tc.seeks {
				t.Fatalf("%s: index nested-loop join %v, want %v: %s", tc.name, seeks, tc.seeks, q)
			}
			if want := inljRunWithoutINLJ(t, e, q, nil); !slices.Equal(got, want) {
				t.Fatalf("%s: %s\n seek %q\n hash %q", tc.name, q, got, want)
			}
		}
	}
}

// TestBatchWritesAgree_4216: a statement that writes through the join, some of its rows to one
// node, leaves the graph that the hash join leaves, also when it writes the key itself.
func TestBatchWritesAgree_4216(t *testing.T) {
	testfw.Begin(t)
	rows := make([]any, 60)
	for i := range rows {
		rows[i] = map[string]any{"id": fmt.Sprintf("key-%d", i%25), "to": fmt.Sprintf("key-%d", (i+1)%25), "v": int64(i)}
	}
	for _, set := range []string{"SET n.w = r.v", "SET n.s = r.to", "REMOVE n.s", "CREATE (:N {s: r.to})"} {
		var states [2][]string
		for arm := range states {
			e := indexed4215(t, 100)
			e.disableIndexNestedLoopForTest = arm == 1
			built := indexNestedLoopBuildCount.Load()
			if _, err := drain4171(e.RunAny(t.Context(), "UNWIND $rows AS r MATCH (n:N {s: r.id}) "+set, map[string]any{"rows": rows})); err != nil {
				t.Fatalf("%s: %v", set, err)
			}
			if fired := indexNestedLoopBuildCount.Load() > built; fired != (arm == 0) {
				t.Fatalf("%s: index nested-loop join %v in arm %d", set, fired, arm)
			}
			var err error
			if states[arm], err = rows4171(t.Context(), e, "MATCH (n:N) RETURN n.k AS k, n.s AS s, n.w AS w"); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(states[0], states[1]) {
			t.Errorf("%s:\n seek %v\n hash %v", set, states[0], states[1])
		}
	}
}
