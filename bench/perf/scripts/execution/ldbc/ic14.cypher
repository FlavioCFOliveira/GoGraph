// LDBC SNB Interactive IC14, "Trusted connection paths"
// (ldbc_snb_interactive_v1_impls cypher/queries/interactive-complex-14.cypher,
// commit 11db98cc), over the ldbc-snb fixture (bench/perf/fixture). Adapted
// (the form written for the ldbc fixture, kept unchanged): persons are found by
// name instead of id, and the path weight (Comment/Post reply interactions) is
// dropped. The query enumerates every shortest KNOWS path and projects its
// persons.
MATCH path = allShortestPaths((person1:Person {name: $person})-[:KNOWS*0..]-(person2:Person {name: $person2}))
WITH collect(path) AS paths
UNWIND paths AS path
RETURN [n IN nodes(path) | n.name] AS personIdsInPath, length(path) AS pathLength
ORDER BY personIdsInPath ASC
