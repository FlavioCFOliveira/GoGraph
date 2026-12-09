package portalbase

import "github.com/FlavioCFOliveira/GoGraph/cypher/expr"

// sectionB returns section B of the question catalogue: spending analysis,
// Q009–Q030 (docs/benchmarks/portalbase-questions.md § 5), in catalogue order.
// Scalar parameters ($limit, tolerances) are per-question constants written
// into the query text with the catalogue's defaults.
func sectionB() []question {
	return []question{
		{
			id: "Q009", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolSuppliers, PoolYears}, params: poolParams("supplier", "year"),
			cypher: `MATCH (s:Entity {key: $supplier})<-[:AWARDED_TO]-(c:Contract)
WHERE c.year = $year
RETURN count(c) AS contracts, sum(c.price) AS awarded`,
		},
		{
			id: "Q010", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolBuyers, PoolYears}, params: poolParams("buyer", "year"),
			cypher: `MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)
WHERE c.year = $year
RETURN count(c) AS contracts, sum(c.price) AS awarded`,
		},
		{
			id: "Q011", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolSuppliers, PoolWindows}, params: poolParams("supplier", ""),
			cypher: `MATCH (s:Entity {key: $supplier})<-[:AWARDED_TO]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate >= $from AND c.signingDate <= $to
RETURN b.key AS buyer, b.name AS name, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY awarded DESC, buyer`,
		},
		{
			id: "Q012", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (pt:ProcedureType)<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto'
RETURN b.key AS buyer, b.name AS name, count(c) AS directAwards, sum(c.price) AS value
ORDER BY directAwards DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q013", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolYears}, params: oneParam("year"),
			cypher: `MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.year = $year
RETURN b.key AS buyer, b.name AS name, count(c) AS contracts
ORDER BY contracts DESC, buyer
LIMIT 1`,
		},
		{
			id: "Q014", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (y:Contract)
WITH max(y.year) AS last
MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.year >= last - 1
RETURN b.key AS buyer, b.name AS name, sum(c.price) AS awarded
ORDER BY awarded DESC, buyer
LIMIT 1`,
		},
		{
			id: "Q015", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolBuyers}, params: oneParam("buyer"),
			cypher: `MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.closeDate IS NOT NULL
WITH s, count(c) AS closedContracts, sum(c.price) AS awarded, sum(c.effectivePrice) AS paid
RETURN s.key AS supplier, s.name AS name, closedContracts, awarded, paid,
       paid - awarded AS difference
ORDER BY abs(difference) DESC, supplier
LIMIT 50`,
		},
		{
			id: "Q016", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c1:Contract)-[:AWARDED_TO]->(p:Entity)
WHERE p.nif IS NOT NULL AND (left(p.nif, 1) IN ['1', '2', '3'] OR left(p.nif, 2) = '45')
MATCH (b)<-[:AWARDED_BY]-(c2:Contract)-[:AWARDED_TO]->(p)
WHERE c2.year > c1.year
  AND abs(c2.executionDays - c1.executionDays) <= 0.10 * c1.executionDays
  AND abs(c2.price - c1.price) <= 0.10 * abs(c1.price)
RETURN p.key AS person, b.key AS buyer, count(*) AS similarPairs,
       min(c1.year) AS firstYear, max(c2.year) AS lastYear
ORDER BY similarPairs DESC, person, buyer
LIMIT 100`,
		},
		{
			// top relies on collect keeping the ORDER BY input order
			// (rmp #3300 FINDING 3414: GoGraph preserves it).
			id: "Q017", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:EXECUTED_IN]->(l)
OPTIONAL MATCH (l)-[:PART_OF]->(up:District)
WITH c, CASE WHEN l:District THEN l WHEN l:Municipality THEN up END AS d
WHERE d IS NOT NULL
WITH DISTINCT c, d
MATCH (c)-[:AWARDED_BY]->(b:Entity)
WITH d, b, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY d.key, awarded DESC, b.key
WITH d, collect({buyer: b.key, contracts: contracts, awarded: awarded})[0..20] AS top
RETURN d.key AS district, top
ORDER BY district`,
		},
		{
			id: "Q018", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolBuyers}, params: oneParam("buyer"),
			cypher: `MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)
RETURN c.year AS year, count(c) AS contracts, sum(c.price) AS awarded,
       sum(CASE WHEN c.closeDate IS NOT NULL THEN c.effectivePrice END) AS paid
