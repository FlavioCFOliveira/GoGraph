package cypher

// node_reads_4171_test.go — a statement reads a node once for the expressions of a row
// (rmp #4171), and does not ask whether a node exists that a scan has given (rmp #4180).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
)

// nodeReadCounts holds the counters of the stores that a test counts, by kernel: other
// tests of the package may run at the same time.
var nodeReadCounts sync.Map

// nodeReadCount counts the reads of whole nodes, those of a scan or a seek that handed the
// node on among them (handed), the questions whether a node exists, and the reads of labels
// alone at the end of a relationship.
//
// A node that a scan rejected counts as whole and as handed: the scan read it, and nothing else
// did. rejected counts these alone. names are the questions for the token of a property name, and
// snapshots those of a reader of nodes for the snapshot; passes counts the passes over a property
// block, and searches the searches of one for a single property.
type nodeReadCount struct {
	whole, handed, existence, labels, rejected, names, snapshots atomic.Int64
}

func (c *nodeReadCount) reset() {
	for _, n := range []*atomic.Int64{&c.whole, &c.handed, &c.existence, &c.labels, &c.rejected, &c.names, &c.snapshots} {
		n.Store(0)
	}
}

// countNodeReads returns the counter of the node reads of e's store.
func countNodeReads(t *testing.T, e *Engine) *nodeReadCount {
	t.Helper()
	hook := func(k *kernel.Kernel, kind nodeReadKind) {
		v, ok := nodeReadCounts.Load(k)
		if !ok {
			return
		}
		c, _ := v.(*nodeReadCount)
		switch kind {
		case readWholeNode:
			c.whole.Add(1)
		case readNodeHandedOn:
			c.whole.Add(1)
			c.handed.Add(1)
		case readNodeExistence:
			c.existence.Add(1)
		case readNodeLabels:
			c.labels.Add(1)
		case readNodeRejected:
			c.whole.Add(1)
			c.handed.Add(1)
			c.rejected.Add(1)
		case readKeyName:
			c.names.Add(1)
		case readSnapshot:
			c.snapshots.Add(1)
		}
	}
	nodeReadHook.CompareAndSwap(nil, &hook)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	k := pagedOf(e.g.ReadAt(snap)).PagedKernel()
	c := new(nodeReadCount)
	nodeReadCounts.Store(k, c)
	t.Cleanup(func() { nodeReadCounts.Delete(k) })
	return c
}

const nodes4171 = 10

