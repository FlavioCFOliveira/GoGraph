package cypher_test

// partial_entity_test.go — rmp #3831: a property that an expression only tests
// for null is loaded, whatever else the expression reads of the entity.
//
// Layer: short.

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// observedEntity is the test's own copy of one stored node or relationship, with
// all of its properties: nil stands for one it does not have.
type observedEntity struct {
	i    int
	id   int64
	p, q any
	tag  string // the label or the type
}

// observedForm is a predicate over the entity v and its value for e.
type observedForm struct {
	where string
	holds func(e *observedEntity) bool
}

func (e *observedEntity) literal() string {
	s := fmt.Sprintf("{i: %d", e.i)
	if e.p != nil {
		s += fmt.Sprintf(", p: %#v", e.p)
	}
	if e.q != nil {
		s += fmt.Sprintf(", q: %#v", e.q)
	}
	return s + "}"
}

// drawObserved draws n entities. Each combination of present and absent
// properties occurs.
func drawObserved(r *rand.Rand, n int, tags [2]string) []*observedEntity {
	out := make([]*observedEntity, n)
	for i := range out {
		e := &observedEntity{i: i, tag: tags[r.IntN(2)]}
		if i&1 != 0 {
			e.p = [...]any{r.IntN(3), "x", true}[r.IntN(3)]
		}
		if i&2 != 0 {
			e.q = r.IntN(3)
		}
		out[i] = e
	}
	return out
}

// observingForms are the expressions that observe a property. The first three are
// the ones the typed and the columnar filters decide.
var observingForms = []observedForm{
	{"v.q = 1", func(e *observedEntity) bool { return e.q == 1 }},
	{"v.q IN [1, 2]", func(e *observedEntity) bool { return e.q == 1 || e.q == 2 }},
	{"v.p = v.q", func(e *observedEntity) bool { return e.p != nil && e.p == e.q }},
	{"v.p IS NULL", func(e *observedEntity) bool { return e.p == nil }},
	{"v.p IS NOT NULL", func(e *observedEntity) bool { return e.p != nil }},
	{"NOT v.p IS NULL", func(e *observedEntity) bool { return e.p != nil }},
	{"v.p IS NULL AND v.q IS NOT NULL", func(e *observedEntity) bool { return e.p == nil && e.q != nil }},
	{"v.p IS NOT NULL AND v.q = 1", func(e *observedEntity) bool { return e.p != nil && e.q == 1 }},
	{"v.q IS NOT NULL AND v.q >= 1", func(e *observedEntity) bool { return e.q != nil && e.q != 0 }},
	{"v.missing IS NULL", func(*observedEntity) bool { return true }},
	{"v['p'] IS NOT NULL", func(e *observedEntity) bool { return e.p != nil }},
	{"v[$key] IS NOT NULL", func(e *observedEntity) bool { return e.p != nil }},
	{"v.p IS NOT NULL AND v[$key] IS NOT NULL", func(e *observedEntity) bool { return e.p != nil }},
	{"coalesce(v.p, 'none') = 'none'", func(e *observedEntity) bool { return e.p == nil }},
	{"coalesce(v.p, v.q) IS NULL", func(e *observedEntity) bool { return e.p == nil && e.q == nil }},
	{"CASE WHEN v.p IS NULL THEN v.q IS NULL ELSE false END", func(e *observedEntity) bool { return e.p == nil && e.q == nil }},
	{"CASE v.p IS NULL WHEN true THEN false ELSE true END", func(e *observedEntity) bool { return e.p != nil }},
	{"[v.p IS NULL, v.q IS NULL] = [true, false]", func(e *observedEntity) bool { return e.p == nil && e.q != nil }},
	{"{x: v.p IS NULL}.x", func(e *observedEntity) bool { return e.p == nil }},
	{"'p' IN keys(v)", func(e *observedEntity) bool { return e.p != nil }},
	{"'q' IN keys(v) AND v.p IS NULL", func(e *observedEntity) bool { return e.p == nil && e.q != nil }},
	{"'q' IN keys(v) AND v.p IS NULL AND v.q = 1", func(e *observedEntity) bool { return e.p == nil && e.q == 1 }},
	{"properties(v).p IS NULL", func(e *observedEntity) bool { return e.p == nil }},
	{"v.p IS NULL AND properties(v).q IS NULL", func(e *observedEntity) bool { return e.p == nil && e.q == nil }},
	{"v {.p}.p IS NULL", func(e *observedEntity) bool { return e.p == nil }},
	{"v {.*}.p IS NOT NULL", func(e *observedEntity) bool { return e.p != nil }},
	{"v.p IS NULL AND v {.q}.q IS NOT NULL", func(e *observedEntity) bool { return e.p == nil && e.q != nil }},
	{"[x IN [v] | x.p][0] IS NULL", func(e *observedEntity) bool { return e.p == nil }},
	{"any(x IN [1] WHERE v.p IS NOT NULL)", func(e *observedEntity) bool { return e.p != nil }},
	{"v.p IS NULL AND v IS NOT NULL", func(e *observedEntity) bool { return e.p == nil }},
	{"v.p IS NULL AND EXISTS { MATCH (z {i: 0}) WHERE v.q IS NULL }", func(e *observedEntity) bool { return e.p == nil && e.q == nil }},
}

