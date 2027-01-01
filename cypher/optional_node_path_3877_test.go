package cypher_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// "Either the whole pattern is matched, or nothing is matched" (openCypher 9, OPTIONAL
// MATCH): a path over a bound node is null when another part finds nothing (rmp #3877).
func TestOptionalPathOfBoundNode_3877(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScopeCases(t, []scopeCase{
		{query: "MATCH (a) OPTIONAL MATCH (:Z)--(), q = (a) RETURN DISTINCT length(q)", want: "null"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a), (:Z)--() RETURN DISTINCT length(q)", want: "null"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a), (z:Z) RETURN DISTINCT length(q)", want: "null"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a:Z) RETURN DISTINCT length(q)", want: "null"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a {k: 9}) RETURN DISTINCT length(q)", want: "null"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a) WHERE false RETURN DISTINCT length(q)", want: "null"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a) WHERE a.k = 1 RETURN collect(length(q))", want: "[0]"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a) WHERE length(q) = 1 RETURN DISTINCT q", want: "null"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a), r = (a), (:Z) RETURN DISTINCT [q, r]", want: "[null, null]"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a), r = (:Z) RETURN DISTINCT [q, r]", want: "[null, null]"},
		{query: "MATCH (a), (b) OPTIONAL MATCH q = (a), r = (b), (:Z) RETURN DISTINCT [q, r]", want: "[null, null]"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a)-->(:Z) RETURN DISTINCT q", want: "null"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a)-->(), (:Z) RETURN DISTINCT q", want: "null"},
		{query: "OPTIONAL MATCH (a:Z) OPTIONAL MATCH q = (a) RETURN q", want: "null"},
		// What reads the path later.
		{query: "MATCH (a) OPTIONAL MATCH q = (a), (:Z) RETURN count(q)", want: "0"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a), (:Z) RETURN DISTINCT q IS NULL", want: "true"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a), (:Z) WITH q RETURN DISTINCT q", want: "null"},
		{query: "MATCH (a:A) OPTIONAL MATCH q = (a), (:Z) CREATE (x:X {k: length(q)}) RETURN x.k", want: "null"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a), (:Z) RETURN sum(COUNT { WITH q WHERE q IS NULL RETURN q })", want: "2"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a), (:Z) MATCH (b {k: length(q) + 1}) RETURN count(*)", want: "0"},
		// A pattern that matches.
		{query: "MATCH (a:B) OPTIONAL MATCH q = (a) RETURN [n IN nodes(q) | n.k]", want: "[2]"},
		{query: "MATCH (a) OPTIONAL MATCH q = (a), (b:B) RETURN sum(length(q) + b.k)", want: "4"},
		{query: "MATCH (a:A) OPTIONAL MATCH q = (a), (b {k: length(q) + 2}) RETURN b.k", want: "2"},
		{query: "MATCH (a:A) OPTIONAL MATCH q = (a) WHERE length(q) = 0 RETURN nodes(q)[0] = a", want: "true"},
		{query: "MATCH (a:A) OPTIONAL MATCH q = (a), (:B) MATCH r = (a) RETURN q = r", want: "true"},
	})
}