// seed4171 makes nodes4171 nodes :L with the properties a, b, c and s, each with three
// relationships :R to the nodes :M, which have a too.
func seed4171(t *testing.T, e *Engine) {
	t.Helper()
	for _, q := range []string{
		fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:L {a: i, b: 100 - i, c: i %% 2, s: 'text ' + i})", nodes4171),
		"UNWIND [1, 2, 3] AS i CREATE (:M {a: i})",
		"MATCH (n:L), (m:M) CREATE (n)-[:R]->(m)",
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// rows4171 runs q and returns its rows in a fixed order.
func rows4171(ctx context.Context, e *Engine, q string) ([]string, error) {
	return drain4171(e.RunAny(ctx, q, nil))
}

func drain4171(res *Result, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	rows := []string{}
	for res.Next() {
		row := res.Record()
		cols := make([]string, 0, len(row))
		for _, c := range res.Columns() {
			cols = append(cols, fmt.Sprintf("%T:%v", row[c], row[c]))
		}
		rows = append(rows, fmt.Sprint(cols))
	}
	sort.Strings(rows)
	return rows, errors.Join(res.Err(), res.Close())
}

// TestOneReadForEachRow_4171 counts the reads of whole nodes: one for each node, however
// many properties the expressions of a row read and however many operators hold them.
func TestOneReadForEachRow_4171(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seed4171(t, e)
	c := countNodeReads(t, e)
	for _, tc := range []struct {
		name, q string
		rows    int
		whole   int64
	}{
		{"filter", "MATCH (n:L) WHERE n.a + n.b + n.c > 0 RETURN count(*) AS v", 1, nodes4171},
		{"projection", "MATCH (n:L) RETURN n.a + n.b AS x, n.c + n.a AS y", nodes4171, nodes4171},
		{"aggregate", "MATCH (n:L) RETURN n.c + 0 AS g, sum(n.a + n.b) AS s, max(n.b + 1) AS m", 2, nodes4171},
		{"sort", "MATCH (n:L) WITH n ORDER BY n.b + n.a, n.c + n.a RETURN count(n) AS v", 1, nodes4171},
		{"distinct", "MATCH (n:L) RETURN DISTINCT n.c + n.a - n.a AS v", 2, nodes4171},
		{"filter and projection", "MATCH (n:L) WHERE n.a + n.b > 0 RETURN n.c + n.a AS v", nodes4171, nodes4171},
		{"filter and aggregate", "MATCH (n:L) WHERE n.a + n.b > 0 RETURN n.c + 0 AS g, sum(n.a + n.b) AS v", 2, nodes4171},
		{"two aliases", "MATCH (n:L) WITH n, n AS m WHERE n.a + m.b > 0 RETURN n.c + m.a AS v", nodes4171, nodes4171},
		{"rows of one node", "MATCH (n:L)-[:R]->() RETURN n.a + n.b AS v", 3 * nodes4171, nodes4171},
		{"id and property", "MATCH (n:L) RETURN id(n) >= 0 AND n.a + n.b > 0 AS v", nodes4171, nodes4171},
		{"whole node, then a property", "MATCH (n:L) RETURN n, n.a + n.b AS v", nodes4171, nodes4171},
		// The labels come with the properties (rmp #4190).
		{"filter, then the whole node", "MATCH (n) WHERE n.b + 0 > 1 RETURN n", nodes4171, nodes4171 + 3},
		{"filter and page of whole nodes", "MATCH (n:L) WHERE n.a + n.b > 0 RETURN n, n.s SKIP 0", nodes4171, nodes4171},
		{"property, then the labels", "MATCH (n:L) WHERE n.a + 0 > 0 RETURN labels(n) AS v, n.b + 0 AS w", nodes4171, nodes4171},
		{"property, then a label", "MATCH (n:L) RETURN n.a + 0 > 0 AND n:L AND NOT n:M AS v", nodes4171, nodes4171},
		{"expansion, then the whole node", "MATCH (n:L)-[:R]->() WHERE n.a + 0 > 0 RETURN n, properties(n) AS p", 3 * nodes4171, nodes4171},
		// The grouping ends before the first group goes out, when another node is kept.
		{"filter and grouping, then the whole node", "MATCH (n:L)-[:R]->() WHERE n.a + 0 > 0 WITH n, count(*) AS k RETURN n, k", nodes4171, 2 * nodes4171},
	} {
		c.whole.Store(0)
		c.existence.Store(0)
		rows, err := rows4171(t.Context(), e, tc.q)
		if err != nil || len(rows) != tc.rows {
			t.Fatalf("%s: %d rows, want %d (%v)", tc.name, len(rows), tc.rows, err)
		}
		if got := c.whole.Load(); got != tc.whole {
			t.Errorf("%s: %d whole-node reads, want %d", tc.name, got, tc.whole)
		}
		if got := c.existence.Load(); got != 0 {
			t.Errorf("%s: asked %d times whether a scanned node exists", tc.name, got)
		}
	}
}

// TestStreamedEntityReadOnce_4171: a caller that reads the properties and the labels of a
// streamed node directly costs one read of it, in the order in which the Bolt server asks.
func TestStreamedEntityReadOnce_4171(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	c := countNodeReads(t, e)
	for _, labelsFirst := range []bool{false, true} {
		c.reset()
		res, err := e.RunStreamed(t.Context(), "MATCH (n:L) RETURN n", nil)
		if err != nil {
			t.Fatal(err)
		}
		res.ReadEntitiesDirectly()
		n := int64(0)
		for res.Next() {
			ent, ok := res.EntityAt(0)
			if !ok {
				t.Fatal("no entity in the row")
			}
			var labels []string
			props := map[string]lpg.PropertyValue{}
			if labelsFirst {
				labels = ent.Labels()
			}
			if err := ent.Properties(func(k string, v lpg.PropertyValue) { props[k] = v }); err != nil {
				t.Fatal(err)
			}
			if !labelsFirst {
				labels = ent.Labels()
			}
			if !slices.Equal(labels, []string{"L"}) || !slices.Equal(ent.Labels(), labels) || len(props) != 4 {
				t.Errorf("labels %v, properties %v", labels, props)
			}
			if err := res.CheckRow(); err != nil {
				t.Fatal(err)
			}
			n++
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil || n != nodes4171 {
			t.Fatalf("%d rows, %v", n, err)
		}
		// The scan read each node, and handed on its labels and its properties.
		if c.whole.Load() != n || c.handed.Load() != c.whole.Load() {
			t.Errorf("%d whole-node reads, %d of them of the scan, want %d", c.whole.Load(), c.handed.Load(), n)
		}
		if c.existence.Load() != 0 {
			t.Errorf("asked %d times whether a scanned node exists", c.existence.Load())
		}
	}
}

// TestWritesAreSeen_4171: a statement that changes or deletes a node between two reads of
// it, and the statements of one transaction, see their own writes and not what was kept.
func TestWritesAreSeen_4171(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	for _, q := range []string{"CREATE (:P {a: 1, b: 2})"} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ q, want string }{
		{"MATCH (n:P) WITH n, n.a AS x SET n.a = n.a + 1 RETURN x, n.a AS y, n.b AS z", "[[expr.IntegerValue:1 expr.IntegerValue:2 expr.IntegerValue:2]]"},
		{"MATCH (n:P) WITH n, n AS m SET m.a = 10 WITH n, m WHERE n.a = 10 RETURN n.a AS x, m.a AS y", "[[expr.IntegerValue:10 expr.IntegerValue:10]]"},
		{"MATCH (n:P) SET n.a = 11 SET n.b = n.a + 1 REMOVE n.a RETURN n.a AS x, n.b AS y", "[[expr.nullValue:null expr.IntegerValue:12]]"},
		{"MATCH (n:P) SET n.a = 5 RETURN n.a AS x", "[[expr.IntegerValue:5]]"},
	} {
		got, err := rows4171(t.Context(), e, tc.q)
		if err != nil || fmt.Sprint(got) != tc.want {
			t.Errorf("%s:\n got  %v (%v)\n want %s", tc.q, got, err, tc.want)
		}
	}
	tx, err := e.BeginTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, tc := range []struct{ q, want string }{
		{"MATCH (n:P) WHERE n.a + n.b > 0 RETURN n.a AS x", "[[expr.IntegerValue:5]]"},
		{"MATCH (n:P) SET n.a = 6", "[]"},
		{"MATCH (n:P) WHERE n.a + n.b > 0 RETURN n.a AS x", "[[expr.IntegerValue:6]]"},
		{"MATCH (n:P) DETACH DELETE n", "[]"},
		{"MATCH (n:P) RETURN n.a AS x", "[]"},
	} {
		got, err := drain4171(tx.Exec(tc.q, nil))
		if err != nil || fmt.Sprint(got) != tc.want {
			t.Errorf("in a transaction, %s:\n got  %v (%v)\n want %s", tc.q, got, err, tc.want)
		}
	}
	if _, err := rows4171(t.Context(), e, "MATCH (n:P) DETACH DELETE n RETURN n.a AS x"); err == nil {
		t.Error("a property of a deleted node was read")
	}
}

// TestKeptNodesRevoked_4228: the reads of a reader do not ask the source for its snapshot each time,
// and find out that the reader was revoked all the same, after 256 reads of the store at most; then
// nothing is read any more. A release between them does not lose the snapshot.
func TestKeptNodesRevoked_4228(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	s := e.g.BeginReadRevocable()
	defer e.g.EndRead(s)
	ps := pagedOf(e.g.ReadAt(s))
	var ids []uint64
	pagedWalkLabel(ps, "L", func(n graph.NodeID) bool { ids = append(ids, uint64(n)); return true })
	if len(ids) < 2 {
		t.Fatalf("%d nodes", len(ids))
	}
	c := countNodeReads(t, e)
	reads := newNodeReads(ps, 1)
	failed := func() error {
		v, _ := ps.(pagedViewErr)
		return v.Err()
	}
	const reading = 1000
	for i := range reading {
		if _, ok := reads.NodeProperty(ids[i%2], "a"); !ok || failed() != nil {
			t.Fatalf("read %d: found %t (%v)", i, ok, failed())
		}
		if i == reading/2 {
			reads.ReleaseReads()
		}
	}
	if whole, asked := c.whole.Load(), c.snapshots.Load(); whole != reading || asked > reading/256+1 {
		t.Errorf("%d reads of the store and %d questions for the snapshot for %d nodes", whole, asked, reading)
	}
	pc := pagedGraphOf(e.g).Components()
	if _, err := rows4171(t.Context(), e, "MATCH (n:L) SET n.b = 0"); err != nil {
		t.Fatal(err)
	}
	if res, _ := pc.Horizon.RevokeOldest(pc.Clock.ReadTS()); res != mvcc.RevokeDone {
		t.Fatalf("RevokeOldest = %v", res)
	}
	n := 0
	for ; failed() == nil && n <= 256; n++ {
		reads.NodeProperty(ids[n%2], "a")
	}
	if err := failed(); !errors.Is(err, mvcc.ErrSnapshotTooOld) {
		t.Fatalf("after %d reads at a revoked snapshot: %v, want %v", n, err, mvcc.ErrSnapshotTooOld)
	}
	before := c.whole.Load()
	if _, ok := reads.NodeProperty(ids[n%2], "a"); ok {
		t.Errorf("a property was read after the failure, in %d reads", c.whole.Load()-before)
	}
}

// movingSource is a view whose snapshot the test moves, as a write of the statement does.
type movingSource struct {
	exec.PagedSource
	snap mvcc.Snapshot
}

func (s *movingSource) PagedSnapshot() mvcc.Snapshot { return s.snap }

func (s *movingSource) Err() error {
	v, _ := s.PagedSource.(pagedViewErr)
	return v.Err()
}

// TestKeptNodeFollowsSnapshot_4171: the kept node answers for one snapshot only.
func TestKeptNodeFollowsSnapshot_4171(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	first := e.g.BeginRead()
	defer e.g.EndRead(first)
	src := &movingSource{PagedSource: pagedOf(e.g.ReadAt(first))}
	src.snap = src.PagedSource.PagedSnapshot()
	at := src.snap
	var id uint64
	pagedWalkLabel(src, "L", func(n graph.NodeID) bool { id = uint64(n); return false })
	c := countNodeReads(t, e)
	reads := newNodeReads(src, 1)
	want := func(when, key, value string) {
		t.Helper()
		v, _ := reads.NodeProperty(id, key)
		got := "<nil>"
		if v != nil {
			got = v.String()
		}
		if got != value {
			t.Errorf("%s: %s is %s, want %s", when, key, got, value)
		}
	}
	want("at the start", "a", "1")
	want("at the start", "b", "99")
	if got := c.whole.Load(); got != 1 {
		t.Errorf("%d reads for two properties", got)
	}
	if _, err := rows4171(t.Context(), e, "MATCH (n:L {a: 1}) SET n.a = 'new'"); err != nil {
		t.Fatal(err)
	}
	second := e.g.BeginRead()
	src.snap = pagedOf(e.g.ReadAt(second)).PagedSnapshot()
	want("after the write", "a", `"new"`)
	e.g.EndRead(second)
	src.snap = at
	want("at the start again", "a", "1")
	if _, err := rows4171(t.Context(), e, "MATCH (n:L {a: 'new'}) DETACH DELETE n"); err != nil {
		t.Fatal(err)
	}
	third := e.g.BeginRead()
	defer e.g.EndRead(third)
	src.snap = pagedOf(e.g.ReadAt(third)).PagedSnapshot()
	want("after the deletion", "a", "<nil>")
	if reads.reader(src).checkNode(id) {
		t.Error("the deleted node exists")
	}
	reads.ReleaseReads()
	src.snap = at
	want("after the release", "b", "99")
	reads.ReleaseReads()
	reads.ReleaseReads()

	// Once a read has failed nothing is kept: the next one ends with the failure.
	want("before the failure", "a", "1")
	src.PagedReadFailed(errors.New("torn page"))
	if _, ok := reads.NodeProperty(id, "a"); ok {
		t.Error("a property was read after a failure")
	}
}

// TestSharedNodeReads_4171: goroutines that share the reads of a build each get the values
// of the node they ask for.
func TestSharedNodeReads_4171(t *testing.T) {
	env := testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	src := pagedOf(e.g.ReadAt(snap))
	var ids []uint64
	pagedWalkLabel(src, "L", func(n graph.NodeID) bool { ids = append(ids, uint64(n)); return true })
	type answer struct{ a, s string }
	want := map[uint64]answer{}
	for _, id := range ids {
		a, _ := pagedNodeResolver{ps: src}.NodeProperty(id, "a")
		s, _ := pagedNodeResolver{ps: src}.NodeProperty(id, "s")
		want[id] = answer{a.String(), s.String()}
	}
	reads := newNodeReads(src, 1)
	var wg sync.WaitGroup
	for range 4 {
		draws := make([]int, 300)
		for i := range draws {
			draws[i] = env.Rand().IntN(len(ids))
		}
		wg.Go(func() {
			for i, d := range draws {
				id := ids[d]
				a, _ := reads.NodeProperty(id, "a")
				s, _ := reads.NodeProperty(id, "s")
				if got := (answer{a.String(), s.String()}); got != want[id] {
					t.Errorf("node %d: %v, want %v", id, got, want[id])
				}
				if i%50 == 0 {
					reads.ReleaseReads()
				}
			}
		})
	}
	wg.Wait()
	reads.ReleaseReads()
}

// TestParallelRowsAgree_4171: the workers of a parallel scan, each with reads of its own,
// give the rows of the serial plan.
func TestParallelRowsAgree_4171(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	serial := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})
	parallel := NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: 1})
	seed4171(t, serial)
	if _, err := rows4171(t.Context(), serial, "UNWIND range(1, 5000) AS i CREATE (:L {a: i, b: -i, c: i % 7, s: 'n' + i})"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"MATCH (n:L) WHERE n.a + n.b + n.c > 3 RETURN n.a + n.c AS x, n.s + n.a AS y",
		"MATCH (n:L) RETURN n.c + 0 AS g, sum(n.a + n.b) AS s, count(n.s) AS k",
		"MATCH (n:L) WHERE n.a + n.c > 10 RETURN n",
		"MATCH (n:L) RETURN id(n) >= 0 AS x, n.a + n.b AS y ORDER BY y, n.a + n.c",
	} {
		want, err := rows4171(t.Context(), serial, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got, err := rows4171(t.Context(), parallel, q)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %d rows in parallel, %d in series, or other values (%v)", q, len(got), len(want), err)
		}
	}
}

