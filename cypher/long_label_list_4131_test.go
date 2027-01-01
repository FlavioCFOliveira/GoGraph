package cypher

import (
	"math"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestLongLabelConjunction_4131: a node pattern with many labels is planned in memory linear in
// their number. It took the square.
func TestLongLabelConjunction_4131(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, "CREATE (:A:B {i: 1}), (:A {i: 2})")
	const labels = 5000
	var q strings.Builder
	q.WriteString("MATCH (n:A:B")
	for i := range labels {
		q.WriteString(":L" + strconv.Itoa(i))
	}
	q.WriteString(") RETURN n.i AS i")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if rows := drainRows(t, e, q.String()); len(rows) != 0 {
		t.Fatalf("rows %v of labels nobody has", rows)
	}
	runtime.ReadMemStats(&after)
	// The square is 5000 * 5000 * 16 bytes: 400 MB.
	if n := after.TotalAlloc - before.TotalAlloc; n > 100<<20 {
		t.Errorf("%d MB allocated for %d labels", n>>20, labels)
	}
	if rows := drainRows(t, e, "MATCH (n:A:B:A) RETURN n.i AS i"); len(rows) != 1 || rows[0] != "i=1" {
		t.Errorf("rows %v, want i=1", rows)
	}
}

// TestDistinctNames_4131 holds the count of the labels of a new node to a set, and its time to
// the number of names.
func TestDistinctNames_4131(t *testing.T) {
	testfw.Begin(t)
	names := make([]string, 0, 20_020)
	for i := range 20_000 {
		names = append(names, "L"+strconv.Itoa(i))
	}
	names = append(names, names[:20]...)
	for _, tc := range []struct {
		names []string
		want  int
	}{
		{nil, 0},
		{[]string{"A"}, 1},
		{[]string{"A", "B", "A", "B", "C"}, 3},
		{names, 20_000},
		{names[19_990:], 30},
	} {
		if got := distinctNames(tc.names); got != tc.want {
			t.Errorf("%d names: %d distinct, want %d", len(tc.names), got, tc.want)
		}
	}
	fastest := func(names []string) time.Duration {
		best := time.Duration(math.MaxInt64)
		for range 3 {
			start := time.Now()
			distinctNames(names)
			best = min(best, time.Since(start))
		}
		return best
	}
	if few, many := fastest(names[:2_000]), fastest(names[:20_000]); many > 40*few+time.Millisecond {
		t.Errorf("2,000 names take %v and 20,000 take %v", few, many)
	}
}

// TestNodeWithManyLabels_4131: a node that carries all labels of a long list is found, one that
// lacks the last is not, and the labels of the node are read once: a read for each took 0.9 s
// for a node with 16,000.
func TestNodeWithManyLabels_4131(t *testing.T) {
	testfw.Begin(t)
	const labels = 4000
	e := NewEngine(lpgtest.StringFloat64(t))
	var list strings.Builder
	for i := range labels {
		list.WriteString(":L" + strconv.Itoa(i))
	}
	all := list.String()
	butLast := all[:strings.LastIndexByte(all, ':')]
	runWrite(t, e, "CREATE (n"+all+" {i: 1}), (m"+butLast+":Other {i: 2})")
	for _, tc := range []struct{ query, want string }{
		{"MATCH (n" + all + ") RETURN n.i AS i", "i=1"},
		{"MATCH (n) WITH n, n.i AS i WHERE n" + all + " RETURN i", "i=1"},
		{"MATCH (n" + butLast + ":Other) RETURN n.i AS i", "i=2"},
	} {
		if rows := drainRows(t, e, tc.query); len(rows) != 1 || rows[0] != tc.want {
			t.Errorf("%.30s…: rows %v, want %s", tc.query, rows, tc.want)
		}
	}
	// The list costs far less than one read of the node for each label, which takes the square.
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	r := pagedReader(pagedOf(e.g.ReadAt(snap)))
	names := strings.Split(all[1:], ":")
	var id uint64
	pagedWalkNodeIDs(r.ps, func(n graph.NodeID) bool { id = uint64(n); return false })
	fastest := func(test func() (bool, error)) time.Duration {
		best := time.Duration(math.MaxInt64)
		for range 5 {
			start := time.Now()
			if has, err := test(); !has || err != nil {
				t.Fatalf("the node has its labels: %v, %v", has, err)
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	whole := fastest(func() (bool, error) { return r.nodeHasLabels(id, names) })
	each := fastest(func() (has bool, err error) {
		for _, name := range names {
			if has, err = r.nodeHasLabel(id, name); !has || err != nil {
				break
			}
		}
		return has, err
	})
	if whole > each/2 {
		t.Errorf("%d labels take %v at once and %v one by one", labels, whole, each)
	}
	t.Logf("%d labels: %v at once, %v one by one", labels, whole, each)
}
