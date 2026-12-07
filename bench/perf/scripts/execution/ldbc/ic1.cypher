// LDBC SNB Interactive IC1, "Transitive friends with certain name"
// (ldbc_snb_interactive_v1_impls cypher/queries/interactive-complex-1.cypher,
// commit 11db98cc). Adapted to the bench LDBC fixture: persons are found by
// name (the fixture has no id), the friend attribute is age (the fixture has no
// firstName), and the university and company-country hops are dropped (the
// fixture has neither University nor Country).
MATCH (p:Person {name: $person}), (friend:Person {age: $age})
WHERE NOT p = friend
WITH p, friend
MATCH path = shortestPath((p)-[:KNOWS*1..3]-(friend))
WITH min(length(path)) AS distance, friend
ORDER BY distance ASC, friend.name ASC
LIMIT 20
MATCH (friend)-[:IS_LOCATED_IN]->(friendCity:City)
OPTIONAL MATCH (friend)-[workAt:WORK_AT]->(company:Company)
WITH friend, collect(
    CASE company.name
        WHEN null THEN null
        ELSE [company.name, workAt.workFrom]
    END) AS companies, friendCity, distance
RETURN
    friend.name AS friendName,
    distance AS distanceFromPerson,
    friend.age AS friendAge,
    friendCity.name AS friendCityName,
    companies AS friendCompanies
ORDER BY distanceFromPerson ASC, friendName ASC
LIMIT 20
