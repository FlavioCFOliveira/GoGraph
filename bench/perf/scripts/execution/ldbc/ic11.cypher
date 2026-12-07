// LDBC SNB Interactive IC11, "Job referral"
// (ldbc_snb_interactive_v1_impls cypher/queries/interactive-complex-11.cypher,
// commit 11db98cc). Adapted to the bench LDBC fixture: the person is found by
// name (the fixture has no id) and the company-country filter is dropped (the
// fixture's companies have no location).
MATCH (person:Person {name: $person})-[:KNOWS*1..2]-(friend:Person)
WHERE NOT person = friend
WITH DISTINCT friend
MATCH (friend)-[workAt:WORK_AT]->(company:Company)
WHERE workAt.workFrom < $year
RETURN
    friend.name AS personName,
    company.name AS organizationName,
    workAt.workFrom AS organizationWorkFromYear
ORDER BY organizationWorkFromYear ASC, personName ASC, organizationName DESC
LIMIT 10
