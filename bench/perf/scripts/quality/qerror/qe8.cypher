MATCH (a:Person) WHERE a.age > 70 MATCH (a)-[:KNOWS]->(b) RETURN b.name
