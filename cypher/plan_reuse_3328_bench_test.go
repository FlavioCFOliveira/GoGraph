package cypher_test

// plan_reuse_3328_bench_test.go — A/B witnesses for rmp #3328 (the
// reverse→forward table shared per cached CSR pair) and rmp #3329 (point-lookup
// index and bind state resolved once per cached plan). Both use the exported API
// only, so the same file measures the code before and after the change. They
// model the Portal BASE shapes the profile at d3def4fe ranked (Q030/Q031 and
// Q001): every execution runs against an unchanged graph, at 1 and 8 workers
// (-cpu 1,8).

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

// pointLookupSchema mimics the Portal BASE catalog: a uniqueness constraint per
// label, each backed by an index whose name is not the auto-generated
// "<label>_<prop>_hash", plus btree indexes — so a point lookup's index is found
// only by walking the catalog.
func pointLookupSchema() []string {
	var qs []string
	for i := 0; i < 16; i++ {
		qs = append(qs, fmt.Sprintf("CREATE CONSTRAINT pb_l%d_key FOR (n:L%d) REQUIRE n.key IS UNIQUE", i, i))
	}
	qs = append(qs, "CREATE CONSTRAINT pb_contract_key FOR (n:Contract) REQUIRE n.contractId IS UNIQUE")
	for _, p := range []string{"signingDate", "publicationDate", "price", "year"} {
		qs = append(qs, fmt.Sprintf("CREATE INDEX pb_contract_%s FOR (n:Contract) ON (n.%s) OPTIONS {indexType: 'btree'}", p, p))
	}
	return qs
}

// BenchmarkPointLookupCachedPlan executes the Q001 shape — an equality lookup on
// a constraint-backed key, projecting five properties — on one cached plan.
func BenchmarkPointLookupCachedPlan(b *testing.B) {
	setup := append([]string{
		`UNWIND range(0, 19999) AS i CREATE (:Contract {contractId: 'c' + toString(i), object: 'o' + toString(i), price: toFloat(i), signingDate: i, year: 2012 + i % 3})`,
	}, pointLookupSchema()...)
	eng := benchSetup(b, setup...)
	const q = `MATCH (c:Contract {contractId: $contractId})
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded,
       c.signingDate AS signed, c.year AS year`
	benchRunParallel(b, eng, q, func(i int) map[string]any {
		return map[string]any{"contractId": fmt.Sprintf("c%d", (i*7919)%20000)}
	})
}

// BenchmarkVarLengthInCachedPair executes the Q030 shape — a reverse
// variable-length walk down a classification tree, then a reverse hop to the
// classified contracts — on one cached plan over an unchanged graph of about
// 150k relationships, so the reverse→forward table is the same on every run.
func BenchmarkVarLengthInCachedPair(b *testing.B) {
	eng := benchSetup(b,
		`CREATE (:CPV {code: 'root'})`,
		`MATCH (r:CPV {code: 'root'}) UNWIND range(0, 49) AS i CREATE (:CPV {code: 'm' + toString(i)})-[:PARENT]->(r)`,
		`MATCH (m:CPV) WHERE m.code STARTS WITH 'm' UNWIND range(0, 19) AS j CREATE (:CPV {code: m.code + '_' + toString(j)})-[:PARENT]->(m)`,
		`CREATE CONSTRAINT pb_cpv_key FOR (n:CPV) REQUIRE n.code IS UNIQUE`,
		`UNWIND range(0, 999) AS i CREATE (:Entity {key: 'e' + toString(i)})`,
		`UNWIND range(0, 49999) AS i
		 MATCH (v:CPV {code: 'm' + toString(i % 50) + '_' + toString((i / 50) % 20)})
		 MATCH (s:Entity {key: 'e' + toString(i % 1000)})
		 CREATE (v)<-[:CLASSIFIED_AS {value: toFloat(i)}]-(c:Contract {k: i})-[:AWARDED_TO]->(s)`,
		`MATCH (c:Contract) MATCH (s:Entity {key: 'e' + toString((c.k * 31) % 1000)}) CREATE (c)-[:HAD_BIDDER]->(s)`,
	)
	const q = `MATCH (root:CPV {code: $cpv})<-[:PARENT*0..7]-(:CPV)<-[r:CLASSIFIED_AS]-(c:Contract)
RETURN count(DISTINCT c) AS contracts, sum(r.value) AS value`
	benchRunParallel(b, eng, q, func(i int) map[string]any {
		return map[string]any{"cpv": fmt.Sprintf("m%d_%d", i%50, (i/50)%20)}
	})
}

// benchRunParallel drains q under b.RunParallel, one parameter map per call
// drawn from params by a per-goroutine counter.
func benchRunParallel(b *testing.B, eng *cypher.Engine, q string, params func(int) map[string]any) {
	b.Helper()
	ctx := context.Background()
	// Warm the plan cache and every per-pair structure once, outside the timer.
	res, err := eng.RunAny(ctx, q, params(0))
	if err != nil {
		b.Fatal(err)
	}
	for res.Next() {
	}
	if err := res.Close(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			res, err := eng.RunAny(ctx, q, params(i))
			if err != nil {
				b.Error(err)
				return
			}
			for res.Next() {
			}
			if err := res.Close(); err != nil {
				b.Error(err)
				return
			}
			i++
		}
	})
}