// TestIntegersStayIntegers_4180: a number equal to the id of a node is a node only where a
// scan, a seek or an expansion bound its name.
func TestIntegersStayIntegers_4180(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	const one = "[[expr.IntegerValue:1]]"
	for _, tc := range []struct{ q, want string }{
		{"UNWIND [1, 2] AS n RETURN n", "[[expr.IntegerValue:1] [expr.IntegerValue:2]]"},
		{"MATCH (n:L {a: 1}) WITH n.a AS n RETURN n", one},
		{"MATCH (n:L {a: 1}) WITH n.a AS n RETURN n + 0 AS v", one},
		{"MATCH (n:L {a: 1}) WITH count(n) AS n RETURN n", one},
		{"MATCH (n:L {a: 1}) WITH 7 AS x UNWIND [1] AS n RETURN n", one},
		{"MATCH (n:L {a: 1}) WITH 1 AS m, n RETURN m", one},
		{"MATCH (n:L {a: 1}) WITH n AS m, 1 AS n RETURN n", one},
		{"MATCH (n:L {a: 1}) WITH n AS m WITH m AS n RETURN n.a AS v", one},
		{"MATCH (n:L {a: 1}) RETURN size([n IN [1] WHERE n = 1]) AS v", one},
		{"MATCH (n:L {a: 1}) RETURN n.a AS v UNION UNWIND [1] AS n RETURN n AS v", one},
		{"MATCH (n:L {a: 1}) OPTIONAL MATCH (n)-[:NONE]->(m) RETURN m.a AS x, m IS NULL AS y, id(m) AS z", "[[expr.nullValue:null expr.BoolValue:true expr.nullValue:null]]"},
		{"MATCH (n:L {a: 1}) OPTIONAL MATCH (n)-[:NONE]->(m) RETURN m", "[[expr.nullValue:null]]"},
		{"MATCH (n:L {a: 1}) CALL { WITH n RETURN n.a AS k } RETURN k", one},
		{"MATCH (n:L {a: 1})-[r:R]->(m:M {a: 1}) WITH r MATCH (x)-[r]->(y) RETURN y.a AS v", one},
		{"MATCH (n:L {a: 1}) WHERE EXISTS { MATCH (n)-->(m) WHERE m.a = n.a } RETURN n.a AS v", one},
	} {
		// Twice: the second execution takes what the first left with the cached plan.
		for range 2 {
			got, err := rows4171(t.Context(), e, tc.q)
			if err != nil || fmt.Sprint(got) != tc.want {
				t.Errorf("%s:\n got  %v (%v)\n want %s", tc.q, got, err, tc.want)
			}
		}
	}
}

