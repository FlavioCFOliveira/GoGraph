package cypher

// pattern_bound_node_4203_test.go — a pattern in an expression does not ask whether a node
// exists that a scan or an expansion has given (rmp #4203).
//
// Layer: short.

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPatternsAskForNoScannedNode_4203 counts the questions. Without the names of the plan each
// evaluation asks up to three times.
func TestPatternsAskForNoScannedNode_4203(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seed4171(t, e)
	c := countNodeReads(t, e)
	const rels = 3 * nodes4171
	for _, tc := range []struct{ q, want string }{
		{"MATCH (p) WHERE NOT (p)-[:R]->() RETURN count(p) AS v", "3"},
		{"MATCH (p) WHERE (p)-[:R]->(:M) RETURN count(p) AS v", fmt.Sprint(nodes4171)},
		{"MATCH (p:L) WHERE (p)-[:R]->(:M {a: 2}) RETURN count(p) AS v", fmt.Sprint(nodes4171)},
		{"MATCH (p:L {a: 1}) RETURN size([(p)-[:R]->(m) WHERE m.a > 1 | m.a]) AS v", "2"},
		{"MATCH (p:L)-[:R]->(m) WHERE (m)<-[:R]-(p) RETURN count(*) AS v", fmt.Sprint(rels)},
		{"MATCH (p:L {a: 1}) RETURN size([(p)-[:R]->() | 1]) AS v", "3"},
	} {
		c.reset()
		rows, err := rows4171(t.Context(), e, tc.q)
		if want := "[[expr.IntegerValue:" + tc.want + "]]"; err != nil || fmt.Sprint(rows) != want {
			t.Errorf("%s: %v, want %s (%v)", tc.q, rows, want, err)
		}
		if got := c.existence.Load(); got != 0 {
			t.Errorf("%s: asked %d times whether a node exists", tc.q, got)
		}
	}
}

// TestPatternValuesThatNeedTheStore_4203: nodes from elsewhere, null, and nodes that the same
// statement has deleted keep their answers.
func TestPatternValuesThatNeedTheStore_4203(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	for _, tc := range []struct{ q, want string }{
		{"MATCH (n:L) WITH collect(n) AS ns UNWIND ns AS p WITH p WHERE (p)-[:R]->() RETURN count(p) AS v", "10"},
		{"MATCH (n:L) OPTIONAL MATCH (n)-[:NONE]->(p) WITH n, p WHERE (p)-[:R]->() RETURN count(n) AS v", "0"},
		{"MATCH (p:L) WHERE EXISTS { MATCH (q:M) WHERE (p)-[:R]->(q) RETURN q } RETURN count(p) AS v", "10"},
		{"MATCH (p:L) WHERE COUNT { MATCH (p)-[:R]->(m) WHERE (m)<-[:R]-(p) } = 3 RETURN count(p) AS v", "10"},
	} {
		rows, err := rows4171(t.Context(), e, tc.q)
		if want := "[[expr.IntegerValue:" + tc.want + "]]"; err != nil || fmt.Sprint(rows) != want {
			t.Errorf("%s: %v, want %s (%v)", tc.q, rows, want, err)
		}
	}
	tx, err := e.BeginTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := drain4171(tx.Exec("MATCH (p:L) DETACH DELETE p WITH p WHERE (p)-[:R]->() RETURN count(p) AS v", nil))
	if err != nil || fmt.Sprint(rows) != "[[expr.IntegerValue:0]]" {
		t.Errorf("a deleted node starts a pattern: %v (%v)", rows, err)
	}
}

// TestBoundNodes_4203: only the value of a scanned column of the statement itself needs no
// question, and any other node is asked for once.
func TestBoundNodes_4203(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	c := countNodeReads(t, e)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	view := e.g.ReadAt(snap)
	var id graph.NodeID
	pagedWalkLabel(pagedOf(view), "L", func(n graph.NodeID) bool { id = n; return false })
	pe := newPatternEvaluator(view, 0)
	pe.memoVerdicts = true
	pe.bound.scanned = map[string]struct{}{"p": {}, "s": {}}
	node, none := expr.IntegerValue(int64(id)), expr.IntegerValue(1<<30)
	row := expr.NewRowContext(expr.NewScalarRowLayout([]string{"p", "s", "o"}, []bool{false, true, false}), []expr.Value{node, node, node})
	for _, tc := range []struct {
		name  string
		v     expr.Value
		row   expr.RowContext
		body  int
		found bool
		asked int64
	}{
		{"p", node, row, 0, true, 0},
		{"p", node, row, 1, true, 1},                  // in the body of a subquery
		{"p", none, row.With("p", none), 0, false, 1}, // the variable of a comprehension
		{"s", node, row, 0, true, 1},                  // a scalar column
		{"o", node, row, 0, true, 0},                  // asked for just before
		{"o", none, row, 0, false, 1},
		{"o", expr.IntegerValue(-1), row, 0, false, 0},
		{"o", expr.Null, row, 0, false, 0},
		{"p", expr.NodeValue{ID: uint64(id)}, row, 0, true, 0},
	} {
		c.reset()
		pe.bound.inBody = tc.body
		for range 3 {
			got, ok := pe.valueNodeID(tc.name, tc.v, tc.row)
			if ok != tc.found || ok && got != id {
				t.Errorf("%s = %v: node %d, %v", tc.name, tc.v, got, ok)
			}
		}
		if got := c.existence.Load(); got != tc.asked {
			t.Errorf("%s = %v, body %d: asked %d times, want %d", tc.name, tc.v, tc.body, got, tc.asked)
		}
	}
}
