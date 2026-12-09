package portalbase

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// sectionG returns section G of the question catalogue: writes, Q097–Q100
// (docs/benchmarks/portalbase-questions.md § 10), in catalogue order. Every
// question runs through PortalBaseWrite, one Engine.RunInTx transaction per
// execution, and writes only the namespace of § 2.1 (questions_restore.go).
// Q100 removes every write of Q097–Q099, and its check requires the graph to
// be back at the baseline the read questions see.
func sectionG() []question {
	return []question{
		{
			// $flag is one of the red-flag question ids Q045–Q084, drawn
			// from the question's seeded scalar stream.
			id: "Q097", section: 'G', kind: qWrite, ordered: true,
			pools: []string{PoolContracts},
			params: func(d *draw) (map[string]expr.Value, error) {
				flag := firstFlag + int(scalarDraw(d, "Q097", 0)%flagCount)
				return map[string]expr.Value{
					"contractId": d.Value(0),
					"flag":       expr.StringValue(fmt.Sprintf("Q%03d", flag)),
				}, nil
			},
			cypher: `MATCH (c:Contract {contractId: $contractId})
MERGE (f:` + writeLabel + ` {key: $flag})
MERGE (c)-[:` + writeRelType + `]->(f)`,
		},
		{
			id: "Q098", section: 'G', kind: qWrite, ordered: true,
			pools: []string{PoolContracts, PoolWindows},
			params: func(d *draw) (map[string]expr.Value, error) {
				from, _, err := window(d.Value(1))
				if err != nil {
					return nil, err
				}
				return map[string]expr.Value{
					"contractId": d.Value(0),
					"status":     reviewStatuses[scalarDraw(d, "Q098", 0)%uint64(len(reviewStatuses))],
					"on":         from,
				}, nil
			},
			cypher: `MATCH (c:Contract {contractId: $contractId})
SET c.reviewStatus = $status, c.reviewedOn = $on`,
		},
		{
			// $id = bench-<worker>-<iteration>; $price is a whole number of
			// euros in [1 000, 100 000) from the question's seeded scalar
			// stream; $date is WINDOWS.$from and $year its year.
			id: "Q099", section: 'G', kind: qWrite, ordered: true,
			pools: []string{PoolBuyers, PoolSuppliers, PoolCPVs, PoolWindows},
			params: func(d *draw) (map[string]expr.Value, error) {
				from, _, err := window(d.Value(3))
				if err != nil {
					return nil, err
				}
				date, ok := from.(expr.DateValue)
				if !ok {
					return nil, fmt.Errorf("window start %v is not a date", from)
				}
				price := minPrice + scalarDraw(d, "Q099", 0)%(maxPrice-minPrice)
				return map[string]expr.Value{
					"id":       expr.StringValue(fmt.Sprintf("%s%d-%d", writeIDPrefix, d.W.Index, d.W.Iter)),
					"buyer":    d.Value(0),
					"supplier": d.Value(1),
					"cpv":      d.Value(2),
					"price":    expr.FloatValue(float64(price)),
					"date":     date,
					"year":     expr.IntegerValue(date.Year),
				}, nil
			},
			cypher: `MATCH (b:Entity {key: $buyer}), (s:Entity {key: $supplier}), (v:CPV {code: $cpv})
CREATE (c:Contract {contractId: $id, price: $price, year: $year,
                    publicationDate: $date, signingDate: $date})
CREATE (c)-[:AWARDED_BY {position: 0}]->(b)
CREATE (c)-[:AWARDED_TO {position: 0}]->(s)
CREATE (c)-[:CLASSIFIED_AS {position: 0, value: $price}]->(v)`,
		},
		{
			// One row: the counts of removed contracts, removed flags and
			// reset reviews. The check proves the restoration.
			id: "Q100", section: 'G', kind: qWrite, ordered: true,
			cypher: `OPTIONAL MATCH (c:Contract)
WHERE c.contractId STARTS WITH '` + writeIDPrefix + `'
DETACH DELETE c
WITH count(c) AS removedContracts
OPTIONAL MATCH (f:` + writeLabel + `)
DETACH DELETE f
WITH removedContracts, count(f) AS removedFlags
OPTIONAL MATCH (r:Contract)
WHERE r.reviewStatus IS NOT NULL
REMOVE r.reviewStatus, r.reviewedOn
RETURN removedContracts, removedFlags, count(r) AS reviewedReset`,
			check: func(ctx context.Context, s *questionState, _ *qResult) error {
				return s.checkRestored(ctx)
			},
		},
	}
}

// Scalar parameters of section G (§ 10).
const (
	firstFlag = 45 // Q097's $flag: Q045 …
	flagCount = 40 // … Q084
	minPrice  = 1_000
	maxPrice  = 100_000 // exclusive
)

// reviewStatuses are the values of Q098's $status.
var reviewStatuses = [...]expr.Value{expr.StringValue("open"), expr.StringValue("cleared"), expr.StringValue("referred")}

// scalarDraw returns the k-th scalar of question id's seeded stream for
// draw d: a function of (run seed, question, feed item, k) only, so two runs
// with one seed draw the same scalars, as the pool tuple does.
func scalarDraw(d *draw, id string, k uint64) uint64 {
	return mix(mix(questionSeed(d.s.seed, id)^uint64(d.Item)) + k) //nolint:gosec // G115: Item >= 0
}
