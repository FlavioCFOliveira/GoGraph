package cypher

// f1_paged_contracts_test.go — regressions for rmp #3532 FINDINGs 5769, 5770,
// 5782, 5785, 5789 and 5790: contracts the paged engine broke when it replaced
// the in-memory engine.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// f1Exec runs q in its own transaction and drains it, returning its error.
func f1Exec(eng *Engine, q string) error {
	r, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		return err
	}
	for r.Next() {
	}
	return errors.Join(r.Err(), r.Close())
}

// f1Count returns the single integer q returns.
func f1Count(t *testing.T, eng *Engine, q string) int64 {
	t.Helper()
	got := f1Column(t, eng, q)
	if len(got) != 1 {
		t.Fatalf("%s: %d rows, want 1", q, len(got))
	}
	n, ok := got[0].(expr.IntegerValue)
	if !ok {
		t.Fatalf("%s: %v is not an integer", q, got[0])
	}
	return int64(n)
}

// TestF1NotNullCommitRefusalNamesTheConstraint: FINDING 5782. A node that
// reaches its commit without a NOT NULL constraint's property is refused with
// an error that names the constraint.
func TestF1NotNullCommitRefusalNamesTheConstraint(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	if err := f1Exec(eng, `CREATE CONSTRAINT nn FOR (n:L) REQUIRE n.s IS NOT NULL`); err != nil {
		t.Fatalf("CREATE CONSTRAINT: %v", err)
	}
	err := f1Exec(eng, `CREATE (:L {t: 'no-s'})`)
	if !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("CREATE without s = %v, want ErrConstraintViolation", err)
	}
	var cv *exec.ConstraintViolationError
	if !errors.As(err, &cv) || cv.Kind != "NOT NULL" || cv.Label != "L" || cv.Property != "s" {
		t.Fatalf("CREATE without s = %v, want a NOT NULL violation on (L).s", err)
	}
	if !strings.Contains(err.Error(), `constraint "nn"`) {
		t.Fatalf("CREATE without s = %q, want the constraint named", err)
	}
	if n := f1Count(t, eng, `MATCH (n:L) RETURN count(n)`); n != 0 {
		t.Fatalf("%d :L nodes after the refusal, want 0", n)
	}
}

