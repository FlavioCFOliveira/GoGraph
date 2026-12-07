// LDBC SNB Interactive IC10, "Friend recommendation"
// (ldbc_snb_interactive_v1_impls cypher/queries/interactive-complex-10.cypher,
// commit 11db98cc), over the ldbc-snb fixture (bench/perf/fixture).
// Adapted, with the same semantics:
//   * datetime({epochMillis: friend.birthday}) is written
//     datetime('1970-01-01T00:00:00Z') + duration({milliseconds: friend.birthday}):
//     GoGraph's datetime() ignores the epochMillis key (it returns the epoch);
//   * the pattern predicate in the list comprehension,
//     (p)-[:HAS_TAG]->()<-[:HAS_INTEREST]-(person), is written as
//     EXISTS { (p)-[:HAS_TAG]->()<-[:HAS_INTEREST]-(person) }: GoGraph does not
//     accept a relationship pattern as a value there.
MATCH (person:Person {id: $personId})-[:KNOWS*2..2]-(friend),
       (friend)-[:IS_LOCATED_IN]->(city:City)
WHERE NOT friend=person AND
      NOT (friend)-[:KNOWS]-(person)
WITH person, city, friend, datetime('1970-01-01T00:00:00Z') + duration({milliseconds: friend.birthday}) as birthday
WHERE  (birthday.month=$month AND birthday.day>=21) OR
        (birthday.month=($month%12)+1 AND birthday.day<22)
WITH DISTINCT friend, city, person
OPTIONAL MATCH (friend)<-[:HAS_CREATOR]-(post:Post)
WITH friend, city, collect(post) AS posts, person
WITH friend,
     city,
     size(posts) AS postCount,
     size([p IN posts WHERE EXISTS { (p)-[:HAS_TAG]->()<-[:HAS_INTEREST]-(person) }]) AS commonPostCount
RETURN friend.id AS personId,
       friend.firstName AS personFirstName,
       friend.lastName AS personLastName,
       commonPostCount - (postCount - commonPostCount) AS commonInterestScore,
       friend.gender AS personGender,
       city.name AS personCityName
ORDER BY commonInterestScore DESC, personId ASC
LIMIT 10
