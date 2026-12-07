package quality

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// symFixture returns the symmetric CSR of the undirected edges.
func symFixture(t *testing.T, n int, edges [][2]int) *csrfix.Graph {
	t.Helper()
	src, dst := make([]graph.NodeID, 0, len(edges)), make([]graph.NodeID, 0, len(edges))
	w := make([]float64, 0, len(edges))
	for _, e := range edges {
		src, dst, w = append(src, graph.NodeID(e[0])), append(dst, graph.NodeID(e[1])), append(w, 1)
	}
	g, err := csrfix.FromArcs(csrfix.Spec{Name: "t"}, n, src, dst, w)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// TestModularity checks Newman modularity on two disjoint triangles: 0.5
// for the two triangles, 0 for one community, and -1/2 for the bipartition
// that cuts every edge of a 4-cycle.
func TestModularity(t *testing.T) {
	two := symFixture(t, 6, [][2]int{{0, 1}, {1, 2}, {0, 2}, {3, 4}, {4, 5}, {3, 5}})
	if q := modularity(two.Sym(), []int{0, 0, 0, 1, 1, 1}); q != 0.5 {
		t.Errorf("two triangles: %v, want 0.5", q)
	}
	if q := modularity(two.Sym(), []int{0, 0, 0, 0, 0, 0}); q != 0 {
		t.Errorf("one community: %v, want 0", q)
	}
	cycle := symFixture(t, 4, [][2]int{{0, 1}, {1, 2}, {2, 3}, {3, 0}})
	if q := modularity(cycle.Sym(), []int{0, 1, 0, 1}); q != -0.5 {
		t.Errorf("4-cycle alternating: %v, want -0.5", q)
	}
}

// TestNMI checks identical partitions (1, also under relabelling), an
// independent pair (0), single blocks (1) and ignored negative labels.
func TestNMI(t *testing.T) {
	for _, c := range []struct {
		a, b []int
		want float64
	}{
		{[]int{0, 0, 1, 1}, []int{5, 5, 2, 2}, 1},
		{[]int{0, 0, 1, 1}, []int{0, 1, 0, 1}, 0},
		{[]int{0, 0, 0}, []int{1, 1, 1}, 1},
		{[]int{0, 0, 1, 1, -1}, []int{3, 3, 4, 4, 9}, 1},
	} {
		if got := nmi(c.a, c.b); math.Abs(got-c.want) > 1e-15 {
			t.Errorf("nmi(%v, %v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// TestQErrorAndMedian checks the clamped q-error and the median.
func TestQErrorAndMedian(t *testing.T) {
	for _, c := range []struct {
		e, a int64
		want float64
	}{{0, 0, 1}, {10, 1, 10}, {1, 10, 10}, {0, 5, 5}, {40, 40, 1}} {
		if got := qError(c.e, c.a); got != c.want {
			t.Errorf("qError(%d, %d) = %v, want %v", c.e, c.a, got, c.want)
		}
	}
	if m := median([]float64{3, 1, 2}); m != 2 {
		t.Errorf("odd median %v", m)
	}
	if m := median([]float64{4, 1, 2, 3}); m != 2.5 {
		t.Errorf("even median %v", m)
	}
}

// TestParseProfileTable reads exact, approximate and missing estimates, an
// operator cell holding "|", and stops at Total.
func TestParseProfileTable(t *testing.T) {
	table := `+--------------------------------+----------+------+--------+-----------+
| Operator                       | Est.Rows | Rows | DbHits | Time (ms) |
+--------------------------------+----------+------+--------+-----------+
| Project                        |        - |   19 |      ? |     0.040 |
| └─ Filter                      |      ~12 |   19 |      ? |     0.026 |
|    └─ NodeByLabelScan [A|B]    |       50 |    0 |     50 |     0.003 |
+--------------------------------+----------+------+--------+-----------+
| Total                          |          |   38 | 50 + ? |     0.040 |
+--------------------------------+----------+------+--------+-----------+`
	ops, err := parseProfileTable(table)
	if err != nil {
		t.Fatal(err)
	}
	want := []opRows{{"Project", -1, 19}, {"└─ Filter", 12, 19}, {"└─ NodeByLabelScan [A|B]", 50, 0}}
	if len(ops) != len(want) {
		t.Fatalf("ops %+v", ops)
	}
	for i := range want {
		if ops[i] != want[i] {
			t.Errorf("op %d: %+v, want %+v", i, ops[i], want[i])
		}
	}
	noEst := "| Operator | Rows | Time (ms) |\n| Project | 3 | 0.1 |\n"
	if ops, err := parseProfileTable(noEst); err != nil || len(ops) != 1 || ops[0].est != -1 {
		t.Fatalf("table without Est.Rows: %+v %v", ops, err)
	}
	if _, err := parseProfileTable("no table"); err == nil {
		t.Fatal("text without a table accepted")
	}
}

// TestValidationRules checks the specification's exact, equivalence and
// epsilon matches.
func TestValidationRules(t *testing.T) {
	d := &dataset{name: "t", ids: []int64{10, 20, 30}}
	if err := exactMatch(d, "BFS", []int64{0, 1, 2}, []int64{0, 1, 2}); err != nil {
		t.Error(err)
	}
	if err := exactMatch(d, "BFS", []int64{0, 1, 3}, []int64{0, 1, 2}); !errors.Is(err, ErrMismatch) || !strings.Contains(err.Error(), "vertex 30") {
		t.Errorf("exact mismatch: %v", err)
	}
	if err := equivalenceMatch(d, "WCC", []int64{7, 7, 9}, []int64{1, 1, 2}); err != nil {
		t.Errorf("relabelled partition: %v", err)
	}
	if err := equivalenceMatch(d, "WCC", []int64{7, 7, 7}, []int64{1, 1, 2}); !errors.Is(err, ErrMismatch) {
		t.Errorf("merged components: %v", err)
	}
	if err := equivalenceMatch(d, "WCC", []int64{7, 8, 9}, []int64{1, 1, 2}); !errors.Is(err, ErrMismatch) {
		t.Errorf("split component: %v", err)
	}
	inf := math.Inf(1)
	if worst, err := epsilonMatch(d, "SSSP", []float64{0, inf, 1.00009}, []float64{0, inf, 1}); err != nil || worst < 0.00008 {
		t.Errorf("within epsilon: %v %v", worst, err)
	}
	for _, got := range [][]float64{{0, inf, 1.0002}, {1e-300, inf, 1}, {0, 5, 1}, {0, inf, math.NaN()}} {
		if _, err := epsilonMatch(d, "SSSP", got, []float64{0, inf, 1}); !errors.Is(err, ErrMismatch) {
			t.Errorf("%v accepted against [0 +Inf 1]", got)
		}
	}
}

// TestReadRef checks that a reference must list every vertex exactly once
// with a parsable value.
func TestReadRef(t *testing.T) {
	root := t.TempDir()
	const name = "example-undirected"
	if err := os.MkdirAll(filepath.Join(root, name), 0o750); err != nil {
		t.Fatal(err)
	}
	d := &dataset{root: root, name: name, ids: []int64{2, 3, 4}}
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(root, name, name+"-SSSP"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("3 1.5\n2 0\n4 infinity\n")
	got, err := readRef(d, "SSSP", parseFloat)
	if err != nil || got[0] != 0 || got[1] != 1.5 || !math.IsInf(got[2], 1) {
		t.Fatalf("readRef: %v %v", got, err)
	}
	for _, bad := range []string{"2 0\n3 1\n", "2 0\n3 1\n4 2\n4 2\n", "2 0\n3 1\n9 2\n", "2 0\n3 x\n4 1\n", "2\n"} {
		write(bad)
		if _, err := readRef(d, "SSSP", parseFloat); !errors.Is(err, ErrMismatch) {
			t.Errorf("reference %q: %v", bad, err)
		}
	}
}
