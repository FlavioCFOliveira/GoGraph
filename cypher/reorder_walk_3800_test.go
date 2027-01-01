package cypher

// reorder_walk_3800_test.go — the planner passes that ask about the ancestors or the
// variables of every site of a plan (rmp #3800): what they keep per plan must equal
// what the definition computes per site, and compiling a statement must stop when its
// context is done.
//
// Layer: short.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// bareComponentByWalk is the definition of a bare reorder component: a node scan, or
// a plain Apply of two whose variables are disjoint.
func bareComponentByWalk(plan ir.LogicalPlan) bool {
	switch n := plan.(type) {
	case *ir.NodeByLabelScan, *ir.AllNodesScan:
		return true
	case *ir.Apply:
		return bareComponentByWalk(n.Outer) && bareComponentByWalk(n.Inner) && disjointByWalk(n.Outer, n.Inner)
	}
	return false
}

func disjointByWalk(a, b ir.LogicalPlan) bool {
	av := collectPlanVars(a)
	for v := range collectPlanVars(b) {
		if _, ok := av[v]; ok {
			return false
		}
	}
	return true
}

func armByWalk(plan ir.LogicalPlan) bool {
	if sel, ok := plan.(*ir.Selection); ok {
		_, ok := reorderFilteredScan(sel)
		return ok
	}
	return bareComponentByWalk(plan)
}

// planVarsByWalk is the definition of [collectPlanVars]: Vars of every operator.
func planVarsByWalk(p ir.LogicalPlan, out map[string]bool) {
	if p == nil {
		return
	}
	for _, v := range p.Vars() {
		if v != "" {
			out[v] = true
		}
	}
	for _, c := range p.Children() {
		planVarsByWalk(c, out)
	}
}

func TestReorderSitesMatchWalks_3800(t *testing.T) {
	e := testfw.Begin(t)
	e.Parallel()
	scenarios, err := tck.LoadScenarios()
	if err != nil {
		t.Fatal(err)
	}
	queries := slices.Grow([]string{
		"MATCH (a:A), (b:B), (c), (d) RETURN count(*)",
		"MATCH (a:A), (b:B {k: 1}), (c {k: 2}) RETURN a",
		"MATCH (a:A), (b:B {k: 1}) RETURN a ORDER BY a LIMIT 3",
		"MATCH (a:A), (b:B {k: 1}) WITH a, b ORDER BY a.k RETURN collect(b)",
		"MATCH (a), (b) WITH count(*) AS c MATCH (d), (e) RETURN c, d, e",
		"MATCH (a), (b) CALL { MATCH (c), (d:D) RETURN c LIMIT 1 } RETURN a",
		"MATCH (a), (b) RETURN [(a)-->(x) | x] UNION MATCH (a), (c:C) RETURN a",
	}, 300)
	for range 300 {
		// The walks cost the square of the plan: the few statements of tens of
		// kilobytes are left out.
		if q := scenarios[e.Rand().IntN(len(scenarios))].Query; len(q) < 2000 {
			queries = append(queries, q)
		}
	}
	sites, candidates := 0, 0
	for _, q := range queries {
		tree, err := parser.Parse(q)
		if err != nil {
			continue
		}
		plan, err := ir.FromAST(tree)
		if err != nil {
			continue
		}
		vars := map[string]bool{}
		planVarsByWalk(plan, vars)
		if got := collectPlanVars(plan); len(got) != len(vars) {
			t.Errorf("%s: collectPlanVars %v, walk %v", q, got, vars)
		}
		var want []*ir.Apply
		var walk func(ir.LogicalPlan, []ir.LogicalPlan, *ancestry)
		walk = func(p ir.LogicalPlan, spine []ir.LogicalPlan, above *ancestry) {
			if p == nil {
				return
			}
			sites++
			suppress := SuppressReorder(spine)
			if got := above.suppressesReorder(); got != suppress {
				t.Errorf("%s\nabove %T: ancestry %v, SuppressReorder %v", q, p, got, suppress)
			}
			if ap, ok := p.(*ir.Apply); ok && !suppress && armByWalk(ap.Outer) && armByWalk(ap.Inner) && disjointByWalk(ap.Outer, ap.Inner) {
				want = append(want, ap)
			}
			below := append([]ir.LogicalPlan{p}, spine...)
			for _, c := range p.Children() {
				walk(c, below, above.under(p))
			}
		}
		walk(plan, nil, nil)
		if got := collectReorderCandidates(plan); !slices.Equal(got, want) {
			t.Errorf("%s: %d candidates, walk %d", q, len(got), len(want))
		}
		candidates += len(want)
	}
	if sites < 1000 || candidates < 5 {
		t.Fatalf("%d sites and %d candidates compared", sites, candidates)
	}
}