// observedReaders read another part of v, or compare it with the entity o, whose
// i is target and whose id is o. Each makes the engine load v in another way.
func observedReaders(r *rand.Rand, es []*observedEntity, target int, tags [2]string, node bool) []observedForm {
	bound, tag := es[r.IntN(len(es))].id, tags[r.IntN(2)]
	readers := []observedForm{
		{"true", func(*observedEntity) bool { return true }},
		{fmt.Sprintf("id(v) >= %d", bound), func(e *observedEntity) bool { return e.id >= bound }},
		{"elementId(v) <> ''", func(*observedEntity) bool { return true }},
		{"v <> o", func(e *observedEntity) bool { return e.i != target }},
		{"v = o", func(e *observedEntity) bool { return e.i == target }},
		{"NOT v = o AND o.p IS " + map[bool]string{true: "NULL", false: "NOT NULL"}[es[target].p == nil],
			func(e *observedEntity) bool { return e.i != target }},
	}
	if node {
		return append(readers,
			observedForm{"v:" + tag, func(e *observedEntity) bool { return e.tag == tag }},
			observedForm{"'" + tag + "' IN labels(v)", func(e *observedEntity) bool { return e.tag == tag }},
			observedForm{"EXISTS { (v)--() }", func(*observedEntity) bool { return true }},
			observedForm{patternReader, func(*observedEntity) bool { return true }})
	}
	return append(readers,
		observedForm{"type(v) = '" + tag + "'", func(e *observedEntity) bool { return e.tag == tag }},
		observedForm{"startNode(v) IS NOT NULL", func(*observedEntity) bool { return true }},
		observedForm{"id(endNode(v)) >= 0", func(*observedEntity) bool { return true }})
}

// patternReader reads v by identity in a pattern predicate, which only a WHERE
// admits.
const patternReader = "id(v) >= 0 AND (v)--()"

// observedPlaces are the clauses that evaluate a predicate. Each returns the i of
// the entities for which it holds. alone matches v without o; filter marks a WHERE.
var observedPlaces = []struct {
	name, format  string
	alone, filter bool
}{
	{"WHERE", "%s WHERE %s RETURN v.i AS i ORDER BY i", false, true},
	{"WHERE of one entity", "%s WHERE %s RETURN v.i AS i ORDER BY i", true, true},
	{"WITH WHERE", "%s WITH v, o WHERE %s RETURN v.i AS i ORDER BY i", false, true},
	{"projection", "%s WITH v.i AS i, %s AS holds WHERE holds RETURN i ORDER BY i", false, false},
	{"fused projection", "%s WITH v.i AS i, id(v) AS id, %s AS holds WHERE holds AND id >= 0 RETURN i ORDER BY i", false, false},
	{"aggregation", "%s WITH CASE WHEN %s THEN v.i END AS i RETURN DISTINCT i ORDER BY i", false, false},
	{"write", "%s WHERE %s SET v.seen = 1 RETURN v.i AS i ORDER BY i", false, true},
}

