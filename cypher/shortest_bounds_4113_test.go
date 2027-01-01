package cypher

// The bounds of a shortestPath() are the ones written, its list of relationships is new, and
// its condition is a Boolean (rmp #4113).

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestShortestPathFaults_4113(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, `CREATE (a:A {v: 1})-[:R {i: 1}]->(b:B {v: 2})-[:R {i: 2}]->(c:C {v: 3})-[:R {i: 4}]->(:D {v: 4}), (a)-[:R {i: 3}]->(c)`)
	const lengths = " RETURN length(p), x.v ORDER BY x.v"
	for _, fn := range []string{"shortestPath", "allShortestPaths"} {
		for _, dir := range []string{"-[%s]->", "<-[%s]-", "-[%s]-"} {
			for bounds, want := range map[string]string{"*0..0": "0 | 1", "*..0": "", "*1..0": "", "*0": "0 | 1"} {
				q := "MATCH p = " + fn + "((a:A)" + fmt.Sprintf(dir, bounds) + "(x))" + lengths
				if got, _ := pmRun(t, e, q); strings.Join(got, ";") != want {
					t.Errorf("%s\n got %v\nwant %s", q, got, want)
				}
				// The same with a condition on the whole path, and with one on its elements.
				for _, cond := range []string{"length(p) >= 0", "all(n IN nodes(p) WHERE n.v > 0)", "none(r IN relationships(p) WHERE r.i = 9)"} {
					q := "MATCH p = " + fn + "((a:A)" + fmt.Sprintf(dir, bounds) + "(x)) WHERE " + cond + lengths
					if got, _ := pmRun(t, e, q); strings.Join(got, ";") != want {
						t.Errorf("%s\n got %v\nwant %s", q, got, want)
					}
				}
			}
		}
		if got, _ := pmRun(t, e, "MATCH (a:A), (x:B) OPTIONAL MATCH p = "+fn+"((a)-[*..0]->(x)) RETURN p IS NULL"); !slices.Equal(got, []string{"true"}) {
			t.Errorf("OPTIONAL MATCH %s without a path: %v", fn, got)
		}
		const twice = "VariableAlreadyBound"
		const noPredicate = "InvalidArgumentType"
		for q, want := range map[string]string{
			"MATCH (a:A)-[r*2]->(c:C) MATCH p = " + fn + "((a)-[r*]->(c)) RETURN r":                                    twice,
			"MATCH (a:A)-[r]->(c:C) MATCH p = " + fn + "((a)-[r]->(c)) RETURN r":                                       twice,
			"MATCH (a:A)-[r*2]->(c:C) OPTIONAL MATCH p = " + fn + "((a)-[r*]->(c)) RETURN r":                           twice,
			"MATCH (a:A)-[q]->(c:C) WITH a, c, [q] AS r MATCH p = " + fn + "((a)-[r*]->(c)) RETURN r":                  twice,
			"MATCH (a:A)-[r*2]->(c:C) RETURN COUNT { MATCH p = " + fn + "((a)-[r*]->(c)) }":                            twice,
			"MATCH (a:A)-[r*2]->(c:C) CALL { WITH a, c, r MATCH p = " + fn + "((a)-[r*]->(c)) RETURN p } RETURN p":     twice,
			"MATCH (a:A)-[r*2]->(c:C), p = " + fn + "((a)-[r*]->(c)) RETURN r":                                         "RelationshipUniquenessViolation",
			"MATCH (r:A) MATCH p = " + fn + "((r)-[r*]->(c)) RETURN r":                                                 "VariableTypeConflict",
			"MATCH p = " + fn + "((a:A)-[*]->(c:C)) WHERE length(p) RETURN 1":                                          noPredicate,
			"MATCH p = " + fn + "((a:A)-[*]->(c:C)) WHERE nodes(p)[0].v RETURN 1":                                      noPredicate,
			"MATCH p = " + fn + "((a:A)-[*]->(c:C)) WHERE all(n IN nodes(p) WHERE n.v > 0) AND nodes(p)[0].v RETURN 1": noPredicate,
		} {
			if _, err := runErr4113(t, e, q); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s\n error %v, want %s", q, err, want)
			}
		}
		// Null is no error: the condition does not hold. A new name after a WITH is new.
		for q, want := range map[string]string{
			"MATCH p = " + fn + "((a:A)-[*]->(c:C)) WHERE nodes(p)[0].none RETURN 1":                       "",
			"MATCH (a:A)-[r*2]->(c:C) WITH a, c MATCH p = " + fn + "((a)-[r*]->(c)) RETURN [x IN r | x.i]": "[3]",
		} {
			if got, _ := pmRun(t, e, q); strings.Join(got, ";") != want {
				t.Errorf("%s\n got %v\nwant %s", q, got, want)
			}
		}
	}
}

// runErr4113 runs q and returns its rows and its error.
func runErr4113(t *testing.T, e *Engine, q string) (rows int, err error) {
	t.Helper()
	res, err := e.RunAny(t.Context(), q, nil)
	if err != nil {
		return 0, err
	}
	for res.Next() {
		rows++
	}
	err = res.Err()
	_ = res.Close()
	return rows, err
}
