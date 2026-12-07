// LDBC SNB Interactive IC7, "Recent likers"
// (ldbc_snb_interactive_v1_impls cypher/queries/interactive-complex-7.cypher,
// commit 11db98cc), over the ldbc-snb fixture (bench/perf/fixture).
// Adapted: the pattern predicate projected as isNew, not((liker)-[:KNOWS]-(person)),
// is written NOT EXISTS { (liker)-[:KNOWS]-(person) }, the same predicate:
// GoGraph does not accept a relationship pattern as a projection value.
MATCH (person:Person {id: $personId})<-[:HAS_CREATOR]-(message:Message)<-[like:LIKES]-(liker:Person)
    WITH liker, message, like.creationDate AS likeTime, person
    ORDER BY likeTime DESC, toInteger(message.id) ASC
    WITH liker, head(collect({msg: message, likeTime: likeTime})) AS latestLike, person
RETURN
    liker.id AS personId,
    liker.firstName AS personFirstName,
    liker.lastName AS personLastName,
    latestLike.likeTime AS likeCreationDate,
    latestLike.msg.id AS commentOrPostId,
    coalesce(latestLike.msg.content, latestLike.msg.imageFile) AS commentOrPostContent,
    toInteger(floor(toFloat(latestLike.likeTime - latestLike.msg.creationDate)/1000.0)/60.0) AS minutesLatency,
    NOT EXISTS { (liker)-[:KNOWS]-(person) } AS isNew
ORDER BY
    likeCreationDate DESC,
    toInteger(personId) ASC
LIMIT 20