// TestScannedNodesNeedNoTest_4180 counts the questions whether a node exists: none for a
// variable that a scan, a seek or an expansion binds, one for each row elsewhere.
func TestScannedNodesNeedNoTest_4180(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seed4171(t, e)
	if _, err := rows4171(t.Context(), e, "CREATE INDEX FOR (n:L) ON (n.a)"); err != nil {
		t.Fatal(err)
	}
	c := countNodeReads(t, e)
	for q, want := range map[string]int64{
		"MATCH (n:L) WHERE n.a = 1 RETURN n.b AS v":                                   0,
		"MATCH (n) WHERE n.a + 0 = 1 RETURN n.b + 1 AS v":                             0,
		"MATCH (n:L)-[:R]->(m) RETURN n.a + m.a AS v":                                 0,
		"MATCH (n:L)-[:R]-(m)-[:R]-(o) WHERE n <> o RETURN id(o) AS v":                0,
		"MATCH (n:L)-[:R*1..2]-(m) RETURN n.a + m.a AS v":                             0,
		"MATCH (n:L) OPTIONAL MATCH (n)-[:R]->(m) RETURN m.a + n.b AS v":              0,
		"MATCH (n:L) WITH n AS k ORDER BY k.b + 0 RETURN k.a + 0 AS v":                0,
		"MATCH (n:L) RETURN id(n) AS v":                                               0,
		"MATCH (n:L) WITH n AS k RETURN collect(k)[0].a AS v":                         0,
		"MATCH (n:L), (o:L) WHERE n.a + 0 = o.a + 0 RETURN n.a + o.b AS v":            0,
		"MATCH (n:L) CALL { WITH n RETURN n.a + 0 AS k } RETURN n.b + k AS v LIMIT 1": 1,
	} {
		// Without the node that the scan has handed on: it would answer too.
		e.disableKeptNodesForTest = want > 0
		for range 2 {
			c.existence.Store(0)
			if rows, err := rows4171(t.Context(), e, q); err != nil || len(rows) == 0 {
				t.Fatalf("%s: %d rows (%v)", q, len(rows), err)
			}
			if got := c.existence.Load(); want == 0 && got != 0 || want > 0 && got == 0 {
				t.Errorf("%s: asked %d times whether a node exists, want %d", q, got, want)
			}
		}
	}
}

