package portalbase

// sectionC returns section C of the question catalogue: geography, Q031–Q036
// (docs/benchmarks/portalbase-questions.md § 6), in catalogue order. The
// scalar parameters of the catalogue ($limit, $minContracts) are per-question
// constants written into the query text.
func sectionC() []question {
	return []question{
		{
			id: "Q031", section: 'C', kind: qRead, ordered: true,
			pools: []string{PoolDistricts}, params: oneParam("district"),
			cypher: `MATCH (d:District {key: $district})<-[:PART_OF*0..1]-(l)<-[:EXECUTED_IN]-(c:Contract)
WITH DISTINCT c
RETURN count(c) AS contracts, sum(c.price) AS awarded`,
		},
		{
			id: "Q032", section: 'C', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:EXECUTED_IN]->(l)
OPTIONAL MATCH (l)-[:PART_OF]->(up:District)
WITH c, l, CASE WHEN l:District THEN l WHEN l:Municipality THEN up END AS d
WHERE d IS NOT NULL
WITH d, collect(DISTINCT c) AS cs, count(DISTINCT CASE WHEN l:Municipality THEN l END) AS municipalities
RETURN d.key AS district, size(cs) AS contracts,
       reduce(total = 0.0, x IN cs | total + x.price) AS awarded, municipalities
ORDER BY awarded DESC, district`,
		},
		{
			id: "Q033", section: 'C', kind: qRead, ordered: true,
			cypher: `MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract)-[:EXECUTED_IN]->(l)
WHERE s.key <> 'unidentified'
OPTIONAL MATCH (l)-[:PART_OF]->(up:District)
WITH s, CASE WHEN l:District THEN l WHEN l:Municipality THEN up END AS d
WHERE d IS NOT NULL
RETURN s.key AS supplier, s.name AS name, count(DISTINCT d) AS districts
ORDER BY districts DESC, supplier
LIMIT 50`,
		},
		{
			id: "Q034", section: 'C', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:IN_NUTS]->(:NutsRegion)-[:PARENT*0..3]->(r:NutsRegion)
WHERE r.level = 2
WITH DISTINCT r, c
RETURN r.code AS nuts2, r.names AS names, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY awarded DESC, nuts2`,
		},
		{
			id: "Q035", section: 'C', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)-[:LOCATED_IN]->(home:NutsRegion)
WHERE home.level = 3
MATCH (b)<-[:AWARDED_BY]-(c:Contract)-[:IN_NUTS]->(n:NutsRegion)
WITH b, c, collect(DISTINCT home.code) AS homes, collect(DISTINCT n.code) AS places
WITH b, count(c) AS contracts,
     sum(CASE WHEN none(p IN places WHERE any(h IN homes WHERE p STARTS WITH h)) THEN 1 ELSE 0 END) AS outside
WHERE contracts >= 20
RETURN b.key AS buyer, contracts, outside, toFloat(outside) / contracts AS outsideShare
ORDER BY outsideShare DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q036", section: 'C', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_NUTS]->(n:NutsRegion)
WHERE n.level = 3
MATCH (c)-[:AWARDED_TO]->(s:Entity)
OPTIONAL MATCH (s)-[local:LOCATED_IN]->(n)
WITH b, c, count(local) > 0 AS isLocal
WITH b, count(c) AS contracts, sum(CASE WHEN isLocal THEN 1 ELSE 0 END) AS localContracts
WHERE contracts >= 20
RETURN b.key AS buyer, contracts, toFloat(localContracts) / contracts AS localShare
ORDER BY localShare DESC, buyer
LIMIT 50`,
		},
	}
}
