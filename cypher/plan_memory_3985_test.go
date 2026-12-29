package cypher_test

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// allocatedBy returns the bytes run allocates.
func allocatedBy(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// TestPlanMemoryIsBounded pins that a statement whose plan holds rows and cursors for
// its length is refused before it takes the memory: over the limit of the statement, and
// over 1 GiB when there is none. On an empty graph of one node, 8,000 clauses took
// 2 to 3 GiB.
func TestPlanMemoryIsBounded(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !cypher.InOwnProcess(t) {
		return
	}
	const mib = 1 << 20
	limits := map[string]struct {
		opts cypher.EngineOptions
		n    int
		most uint64 // of what the refused statement may allocate: its own parse and plan
	}{
		"default":         {cypher.EngineOptions{}, 8000, 400 * mib},
		"statement limit": {cypher.EngineOptions{MaxStatementMemory: 64 * mib}, 3000, 200 * mib},
		"pool":            {cypher.EngineOptions{MemoryBudget: 64 * mib, MemoryAdmissionWait: -1}, 3000, 200 * mib},
		"no tracking":     {cypher.EngineOptions{MemoryBudget: -1}, 8000, 400 * mib},
	}
	for name, l := range limits {
		want := cypher.ErrStatementMemoryExceeded
		if name == "pool" {
			want = cypher.ErrMemoryPoolExhausted
		}
		for _, shape := range []string{"optional match", "match", "merge relationship", "exists clauses"} {
			if shape == "merge relationship" && name == "pool" {
				continue // over the limit of a statement too, which comes first
			}
			t.Run(name+"/"+shape, func(t *testing.T) {
				env := testfw.Begin(t)
				e := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), l.opts)
				if err := finishShape(e.RunInTx(t.Context(), "CREATE (a:A {b: 1})", nil)); err != nil {
					t.Fatal(err)
				}
				n := l.n
				if shape == "merge relationship" {
					n = 6000 // three steps each
				}
				text := shapeNamed(shape).text(n)
				var err error
				got := allocatedBy(func() { err = finishShape(e.RunInTx(t.Context(), text, nil)) })
				if !errors.Is(err, want) {
					t.Errorf("%d repetitions: %v, want %v", n, err, want)
				}
				if got > l.most {
					t.Errorf("%d repetitions allocated %d MiB, want at most %d", n, got/mib, l.most/mib)
				}
				// The statement returned what it took: an ordinary one runs.
				if err := finishShape(e.RunInTx(t.Context(), "MATCH (a) MATCH (b) RETURN count(*) AS x", nil)); err != nil {
					t.Errorf("after the refusal: %v", err)
				}
				env.Logf("%s: %d MiB", text[:40], got/mib)
			})
		}
	}
}

// TestPlanMemoryOfOrdinaryStatements pins that plans of hundreds of clauses need no
// setting, also under a small statement limit.
func TestPlanMemoryOfOrdinaryStatements(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), cypher.EngineOptions{MaxStatementMemory: 256 << 20})
	if err := finishShape(e.RunInTx(t.Context(), "CREATE (a:A {b: 1})", nil)); err != nil {
		t.Fatal(err)
	}
	for _, shape := range []string{"optional match", "match", "create", "create parts", "unwind names", "exists clauses"} {
		if err := finishShape(e.RunInTx(t.Context(), shapeNamed(shape).text(500), nil)); err != nil {
			t.Errorf("%s: %v", shape, err)
		}
	}
}

// TestHopsShareTheirRelationshipColumns pins that the memory of building a chain of hops
// grows with the hops: each held a list of its own of the relationships before it.
func TestHopsShareTheirRelationshipColumns(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !cypher.InOwnProcess(t) { // it reads the allocations of the process
		return
	}
	measure := func(n int) uint64 {
		e := cypher.NewEngine(lpgtest.StringFloat64(t))
		text := "EXPLAIN MATCH ()" + strings.Repeat("--()", n) + " RETURN 1 AS x"
		return allocatedBy(func() {
			if err := finishShape(e.Run(t.Context(), text, nil)); err != nil {
				t.Fatal(err)
			}
		})
	}
	short, long := measure(2000), measure(6000)
	if ratio := float64(long) / float64(short); ratio > 3.6 {
		t.Errorf("2,000 hops allocate %d MiB and 6,000 %d MiB: %.1f times, want about 3", short>>20, long>>20, ratio)
	}
}

// TestExplainOfManyPatternsIsNotCubic pins the cost of the variables in a rendered plan:
// 400 pattern comprehensions took 2 GiB, and 1,000 took 21 GiB and 35 s.
func TestExplainOfManyPatternsIsNotCubic(t *testing.T) {
	testfw.Begin(t)
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	text := shapeNamed("pattern comprehensions").text(400)
	got := allocatedBy(func() {
		if _, err := e.ExplainTableCtx(context.Background(), text, nil); err != nil {
			t.Fatal(err)
		}
	})
	if got > 400<<20 {
		t.Errorf("allocated %d MiB, want at most 400", got>>20)
	}
}
