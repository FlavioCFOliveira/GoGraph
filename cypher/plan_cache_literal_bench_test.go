package cypher_test

// plan_cache_literal_bench_test.go — what a plan-cache MISS costs, and what
// literal extraction recovers (rmp #2393, #2399).
//
// The plan cache keys on query text. Since rmp #2399 the text is first rewritten
// by parser.StripLiterals, so statements that differ only in a hoistable literal
// share one key (docs/design-plan-cache-literal-extraction.md). These arms are
// written against the PUBLIC API only, so the identical file can be compiled
// into an older build and the two builds compared on the same workload
// (docs/benchmarks/plan-cache-literal-extraction-2026-12-03.md).
//
// Arms:
//
//   - Hit_Parameterised: one text, the value bound as a parameter: the hit
//     reference.
//   - Miss_InlinedLiteral: 2048 distinct texts that differ ONLY in hoistable
//     integer literals — more than DefaultPlanCacheCapacity (1024), so keyed on
//     raw text every lookup misses. With extraction they share one entry.
//   - Miss_InlinedLiteralComment: the same values, made distinct by a trailing
//     comment instead. A comment is part of the key with or without extraction,
//     so this arm misses in every build: it is the cost of a genuine miss.
//   - Miss_InlinedLiteralNoComment: 64 distinct literal texts (< 1024), which
//     hit after the first pass in every build: the control.
//
// Run with:
//
//	go test -run=^$ -bench=BenchmarkPlanCache -benchmem -count=5 ./cypher/

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// planCacheLiteralVariants is the number of distinct query texts the miss arms
// cycle through. It must exceed cypher.DefaultPlanCacheCapacity so that, keyed on
// raw text, every lookup misses; the assertion below enforces that rather than
// trusting the constant.
const planCacheLiteralVariants = 2048

// planCacheSeedNodes is deliberately small. The point of measurement is the FRONT
// END (parse, semantic analysis, IR construction, plan build), so execution must
// not dominate: a large graph would bury the very difference being measured.
const planCacheSeedNodes = 64

// newPlanCacheEngine builds a small :Account graph for the literal benchmarks.
func newPlanCacheEngine(tb testing.TB) *cypher.Engine {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := cypher.NewEngine(g)
	for i := range planCacheSeedNodes {
		res, err := eng.RunInTx(context.Background(),
			fmt.Sprintf("CREATE (n:Account {id: %d})", i), nil)
		if err != nil {
			tb.Fatalf("seed %d: %v", i, err)
		}
		for res.Next() { // intentional full drain
		}
		if err := res.Close(); err != nil {
			tb.Fatalf("seed close %d: %v", i, err)
		}
	}
	return eng
}

// runPlanCacheQuery runs one query to completion, failing on any error.
func runPlanCacheQuery(b *testing.B, eng *cypher.Engine, q string, params map[string]expr.Value) {
	res, err := eng.RunInTx(context.Background(), q, params)
	if err != nil {
		b.Fatalf("run %q: %v", q, err)
	}
	for res.Next() { // intentional full drain
	}
	if err := res.Err(); err != nil {
		b.Fatalf("result %q: %v", q, err)
	}
	if err := res.Close(); err != nil {
		b.Fatalf("close %q: %v", q, err)
	}
}

// BenchmarkPlanCacheHit_Parameterised is the HIT arm: one query text, the value
// bound as a parameter, so every lookup after the first hits the cache.
func BenchmarkPlanCacheHit_Parameterised(b *testing.B) {
	eng := newPlanCacheEngine(b)
	const q = "MATCH (n:Account {id: $id}) RETURN n.id"
	// Warm the entry so the first timed iteration is not charged the only miss
	// this arm ever takes.
	runPlanCacheQuery(b, eng, q, map[string]expr.Value{"id": expr.IntegerValue(0)})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runPlanCacheQuery(b, eng, q, map[string]expr.Value{
			"id": expr.IntegerValue(int64(i % planCacheSeedNodes)),
		})
	}
}

// planCacheLiteralTexts renders the miss arm's texts: the id selects one of the
// seeded nodes, and the second literal, 64 + i, is distinct per text and never
// equal to a seeded id, so every text returns exactly the row its id selects.
func planCacheLiteralTexts() []string {
	texts := make([]string, planCacheLiteralVariants)
	for i := range texts {
		texts[i] = fmt.Sprintf("MATCH (n:Account {id: %d}) WHERE n.id <> %d RETURN n.id",
			i%planCacheSeedNodes, planCacheSeedNodes+i)
	}
	return texts
}