// TestLabelsFollowSnapshot_4190: the kept node gives the labels, one by one and as a list,
// of the snapshot that is asked for, and with them no read. A node with more labels than its
// record holds keeps them in a chain.
func TestLabelsFollowSnapshot_4190(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	for _, q := range []string{"CREATE (:A {a: 1})", "CREATE (:Other)"} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	many := make([]string, 300)
	for i := range many {
		many[i] = fmt.Sprintf("L%d", i)
	}
	changes := []string{"", "MATCH (n:A) SET n:B REMOVE n:A", "MATCH (n:B) SET n:" + strings.Join(many, ":")}
	snaps := make([]mvcc.Snapshot, 0, len(changes))
	src := new(movingSource)
	for _, q := range changes {
		if q != "" {
			if _, err := rows4171(t.Context(), e, q); err != nil {
				t.Fatal(err)
			}
		}
		s := e.g.BeginRead()
		t.Cleanup(func() { e.g.EndRead(s) })
		src.PagedSource = pagedOf(e.g.ReadAt(s))
		snaps = append(snaps, src.PagedSource.PagedSnapshot())
	}
	var id uint64
	src.snap = snaps[0]
	pagedWalkLabel(src, "A", func(n graph.NodeID) bool { id = uint64(n); return false })
	c := countNodeReads(t, e)
	reads := newNodeReads(src, 1)
	for i, want := range [][]string{{"A"}, {"B"}, append([]string{"B"}, many...)} {
		src.snap = snaps[i]
		c.whole.Store(0)
		if v, ok := reads.NodeProperty(id, "a"); !ok || v.String() != "1" {
			t.Fatalf("snapshot %d: a is %v, %v", i, v, ok)
		}
		got, exists, err := reads.reader(src).nodeLabels(id)
		slices.Sort(got)
		slices.Sort(want)
		if err != nil || !exists || !slices.Equal(got, want) {
			t.Errorf("snapshot %d: %d labels, want %d (%v)", i, len(got), len(want), err)
		}
		for _, l := range []string{"A", "B", "L299", "Other", "NoSuchLabel"} {
			if has := reads.HasNodeLabel(id, l); has != slices.Contains(want, l) {
				t.Errorf("snapshot %d: label %s: %v", i, l, has)
			}
		}
		if n := c.whole.Load(); n != 1 {
			t.Errorf("snapshot %d: %d reads for a property and the labels", i, n)
		}
	}
	reads.ReleaseReads()
	if got, _, err := reads.reader(src).nodeLabels(id); err != nil || len(got) != 301 {
		t.Errorf("without a kept node: %d labels, %v", len(got), err)
	}
}
