package cypher

// node_handover_4144_test.go — a node that a scan or a seek has read is not read again by the
// expressions above it (rmp #4144).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestScanHandsItsNodesOn_4144 counts the reads that follow a scan or a seek: none. A scan that
// throws its node away costs one more for each row.
func TestScanHandsItsNodesOn_4144(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seedPeople4193(t, e)
	if _, err := rows4171(t.Context(), e, "CREATE INDEX FOR (n:Person) ON (n.name)"); err != nil {
		t.Fatal(err)
	}
	c := countNodeReads(t, e)
	for _, tc := range []struct {
		q    string
		rows int
		read int64 // nodes, each once
	}{
		{"MATCH (p:Person) WHERE p.name CONTAINS '3' RETURN p.age + 0 AS v", people4193 / 10, -1},
		{"MATCH (p:Person) RETURN p", people4193, people4193},
		{"MATCH (p:Person) RETURN p.name + '' AS n ORDER BY p.age + 0", people4193, people4193},
		{"MATCH (p:Person) RETURN p ORDER BY p.age", people4193, -1},
		{"MATCH (p:Person) WHERE p.name = 'n3' RETURN p.age + 0 AS v", people4193 / 10, people4193 / 10},
		{"MATCH (p:Person) WHERE p.name = 'n3' RETURN labels(p) AS l, p.age + 0 AS v", people4193 / 10, people4193 / 10},
		// Numbers are sought in the range index, which the plan leaves alone for a label with
		// fewer than rangeSeekMinLabelPopulation nodes: a scan, and each node is read once.
		{"MATCH (p:Seek) WHERE p.i = 7 RETURN p.age + 0 AS v", 1, people4193},
	} {
		if plan := explainOK(t, e, tc.q); strings.Contains(plan, "NodeByIndex") != (tc.read == people4193/10) {
			t.Fatalf("%s: another access path than the counts are for:\n%s", tc.q, plan)
		}
		c.reset()
		rows, err := rows4171(t.Context(), e, tc.q)
		if err != nil || len(rows) != tc.rows {
			t.Fatalf("%s: %d rows, want %d (%v)", tc.q, len(rows), tc.rows, err)
		}
		whole, handed := c.whole.Load(), c.handed.Load()
		if tc.read < 0 { // read in batches or one by one, but no node twice
			if whole > people4193 {
				t.Errorf("%s: %d reads of %d nodes", tc.q, whole, people4193)
			}
			continue
		}
		if whole != tc.read || handed != whole {
			t.Errorf("%s: %d reads, %d of them of the scan or the seek, want %d", tc.q, whole, handed, tc.read)
		}
	}
	// Both ends of a relationship: the first stays while the second changes.
	c.reset()
	rows, err := rows4171(t.Context(), e, "MATCH (p:Person)-[:R]->(f) WHERE p.age < f.age RETURN p.i AS a, f.i AS b")
	if err != nil || len(rows) == 0 {
		t.Fatalf("%d rows (%v)", len(rows), err)
	}
	if got := c.whole.Load(); got > 4*people4193 {
		t.Errorf("%d reads for %d nodes with 3 relationships each: the first node was read for each row", got, people4193)
	}
}

// TestSeekOfManyNodes_4144: the nodes of a seek wait for the expressions, all of them.
func TestSeekOfManyNodes_4144(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	for _, q := range []string{
		"CREATE INDEX FOR (n:K) ON (n.k)",
		"UNWIND range(1, 60) AS i CREATE (:K {k: 'k' + (i % 2), a: i, s: 'text ' + i})",
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	c := countNodeReads(t, e)
	const many = "MATCH (n:K) WHERE n.k = 'k1' RETURN n.a + 0 AS a, n.s + '' AS s"
	const one = "MATCH (n:K) WHERE n.k = 'k1' WITH n WHERE n.a = 3 RETURN n.s AS s, n.k + '' AS k"
	for _, q := range []string{many, one} {
		if plan := explainOK(t, e, q); !strings.Contains(plan, "NodeByIndexSeek") {
			t.Fatalf("%s: no seek:\n%s", q, plan)
		}
	}
	rows, err := rows4171(t.Context(), e, many)
	if err != nil || len(rows) != 30 {
		t.Fatalf("%d rows (%v)", len(rows), err)
	}
	if whole, handed := c.whole.Load(), c.handed.Load(); whole != 30 || handed != 30 {
		t.Errorf("%d reads, %d of them of the seek, want 30", whole, handed)
	}
	// An entry of the index that is out of date: the node has moved to the other key.
	old, err := e.BeginReadTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback() }()
	read := func(q string) string {
		got, err := drain4171(old.Exec(q, nil))
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(got)
	}
	before := read(one)
	if _, err := rows4171(t.Context(), e, "MATCH (n:K {a: 3}) SET n.k = 'k0', n.s = 'new'"); err != nil {
		t.Fatal(err)
	}
	if got := read(one); got != before {
		t.Errorf("the old snapshot reads %s, before the change %s", got, before)
	}
	if got, err := rows4171(t.Context(), e, one); err != nil || len(got) != 0 {
		t.Errorf("after the change: %v (%v)", got, err)
	}
	if _, err := rows4171(t.Context(), e, "MATCH (n:K {a: 3}) DETACH DELETE n"); err != nil {
		t.Fatal(err)
	}
	if got := read(one); got != before {
		t.Errorf("the old snapshot reads %s after the deletion, before %s", got, before)
	}
}