// f1OpenCapped opens a durable store capped at maxOps write ops per
// transaction and returns an engine over it.
func f1OpenCapped(t *testing.T, maxOps int) *Engine {
	t.Helper()
	o, err := store.OpenCtx(context.Background(), t.TempDir(), store.Options[string, float64]{
		Codec:          txn.NewStringCodec(),
		WeightCodec:    txn.NewFloat64WeightCodec(),
		MaxTxnOps:      maxOps,
		PageCacheBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("store.OpenCtx: %v", err)
	}
	eng := NewEngineWithOpened(o)
	t.Cleanup(func() {
		if err := errors.Join(eng.Close(), o.Close()); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return eng
}

// TestF1MaxTxnOpsCapsPagedCypherWrites: FINDING 5769. store.Options.MaxTxnOps
// bounds a Cypher transaction over a durable store: an over-cap autocommit
// statement or explicit transaction is refused with ErrTransactionTooLarge and
// leaves nothing behind; a transaction at the cap commits.
func TestF1MaxTxnOpsCapsPagedCypherWrites(t *testing.T) {
	t.Parallel()
	eng := f1OpenCapped(t, 3)
	// Two nodes, two labels, two properties: six ops.
	if err := f1Exec(eng, `CREATE (:A {x: 1}), (:B {y: 2})`); !errors.Is(err, txn.ErrTransactionTooLarge) {
		t.Fatalf("a six-op statement under a cap of 3 = %v, want ErrTransactionTooLarge", err)
	}
	if n := f1Count(t, eng, `MATCH (n) RETURN count(n)`); n != 0 {
		t.Fatalf("%d nodes after the refused statement, want 0", n)
	}
	// One node, one label, one property: three ops, at the cap.
	if err := f1Exec(eng, `CREATE (:A {x: 1})`); err != nil {
		t.Fatalf("a three-op statement under a cap of 3: %v", err)
	}

	// The cap counts across the statements of an explicit transaction.
	ctx := context.Background()
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`CREATE (:C {z: 1})`, `MATCH (a:A) SET a.y = 2`} {
		r, err := tx.Exec(q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if err := r.Close(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(); !errors.Is(err, txn.ErrTransactionTooLarge) {
		t.Fatalf("a four-op explicit transaction under a cap of 3 = %v, want ErrTransactionTooLarge", err)
	}
	if n := f1Count(t, eng, `MATCH (n) RETURN count(n)`); n != 1 {
		t.Fatalf("%d nodes after the refused transaction, want 1", n)
	}
	if n := f1Count(t, eng, `MATCH (a:A) WHERE a.y IS NOT NULL RETURN count(a)`); n != 0 {
		t.Fatalf("the refused transaction's SET is visible on %d nodes", n)
	}
}

// TestF1EngineWithoutStoreHasNoOpCap: an engine built without a store keeps no
// op cap, as before.
func TestF1EngineWithoutStoreHasNoOpCap(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	if eng.maxTxnOps != 0 {
		t.Fatalf("maxTxnOps = %d, want 0", eng.maxTxnOps)
	}
	if err := f1Exec(eng, `UNWIND range(1, 50) AS i CREATE (:A {x: i})`); err != nil {
		t.Fatal(err)
	}
}

// f1PinnedResolver returns a resolver over g's engine pinned at a snapshot.
func f1PinnedResolver(t *testing.T, eng *Engine) *lpgLabelResolver {
	t.Helper()
	snap := eng.g.BeginRead()
	t.Cleanup(func() { eng.g.EndRead(snap) })
	return &lpgLabelResolver{g: eng.g.ReadAt(snap), eng: eng}
}

// TestF1LabelExactRowsHonoursACancelledContext: FINDING 5789. The exact count
// returns the context's error on a cancelled statement, though the O(1)
// counter could answer it.
func TestF1LabelExactRowsHonoursACancelledContext(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	if err := f1Exec(eng, `UNWIND range(1, 3) AS i CREATE (:A)`); err != nil {
		t.Fatal(err)
	}
	src := f1PinnedResolver(t, eng)
	if n, err := labelExactRows(context.Background(), src, "A"); err != nil || n != 3 {
		t.Fatalf("labelExactRows = (%d, %v), want (3, nil)", n, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := labelExactRows(ctx, src, "A"); !errors.Is(err, context.Canceled) {
		t.Fatalf("labelExactRows on a cancelled context = %v, want context.Canceled", err)
	}
}

// TestF1StatsFreeEngineReportsNoStatistics: FINDING 5790. An engine whose store
// holds no statistics exposes none, so the statistics providers fall back
// without counting a lookup; after a refresh it exposes them.
func TestF1StatsFreeEngineReportsNoStatistics(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	if err := f1Exec(eng, `UNWIND range(1, 20) AS i CREATE (:A {x: i})`); err != nil {
		t.Fatal(err)
	}
	if err := f1Exec(eng, `CREATE INDEX FOR (n:A) ON (n.x)`); err != nil {
		t.Fatal(err)
	}
	src := f1PinnedResolver(t, eng)
	if c := src.Statistics(); c != nil {
		t.Fatalf("Statistics() = %p with %d pairs on a stats-free engine, want nil", c, c.Size())
	}
	if statsCollectorPresent(src) {
		t.Fatal("statsCollectorPresent on a stats-free engine")
	}
	if err := eng.RefreshStatistics(context.Background()); err != nil {
		t.Fatalf("RefreshStatistics: %v", err)
	}
	if c := f1PinnedResolver(t, eng).Statistics(); c == nil || c.Size() == 0 {
		t.Fatal("Statistics() is empty after a refresh over an indexed property")
	}
}

// f1FindPlanNode returns the first node of the tree rooted at n named name.
func f1FindPlanNode(n *exec.PlanNode, name string) *exec.PlanNode {
	if n == nil {
		return nil
	}
	if n.Name == name {
		return n
	}
	for i := range n.Children {
		if f := f1FindPlanNode(&n.Children[i], name); f != nil {
			return f
		}
	}
	return nil
}

// TestF1PagedScansUseTheNeo4jOperatorNames: FINDING 5770. EXPLAIN names a
// paged label scan NodeByLabelScan with its label, and a paged all-nodes scan
// AllNodesScan.
func TestF1PagedScansUseTheNeo4jOperatorNames(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	if err := f1Exec(eng, `CREATE (:Plan {n: 1}), (:Plan:Other {n: 2})`); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ q, name, detail string }{
		{`EXPLAIN MATCH (n:Plan) RETURN n`, "NodeByLabelScan", "Plan"},
		{`EXPLAIN MATCH (n) RETURN n`, "AllNodesScan", ""},
	} {
		r, err := eng.RunInTx(context.Background(), c.q, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		for r.Next() {
		}
		plan := r.Plan()
		if err := errors.Join(r.Err(), r.Close()); err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		tree := exec.RenderPlanNode(plan)
		n := f1FindPlanNode(plan, c.name)
		if n == nil {
			t.Fatalf("%s: no %s in the plan:\n%s", c.q, c.name, tree)
		}
		if n.Detail != c.detail {
			t.Errorf("%s: %s detail = %q, want %q", c.q, c.name, n.Detail, c.detail)
		}
		if strings.Contains(tree, "PagedNodeScan") {
			t.Errorf("%s: the plan still names the Go operator type:\n%s", c.q, tree)
		}
	}
}

// TestF1RowNodeIDRefusesAViewWithoutASnapshot: FINDING 5785. A view of a paged
// graph taken without a snapshot has no paged seam, so no typed row predicate is
// built over it and the boxed one decides every row.
func TestF1RowNodeIDRefusesAViewWithoutASnapshot(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	if err := f1Exec(eng, `CREATE (:A {x: 1})`); err != nil {
		t.Fatal(err)
	}
	view := g.ReadAt(nil)
	if pagedOf(view) != nil {
		t.Fatal("a view without a snapshot has a paged seam: the case this guards no longer exists")
	}
	pred := &ast.BinaryOp{
		Operator: "=", Left: &ast.Property{Receiver: &ast.Variable{Name: "n"}, Key: "x"}, Right: &ast.IntLiteral{Value: 1},
	}
	rs := newRowSchema(map[string]int{"n": 0})
	if _, ok := newRowTypedPredicate(pred, newRowBindPlan(rs, &buildOpts{}, view, nil), nil, nil); ok {
		t.Fatal("a typed row predicate was built over a view without a snapshot")
	}
}

// TestF1DegreeEstimateReadsThePagedStore: FINDING 5785. The anchor swap's
// degree estimate D(label, type, dir) comes from the paged store, and a
// source without a paged store falls back.
func TestF1DegreeEstimateReadsThePagedStore(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	if err := f1Exec(eng, `CREATE (a:A)-[:R]->(:B), (a)-[:R]->(:B), (:A)-[:R]->(:B)`); err != nil {
		t.Fatal(err)
	}
	src := f1PinnedResolver(t, eng)
	for _, c := range []struct {
		label string
		dir   count.Direction
		want  float64
	}{
		{"A", count.Out, 3},
		{"B", count.In, 3},
		{"A", count.In, 0},
	} {
		e := degreeCardinalityEstimate(src, c.label, "R", c.dir)
		if e.source != estSample || e.rows != c.want || e.low != c.want || e.high != c.want {
			t.Errorf("D(%s, R, %v) = %+v, want %v of a sample, without an error", c.label, c.dir, e, c.want)
		}
	}
	if e := degreeCardinalityEstimate(src, "", "R", count.Out); e.source != estExact || e.rows != 3 {
		t.Errorf("D of no label = %+v, want the exact 3 of the type", e)
	}
	if e := degreeCardinalityEstimate(fmt.Stringer(nil), "A", "R", count.Out); e.source != estFallback {
		t.Errorf("D over a source without a paged store = %+v, want estFallback", e)
	}
}
