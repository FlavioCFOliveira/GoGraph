package portalbase

// sectionE returns section E of the question catalogue: fraud, collusion and
// irregularity signals, Q045–Q084 (docs/benchmarks/portalbase-questions.md
// § 8), in catalogue order.
//
// Scalar parameters (thresholds, tolerances, limits) are per-question
// constants written into the query text with the catalogue's defaults:
// $goodsCeiling = 75000, $worksCeiling = 150000 and $simplifiedCeiling = 5000
// (§ 1.2), and the defaults each question lists. Only pool-drawn values
// (Q066's $buyer) are query parameters.
//
// Deviation from the catalogue text: Q060 ends its ORDER BY with buyer and
// supplier, because a contract with two authorities or two suppliers gives
// rows with equal (value, first, second), so the catalogue's order is not
// total.
func sectionE() []question {
	return []question{
		// ---- 8.1 Competition and procedure ----
		{
			id: "Q045", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (pt:ProcedureType)<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE NOT toLower(pt.name) STARTS WITH 'ajuste direto'
WITH b, c, size([(c)-[:HAD_BIDDER]->(x) | x]) AS bidders
WHERE bidders > 0
WITH b, count(c) AS competitive, sum(CASE WHEN bidders = 1 THEN 1 ELSE 0 END) AS singleBid
WHERE competitive >= 20
RETURN b.key AS buyer, competitive, singleBid, toFloat(singleBid) / competitive AS singleBidShare
ORDER BY singleBidShare DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q046", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WITH b, count(c) AS contracts, sum(c.price) AS total,
     sum(CASE WHEN toLower(pt.name) STARTS WITH 'ajuste direto' THEN c.price ELSE 0 END) AS direct
WHERE contracts >= 20 AND total > 0
RETURN b.key AS buyer, contracts, total, direct, direct / total AS directShare
ORDER BY directShare DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q047", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (y:Contract)
WITH count(DISTINCT y.year) AS years
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity),
      (c)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto' AND s.key <> 'unidentified'
WITH years, b, s, collect(DISTINCT c.year) AS awardYears, count(c) AS directAwards, sum(c.price) AS value
WHERE size(awardYears) = years
RETURN b.key AS buyer, s.key AS supplier, directAwards, value
ORDER BY directAwards DESC, buyer, supplier
LIMIT 100`,
		},
		{
			id: "Q048", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (:ProcedureType {name: 'Ajuste Direto Regime Geral'})<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(c:Contract)
MATCH (c)-[:OF_CONTRACT_TYPE]->(t:ContractType)
WITH c, collect(t.name) AS types
WITH c, CASE WHEN 'Empreitadas de obras públicas' IN types THEN 150000 ELSE 75000 END AS ceiling
WHERE c.price >= ceiling AND coalesce(c.materialCriteria, false) = false
MATCH (c)-[:AWARDED_BY]->(b:Entity)
RETURN b.key AS buyer, count(c) AS contracts, sum(c.price - ceiling) AS excess
ORDER BY excess DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q049", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (a:Announcement)<-[:ANNOUNCED_IN]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE a.proposalDays IS NOT NULL AND a.proposalDays <= 9
WITH b, c, size([(c)-[:HAD_BIDDER]->(x) | x]) AS bidders
RETURN b.key AS buyer, count(c) AS shortTenders,
       sum(CASE WHEN bidders = 1 THEN 1 ELSE 0 END) AS singleBid
ORDER BY singleBid DESC, shortTenders DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q050", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE (c)-[:HAD_BIDDER]->() AND NOT (c)-[:HAD_BIDDER]->(s)
RETURN c.contractId AS contract, s.key AS winner, c.price AS awarded
ORDER BY awarded DESC, contract, winner
LIMIT 200`,
		},
		{
			id: "Q051", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE (c)-[:INVITED]->() AND NOT (c)-[:INVITED]->(s)
RETURN c.contractId AS contract, s.key AS winner, c.price AS awarded
ORDER BY awarded DESC, contract, winner
LIMIT 200`,
		},
		{
			// invited is sorted by key: collect keeps the ORDER BY order in
			// GoGraph (rmp #3300, § 12.1 finding).
			id: "Q052", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:INVITED]->(i:Entity)
WITH b, c, i
ORDER BY i.key
WITH b, c, collect(i.key) AS invited
WHERE size(invited) >= 2
WITH b, invited, count(c) AS procedures
WHERE procedures >= 5
RETURN b.key AS buyer, invited, procedures
ORDER BY procedures DESC, buyer
LIMIT 100`,
		},
		{
			id: "Q053", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:CLASSIFIED_AS]->(:CPV)-[:PARENT*0..7]->(d:CPV)
WHERE NOT (d)-[:PARENT]->()
MATCH (c)-[:AWARDED_TO]->(s:Entity)
WITH b, d, count(DISTINCT c) AS contracts, collect(DISTINCT s.key) AS suppliers
WHERE contracts >= 10 AND size(suppliers) = 1
RETURN b.key AS buyer, d.code AS division, contracts, suppliers[0] AS supplier
ORDER BY contracts DESC, buyer, division
LIMIT 100`,
		},
		{
			id: "Q054", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.basePrice > 0 AND c.price > c.basePrice
WITH b, s, count(c) AS above, sum(c.price - c.basePrice) AS excess
WHERE above >= 3
RETURN b.key AS buyer, s.key AS supplier, above, excess
ORDER BY excess DESC, buyer, supplier
LIMIT 100`,
		},

		// ---- 8.2 Contract splitting and thresholds ----
		{
			id: "Q055", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c1:Contract)-[:AWARDED_TO]->(s:Entity),
      (c1)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(t1:ProcedureType)
