package parser

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// repeatNumbered returns n copies of item with sep between them, # in it replaced by the
// number of the copy.
func repeatNumbered(n int, item, sep string) string {
	s := make([]string, n)
	for i := range s {
		s[i] = strings.ReplaceAll(item, "#", fmt.Sprint(i))
	}
	return strings.Join(s, sep)
}

// around returns core inside n levels of begin and end, # in them replaced by the level.
func around(n int, begin, core, end string) string {
	for i := range n {
		at := fmt.Sprint(n - 1 - i)
		core = strings.ReplaceAll(begin, "#", at) + core + strings.ReplaceAll(end, "#", at)
	}
	return core
}

// document is a map with lists of maps inside one another, as JSON written as Cypher.
func document(levels int) string {
	return around(levels, "{id: #, name: 'n#', tags: ['a', 'b'], geo: {lat: 1.5, lon: -2.5}, items: [{k: 1}, ", "{k: 2}", "]}")
}

// builderShapes are statements of the forms drivers, object mappers and query builders
// write, at a size they reach. The forms follow what those tools are documented to send;
// none is a copy of a statement they sent.
var builderShapes = []struct{ name, text string }{
	// Imports with the data in the text.
	{"import: documents nested 5", "UNWIND [" + repeatNumbered(300, document(5), ", ") + "] AS d MERGE (a:A {id: d.id}) SET a += d.geo"},
	{"import: documents nested 12", "UNWIND [" + repeatNumbered(50, document(12), ", ") + "] AS d CREATE (:A {id: d.id})"},
	{"import: one document per CREATE", repeatNumbered(300, "CREATE (n#:A {id: #, tags: ['a', 'b'], at: datetime({year: 2020, month: 1, day: 2}), at2: point({x: 1.5, y: -2.5})})", " ")},
	{"import: lists of lists", "WITH [" + repeatNumbered(500, "[#, [1.5, [2, ['a', [true, [null, [3]]]]]]]", ", ") + "] AS rows UNWIND rows AS row RETURN row[0]"},
	// The Neo4j GraphQL library: projections of patterns, and CALL for each relationship.
	{"GraphQL: nested projections", "MATCH (this0:Movie) WHERE this0.id = $p RETURN this0 { .id, .title" +
		around(8, ", actors: [(this#)<-[:ACTED_IN]-(b#:Person) WHERE (b#.active = true AND NOT (b#.name IS NULL)) | b# { .id, .name", "", " }]") + " } AS this0"},
	{"GraphQL: nested CALL", "MATCH (this:Movie) WHERE (this.title = $a AND (this.year > $b OR this.year IS NULL)) " +
		around(6, "CALL { WITH this MATCH (this)<-[r#:ACTED_IN]-(p#:Person) WHERE (p#.age > $c AND EXISTS { MATCH (p#)-[:LIVES_IN]->(c#:City) WHERE c#.name = $d }) ",
			"", "RETURN collect(p# { .id, .name, edge: { roles: r#.roles } }) AS v# } ") + "RETURN this { .title, people: v0 } AS this"},
	{"GraphQL: filters of relationships", "MATCH (this:User) WHERE (" + repeatNumbered(12,
		"(this.name = $a# AND (EXISTS { MATCH (this)-[:OWNS]->(x#:Item) WHERE (x#.price > $b# AND any(t IN x#.tags WHERE t IN [$c#, $d#])) } OR size([(this)-[:LIKES]->(y#:Item) WHERE y#.id = $e# | y#]) > 0))", " OR ") + ") RETURN this"},
	// Spring Data Neo4j and Neo4j-OGM: the whole neighbourhood in one result.
	{"Spring Data: nested projections", "MATCH (n:`Person`) WHERE (n.`name` = $a AND (n.`born` >= $b OR n.`born` IS NULL)) RETURN n{.born, .name, __nodeLabels__: labels(n), __id__: id(n)" +
		around(7, ", Person_ACTED_IN_Movie_#: [(n)-[r#:`ACTED_IN`]->(m#:`Movie`) | m#{.title, .released, __nodeLabels__: labels(m#), __id__: id(m#), __rel__: r#{.roles}", "", "}]") + "} AS n"},
	{"OGM: nested lists of patterns", "MATCH (n:`Person`) WHERE n.`name` = $a WITH n RETURN n, " +
		around(6, "[[(n)-[r#:`KNOWS`]-(m#:`Person`) | [r#, m#, ", "[1]", "]], [(n)-[s#:`LIKES`]->(o#:`Item`) | [s#, o#]]]") + " AS graph"},
	// neomodel, Django-like Q objects and other builders of conditions.
	{"neomodel: Q objects", "MATCH (n:Person) WHERE " + around(20, "(NOT (n.a# = $a#) AND (n.b# IN $b# OR ", "n.c = $c", "))") + " RETURN n"},
	{"left-nested AND", "MATCH (n) WHERE " + strings.Repeat("(", 250) + "n.a = 1" + strings.Repeat(" AND n.b <> 'x')", 250) + " RETURN n"},
	{"right-nested AND and OR", "MATCH (n) WHERE " + around(120, "(n.a# = 1 AND (n.b# = 2 OR ", "n.c = 3", "))") + " RETURN n"},
	{"groups of conditions", "MATCH (n) WHERE (" + repeatNumbered(80, "((n.a = $a#) AND ((n.b = $b#) OR (NOT (n.c IN ['x', 'y']))))", " OR ") + ") RETURN n"},
	{"search in many fields", "MATCH (n) WHERE (" + repeatNumbered(100, "(toLower(coalesce(toString(n.f#), '')) CONTAINS toLower(trim($q)))", " OR ") + ") RETURN n"},
	// Reports.
	{"nested comprehensions", "MATCH (n) RETURN " + around(12, "[x# IN ", "n.list", " WHERE x# > 1 | x# + 1]") + " AS v"},
	{"nested reduce", "MATCH (n) RETURN " + around(8, "reduce(s# = 0, x# IN [y# IN ", "n.list", " | y#.v] | s# + x#)") + " AS v"},
	{"nested EXISTS", "MATCH (n0) WHERE " + around(12, "EXISTS { MATCH (n0)-[:R]->(m#:M) WHERE m#.x = 1 AND ", "true", " }") + " RETURN n0"},
	{"nested CASE", "MATCH (n) RETURN " + around(40, "CASE WHEN (n.a# > 1 AND n.b# < 2) THEN 'a' ELSE (", "0", ") END") + " AS v"},
	{"maps of lists of maps", "MATCH (a)-->(b)-->(c) WITH a, b, collect({id: c.id, tags: [t IN c.tags WHERE t <> '' | {t: t, u: [toUpper(t), {v: [size(t)]}]}]}) AS cs RETURN a.id, collect({id: b.id, cs: [c IN cs | c {.id, .tags}]})"},
}

// TestStatementsOfBuildersAreAccepted pins that the limit of what the parser reads ahead
// is for hostile texts: a statement of a form a tool writes needs at most three quarters of
// it, with new tables too, and an error at its end is reported as such.
func TestStatementsOfBuildersAreAccepted(t *testing.T) {
	testfw.Begin(t)
	for _, s := range builderShapes {
		stream, _ := lexNormalized(applyNormalizers(s.text))
		most := maxDeepAhead + countedTokens(stream)/deepAheadShare
		_, places := readIn(unlimited(), s.text, 0)
		t.Logf("%-34s %6d bytes: %5d of %d places", s.name, len(s.text), places, most)
		if _, err := Parse(s.text); err != nil {
			t.Errorf("%s: %v", s.name, err)
			continue
		}
		if places > most*3/4 {
			t.Errorf("%s: %d places read deep ahead, of %d", s.name, places, most)
		}
		if _, err := Parse(s.text + " )"); err == nil || errors.Is(err, ErrTooComplex) {
			t.Errorf("%s, with a bracket too many: %v", s.name, err)
		}
	}
}
