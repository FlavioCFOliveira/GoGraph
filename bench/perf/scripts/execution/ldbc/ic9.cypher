// LDBC SNB Interactive IC9, "Recent messages by friends or friends of friends"
// (ldbc_snb_interactive_v1_impls cypher/queries/interactive-complex-9.cypher,
// commit 11db98cc), over the ldbc-snb fixture (bench/perf/fixture).
// Verbatim: no adaptation.
MATCH (root:Person {id: $personId })-[:KNOWS*1..2]-(friend:Person)
WHERE NOT friend = root
WITH collect(distinct friend) as friends
UNWIND friends as friend
    MATCH (friend)<-[:HAS_CREATOR]-(message:Message)
    WHERE message.creationDate < $maxDate
RETURN
    friend.id AS personId,
    friend.firstName AS personFirstName,
    friend.lastName AS personLastName,
    message.id AS commentOrPostId,
    coalesce(message.content,message.imageFile) AS commentOrPostContent,
    message.creationDate AS commentOrPostCreationDate
ORDER BY
    commentOrPostCreationDate DESC,
    message.id ASC
LIMIT 20