WHERE toLower(t1.name) STARTS WITH 'ajuste direto'
  AND c1.signingDate IS NOT NULL AND c1.price > 0 AND c1.price < 75000
MATCH (b)<-[:AWARDED_BY]-(c2:Contract)-[:AWARDED_TO]->(s),
      (c2)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(t2:ProcedureType)
WHERE toLower(t2.name) STARTS WITH 'ajuste direto'
  AND c2.price > 0 AND c2.price < 75000
  AND (c2.signingDate > c1.signingDate
       OR (c2.signingDate = c1.signingDate AND c2.contractId > c1.contractId))
  AND c2.signingDate <= c1.signingDate + duration({days: 30})
WITH b, s, c1, count(c2) AS followers, c1.price + sum(c2.price) AS burstValue
WHERE followers + 1 >= 2 AND burstValue >= 75000
RETURN b.key AS buyer, s.key AS supplier, count(c1) AS bursts, max(burstValue) AS largestBurst
ORDER BY bursts DESC, largestBurst DESC, buyer, supplier
LIMIT 100`,
		},
		{
			id: "Q056", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (p:Procedure)<-[:IN_PROCEDURE]-(c:Contract)
WITH p, count(c) AS contracts, max(c.price) AS largest, sum(c.price) AS total
WHERE contracts >= 2 AND largest < 75000 AND total >= 75000
RETURN p.procedureId AS procedure, contracts, total
ORDER BY total DESC, procedure
LIMIT 100`,
		},
		{
			id: "Q057", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto'
  AND c.price >= 0.8 * 75000 AND c.price < 75000
WITH b, sum(CASE WHEN c.price >= 0.9 * 75000 THEN 1 ELSE 0 END) AS justBelow,
     sum(CASE WHEN c.price < 0.9 * 75000 THEN 1 ELSE 0 END) AS bandBelow
WHERE justBelow + bandBelow >= 20
RETURN b.key AS buyer, justBelow, bandBelow, toFloat(justBelow) / (bandBelow + 1) AS bunchingRatio
ORDER BY bunchingRatio DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q058", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.price >= 0.9 * 5000 AND c.price <= 5000
WITH b, s, count(c) AS repeats, sum(c.price) AS value
WHERE repeats >= 3
RETURN b.key AS buyer, s.key AS supplier, repeats, value
ORDER BY repeats DESC, buyer, supplier
LIMIT 100`,
		},
		{
			id: "Q059", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto'
  AND c.price < 75000 AND c.signingDate IS NOT NULL
MATCH (c)-[:CLASSIFIED_AS {position: 0}]->(:CPV)-[:PARENT*0..7]->(d:CPV)
WHERE NOT (d)-[:PARENT]->()
WITH DISTINCT b, d, c
WITH b, d, date.truncate('month', c.signingDate) AS month, collect(c) AS cs, sum(c.price) AS value
WHERE size(cs) >= 3 AND value >= 75000
UNWIND cs AS c
MATCH (c)-[:AWARDED_TO]->(s:Entity)
WITH b, d, month, size(cs) AS contracts, value, count(DISTINCT s) AS suppliers
WHERE suppliers >= 2
RETURN b.key AS buyer, d.code AS division, month, contracts, suppliers, value
ORDER BY value DESC, buyer, division, month
LIMIT 100`,
		},
		{
			// buyer, supplier end the ORDER BY: (value, first, second) is not
			// unique when a contract has two authorities or two suppliers.
			id: "Q060", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c1:Contract)-[:AWARDED_TO]->(s:Entity)
