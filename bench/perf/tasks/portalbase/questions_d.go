package portalbase

// sectionD returns section D of the question catalogue: market structure and
// competition, Q037–Q044 (docs/benchmarks/portalbase-questions.md § 7), in
// catalogue order. The scalar parameters of the catalogue ($limit, $minBids)
// are per-question constants written into the query text.
func sectionD() []question {
	return []question{
		{
			id: "Q037", section: 'D', kind: qRead, ordered: true,
			cypher: `MATCH (pt:ProcedureType)<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(:Contract)-[:HAS_LOT]->(l:Lot)
RETURN pt.name AS procedureType, count(l) AS lots, avg(l.bidCount) AS meanBids,
       percentileCont(l.bidCount, 0.5) AS medianBids
ORDER BY lots DESC, procedureType`,
		},
		{
			id: "Q038", section: 'D', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:HAD_BIDDER]->(x:Entity)
WITH c, count(x) AS bidders
RETURN bidders, count(c) AS contracts
ORDER BY bidders`,
		},
		{
			id: "Q039", section: 'D', kind: qRead, ordered: true,
			cypher: `MATCH (x:Entity)<-[:HAD_BIDDER]-(c:Contract)
WHERE x.key <> 'unidentified'
OPTIONAL MATCH (c)-[won:AWARDED_TO]->(x)
WITH x, count(DISTINCT c) AS bids, count(DISTINCT CASE WHEN won IS NOT NULL THEN c END) AS wins
WHERE bids >= 20
RETURN x.key AS supplier, bids, wins, toFloat(wins) / bids AS winRate
ORDER BY bids DESC, supplier
LIMIT 100`,
		},
		{
			id: "Q040", section: 'D', kind: qRead, ordered: true,
			cypher: `MATCH (f:FrameworkAgreement)<-[:UNDER_FRAMEWORK]-(c:Contract)
WITH f, collect(c) AS cs, sum(c.price) AS awarded
UNWIND cs AS c
MATCH (c)-[:AWARDED_BY]->(b:Entity)
MATCH (c)-[:AWARDED_TO]->(s:Entity)
RETURN f.number AS agreement, size(cs) AS contracts, awarded,
       count(DISTINCT b) AS buyers, count(DISTINCT s) AS suppliers
ORDER BY awarded DESC, agreement
LIMIT 50`,
		},
		{
			id: "Q041", section: 'D', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[r:AWARDED_TO]->(:Entity)
RETURN c.year AS year, count(r) AS awards,
       sum(CASE WHEN r.sme = true THEN 1 ELSE 0 END) AS smeAwards
ORDER BY year`,
		},
		{
			id: "Q042", section: 'D', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)
RETURN c.year AS year, count(c) AS contracts,
       sum(CASE WHEN c.green THEN 1 ELSE 0 END) AS green,
       sum(CASE WHEN c.centralised THEN 1 ELSE 0 END) AS centralised,
       sum(CASE WHEN c.jointPurchase THEN 1 ELSE 0 END) AS jointPurchase
ORDER BY year`,
		},
		{
			id: "Q043", section: 'D', kind: qRead, ordered: true,
			cypher: `MATCH (a:Announcement)<-[:ANNOUNCED_IN]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE c.signingDate IS NOT NULL
WITH pt, duration.inDays(a.publicationDate, c.signingDate).days AS lag
RETURN pt.name AS procedureType, count(*) AS contracts, avg(lag) AS meanDays,
       percentileCont(lag, 0.5) AS medianDays
ORDER BY contracts DESC, procedureType`,
		},
		{
			id: "Q044", section: 'D', kind: qRead, ordered: true,
			cypher: `MATCH (r:RegistryEntry)-[:DESCRIBES]->(e:Entity)
WITH r, e, size([(e)<-[:AWARDED_TO]-(c:Contract) | c]) AS recount
RETURN e.key AS entity, r.registryRow AS row, r.supplierContractCount AS published, recount,
       abs(r.supplierContractCount - recount) AS gap
ORDER BY gap DESC, entity, row
LIMIT 50`,
		},
	}
}