// TestKeptNodesUnderWriters_4144 compares the rows of an engine that keeps nodes with those of
// one that keeps none, at one snapshot, while writers change the nodes.
func TestKeptNodesUnderWriters_4144(t *testing.T) {
	env := testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seedPeople4193(t, e)
	for _, q := range []string{
		"CREATE INDEX FOR (n:J) ON (n.k)",
		"UNWIND range(0, 399) AS i CREATE (:J {k: i, v: i * 2})",
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	joins := indexNestedLoopBuildCount.Load()
	writer := NewEngineWithOptions(e.g, EngineOptions{})
	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	for range 2 {
		draws := make([][3]int, 200)
		for i := range draws {
			draws[i] = [3]int{env.Rand().IntN(people4193), env.Rand().IntN(30), env.Rand().IntN(4)}
		}
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				d := draws[i%len(draws)]
				q := []string{
					fmt.Sprintf("MATCH (n:Seek {i: %d}) SET n.age = %d, n.name = 'n' + %d", d[0], d[1], d[1]%10),
					fmt.Sprintf("MATCH (n:Seek {i: %d}) REMOVE n:Person", d[0]),
					fmt.Sprintf("MATCH (n:Seek {i: %d}) SET n:Person", d[0]),
					fmt.Sprintf("MATCH (n:J) WHERE n.k = %d SET n.v = %d", d[0], d[1]),
				}[d[2]]
				if _, err := rows4171(ctx, writer, q); err != nil && ctx.Err() == nil && !errors.Is(err, ErrSerializationConflict) {
					t.Errorf("%s: %v", q, err)
					return
				}
			}
		})
	}
	queries := []string{
		"MATCH (p:Person) WHERE p.name = 'n3' RETURN p.i AS i, p.age AS a",
		"MATCH (p:Person)-[:R]->(f) WHERE p.age < f.age RETURN p.i AS a, f.i AS b, p.age - f.age AS d",
		"MATCH (p:Person)-[:R]->(f)-[:R]->(g:Person) WHERE p.age + f.age < g.age RETURN p.i AS a, labels(f) AS l, g.name AS n",
		"MATCH (p:Seek) WHERE p.i = 11 RETURN p, labels(p) AS l",
		"MATCH (p:Person) RETURN p ORDER BY p.age + 0, p.i",
		"MATCH (p:Person) WHERE EXISTS { MATCH (p)-[:R]->(f) WHERE f.age + 0 > p.age AND f.name <> p.name } RETURN p.i AS i, p.age AS a",
		"MATCH (p:Person) RETURN p.i AS i, COUNT { MATCH (p)-[:R]->(f)-[:R]->(g) WHERE g.age + f.age > p.age } AS c",
		"MATCH (p:Person) WHERE p.age + 0 > 9 RETURN p.i AS i, p.name AS n UNION MATCH (f:Seek) WHERE f.age + 0 < 9 RETURN f.i AS i, f.name AS n",
		"MATCH (p:Seek) MATCH (j:J) WHERE j.k = p.i RETURN p.name AS n, j.v + 0 AS v, j.k + 0 AS k",
	}
	for range 25 {
		tx, err := e.BeginReadTx(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range queries {
			e.disableKeptNodesForTest = false
			kept, kerr := drain4171(tx.Exec(q, nil))
			e.disableKeptNodesForTest = true
			plain, perr := drain4171(tx.Exec(q, nil))
			if kerr != nil || perr != nil || !slices.Equal(kept, plain) {
				t.Fatalf("%s:\n with kept nodes %v (%v)\n without         %v (%v)", q, kept, kerr, plain, perr)
			}
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	if indexNestedLoopBuildCount.Load() == joins {
		t.Error("no index nested-loop join was built")
	}
}

// TestKeptNodeSwitch_4144: the switch of the comparison above holds in the body of a subquery.
func TestKeptNodeSwitch_4144(t *testing.T) {
	testfw.Begin(t)
	b := &buildOpts{pinnedRead: true, keptNodesDisabled: true}
	if got := b.forSubquery().keptPlaces(); got != 0 {
		t.Errorf("a body keeps %d nodes although the statement may keep none", got)
	}
}

// TestSoughtNodes_4144: what a seek handed on answers for its id and its snapshot only, not
// after a failure, and within its bounds.
func TestSoughtNodes_4144(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	src := &movingSource{PagedSource: pagedOf(e.g.ReadAt(snap))}
	src.snap = src.PagedSource.PagedSnapshot()
	c := countNodeReads(t, e)
	k := src.PagedKernel()
	sc := k.NodeCursor()
	defer sc.Close()
	reads := newNodeReads(src, 1)
	want := map[uint64]string{}
	reads.BeginSeek()
	sc.Scan(t.Context(), src.snap, 0, 0)
	for sc.Next() {
		var v nodeseam.Version
		if !nodeseam.NodeVersion(sc, &v) {
			t.Fatal("no version of a scanned node")
		}
		reads.TakeSought(sc.ID(), src.snap, &v)
		p, _ := pagedNodeResolver{ps: src}.NodeProperty(sc.ID(), "a")
		want[sc.ID()] = p.String()
	}
	if err := sc.Err(); err != nil || len(want) != nodes4171+3 {
		t.Fatalf("%d nodes (%v)", len(want), err)
	}
	c.reset()
	for id, a := range want {
		if v, ok := reads.NodeProperty(id, "a"); !ok || v.String() != a {
			t.Errorf("node %d: a is %v, want %s", id, v, a)
		}
		if l, exists, err := reads.reader(src).nodeLabels(id); err != nil || !exists || len(l) != 1 {
			t.Errorf("node %d: labels %v (%v)", id, l, err)
		}
	}
	if got := c.whole.Load(); got != 0 {
		t.Errorf("%d reads of nodes that the seek has handed on", got)
	}
	// Another snapshot asks the store.
	other := e.g.BeginRead()
	defer e.g.EndRead(other)
	first := src.snap
	src.snap = pagedOf(e.g.ReadAt(other)).PagedSnapshot()
	for id := range want {
		_, _ = reads.NodeProperty(id, "a")
		break
	}
	if src.snap != first && c.whole.Load() != 1 {
		t.Errorf("%d reads at another snapshot, want 1", c.whole.Load())
	}
	src.snap = first
	reads.ReleaseReads()

	// The bounds.
	b := new(soughtNodes)
	big := nodeseam.Version{Props: make([]byte, maxSoughtBytes/4)}
	kept := 0
	for id := range uint64(10) {
		if b.add(id, first, &big) {
			kept++
		}
	}
	if kept != 4 || !b.full || len(b.props) > maxSoughtBytes {
		t.Errorf("%d nodes kept in %d bytes, full %v", kept, len(b.props), b.full)
	}
	src.PagedReadFailed(errors.New("torn page"))
	for id := range want {
		if v, ok := reads.NodeProperty(id, "a"); ok {
			t.Errorf("node %d: %v after a failure", id, v)
		}
	}
}

// TestNodeUses_4144 checks which variables a scan hands on.
func TestNodeUses_4144(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	for _, tc := range []struct {
		q      string
		read   []string
		places int
	}{
		{"MATCH (p:L) RETURN p.a", []string{"p"}, 1},
		{"MATCH (p:L) RETURN id(p) AS i", nil, 1},
		{"MATCH (p:L)-[:R]->(f) RETURN count(f) AS c", nil, 1},
		{"MATCH (p:L)-[:R]->(f) WHERE p.a < f.a RETURN p.a", []string{"p", "f"}, 2},
		{"MATCH (p:L) WITH p AS q WHERE q.a > 1 RETURN count(*) AS c", []string{"p"}, 1},
		{"MATCH (p:L) RETURN p", []string{"p"}, 1},
		// A label test keeps no node, and a filter over the own scan is done with it at once.
		{"MATCH (p:L {a: 1})-[:R]->(f:M)-[:R]->(g:M) RETURN g.a", []string{"p", "f", "g"}, 1},
	} {
		entry, _, err := e.parseAndAnalyseContext(t.Context(), tc.q)
		if err != nil {
			t.Fatal(err)
		}
		u := nodeUsesOf(entry.plan)
		for _, name := range tc.read {
			if _, ok := u.read[name]; !ok {
				t.Errorf("%s: %s is not read", tc.q, name)
			}
		}
		for _, name := range []string{"p", "f"} { // the variables that hold a node
			if _, ok := u.read[name]; ok && !slices.Contains(tc.read, name) {
				t.Errorf("%s: %s is read", tc.q, name)
			}
		}
		if _, read := u.sought["p"]; read && strings.Contains(tc.q, "{a: 1}") {
			t.Errorf("%s: a seek hands on a node that nobody reads", tc.q)
		}
		if u.places != tc.places {
			t.Errorf("%s: %d places, want %d", tc.q, u.places, tc.places)
		}
	}
}