MATCH (b)<-[:AWARDED_BY]-(c2:Contract)-[:AWARDED_TO]->(s)
WHERE c1.contractId < c2.contractId
  AND c1.price = c2.price AND c1.object = c2.object
  AND abs(duration.inDays(c1.publicationDate, c2.publicationDate).days) <= 90
RETURN b.key AS buyer, s.key AS supplier, c1.contractId AS first, c2.contractId AS second, c1.price AS value
ORDER BY value DESC, first, second, buyer, supplier
LIMIT 200`,
		},

		// ---- 8.3 Timing ----
		{
			id: "Q061", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto' AND c.signingDate IS NOT NULL
WITH b, count(c) AS contracts, sum(c.price) AS total,
     sum(CASE WHEN c.signingDate.month = 12 THEN c.price ELSE 0 END) AS december
WHERE contracts >= 20 AND total > 0
RETURN b.key AS buyer, contracts, total, december / total AS decemberShare
ORDER BY decemberShare DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q062", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate < c.awardDecisionDate OR c.closeDate < c.signingDate
RETURN b.key AS buyer, count(c) AS inverted,
       sum(CASE WHEN c.signingDate < c.awardDecisionDate THEN 1 ELSE 0 END) AS signedBeforeDecision
ORDER BY inverted DESC, buyer`,
		},
		{
			id: "Q063", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate IS NOT NULL
WITH b, c, duration.inDays(c.signingDate, c.publicationDate).days AS delay
WITH b, count(c) AS contracts, sum(CASE WHEN delay > 30 THEN 1 ELSE 0 END) AS late,
     percentileCont(delay, 0.9) AS p90Delay
WHERE contracts >= 20
RETURN b.key AS buyer, contracts, late, toFloat(late) / contracts AS lateShare, p90Delay
ORDER BY lateShare DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q064", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate IS NOT NULL
WITH b, count(c) AS contracts, sum(CASE WHEN c.signingDate.dayOfWeek >= 6 THEN 1 ELSE 0 END) AS weekend
WHERE contracts >= 20
RETURN b.key AS buyer, contracts, weekend, toFloat(weekend) / contracts AS weekendShare
ORDER BY weekendShare DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q065", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (a:Announcement)<-[:ANNOUNCED_IN]-(c:Contract)
WHERE c.price >= 100000 AND a.proposalDeadline IS NOT NULL AND c.awardDecisionDate IS NOT NULL
WITH a, c, duration.inDays(a.proposalDeadline, c.awardDecisionDate).days AS decisionDays
WHERE decisionDays >= 0 AND decisionDays <= 2
RETURN c.contractId AS contract, a.announcementId AS announcement, decisionDays, c.price AS awarded
ORDER BY awarded DESC, contract
LIMIT 100`,
		},

		// ---- 8.4 Collusion among bidders ----
		{
			id: "Q066", section: 'E', kind: qRead, ordered: true,
			pools: []string{PoolBuyers}, params: oneParam("buyer"),
			cypher: `MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)-[:HAD_BIDDER]->(s1:Entity),
      (c)-[:HAD_BIDDER]->(s2:Entity)