// TestPartialEntity_ObservedProperties compares every form that observes a
// property, next to every other read of the same entity and in every clause that
// evaluates one, with its value over the test's own copy of the whole entity.
func TestPartialEntity_ObservedProperties(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	const n = 12
	// Every reader stands next to every form in every place in the soak layer. The short one
	// takes a random third of them, in which every form still meets every reader.
	every := 3
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	shift := env.Rand().IntN(every)
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	for _, kind := range []struct {
		name, alone, match string
		tags               [2]string
		node               bool
	}{
		{"node", "MATCH (v)", ", (o {i: %d})", [2]string{"A", "B"}, true},
		{"relationship", "MATCH ()-[v]->()", " MATCH ()-[o {i: %d}]->()", [2]string{"R", "S"}, false},
	} {
		es := drawObserved(env.Rand(), n, kind.tags)
		for _, e := range es {
			create := fmt.Sprintf("CREATE (:%s %s)", e.tag, e.literal())
			if !kind.node { // a ring over the nodes
				create = fmt.Sprintf("MATCH (a {i: %d}) MATCH (b {i: %d}) CREATE (a)-[:%s %s]->(b)", e.i, (e.i+1)%n, e.tag, e.literal())
			}
			productRows(t, eng, strings.ReplaceAll(create, `"`, "'"), nil)
		}
		if kind.node { // so that (v)--() holds for each of them
			productRows(t, eng, "MATCH (a) WHERE a.i % 2 = 0 MATCH (b) WHERE b.i = a.i + 1 CREATE (a)-[:Pair {i: -1}]->(b)", nil)
		} else {
			productRows(t, eng, "MATCH ()-[r:Pair]->() DELETE r", nil)
		}
		for _, row := range productRows(t, eng, kind.alone+" RETURN v.i, id(v)", nil) {
			var i int
			var id int64
			if _, err := fmt.Sscanf(row, "%d|%d", &i, &id); err != nil {
				t.Fatalf("%q: %v", row, err)
			}
			es[i].id = id
		}
		target := env.Rand().IntN(n)
		readers := observedReaders(env.Rand(), es, target, kind.tags, kind.node)
		pair := kind.alone + fmt.Sprintf(kind.match, target)
		selected := 0
		for a, form := range observingForms {
			t.Run(kind.name+"/"+form.where, func(t *testing.T) {
				for b, reader := range readers {
					for c, place := range observedPlaces {
						if (a+b+c+shift)%every != 0 {
							continue
						}
						match := pair
						if place.alone {
							match = kind.alone
						}
						if (place.alone && strings.Contains(reader.where, " o")) || (!place.filter && reader.where == patternReader) {
							continue
						}
						where := form.where + " AND " + reader.where
						if env.Rand().IntN(2) == 0 {
							where = reader.where + " AND " + form.where
						}
						var want []string
						for _, e := range es {
							if form.holds(e) && reader.holds(e) {
								want = append(want, fmt.Sprint(e.i))
							}
						}
						q := fmt.Sprintf(place.format, match, where)
						got, err := tryProductRows(eng, q, map[string]any{"key": "p"})
						if err != nil {
							t.Errorf("%s, next to %s: %s: %v", place.name, reader.where, q, err)
							continue
						}
						got = slices.DeleteFunc(got, func(s string) bool { return s == "null" })
						if !slices.Equal(got, want) {
							t.Errorf("%s, next to %s: %s\n got %v\nwant %v", place.name, reader.where, q, got, want)
						}
						selected += len(want)
					}
				}
			})
		}
		if selected == 0 {
			t.Errorf("%s: no form selected an entity", kind.name)
		}
	}
}