ORDER BY year`,
		},
		{
			id: "Q019", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (m:Municipality)<-[:EXECUTED_IN]-(c:Contract)
WITH DISTINCT m, c
WITH m, count(c) AS contracts, sum(c.price) AS awarded,
     sum(CASE WHEN c.closeDate IS NOT NULL THEN c.effectivePrice END) AS paid,
     collect(c) AS cs
UNWIND cs AS c
OPTIONAL MATCH (c)-[:AWARDED_TO]->(s:Entity)
RETURN m.key AS municipality, contracts, awarded, paid, count(DISTINCT s) AS suppliers
ORDER BY awarded DESC, municipality`,
		},
		{
			id: "Q020", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:OF_CONTRACT_TYPE]->(t:ContractType)
RETURN c.year AS year, t.name AS type, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY year, type`,
		},
		{
			id: "Q021", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (m:Municipality)<-[:EXECUTED_IN]-(c:Contract)-[:OF_CONTRACT_TYPE]->(t:ContractType)
WITH DISTINCT m, c, t
RETURN m.key AS municipality, c.year AS year, t.name AS type,
       count(c) AS contracts, sum(c.price) AS awarded
ORDER BY municipality, year, type`,
		},
		{
			id: "Q022", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolBuyers}, params: oneParam("buyer"),
			cypher: `MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)-[:OF_CONTRACT_TYPE]->(t:ContractType)
RETURN t.name AS type, count(c) AS contracts, sum(c.price) AS awarded, avg(c.price) AS mean
ORDER BY awarded DESC, type`,
		},
		{
			id: "Q023", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)
RETURN c.year AS year, count(c) AS contracts, sum(c.price) AS awarded,
       avg(c.price) AS mean, percentileCont(c.price, 0.5) AS median,
       sum(CASE WHEN c.closeDate IS NOT NULL THEN c.effectivePrice END) AS paid
ORDER BY year`,
		},
		{
			id: "Q024", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (pt:ProcedureType)<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(c:Contract)
RETURN c.year AS year, pt.name AS procedureType, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY year, awarded DESC, procedureType`,
		},
		{
			id: "Q025", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (:Contract)-[r:CLASSIFIED_AS]->(:CPV)-[:PARENT*0..7]->(d:CPV)
WHERE NOT (d)-[:PARENT]->()
RETURN d.code AS division, d.description AS description, count(r) AS classifications,
       sum(r.value) AS value
ORDER BY value DESC, division
LIMIT 20`,
		},
		{
			id: "Q026", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolWindows}, params: oneParam(""),
			cypher: `MATCH (c:Contract)
WHERE c.signingDate >= $from AND c.signingDate <= $to
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded
ORDER BY awarded DESC, contract
LIMIT 20`,
		},
		{
			// ($low, $high) cycles through the catalogue's five [low, high)
			// euro bands with the feed item, as Q005 alternates its pool: the
			// draw stays a function of the item.
			id: "Q027", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolYears},
			params: func(d *draw) (map[string]expr.Value, error) {
				bands := [...][2]float64{{0, 5000}, {5000, 75000}, {75000, 150000}, {150000, 1e6}, {1e6, 1e12}}
				b := bands[d.Item%int64(len(bands))]
				return map[string]expr.Value{"year": d.Value(0), "low": expr.FloatValue(b[0]), "high": expr.FloatValue(b[1])}, nil
			},
			cypher: `MATCH (c:Contract)
WHERE c.price >= $low AND c.price < $high AND c.year = $year
RETURN count(c) AS contracts, sum(c.price) AS awarded`,
		},
		{
			id: "Q028", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)
WHERE c.signingDate IS NOT NULL
RETURN date.truncate('month', c.signingDate) AS month, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY month`,
		},
		{
			id: "Q029", section: 'B', kind: qRead, ordered: true,
			cypher: `MATCH (t:ContractType)<-[:OF_CONTRACT_TYPE]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
RETURN t.name AS type, pt.name AS procedureType, count(c) AS contracts,
       avg(c.executionDays) AS meanDays, percentileCont(c.executionDays, 0.5) AS medianDays
ORDER BY type, procedureType`,
		},
		{
			id: "Q030", section: 'B', kind: qRead, ordered: true,
			pools: []string{PoolCPVs}, params: oneParam("cpv"),
			cypher: `MATCH (root:CPV {code: $cpv})<-[:PARENT*0..7]-(:CPV)<-[r:CLASSIFIED_AS]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
RETURN s.key AS supplier, s.name AS name, count(DISTINCT c) AS contracts, sum(r.value) AS value
ORDER BY value DESC, supplier
LIMIT 20`,
		},
	}
}
