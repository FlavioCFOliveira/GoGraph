package cypher

// lazy_node_list_alloc_test.go — the work rmp #3339 removes: a collect(n) list
// read through reduce() builds no whole node. The fixture models Portal BASE
// Q032: contracts with many properties, executed in a municipality or a
// district, municipalities part of a district.
//
// This file uses only API that predates rmp #3339, so it runs unchanged against
// the previous tree (the allocation bound fails there).
//
// Layer: short.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

const (
	// lazyListReduceAllocBound is the allocation bound of
	// [TestLazyNodeList_ReduceAllocationBound], per collected contract.
	lazyListReduceAllocBound = 20.0
	// lazyListContracts is the size the benchmarks measure; lazyListFew is enough for a
	// test of the values, in lists of 20 (rmp #3623).
	lazyListContracts      = 1200
	lazyListFew            = 120
	lazyListDistricts      = 6
	lazyListMunicipalities = 30
	// lazyListFillerProps is the number of properties a contract carries besides
	// key and price, so a whole contract costs what a Portal BASE one does.
	lazyListFillerProps = 14
)

// lazyListQ032 is Portal BASE Q032 verbatim.
const lazyListQ032 = `MATCH (c:Contract)-[:EXECUTED_IN]->(l)
OPTIONAL MATCH (l)-[:PART_OF]->(up:District)
WITH c, l, CASE WHEN l:District THEN l WHEN l:Municipality THEN up END AS d
WHERE d IS NOT NULL
WITH d, collect(DISTINCT c) AS cs, count(DISTINCT CASE WHEN l:Municipality THEN l END) AS municipalities
RETURN d.key AS district, size(cs) AS contracts,
       reduce(total = 0.0, x IN cs | total + x.price) AS awarded, municipalities
ORDER BY awarded DESC, district`

// lazyListReduce is the part of Q032 rmp #3339 changes: a collected list read
// through size() and reduce(), one property per element.
const lazyListReduce = `MATCH (c:Contract)-[:EXECUTED_IN]->(d:District)
WITH d, collect(DISTINCT c) AS cs
RETURN d.key AS district, size(cs) AS contracts,
       reduce(total = 0.0, x IN cs | total + x.price) AS awarded
ORDER BY awarded DESC, district`

// lazyListCollectReturn collects the same contracts and returns the lists, so
// every element is observed whole.
const lazyListCollectReturn = `MATCH (c:Contract)-[:EXECUTED_IN]->(d:District)
WITH d, collect(c) AS cs
RETURN d.key AS district, cs
ORDER BY district`

// lazyListGraph builds the fixture, with the given number of contracts. Contract i is executed in municipality
// i % lazyListMunicipalities when i is even and in district i % lazyListDistricts
// otherwise; municipality m is part of district m % lazyListDistricts.
func lazyListGraph(tb testing.TB, contracts int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpgtest.StringFloat64(tb)
	tb.Cleanup(func() { _ = g.Close() })
	must := func(err error) {
		tb.Helper()
		if err != nil {
			tb.Fatal(err)
		}
	}
	node := func(k, label string, props map[string]lpg.PropertyValue) {
		tb.Helper()
		must(g.AddNode(k))
		must(g.SetNodeLabel(k, label))
		for pk, pv := range props {
			must(g.SetNodeProperty(k, pk, pv))
		}
	}
	for i := range lazyListDistricts {
		node(fmt.Sprintf("d%d", i), "District", map[string]lpg.PropertyValue{"key": lpg.StringValue(fmt.Sprintf("D%02d", i))})
	}
	for i := range lazyListMunicipalities {
		k := fmt.Sprintf("m%d", i)
		node(k, "Municipality", map[string]lpg.PropertyValue{"key": lpg.StringValue(fmt.Sprintf("M%02d", i))})
		must(g.AddEdgeLabeled(k, fmt.Sprintf("d%d", i%lazyListDistricts), 1, "PART_OF"))
	}
	for i := range contracts {
		k := fmt.Sprintf("c%d", i)
		props := map[string]lpg.PropertyValue{
			"key":   lpg.StringValue(fmt.Sprintf("C%05d", i)),
			"price": lpg.Float64Value(float64(i%97) * 1.25),
		}
		for f := range lazyListFillerProps {
			props[fmt.Sprintf("f%02d", f)] = lpg.StringValue(fmt.Sprintf("value %d of contract %d", f, i))
		}
		node(k, "Contract", props)
		to := fmt.Sprintf("d%d", i%lazyListDistricts)
		if i%2 == 0 {
			to = fmt.Sprintf("m%d", i%lazyListMunicipalities)
		}
		must(g.AddEdgeLabeled(k, to, 1, "EXECUTED_IN"))
	}
	return g
}

// drainLazyList runs q on e and reads every row.
func drainLazyList(tb testing.TB, e *Engine, q string) int {
	tb.Helper()
	res, err := e.Run(context.Background(), q, nil)
	if err != nil {
		tb.Fatalf("Run: %v", err)
	}
	n := 0
	for res.Next() {
		n++
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("Err: %v", err)
	}
	_ = res.Close()
	return n
}

// TestLazyNodeList_ReduceAllocationBound pins that a collected list read
// through reduce() builds no whole contract. Allocations per collected contract,
// measured on this fixture (darwin/arm64): 46.22 before (afbc988e), 8.23
// after; the bound sits between them. A whole contract costs a
// property map of 16 boxed values, so a regression back to whole nodes exceeds
// the bound by far.
func TestLazyNodeList_ReduceAllocationBound(t *testing.T) {
	const contracts = 400
	const direct = contracts / 2 // those executed directly in a district: the odd ones
	e := NewEngine(lazyListGraph(t, contracts))
	// Odd contracts sit in the odd districts.
	if rows := drainLazyList(t, e, lazyListReduce); rows != lazyListDistricts/2 {
		t.Fatalf("returned %d rows, want %d", rows, lazyListDistricts/2)
	}
	perContract := testing.AllocsPerRun(3, func() { drainLazyList(t, e, lazyListReduce) }) / direct
	t.Logf("collect + reduce: %.2f allocs per contract", perContract)
	const bound = lazyListReduceAllocBound
	if perContract > bound {
		t.Errorf("collect + reduce: %.2f allocs per contract, want <= %v (collected contracts are built whole)", perContract, bound)
	}
}

// BenchmarkLazyNodeList measures the collect + reduce shape, Q032 verbatim, and
// a collect + RETURN shape, whose every element is observed.
func BenchmarkLazyNodeList(b *testing.B) {
	e := NewEngine(lazyListGraph(b, lazyListContracts))
	for _, bc := range []struct{ name, q string }{
		{"Reduce", lazyListReduce},
		{"Q032", lazyListQ032},
		{"CollectReturn", lazyListCollectReturn},
	} {
		b.Run(bc.name, func(b *testing.B) {
			drainLazyList(b, e, bc.q)
			b.ReportAllocs()
			for b.Loop() {
				drainLazyList(b, e, bc.q)
			}
		})
	}
}
