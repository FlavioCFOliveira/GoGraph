// LDBC SNB Interactive IC8, "Recent replies"
// (ldbc_snb_interactive_v1_impls cypher/queries/interactive-complex-8.cypher,
// commit 11db98cc), over the ldbc-snb fixture (bench/perf/fixture).
// Verbatim: no adaptation.
MATCH (start:Person {id: $personId})<-[:HAS_CREATOR]-(:Message)<-[:REPLY_OF]-(comment:Comment)-[:HAS_CREATOR]->(person:Person)
RETURN
    person.id AS personId,
    person.firstName AS personFirstName,
    person.lastName AS personLastName,
    comment.creationDate AS commentCreationDate,
    comment.id AS commentId,
    comment.content AS commentContent
ORDER BY
    commentCreationDate DESC,
    commentId ASC
LIMIT 20