WHERE s1.key < s2.key
WITH s1, s2, collect(DISTINCT c) AS shared
WHERE size(shared) >= 3
WITH s1, s2, shared,
     size([x IN shared WHERE (x)-[:AWARDED_TO]->(s1)]) AS wins1,
     size([x IN shared WHERE (x)-[:AWARDED_TO]->(s2)]) AS wins2
WHERE wins1 > 0 AND wins2 > 0
RETURN s1.key AS supplier1, s2.key AS supplier2, size(shared) AS sharedTenders, wins1, wins2
ORDER BY sharedTenders DESC, supplier1, supplier2
LIMIT 50`,
		},
		{
			id: "Q067", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:HAD_BIDDER]->(x:Entity)
WITH c, collect(DISTINCT x) AS bs
WHERE size(bs) >= 2 AND size(bs) <= 10
UNWIND bs AS s1
UNWIND bs AS s2
WITH c, s1, s2
WHERE s1.key < s2.key AND s1.key <> 'unidentified' AND s2.key <> 'unidentified'
OPTIONAL MATCH (c)-[w1:AWARDED_TO]->(s1)
OPTIONAL MATCH (c)-[w2:AWARDED_TO]->(s2)
WITH s1, s2, count(DISTINCT c) AS shared,
     count(DISTINCT CASE WHEN w1 IS NOT NULL THEN c END) AS wins1,
     count(DISTINCT CASE WHEN w2 IS NOT NULL THEN c END) AS wins2
WHERE shared >= 5 AND wins1 > 0 AND wins2 > 0
RETURN s1.key AS supplier1, s2.key AS supplier2, shared, wins1, wins2
ORDER BY shared DESC, supplier1, supplier2
LIMIT 100`,
		},
		{
			// mainWinner relies on collect keeping the ORDER BY order (rmp
			// #3300, § 12.1 finding).
			id: "Q068", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (l:Entity)<-[:HAD_BIDDER]-(c:Contract)
WHERE l.key <> 'unidentified'
OPTIONAL MATCH (c)-[won:AWARDED_TO]->(l)
WITH l, count(DISTINCT c) AS bids, count(DISTINCT CASE WHEN won IS NOT NULL THEN c END) AS wins
WHERE bids >= 10 AND toFloat(wins) / bids <= 0.05
MATCH (l)<-[:HAD_BIDDER]-(c:Contract)-[:AWARDED_TO]->(w:Entity)
WHERE w <> l
WITH l, bids, wins, w, count(c) AS lostTo
ORDER BY l.key, lostTo DESC, w.key
WITH l, bids, wins, collect([w.key, lostTo])[0] AS mainWinner
RETURN l.key AS bidder, bids, wins, mainWinner
ORDER BY bids DESC, bidder
LIMIT 100`,
		},
		{
			id: "Q069", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (k:Contract)-[:AWARDED_TO]->(a:Entity), (k)-[:AWARDED_TO]->(b:Entity)
WHERE a.key < b.key AND a.key <> 'unidentified' AND b.key <> 'unidentified'
WITH DISTINCT a, b
MATCH (a)<-[:HAD_BIDDER]-(c:Contract)-[:HAD_BIDDER]->(b)
WHERE NOT ((c)-[:AWARDED_TO]->(a) AND (c)-[:AWARDED_TO]->(b))
RETURN a.key AS partner1, b.key AS partner2, count(DISTINCT c) AS competedTenders
ORDER BY competedTenders DESC, partner1, partner2
LIMIT 100`,
		},
		{
			id: "Q070", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:MODIFIED_BY]->(:Modification)-[:SUBCONTRACTED_TO]->(s:Entity),
      (c)-[:HAD_BIDDER]->(s)
