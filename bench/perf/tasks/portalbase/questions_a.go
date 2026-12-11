package portalbase

import "github.com/FlavioCFOliveira/GoGraph/cypher/expr"

// sectionA returns section A of the question catalogue: lookups and dossiers,
// Q001–Q008 (docs/benchmarks/portalbase-questions.md § 4), in catalogue order.
func sectionA() []question {
	return []question{
		{
			id: "Q001", section: 'A', kind: qRead, ordered: true,
			pools: []string{PoolContracts}, params: oneParam("contractId"),
			cypher: `MATCH (c:Contract {contractId: $contractId})
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded,
       c.signingDate AS signed, c.year AS year`,
		},
		{
			id: "Q002", section: 'A', kind: qRead, ordered: true,
			pools: []string{PoolContracts}, params: oneParam("contractId"),
			setCols: []string{"buyers", "suppliers", "bidders", "types", "cpvs", "places", "modifications"},
			cypher: `MATCH (c:Contract {contractId: $contractId})-[:IN_PROCEDURE]->(p:Procedure)
OPTIONAL MATCH (p)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
RETURN c.contractId AS contract, pt.name AS procedureType,
       [(c)-[:AWARDED_BY]->(b:Entity) | b.name] AS buyers,
       [(c)-[:AWARDED_TO]->(s:Entity) | s.name] AS suppliers,
       [(c)-[:HAD_BIDDER]->(x:Entity) | x.key] AS bidders,
       [(c)-[:OF_CONTRACT_TYPE]->(t:ContractType) | t.name] AS types,
       [(c)-[r:CLASSIFIED_AS]->(v:CPV) | [v.code, r.value]] AS cpvs,
       [(c)-[:EXECUTED_IN]->(l) | coalesce(l.name, l.key)] AS places,
       [(c)-[:MODIFIED_BY]->(m:Modification) | [m.modificationKey, m.newPrice]] AS modifications`,
		},
		{
			id: "Q003", section: 'A', kind: qRead,
			pools: []string{PoolNIFs}, params: oneParam("nif"),
			cypher: `MATCH (e:Entity)
WHERE e.nif = $nif
RETURN e.key AS key, e.name AS name, size(e.names) AS nameVariants`,
		},
		{
			id: "Q004", section: 'A', kind: qRead, ordered: true,
			pools: []string{PoolNames}, params: oneParam("name"),
			cypher: `MATCH (e:Entity {name: $name})
RETURN e.key AS key, e.nif AS nif
ORDER BY key`,
		},
		{
			// $entity alternates between BUYERS (even items) and SUPPLIERS
			// (odd items), as the catalogue specifies.
			id: "Q005", section: 'A', kind: qRead, ordered: true,
			pools: []string{PoolBuyers, PoolSuppliers},
			params: func(d *draw) (map[string]expr.Value, error) {
				k := 0
				if d.Item%2 == 1 {
					k = 1
				}
				return map[string]expr.Value{"entity": d.Value(k)}, nil
			},
			cypher: `MATCH (e:Entity {key: $entity})
RETURN e.key AS key,
       size([(e)<-[:AWARDED_BY]-(c:Contract) | c]) AS asBuyer,
       size([(e)<-[:AWARDED_TO]-(c:Contract) | c]) AS asSupplier,
       size([(e)<-[:HAD_BIDDER]-(c:Contract) | c]) AS asBidder,
       size([(e)<-[:INVITED]-(c:Contract) | c]) AS asInvited,
       size([(e)<-[:SUBCONTRACTED_TO]-(m:Modification) | m]) AS asSubcontractor,
       size([(e)<-[:DESCRIBES]-(r:RegistryEntry) | r]) AS registryRows`,
		},
		{
			id: "Q006", section: 'A', kind: qRead, ordered: true,
			pools: []string{PoolSuppliers}, params: oneParam("entity"),
			cypher: `MATCH (e:Entity {key: $entity})
UNWIND e.names AS variant
RETURN variant
ORDER BY variant`,
		},
		{
			id: "Q007", section: 'A', kind: qRead, ordered: true,
			pools: []string{PoolAnnounced}, params: oneParam("announcementId"),
			setCols: []string{"contracts"},
			cypher: `MATCH (a:Announcement {announcementId: $announcementId})
OPTIONAL MATCH chain = (a)-[:PRECEDED_BY*1..10]->(prev:Announcement)
WITH a, max(length(chain)) AS earlierNotices
RETURN a.announcementId AS announcement, a.basePrice AS basePrice, earlierNotices,
       [(a)<-[:ANNOUNCED_IN]-(c:Contract) | [c.contractId, c.price]] AS contracts`,
		},
		{
			id: "Q008", section: 'A', kind: qRead, ordered: true,
			pools: []string{PoolModified}, params: oneParam("contractId"),
			cypher: `MATCH (c:Contract {contractId: $contractId})-[:MODIFIED_BY]->(m:Modification)
OPTIONAL MATCH (m)-[:HAS_MODIFICATION_GROUND]->(g:ModificationGround)
RETURN m.modificationKey AS modification, m.date AS date, m.newPrice AS newPrice,
       m.newExecutionDays AS newDays, g.text AS ground
ORDER BY modification`,
		},
	}
}
