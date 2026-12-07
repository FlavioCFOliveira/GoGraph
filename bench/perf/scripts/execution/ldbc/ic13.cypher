// LDBC SNB Interactive IC13, "Single shortest path"
// (ldbc_snb_interactive_v1_impls cypher/queries/interactive-complex-13.cypher,
// commit 11db98cc). Adapted to the bench LDBC fixture: persons are found by
// name (the fixture has no id).
MATCH
    (person1:Person {name: $person}),
    (person2:Person {name: $person2}),
    path = shortestPath((person1)-[:KNOWS*]-(person2))
RETURN
    CASE path IS NULL
        WHEN true THEN -1
        ELSE length(path)
    END AS shortestPathLength
