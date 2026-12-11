package cypher_test

// memtrack_3378_bench_test.go — A/B witnesses for rmp #3378 (statement memory
// accounting and admission). They use the exported API only, so the same file
// measures the code before and after the change, at 1 and 8 workers (-cpu 1,8):
// a cached point lookup, the Portal BASE Q001 shape, and the Q007 shape, whose
// aggregation and pattern comprehension make it an accounted statement.

import (
	"fmt"
	"testing"
)

// BenchmarkMem3378PointLookup executes a one-column equality lookup on a
// constraint-backed key on one cached plan.
func BenchmarkMem3378PointLookup(b *testing.B) {
	eng := benchSetup(b,
		`UNWIND range(0, 19999) AS i CREATE (:Contract {contractId: 'c' + toString(i), price: toFloat(i)})`,
		`CREATE CONSTRAINT m3378_contract_key FOR (n:Contract) REQUIRE n.contractId IS UNIQUE`)
	benchRunParallel(b, eng, `MATCH (c:Contract {contractId: $id}) RETURN c.price AS price`, func(i int) map[string]any {
		return map[string]any{"id": fmt.Sprintf("c%d", (i*7919)%20000)}
	})
}

// BenchmarkMem3378Q001 executes the Q001 shape: an equality lookup projecting
// five properties.
func BenchmarkMem3378Q001(b *testing.B) {
	eng := benchSetup(b,
		`UNWIND range(0, 19999) AS i CREATE (:Contract {contractId: 'c' + toString(i), object: 'o' + toString(i), price: toFloat(i), signingDate: i, year: 2012 + i % 3})`,
		`CREATE CONSTRAINT m3378_contract_key FOR (n:Contract) REQUIRE n.contractId IS UNIQUE`)
	const q = `MATCH (c:Contract {contractId: $contractId})
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded,
       c.signingDate AS signed, c.year AS year`
	benchRunParallel(b, eng, q, func(i int) map[string]any {
		return map[string]any{"contractId": fmt.Sprintf("c%d", (i*7919)%20000)}
	})
}

// BenchmarkMem3378Q007 executes the Q007 shape: an announcement, its chain of
// earlier announcements (OPTIONAL variable-length, aggregated with max) and its
// contracts (pattern comprehension).
func BenchmarkMem3378Q007(b *testing.B) {
	eng := benchSetup(b,
		`UNWIND range(0, 4999) AS i CREATE (:Announcement {announcementId: 'a' + toString(i), basePrice: toFloat(i)})`,
		`CREATE CONSTRAINT m3378_ann_key FOR (n:Announcement) REQUIRE n.announcementId IS UNIQUE`,
		`UNWIND range(1, 4999) AS i WITH i WHERE i % 5 <> 0
		 MATCH (a:Announcement {announcementId: 'a' + toString(i)}), (p:Announcement {announcementId: 'a' + toString(i - 1)})
		 CREATE (a)-[:PRECEDED_BY]->(p)`,
		`UNWIND range(0, 19999) AS i MATCH (a:Announcement {announcementId: 'a' + toString(i % 5000)})
		 CREATE (:Contract {contractId: 'c' + toString(i), price: toFloat(i)})-[:ANNOUNCED_IN]->(a)`)
	const q = `MATCH (a:Announcement {announcementId: $announcementId})
OPTIONAL MATCH chain = (a)-[:PRECEDED_BY*1..10]->(prev:Announcement)
WITH a, max(length(chain)) AS earlierNotices
RETURN a.announcementId AS announcement, a.basePrice AS basePrice, earlierNotices,
       [(a)<-[:ANNOUNCED_IN]-(c:Contract) | [c.contractId, c.price]] AS contracts`
	benchRunParallel(b, eng, q, func(i int) map[string]any {
		return map[string]any{"announcementId": fmt.Sprintf("a%d", (i*7919)%5000)}
	})
}
