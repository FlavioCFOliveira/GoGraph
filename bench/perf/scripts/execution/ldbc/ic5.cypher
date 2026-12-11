// LDBC SNB Interactive IC5, "New groups"
// (ldbc_snb_interactive_v1_impls cypher/queries/interactive-complex-5.cypher,
// commit 11db98cc), over the ldbc-snb fixture (bench/perf/fixture).
// Verbatim: no adaptation.
MATCH (person:Person { id: $personId })-[:KNOWS*1..2]-(friend)
WHERE
    NOT person=friend
WITH DISTINCT friend
MATCH (friend)<-[membership:HAS_MEMBER]-(forum)
WHERE
    membership.joinDate > $minDate
WITH
    forum,
    collect(friend) AS friends
OPTIONAL MATCH (friend)<-[:HAS_CREATOR]-(post)<-[:CONTAINER_OF]-(forum)
WHERE
    friend IN friends
WITH
    forum,
    count(post) AS postCount
RETURN
    forum.title AS forumName,
    postCount
ORDER BY
    postCount DESC,
    forum.id ASC
LIMIT 20