WHERE NOT (c)-[:AWARDED_TO]->(s)
MATCH (c)-[:AWARDED_TO]->(w:Entity)
RETURN DISTINCT c.contractId AS contract, w.key AS winner, s.key AS subcontractor
ORDER BY contract, winner, subcontractor`,
		},
		{
			// bidders is sorted by key: collect keeps the ORDER BY order (rmp
			// #3300, § 12.1 finding).
			id: "Q071", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:HAD_BIDDER]->(x:Entity)
WITH c, x
ORDER BY x.key
WITH c, collect(DISTINCT x.key) AS bidders
WHERE size(bidders) >= 2 AND size(bidders) <= 10
MATCH (c)-[:AWARDED_BY]->(b:Entity)
WITH bidders, count(DISTINCT b) AS buyers, count(DISTINCT c) AS tenders
WHERE buyers >= 3
RETURN bidders, buyers, tenders
ORDER BY buyers DESC, tenders DESC, bidders
LIMIT 100`,
		},
		{
			id: "Q072", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (s:Entity)<-[:AWARDED_TO]-(:Contract)-[:CLASSIFIED_AS]->(:CPV)-[:PARENT*0..7]->(d:CPV)
WHERE NOT (d)-[:PARENT]->() AND s.key <> 'unidentified'
RETURN s.key AS supplier, count(DISTINCT d) AS divisions
ORDER BY divisions DESC, supplier
LIMIT 100`,
		},
		{
			id: "Q073", section: 'E', kind: qRead, ordered: true,
			setCols: []string{"nifs"},
			cypher: `MATCH (e:Entity)
WHERE e.nif IS NOT NULL
UNWIND e.names AS variant
WITH toLower(trim(variant)) AS name, collect(DISTINCT e.nif) AS nifs
WHERE size(nifs) >= 2
RETURN name, nifs, size(nifs) AS holders
ORDER BY holders DESC, name
LIMIT 200`,
		},

		// ---- 8.5 Capture, dependence and circular flows ----
		{
			// top relies on collect keeping the ORDER BY order (rmp #3300,
			// § 12.1 finding).
			id: "Q074", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE s.key <> 'unidentified'
WITH s, b, count(c) AS contracts, sum(c.price) AS value
ORDER BY s.key, value DESC, b.key
WITH s, sum(contracts) AS contracts, sum(value) AS total, collect([b.key, value])[0] AS top
WHERE contracts >= 10 AND total > 0 AND top[1] / total >= 0.9
RETURN s.key AS supplier, contracts, total, top[0] AS buyer, top[1] / total AS share
ORDER BY total DESC, supplier
LIMIT 100`,
		},
		{
			id: "Q075", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WITH b, s, sum(c.price) AS v
WHERE v > 0
WITH b, collect(v) AS vs, sum(v) AS total, count(s) AS suppliers
WHERE suppliers >= 5
RETURN b.key AS buyer, suppliers, total,
       reduce(h = 0.0, x IN vs | h + (x / total) * (x / total)) AS hhi
ORDER BY hhi DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q076", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract)
WHERE s.key <> 'unidentified' AND c.signingDate IS NOT NULL
WITH s, min(c.signingDate) AS firstSeen
WHERE firstSeen >= date('2012-07-01')
MATCH (s)<-[:AWARDED_TO]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate < firstSeen + duration({months: 12})
WITH s, firstSeen, b, sum(c.price) AS captured
MATCH (b)<-[:AWARDED_BY]-(other:Contract)
WHERE other.signingDate >= firstSeen AND other.signingDate < firstSeen + duration({months: 12})
WITH s, firstSeen, b, captured, sum(other.price) AS buyerTotal
WHERE buyerTotal > 0 AND captured / buyerTotal >= 0.3
RETURN s.key AS supplier, firstSeen, b.key AS buyer, captured, captured / buyerTotal AS share
ORDER BY captured DESC, supplier, buyer
LIMIT 100`,
		},
		{
			id: "Q077", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (e:Entity)<-[:AWARDED_TO]-(c:Contract)
WHERE (e)<-[:AWARDED_BY]-(:Contract)
WITH e, count(c) AS asSupplier, sum(c.price) AS won
MATCH (e)<-[:AWARDED_BY]-(c:Contract)
RETURN e.key AS entity, asSupplier, won, count(c) AS asBuyer, sum(c.price) AS awarded
ORDER BY won DESC, entity
LIMIT 200`,
		},
		{
			id: "Q078", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (a:Entity)<-[:AWARDED_BY]-(c1:Contract)-[:AWARDED_TO]->(b:Entity),
      (b)<-[:AWARDED_BY]-(c2:Contract)-[:AWARDED_TO]->(a)
WHERE a.key < b.key
WITH a, b, collect(DISTINCT c1) AS aToB, collect(DISTINCT c2) AS bToA
RETURN a.key AS entity1, b.key AS entity2, size(aToB) AS contracts1to2, size(bToA) AS contracts2to1,
       reduce(v = 0.0, x IN aToB | v + x.price) AS value1to2,
       reduce(v = 0.0, x IN bToA | v + x.price) AS value2to1
ORDER BY contracts1to2 + contracts2to1 DESC, entity1, entity2
LIMIT 100`,
		},
		{
			id: "Q079", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (a:Entity)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(b:Entity),
      (b)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(c:Entity),
      (c)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(a)
WHERE a.key < b.key AND a.key < c.key AND b <> c
  AND NOT a.key = 'unidentified' AND NOT b.key = 'unidentified' AND NOT c.key = 'unidentified'
RETURN a.key AS entity1, b.key AS entity2, c.key AS entity3, count(*) AS contractTriples
ORDER BY contractTriples DESC, entity1, entity2, entity3
LIMIT 100`,
		},

		// ---- 8.6 Execution: modifications and payments ----
		{
			// finalPrice relies on collect keeping the ORDER BY order (rmp
			// #3300, § 12.1 finding).
			id: "Q080", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)-[:MODIFIED_BY]->(m:Modification)