// BenchmarkPlanCacheMiss_InlinedLiteral is the MISS arm of rmp #2393: the
// varying values inlined into the text, 2048 distinct texts. Keyed on raw text
// every lookup misses; with literal extraction (#2399) they share one entry.
func BenchmarkPlanCacheMiss_InlinedLiteral(b *testing.B) {
	eng := newPlanCacheEngine(b)
	texts := planCacheLiteralTexts() // pre-rendered: formatting is not charged

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runPlanCacheQuery(b, eng, texts[i%planCacheLiteralVariants], nil)
	}
}

// BenchmarkPlanCacheMiss_InlinedLiteralComment is a genuine miss in every
// build: the texts differ in a trailing comment, which is part of the key.
func BenchmarkPlanCacheMiss_InlinedLiteralComment(b *testing.B) {
	eng := newPlanCacheEngine(b)
	texts := make([]string, planCacheLiteralVariants)
	for i := range texts {
		texts[i] = fmt.Sprintf("MATCH (n:Account {id: %d}) RETURN n.id /*%d*/",
			i%planCacheSeedNodes, i)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runPlanCacheQuery(b, eng, texts[i%planCacheLiteralVariants], nil)
	}
}

// BenchmarkPlanCacheMiss_InlinedLiteralNoComment is the miss arm without the
// trailing comment: the literal itself is what varies, exactly as a generated or
// ad-hoc workload would emit it. It is the honest shape of the problem, kept
// alongside the comment variant so the comment cannot be blamed for the result.
//
// It cycles only planCacheSeedNodes distinct texts (64 < 1024), so after the
// first pass every lookup HITS. That is the point: it isolates how much of the
// miss arm's cost is the distinct-text count rather than the inlining itself.
func BenchmarkPlanCacheMiss_InlinedLiteralNoComment(b *testing.B) {
	eng := newPlanCacheEngine(b)
	texts := make([]string, planCacheSeedNodes)
	for i := range texts {
		texts[i] = fmt.Sprintf("MATCH (n:Account {id: %d}) RETURN n.id", i)
	}
	for _, q := range texts { // warm all 64 entries
		runPlanCacheQuery(b, eng, q, nil)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		runPlanCacheQuery(b, eng, texts[i%planCacheSeedNodes], nil)
	}
}

// TestPlanCacheLiteralArmsAreValid guards the premises the arms rest on. Without
// it the miss arm could silently stop measuring a raw-text miss and still report
// a plausible number. Whether the arm SHARES one entry with extraction on is
// asserted in package cypher (TestPlanCacheLiteralMissArmSharesOneEntry), which
// can see the cache.
func TestPlanCacheLiteralArmsAreValid(t *testing.T) {
	// 1. Keyed on raw text, the miss arm must cycle MORE distinct texts than the
	//    cache can hold, or its lookups would hit.
	texts := planCacheLiteralTexts()
	distinct := map[string]bool{}
	for _, q := range texts {
		distinct[q] = true
	}
	if len(distinct) <= cypher.DefaultPlanCacheCapacity {
		t.Fatalf("miss arm cycles %d distinct texts against a %d-entry cache: keyed on raw "+
			"text every lookup would HIT after the first pass", len(distinct), cypher.DefaultPlanCacheCapacity)
	}
	// 2. Every arm must return the same rows, or they are not the same workload.
	eng := newPlanCacheEngine(t)
	ctx := context.Background()
	countRows := func(q string, params map[string]expr.Value) int {
		res, err := eng.RunInTx(ctx, q, params)
		if err != nil {
			t.Fatalf("run %q: %v", q, err)
		}
		n := 0
		for res.Next() {
			n++
		}
		if err := res.Err(); err != nil {
			t.Fatalf("result %q: %v", q, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("close %q: %v", q, err)
		}
		return n
	}
	want := countRows("MATCH (n:Account {id: $id}) RETURN n.id", map[string]expr.Value{"id": expr.IntegerValue(7)})
	if want != 1 {
		t.Fatalf("the parameterised arm returned %d rows, want 1", want)
	}
	for _, q := range []string{texts[7], texts[7+planCacheSeedNodes*3], "MATCH (n:Account {id: 7}) RETURN n.id /*7*/"} {
		if got := countRows(q, nil); got != want {
			t.Errorf("%s returned %d rows, the parameterised arm %d: the arms are not "+
				"running the same workload", q, got, want)
		}
	}
}