// doneAfter is a context that is cancelled at its n-th Err call, which places the
// cancellation at an exact point of the work that polls it.
type doneAfter struct {
	context.Context //nolint:containedctx // the test double wraps the context it stands for
	left            int
}

func (c *doneAfter) Err() error {
	c.left--
	if c.left < 0 {
		return context.Canceled
	}
	return nil
}

func TestCompilationStopsWhenContextIsDone_3800(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := NewEngine(lpgtest.StringFloat64(t))
	const clauses = 3000
	q := strings.Repeat("MATCH (x) ", clauses) + "RETURN 1"
	tree, err := parser.Parse(q)
	if err != nil {
		t.Fatal(err)
	}
	// What the parser polls, and what the whole compilation does.
	count := func(f func(context.Context) error) int {
		c := &doneAfter{Context: context.Background(), left: 1 << 40}
		if err := f(c); err != nil {
			t.Fatal(err)
		}
		return 1<<40 - c.left
	}
	parsing := count(func(ctx context.Context) error { _, _, err := parser.ParseStatementContext(ctx, q); return err })
	all := count(func(ctx context.Context) error { _, err := eng.compilePlanCacheEntryContext(ctx, q); return err })
	translating := count(func(ctx context.Context) error { _, err := ir.FromASTContext(ctx, tree); return err })
	if translating < clauses/64 {
		t.Fatalf("translating %d clauses reads the context %d times", clauses, translating)
	}
	if all <= parsing+translating {
		t.Errorf("compiling reads the context %d times, parsing %d, translating %d: the passes after them read it never", all, parsing, translating)
	}
	for _, at := range []int{0, 1, translating / 2, translating - 1} {
		if _, err := ir.FromASTContext(&doneAfter{Context: context.Background(), left: at}, tree); !errors.Is(err, context.Canceled) {
			t.Errorf("context done at read %d of %d of the translation: %v", at, translating, err)
		}
		c := &doneAfter{Context: context.Background(), left: parsing + at}
		if _, err := eng.compilePlanCacheEntryContext(c, q); !errors.Is(err, context.Canceled) {
			t.Errorf("context done at read %d of the translation of a compilation: %v", at, err)
		} else if c.left < -2 {
			t.Errorf("the compilation read a done context %d times", -c.left)
		}
	}
	// A cancelled compilation leaves nothing behind: the text compiles afterwards.
	if entry, err := eng.compilePlanCacheEntryContext(context.Background(), q); err != nil || entry.plan == nil {
		t.Errorf("compiling after the cancellations: %v", err)
	}
}

// TestPlanBuildStopsWhenContextIsDone_3800 cancels a cached statement while its
// operators are built, on the read and on the write path.
func TestPlanBuildStopsWhenContextIsDone_3800(t *testing.T) {
	testfw.Begin(t).Parallel()
	const clauses = 1000
	for name, q := range map[string]string{
		"read":  strings.Repeat("MATCH (x) ", clauses) + "RETURN 1 AS r",
		"write": strings.Repeat("CREATE () ", clauses),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			entry, _, err := NewEngine(lpgtest.StringFloat64(t)).parseAndAnalyse(q)
			if err != nil {
				t.Fatal(err)
			}
			plan := entry.plan
			if pr, ok := plan.(*ir.ProduceResults); ok {
				plan = pr.Child
			}
			bopts := &buildOpts{queryCtx: &doneAfter{Context: context.Background(), left: 3}}
			schema, args := map[string]int{}, map[uint32]*exec.Argument{}
			if name == "read" {
				_, err = buildOperator(plan, nil, nil, nil, nil, schema, nil, nil, args, bopts)
			} else {
				_, err = buildOperatorWrite(plan, nil, nil, nil, nil, schema, nil, nil, nil, args, bopts)
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("context done at its fourth read: %v", err)
			}
		})
	}
}