WHERE c.price > 0
WITH c, m
ORDER BY c.contractId, m.modificationKey
WITH c, last(collect(m.newPrice)) AS finalPrice, count(m) AS modifications
WHERE finalPrice >= (1 + 0.5) * c.price
MATCH (c)-[:AWARDED_BY]->(b:Entity)
RETURN c.contractId AS contract, b.key AS buyer, c.price AS awarded, finalPrice,
       finalPrice / c.price - 1 AS increase, modifications
ORDER BY increase DESC, contract, buyer
LIMIT 100`,
		},
		{
			id: "Q081", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:MODIFIED_BY]->(m:Modification)
WITH b, c, count(m) AS modifications
WHERE modifications >= 3
RETURN b.key AS buyer, count(c) AS contracts, max(modifications) AS mostModifications
ORDER BY contracts DESC, buyer
LIMIT 50`,
		},
		{
			id: "Q082", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.closeDate IS NOT NULL AND c.price > 0 AND c.effectivePrice > (1 + 0.2) * c.price
WITH b, s, count(c) AS overruns, sum(c.effectivePrice - c.price) AS extra
WHERE overruns >= 3
RETURN b.key AS buyer, s.key AS supplier, overruns, extra
ORDER BY extra DESC, buyer, supplier
LIMIT 100`,
		},
		{
			id: "Q083", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (c:Contract)
WHERE c.closeDate IS NOT NULL AND c.price > 0
  AND c.effectivePrice > (1 + 0.2) * c.price
  AND NOT (c)-[:MODIFIED_BY]->()
MATCH (c)-[:AWARDED_BY]->(b:Entity)
RETURN c.contractId AS contract, b.key AS buyer, c.price AS awarded, c.effectivePrice AS paid
ORDER BY paid - awarded DESC, contract, buyer
LIMIT 200`,
		},
		{
			id: "Q084", section: 'E', kind: qRead, ordered: true,
			cypher: `MATCH (:Contract)-[r:CLASSIFIED_AS]->(v:CPV)
WITH v, percentileCont(r.value, 0.5) AS median, percentileCont(r.value, 0.99) AS p99, count(r) AS n
WHERE n >= 30 AND median > 0
MATCH (c:Contract)-[r:CLASSIFIED_AS]->(v)
WHERE r.value > p99 AND r.value > 10 * median
RETURN v.code AS cpv, c.contractId AS contract, r.value AS value, median, r.value / median AS ratio
ORDER BY ratio DESC, cpv, contract
LIMIT 100`,
		},
	}
}
